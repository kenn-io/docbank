package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"

	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/vaultrecord"
)

// ContentVersion is one immutable byte identity recorded for a stable file
// node. Initial ingest creates content_create records, verified replacement
// adds content_replace heads, and reversion adds content_revert heads that
// retain their source identity.
type ContentVersion struct {
	ID                    string
	NodeID                int64
	BlobHash              string
	MD5                   string
	Size                  int64
	MimeType              string
	RecordedAt            string
	NodeRevision          int64
	IntroducedOperationID string
	TransitionKind        string
	SourceVersionID       *string
}

// ContentVersionView binds a file node and one of its retained versions to the
// same read snapshot.
type ContentVersionView struct {
	Node    Node
	Version ContentVersion
}

const contentVersionCols = `version_id, node_id, blob_hash,
	COALESCE((SELECT md5 FROM blob_checksums WHERE blob_sha256=content_versions.blob_hash), ''), size,
	COALESCE(mime_type, ''), recorded_at, node_revision,
	introduced_operation_id, transition_kind, source_version_id`

func insertContentVersionTx(ctx context.Context, tx *sql.Tx, row metadataContentVersion, postgres bool) error {
	const columns = "version_id,node_id,blob_hash,size,mime_type,recorded_at,node_revision,introduced_operation_id,transition_kind,source_version_id"
	const values = "$1,$2,$3,$4,$5,$6,$7,$8,$9,$10"
	statement := `INSERT INTO content_versions(` + columns + `) VALUES(` + values + `)`
	args := []any{row.VersionID, row.NodeID, row.BlobHash, row.Size, storedOptionalString(postgres, row.MIMEType),
		row.RecordedAt, row.NodeRevision, row.IntroducedOperationID, row.TransitionKind, row.SourceVersionID}
	if postgres {
		statement = `INSERT INTO content_versions(` + columns + `,query_mime_family) VALUES(` + values + `,$11)`
		args = append(args, postgresMIMEFamily(row.MIMEType))
	}
	_, err := tx.ExecContext(ctx, statement, args...)
	return err
}

func postgresMIMEFamily(mediaType *string) *string {
	if mediaType != nil {
		if family := query.MediaFamilyForDeclaration(*mediaType); family != "" {
			return new(family)
		}
	}
	return nil
}

func scanContentVersion(row interface{ Scan(args ...any) error }) (ContentVersion, error) {
	var v ContentVersion
	err := row.Scan(&v.ID, &v.NodeID, &v.BlobHash, &v.MD5, &v.Size, &v.MimeType,
		&v.RecordedAt, &v.NodeRevision, &v.IntroducedOperationID,
		&v.TransitionKind, &v.SourceVersionID)
	if errors.Is(err, sql.ErrNoRows) {
		return ContentVersion{}, ErrNotFound
	}
	if err != nil {
		return ContentVersion{}, fmt.Errorf("scanning content version: %w", err)
	}
	return v, nil
}

// ContentVersionByID returns one version by its globally stable identity.
func (s *Store) ContentVersionByID(ctx context.Context, id string) (ContentVersion, error) {
	if err := validateUUIDv4(id); err != nil {
		return ContentVersion{}, fmt.Errorf("content version %q: %w", id, ErrNotFound)
	}
	v, err := scanContentVersion(s.db.QueryRowContext(ctx,
		`SELECT `+contentVersionCols+` FROM content_versions WHERE version_id = $1`, id))
	if err != nil {
		return ContentVersion{}, fmt.Errorf("content version %q: %w", id, err)
	}
	return v, nil
}

