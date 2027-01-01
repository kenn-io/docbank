package photostore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"sync/atomic"

	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/vaultrecord"
)

// IngestRun identifies one logical import and carries the immutable metadata
// that is published with its first imported file. Holding a run grants no
// metadata authority by itself.
type IngestRun struct {
	Record           vaultrecord.MetadataIngest
	operationalWatch bool
	InitialLabel     *string
	State            *ingestRunState
}

type ingestRunState struct {
	Stored atomic.Bool
}

// Stored reports whether a committed write has published the run.
func (r IngestRun) Stored() bool { return r.State != nil && r.State.Stored.Load() }

// ID returns the stable ingest identity.
func (r IngestRun) ID() string { return r.Record.ID }

// BeginCallerSuppliedIngest prepares generic provenance without interpreting any
// source kind as daemon-owned operational state.
func (s *Photos) BeginCallerSuppliedIngest(
	ctx context.Context, sourceKind, sourceDesc string,
) (IngestRun, error) {
	if sourceKind == "" {
		return IngestRun{}, errors.New("caller-supplied provenance source kind is required")
	}
	if err := corestore.ValidateUTF8Field("caller-supplied provenance source kind", sourceKind); err != nil {
		return IngestRun{}, err
	}
	return s.BeginIngestRun(ctx, vaultrecord.CallerSuppliedSourceKindPrefix+sourceKind, sourceDesc, false)
}

func (s *Photos) BeginIngestRun(
	ctx context.Context, sourceKind, sourceDesc string, operationalWatch bool,
) (IngestRun, error) {
	if err := ctx.Err(); err != nil {
		return IngestRun{}, err
	}
	id, err := corestore.NewDisplayUUID("import")
	if err != nil {
		return IngestRun{}, fmt.Errorf("allocating ingest id: %w", err)
	}
	record := vaultrecord.MetadataIngest{
		Type: vaultrecord.MetadataIngestType, ID: id, StartedAt: corestore.CatalogTimestamp(),
		SourceKind: sourceKind, SourceDesc: sourceDesc,
	}
	if err := ValidateIngestRecord(record); err != nil {
		return IngestRun{}, fmt.Errorf("validating ingest start: %w", err)
	}
	return IngestRun{Record: record, operationalWatch: operationalWatch, State: new(ingestRunState)}, nil
}

func validateProvenanceSourceFields(
	sourceKind, sourceDescription, sourceReference, sourceModifiedAt string,
) error {
	if sourceKind == "" || sourceDescription == "" || sourceReference == "" {
		return errors.New("provenance source kind, description, and reference are required")
	}
	for name, value := range map[string]string{
		"kind": sourceKind, "description": sourceDescription, "reference": sourceReference,
	} {
		if err := corestore.ValidateUTF8Field("provenance source "+name, value); err != nil {
			return err
		}
	}
	if sourceModifiedAt != "" {
		if err := validateProvenanceTime(sourceModifiedAt); err != nil {
			return err
		}
	}
	return nil
}

