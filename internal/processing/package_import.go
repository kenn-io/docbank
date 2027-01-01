package processing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/ingest"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/loadfile"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
)

const (
	packageFileBatchSize           = 32
	packageStateAvailable          = "available"
	packageDirectionReceived       = "received"
	packageLabelProvenanceAssigned = "assigned"
)

// PackageImportConfig binds the background worker to one daemon-owned vault.
type PackageImportConfig struct {
	Catalog       *store.Store
	Blobs         *blob.Store
	Mutate        func(context.Context, func() error) error
	Owner         string
	LeaseDuration time.Duration
	IdleDelay     time.Duration
	OpenContainer func(context.Context, string, string) (io.ReaderAt, int64, error)
}

type PackageImportWorker struct {
	cfg PackageImportConfig
}

var (
	errPackageSuppliedText  = errors.New("package supplied-text publication failed")
	errPackageSourceChanged = fmt.Errorf("package source changed after preflight: %w", querystore.ErrPackageConflict)
)

type packageImportWork struct {
	SourceKind        string `json:"source_kind"`
	SourceLocator     string `json:"source_locator"`
	Into              string `json:"into"`
	Total             int    `json:"total"`
	AcceptPartial     bool   `json:"accept_partial"`
	IndexSuppliedText bool   `json:"index_supplied_text"`
}

type packageImportReceiptData struct {
	Member *querystore.CollectionSnapshotMember `json:"member,omitzero"`
	Gaps   []string                             `json:"gaps"`
}

type packageImageFile struct {
	Image loadfile.ImageRef
	File  loadfile.FileRef
}

func NewPackageImportWorker(cfg PackageImportConfig) (*PackageImportWorker, error) {
	if cfg.Catalog == nil || cfg.Blobs == nil || cfg.Owner == "" || len(cfg.Owner) > 256 {
		return nil, errors.New("package import worker requires a catalog, blobs, and owner")
	}
	if cfg.LeaseDuration == 0 {
		cfg.LeaseDuration = 5 * time.Minute
	}
	if cfg.IdleDelay == 0 {
		cfg.IdleDelay = time.Second
	}
	if cfg.LeaseDuration < time.Second || cfg.LeaseDuration > time.Hour || cfg.IdleDelay < time.Millisecond {
		return nil, errors.New("invalid package import worker timing")
	}
	if cfg.Mutate == nil {
		cfg.Mutate = func(_ context.Context, fn func() error) error { return fn() }
	}
	return &PackageImportWorker{cfg: cfg}, nil
}

func (w *PackageImportWorker) Run(ctx context.Context) error {
	jobs.ReportBusy(ctx, false)
	delay := w.cfg.IdleDelay
	// found records whether any job since the last idle wait was processed.
	found := false
	for {
		more, err := w.ProcessOnce(ctx)
		if err != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil {
			jobs.ReportError(ctx, nil)
			delay = w.cfg.IdleDelay
			found = found || more
		}
		if err != nil || !more {
			var waitErr error
			if err != nil {
				jobs.ReportErrorSummary(ctx, err, "Last package import attempt failed.")
				waitErr = jobs.Wait(ctx, delay)
			} else {
				waitErr = jobs.Idle(ctx, delay, found)
				found = false
			}
			if waitErr != nil {
				return ctx.Err()
			}
		}
		if err != nil {
			// A released job is claimable again immediately; a persistent source or
			// storage fault must not re-extract the package once a second forever.
			delay = min(delay*2, w.cfg.LeaseDuration)
		}
	}
}

// ProcessOnce claims at most one admitted job. Failed local work releases its
// lease so a subsequent claim can resume from the last committed record.
func (w *PackageImportWorker) ProcessOnce(ctx context.Context) (more bool, err error) {
	var job productionstore.PackageImportJob
	err = w.cfg.Mutate(ctx, func() error {
		var claimErr error
		job, claimErr = w.cfg.Catalog.ClaimPackageImportJob(ctx, w.cfg.Owner, w.cfg.LeaseDuration)
		return claimErr
	})
	if errors.Is(err, corestore.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		w.cfg.Catalog.RememberPackageImportFailure(job, packageImportFailureCode(err))
		return false, err
	}
	jobs.ReportBusy(ctx, true)
	defer jobs.ReportBusy(ctx, false)
	defer func() {
		if err != nil {
			failureCode := packageImportFailureCode(err)
			if ctx.Err() != nil {
				failureCode = ""
			}
			releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			releaseErr := w.cfg.Mutate(releaseCtx, func() error {
				_, releaseErr := w.cfg.Catalog.ReleasePackageImportJob(releaseCtx, job.ID, job.Epoch, job.Token, failureCode)
				return releaseErr
			})
			if releaseErr != nil && !errors.Is(releaseErr, querystore.ErrPackageConflict) {
				if failureCode != "" && mediaDiskFull(releaseErr) {
					failureCode = productionstore.PackageImportStorageFull
				}
				w.cfg.Catalog.RememberPackageImportFailure(job, failureCode)
				err = errors.Join(err, releaseErr)
			}
		}
	}()
	claimCtx, cancel := context.WithCancel(ctx)
	renewed := make(chan error, 1)
	go func() {
		renewed <- w.keepPackageImportLease(claimCtx, job, cancel)
	}()
	err = w.processClaim(claimCtx, job)
	cancel()
	if renewErr := <-renewed; renewErr != nil && !errors.Is(renewErr, context.Canceled) {
		err = errors.Join(err, renewErr)
	}
	if err != nil && ctx.Err() == nil && terminalPackageImportError(err) {
		var failureCode string
		if errors.Is(err, errPackageSourceChanged) {
			failureCode = productionstore.PackageImportSourceChanged
		}
		finishCtx, finishCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		finishErr := w.cfg.Mutate(finishCtx, func() error {
			_, failErr := w.cfg.Catalog.FinishPackageImportJob(finishCtx, job.ID, job.Epoch, job.Token, "failed", failureCode, "", nil)
			return failErr
		})
		finishCancel()
		if finishErr != nil && !errors.Is(finishErr, querystore.ErrPackageConflict) {
			err = errors.Join(err, finishErr)
		}
	}
	return true, err
}

func packageImportFailureCode(err error) string {
	if mediaDiskFull(err) {
		return productionstore.PackageImportStorageFull
	}
	return productionstore.PackageImportAttemptFailed
}

