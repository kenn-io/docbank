package api

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/ingest"
	"go.kenn.io/docbank/internal/maintenance"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
)

type trashListInput struct {
	Limit          int    `query:"limit" default:"0" minimum:"0" maximum:"1000" doc:"Maximum items to return; 0 returns all roots without grouping"`
	Offset         int    `query:"offset" default:"0" minimum:"0" doc:"Number of items to skip; cannot be combined with after_trashed_at and after_id"`
	AfterTrashedAt string `query:"after_trashed_at" doc:"Timestamp from next_trashed_at; supply with after_id and a positive limit"`
	AfterID        int64  `query:"after_id" minimum:"0" doc:"ID from next_id; supply with after_trashed_at and a positive limit"`
}

func (in *trashListInput) Resolve(ctx huma.Context) []error {
	u := ctx.URL()
	q := u.Query()
	if !q.Has("after_trashed_at") && !q.Has("after_id") {
		return nil
	}
	if in.AfterTrashedAt == "" || in.AfterID == 0 || in.Limit == 0 || q.Has("offset") {
		return []error{NewError(http.StatusUnprocessableEntity, "validation", "invalid trash cursor")}
	}
	if corestore.ValidateMetadataTime("trash cursor", in.AfterTrashedAt) != nil {
		return []error{NewError(http.StatusUnprocessableEntity, "validation", "invalid trash cursor time")}
	}
	return nil
}

