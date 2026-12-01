package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync/atomic"

	"go.kenn.io/docbank/internal/query"
)

// Keep the stored prefix compatible with existing provenance records.
const callerSuppliedSourceKindPrefix = "embedded:"

func publicProvenanceSourceKind(kind string) string {
	if query.IsEmbeddedSourceKind(kind) {
		return kind[len(callerSuppliedSourceKindPrefix):]
	}
	return kind
}

// IngestRun identifies one logical import and carries the immutable metadata
// that is published with its first imported file. Holding a run grants no
// metadata authority by itself.
type IngestRun struct {
	record           metadataIngest
	operationalWatch bool
	initialLabel     *string
	state            *ingestRunState
}

type ingestRunState struct {
	stored       atomic.Bool
	skipped      []skippedIngestObservation
	skippedIndex map[skippedIngestObservation]int
}

type skippedIngestObservation struct {
	nodeID                 int64
	versionID, path, mtime string
	occurrences            int
}

func (observation skippedIngestObservation) key() skippedIngestObservation {
	observation.occurrences = 0
	return observation
}

func (r IngestRun) remember(observation skippedIngestObservation) {
	if r.state == nil {
		return
	}
	if r.state.skippedIndex == nil {
		r.state.skippedIndex = make(map[skippedIngestObservation]int)
	}
	key := observation.key()
	if index, ok := r.state.skippedIndex[key]; ok {
		r.state.skipped[index].occurrences++
		return
	}
	r.state.skippedIndex[key] = len(r.state.skipped)
	observation.occurrences = 1
	r.state.skipped = append(r.state.skipped, observation)
}

// DiscardRejectedObservation removes a failed buffered observation after rollback.
func (r IngestRun) DiscardRejectedObservation(rejected *RejectedIngestObservationError) int {
	if r.state == nil {
		return 0
	}
	key := rejected.observation.key()
	index, ok := r.state.skippedIndex[key]
	if !ok {
		return 0
	}
	count := r.state.skipped[index].occurrences
	delete(r.state.skippedIndex, key)
	r.state.skipped = append(r.state.skipped[:index], r.state.skipped[index+1:]...)
	for i := index; i < len(r.state.skipped); i++ {
		r.state.skippedIndex[r.state.skipped[i].key()] = i
	}
	return count
}

// Stored reports whether a committed write has published the run.
func (r IngestRun) Stored() bool { return r.state != nil && r.state.stored.Load() }

// ID returns the stable ingest identity.
func (r IngestRun) ID() string { return r.record.ID }

// BeginIngest prepares an authority-free ingest run. Its metadata is inserted
// atomically with the first file that actually imports, so audited vaults never
// contain a run whose provenance was committed in a separate transaction.
func (s *Store) BeginIngest(ctx context.Context, sourceKind, sourceDesc string) (IngestRun, error) {
	return s.BeginIngestWithLabel(ctx, sourceKind, sourceDesc, nil)
}

// BeginIngestWithLabel prepares an authority-free ingest run carrying an
// optional initial collection label. The run and label publish atomically with
// its first committed document observation.
func (s *Store) BeginIngestWithLabel(
	ctx context.Context, sourceKind, sourceDesc string, label *string,
) (IngestRun, error) {
	normalizedValue, hasLabel, err := normalizeOptionalCollectionLabel(label)
	if err != nil {
		return IngestRun{}, err
	}
	if hasLabel && query.IsEmbeddedSourceKind(sourceKind) {
		return IngestRun{}, fmt.Errorf(
			"%w: caller-supplied provenance cannot define a collection label",
			ErrInvalidCollectionLabel,
		)
	}
	run, err := s.beginIngest(ctx, sourceKind, sourceDesc, sourceKind == "watch")
	if err != nil {
		return IngestRun{}, err
	}
	if hasLabel {
		run.initialLabel = &normalizedValue
	}
	return run, nil
}

// BeginCallerSuppliedIngest prepares generic provenance without interpreting any
// source kind as daemon-owned operational state.
func (s *Store) BeginCallerSuppliedIngest(
	ctx context.Context, sourceKind, sourceDesc string,
) (IngestRun, error) {
	if sourceKind == "" {
		return IngestRun{}, errors.New("caller-supplied provenance source kind is required")
	}
	if err := validateUTF8Field("caller-supplied provenance source kind", sourceKind); err != nil {
		return IngestRun{}, err
	}
	return s.beginIngest(ctx, callerSuppliedSourceKindPrefix+sourceKind, sourceDesc, false)
}