func terminalPackageImportError(err error) bool {
	return errors.Is(err, querystore.ErrPackageConflict) || errors.Is(err, loadfile.ErrLoadfileLimit) ||
		errors.Is(err, loadfile.ErrMalformedInput) || errors.Is(err, loadfile.ErrUnsafeReference) ||
		errors.Is(err, corestore.ErrMailboxConflict) || errors.Is(err, corestore.ErrNotFound) ||
		errors.Is(err, corestore.ErrNotDir) || errors.Is(err, errPackageSuppliedText)
}

func (w *PackageImportWorker) keepPackageImportLease(ctx context.Context,
	job productionstore.PackageImportJob, cancel context.CancelFunc,
) error {
	interval := max(w.cfg.LeaseDuration/3, 100*time.Millisecond)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if err := w.cfg.Mutate(ctx, func() error {
				_, err := w.cfg.Catalog.RenewPackageImportJob(ctx, job.ID, job.Epoch, job.Token, w.cfg.LeaseDuration)
				return err
			}); err != nil {
				cancel()
				return err
			}
		}
	}
}

func (w *PackageImportWorker) processClaim(ctx context.Context, job productionstore.PackageImportJob) (retErr error) {
	pkg, err := w.cfg.Catalog.Package(ctx, job.PackageID)
	if err != nil {
		return err
	}
	if pkg.Direction != packageDirectionReceived || pkg.State != "importing" || pkg.IngestID == "" {
		return querystore.ErrPackageConflict
	}
	var work packageImportWork
	if err := json.Unmarshal(job.JobJSON, &work, json.RejectUnknownMembers(true)); err != nil {
		return fmt.Errorf("decode admitted package work: %w", err)
	}
	if work.SourceLocator == "" || (work.SourceKind != "root" && work.SourceKind != "container") {
		return querystore.ErrPackageConflict
	}
	manifest, err := w.loadManifest(ctx, pkg)
	if err != nil {
		return err
	}
	if work.Total < 1 || work.Total > 100_000 || work.Total != len(manifest.Records) {
		return querystore.ErrPackageConflict
	}
	var profile loadfile.Profile
	if err := json.Unmarshal([]byte(pkg.ProfileJSON), &profile); err != nil {
		return fmt.Errorf("decode confirmed package profile: %w", err)
	}
	into := work.Into
	if into == "" {
		into = "/"
	}
	destination, err := w.cfg.Catalog.NodeByPath(ctx, into)
	if err != nil {
		return err
	}
	if !destination.IsDir() {
		return corestore.ErrNotDir
	}
	root, cleanup, err := w.sourceRoot(ctx, job.Owner, work)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, cleanup()) }()
	resolver, err := loadfile.NewResolver(ctx, root, manifest.Mapping.VolumeRoots)
	if err != nil {
		if errors.Is(err, loadfile.ErrUnsafeReference) || errors.Is(err, loadfile.ErrLoadfileLimit) {
			return fmt.Errorf("package source unavailable: %w", errors.Join(errPackageSourceChanged, err))
		}
		return err
	}
	defer func() { _ = resolver.Close() }()
	if err := verifyPackageVolumes(pkg, manifest, resolver, !work.AcceptPartial); err != nil {
		return err
	}
	if !work.AcceptPartial && !packageManifestComplete(manifest) {
		return fmt.Errorf("package declares missing files and the import did not accept gaps: %w", querystore.ErrPackageConflict)
	}
	run, err := w.cfg.Catalog.PackageIngestRun(ctx, pkg.PackageID)
	if err != nil {
		return err
	}
	volumes := make(map[string]loadfile.Volume, len(manifest.Volumes))
	for _, volume := range manifest.Volumes {
		volumes[volume.Name] = volume
	}
	for _, ref := range manifest.Files {
		if work.AcceptPartial && ref.Role != "raw_load_file" {
			continue
		}
		volume, ok := volumes[ref.Volume]
		if !ok {
			return querystore.ErrPackageConflict
		}
		if err := verifyPackageInputFile(ctx, resolver, volume, ref); err != nil {
			return err
		}
	}
	pagesByDocument, err := packageImageFiles(manifest)
	if err != nil {
		return err
	}
	keys := make(map[string]string, len(manifest.Records))
	for _, record := range manifest.Records {
		key, keyErr := productionstore.PackageRecordKey(record.LoadFile, record.RowOrdinal, record.DocID)
		if keyErr != nil || keys[record.DocID] != "" {
			return querystore.ErrPackageConflict
		}
		keys[record.DocID] = key
	}
	familyIDs, err := packageFamilyIDs(pkg.PackageID, manifest.Records, keys, nil)
	if err != nil {
		return err
	}
	var packageDir corestore.Node
	if err := w.cfg.Mutate(ctx, func() error {
		var dirErr error
		packageDir, dirErr = w.cfg.Catalog.EnsureDir(ctx, destination.ID, pkg.PackageID)
		return dirErr
	}); err != nil {
		return err
	}
	var stager *packageStager
	var inputs [][]packageFileInput
	committed, gaps := 0, 0
	committedDocuments := make(map[string]bool, len(manifest.Records))
	for index, record := range manifest.Records {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := w.cfg.Mutate(ctx, func() error {
			_, err := w.cfg.Catalog.RenewPackageImportJob(ctx, job.ID, job.Epoch, job.Token, w.cfg.LeaseDuration)
			return err
		}); err != nil {
			return err
		}
		key := keys[record.DocID]
		occurrence := productionstore.PackageOccurrenceID(pkg.PackageID, key)
		receipt, err := w.cfg.Catalog.PackageImportHead(ctx, pkg.PackageID, key)
		if errors.Is(err, corestore.ErrNotFound) {
			// Receipts form a prefix. Queue the remaining files in the order importRecord consumes them.
			if stager == nil {
				stager = &packageStager{worker: w, job: job, run: run, resolver: resolver, volumes: volumes, destination: packageDir}
				inputs = make([][]packageFileInput, len(manifest.Records))
				for i := index; i < len(manifest.Records); i++ {
					r := manifest.Records[i]
					id := productionstore.PackageOccurrenceID(pkg.PackageID, keys[r.DocID])
					inputs[i] = stager.enqueue(id, r, pagesByDocument[r.DocID])
				}
			}
			receipt, err = w.importRecord(ctx, job, pkg, stager, inputs[index],
				record, manifest.Mapping, pagesByDocument[record.DocID], index, key, occurrence,
				keys, familyIDs[record.DocID], work.AcceptPartial, work.IndexSuppliedText, profile.Encoding)
		}
		if err != nil {
			return err
		}
		var data packageImportReceiptData
		if err := json.Unmarshal(receipt.ReceiptJSON, &data); err != nil {
			return fmt.Errorf("decode committed package receipt: %w", err)
		}
		gaps += len(data.Gaps)
		if receipt.State == "committed" {
			if data.Member == nil || data.Member.OccurrenceID != occurrence ||
				data.Member.ContentVersionID != receipt.ContentVersionID {
				return querystore.ErrPackageConflict
			}
			if err := w.ensureCustodian(ctx, pkg.PackageID, key, occurrence, record, manifest.Mapping); err != nil {
				return err
			}
			_, assigned := packageRecordLabels(pkg.PackageID, occurrence, receipt.ContentVersionID, record)
			pageProvenance, pageLabelSet := packagePageLabelAuthority(record, pagesByDocument[record.DocID])
			if pageProvenance == packageLabelProvenanceAssigned {
				assigned = append(assigned, packagePageLabels(pkg.PackageID, occurrence, receipt.ContentVersionID,
					pageProvenance, pageLabelSet, pagesByDocument[record.DocID])...)
			}
			if len(assigned) > 0 {
				if err := w.cfg.Mutate(ctx, func() error {
					return w.cfg.Catalog.AssignPackageLabels(ctx, pkg.PackageID, occurrence,
						receipt.ContentVersionID, assigned)
				}); err != nil {
					return err
				}
			}
			committed++
			committedDocuments[record.DocID] = true
		} else if len(data.Gaps) == 0 {
			gaps++
		}
	}
	// A record without a document is one whose row declares no file, or, in a
	// partial import, one whose files are gone. A strict import has already
	// refused a missing declared file.
	if committed == 0 {
		return querystore.ErrPackageConflict
	}
	familyIDs, err = packageFamilyIDs(pkg.PackageID, manifest.Records, keys, committedDocuments)
	if err != nil {
		return err
	}
	spool, err := os.CreateTemp("", "docbank-package-members-*.jsonl")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(spool.Name()); _ = spool.Close() }()
	recordsByDocument := make(map[string]loadfile.Record, len(manifest.Records))
	for _, record := range manifest.Records {
		recordsByDocument[record.DocID] = record
	}
	ordinal := 0
	familyOrder := make(map[string]int)
	for _, record := range manifest.Records {
		if !committedDocuments[record.DocID] {
			continue
		}
		receipt, err := w.cfg.Catalog.PackageImportHead(ctx, pkg.PackageID, keys[record.DocID])
		if err != nil {
			return err
		}
		var data packageImportReceiptData
		if err := json.Unmarshal(receipt.ReceiptJSON, &data); err != nil || data.Member == nil {
			return querystore.ErrPackageConflict
		}
		member := *data.Member
		if err := normalizeCommittedPackageFamily(&member, record, recordsByDocument,
			committedDocuments, keys, pkg.PackageID); err != nil {
			return err
		}
		member.FamilyID = familyIDs[record.DocID]
		member.SourceCollectionIDs = []string{pkg.IngestID}
		ordinal++
		member.Ordinal = ordinal
		familyOrder[member.FamilyID]++
		member.FamilyOrder = familyOrder[member.FamilyID]
		encoded, err := canonical.Marshal(&member)
		if err != nil {
			return err
		}
		if _, err := spool.Write(append(encoded, '\n')); err != nil {
			return err
		}
	}
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		return err
	}
	snapshotID := packageImportSnapshotID(pkg.PackageID)
	state := "complete"
	if gaps > 0 {
		state = "partial"
	}
	return w.cfg.Mutate(ctx, func() error {
		_, finishErr := w.cfg.Catalog.FinishPackageImportJob(ctx, job.ID, job.Epoch, job.Token, state, "", snapshotID, spool)
		return finishErr
	})
}