func registerOpsRoutes(api huma.API, d Deps, g *gate) {
	type storageStatusOutput struct{ Body StorageStatus }
	huma.Register(api, huma.Operation{
		OperationID: "storageStatus", Method: http.MethodGet, Path: "/api/v1/storage",
		Summary: "Report loose and packed physical storage usage",
	}, func(ctx context.Context, in *struct {
		Refresh bool `query:"refresh"`
	}) (*storageStatusOutput, error) {
		stats, err := d.Blobs.Stats(ctx)
		if err != nil {
			return nil, storageReportError("measuring physical storage", err)
		}
		stores, err := storageStoreStatuses(ctx, d, in.Refresh)
		if err != nil {
			return nil, storageReportError("reading blob-store status", err)
		}
		return &storageStatusOutput{Body: StorageStatus{
			LooseBlobs: stats.LooseBlobs, LooseBytes: stats.LooseBytes,
			Packs: stats.Packs, PackStoredBytes: stats.PackStoredBytes,
			PackedBlobs: stats.PackedBlobs, PackedRawBytes: stats.PackedRawBytes,
			PackedStoredBytes: stats.PackedStoredBytes, DeadPackedBytes: stats.DeadPackedBytes,
			Stores: stores,
		}}, nil
	})

	type storageRepackOutput struct{ Body StorageRepackReport }
	huma.Register(api, huma.Operation{
		OperationID: "storageRepack", Method: http.MethodPost, Path: "/api/v1/storage/repack",
		Summary: "Rewrite eligible sparse packs and retire dead pack files",
	}, func(ctx context.Context, in *struct {
		Body struct {
			MaxBytes     int64   `json:"max_bytes,omitzero" minimum:"0"`
			MinAge       *string `json:"min_age,omitzero" nullable:"false" example:"24h"`
			MinDeadBytes int64   `json:"min_dead_bytes,omitzero" minimum:"0"`
		}
	}) (*storageRepackOutput, error) {
		minAge, err := ParseOptionalAge(in.Body.MinAge)
		if err != nil {
			return nil, NewError(http.StatusUnprocessableEntity, "validation", err.Error())
		}
		out := &storageRepackOutput{}
		err = g.maintainContext(ctx, func() error {
			report, err := runRepack(ctx, d, in.Body.MaxBytes, minAge, in.Body.MinDeadBytes)
			if err != nil {
				return FromMaintenanceError(err)
			}
			out.Body = storageRepackReport(report)
			return nil
		})
		return out, err
	})

	type storagePackOutput struct{ Body StoragePackReport }
	huma.Register(api, huma.Operation{
		OperationID: "storagePack", Method: http.MethodPost, Path: "/api/v1/storage/pack",
		Summary: "Pack authorized loose blobs into immutable pack files",
	}, func(ctx context.Context, in *struct {
		Body struct {
			MaxBytes int64 `json:"max_bytes,omitzero" minimum:"0"`
		}
	}) (*storagePackOutput, error) {
		out := &storagePackOutput{}
		err := g.maintainContext(ctx, func() error {
			report, err := maintenance.Pack(ctx, d.Store, d.Blobs, in.Body.MaxBytes)
			if err != nil {
				return FromMaintenanceError(err)
			}
			out.Body = storagePackReport(report)
			return nil
		})
		return out, err
	})

	type ingestOutput struct{ Body IngestReport }
	type ingestPreflightOutput struct{ Body IngestPreflightReport }
	huma.Register(api, huma.Operation{
		OperationID: "preflightIngest", Method: http.MethodPost, Path: "/api/v1/ingest/preflight",
		Summary: "Inventory server-side files without opening content or mutating the vault",
	}, func(ctx context.Context, in *struct {
		Body IngestPreflightRequest
	}) (*ingestPreflightOutput, error) {
		if err := validateIngestPaths(in.Body.Paths); err != nil {
			return nil, err
		}
		opts := ingest.Options{Include: in.Body.Include, Exclude: in.Body.Exclude}
		selection, err := ingestSelection(d, opts)
		if err != nil {
			return nil, err
		}
		report, err := ingest.PreflightWithSelection(ctx, in.Body.Paths, selection)
		if err != nil {
			return nil, FromStoreError(err)
		}
		return &ingestPreflightOutput{Body: ingestPreflightReport(report)}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "ingest", Method: http.MethodPost, Path: "/api/v1/ingest",
		Summary: "Import server-side files or directory trees (loopback callers only)",
	}, func(ctx context.Context, in *struct {
		Body IngestRequest
	}) (*ingestOutput, error) {
		dest, opts, selection, err := ingestParams(d, in.Body)
		if err != nil {
			return nil, err
		}
		report, err := runIngest(ctx, d, g, in.Body.Paths, dest, opts, selection)
		return &ingestOutput{Body: report}, err
	})

	ingestStreamSchema := api.OpenAPI().Components.Schemas.Schema(
		reflect.TypeFor[IngestEvent](), true, "IngestEvent")
	huma.Register(api, huma.Operation{
		OperationID: "streamIngest", Method: http.MethodPost, Path: "/api/v1/ingest/stream",
		Summary: "Import server-side paths while streaming structured progress",
		Description: "Returns newline-delimited JSON. Scan and ingest progress precede exactly one " +
			"terminal result or error event; an HTTP 200 only means the stream started.",
		Responses: map[string]*huma.Response{
			"200": {
				Description: "Ingest progress followed by one terminal result or error",
				Content: map[string]*huma.MediaType{
					"application/x-ndjson": {Schema: ingestStreamSchema},
				},
			},
		},
	}, func(_ context.Context, in *struct {
		Body IngestRequest
	}) (*huma.StreamResponse, error) {
		dest, opts, selection, err := ingestParams(d, in.Body)
		if err != nil {
			return nil, err
		}
		return &huma.StreamResponse{Body: func(hctx huma.Context) {
			hctx.SetHeader("Content-Type", "application/x-ndjson")
			hctx.SetHeader("Cache-Control", "no-store")
			runCtx, cancel := context.WithCancel(hctx.Context())
			defer cancel()
			stream := newEventStreamWriter[IngestEvent](hctx.BodyWriter(), cancel)
			stream.send(IngestEvent{Type: "progress", Progress: &IngestProgress{Stage: "scan"}})
			preflight, scanErr := ingest.PreflightWithSelection(runCtx, in.Body.Paths, selection)
			if stream.err() != nil {
				return
			}
			if scanErr != nil {
				stream.send(IngestEvent{Type: "error", Error: ingestProblem(scanErr)})
				return
			}
			stream.send(IngestEvent{Type: "progress", Progress: &IngestProgress{
				Stage: "scan", Done: preflight.Files, Total: preflight.Files,
				BytesDone: preflight.LogicalBytes, BytesTotal: preflight.LogicalBytes, Final: true,
			}})
			stream.send(IngestEvent{Type: "progress", Progress: &IngestProgress{
				Stage: "ingest", Total: preflight.Files, BytesTotal: preflight.LogicalBytes,
			}})
			if stream.err() != nil {
				return
			}
			opts.Progress = func(event ingest.ProgressEvent) {
				stream.send(IngestEvent{Type: "progress", Progress: &IngestProgress{
					Stage: "ingest", Done: event.FilesDone, Total: preflight.Files,
					BytesDone: event.BytesRead, BytesTotal: preflight.LogicalBytes,
					Added: event.Added, Skipped: event.Skipped, Excluded: event.Excluded,
					Failed: event.Failed, Final: event.Final,
				}})
			}
			report, ingestErr := runIngest(runCtx, d, g, in.Body.Paths, dest, opts, selection)
			if stream.err() != nil {
				return
			}
			if ingestErr != nil {
				stream.send(IngestEvent{Type: "error", Error: ingestProblem(ingestErr)})
				return
			}
			stream.send(IngestEvent{Type: "result", Report: &report})
		}}, nil
	})

	type trashListOutput struct {
		Body TrashPage
	}
	huma.Register(api, huma.Operation{
		OperationID: "listTrash", Method: http.MethodGet, Path: "/api/v1/trash",
		Summary: "List restorable trash roots, newest first; paginated results group photo members",
	}, func(ctx context.Context, in *trashListInput) (*trashListOutput, error) {
		out := &trashListOutput{}
		out.Body = TrashPage{Items: []Node{}, Limit: in.Limit, Offset: in.Offset}
		if in.Limit == 0 {
			if in.Offset != 0 {
				return nil, NewError(http.StatusUnprocessableEntity, "validation",
					"trash offset requires a positive limit")
			}
			roots, err := d.Store.TrashedRoots(ctx)
			if err != nil {
				return nil, FromStoreError(err)
			}
			for _, n := range roots {
				out.Body.Items = append(out.Body.Items, fromStoreNode(n))
			}
			out.Body.Total = len(roots)
			return out, nil
		}
		var items []store.TrashItem
		var total int
		var more bool
		var err error
		if in.AfterID != 0 {
			items, total, more, err = d.Store.TrashedRootsAfter(ctx, in.Limit, store.TrashCursor{TrashedAt: in.AfterTrashedAt, ID: in.AfterID})
		} else {
			items, total, err = d.Store.TrashedRootsPage(ctx, in.Limit, in.Offset)
			more = in.Offset+len(items) < total
		}
		if err != nil {
			return nil, FromStoreError(err)
		}
		for _, item := range items {
			node := fromStoreNode(item.Node)
			node.PhotoAssetID, node.PhotoFileCount = item.PhotoAssetID, item.PhotoFileCount
			out.Body.Items = append(out.Body.Items, node)
		}
		out.Body.Total = total
		if more {
			last := items[len(items)-1]
			out.Body.NextTrashedAt, out.Body.NextID = *last.TrashedAt, last.ID
		}
		return out, nil
	})

	type emptyOutput struct{ Body TrashEmptyReport }
	huma.Register(api, huma.Operation{
		OperationID: "emptyTrash", Method: http.MethodPost, Path: "/api/v1/trash/empty",
		Summary: "Report (run=false) or hard-delete (run=true) trash roots",
	}, func(ctx context.Context, in *struct {
		Body struct {
			OlderThan *string `json:"older_than,omitzero" nullable:"false" example:"30d"`
			Run       bool    `json:"run,omitzero" default:"false"`
		}
	}) (*emptyOutput, error) {
		age, err := ParseOptionalAge(in.Body.OlderThan)
		if err != nil {
			return nil, NewError(http.StatusUnprocessableEntity, "validation", err.Error())
		}
		out := &emptyOutput{}
		err = g.maintainContext(ctx, func() error {
			rep, err := d.Store.TrashEmpty(ctx, age, in.Body.Run)
			if err != nil {
				return FromStoreError(err)
			}
			if in.Body.Run {
				// Text left for garbage collection would carry the deleted
				// document into every backup until then.
				if err := maintenance.ForgetUnattachedText(ctx, d.Store, d.Blobs); err != nil {
					return FromStoreError(err)
				}
			}
			out.Body = TrashEmptyReport{
				CandidateRoots: rep.Candidates,
				RetainedRoots:  rep.Retained,
				HeldRoots:      rep.Held,
				Deleted:        rep.Deleted,
				Run:            rep.Run,
			}
			return nil
		})
		return out, err
	})

	type gcOutput struct{ Body GCReport }
	huma.Register(api, huma.Operation{
		OperationID: "gc", Method: http.MethodPost, Path: "/api/v1/gc",
		Summary: "Report (run=false) or reclaim (run=true) unreachable blobs",
	}, func(ctx context.Context, in *struct {
		Body struct {
			Run bool `json:"run"`
		}
	}) (*gcOutput, error) {
		out := &gcOutput{}
		err := g.maintainContext(ctx, func() error {
			// Text extracted from a deleted document still names the document's
			// bytes, so it has to go before those bytes count as unreachable.
			texts, removed, err := collectUnattachedTexts(ctx, d, in.Body.Run)
			if err != nil {
				return err
			}
			return d.Blobs.WithMutation(ctx, func() error {
				rep, err := runGC(ctx, d, in.Body.Run)
				if err != nil {
					return err
				}
				rep.UnattachedTexts = texts
				rep.CandidateBlobs += removed.CandidateBlobs
				rep.ReclaimableBytes += removed.ReclaimableBytes
				rep.PendingPackedBlobs += removed.PendingPackedBlobs
				rep.PendingPackedBytes += removed.PendingPackedBytes
				rep.ReclaimedFiles += removed.ReclaimedFiles
				rep.RemovedBlobs += removed.RemovedBlobs
				rep.Removed += removed.Removed
				out.Body = rep
				return nil
			})
		})
		return out, err
	})

	type verifyOutput struct{ Body VerifyReport }
	huma.Register(api, huma.Operation{
		OperationID: "verify", Method: http.MethodPost, Path: "/api/v1/verify",
		Summary: "Validate metadata and re-hash every stored blob",
	}, func(ctx context.Context, _ *struct{}) (*verifyOutput, error) {
		out := &verifyOutput{}
		err := g.maintainContext(ctx, func() error {
			report, err := runVerify(ctx, d)
			out.Body = report
			return err
		})
		return out, err
	})
}