func activeProvenanceMatchesTx(
	ctx context.Context, tx *sql.Tx, nodeID int64,
	sourceKind, sourceDescription, sourceReference, sourceModifiedAt string,
) (bool, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT i.source_kind, i.source_desc, p.original_path, p.original_mtime
		FROM provenance AS p JOIN ingests AS i ON i.id = p.ingest_id
		WHERE p.node_id = $1
		  AND NOT EXISTS (
			SELECT 1 FROM provenance AS successor WHERE successor.supersedes = p.identity
		  )`, nodeID)
	if err != nil {
		return false, fmt.Errorf("reading active provenance for node %d: %w", nodeID, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var kind, description, reference string
		var modifiedAt sql.NullString
		if err := rows.Scan(&kind, &description, &reference, &modifiedAt); err != nil {
			return false, fmt.Errorf("scanning active provenance for node %d: %w", nodeID, err)
		}
		wantModifiedAt := sourceModifiedAt
		gotModifiedAt := ""
		if modifiedAt.Valid {
			gotModifiedAt = modifiedAt.String
		}
		if kind == sourceKind && description == sourceDescription &&
			reference == sourceReference && gotModifiedAt == wantModifiedAt {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("reading active provenance for node %d: %w", nodeID, err)
	}
	return false, nil
}

// EnsureIngestRunTx publishes run once and rejects any identity collision with
// different immutable fields. The returned boolean reports whether this
// transaction inserted the record.
func (s *Photos) EnsureIngestRunTx(ctx context.Context, tx *sql.Tx, run IngestRun) (bool, error) {
	if err := ValidateIngestRecord(run.Record); err != nil {
		return false, fmt.Errorf("validating ingest run: %w", err)
	}
	var alreadyStored bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM ingests WHERE id=$1)`, run.Record.ID,
	).Scan(&alreadyStored); err != nil {
		return false, fmt.Errorf("checking ingest run %s: %w", run.Record.ID, err)
	}
	if run.InitialLabel != nil && !alreadyStored {
		active, err := corestore.AuditAuthorityActiveTx(ctx, tx)
		if err != nil {
			return false, err
		}
		if active {
			return false, corestore.ErrAuditMutationUnsupported
		}
	}
	result, err := tx.ExecContext(ctx,
		`INSERT INTO ingests (id, started_at, source_kind, source_desc)
		 VALUES ($1, $2, $3, $4) ON CONFLICT(id) DO NOTHING`,
		run.Record.ID, run.Record.StartedAt, corestore.StoredString(s.PostgresSchema != "", run.Record.SourceKind), corestore.StoredString(s.PostgresSchema != "", run.Record.SourceDesc))
	if err != nil {
		return false, fmt.Errorf("recording ingest run: %w", err)
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("checking ingest run insertion: %w", err)
	}
	stored := vaultrecord.MetadataIngest{Type: vaultrecord.MetadataIngestType}
	if err := tx.QueryRowContext(ctx,
		`SELECT id,started_at,source_kind,source_desc FROM ingests WHERE id=$1`,
		run.Record.ID).Scan(
		&stored.ID, &stored.StartedAt, &stored.SourceKind, &stored.SourceDesc,
	); err != nil {
		return false, fmt.Errorf("reading ingest run %s: %w", run.Record.ID, err)
	}
	if stored.ID != run.Record.ID || stored.StartedAt != run.Record.StartedAt ||
		stored.SourceKind != run.Record.SourceKind || stored.SourceDesc != run.Record.SourceDesc {
		return false, fmt.Errorf("ingest identity %s names different immutable metadata", run.Record.ID)
	}
	if inserted == 1 {
		if err := insertInitialCollectionLabelTx(ctx, tx, run); err != nil {
			return false, err
		}
	}
	return inserted == 1, nil
}

const resolveIngestCandidatesPrefix = `SELECT n.id, n.name, i.source_kind, p.original_path FROM nodes AS n
		 LEFT JOIN provenance AS p ON p.node_id = n.id
		   AND NOT EXISTS (
			 SELECT 1 FROM provenance AS successor WHERE successor.supersedes = p.identity
		   )
		 LEFT JOIN ingests AS i ON i.id = p.ingest_id
		 WHERE n.id IN (
			 SELECT candidate.id FROM content_versions AS cv
			 JOIN nodes AS candidate ON candidate.id = cv.node_id
			 WHERE cv.blob_hash = $1 AND candidate.current_version_id = cv.version_id
			   AND `

const resolveIngestCandidatesSuffix = `candidate.parent_id = $2 AND candidate.trashed_at IS NULL AND candidate.kind = 'file'
		 )
		 ORDER BY n.id`

const resolveIngestCandidatesSQL = resolveIngestCandidatesPrefix + "+" + resolveIngestCandidatesSuffix

const resolveIngestFolderCandidatesSQL = resolveIngestCandidatesPrefix + resolveIngestCandidatesSuffix

// ResolveIngestCandidatesQueryTx returns an empty query when the blob has no versions.
func ResolveIngestCandidatesQueryTx(ctx context.Context, tx *sql.Tx, blobHash string, parentID int64) (string, error) {
	// Both counts double together, so the probe costs at most the smaller side.
	for limit := int64(16); ; limit *= 2 {
		var copies, files int64
		if err := tx.QueryRowContext(ctx, `SELECT
			(SELECT COUNT(*) FROM (
				SELECT 1 FROM content_versions WHERE blob_hash = $1 LIMIT $2
			) AS versions),
			(SELECT COUNT(*) FROM (
				SELECT 1 FROM nodes WHERE parent_id = $3 AND kind = 'file'
				AND trashed_at IS NULL LIMIT $2
			) AS children)`, blobHash, limit, parentID).Scan(&copies, &files); err != nil {
			return "", fmt.Errorf("checking for duplicates: %w", err)
		}
		if copies == 0 {
			return "", nil
		}
		if copies < limit || files < limit {
			if copies <= files {
				// Unary + makes SQLite seek by blob without ANALYZE statistics.
				return resolveIngestCandidatesSQL, nil
			}
			return resolveIngestFolderCandidatesSQL, nil
		}
	}
}