// ContentVersionViewByID returns one node-owned version and its node authority
// from a single read transaction.
func (s *Store) ContentVersionViewByID(
	ctx context.Context, nodeID int64, versionID string,
) (ContentVersionView, error) {
	if err := validateUUIDv4(versionID); err != nil {
		return ContentVersionView{}, fmt.Errorf(
			"content version %q: %w", versionID, ErrNotFound,
		)
	}
	// The node and retained version must survive concurrent pruning in the
	// same snapshot; PostgreSQL's default takes a new snapshot per statement.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return ContentVersionView{}, fmt.Errorf("starting content-version snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	node, err := nodeByIDTx(ctx, tx, nodeID)
	if err != nil {
		return ContentVersionView{}, err
	}
	version, err := scanContentVersion(tx.QueryRowContext(ctx,
		`SELECT `+contentVersionCols+`
		 FROM content_versions WHERE version_id = $1 AND node_id = $2`,
		versionID, nodeID))
	if err != nil {
		return ContentVersionView{}, fmt.Errorf(
			"content version %q of node %d: %w", versionID, nodeID, err,
		)
	}
	if err := tx.Commit(); err != nil {
		return ContentVersionView{}, fmt.Errorf("closing content-version snapshot: %w", err)
	}
	return ContentVersionView{Node: node, Version: version}, nil
}