// ingestSelection compiles the request's rules and leaves out the vault itself.
func ingestSelection(d Deps, opts ingest.Options) (ingest.Selection, error) {
	selection, err := ingest.CompileSelection(opts)
	if err != nil {
		return selection, NewError(http.StatusUnprocessableEntity, "validation", err.Error())
	}
	selection, err = selection.KeepOut(d.VaultRoot)
	if err != nil {
		return selection, FromStoreError(err)
	}
	return selection, nil
}

func ingestParams(d Deps, body IngestRequest) (string, ingest.Options, ingest.Selection, error) {
	if err := validateIngestPaths(body.Paths); err != nil {
		return "", ingest.Options{}, ingest.Selection{}, err
	}
	opts := ingest.Options{
		Include: body.Include, Exclude: body.Exclude, Replace: body.Replace,
		CollectionLabel: body.CollectionLabel,
	}
	selection, err := ingestSelection(d, opts)
	if err != nil {
		return "", ingest.Options{}, ingest.Selection{}, err
	}
	// The schema default covers an absent dest, not an explicit ""
	// (which MkdirAll would treat as the vault root).
	dest := body.Dest
	if dest == "" {
		dest = "/inbox"
	}
	if !strings.HasPrefix(dest, "/") {
		return "", ingest.Options{}, ingest.Selection{}, NewError(http.StatusUnprocessableEntity, "validation",
			fmt.Sprintf("dest %q must be an absolute virtual path (start with /)", dest))
	}
	return dest, opts, selection, nil
}