func (w *PackageImportWorker) loadManifest(ctx context.Context, pkg productionstore.Package) (loadfile.Manifest, error) {
	stream, size, err := w.cfg.Blobs.OpenStreamContext(ctx, pkg.ManifestBlobSHA256)
	if err != nil {
		return loadfile.Manifest{}, err
	}
	if size <= 0 || size > 512<<20 {
		return loadfile.Manifest{}, errors.Join(loadfile.ErrLoadfileLimit, stream.Close())
	}
	manifest, readErr := loadfile.ReadManifestJSONL(stream, pkg.ManifestSHA256)
	if err := errors.Join(readErr, stream.Close()); err != nil {
		return loadfile.Manifest{}, err
	}
	if manifest.ProfileSHA256 != pkg.ProfileSHA256 || manifest.MappingSHA256 != pkg.MappingSHA256 {
		return loadfile.Manifest{}, querystore.ErrPackageConflict
	}
	return manifest, nil
}

func (w *PackageImportWorker) sourceRoot(ctx context.Context, owner string, work packageImportWork) (string, func() error, error) {
	if work.SourceKind == "root" {
		return work.SourceLocator, func() error { return nil }, nil
	}
	if w.cfg.OpenContainer == nil {
		return "", nil, corestore.ErrMailboxConflict
	}
	reader, size, err := w.cfg.OpenContainer(ctx, owner, work.SourceLocator)
	if err != nil {
		return "", nil, err
	}
	root, err := loadfile.ExtractZIP(ctx, reader, size)
	if err != nil {
		return "", nil, err
	}
	return root, func() error { return loadfile.RemoveExtractedZIP(root) }, nil
}

