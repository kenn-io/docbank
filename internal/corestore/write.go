package corestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/docbank/internal/vaultrecord"
)

func NodeByIDTx(ctx context.Context, tx *sql.Tx, id int64) (Node, error) {
	n, err := ScanNode(tx.QueryRowContext(ctx, `SELECT `+NodeCols+` FROM `+NodeFrom+` WHERE n.id = $1`, id))
	if err != nil {
		return Node{}, fmt.Errorf("node %d: %w", id, err)
	}
	return n, nil
}

func BumpRevisionTx(ctx context.Context, tx *sql.Tx, id int64, now string) error {
	if _, err := tx.ExecContext(ctx,
		`UPDATE nodes SET revision = revision + 1, modified_at = $1 WHERE id = $2`,
		now, id); err != nil {
		return fmt.Errorf("bumping revision of node %d: %w", id, err)
	}
	return nil
}

// LiveDirTx loads id and errors unless it is a live directory.
func LiveDirTx(ctx context.Context, tx *sql.Tx, id int64) (Node, error) {
	n, err := NodeByIDTx(ctx, tx, id)
	if err != nil {
		return Node{}, err
	}
	if n.TrashedAt != nil {
		return Node{}, fmt.Errorf("node %d: %w", id, ErrNotFound)
	}
	if !n.IsDir() {
		return Node{}, fmt.Errorf("node %d: %w", id, ErrNotDir)
	}
	return n, nil
}

func (s *Core) MkdirTx(
	ctx context.Context, tx *sql.Tx, parentID int64, name, recordedAt string,
) (Node, error) {
	if _, err := LiveDirTx(ctx, tx, parentID); err != nil {
		return Node{}, err
	}
	id, err := s.InsertNodeTx(ctx, tx, parentID, name, vaultrecord.NodeKindDir, nil, recordedAt)
	if s.IsUniqueViolation(err) {
		return Node{}, fmt.Errorf("mkdir %q under node %d: %w", name, parentID, ErrExists)
	}
	if err != nil {
		return Node{}, fmt.Errorf("mkdir %q under node %d: %w", name, parentID, err)
	}
	if err := BumpRevisionTx(ctx, tx, parentID, recordedAt); err != nil {
		return Node{}, err
	}
	updated, err := NodeByIDTx(ctx, tx, id)
	if err != nil {
		return Node{}, err
	}
	return updated, s.RefreshNodePhotoWorkTx(ctx, tx, updated, nil)
}

// InsertNodeTx allocates and inserts under the caller's storage transaction.
// The PostgreSQL counter rolls back with the row, matching SQLite AUTOINCREMENT
// and the audit format's consecutive committed node IDs.
func (s *Core) InsertNodeTx(ctx context.Context, tx *sql.Tx, parentID int64, name, kind string, versionID *string, recordedAt string) (int64, error) {
	query := `INSERT INTO nodes
		(parent_id, name, kind, current_version_id, created_at, modified_at)
		VALUES ($1, $2, $3, $4, $5, $5) RETURNING id`
	if s.PostgresSchema != "" {
		query = `WITH allocated AS (
			UPDATE node_allocation SET high_water=high_water+1
			WHERE singleton=1 RETURNING high_water
		) INSERT INTO nodes
			(id, parent_id, name, kind, current_version_id, created_at, modified_at)
			SELECT high_water, $1, $2, $3, $4, $5, $5 FROM allocated RETURNING id`
	}
	var id int64
	err := tx.QueryRowContext(ctx, query, parentID, name, kind, versionID, recordedAt).Scan(&id)
	if err == nil {
		err = RecordVaultChangesTx(ctx, tx, "created", id)
	}
	return id, err
}

// ChildByName returns the live child of parentID named name.
func (s *Core) ChildByName(ctx context.Context, parentID int64, name string) (Node, error) {
	name, err := vaultrecord.NormalizeName(name)
	if err != nil {
		return Node{}, err
	}
	return s.LookupChild(ctx, parentID, name)
}

// LookupChild returns the live child of dirID named name (name must already
// be normalized).
func (s *Core) LookupChild(ctx context.Context, dirID int64, name string) (Node, error) {
	return ChildByName(ctx, s.DB, dirID, name)
}

func ChildByName(ctx context.Context, q RowQuerier, dirID int64, name string) (Node, error) {
	row := q.QueryRowContext(ctx,
		`SELECT `+NodeCols+` FROM `+NodeFrom+`
		 WHERE n.parent_id = $1 AND n.name = $2 AND n.trashed_at IS NULL`, dirID, name)
	return ScanNode(row)
}