func runIngest(
	ctx context.Context,
	d Deps,
	g *gate,
	paths []string,
	dest string,
	opts ingest.Options,
	selection ingest.Selection,
) (IngestReport, error) {
	var out IngestReport
	err := g.mutate(ctx, func() error {
		return d.Blobs.WithMutation(ctx, func() error {
			ing := &ingest.Ingester{Store: d.Store, Blobs: d.Blobs}
			rep, err := ing.AddPathsWithSelection(ctx, paths, dest, opts, selection)
			if err != nil {
				return FromStoreError(err)
			}
			out = IngestReport{
				IngestID: rep.IngestID, Added: rep.Added,
				Skipped: rep.Skipped, Excluded: rep.Excluded,
			}
			for _, failure := range rep.Failed {
				out.Failed = append(out.Failed, IngestFailure{
					Path: failure.Path, Error: failure.Err.Error(),
				})
			}
			return nil
		})
	})
	return out, err
}

func ingestProblem(err error) *Error {
	var problem *Error
	if errors.As(err, &problem) {
		return problem
	}
	mapped := FromStoreError(err)
	if errors.As(mapped, &problem) {
		return problem
	}
	return NewError(http.StatusInternalServerError, "internal", err.Error())
}

func validateIngestPaths(paths []string) error {
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			return NewError(http.StatusUnprocessableEntity, "validation",
				fmt.Sprintf("path %q must be absolute: the daemon has no meaningful working directory", path))
		}
	}
	return nil
}