// verifyPackageVolumes compares the admitted volume bindings with the live
// source. A strict import also requires the source root inventory to match the
// preflight digest; a partial import tolerates files that vanished after
// preflight and records them as gaps.
func verifyPackageVolumes(pkg productionstore.Package, manifest loadfile.Manifest, resolver *loadfile.Resolver, strict bool) error {
	if len(pkg.Volumes) != len(manifest.Volumes) {
		return querystore.ErrPackageConflict
	}
	rootDigest, err := resolver.RootDigest()
	if err != nil {
		return err
	}
	for index, volume := range manifest.Volumes {
		bound := pkg.Volumes[index]
		mapped := volume.DeclaredRoot
		if override := manifest.Mapping.VolumeRoots[volume.Name]; override != "" {
			mapped = override
		}
		if bound.Ordinal != volume.Ordinal || bound.VolumeName != volume.Name ||
			bound.DeclaredRoot != volume.DeclaredRoot || bound.MappedRoot != mapped {
			return querystore.ErrPackageConflict
		}
		if !strict {
			continue
		}
		binding, err := productionstore.PackageVolumeRootBinding(rootDigest, mapped)
		if err != nil {
			return err
		}
		if binding != bound.ResolvedRootSHA256 {
			return fmt.Errorf("package source root %s: %w", volume.Name, errPackageSourceChanged)
		}
	}
	return nil
}

func packageManifestComplete(manifest loadfile.Manifest) bool {
	for _, ref := range manifest.Files {
		if ref.Status != "available" {
			return false
		}
	}
	for _, record := range manifest.Records {
		for _, ref := range record.Files {
			if ref.Status != "available" {
				return false
			}
		}
	}
	return true
}

func packageImageFiles(manifest loadfile.Manifest) (map[string][]packageImageFile, error) {
	type fileKey struct{ volume, relPath string }
	verified := make(map[fileKey]loadfile.FileRef)
	for _, ref := range manifest.Files {
		if ref.Role == "page_image" {
			key := fileKey{ref.Volume, ref.RelPath}
			if previous, exists := verified[key]; exists && previous != ref {
				return nil, querystore.ErrPackageConflict
			}
			verified[key] = ref
		}
	}
	producedByDocument := make(map[string]map[fileKey]loadfile.FileRef, len(manifest.Records))
	for _, record := range manifest.Records {
		produced := make(map[fileKey]loadfile.FileRef)
		for _, ref := range record.Files {
			if ref.Role == "produced_pdf" {
				produced[fileKey{ref.Volume, ref.RelPath}] = ref
			}
		}
		producedByDocument[record.DocID] = produced
	}
	documents := loadfile.PageMapDocuments(manifest.Records, manifest.Images)
	pages := make(map[string][]packageImageFile)
	document := ""
	for _, image := range manifest.Images {
		if image.DocumentBreak {
			document = ""
			if matches := documents[image.ImageKey]; len(matches) == 1 {
				document = manifest.Records[matches[0]].DocID
			}
		}
		if document == "" || image.PageOrdinal < 1 {
			return nil, querystore.ErrPackageConflict
		}
		key := fileKey{image.Volume, image.RelPath}
		ref, ok := producedByDocument[document][key]
		if !ok {
			ref, ok = verified[key]
		}
		if !ok {
			return nil, querystore.ErrPackageConflict
		}
		pages[document] = append(pages[document], packageImageFile{Image: image, File: ref})
	}
	return pages, nil
}

// packageFamilyIDs joins parent trees named by the same group without adding
// parent edges. A nil committed set includes every declared record.
func packageFamilyIDs(packageID string, records []loadfile.Record, keys map[string]string, committed map[string]bool) (map[string]string, error) {
	parents := make(map[string]string, len(records))
	for _, record := range records {
		parents[record.DocID] = record.Family.ParentDocID
	}
	roots := make(map[string]string, len(records))
	representatives := make(map[string]string)
	for _, record := range records {
		if committed != nil && !committed[record.DocID] {
			continue
		}
		root := record.DocID
		seen := make(map[string]bool)
		for ancestor := record.DocID; parents[ancestor] != ""; {
			if seen[ancestor] || keys[parents[ancestor]] == "" {
				return nil, querystore.ErrPackageConflict
			}
			seen[ancestor] = true
			ancestor = parents[ancestor]
			if committed == nil || committed[ancestor] {
				root = ancestor
			}
		}
		roots[record.DocID] = root
		representatives[root] = root
	}
	resolve := func(root string) string {
		for representatives[root] != root {
			representatives[root] = representatives[representatives[root]]
			root = representatives[root]
		}
		return root
	}
	groups := make(map[string]string)
	for _, record := range records {
		if roots[record.DocID] == "" || record.Family.GroupID == "" {
			continue
		}
		root := resolve(roots[record.DocID])
		if previous := groups[record.Family.GroupID]; previous != "" {
			representatives[root] = resolve(previous)
		} else {
			groups[record.Family.GroupID] = root
		}
	}
	result := make(map[string]string, len(roots))
	for document, root := range roots {
		result[document] = productionstore.PackageOccurrenceID(packageID, keys[resolve(root)])
	}
	return result, nil
}

func normalizeCommittedPackageFamily(member *querystore.CollectionSnapshotMember, record loadfile.Record,
	records map[string]loadfile.Record, committed map[string]bool, keys map[string]string, packageID string,
) error {
	member.ParentOccurrenceID = ""
	seen := map[string]bool{record.DocID: true}
	for ancestorID := record.Family.ParentDocID; ancestorID != ""; {
		if seen[ancestorID] || keys[ancestorID] == "" {
			return querystore.ErrPackageConflict
		}
		seen[ancestorID] = true
		if committed[ancestorID] {
			occurrence := productionstore.PackageOccurrenceID(packageID, keys[ancestorID])
			if member.ParentOccurrenceID == "" {
				member.ParentOccurrenceID = occurrence
			}
		}
		ancestor, ok := records[ancestorID]
		if !ok {
			return querystore.ErrPackageConflict
		}
		ancestorID = ancestor.Family.ParentDocID
	}
	return nil
}

// packageSizeChanged marks the resolver's size-change rejection, the only
// malformed-input error Open and Close can return, as a changed package source.
func packageSizeChanged(err error) error {
	if errors.Is(err, loadfile.ErrMalformedInput) {
		return errors.Join(errPackageSourceChanged, err)
	}
	return err
}