// ContentVersions lists one bounded page newest-first and returns the total
// number of versions recorded for the node.
func (s *Store) ContentVersions(
	ctx context.Context, nodeID int64, limit, offset int,
) ([]ContentVersion, int, error) {
	if limit < 1 || limit > 1000 {
		return nil, 0, errors.New("content-version limit must be between 1 and 1000")
	}
	if offset < 0 {
		return nil, 0, errors.New("content-version offset must not be negative")
	}
	// Existence, kind, total, and page are deliberately one statement so a
	// concurrent trash-empty observes either side of deletion, never a mixture.
	rows, err := s.db.QueryContext(ctx,
		`WITH target AS (
		   SELECT kind FROM nodes WHERE id = $1
		 ), page AS (
		   SELECT version_id, node_id, blob_hash, size, mime_type, recorded_at,
		          node_revision, introduced_operation_id, transition_kind,
		          source_version_id
		   FROM content_versions
		   WHERE node_id = $1
		   ORDER BY node_revision DESC, version_id LIMIT $2 OFFSET $3
		 ), totals AS (
		   SELECT COUNT(*) AS total FROM content_versions WHERE node_id = $1
		 )
		 SELECT target.kind, totals.total,
		        COALESCE(page.version_id, ''), COALESCE(page.node_id, 0),
		        COALESCE(page.blob_hash, ''),
		        COALESCE((SELECT md5 FROM blob_checksums WHERE blob_sha256=page.blob_hash), ''),
		        COALESCE(page.size, 0),
		        COALESCE(page.mime_type, ''), COALESCE(page.recorded_at, ''),
		        COALESCE(page.node_revision, 0),
		        COALESCE(page.introduced_operation_id, ''),
		        COALESCE(page.transition_kind, ''), page.source_version_id
		 FROM target CROSS JOIN totals LEFT JOIN page ON true
		 ORDER BY page.node_revision DESC, page.version_id`,
		nodeID, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("listing content versions of node %d: %w", nodeID, err)
	}
	defer func() { _ = rows.Close() }()
	versions := make([]ContentVersion, 0)
	var total int
	found := false
	for rows.Next() {
		found = true
		var kind string
		var v ContentVersion
		if err := rows.Scan(&kind, &total, &v.ID, &v.NodeID, &v.BlobHash, &v.MD5, &v.Size,
			&v.MimeType, &v.RecordedAt, &v.NodeRevision, &v.IntroducedOperationID,
			&v.TransitionKind, &v.SourceVersionID); err != nil {
			return nil, 0, fmt.Errorf("listing content versions of node %d: scanning page: %w", nodeID, err)
		}
		if kind != "file" {
			return nil, 0, fmt.Errorf("node %d: %w", nodeID, ErrNotFile)
		}
		if v.ID != "" {
			versions = append(versions, v)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("listing content versions of node %d: %w", nodeID, err)
	}
	if !found {
		return nil, 0, fmt.Errorf("node %d: %w", nodeID, ErrNotFound)
	}
	return versions, total, nil
}

// ReplaceContent installs one already-durable blob as a file's new immutable
// head. Unless ifRev is UnconditionalRev, the node must still be at ifRev;
// version creation, pointer replacement, and the node revision bump commit as
// one transaction.
func (s *Store) ReplaceContent(
	ctx context.Context, nodeID, ifRev int64, blobHash string, size int64, mimeType string,
	physical ...BlobPhysical,
) (Node, ContentVersion, error) {
	receipt, err := s.ReplaceContentWithReceipt(
		ctx, nodeID, ifRev, blobHash, size, mimeType, physical...,
	)
	return receipt.Node, receipt.Version, err
}

// ReplaceContentWithReceipt installs a new immutable head and returns its
// complete authority from the committing transaction.
func (s *Store) ReplaceContentWithReceipt(
	ctx context.Context, nodeID, ifRev int64, blobHash string, size int64, mimeType string,
	physical ...BlobPhysical,
) (ContentWriteReceipt, error) {
	if size < 0 {
		return ContentWriteReceipt{}, errors.New("content size must not be negative")
	}
	if err := validateUTF8Field("content MIME type", mimeType); err != nil {
		return ContentWriteReceipt{}, err
	}
	var receipt ContentWriteReceipt
	err := s.withStorageTx(ctx, func(tx *sql.Tx) error {
		n, err := nodeByIDTx(ctx, tx, nodeID)
		if err != nil {
			return err
		}
		receipt.Node, receipt.Version, err = s.replaceContentTx(
			ctx, tx, n, ifRev, blobHash, size, mimeType, physical...,
		)
		if err != nil {
			return err
		}
		receipt.Physical, err = authorizedPhysicalContentTx(ctx, tx, blobHash)
		return err
	})
	if err != nil {
		return ContentWriteReceipt{}, err
	}
	return receipt, nil
}

// ConfirmContentWithReceipt confirms that a file still has the expected
// immutable head while reconciling a newly published physical receipt. It is
// the transactional completion path for an otherwise idempotent write.
func (s *Store) ConfirmContentWithReceipt(
	ctx context.Context, nodeID, ifRev int64, blobHash string, size int64, mimeType string,
	physical ...BlobPhysical,
) (ContentWriteReceipt, error) {
	if size < 0 {
		return ContentWriteReceipt{}, errors.New("content size must not be negative")
	}
	if err := validateUTF8Field("content MIME type", mimeType); err != nil {
		return ContentWriteReceipt{}, err
	}
	var receipt ContentWriteReceipt
	err := s.withStorageTx(ctx, func(tx *sql.Tx) error {
		n, err := nodeByIDTx(ctx, tx, nodeID)
		if err != nil {
			return err
		}
		receipt, err = s.confirmContentWithReceiptTx(
			ctx, tx, n, ifRev, blobHash, size, mimeType, physical...,
		)
		return err
	})
	if err != nil {
		return ContentWriteReceipt{}, err
	}
	return receipt, nil
}

// ConfirmIngestedContentWithReceipt is the idempotent completion path for an
// embedded immutable create with provenance. It succeeds only when the
// existing node has the same content authority and an active matching source
// fact, so a retry cannot silently claim evidence that was never recorded.
func (s *Store) ConfirmIngestedContentWithReceipt(
	ctx context.Context, nodeID, ifRev int64, blobHash string, size int64, mimeType,
	sourceKind, sourceDescription, sourceReference, sourceModifiedAt string,
	physical ...BlobPhysical,
) (ContentWriteReceipt, error) {
	if size < 0 {
		return ContentWriteReceipt{}, errors.New("content size must not be negative")
	}
	if err := validateUTF8Field("content MIME type", mimeType); err != nil {
		return ContentWriteReceipt{}, err
	}
	if err := validateProvenanceSourceFields(
		sourceKind, sourceDescription, sourceReference, sourceModifiedAt,
	); err != nil {
		return ContentWriteReceipt{}, err
	}
	storedSourceKind := vaultrecord.CallerSuppliedSourceKindPrefix + sourceKind
	var receipt ContentWriteReceipt
	err := s.withStorageTx(ctx, func(tx *sql.Tx) error {
		n, err := nodeByIDTx(ctx, tx, nodeID)
		if err != nil {
			return err
		}
		receipt, err = s.confirmContentWithReceiptTx(
			ctx, tx, n, ifRev, blobHash, size, mimeType, physical...,
		)
		if err != nil {
			return err
		}
		matched, err := activeProvenanceMatchesTx(
			ctx, tx, nodeID, storedSourceKind, sourceDescription,
			sourceReference, sourceModifiedAt,
		)
		if err != nil {
			return err
		}
		if !matched {
			return fmt.Errorf("node %d: %w", nodeID, ErrProvenanceMismatch)
		}
		return nil
	})
	if err != nil {
		return ContentWriteReceipt{}, err
	}
	return receipt, nil
}

// ReplaceContentForIngest applies a logical operational import to an existing
// file. A changed head and its collection membership commit together; an
// identical head records only the new observation and reports changed=false.
func (s *Store) ReplaceContentForIngest(
	ctx context.Context, run IngestRun, nodeID, ifRev int64,
	blobHash string, size int64, mimeType, originalPath, originalMtime string,
	physical ...BlobPhysical,
) (ContentWriteReceipt, bool, error) {
	if size < 0 {
		return ContentWriteReceipt{}, false, errors.New("content size must not be negative")
	}
	if err := validateUTF8Field("content MIME type", mimeType); err != nil {
		return ContentWriteReceipt{}, false, err
	}
	if err := validateIngestRecord(run.record); err != nil {
		return ContentWriteReceipt{}, false, fmt.Errorf("validating ingest run: %w", err)
	}
	if err := requireOperationalIngestRun(run); err != nil {
		return ContentWriteReceipt{}, false, err
	}
	var recordedMtime *string
	if originalMtime != "" {
		recordedMtime = &originalMtime
	}
	fact := metadataProvenance{
		Type: vaultrecord.MetadataProvenanceType, NodeID: nodeID, IngestID: run.ID(),
		OriginalPath: originalPath, OriginalMTime: recordedMtime,
	}
	if err := validateProvenanceFields(fact); err != nil {
		return ContentWriteReceipt{}, false, fmt.Errorf("validating ingest provenance: %w", err)
	}
	identity, err := provenanceIdentity(fact)
	if err != nil {
		return ContentWriteReceipt{}, false, fmt.Errorf("identifying ingest observation: %w", err)
	}
	fact.Identity = identity
	var (
		receipt ContentWriteReceipt
		changed bool
		stored  bool
	)
	err = s.withStorageTx(ctx, func(tx *sql.Tx) error {
		prior, err := nodeByIDTx(ctx, tx, nodeID)
		if err != nil {
			return err
		}
		sameContent := prior.BlobHash == blobHash && prior.Size == size
		if sameContent {
			receipt, err = s.confirmContentWithReceiptTx(
				ctx, tx, prior, ifRev, blobHash, size, prior.MimeType, physical...,
			)
		} else {
			receipt.Node, receipt.Version, err = s.replaceContentTx(
				ctx, tx, prior, ifRev, blobHash, size, mimeType, physical...,
			)
			changed = err == nil
		}
		if err != nil {
			return err
		}
		if sameContent && run.initialLabel == nil {
			match, err := s.latestIngestObservationMatchesTx(ctx, tx, nodeID, run, originalPath, originalMtime, receipt.Node.CurrentVersionID)
			if err != nil {
				return err
			}
			if match {
				return nil
			}
		}
		ingestAdded, err := s.ensureIngestRunForMutationTx(ctx, tx, run)
		if err != nil {
			return err
		}
		stored = true
		receipt.Node, err = s.observeOperationalIngestTx(
			ctx, tx, run, receipt.Node, fact, ingestAdded, receipt.Node.CurrentVersionID,
		)
		if err != nil {
			return err
		}
		receipt.Physical, err = authorizedPhysicalContentTx(ctx, tx, blobHash)
		return err
	})
	if err != nil {
		return ContentWriteReceipt{}, false, err
	}
	if stored && run.state != nil {
		run.state.stored.Store(true)
	}
	return receipt, changed, nil
}

func (s *Store) confirmContentWithReceiptTx(
	ctx context.Context,
	tx *sql.Tx, n Node, ifRev int64, blobHash string, size int64, mimeType string,
	physical ...BlobPhysical,
) (ContentWriteReceipt, error) {
	if n.TrashedAt != nil {
		return ContentWriteReceipt{}, fmt.Errorf("node %d is trashed: %w", n.ID, ErrNotFound)
	}
	if n.IsDir() {
		return ContentWriteReceipt{}, fmt.Errorf("node %d: %w", n.ID, ErrNotFile)
	}
	if n.Revision != ifRev || n.BlobHash != blobHash || n.Size != size || n.MimeType != mimeType {
		return ContentWriteReceipt{}, fmt.Errorf(
			"node %d content changed while confirming revision %d: %w",
			n.ID, ifRev, ErrStaleRevision,
		)
	}
	if err := s.EnsureBlobTx(ctx, tx, blobHash, size, physical...); err != nil {
		return ContentWriteReceipt{}, err
	}
	receipt := ContentWriteReceipt{Node: n}
	var err error
	receipt.Version, err = scanContentVersion(tx.QueryRowContext(ctx,
		`SELECT `+contentVersionCols+` FROM content_versions WHERE version_id = $1`,
		n.CurrentVersionID,
	))
	if err != nil {
		return ContentWriteReceipt{}, fmt.Errorf("reading current version of node %d: %w", n.ID, err)
	}
	receipt.Physical, err = authorizedPhysicalContentTx(ctx, tx, blobHash)
	if err != nil {
		return ContentWriteReceipt{}, err
	}
	return receipt, nil
}

// SyncWatchedContent resolves a watched source's stable node and compares the
// incoming bytes with the last bytes accepted from that source. The source
// cursor is deliberately independent of the node's selected version: a manual
// edit or revert must survive daemon restart when the source did not change.
func (s *Store) SyncWatchedContent(
	ctx context.Context, watchName, sourceRef, blobHash string, size int64, mimeType string, queue bool,
	physical ...BlobPhysical,
) (Node, ContentVersion, bool, error) {
	if err := validateWatchSourceRecord(metadataWatchSource{
		Type: metadataWatchSourceType, WatchName: watchName, SourceRef: sourceRef,
		NodeID: 1, BlobHash: blobHash, Size: size,
	}); err != nil {
		return Node{}, ContentVersion{}, false, err
	}
	if err := validateUTF8Field("content MIME type", mimeType); err != nil {
		return Node{}, ContentVersion{}, false, err
	}
	var (
		updated Node
		version ContentVersion
		changed bool
	)
	err := s.withStorageTx(ctx, func(tx *sql.Tx) error {
		cursor, n, err := watchTargetTx(ctx, tx, watchName, sourceRef, s.postgresSchema != "")
		if err != nil {
			return err
		}
		if cursor.Matches(blobHash, size) {
			if err := s.EnsureBlobTx(ctx, tx, blobHash, size, physical...); err != nil {
				return fmt.Errorf("reconciling unchanged watched content: %w", err)
			}
			if n.BlobHash != blobHash {
				if _, err := requirePhysicalAuthorityTx(ctx, tx, n.BlobHash); err != nil {
					return fmt.Errorf("checking unchanged watched content: %w", err)
				}
			}
			updated = n
			return nil
		}
		if n.BlobHash == blobHash && n.Size == size {
			if err := s.EnsureBlobTx(ctx, tx, blobHash, size, physical...); err != nil {
				return fmt.Errorf("checking unchanged watched content: %w", err)
			}
			updated = n
			return updateWatchSourceTx(ctx, tx, watchName, sourceRef, blobHash, size, s.postgresSchema != "", false, "")
		}
		updated, version, err = s.replaceContentTx(
			ctx, tx, n, UnconditionalRev, blobHash, size, mimeType, physical...,
		)
		if err != nil {
			return err
		}
		if err := updateWatchSourceTx(ctx, tx, watchName, sourceRef, blobHash, size, s.postgresSchema != "", queue, version.ID); err != nil {
			return err
		}
		changed = true
		return nil
	})
	if err != nil {
		return Node{}, ContentVersion{}, false, err
	}
	return updated, version, changed, nil
}

type watchSourceState struct {
	nodeID   int64
	blobHash string
	size     int64
}

func (s watchSourceState) Matches(hash string, size int64) bool {
	return s.blobHash == hash && s.size == size
}

// WatchedTarget pairs the live file name with the last content seen by the watch.
type WatchedTarget struct {
	watchSourceState

	Name string
}

// WatchTarget resolves a watched source before preparing its content.
func (s *Store) WatchTarget(ctx context.Context, watchName, sourceRef string) (WatchedTarget, error) {
	cursor, node, err := watchTargetTx(ctx, s.db, watchName, sourceRef, s.postgresSchema != "")
	return WatchedTarget{Name: node.Name, watchSourceState: cursor}, err
}

// watchTargetTx resolves a recorded watched source to the live file its edits replace.
func watchTargetTx(ctx context.Context, q rowQuerier, watchName, sourceRef string, postgres bool) (watchSourceState, Node, error) {
	cursor, err := watchSourceTx(ctx, q, watchName, sourceRef, postgres)
	if err != nil {
		return watchSourceState{}, Node{}, err
	}
	n, err := nodeByIDQuery(ctx, q, cursor.nodeID)
	if err != nil {
		return watchSourceState{}, Node{}, err
	}
	if n.TrashedAt != nil {
		return watchSourceState{}, Node{}, fmt.Errorf("watched source %q/%q maps to document id:%d: %w", watchName, sourceRef, n.ID, ErrWatchSourceTrashed)
	}
	return cursor, n, validateContentReplacementTarget(n, UnconditionalRev)
}

func watchSourceTx(
	ctx context.Context, tx rowQuerier, watchName, sourceRef string, postgres bool,
) (watchSourceState, error) {
	var state watchSourceState
	err := tx.QueryRowContext(ctx, `
		SELECT node_id, blob_hash, size
		FROM watch_sources
		WHERE watch_name = $1 AND source_ref = $2`,
		storedString(postgres, watchName), storedString(postgres, sourceRef),
	).Scan(&state.nodeID, &state.blobHash, &state.size)
	if errors.Is(err, sql.ErrNoRows) {
		return watchSourceState{}, ErrNotFound
	}
	if err != nil {
		return watchSourceState{}, fmt.Errorf(
			"resolving watched source %q/%q: %w", watchName, sourceRef, err,
		)
	}
	return state, nil
}

func updateWatchSourceTx(
	ctx context.Context, tx *sql.Tx, watchName, sourceRef, blobHash string, size int64, postgres, queue bool, versionID string,
) error {
	result, err := tx.ExecContext(ctx, `
		UPDATE watch_sources SET blob_hash = $1, size = $2,
			pending_version_id = CASE WHEN $3 = '' THEN pending_version_id WHEN $4 THEN $3 ELSE NULL END
		WHERE watch_name = $5 AND source_ref = $6`,
		blobHash, size, versionID, queue, storedString(postgres, watchName), storedString(postgres, sourceRef),
	)
	if err != nil {
		return fmt.Errorf("updating watched source %q/%q: %w", watchName, sourceRef, err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("checking watched source update %q/%q: %w", watchName, sourceRef, err)
	}
	if updated != 1 {
		return fmt.Errorf("updating watched source %q/%q: %w", watchName, sourceRef, ErrNotFound)
	}
	return nil
}

func (s *Store) replaceContentTx(
	ctx context.Context, tx *sql.Tx, n Node, ifRev int64,
	blobHash string, size int64, mimeType string, physical ...BlobPhysical,
) (Node, ContentVersion, error) {
	if err := validateContentReplacementTarget(n, ifRev); err != nil {
		return Node{}, ContentVersion{}, err
	}
	audited, err := auditAuthorityActiveTx(ctx, tx)
	if err != nil {
		return Node{}, ContentVersion{}, err
	}
	if audited {
		return installAuditedContentVersionTx(
			ctx, tx, s, n, blobHash, size, mimeType, "content_replace", nil, physical...,
		)
	}
	if err := s.EnsureBlobTx(ctx, tx, blobHash, size, physical...); err != nil {
		return Node{}, ContentVersion{}, err
	}
	return s.installContentVersionTx(
		ctx, tx, n, blobHash, size, mimeType, "content_replace", nil,
	)
}

// RevertContent creates a new immutable head with the exact content authority
// and media type of sourceVersionID. It records the source identity rather than
// rewinding the node or changing any historical row.
func (s *Store) RevertContent(
	ctx context.Context, nodeID, ifRev int64, sourceVersionID string,
) (Node, ContentVersion, ContentVersion, error) {
	if err := validateUUIDv4(sourceVersionID); err != nil {
		return Node{}, ContentVersion{}, ContentVersion{},
			fmt.Errorf("content version %q: %w", sourceVersionID, ErrNotFound)
	}
	var (
		updated Node
		version ContentVersion
		source  ContentVersion
	)
	err := s.withStorageTx(ctx, func(tx *sql.Tx) error {
		n, err := nodeByIDTx(ctx, tx, nodeID)
		if err != nil {
			return err
		}
		if err := validateContentReplacementTarget(n, ifRev); err != nil {
			return err
		}
		source, err = scanContentVersion(tx.QueryRowContext(ctx,
			`SELECT `+contentVersionCols+` FROM content_versions WHERE version_id = $1`, sourceVersionID))
		if err != nil {
			return fmt.Errorf("content version %q: %w", sourceVersionID, err)
		}
		if source.NodeID != nodeID {
			return fmt.Errorf("content version %s belongs to node %d, not node %d: %w",
				source.ID, source.NodeID, nodeID, ErrVersionNodeMismatch)
		}
		if source.ID == n.CurrentVersionID {
			return fmt.Errorf("content version %s is the current head of node %d: %w",
				source.ID, nodeID, ErrVersionAlreadyCurrent)
		}
		if source.NodeRevision >= n.Revision+1 {
			return fmt.Errorf("source version %s revision %d is not older than node %d next revision %d",
				source.ID, source.NodeRevision, nodeID, n.Revision+1)
		}
		catalogSize, err := requirePhysicalAuthorityTx(ctx, tx, source.BlobHash)
		if err != nil {
			return fmt.Errorf("checking source blob %s: %w", source.BlobHash, err)
		}
		if catalogSize != source.Size {
			return fmt.Errorf("source version %s records %d bytes but blob %s records %d",
				source.ID, source.Size, source.BlobHash, catalogSize)
		}
		audited, err := auditAuthorityActiveTx(ctx, tx)
		if err != nil {
			return err
		}
		if audited {
			updated, version, err = installAuditedContentVersionTx(
				ctx, tx, s, n, source.BlobHash, source.Size, source.MimeType,
				"content_revert", &source.ID,
			)
			return err
		}
		updated, version, err = s.installContentVersionTx(
			ctx, tx, n, source.BlobHash, source.Size, source.MimeType, "content_revert", &source.ID,
		)
		return err
	})
	if err != nil {
		return Node{}, ContentVersion{}, ContentVersion{}, err
	}
	return updated, version, source, nil
}

func (s *Store) installContentVersionTx(
	ctx context.Context, tx *sql.Tx, n Node, blobHash string, size int64, mimeType, transitionKind string,
	sourceVersionID *string,
) (Node, ContentVersion, error) {
	operation, err := newContentVersionOperation()
	if err != nil {
		return Node{}, ContentVersion{}, err
	}
	return s.installContentVersionWithOperationTx(
		ctx, tx, n, blobHash, size, mimeType, transitionKind, sourceVersionID, operation,
	)
}

type contentVersionOperation struct {
	versionID   string
	operationID string
	recordedAt  string
}

func newContentVersionOperation() (contentVersionOperation, error) {
	versionID, err := newDisplayUUID("version")
	if err != nil {
		return contentVersionOperation{}, err
	}
	operationID, err := newDisplayUUID("version-operation")
	if err != nil {
		return contentVersionOperation{}, err
	}
	return contentVersionOperation{
		versionID: versionID, operationID: operationID, recordedAt: catalogTimestamp(),
	}, nil
}

func (s *Store) installContentVersionWithOperationTx(
	ctx context.Context, tx *sql.Tx, n Node, blobHash string, size int64, mimeType, transitionKind string,
	sourceVersionID *string, operation contentVersionOperation,
) (Node, ContentVersion, error) {
	newRevision := n.Revision + 1
	var recordedMIME *string
	if mimeType != "" {
		recordedMIME = &mimeType
	}
	if err := insertContentVersionTx(ctx, tx, metadataContentVersion{
		VersionID: operation.versionID, NodeID: n.ID, BlobHash: blobHash, Size: size, MIMEType: recordedMIME,
		RecordedAt: operation.recordedAt, NodeRevision: newRevision, IntroducedOperationID: operation.operationID,
		TransitionKind: transitionKind, SourceVersionID: sourceVersionID,
	}, s.postgresSchema != ""); err != nil {
		return Node{}, ContentVersion{}, fmt.Errorf(
			"recording %s content version for node %d: %w", transitionKind, n.ID, err)
	}
	if err := s.promoteContentBlobTx(ctx, tx, blobHash); err != nil {
		return Node{}, ContentVersion{}, err
	}
	if err := s.queueVersionTextTx(ctx, tx, operation.versionID, blobHash, mimeType, size); err != nil {
		return Node{}, ContentVersion{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE nodes SET current_version_id = $1, revision = $2, modified_at = $3 WHERE id = $4`,
		operation.versionID, newRevision, operation.recordedAt, n.ID); err != nil {
		return Node{}, ContentVersion{}, fmt.Errorf(
			"installing %s content version for node %d: %w", transitionKind, n.ID, err)
	}
	if err := invalidateVectorMembershipTx(ctx, tx, s.postgresSchema != "", `SELECT vector_space_id FROM embedding_heads
	 WHERE content_version_id IN ($1,$2)`, n.CurrentVersionID, operation.versionID); err != nil {
		return Node{}, ContentVersion{}, err
	}
	updated, err := nodeByIDTx(ctx, tx, n.ID)
	if err != nil {
		return Node{}, ContentVersion{}, err
	}
	if n.MimeType != updated.MimeType {
		if id, ok, err := photoAssetOwningNodeTx(ctx, tx, n.ID); err != nil {
			return Node{}, ContentVersion{}, err
		} else if ok {
			if err := s.refreshPhotoDisplaysTx(ctx, tx, []string{id}, true); err != nil {
				return Node{}, ContentVersion{}, err
			}
		}
	}
	if err := s.refreshPhotoTimelineTx(ctx, tx, n.ID); err != nil {
		return Node{}, ContentVersion{}, err
	}
	if err := s.refreshNodePhotoWorkTx(ctx, tx, updated, &n); err != nil {
		return Node{}, ContentVersion{}, err
	}
	version, err := scanContentVersion(tx.QueryRowContext(ctx,
		`SELECT `+contentVersionCols+` FROM content_versions WHERE version_id = $1`, operation.versionID))
	if err != nil {
		return Node{}, ContentVersion{}, err
	}
	if err := recordVaultChangesTx(ctx, tx, "version_added", n.ID); err != nil {
		return Node{}, ContentVersion{}, err
	}
	return updated, version, nil
}

// CheckContentReplacementTarget performs the cheap target and revision checks
// before a caller streams bytes. ReplaceContent repeats them transactionally,
// because this preflight is an optimization rather than mutation authority.
func (s *Store) CheckContentReplacementTarget(ctx context.Context, nodeID, ifRev int64) error {
	return s.withStorageTx(ctx, func(tx *sql.Tx) error {
		n, err := nodeByIDTx(ctx, tx, nodeID)
		if err != nil {
			return err
		}
		if err := validateContentReplacementTarget(n, ifRev); err != nil {
			return err
		}
		audited, err := auditAuthorityActiveTx(ctx, tx)
		if err != nil || !audited {
			return err
		}
		var member bool
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM audit_memberships WHERE node_id=$1)`, nodeID,
		).Scan(&member); err != nil {
			return fmt.Errorf("checking audit membership for node %d: %w", nodeID, err)
		}
		if !member {
			return unsupportedAuditedNodeMutation(nodeID)
		}
		return nil
	})
}

func validateContentReplacementTarget(n Node, ifRev int64) error {
	if n.TrashedAt != nil {
		return fmt.Errorf("node %d is trashed: %w", n.ID, ErrNotFound)
	}
	if n.IsDir() {
		return fmt.Errorf("node %d: %w", n.ID, ErrNotFile)
	}
	if ifRev != UnconditionalRev && n.Revision != ifRev {
		return fmt.Errorf("node %d at revision %d, expected %d: %w",
			n.ID, n.Revision, ifRev, ErrStaleRevision)
	}
	if n.Revision == math.MaxInt64 {
		return fmt.Errorf("node %d revision cannot advance beyond %d", n.ID, n.Revision)
	}
	return nil
}