func ingestPreflightReport(report ingest.PreflightReport) IngestPreflightReport {
	out := IngestPreflightReport{
		Files: report.Files, Directories: report.Directories, LogicalBytes: report.LogicalBytes,
		PackEligible:      ingestSizeClass(report.PackEligible),
		LooseOnly:         ingestSizeClass(report.LooseOnly),
		Rejected:          ingestSizeClass(report.Rejected),
		CloudPlaceholders: ingestSizeClass(report.CloudPlaceholders),
		Excluded:          report.Excluded, Skipped: report.Skipped, Errors: report.Errors,
		OtherFileTypes:     ingestSizeClass(report.OtherFileTypes),
		FileTypesTruncated: report.FileTypesTruncated, FindingsTruncated: report.FindingsTruncated,
		FileTypes: make([]IngestFileType, 0, len(report.FileTypes)),
		Findings:  make([]IngestPreflightFinding, 0, len(report.Findings)),
	}
	for _, fileType := range report.FileTypes {
		out.FileTypes = append(out.FileTypes, IngestFileType{
			Extension: fileType.Extension, Files: fileType.Files, Bytes: fileType.Bytes,
		})
	}
	for _, finding := range report.Findings {
		out.Findings = append(out.Findings, IngestPreflightFinding{
			Path: finding.Path, Kind: finding.Kind, Detail: finding.Detail,
		})
	}
	return out
}

func ingestSizeClass(class ingest.SizeClass) IngestSizeClass {
	return IngestSizeClass{Files: class.Files, Bytes: class.Bytes}
}