func verifyPackageInputFile(ctx context.Context, resolver *loadfile.Resolver,
	volume loadfile.Volume, ref loadfile.FileRef,
) error {
	if ref.Status != packageStateAvailable || !canonical.IsSHA256Hex(ref.SHA256) || ref.Size < 0 {
		return querystore.ErrPackageConflict
	}
	source, err := resolver.Open(volume, ref.RelPath)
	if err != nil {
		return fmt.Errorf("open admitted package file: %w", errPackageSourceChanged)
	}
	digest := sha256.New()
	count, readErr := io.Copy(digest, mediaContextReader{ctx: ctx, r: source})
	closeErr := packageSizeChanged(source.Close())
	if err := errors.Join(readErr, closeErr, ctx.Err()); err != nil {
		return err
	}
	if count != ref.Size || hex.EncodeToString(digest.Sum(nil)) != ref.SHA256 {
		return errPackageSourceChanged
	}
	return nil
}

func packageImportSnapshotID(packageID string) string {
	sum := sha256.Sum256([]byte("package-import-snapshot/v1/" + packageID))
	var id uuid.UUID
	copy(id[:], sum[:16])
	id[6] = (id[6] & 0x0f) | 0x40
	id[8] = (id[8] & 0x3f) | 0x80
	return id.String()
}

// indexPackageSuppliedText returns one gap for each text file it cannot index.
func (w *PackageImportWorker) indexPackageSuppliedText(ctx context.Context, packageID,
	occurrenceID, encoding string, record loadfile.Record, member *querystore.CollectionSnapshotMember,
) ([]string, error) {
	var gaps []string
	for index := range member.Representations {
		rep := &member.Representations[index]
		if rep.Role != "supplied_text" || rep.Status != packageStateAvailable {
			continue
		}
		if rep.ContentVersionID == "" {
			return nil, querystore.ErrPackageConflict
		}
		sourceVersion, err := w.cfg.Catalog.ContentVersionByID(ctx, member.ContentVersionID)
		if err != nil {
			return nil, err
		}
		textVersion, err := w.cfg.Catalog.ContentVersionByID(ctx, rep.ContentVersionID)
		if err != nil {
			return nil, err
		}
		var generation string
		if err := w.cfg.Mutate(ctx, func() error {
			var publishErr error
			generation, publishErr = PublishPackageSuppliedText(ctx, w.cfg.Catalog, w.cfg.Blobs,
				packageID, occurrenceID, sourceVersion, textVersion, encoding)
			return publishErr
		}); err != nil {
			if errors.Is(err, errSuppliedTextUnindexed) {
				// A representation's ordinal is its file's position in the record.
				ref := record.Files[rep.Ordinal]
				gaps = append(gaps, fmt.Sprintf("%s/%s: %v", ref.Volume, ref.RelPath, err))
				continue
			}
			if errors.Is(err, photostore.ErrLexicalGenerationStale) {
				return nil, err
			}
			return nil, fmt.Errorf("%w: %w", errPackageSuppliedText, err)
		}
		if generation == "" {
			return nil, querystore.ErrPackageConflict
		}
		rep.TextAuthority = "supplied"
		rep.LexicalGenerationID = generation
	}
	return gaps, nil
}