func FindIngestMatchTx(ctx context.Context, tx *sql.Tx, parentID int64, name, blobHash, sourceKind, sourceRef string) (int64, error) {
	base, ext := vaultrecord.SplitSuffix(name)
	candidateQuery, err := ResolveIngestCandidatesQueryTx(ctx, tx, blobHash, parentID)
	if err != nil {
		return 0, err
	}
	if candidateQuery != "" {
		// Join active origins only after selecting matching content in this folder.
		// The left join preserves the name fallback for unknown origins.
		rows, err := tx.QueryContext(ctx, candidateQuery, blobHash, parentID)
		if err != nil {
			return 0, fmt.Errorf("listing siblings for %q: %w", name, err)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var sibID int64
			var sibName string
			var storedSourceKind, originalPath sql.NullString
			if err := rows.Scan(&sibID, &sibName, &storedSourceKind, &originalPath); err != nil {
				return 0, fmt.Errorf("scanning sibling: %w", err)
			}
			match := false
			if sourceKind == "url" {
				if storedSourceKind.String != "url" {
					continue
				}
				match = originalPath.String == sourceRef
				if !match {
					// Earlier imports kept the full request URL. Compare its
					// current form without rewriting the original provenance.
					u, err := url.Parse(originalPath.String)
					match = err == nil && vaultrecord.SourceURL(*u) == sourceRef
				}
			} else if !originalPath.Valid {
				// Without provenance, only a name in the incoming suffix family
				// identifies a prior import of this content.
				_, match = corestore.ParseSuffix(sibName, base, ext)
			} else if storedSourceKind.String == sourceKind && !query.IsEmbeddedSourceKind(storedSourceKind.String) {
				// Operational origins use normalized local basenames. Embedded
				// references are opaque and must never be treated as paths.
				originName, err := vaultrecord.NormalizeName(filepath.Base(originalPath.String))
				match = err == nil && originName == name
			}
			if match {
				return sibID, nil // already imported (possibly renamed)
			}
		}
		if err := rows.Err(); err != nil {
			return 0, fmt.Errorf("listing siblings for %q: %w", name, err)
		}
	}
	return 0, nil
}

// ResolveIngestNameTx applies the import idempotency rule: a live suffix
// candidate of name under parentID that carries blobHash AND was originally
// imported under this same basename means the file is already imported
// (skip). Content alone is not enough: a real source file named like an
// auto-suffixed copy ("report (2).pdf" next to an identical "report.pdf")
// is a distinct file, not a re-import. Otherwise returns the smallest free
// candidate name.
func ResolveIngestNameTx(
	ctx context.Context,
	tx *sql.Tx, parentID int64, name, blobHash, sourceKind, sourceRef string,
) (string, int64, bool, error) {
	base, ext := vaultrecord.SplitSuffix(name)
	existingID, err := FindIngestMatchTx(ctx, tx, parentID, name, blobHash, sourceKind, sourceRef)
	if err != nil || existingID != 0 {
		return "", existingID, existingID != 0, err
	}
	// Two disjoint index ranges cover the original name and every possible
	// suffix. The upper bound ends in ')' (the byte after '('), so arbitrary
	// Unicode and SQL wildcard characters in the basename stay literal.
	conflicts, err := tx.QueryContext(ctx, `
		SELECT name, kind FROM nodes
		WHERE parent_id = $1 AND name = $2 AND trashed_at IS NULL
		UNION ALL
		SELECT name, kind FROM nodes
		WHERE parent_id = $3 AND name >= $4 AND name < $5 AND trashed_at IS NULL`,
		parentID, name, parentID, base+" (", base+" )")
	if err != nil {
		return "", 0, false, fmt.Errorf("listing conflicting names for %q: %w", name, err)
	}
	defer func() { _ = conflicts.Close() }()
	taken := map[int]bool{}
	for conflicts.Next() {
		var sibling, kind string
		if err := conflicts.Scan(&sibling, &kind); err != nil {
			return "", 0, false, fmt.Errorf("scanning conflicting name: %w", err)
		}
		n, inNameFamily := corestore.ParseSuffix(sibling, base, ext)
		// File suffix parsing also reserves noncanonical ordinals such as
		// '(02)'. Directories have always reserved only the exact candidate.
		if inNameFamily && (kind == "file" || sibling == vaultrecord.SuffixedName(base, ext, n)) {
			taken[n] = true
		}
	}
	if err := conflicts.Err(); err != nil {
		return "", 0, false, fmt.Errorf("listing conflicting names for %q: %w", name, err)
	}
	for n := 1; ; n++ {
		if !taken[n] {
			return vaultrecord.SuffixedName(base, ext, n), 0, false, nil
		}
	}
}