func (s *Store) beginIngest(
	ctx context.Context, sourceKind, sourceDesc string, operationalWatch bool,
) (IngestRun, error) {
	if err := ctx.Err(); err != nil {
		return IngestRun{}, err
	}
	id, err := newUUIDv4()
	if err != nil {
		return IngestRun{}, fmt.Errorf("allocating ingest id: %w", err)
	}
	record := metadataIngest{
		Type: metadataIngestType, ID: id, StartedAt: nowRFC3339(),
		SourceKind: sourceKind, SourceDesc: sourceDesc,
	}
	if err := validateIngestRecord(record); err != nil {
		return IngestRun{}, fmt.Errorf("validating ingest start: %w", err)
	}
	return IngestRun{record: record, operationalWatch: operationalWatch, state: new(ingestRunState)}, nil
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
		if err := validateUTF8Field("provenance source "+name, value); err != nil {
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

// ensureIngestRunTx publishes run once and rejects any identity collision with
// different immutable fields. The returned boolean reports whether this
// transaction inserted the record.
func (s *Store) ensureIngestRunTx(ctx context.Context, tx *sql.Tx, run IngestRun) (bool, error) {
	if err := validateIngestRecord(run.record); err != nil {
		return false, fmt.Errorf("validating ingest run: %w", err)
	}
	var alreadyStored bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM ingests WHERE id=$1)`, run.record.ID,
	).Scan(&alreadyStored); err != nil {
		return false, fmt.Errorf("checking ingest run %s: %w", run.record.ID, err)
	}
	if run.initialLabel != nil && !alreadyStored {
		active, err := auditAuthorityActiveTx(ctx, tx)
		if err != nil {
			return false, err
		}
		if active {
			return false, ErrAuditMutationUnsupported
		}
	}
	result, err := tx.ExecContext(ctx,
		`INSERT INTO ingests (id, started_at, source_kind, source_desc)
		 VALUES ($1, $2, $3, $4) ON CONFLICT(id) DO NOTHING`,
		run.record.ID, run.record.StartedAt, storedString(s.postgresSchema != "", run.record.SourceKind), storedString(s.postgresSchema != "", run.record.SourceDesc))
	if err != nil {
		return false, fmt.Errorf("recording ingest run: %w", err)
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("checking ingest run insertion: %w", err)
	}
	stored := metadataIngest{Type: metadataIngestType}
	if err := tx.QueryRowContext(ctx,
		`SELECT id,started_at,source_kind,source_desc FROM ingests WHERE id=$1`,
		run.record.ID).Scan(
		&stored.ID, &stored.StartedAt, &stored.SourceKind, &stored.SourceDesc,
	); err != nil {
		return false, fmt.Errorf("reading ingest run %s: %w", run.record.ID, err)
	}
	if stored.ID != run.record.ID || stored.StartedAt != run.record.StartedAt ||
		stored.SourceKind != run.record.SourceKind || stored.SourceDesc != run.record.SourceDesc {
		return false, fmt.Errorf("ingest identity %s names different immutable metadata", run.record.ID)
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

// resolveIngestCandidatesQueryTx returns an empty query when the blob has no versions.
func resolveIngestCandidatesQueryTx(ctx context.Context, tx *sql.Tx, blobHash string, parentID int64) (string, error) {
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

func findIngestMatchTx(ctx context.Context, tx *sql.Tx, parentID int64, name, blobHash, sourceKind, sourceRef string) (int64, error) {
	base, ext := splitSuffix(name)
	candidateQuery, err := resolveIngestCandidatesQueryTx(ctx, tx, blobHash, parentID)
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
				match = storedSourceKind.String == "url" && originalPath.String == sourceRef
			} else if !originalPath.Valid {
				// Without provenance, only a name in the incoming suffix family
				// identifies a prior import of this content.
				_, match = parseSuffix(sibName, base, ext)
			} else if storedSourceKind.String == sourceKind && !query.IsEmbeddedSourceKind(storedSourceKind.String) {
				// Operational origins use normalized local basenames. Embedded
				// references are opaque and must never be treated as paths.
				originName, err := NormalizeName(filepath.Base(originalPath.String))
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

// resolveIngestNameTx applies the import idempotency rule: a live suffix
// candidate of name under parentID that carries blobHash AND was originally
// imported under this same basename means the file is already imported
// (skip). Content alone is not enough: a real source file named like an
// auto-suffixed copy ("report (2).pdf" next to an identical "report.pdf")
// is a distinct file, not a re-import. Otherwise returns the smallest free
// candidate name.
func resolveIngestNameTx(
	ctx context.Context,
	tx *sql.Tx, parentID int64, name, blobHash, sourceKind, sourceRef string,
) (string, int64, bool, error) {
	base, ext := splitSuffix(name)
	existingID, err := findIngestMatchTx(ctx, tx, parentID, name, blobHash, sourceKind, sourceRef)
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
		n, inNameFamily := parseSuffix(sibling, base, ext)
		// File suffix parsing also reserves noncanonical ordinals such as
		// '(02)'. Directories have always reserved only the exact candidate.
		if inNameFamily && (kind == "file" || sibling == suffixedName(base, ext, n)) {
			taken[n] = true
		}
	}
	if err := conflicts.Err(); err != nil {
		return "", 0, false, fmt.Errorf("listing conflicting names for %q: %w", name, err)
	}
	for n := 1; ; n++ {
		if !taken[n] {
			return suffixedName(base, ext, n), 0, false, nil
		}
	}
}

// FindUploadedFile finds an existing upload without changing vault authority.
func (s *Store) FindUploadedFile(ctx context.Context, parentID int64, name, hash string, size int64) (Node, bool, error) {
	name, err := NormalizeName(name)
	if err != nil {
		return Node{}, false, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Node{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := liveDirTx(ctx, tx, parentID); err != nil {
		return Node{}, false, err
	}
	id, err := findIngestMatchTx(ctx, tx, parentID, name, hash, "upload", "")
	if err != nil || id == 0 {
		return Node{}, false, err
	}
	node, err := nodeByIDTx(ctx, tx, id)
	if err != nil {
		return Node{}, false, err
	}
	if node.Size != size {
		return Node{}, false, nil
	}
	return node, true, nil
}

// IngestFile imports one already-durable blob as a node under parentID,
// applying the idempotency rule and recording provenance. Returns
// added=false when the content is already present under a candidate name.
func (s *Store) IngestFile(ctx context.Context, run IngestRun, parentID int64, name, blobHash string, size int64, mimeType, originalPath, originalMtime string, physical ...BlobPhysical) (Node, bool, error) {
	receipt, added, _, err := s.ingestFile(ctx, run, parentID, name, blobHash, size, mimeType,
		originalPath, originalMtime, ingestFileOptions{}, physical...)
	return receipt.Node, added, err
}

// IngestFilePlanned publishes missing directories and an ordinary import together.
func (s *Store) IngestFilePlanned(ctx context.Context, run IngestRun, plan IngestDirectoryPlan, name, blobHash string, size int64, mimeType, originalPath, originalMtime string, physical ...BlobPhysical) (Node, bool, error) {
	receipt, added, _, err := s.ingestFile(ctx, run, 0, name, blobHash, size, mimeType, originalPath, originalMtime, ingestFileOptions{directoryPlan: &plan}, physical...)
	return receipt.Node, added, err
}

// IngestFileExact imports one already-durable blob under exactly name. Unlike
// bulk migration it never suffixes or adopts an existing same-content node;
// a watched source needs its configured source identity to remain one-to-one.
func (s *Store) IngestFileExact(ctx context.Context, run IngestRun, parentID int64, name, blobHash string, size int64, mimeType, originalPath, originalMtime string, physical ...BlobPhysical) (Node, error) {
	receipt, _, _, err := s.ingestFile(ctx, run, parentID, name, blobHash, size, mimeType,
		originalPath, originalMtime, ingestFileOptions{exact: true}, physical...)
	return receipt.Node, err
}

// IngestFileExactTagged imports a new document and assigns existing tags atomically.
func (s *Store) IngestFileExactTagged(ctx context.Context, run IngestRun, parentID int64, name, blobHash string, size int64, mimeType, originalPath, originalMtime string, tags []string, physical ...BlobPhysical) (Node, error) {
	receipt, _, _, err := s.ingestFile(ctx, run, parentID, name, blobHash, size, mimeType,
		originalPath, originalMtime, ingestFileOptions{exact: true, tags: tags}, physical...)
	return receipt.Node, err
}

// IngestFileExactWithReceipt is the receipt-bearing form used by embedded
// immutable creation. File, version, provenance, ingest, and physical catalog
// authority commit in one metadata transaction.
func (s *Store) IngestFileExactWithReceipt(
	ctx context.Context, run IngestRun, parentID int64, name, blobHash string,
	size int64, mimeType, originalPath, originalMtime string, physical ...BlobPhysical,
) (ContentWriteReceipt, error) {
	receipt, _, _, err := s.ingestFile(ctx, run, parentID, name, blobHash, size, mimeType,
		originalPath, originalMtime, ingestFileOptions{exact: true, completeReceipt: true}, physical...)
	return receipt, err
}

type ingestFileOptions struct {
	tags              []string
	exact             bool
	completeReceipt   bool
	observeMembership bool
	// deferPhotoEnrollment lets a grouped photo import publish all of its
	// nodes before it creates one shared asset.
	deferPhotoEnrollment bool
	directoryPlan        *IngestDirectoryPlan
	skipped              *skippedIngestObservation
}

func (s *Store) ingestFile(
	ctx context.Context, run IngestRun, parentID int64, name, blobHash string,
	size int64, mimeType, originalPath, originalMtime string, options ingestFileOptions,
	physical ...BlobPhysical,
) (ContentWriteReceipt, bool, IngestDirectoryResolution, error) {
	var receipt ContentWriteReceipt
	var added bool
	var resolution IngestDirectoryResolution
	stored := false
	var skipped skippedIngestObservation
	options.skipped = &skipped
	err := s.withStorageTx(ctx, func(tx *sql.Tx) error {
		var err error
		receipt, added, resolution, err = s.ingestFileTx(ctx, tx, run, parentID,
			name, blobHash, size, mimeType, originalPath, originalMtime, options, physical...)
		if err != nil || run.state == nil || run.Stored() {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM ingests WHERE id=$1)`, run.ID()).Scan(&stored)
	})
	if err != nil {
		return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
	}
	if stored {
		run.state.stored.Store(true)
		run.state.skipped = nil
		run.state.skippedIndex = nil
	} else if skipped.nodeID != 0 {
		run.remember(skipped)
	}
	return receipt, added, resolution, nil
}