func (w *PackageImportWorker) importRecord(ctx context.Context, job productionstore.PackageImportJob, pkg productionstore.Package,
	stager *packageStager, files []packageFileInput, record loadfile.Record, mapping loadfile.Mapping, pages []packageImageFile, ordinal int, key, occurrence string,
	keys map[string]string, familyID string, acceptPartial, indexSuppliedText bool, encoding string,
) (productionstore.PackageImportReceipt, error) {
	raw, err := canonical.Marshal(record)
	if err != nil {
		return productionstore.PackageImportReceipt{}, err
	}
	if len(raw) > 1<<20 {
		return productionstore.PackageImportReceipt{}, loadfile.ErrLoadfileLimit
	}
	frozenFields := frozenPackageFields(record, mapping)
	frozenJSON, err := canonical.Marshal(frozenFields)
	if err != nil {
		return productionstore.PackageImportReceipt{}, err
	}
	recordRow := productionstore.PackageRecordRow{PackageID: pkg.PackageID, RowID: key,
		LoadFile: record.LoadFile, RowOrdinal: record.RowOrdinal, OccurrenceID: occurrence,
		RawJSON: raw, RawSHA256: renditionBytesSHA256(raw), Sensitive: packageRowSensitive(frozenFields)}
	member := querystore.CollectionSnapshotMember{Ordinal: ordinal + 1, OccurrenceID: occurrence,
		FamilyID: familyID, DisplayName: record.DocID,
		FrozenFieldsJSON: string(frozenJSON), DocumentKind: "file"}
	if record.Family.ParentDocID != "" {
		parentKey := keys[record.Family.ParentDocID]
		if parentKey == "" {
			return productionstore.PackageImportReceipt{}, querystore.ErrPackageConflict
		}
		member.ParentOccurrenceID = productionstore.PackageOccurrenceID(pkg.PackageID, parentKey)
	}
	var gaps []string
	hasNative := false
	stager.pdfs = make(map[string]corestore.ContentWriteReceipt)
	for i := range files {
		input := &files[i]
		ref := *input.ref
		representation := querystore.CollectionSnapshotRepresentation{OccurrenceID: occurrence,
			Role: ref.Role, Ordinal: input.ordinal, Status: "omitted", TextAuthority: "none",
			VerifiedPageCount: ref.VerifiedPageCount}
		if input.page != nil {
			representation.Role = "page_image"
			representation.PageNumber = input.page.Image.PageOrdinal
			representation.VerifiedPageCount = 0
		} else if ref.Role == "" {
			return productionstore.PackageImportReceipt{}, querystore.ErrPackageConflict
		}
		if ref.Status == "missing" {
			representation.Status = "missing"
			gaps = append(gaps, ref.Volume+"/"+ref.RelPath)
		} else if ref.Status == packageStateAvailable {
			staged, absent, stageErr := stager.next(ctx)
			if stageErr != nil {
				return productionstore.PackageImportReceipt{}, stageErr
			}
			if absent {
				representation.Status = "missing"
				gaps = append(gaps, ref.Volume+"/"+ref.RelPath)
			} else {
				representation.Status = packageStateAvailable
				representation.ContentVersionID = staged.Version.ID
				representation.BlobSHA256 = staged.Version.BlobHash
				representation.Size = staged.Version.Size
				representation.MediaType = staged.Version.MimeType
				if member.ContentVersionID == "" || representation.Role == "produced_pdf" && ref.VerifiedPageCount > 0 ||
					representation.Role == "native" && !hasNative && member.SourcePageCount == 0 {
					hasNative = representation.Role == "native"
					member.NodeID = staged.Node.ID
					member.ContentVersionID = staged.Version.ID
					member.BlobSHA256 = staged.Version.BlobHash
					member.Size = staged.Version.Size
					member.DocumentKind = packageImportDocumentKind(ref)
					if input.page != nil {
						member.DocumentKind = "image"
					} else if ref.VerifiedPageCount > 0 && member.DocumentKind == "pdf" {
						member.SourcePageCount = ref.VerifiedPageCount
						member.SelectedPDFSHA256 = staged.Version.BlobHash
					}
				}
			}
		} else if ref.Status != "" {
			representation.Status = "unavailable"
			gaps = append(gaps, ref.Volume+"/"+ref.RelPath)
		}
		member.Representations = append(member.Representations, representation)
	}
	for _, role := range []string{"native", "produced_pdf", "supplied_text", "page_image"} {
		found := false
		for _, rep := range member.Representations {
			if rep.Role == role {
				found = true
				break
			}
		}
		if !found {
			member.Representations = append(member.Representations,
				querystore.CollectionSnapshotRepresentation{OccurrenceID: occurrence, Role: role,
					Status: "omitted", TextAuthority: "none"})
		}
	}
	if len(gaps) > 0 && !acceptPartial {
		return productionstore.PackageImportReceipt{}, fmt.Errorf("package record %s has missing declared files: %w", record.DocID, errPackageSourceChanged)
	}
	for i, input := range files {
		if input.ref.PasswordLocked && member.Representations[i].Status == packageStateAvailable {
			gaps = append(gaps, input.ref.PasswordLockedDetail())
		}
	}
	state := "committed"
	var contentVersionID string
	var frozen *querystore.CollectionSnapshotMember
	if member.ContentVersionID != "" {
		contentVersionID = member.ContentVersionID
		if indexSuppliedText {
			unindexed, err := w.indexPackageSuppliedText(ctx, pkg.PackageID, occurrence, encoding, record, &member)
			if err != nil {
				return productionstore.PackageImportReceipt{}, err
			}
			gaps = append(gaps, unindexed...)
		}
		frozen = &member
	} else {
		state = "rejected"
		if len(gaps) == 0 {
			gaps = []string{fmt.Sprintf("%s row %d: no file; metadata kept as record %s",
				record.LoadFile, record.RowOrdinal, key)}
		}
	}
	receiptJSON, err := canonical.Marshal(packageImportReceiptData{Member: frozen, Gaps: gaps})
	if err != nil {
		return productionstore.PackageImportReceipt{}, err
	}
	receipt := productionstore.PackageImportReceipt{ReceiptID: uuid.NewString(), PackageID: pkg.PackageID,
		RecordKey: key, OccurrenceID: occurrence, ContentVersionID: contentVersionID,
		State: state, ReceiptJSON: receiptJSON}
	if state == "rejected" {
		var rejected productionstore.PackageImportReceipt
		err := w.cfg.Mutate(ctx, func() error {
			var gapErr error
			rejected, gapErr = w.cfg.Catalog.RecordPackageGapWithLease(ctx, job.ID, job.Epoch, job.Token, recordRow, receipt)
			return gapErr
		})
		return rejected, err
	}
	labels, _ := packageRecordLabels(pkg.PackageID, occurrence, contentVersionID, record)
	pageProvenance, pageLabelSet := packagePageLabelAuthority(record, pages)
	if pageProvenance == packageDirectionReceived {
		labels = append(labels, packagePageLabels(pkg.PackageID, occurrence, contentVersionID,
			pageProvenance, pageLabelSet, pages)...)
	}
	var committed productionstore.PackageImportReceipt
	err = w.cfg.Mutate(ctx, func() error {
		var commitErr error
		committed, commitErr = w.cfg.Catalog.CommitPackageRecordWithLease(ctx, job.ID, job.Epoch,
			job.Token, recordRow, labels, receipt)
		return commitErr
	})
	if err != nil {
		return productionstore.PackageImportReceipt{}, err
	}
	return committed, nil
}

func packagePageLabels(packageID, occurrence, contentVersionID, provenance, labelSet string,
	pages []packageImageFile,
) []productionstore.PackageLabelRow {
	labels := make([]productionstore.PackageLabelRow, 0, len(pages))
	for _, page := range pages {
		if page.Image.ImageKey == "" {
			continue
		}
		labels = append(labels, productionstore.PackageLabelRow{PackageID: packageID, Provenance: provenance,
			LabelSet: labelSet, Label: page.Image.ImageKey,
			OccurrenceID: occurrence, ContentVersionID: contentVersionID, PageNumber: page.Image.PageOrdinal,
			PageState: "unknown", Endpoint: "page"})
	}
	return labels
}

func packagePageLabelAuthority(record loadfile.Record, pages []packageImageFile) (string, string) {
	assignedSet, assignedBegin, assignedEnd := "assigned", "", ""
	for _, field := range record.Fields {
		switch field.Canonical {
		case "loadfile.label.assigned.set":
			if field.Raw != "" {
				assignedSet = field.Raw
			}
		case "loadfile.label.assigned.begin":
			assignedBegin = field.Raw
		case "loadfile.label.assigned.end":
			assignedEnd = field.Raw
		}
	}
	if len(pages) > 0 && assignedBegin != "" && assignedEnd != "" &&
		pages[0].Image.ImageKey == assignedBegin && pages[len(pages)-1].Image.ImageKey == assignedEnd {
		return packageLabelProvenanceAssigned, assignedSet
	}
	return packageDirectionReceived, packageDirectionReceived
}

type packageFileInput struct {
	occurrence string
	ordinal    int
	ref        *loadfile.FileRef
	page       *packageImageFile
}

type stagedPackageFile struct {
	*packageFileInput

	written   blob.WriteReceipt
	mediaType string
	receipt   corestore.ContentWriteReceipt
	absent    bool
	err       error
}

type packageStager struct {
	worker      *PackageImportWorker
	job         productionstore.PackageImportJob
	run         photostore.IngestRun
	resolver    *loadfile.Resolver
	volumes     map[string]loadfile.Volume
	destination corestore.Node
	pending     []*packageFileInput
	ready       []stagedPackageFile
	pdfs        map[string]corestore.ContentWriteReceipt
}