// RecordBlob records durable bytes without a GC hold. Callers hold a blob
// mutation lease until publication; unreferenced bytes remain collectible.
func (s *Core) RecordBlob(ctx context.Context, hash string, size int64, physical BlobPhysical) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error { return s.EnsureBlobTx(ctx, tx, hash, size, physical) })
}

// EnsureBlobTx records a blob row if missing. The blob file must already be
// durable on disk before the enclosing transaction commits. Callers that
// write bytes must pass their physical storage description. If a blob row
// already exists under hash, its recorded size must match size and it must
// still have catalog-authorized loose or packed bytes. Missing physical
// authority requires explicit verified repair; an ordinary write receipt is
// not sufficient to adopt potentially unverified deduplicated bytes.
func (s *Core) EnsureBlobTx(ctx context.Context, tx *sql.Tx, hash string, size int64, physical ...BlobPhysical) error {
	storage, err := NormalizeBlobPhysical(size, physical)
	if err != nil {
		return fmt.Errorf("recording blob %s: %w", hash, err)
	}
	result, err := tx.ExecContext(ctx,
		`INSERT INTO blobs(hash, size, created_at) VALUES ($1, $2, $3) ON CONFLICT(hash) DO NOTHING`,
		hash, size, NowRFC3339())
	if err != nil {
		return fmt.Errorf("recording blob %s: %w", hash, err)
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("checking blob %s insertion: %w", hash, err)
	}
	if err := EnsureBlobChecksumTx(ctx, tx, BlobChecksumRecord{
		BlobSHA256: hash, MD5: storage.MD5,
	}); err != nil {
		return err
	}
	if inserted != 0 {
		return s.WriteLooseDocumentLocationTx(ctx, tx, hash, storage)
	}
	var recordedSize int64
	if err := tx.QueryRowContext(ctx, `SELECT size FROM blobs WHERE hash=$1`, hash).Scan(&recordedSize); err != nil {
		return fmt.Errorf("reading blob %s: %w", hash, err)
	}
	if recordedSize != size {
		return fmt.Errorf("blob %s: recorded size %d does not match caller size %d",
			hash, recordedSize, size)
	}
	current, err := physicalContentTx(ctx, tx, hash)
	if err != nil {
		if errors.Is(err, ErrPhysicalAuthorityMissing) {
			if storage.Created {
				return s.WriteLooseDocumentLocationTx(ctx, tx, hash, storage)
			}
			if _, authorityErr := RequirePhysicalAuthorityTx(ctx, tx, hash); authorityErr == nil {
				return nil
			} else if !errors.Is(authorityErr, ErrPhysicalAuthorityMissing) {
				return fmt.Errorf("verifying blob %s: %w", hash, authorityErr)
			}
		}
		return fmt.Errorf("verifying blob %s: %w", hash, err)
	}
	if len(physical) == 0 || current.Kind == "packed" ||
		(current.Encoding == storage.Encoding && current.StoredBytes == storage.StoredBytes) {
		return nil
	}
	if !storage.Created {
		return fmt.Errorf(
			"blob %s: loose receipt %s/%d does not match authority %s/%d; verified repair required",
			hash, storage.Encoding, storage.StoredBytes, current.Encoding, current.StoredBytes,
		)
	}
	return s.WriteLooseDocumentLocationTx(ctx, tx, hash, storage)
}

// ContentWriteReceipt captures content authority from the transaction that
// created or replaced a file. Callers need no fallible post-commit reads.
type ContentWriteReceipt struct {
	Node     Node
	Version  ContentVersion
	Physical PhysicalContent
}

