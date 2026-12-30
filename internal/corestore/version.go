package corestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"

	"go.kenn.io/docbank/internal/query"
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

const ContentVersionCols = `version_id, node_id, blob_hash,
	COALESCE((SELECT md5 FROM blob_checksums WHERE blob_sha256=content_versions.blob_hash), ''), size,
	COALESCE(mime_type, ''), recorded_at, node_revision,
	introduced_operation_id, transition_kind, source_version_id`

func PostgresMIMEFamily(mediaType *string) *string {
	if mediaType != nil {
		if family := query.MediaFamilyForDeclaration(*mediaType); family != "" {
			return new(family)
		}
	}
	return nil
}

func ScanContentVersion(row interface{ Scan(args ...any) error }) (ContentVersion, error) {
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
func (s *Core) ContentVersionByID(ctx context.Context, id string) (ContentVersion, error) {
	if err := ValidateUUIDv4(id); err != nil {
		return ContentVersion{}, fmt.Errorf("content version %q: %w", id, ErrNotFound)
	}
	v, err := ScanContentVersion(s.DB.QueryRowContext(ctx,
		`SELECT `+ContentVersionCols+` FROM content_versions WHERE version_id = $1`, id))
	if err != nil {
		return ContentVersion{}, fmt.Errorf("content version %q: %w", id, err)
	}
	return v, nil
}

// ContentVersionViewByID returns one node-owned version and its node authority
// from a single read transaction.
func (s *Core) ContentVersionViewByID(
	ctx context.Context, nodeID int64, versionID string,
) (ContentVersionView, error) {
	if err := ValidateUUIDv4(versionID); err != nil {
		return ContentVersionView{}, fmt.Errorf(
			"content version %q: %w", versionID, ErrNotFound,
		)
	}
	// The node and retained version must survive concurrent pruning in the
	// same snapshot; PostgreSQL's default takes a new snapshot per statement.
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return ContentVersionView{}, fmt.Errorf("starting content-version snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	node, err := NodeByIDTx(ctx, tx, nodeID)
	if err != nil {
		return ContentVersionView{}, err
	}
	version, err := ScanContentVersion(tx.QueryRowContext(ctx,
		`SELECT `+ContentVersionCols+`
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
func (s *Core) ContentVersions(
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
	rows, err := s.DB.QueryContext(ctx,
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

// ConfirmContentWithReceipt confirms that a file still has the expected
// immutable head while reconciling a newly published physical receipt. It is
// the transactional completion path for an otherwise idempotent write.
func (s *Core) ConfirmContentWithReceipt(
	ctx context.Context, nodeID, ifRev int64, blobHash string, size int64, mimeType string,
	physical ...BlobPhysical,
) (ContentWriteReceipt, error) {
	if size < 0 {
		return ContentWriteReceipt{}, errors.New("content size must not be negative")
	}
	if err := ValidateUTF8Field("content MIME type", mimeType); err != nil {
		return ContentWriteReceipt{}, err
	}
	var receipt ContentWriteReceipt
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		n, err := NodeByIDTx(ctx, tx, nodeID)
		if err != nil {
			return err
		}
		receipt, err = s.ConfirmContentWithReceiptTx(
			ctx, tx, n, ifRev, blobHash, size, mimeType, physical...,
		)
		return err
	})
	if err != nil {
		return ContentWriteReceipt{}, err
	}
	return receipt, nil
}

func (s *Core) ConfirmContentWithReceiptTx(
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
	receipt.Version, err = ScanContentVersion(tx.QueryRowContext(ctx,
		`SELECT `+ContentVersionCols+` FROM content_versions WHERE version_id = $1`,
		n.CurrentVersionID,
	))
	if err != nil {
		return ContentWriteReceipt{}, fmt.Errorf("reading current version of node %d: %w", n.ID, err)
	}
	receipt.Physical, err = AuthorizedPhysicalContentTx(ctx, tx, blobHash)
	if err != nil {
		return ContentWriteReceipt{}, err
	}
	return receipt, nil
}

type WatchSourceState struct {
	NodeID   int64
	BlobHash string
	Size     int64
}

func (s WatchSourceState) Matches(hash string, size int64) bool {
	return s.BlobHash == hash && s.Size == size
}

// WatchedTarget pairs the live file name with the last content seen by the watch.
type WatchedTarget struct {
	WatchSourceState

	Name string
}

// WatchTarget resolves a watched source before preparing its content.
func (s *Core) WatchTarget(ctx context.Context, watchName, sourceRef string) (WatchedTarget, error) {
	cursor, node, err := WatchTargetTx(ctx, s.DB, watchName, sourceRef, s.PostgresSchema != "")
	return WatchedTarget{Name: node.Name, WatchSourceState: cursor}, err
}

// WatchTargetTx resolves a recorded watched source to the live file its edits replace.
func WatchTargetTx(ctx context.Context, q RowQuerier, watchName, sourceRef string, postgres bool) (WatchSourceState, Node, error) {
	cursor, err := WatchSourceTx(ctx, q, watchName, sourceRef, postgres)
	if err != nil {
		return WatchSourceState{}, Node{}, err
	}
	n, err := NodeByIDQuery(ctx, q, cursor.NodeID)
	if err != nil {
		return WatchSourceState{}, Node{}, err
	}
	if n.TrashedAt != nil {
		return WatchSourceState{}, Node{}, fmt.Errorf("watched source %q/%q maps to document id:%d: %w", watchName, sourceRef, n.ID, ErrWatchSourceTrashed)
	}
	return cursor, n, ValidateContentReplacementTarget(n, UnconditionalRev)
}

func WatchSourceTx(
	ctx context.Context, tx RowQuerier, watchName, sourceRef string, postgres bool,
) (WatchSourceState, error) {
	var state WatchSourceState
	err := tx.QueryRowContext(ctx, `
		SELECT node_id, blob_hash, size
		FROM watch_sources
		WHERE watch_name = $1 AND source_ref = $2`,
		StoredString(postgres, watchName), StoredString(postgres, sourceRef),
	).Scan(&state.NodeID, &state.BlobHash, &state.Size)
	if errors.Is(err, sql.ErrNoRows) {
		return WatchSourceState{}, ErrNotFound
	}
	if err != nil {
		return WatchSourceState{}, fmt.Errorf(
			"resolving watched source %q/%q: %w", watchName, sourceRef, err,
		)
	}
	return state, nil
}

func UpdateWatchSourceTx(
	ctx context.Context, tx *sql.Tx, watchName, sourceRef, blobHash string, size int64, postgres, queue bool, versionID string,
) error {
	result, err := tx.ExecContext(ctx, `
		UPDATE watch_sources SET blob_hash = $1, size = $2,
			pending_version_id = CASE WHEN $3 = '' THEN pending_version_id WHEN $4 THEN $3 ELSE NULL END
		WHERE watch_name = $5 AND source_ref = $6`,
		blobHash, size, versionID, queue, StoredString(postgres, watchName), StoredString(postgres, sourceRef),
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

type ContentVersionOperation struct {
	VersionID   string
	OperationID string
	RecordedAt  string
}

func NewContentVersionOperation() (ContentVersionOperation, error) {
	versionID, err := NewDisplayUUID("version")
	if err != nil {
		return ContentVersionOperation{}, err
	}
	operationID, err := NewDisplayUUID("version-operation")
	if err != nil {
		return ContentVersionOperation{}, err
	}
	return ContentVersionOperation{
		VersionID: versionID, OperationID: operationID, RecordedAt: CatalogTimestamp(),
	}, nil
}

// CheckContentReplacementTarget performs the cheap target and revision checks
// before a caller streams bytes. ReplaceContent repeats them transactionally,
// because this preflight is an optimization rather than mutation authority.
func (s *Core) CheckContentReplacementTarget(ctx context.Context, nodeID, ifRev int64) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		n, err := NodeByIDTx(ctx, tx, nodeID)
		if err != nil {
			return err
		}
		if err := ValidateContentReplacementTarget(n, ifRev); err != nil {
			return err
		}
		audited, err := AuditAuthorityActiveTx(ctx, tx)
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
			return UnsupportedAuditedNodeMutation(nodeID)
		}
		return nil
	})
}

func ValidateContentReplacementTarget(n Node, ifRev int64) error {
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