func (s *packageStager) enqueue(occurrence string, record loadfile.Record, pages []packageImageFile) []packageFileInput {
	files := make([]packageFileInput, 0, len(record.Files)+len(pages))
	for i := range record.Files {
		files = append(files, packageFileInput{occurrence: occurrence, ordinal: i, ref: &record.Files[i]})
	}
	for i := range pages {
		if pages[i].File.Role != "produced_pdf" {
			files = append(files, packageFileInput{occurrence: occurrence, ordinal: len(record.Files) + i, ref: &pages[i].File, page: &pages[i]})
		}
	}
	for i := range files {
		if files[i].ref.Status == packageStateAvailable {
			s.pending = append(s.pending, &files[i])
		}
	}
	return files
}

func (s *packageStager) next(ctx context.Context) (corestore.ContentWriteReceipt, bool, error) {
	if len(s.ready) == 0 {
		n := min(packageFileBatchSize, len(s.pending))
		s.ready = make([]stagedPackageFile, n)
		for i, input := range s.pending[:n] {
			s.ready[i].packageFileInput = input
		}
		s.pending = s.pending[n:]
		if err := s.locked(ctx, func() { s.stage(ctx) }); err != nil {
			return corestore.ContentWriteReceipt{}, false, err
		}
	}
	file := &s.ready[0]
	s.ready = s.ready[1:]
	if file.err == nil && !file.absent {
		if err := s.locked(ctx, func() { file.err = s.publish(ctx, file) }); err != nil {
			return corestore.ContentWriteReceipt{}, false, err
		}
	}
	return file.receipt, file.absent, file.err
}

func (s *packageStager) locked(ctx context.Context, fn func()) error {
	cfg := s.worker.cfg
	return cfg.Mutate(ctx, func() error {
		return cfg.Blobs.WithMutation(ctx, func() error {
			fn()
			return nil
		})
	})
}

// publish adds a saved file's document at its record's turn, so a resume never
// finds documents for later records. Maintenance can remove uncataloged bytes
// between the two leases, so missing bytes are saved again.
func (s *packageStager) publish(ctx context.Context, f *stagedPackageFile) error {
	// Only share a document after verifying this copy's own bytes.
	pdf := f.mediaType == "application/pdf"
	if pdf {
		if receipt, ok := s.pdfs[f.written.Hash]; ok {
			f.receipt = receipt
			return nil
		}
	}
	stored, err := s.worker.cfg.Blobs.HasLoose(f.written.Hash, f.written.Size)
	if err != nil {
		return err
	}
	if !stored {
		source, err := s.resolver.Open(s.volumes[f.ref.Volume], f.ref.RelPath)
		if err != nil {
			return packageSizeChanged(err)
		}
		if err := s.save(ctx, f, source); err != nil {
			return err
		}
	}
	if err := s.catalog(ctx, f); err != nil {
		return err
	}
	if pdf {
		s.pdfs[f.written.Hash] = f.receipt
	}
	return nil
}

func (s *packageStager) stage(ctx context.Context) {
	var group sync.WaitGroup
	for i := range s.ready {
		f := &s.ready[i]
		volume, ok := s.volumes[f.ref.Volume]
		if !ok {
			f.err = querystore.ErrPackageConflict
			break
		}
		source, err := s.resolver.Open(volume, f.ref.RelPath)
		if errors.Is(err, loadfile.ErrUnsafeReference) {
			f.absent = true
			continue
		}
		if err != nil {
			f.err = packageSizeChanged(err)
			break
		}
		group.Go(func() { f.err = s.save(ctx, f, source) })
	}
	group.Wait()
	shareCreatedWrites(s.ready)
}

// shareCreatedWrites gives duplicates the publishing writer's receipt, which may
// restore missing authority before that writer's turn, even if it was rejected.
func shareCreatedWrites(files []stagedPackageFile) {
	created := make(map[string]blob.WriteReceipt, len(files))
	for i := range files {
		if files[i].written.Created {
			created[files[i].written.Hash] = files[i].written
		}
	}
	for i := range files {
		if written, ok := created[files[i].written.Hash]; ok {
			files[i].written = written
		}
	}
}

func (s *packageStager) save(ctx context.Context, f *stagedPackageFile, source *loadfile.PackageFile) (err error) {
	ref := f.ref
	// Closing also checks that the file kept its size.
	closeSource := sync.OnceValue(func() error { return packageSizeChanged(source.Close()) })
	defer func() {
		if closeErr := closeSource(); !errors.Is(err, closeErr) {
			err = errors.Join(err, closeErr)
		}
	}()
	if ref.SHA256 == "" || ref.Size < 0 {
		return querystore.ErrPackageConflict
	}
	original := ref.Volume + "/" + ref.RelPath
	head := make([]byte, ingest.MIMESniffBytes(ref.RelPath))
	n, readErr := io.ReadFull(source, head)
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return fmt.Errorf("reading package source %s for MIME detection: %w", original, readErr)
	}
	if _, seekErr := source.Seek(0, io.SeekStart); seekErr != nil {
		return fmt.Errorf("rewinding package source %s after MIME detection: %w", original, seekErr)
	}
	f.mediaType = ingest.DetectMIME(ref.RelPath, head[:n])
	// Check the content before it is published: an object store does not get
	// back the space of a file that no document uses.
	staged, err := s.worker.cfg.Blobs.Stage(ctx, source)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, staged.Discard()) }()
	if written, ok := staged.InPlace(); ok {
		f.written = written // also when it is refused; see shareCreatedWrites
	}
	if hash, size := staged.Identity(); hash != ref.SHA256 || size != ref.Size {
		return fmt.Errorf("package source %s: %w", original, errPackageSourceChanged)
	}
	if err := closeSource(); err != nil {
		return err
	}
	f.written, err = staged.Publish(ctx)
	return err
}