func storagePackReport(report maintenance.PackReport) StoragePackReport {
	stats := report.Stats
	return StoragePackReport{
		PacksSealed: stats.PacksSealed, BlobsPacked: stats.BlobsPacked, BytesPacked: stats.BytesPacked,
		PacksAdopted: stats.PacksAdopted, PacksRemoved: stats.PacksRemoved,
		PacksQuarantined: stats.PacksQuarantined, PacksUnreadable: stats.PacksUnreadable,
		RecordsDropped: stats.RecordsDropped, MappingsPruned: stats.MappingsPruned,
		BlobsMissing: stats.BlobsMissing, BlobsCorrupt: stats.BlobsCorrupt,
		BlobsDeferredOversized: stats.BlobsDeferredOversized,
		PacksDeferredOversized: stats.PacksDeferredOversized,
		LooseSwept:             stats.LooseSwept, LooseOrphansRemoved: stats.LooseOrphansRemoved,
		LooseOrphanSweepSuppressed: stats.LooseOrphanSweepSuppressed,
		BudgetExhausted:            stats.BudgetExhausted,
		More:                       report.More,
	}
}

func storageRepackReport(stats maintenance.RepackReport) StorageRepackReport {
	return StorageRepackReport{
		MappingsPruned: stats.MappingsPruned, PacksSelected: stats.PacksSelected,
		PacksRewritten: stats.PacksRewritten, PacksSealed: stats.PacksSealed,
		PacksRemoved: stats.PacksRemoved, PacksDeferredOversized: stats.PacksDeferredOversized,
		BlobsRepacked: stats.BlobsRepacked, BytesRepacked: stats.BytesRepacked,
		BudgetExhausted: stats.BudgetExhausted,
	}
}

func runRepack(
	ctx context.Context, d Deps, maxBytes int64, minAge time.Duration, minDeadBytes int64,
) (maintenance.RepackReport, error) {
	var total maintenance.RepackReport
	var cursor string
	repackPage := d.RepackPage
	if repackPage == nil {
		repackPage = maintenance.Repack
	}
	for {
		remainingBytes := maxBytes
		if maxBytes > 0 {
			remainingBytes -= total.BytesRepacked
			if remainingBytes <= 0 {
				total.BudgetExhausted = true
				return total, nil
			}
		}
		page, err := repackPage(ctx, d.Store, d.Blobs,
			maintenance.RepackOptions{
				Budget: maintenance.MaintenanceBudget{
					MaxObjects: maintenance.DefaultMaintenanceMaxObjects,
					MaxBytes:   remainingBytes,
					Cursor:     cursor,
				},
				MinAge: minAge, MinDeadBytes: minDeadBytes,
			})
		addRepackReport(&total, page)
		if err != nil {
			return total, err
		}
		if !page.More {
			return total, nil
		}
		if maxBytes > 0 && total.BytesRepacked >= maxBytes {
			total.BudgetExhausted = true
			return total, nil
		}
		if page.NextCursor != "" {
			cursor = page.NextCursor
		}
	}
}

func addRepackReport(total *maintenance.RepackReport, page maintenance.RepackReport) {
	total.MappingsPruned += page.MappingsPruned
	total.PacksSelected += page.PacksSelected
	total.PacksRewritten += page.PacksRewritten
	total.PacksSealed += page.PacksSealed
	total.PacksRemoved += page.PacksRemoved
	total.PacksDeferredOversized += page.PacksDeferredOversized
	total.BlobsRepacked += page.BlobsRepacked
	total.BytesRepacked += page.BytesRepacked
	total.BudgetExhausted = total.BudgetExhausted || page.BudgetExhausted
}