type IngestFileOptions struct {
	Queue             bool
	Tags              []string
	Exact             bool
	CompleteReceipt   bool
	ObserveMembership bool
	// deferPhotoEnrollment lets a grouped photo import publish all of its
	// nodes before it creates one shared asset.
	deferPhotoEnrollment bool
	DirectoryPlan        *IngestDirectoryPlan
}

// WithIngestTx marks the run stored only if its row survives the commit.
func (s *Photos) WithIngestTx(ctx context.Context, run IngestRun, fn func(*sql.Tx) error) error {
	var stored bool
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if err := fn(tx); err != nil || run.State == nil || run.Stored() {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ingests WHERE id=$1)`, run.ID()).Scan(&stored)
	})
	if err == nil && stored {
		run.State.Stored.Store(true)
	}
	return err
}

func (s *Photos) IngestFileTx(
	ctx context.Context, tx *sql.Tx, run IngestRun, parentID int64, name, blobHash string,
	size int64, mimeType, originalPath, originalMtime string, options IngestFileOptions,
	physical ...corestore.BlobPhysical,
) (corestore.ContentWriteReceipt, bool, IngestDirectoryResolution, error) {
	name, err := vaultrecord.NormalizeName(name)
	if err != nil {
		return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
	}
	if err := ValidateIngestRecord(run.Record); err != nil {
		return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, fmt.Errorf("validating ingest run: %w", err)
	}
	if options.DirectoryPlan != nil {
		if err := ValidateIngestDirectoryPlan(*options.DirectoryPlan); err != nil {
			return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
	}
	var recordedMtime *string
	if originalMtime != "" {
		recordedMtime = &originalMtime
	}
	provenance := corestore.MetadataProvenance{
		Type: vaultrecord.MetadataProvenanceType, NodeID: 1, IngestID: run.Record.ID,
		OriginalPath: originalPath, OriginalMTime: recordedMtime,
	}
	if err := validateProvenanceFields(provenance); err != nil {
		return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, fmt.Errorf("validating ingest provenance: %w", err)
	}
	var (
		receipt    corestore.ContentWriteReceipt
		added      bool
		resolution IngestDirectoryResolution
	)
	ingestAdded := false
	if run.InitialLabel != nil {
		ingestAdded, err = s.EnsureIngestRunForMutationTx(ctx, tx, run)
		if err != nil {
			return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
	}
	if options.DirectoryPlan != nil {
		leaf, resolved, err := s.EnsureIngestDirectoryTx(ctx, tx, *options.DirectoryPlan)
		if err != nil {
			return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
		parentID = leaf.ID
		resolution = resolved
	}
	finalName := name
	if options.Exact {
		var existingID int64
		err := tx.QueryRowContext(ctx,
			`SELECT id FROM nodes WHERE parent_id = $1 AND name = $2 AND trashed_at IS NULL`,
			parentID, name).Scan(&existingID)
		switch {
		case err == nil:
			var sameWatch bool
			if run.operationalWatch {
				err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM watch_sources WHERE node_id=$1 AND watch_name=$2)`,
					existingID, corestore.StoredString(s.PostgresSchema != "", run.Record.SourceDesc)).Scan(&sameWatch)
				if err != nil {
					return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, fmt.Errorf("checking watch for node %d: %w", existingID, err)
				}
			}
			if !sameWatch {
				return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, fmt.Errorf("creating exact ingest %q under node %d: %w", name, parentID, corestore.ErrExists)
			}
			finalName, err = auditstore.NextFreeNameTx(ctx, tx, parentID, name)
			if err != nil {
				return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
			}
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, fmt.Errorf("checking exact ingest name %q: %w", name, err)
		}
	} else {
		var existingID int64
		var skip bool
		finalName, existingID, skip, err = ResolveIngestNameTx(
			ctx, tx, parentID, name, blobHash, run.Record.SourceKind, originalPath,
		)
		if err != nil {
			return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
		if skip {
			if err := s.EnsureBlobTx(ctx, tx, blobHash, size, physical...); err != nil {
				return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, fmt.Errorf("reconciling idempotent ingest content: %w", err)
			}
			receipt.Node, err = corestore.ScanNode(tx.QueryRowContext(ctx,
				`SELECT `+corestore.NodeCols+` FROM `+corestore.NodeFrom+` WHERE n.id = $1`, existingID))
			if err != nil {
				return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, fmt.Errorf("reading idempotent ingest node %d: %w", existingID, err)
			}
			if options.ObserveMembership {
				if run.InitialLabel == nil {
					match, err := s.latestIngestObservationMatchesTx(ctx, tx, receipt.Node.ID, run, originalPath, originalMtime, receipt.Node.CurrentVersionID)
					if err != nil {
						return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
					}
					if match {
						return receipt, false, resolution, nil
					}
				}
				if run.InitialLabel == nil {
					ingestAdded, err = s.EnsureIngestRunForMutationTx(ctx, tx, run)
					if err != nil {
						return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
					}
				}
				provenance.NodeID = receipt.Node.ID
				provenance.Identity, err = corestore.ProvenanceIdentity(provenance)
				if err != nil {
					return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, fmt.Errorf("identifying ingest observation for %q: %w", name, err)
				}
				receipt.Node, err = s.ObserveOperationalIngestTx(
					ctx, tx, run, receipt.Node, provenance, ingestAdded, receipt.Node.CurrentVersionID,
				)
				if err != nil {
					return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
				}
			}
			if !options.CompleteReceipt {
				return receipt, added, resolution, nil
			}
			receipt.Version, err = corestore.ScanContentVersion(tx.QueryRowContext(ctx,
				`SELECT `+corestore.ContentVersionCols+` FROM content_versions WHERE version_id = $1`,
				receipt.Node.CurrentVersionID,
			))
			if err != nil {
				return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, fmt.Errorf("reading idempotent ingest version of node %d: %w", existingID, err)
			}
			receipt.Physical, err = corestore.AuthorizedPhysicalContentTx(ctx, tx, blobHash)
			if err != nil {
				return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
			}
			return receipt, added, resolution, nil
		}
	}
	if run.InitialLabel == nil {
		ingestAdded, err = s.EnsureIngestRunForMutationTx(ctx, tx, run)
		if err != nil {
			return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
	}
	active, err := corestore.AuditAuthorityActiveTx(ctx, tx)
	if err != nil {
		return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
	}
	var (
		authority auditstore.AuditAuthorityState
		scopes    []auditstore.AuditScopeState
		prior     corestore.Node
	)
	if active {
		prior, err = corestore.LiveDirTx(ctx, tx, parentID)
		if err != nil {
			return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
		authority, scopes, _, err = s.LoadAuditedNodeAuthority(ctx, tx, parentID)
		if err != nil {
			return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
	}
	operation, err := corestore.NewContentVersionOperation()
	if err != nil {
		return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
	}
	var version corestore.ContentVersion
	receipt.Node, version, err = s.CreateFileWithOperationTx(
		ctx, tx, parentID, finalName, blobHash, size, mimeType, operation, physical...,
	)
	if err != nil {
		return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
	}
	receipt.Version = version
	provenance.NodeID = receipt.Node.ID
	provenance.Identity, err = corestore.ProvenanceIdentity(provenance)
	if err != nil {
		return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, fmt.Errorf("identifying provenance for %q: %w", finalName, err)
	}
	if err := ValidateProvenanceRecord(provenance); err != nil {
		return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, fmt.Errorf("validating provenance for %q: %w", finalName, err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO provenance (
			identity, node_id, ingest_id, original_path, original_mtime, supersedes
		 ) VALUES ($1, $2, $3, $4, $5, $6)`,
		provenance.Identity, provenance.NodeID, provenance.IngestID,
		corestore.StoredString(s.PostgresSchema != "", provenance.OriginalPath), provenance.OriginalMTime, provenance.Supersedes); err != nil {
		return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, fmt.Errorf("recording provenance for %q: %w", finalName, err)
	}
	binding := vaultrecord.ProvenanceVersionBinding{
		ProvenanceIdentity: provenance.Identity,
		ContentVersionID:   version.ID,
		ObservedAt:         run.Record.StartedAt,
		BasisRef:           vaultrecord.ProvenanceVersionBindingBasis,
	}
	if err := s.BindProvenanceVersionTx(ctx, tx, binding); err != nil {
		return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, fmt.Errorf("binding provenance for %q: %w", finalName, err)
	}
	if run.operationalWatch {
		if err := InsertWatchSourceTx(
			ctx, tx, run.Record.SourceDesc, provenance.OriginalPath,
			receipt.Node.ID, blobHash, size, s.PostgresSchema != "", options.Queue, version.ID,
		); err != nil {
			return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
	}
	if run.Record.SourceKind == "push" {
		source := PushSource{
			Name: run.Record.SourceDesc, Ref: provenance.OriginalPath,
		}
		if err := InsertPushSourceTx(ctx, tx, source, receipt.Node.ID,
			provenance.Identity, blobHash, size, run.Record.StartedAt); err != nil {
			return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
	}
	if active {
		resultingParent, err := corestore.NodeByIDTx(ctx, tx, parentID)
		if err != nil {
			return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
		metadata, err := auditstore.MakeAuditedIngestCreationMetadata(
			run.Record, provenance, ingestAdded, binding, operation.OperationID,
		)
		if err != nil {
			return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
		if err := s.PersistAuditedNodeCreation(
			ctx, tx, authority, scopes, prior, resultingParent,
			receipt.Node, version, operation.OperationID, operation.RecordedAt, &metadata,
		); err != nil {
			return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
	}
	seenTags := make(map[string]bool, len(options.Tags))
	for _, name := range options.Tags {
		tag, err := corestore.ResolveWatchTagQuery(ctx, tx, name)
		if err != nil {
			return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
		if seenTags[tag.Name] {
			continue
		}
		seenTags[tag.Name] = true
		recordedAt := corestore.CatalogTimestamp()
		results, err := s.ApplyBatchTagsTx(ctx, tx, corestore.BatchTagRequest{TagID: tag.ID, Assign: true}, tag,
			[]corestore.BatchTagTargetState{{Node: receipt.Node}}, recordedAt)
		if err != nil {
			return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
		receipt.Node.Revision = results[0].Revision
		receipt.Node.ModifiedAt = recordedAt
	}

	if !options.deferPhotoEnrollment {
		if err := s.EnrollNewPhotoFileTx(ctx, tx, receipt.Node); err != nil {
			return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
	}
	if options.CompleteReceipt {
		receipt.Physical, err = corestore.AuthorizedPhysicalContentTx(ctx, tx, blobHash)
		if err != nil {
			return corestore.ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
	}
	added = true
	return receipt, added, resolution, nil
}

func InsertWatchSourceTx(
	ctx context.Context,
	tx *sql.Tx, watchName, sourceRef string, nodeID int64, blobHash string, size int64, postgres, queue bool, versionID string,
) error {
	record := MetadataWatchSource{
		Type: MetadataWatchSourceType, WatchName: watchName, SourceRef: sourceRef,
		NodeID: nodeID, BlobHash: blobHash, Size: size,
	}
	if err := ValidateWatchSourceRecord(record); err != nil {
		return fmt.Errorf("validating watched source %q/%q: %w", watchName, sourceRef, err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO watch_sources(watch_name,source_ref,node_id,blob_hash,size,pending_version_id)
		 VALUES($1,$2,$3,$4,$5,CASE WHEN $6 THEN $7 ELSE NULL END)`,
		corestore.StoredString(postgres, watchName), corestore.StoredString(postgres, sourceRef), nodeID, blobHash, size, queue, versionID,
	); err != nil {
		return fmt.Errorf("recording watched source %q/%q: %w", watchName, sourceRef, err)
	}
	return nil
}