func (s *packageStager) catalog(ctx context.Context, f *stagedPackageFile) error {
	ref, written := f.ref, f.written
	name := fmt.Sprintf("%s-%02d-%s%s", f.occurrence, f.ordinal, ref.Role, path.Ext(ref.RelPath))
	original := ref.Volume + "/" + ref.RelPath
	encoding, err := written.EncodingName()
	if err != nil {
		return err
	}
	physical := corestore.BlobPhysical{Encoding: encoding, StoredBytes: written.StoredSize, PackEligible: written.PackEligible, MD5: written.MD5, Created: written.Created}
	f.receipt, err = s.worker.cfg.Catalog.IngestPackageFileWithReceipt(ctx, s.job, s.run, s.destination.ID, name, written.Hash, written.Size, f.mediaType, original, physical)
	if errors.Is(err, corestore.ErrExists) {
		f.receipt, err = s.worker.recoverStagedFile(ctx, s.run.ID(), s.destination, name, original, *ref)
	}
	return err
}

func (w *PackageImportWorker) recoverStagedFile(ctx context.Context, ingestID string,
	destination corestore.Node, name, original string, ref loadfile.FileRef,
) (corestore.ContentWriteReceipt, error) {
	parentPath, err := w.cfg.Catalog.Path(ctx, destination.ID)
	if err != nil {
		return corestore.ContentWriteReceipt{}, err
	}
	node, err := w.cfg.Catalog.NodeByPath(ctx, path.Join(parentPath, name))
	if err != nil {
		return corestore.ContentWriteReceipt{}, err
	}
	if node.BlobHash != ref.SHA256 || node.Size != ref.Size || node.CurrentVersionID == "" {
		return corestore.ContentWriteReceipt{}, querystore.ErrPackageConflict
	}
	provenance, err := w.cfg.Catalog.NodeProvenance(ctx, node.ID, 1000, 0)
	if err != nil {
		return corestore.ContentWriteReceipt{}, err
	}
	bound := false
	for _, fact := range provenance.Items {
		if fact.IngestID == ingestID && fact.OriginalPath == original && fact.Active {
			bound = true
			break
		}
	}
	if !bound {
		return corestore.ContentWriteReceipt{}, querystore.ErrPackageConflict
	}
	version, err := w.cfg.Catalog.ContentVersionByID(ctx, node.CurrentVersionID)
	if err != nil {
		return corestore.ContentWriteReceipt{}, err
	}
	return corestore.ContentWriteReceipt{Node: node, Version: version}, nil
}

func packageImportDocumentKind(ref loadfile.FileRef) string {
	switch strings.ToLower(path.Ext(ref.RelPath)) {
	case ".pdf":
		return "pdf"
	case ".txt":
		return "text"
	default:
		return "file"
	}
}

func frozenPackageFields(record loadfile.Record, mapping loadfile.Mapping) []querystore.PackageFrozenField {
	explicit := make(map[int]bool, len(mapping.Columns))
	for _, column := range mapping.Columns {
		if column.SourceOrdinal != nil && column.Sensitive {
			explicit[*column.SourceOrdinal] = true
		}
	}
	result := make([]querystore.PackageFrozenField, len(record.Fields))
	for index, field := range record.Fields {
		result[index] = querystore.PackageFrozenField{Field: field,
			Sensitive: loadfile.PackageFieldSensitive(field.Canonical, explicit[field.Ordinal])}
	}
	return result
}

func packageRowSensitive(fields []querystore.PackageFrozenField) bool {
	for _, field := range fields {
		if field.Sensitive {
			return true
		}
	}
	return false
}

func packageRecordLabels(packageID, occurrence, versionID string, record loadfile.Record) ([]productionstore.PackageLabelRow, []productionstore.PackageLabelRow) {
	receivedSet, assignedSet := packageDirectionReceived, packageLabelProvenanceAssigned
	for _, field := range record.Fields {
		switch field.Canonical {
		case "loadfile.label.set":
			if field.Raw != "" {
				receivedSet = field.Raw
			}
		case "loadfile.label.assigned.set":
			if field.Raw != "" {
				assignedSet = field.Raw
			}
		}
	}
	var received, assigned []productionstore.PackageLabelRow
	for _, field := range record.Fields {
		provenance, labelSet, endpoint := packageDirectionReceived, receivedSet, ""
		switch field.Canonical {
		case "loadfile.label.begin":
			endpoint = "begin"
		case "loadfile.label.end":
			endpoint = "end"
		case "loadfile.label.assigned.begin":
			provenance, labelSet, endpoint = packageLabelProvenanceAssigned, assignedSet, "begin"
		case "loadfile.label.assigned.end":
			provenance, labelSet, endpoint = packageLabelProvenanceAssigned, assignedSet, "end"
		}
		if endpoint == "" || field.Raw == "" {
			continue
		}
		label := productionstore.PackageLabelRow{PackageID: packageID, Provenance: provenance,
			LabelSet: labelSet, Label: field.Raw,
			OccurrenceID: occurrence, ContentVersionID: versionID, PageState: "unknown", Endpoint: endpoint}
		if provenance == packageLabelProvenanceAssigned {
			assigned = append(assigned, label)
		} else {
			received = append(received, label)
		}
	}
	return received, assigned
}

func (w *PackageImportWorker) ensureCustodian(ctx context.Context, packageID, recordKey, occurrence string,
	record loadfile.Record, mapping loadfile.Mapping,
) error {
	var label string
	if mapping.CustodianColumn != "" {
		for _, field := range record.Fields {
			if field.Column == mapping.CustodianColumn {
				label = field.Raw
				break
			}
		}
	}
	if label == "" {
		label = mapping.DefaultCustodian
	}
	if label == "" {
		return nil
	}
	scope := peoplestore.CustodianScope{Kind: "package", PackageID: packageID,
		PackageRecordID: recordKey, HasPackageRecordID: true}
	assignments, _, err := w.cfg.Catalog.Custodians(ctx, scope, false, 250, 0)
	if err != nil {
		return err
	}
	sourceRef := packageID + "/" + occurrence
	for _, assignment := range assignments {
		if assignment.Rank == "primary" {
			if assignment.Basis == "package_column" && assignment.SourceRef == sourceRef && assignment.RawLabel == label {
				return nil
			}
			if assignment.Basis == "operator_assigned" {
				return nil
			}
			return peoplestore.ErrCustodianConflict
		}
	}
	return w.cfg.Mutate(ctx, func() error {
		_, setErr := w.cfg.Catalog.SetCustodian(ctx, peoplestore.CustodianRequest{Scope: scope,
			RawLabel: label, Rank: "primary", Basis: "package_column", SourceRef: sourceRef,
			IfMatchRevision: 1})
		return setErr
	})
}