// collectUnattachedTexts counts, and with run removes, extracted text that no
// document uses any more. It returns the number found and the files it removed.
// Without run, those are the files of text that the catalog already forgot.
func collectUnattachedTexts(ctx context.Context, d Deps, run bool) (int, maintenance.GCReport, error) {
	if !run {
		count, err := d.Store.UnattachedRenditionBuilds(ctx)
		if err != nil {
			return 0, maintenance.GCReport{}, FromStoreError(err)
		}
		pending, err := d.Store.UnreachableDerivativePurgeBlobs(ctx)
		if err != nil {
			return 0, maintenance.GCReport{}, FromStoreError(err)
		}
		files := maintenance.GCReport{CandidateBlobs: len(pending)}
		for _, blob := range pending {
			physical, err := d.Store.PhysicalContent(ctx, blob.Hash)
			switch {
			case errors.Is(err, corestore.ErrPhysicalAuthorityMissing):
			case err != nil:
				return 0, maintenance.GCReport{}, FromStoreError(err)
			case physical.Kind == "loose":
				files.ReclaimableBytes += physical.StoredBytes
			default:
				files.PendingPackedBlobs++
				files.PendingPackedBytes += physical.StoredBytes
			}
		}
		return count, files, nil
	}
	report, err := maintenance.PurgeDerivatives(ctx, d.Store, d.Blobs, processingstore.PurgeRequest{Operator: true})
	if err != nil {
		return 0, maintenance.GCReport{}, FromStoreError(err)
	}
	return report.Purge.RemovedBuilds, report.Physical, nil
}

// runGC ports cmd/gc.go's semantics: candidates from row reachability,
// untracked files from a shard scan (safe under the maintenance gate — no
// concurrent ingest can be mid-write), files removed before rows so a crash
// leaves reconcilable row-without-file state, never the reverse.
func runGC(ctx context.Context, d Deps, run bool) (GCReport, error) {
	report := GCReport{Run: run}
	loose, err := d.Blobs.ListDetailed(ctx)
	if err != nil {
		return GCReport{}, FromStoreError(err)
	}
	unreachable, err := d.Store.UnreachableBlobs(ctx)
	if err != nil {
		return GCReport{}, FromStoreError(err)
	}
	unreachableHashes := make(map[string]struct{}, len(unreachable))
	for _, candidate := range unreachable {
		unreachableHashes[candidate.Hash] = struct{}{}
	}
	initiallyUntracked := make(map[string]struct{})
	initiallyLogical := make(map[string]struct{})
	for hash, inventory := range loose {
		recorded, recordErr := d.Store.HasPrimaryLooseAuthority(ctx, hash)
		if recordErr != nil {
			return GCReport{}, FromStoreError(recordErr)
		}
		if !recorded {
			initiallyUntracked[hash] = struct{}{}
			logical, logicalErr := d.Store.HasBlob(ctx, hash)
			if logicalErr != nil {
				return GCReport{}, FromStoreError(logicalErr)
			}
			if logical {
				initiallyLogical[hash] = struct{}{}
			}
			report.UntrackedFiles += inventory.Files
			report.ReclaimableBytes += inventory.StoredBytes
			continue
		}
		if _, candidate := unreachableHashes[hash]; !candidate {
			continue
		}
		physical, physicalErr := d.Store.PhysicalContent(ctx, hash)
		if physicalErr != nil &&
			!errors.Is(physicalErr, corestore.ErrPhysicalAuthorityMissing) {
			return GCReport{}, FromStoreError(physicalErr)
		}
		if physicalErr != nil || physical.Kind != "loose" {
			report.UntrackedFiles += inventory.Files
			report.ReclaimableBytes += inventory.StoredBytes
			continue
		}
		// Shared bounded GC already accounts for the catalog-authorized loose
		// representation. Reconcile its indexed byte count to physical reality
		// and count any second canonical representation as an interrupted-write
		// orphan without double-counting the authoritative file.
		report.ReclaimableBytes += inventory.StoredBytes - physical.StoredBytes
		if inventory.Files > 1 {
			report.UntrackedFiles += inventory.Files - 1
		}
	}
	var cursor string
	for {
		page, err := maintenance.GarbageCollect(ctx, d.Store, d.Blobs,
			maintenance.GCOptions{
				Budget: maintenance.MaintenanceBudget{
					MaxObjects: maintenance.DefaultMaintenanceMaxObjects, Cursor: cursor,
				},
				DryRun: !run,
			})
		if err != nil {
			return GCReport{}, FromStoreError(err)
		}
		report.CandidateBlobs += page.CandidateBlobs
		report.UntrackedFiles += page.UntrackedFiles
		report.ReclaimableBytes += page.ReclaimableBytes
		report.PendingPackedBlobs += page.PendingPackedBlobs
		report.PendingPackedBytes += page.PendingPackedBytes
		report.ReclaimedFiles += page.ReclaimedFiles
		report.RemovedBlobs += page.RemovedBlobs
		report.Removed += page.Removed
		if !page.More {
			break
		}
		if page.NextCursor == "" {
			return GCReport{}, NewError(http.StatusInternalServerError, "internal",
				"gc made no resumable progress")
		}
		cursor = page.NextCursor
	}
	if !run {
		return report, nil
	}

	// Shared GC removes authoritative loose content before deleting its row.
	// A second full daemon-only scan therefore sees only pre-existing orphans
	// and loose copies whose packed-authority row was just removed. This order
	// prevents double-counting ordinary loose-authoritative candidates.
	remaining, err := d.Blobs.ListDetailed(ctx)
	if err != nil {
		return GCReport{}, FromStoreError(err)
	}
	for hash, inventory := range remaining {
		recorded, recordErr := d.Store.HasPrimaryLooseAuthority(ctx, hash)
		if recordErr != nil {
			return GCReport{}, FromStoreError(recordErr)
		}
		if recorded {
			continue
		}
		if removeErr := d.Blobs.Remove(hash); removeErr != nil &&
			!errors.Is(removeErr, fs.ErrNotExist) {
			return GCReport{}, FromStoreError(removeErr)
		}
		report.ReclaimedFiles += inventory.Files
		if _, wasUntracked := initiallyUntracked[hash]; wasUntracked {
			_, wasLogical := initiallyLogical[hash]
			if !wasLogical {
				report.Removed++
				continue
			}
			logical, logicalErr := d.Store.HasBlob(ctx, hash)
			if logicalErr != nil {
				return GCReport{}, FromStoreError(logicalErr)
			}
			if logical {
				report.Removed++
			}
		}
	}
	return report, nil
}