func (s *Store) ingestFileTx(
	ctx context.Context, tx *sql.Tx, run IngestRun, parentID int64, name, blobHash string,
	size int64, mimeType, originalPath, originalMtime string, options ingestFileOptions,
	physical ...BlobPhysical,
) (ContentWriteReceipt, bool, IngestDirectoryResolution, error) {
	name, err := NormalizeName(name)
	if err != nil {
		return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
	}
	if err := validateIngestRecord(run.record); err != nil {
		return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, fmt.Errorf("validating ingest run: %w", err)
	}
	if options.directoryPlan != nil {
		if err := validateIngestDirectoryPlan(*options.directoryPlan); err != nil {
			return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
	}
	var recordedMtime *string
	if originalMtime != "" {
		recordedMtime = &originalMtime
	}
	provenance := metadataProvenance{
		Type: metadataProvenanceType, NodeID: 1, IngestID: run.record.ID,
		OriginalPath: originalPath, OriginalMTime: recordedMtime,
	}
	if err := validateProvenanceFields(provenance); err != nil {
		return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, fmt.Errorf("validating ingest provenance: %w", err)
	}
	var (
		receipt    ContentWriteReceipt
		added      bool
		resolution IngestDirectoryResolution
	)
	ingestAdded := false
	if run.initialLabel != nil {
		ingestAdded, err = s.ensureIngestRunForMutationTx(ctx, tx, run)
		if err != nil {
			return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
	}
	if options.directoryPlan != nil {
		leaf, resolved, err := s.ensureIngestDirectoryTx(ctx, tx, *options.directoryPlan)
		if err != nil {
			return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
		parentID = leaf.ID
		resolution = resolved
	}
	finalName := name
	if options.exact {
		var existingID int64
		err := tx.QueryRowContext(ctx,
			`SELECT id FROM nodes WHERE parent_id = $1 AND name = $2 AND trashed_at IS NULL`,
			parentID, name).Scan(&existingID)
		switch {
		case err == nil:
			return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, fmt.Errorf("creating exact ingest %q under node %d: %w",
				name, parentID, ErrExists)
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, fmt.Errorf("checking exact ingest name %q: %w", name, err)
		}
	} else {
		var existingID int64
		var skip bool
		finalName, existingID, skip, err = resolveIngestNameTx(
			ctx, tx, parentID, name, blobHash, run.record.SourceKind, originalPath,
		)
		if err != nil {
			return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
		if skip {
			if err := s.EnsureBlobTx(ctx, tx, blobHash, size, physical...); err != nil {
				return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, fmt.Errorf("reconciling idempotent ingest content: %w", err)
			}
			receipt.Node, err = scanNode(tx.QueryRowContext(ctx,
				`SELECT `+nodeCols+` FROM `+nodeFrom+` WHERE n.id = $1`, existingID))
			if err != nil {
				return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, fmt.Errorf("reading idempotent ingest node %d: %w", existingID, err)
			}
			if options.observeMembership {
				if options.skipped != nil && run.initialLabel == nil && !run.Stored() {
					match, err := s.latestIngestObservationMatchesTx(ctx, tx, receipt.Node.ID, run, originalPath, originalMtime, receipt.Node.CurrentVersionID)
					if err != nil {
						return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
					}
					if match {
						*options.skipped = skippedIngestObservation{nodeID: receipt.Node.ID, versionID: receipt.Node.CurrentVersionID, path: originalPath, mtime: originalMtime}
						return receipt, false, resolution, nil
					}
				}
				if run.initialLabel == nil {
					ingestAdded, err = s.ensureIngestRunForMutationTx(ctx, tx, run)
					if err != nil {
						return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
					}
				}
				provenance.NodeID = receipt.Node.ID
				provenance.Identity, err = provenanceIdentity(provenance)
				if err != nil {
					return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, fmt.Errorf("identifying ingest observation for %q: %w", name, err)
				}
				receipt.Node, err = s.observeOperationalIngestTx(
					ctx, tx, run, receipt.Node, provenance, ingestAdded, receipt.Node.CurrentVersionID,
				)
				if err != nil {
					return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
				}
			}
			if !options.completeReceipt {
				return receipt, added, resolution, nil
			}
			receipt.Version, err = scanContentVersion(tx.QueryRowContext(ctx,
				`SELECT `+contentVersionCols+` FROM content_versions WHERE version_id = $1`,
				receipt.Node.CurrentVersionID,
			))
			if err != nil {
				return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, fmt.Errorf("reading idempotent ingest version of node %d: %w", existingID, err)
			}
			receipt.Physical, err = authorizedPhysicalContentTx(ctx, tx, blobHash)
			if err != nil {
				return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
			}
			return receipt, added, resolution, nil
		}
	}
	if run.initialLabel == nil {
		ingestAdded, err = s.ensureIngestRunForMutationTx(ctx, tx, run)
		if err != nil {
			return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
	}
	active, err := auditAuthorityActiveTx(ctx, tx)
	if err != nil {
		return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
	}
	var (
		authority auditAuthorityState
		scopes    []auditScopeState
		prior     Node
	)
	if active {
		prior, err = liveDirTx(ctx, tx, parentID)
		if err != nil {
			return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
		authority, scopes, _, err = s.loadAuditedNodeAuthority(ctx, tx, parentID)
		if err != nil {
			return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
	}
	operation, err := newContentVersionOperation()
	if err != nil {
		return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
	}
	var version ContentVersion
	receipt.Node, version, err = s.createFileWithOperationTx(
		ctx, tx, parentID, finalName, blobHash, size, mimeType, operation, physical...,
	)
	if err != nil {
		return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
	}
	receipt.Version = version
	provenance.NodeID = receipt.Node.ID
	provenance.Identity, err = provenanceIdentity(provenance)
	if err != nil {
		return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, fmt.Errorf("identifying provenance for %q: %w", finalName, err)
	}
	if err := validateProvenanceRecord(provenance); err != nil {
		return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, fmt.Errorf("validating provenance for %q: %w", finalName, err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO provenance (
			identity, node_id, ingest_id, original_path, original_mtime, supersedes
		 ) VALUES ($1, $2, $3, $4, $5, $6)`,
		provenance.Identity, provenance.NodeID, provenance.IngestID,
		storedString(s.postgresSchema != "", provenance.OriginalPath), provenance.OriginalMTime, provenance.Supersedes); err != nil {
		return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, fmt.Errorf("recording provenance for %q: %w", finalName, err)
	}
	binding := ProvenanceVersionBinding{
		ProvenanceIdentity: provenance.Identity,
		ContentVersionID:   version.ID,
		ObservedAt:         run.record.StartedAt,
		BasisRef:           provenanceVersionBindingBasis,
	}
	if err := s.bindProvenanceVersionTx(ctx, tx, binding); err != nil {
		return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, fmt.Errorf("binding provenance for %q: %w", finalName, err)
	}
	if run.operationalWatch {
		if err := insertWatchSourceTx(
			ctx, tx, run.record.SourceDesc, provenance.OriginalPath,
			receipt.Node.ID, blobHash, size, s.postgresSchema != "",
		); err != nil {
			return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
	}
	if run.record.SourceKind == "push" {
		source := PushSource{
			Name: run.record.SourceDesc, Ref: provenance.OriginalPath,
		}
		if err := insertPushSourceTx(ctx, tx, source, receipt.Node.ID,
			provenance.Identity, blobHash, size, run.record.StartedAt); err != nil {
			return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
	}
	if active {
		resultingParent, err := nodeByIDTx(ctx, tx, parentID)
		if err != nil {
			return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
		metadata, err := makeAuditedIngestCreationMetadata(
			run.record, provenance, ingestAdded, binding, operation.operationID,
		)
		if err != nil {
			return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
		if err := s.persistAuditedNodeCreation(
			ctx, tx, authority, scopes, prior, resultingParent,
			receipt.Node, version, operation.operationID, operation.recordedAt, &metadata,
		); err != nil {
			return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
	}
	seenTags := make(map[string]bool, len(options.tags))
	for _, name := range options.tags {
		tag, err := resolveWatchTagQuery(ctx, tx, name)
		if err != nil {
			return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
		if seenTags[tag.Name] {
			continue
		}
		seenTags[tag.Name] = true
		recordedAt := nowRFC3339()
		results, err := s.applyBatchTagsTx(ctx, tx, BatchTagRequest{TagID: tag.ID, Assign: true}, tag,
			[]batchTagTargetState{{node: receipt.Node}}, recordedAt)
		if err != nil {
			return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
		receipt.Node.Revision = results[0].Revision
		receipt.Node.ModifiedAt = recordedAt
	}

	if !options.deferPhotoEnrollment {
		if err := s.enrollNewPhotoFileTx(ctx, tx, receipt.Node); err != nil {
			return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
	}
	if options.completeReceipt {
		receipt.Physical, err = authorizedPhysicalContentTx(ctx, tx, blobHash)
		if err != nil {
			return ContentWriteReceipt{}, false, IngestDirectoryResolution{}, err
		}
	}
	added = true
	return receipt, added, resolution, nil
}

func insertWatchSourceTx(
	ctx context.Context,
	tx *sql.Tx, watchName, sourceRef string, nodeID int64, blobHash string, size int64, postgres bool,
) error {
	record := metadataWatchSource{
		Type: metadataWatchSourceType, WatchName: watchName, SourceRef: sourceRef,
		NodeID: nodeID, BlobHash: blobHash, Size: size,
	}
	if err := validateWatchSourceRecord(record); err != nil {
		return fmt.Errorf("validating watched source %q/%q: %w", watchName, sourceRef, err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO watch_sources(watch_name,source_ref,node_id,blob_hash,size)
		 VALUES($1,$2,$3,$4,$5)`,
		storedString(postgres, watchName), storedString(postgres, sourceRef), nodeID, blobHash, size,
	); err != nil {
		return fmt.Errorf("recording watched source %q/%q: %w", watchName, sourceRef, err)
	}
	return nil
}