// IsAncestorTx reports whether maybeAncestor is candidate itself or one of
// its ancestors (walking parent links).
func IsAncestorTx(ctx context.Context, tx *sql.Tx, maybeAncestor, candidate int64) (bool, error) {
	cur := candidate
	for {
		if cur == maybeAncestor {
			return true, nil
		}
		var parent sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT parent_id FROM nodes WHERE id = $1`, cur).Scan(&parent)
		if err != nil {
			return false, fmt.Errorf("walking ancestry of node %d: %w", candidate, err)
		}
		if !parent.Valid {
			return false, nil
		}
		cur = parent.Int64
	}
}

func (s *Core) ResolveMoveTargetTx(
	ctx context.Context, tx *sql.Tx, destPath, keepName string,
) (int64, string, error) {
	// Validate every segment up front, literally. Virtual paths have no
	// dot-segment semantics, and deriving the parent with path.Dir would
	// Clean them: "/missing/../renamed" must be rejected, not silently
	// collapsed into a rename at the root.
	segs := SplitPath(destPath)
	for i, seg := range segs {
		seg, err := vaultrecord.NormalizeName(seg)
		if err != nil {
			return 0, "", fmt.Errorf("destination %q: %w", destPath, err)
		}
		segs[i] = seg
	}
	if dest, err := s.NodeByPathIn(ctx, tx, destPath); err == nil {
		if dest.IsDir() {
			return dest.ID, keepName, nil
		}
		return 0, "", fmt.Errorf("destination %q: %w", destPath, ErrExists)
	} else if !errors.Is(err, ErrNotFound) {
		return 0, "", fmt.Errorf("resolving destination %q: %w", destPath, err)
	}
	// A trailing slash asks to move into a folder, so the last segment must
	// never become the node's new name.
	if strings.HasSuffix(destPath, "/") {
		return 0, "", fmt.Errorf("destination folder %q: %w", destPath, ErrNotFound)
	}
	if len(segs) == 0 {
		return 0, "", fmt.Errorf("destination %q: %w", destPath, ErrExists)
	}
	parentPath := "/" + strings.Join(segs[:len(segs)-1], "/")
	parent, err := s.NodeByPathIn(ctx, tx, parentPath)
	if err != nil {
		return 0, "", fmt.Errorf("resolving destination parent %q: %w", parentPath, err)
	}
	return parent.ID, segs[len(segs)-1], nil
}

func (s *Core) MoveTx(ctx context.Context, tx *sql.Tx, id, newParentID int64, newName string, ifRev int64) (Node, error) {
	return s.MoveAtTx(ctx, tx, id, newParentID, newName, ifRev, CatalogTimestamp())
}

func (s *Core) MoveAtTx(
	ctx context.Context,
	tx *sql.Tx, id, newParentID int64, newName string, ifRev int64, recordedAt string,
) (Node, error) {
	if id == s.Root {
		return Node{}, ErrIsRoot
	}
	newName, err := vaultrecord.NormalizeName(newName)
	if err != nil {
		return Node{}, err
	}
	n, err := NodeByIDTx(ctx, tx, id)
	if err != nil {
		return Node{}, err
	}
	if n.TrashedAt != nil {
		return Node{}, fmt.Errorf("node %d is trashed: %w", id, ErrNotFound)
	}
	if ifRev != UnconditionalRev && n.Revision != ifRev {
		return Node{}, fmt.Errorf("node %d at revision %d, expected %d: %w",
			id, n.Revision, ifRev, ErrStaleRevision)
	}
	if _, err := LiveDirTx(ctx, tx, newParentID); err != nil {
		return Node{}, err
	}
	if *n.ParentID == newParentID && n.Name == newName {
		return n, nil
	}
	// The destination may not be the node itself or any of its
	// descendants (equivalently: id may not be an ancestor of dest).
	inCycle, err := IsAncestorTx(ctx, tx, id, newParentID)
	if err != nil {
		return Node{}, err
	}
	if inCycle {
		return Node{}, fmt.Errorf("moving node %d under %d: %w", id, newParentID, ErrCycle)
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE nodes SET parent_id = $1, name = $2, revision = revision + 1,
		        modified_at = $3 WHERE id = $4`,
		newParentID, newName, recordedAt, id)
	if s.IsUniqueViolation(err) {
		return Node{}, fmt.Errorf("moving node %d to %q: %w", id, newName, ErrExists)
	}
	if err != nil {
		return Node{}, fmt.Errorf("moving node %d: %w", id, err)
	}
	oldParent := *n.ParentID
	if err := BumpRevisionTx(ctx, tx, oldParent, recordedAt); err != nil {
		return Node{}, err
	}
	if newParentID != oldParent {
		if err := BumpRevisionTx(ctx, tx, newParentID, recordedAt); err != nil {
			return Node{}, err
		}
	}
	updated, err := NodeByIDTx(ctx, tx, id)
	if err != nil {
		return Node{}, err
	}
	if err := RecordVaultChangesTx(ctx, tx, "moved", id); err != nil {
		return Node{}, err
	}
	return updated, s.RefreshNodePhotoWorkTx(ctx, tx, updated, &n)
}