func runVerify(ctx context.Context, d Deps) (VerifyReport, error) {
	var report VerifyReport
	if err := d.Store.ValidateMetadata(ctx); err != nil {
		if ctx.Err() != nil {
			return VerifyReport{}, NewError(http.StatusInternalServerError, "internal",
				fmt.Sprintf("verify interrupted: %v", ctx.Err()))
		}
		report.MetadataProblems = append(report.MetadataProblems, err.Error())
	}
	verifyPage := d.VerifyPage
	if verifyPage == nil {
		verifyPage = maintenance.Verify
	}
	var cursor string
	for {
		page, err := verifyPage(ctx, d.Store, d.Blobs,
			maintenance.VerifyOptions{Budget: maintenance.MaintenanceBudget{
				MaxObjects: maintenance.DefaultMaintenanceMaxObjects, Cursor: cursor,
			}})
		if err != nil {
			if ctx.Err() != nil {
				return VerifyReport{}, NewError(http.StatusInternalServerError, "internal",
					fmt.Sprintf("verify interrupted: %v", ctx.Err()))
			}
			report.MetadataProblems = append(report.MetadataProblems, err.Error())
			return report, nil
		}
		report.OK += page.OK
		report.MetadataProblems = append(report.MetadataProblems, page.MetadataProblems...)
		for _, problem := range page.Problems {
			report.Problems = append(report.Problems,
				VerifyProblem{
					Hash: problem.Hash, StoreID: problem.StoreID,
					Problem: problem.Problem,
				})
		}
		if !page.More {
			return report, nil
		}
		if page.NextCursor == "" {
			return VerifyReport{}, NewError(http.StatusInternalServerError, "internal",
				"verify made no resumable progress")
		}
		cursor = page.NextCursor
	}
}
