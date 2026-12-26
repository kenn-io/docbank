package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"go.kenn.io/docbank/internal/vaultrecord"
	"strings"
)

func nodeByIDTx(ctx context.Context, tx *sql.Tx, id int64) (Node, error) {
	n, err := scanNode(tx.QueryRowContext(ctx, `SELECT `+nodeCols+` FROM `+nodeFrom+` WHERE n.id = $1`, id))
	if err != nil {
		return Node{}, fmt.Errorf("node %d: %w", id, err)
	}
	return n, nil
}

func bumpRevisionTx(ctx context.Context, tx *sql.Tx, id int64, now string) error {
	if _, err := tx.ExecContext(ctx,
		`UPDATE nodes SET revision = revision + 1, modified_at = $1 WHERE id = $2`,
		now, id); err != nil {
		return fmt.Errorf("bumping revision of node %d: %w", id, err)
	}
	return nil
}

// liveDirTx loads id and errors unless it is a live directory.
func liveDirTx(ctx context.Context, tx *sql.Tx, id int64) (Node, error) {
	n, err := nodeByIDTx(ctx, tx, id)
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

// Mkdir creates a directory under parentID.
func (s *Store) Mkdir(ctx context.Context, parentID int64, name string) (Node, error) {
	created, _, err := s.MkdirWithPath(ctx, parentID, name)
	return created, err
}

// MkdirWithPath creates a directory under a stable parent identity and returns
// the new node's canonical path from the same mutation transaction.
func (s *Store) MkdirWithPath(
	ctx context.Context, parentID int64, name string,
) (Node, string, error) {
	name, err := vaultrecord.NormalizeName(name)
	if err != nil {
		return Node{}, "", err
	}
	var created Node
	var createdPath string
	err = s.withStorageTx(ctx, func(tx *sql.Tx) error {
		created, err = s.mkdirNodeTx(ctx, tx, parentID, name)
		if err != nil {
			return err
		}
		createdPath, err = pathOf(ctx, tx, created.ID)
		return err
	})
	if err != nil {
		return Node{}, "", err
	}
	return created, createdPath, nil
}

// MkdirPath resolves the parent and creates one directory in the same
// transaction. This is the path-coordinate form for callers whose intent is
// tied to an exact virtual location rather than a previously resolved parent
// identity.
func (s *Store) MkdirPath(ctx context.Context, path string) (Node, string, error) {
	if !strings.HasPrefix(path, "/") {
		return Node{}, "", fmt.Errorf("directory path must be absolute: %w", vaultrecord.ErrInvalidName)
	}
	segments := splitPath(path)
	for index, segment := range segments {
		normalized, err := vaultrecord.NormalizeName(segment)
		if err != nil {
			return Node{}, "", fmt.Errorf("directory path %q: %w", path, err)
		}
		segments[index] = normalized
	}
	if len(segments) == 0 {
		return Node{}, "", fmt.Errorf("directory path %q: %w", path, ErrExists)
	}
	parentPath := "/" + strings.Join(segments[:len(segments)-1], "/")
	name := segments[len(segments)-1]

	var created Node
	var createdPath string
	err := s.withStorageTx(ctx, func(tx *sql.Tx) error {
		parent, err := s.nodeByPath(ctx, tx, parentPath)
		if err != nil {
			return fmt.Errorf("resolving directory parent %q: %w", parentPath, err)
		}
		created, err = s.mkdirNodeTx(ctx, tx, parent.ID, name)
		if err != nil {
			return err
		}
		createdPath, err = pathOf(ctx, tx, created.ID)
		return err
	})
	if err != nil {
		return Node{}, "", err
	}
	return created, createdPath, nil
}

func (s *Store) mkdirNodeTx(
	ctx context.Context, tx *sql.Tx, parentID int64, name string,
) (Node, error) {
	active, err := auditAuthorityActiveTx(ctx, tx)
	if err != nil {
		return Node{}, err
	}
	if !active {
		return s.mkdirTx(ctx, tx, parentID, name, catalogTimestamp())
	}
	priorParent, err := liveDirTx(ctx, tx, parentID)
	if err != nil {
		return Node{}, err
	}
	authority, scopes, _, err := s.loadAuditedNodeAuthority(ctx, tx, parentID)
	if err != nil {
		return Node{}, err
	}
	operationID, err := newUUIDv4()
	if err != nil {
		return Node{}, err
	}
	recordedAt := catalogTimestamp()
	created, err := s.mkdirTx(ctx, tx, parentID, name, recordedAt)
	if err != nil {
		return Node{}, err
	}
	resultingParent, err := nodeByIDTx(ctx, tx, parentID)
	if err != nil {
		return Node{}, err
	}
	if err := s.persistAuditedNodeCreation(ctx, tx, authority, scopes,
		priorParent, resultingParent, created, ContentVersion{}, operationID, recordedAt, nil); err != nil {
		return Node{}, err
	}
	return created, nil
}

func (s *Store) mkdirTx(
	ctx context.Context, tx *sql.Tx, parentID int64, name, recordedAt string,
) (Node, error) {
	if _, err := liveDirTx(ctx, tx, parentID); err != nil {
		return Node{}, err
	}
	id, err := s.insertNodeTx(ctx, tx, parentID, name, vaultrecord.NodeKindDir, nil, recordedAt)
	if s.isUniqueViolation(err) {
		return Node{}, fmt.Errorf("mkdir %q under node %d: %w", name, parentID, ErrExists)
	}
	if err != nil {
		return Node{}, fmt.Errorf("mkdir %q under node %d: %w", name, parentID, err)
	}
	if err := bumpRevisionTx(ctx, tx, parentID, recordedAt); err != nil {
		return Node{}, err
	}
	updated, err := nodeByIDTx(ctx, tx, id)
	if err != nil {
		return Node{}, err
	}
	return updated, s.refreshNodePhotoWorkTx(ctx, tx, updated, nil)
}

// insertNodeTx allocates and inserts under the caller's storage transaction.
// The PostgreSQL counter rolls back with the row, matching SQLite AUTOINCREMENT
// and the audit format's consecutive committed node IDs.
func (s *Store) insertNodeTx(ctx context.Context, tx *sql.Tx, parentID int64, name, kind string, versionID *string, recordedAt string) (int64, error) {
	query := `INSERT INTO nodes
		(parent_id, name, kind, current_version_id, created_at, modified_at)
		VALUES ($1, $2, $3, $4, $5, $5) RETURNING id`
	if s.postgresSchema != "" {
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
		err = recordVaultChangesTx(ctx, tx, "created", id)
	}
	return id, err
}

// ChildByName returns the live child of parentID named name.
func (s *Store) ChildByName(ctx context.Context, parentID int64, name string) (Node, error) {
	name, err := vaultrecord.NormalizeName(name)
	if err != nil {
		return Node{}, err
	}
	return s.childByName(ctx, parentID, name)
}

// childByName returns the live child of dirID named name (name must already
// be normalized).
func (s *Store) childByName(ctx context.Context, dirID int64, name string) (Node, error) {
	return childByName(ctx, s.db, dirID, name)
}

func childByName(ctx context.Context, q rowQuerier, dirID int64, name string) (Node, error) {
	row := q.QueryRowContext(ctx,
		`SELECT `+nodeCols+` FROM `+nodeFrom+`
		 WHERE n.parent_id = $1 AND n.name = $2 AND n.trashed_at IS NULL`, dirID, name)
	return scanNode(row)
}

// MkdirAll creates every missing directory along path and returns the leaf.
func (s *Store) MkdirAll(ctx context.Context, path string) (Node, error) {
	n, err := s.NodeByID(ctx, s.rootID)
	if err != nil {
		return Node{}, err
	}
	for _, seg := range splitPath(path) {
		n, err = s.EnsureDir(ctx, n.ID, seg)
		if err != nil {
			return Node{}, fmt.Errorf("mkdir -p %q: %w", path, err)
		}
	}
	return n, nil
}

// EnsureDir returns the live directory named name under parentID, creating
// it if missing and converging on a concurrent creation. ID-based on
// purpose: callers that resolved a destination once (ingest) must not
// re-derive it from a path, which a concurrent move or trash can redirect.
func (s *Store) EnsureDir(ctx context.Context, parentID int64, name string) (Node, error) {
	name, err := vaultrecord.NormalizeName(name)
	if err != nil {
		return Node{}, err
	}
	next, err := s.childByName(ctx, parentID, name)
	switch {
	case err == nil:
	case errors.Is(err, ErrNotFound):
		created, mkErr := s.Mkdir(ctx, parentID, name)
		if mkErr == nil {
			return created, nil
		}
		if !errors.Is(mkErr, ErrExists) {
			return Node{}, mkErr
		}
		// Lost a race with a concurrent create: re-read the now-existing
		// child and converge on it.
		next, err = s.childByName(ctx, parentID, name)
		if err != nil {
			return Node{}, err
		}
	default:
		return Node{}, err
	}
	if !next.IsDir() {
		return Node{}, fmt.Errorf("%q is a file: %w", name, ErrNotDir)
	}
	return next, nil
}

// RecordBlob records durable bytes without a GC hold. Callers hold a blob
// mutation lease until publication; unreferenced bytes remain collectible.
func (s *Store) RecordBlob(ctx context.Context, hash string, size int64, physical BlobPhysical) error {
	return s.withStorageTx(ctx, func(tx *sql.Tx) error { return s.EnsureBlobTx(ctx, tx, hash, size, physical) })
}

// EnsureBlobTx records a blob row if missing. The blob file must already be
// durable on disk before the enclosing transaction commits. Callers that
// write bytes must pass their physical storage description. If a blob row
// already exists under hash, its recorded size must match size and it must
// still have catalog-authorized loose or packed bytes. Missing physical
// authority requires explicit verified repair; an ordinary write receipt is
// not sufficient to adopt potentially unverified deduplicated bytes.
func (s *Store) EnsureBlobTx(ctx context.Context, tx *sql.Tx, hash string, size int64, physical ...BlobPhysical) error {
	storage, err := normalizeBlobPhysical(size, physical)
	if err != nil {
		return fmt.Errorf("recording blob %s: %w", hash, err)
	}
	result, err := tx.ExecContext(ctx,
		`INSERT INTO blobs(hash, size, created_at) VALUES ($1, $2, $3) ON CONFLICT(hash) DO NOTHING`,
		hash, size, nowRFC3339())
	if err != nil {
		return fmt.Errorf("recording blob %s: %w", hash, err)
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("checking blob %s insertion: %w", hash, err)
	}
	if err := ensureBlobChecksumTx(ctx, tx, BlobChecksumRecord{
		BlobSHA256: hash, MD5: storage.MD5,
	}); err != nil {
		return err
	}
	if inserted != 0 {
		return s.writeLooseDocumentLocationTx(ctx, tx, hash, storage)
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
				return s.writeLooseDocumentLocationTx(ctx, tx, hash, storage)
			}
			if _, authorityErr := requirePhysicalAuthorityTx(ctx, tx, hash); authorityErr == nil {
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
	return s.writeLooseDocumentLocationTx(ctx, tx, hash, storage)
}

func (s *Store) createFileTx(
	ctx context.Context, tx *sql.Tx, parentID int64, name, blobHash string, size int64, mimeType string,
	physical ...BlobPhysical,
) (Node, ContentVersion, error) {
	operation, err := newContentVersionOperation()
	if err != nil {
		return Node{}, ContentVersion{}, err
	}
	created, version, err := s.createFileWithOperationTx(
		ctx, tx, parentID, name, blobHash, size, mimeType, operation, physical...,
	)
	return created, version, err
}

func (s *Store) createFileWithOperationTx(
	ctx context.Context, tx *sql.Tx, parentID int64, name, blobHash string, size int64, mimeType string,
	operation contentVersionOperation, physical ...BlobPhysical,
) (Node, ContentVersion, error) {
	if err := validateUTF8Field("content MIME type", mimeType); err != nil {
		return Node{}, ContentVersion{}, err
	}
	if _, err := liveDirTx(ctx, tx, parentID); err != nil {
		return Node{}, ContentVersion{}, err
	}
	if err := s.EnsureBlobTx(ctx, tx, blobHash, size, physical...); err != nil {
		return Node{}, ContentVersion{}, err
	}
	id, err := s.insertNodeTx(ctx, tx, parentID, name, vaultrecord.NodeKindFile, &operation.versionID, operation.recordedAt)
	if s.isUniqueViolation(err) {
		return Node{}, ContentVersion{}, fmt.Errorf(
			"creating file %q under node %d: %w", name, parentID, ErrExists)
	}
	if err != nil {
		return Node{}, ContentVersion{}, fmt.Errorf(
			"creating file %q under node %d: %w", name, parentID, err)
	}
	var recordedMIME *string
	if mimeType != "" {
		recordedMIME = &mimeType
	}
	if err := insertContentVersionTx(ctx, tx, metadataContentVersion{
		VersionID: operation.versionID, NodeID: id, BlobHash: blobHash, Size: size, MIMEType: recordedMIME,
		RecordedAt: operation.recordedAt, NodeRevision: 1, IntroducedOperationID: operation.operationID,
		TransitionKind: "content_create",
	}, s.postgresSchema != ""); err != nil {
		return Node{}, ContentVersion{}, fmt.Errorf(
			"recording initial content version for node %d: %w", id, err)
	}
	if err := s.promoteContentBlobTx(ctx, tx, blobHash); err != nil {
		return Node{}, ContentVersion{}, err
	}
	if err := s.queueVersionTextTx(ctx, tx, operation.versionID, blobHash, mimeType, size); err != nil {
		return Node{}, ContentVersion{}, err
	}
	if err := bumpRevisionTx(ctx, tx, parentID, operation.recordedAt); err != nil {
		return Node{}, ContentVersion{}, err
	}
	created, err := nodeByIDTx(ctx, tx, id)
	if err != nil {
		return Node{}, ContentVersion{}, err
	}
	version, err := scanContentVersion(tx.QueryRowContext(ctx,
		`SELECT `+contentVersionCols+` FROM content_versions WHERE version_id=$1`, operation.versionID,
	))
	if err != nil {
		return Node{}, ContentVersion{}, err
	}
	if err := s.refreshNodePhotoWorkTx(ctx, tx, created, nil); err != nil {
		return Node{}, ContentVersion{}, err
	}
	return created, version, nil
}

// ContentWriteReceipt captures content authority from the transaction that
// created or replaced a file. Callers need no fallible post-commit reads.
type ContentWriteReceipt struct {
	Node     Node
	Version  ContentVersion
	Physical PhysicalContent
}

// CreateFileWithReceipt creates a file node and returns its complete committed
// content authority.
func (s *Store) CreateFileWithReceipt(
	ctx context.Context, parentID int64, name, blobHash string, size int64, mimeType string,
	physical ...BlobPhysical,
) (ContentWriteReceipt, error) {
	name, err := vaultrecord.NormalizeName(name)
	if err != nil {
		return ContentWriteReceipt{}, err
	}
	var receipt ContentWriteReceipt
	err = s.withStorageTx(ctx, func(tx *sql.Tx) error {
		receipt, err = s.createFileWithReceiptTx(ctx, tx, parentID, name, blobHash, size, mimeType, physical...)
		if err == nil {
			err = s.enrollNewPhotoFileTx(ctx, tx, receipt.Node)
		}
		return err
	})
	if err != nil {
		return ContentWriteReceipt{}, err
	}
	return receipt, nil
}

// createFileWithReceiptTx preserves ordinary audited creation when a domain
// operation publishes several files in one transaction.
func (s *Store) createFileWithReceiptTx(
	ctx context.Context, tx *sql.Tx, parentID int64, name, blobHash string,
	size int64, mimeType string, physical ...BlobPhysical,
) (ContentWriteReceipt, error) {
	var receipt ContentWriteReceipt
	active, err := auditAuthorityActiveTx(ctx, tx)
	if err != nil {
		return ContentWriteReceipt{}, err
	}
	if !active {
		receipt.Node, receipt.Version, err = s.createFileTx(
			ctx, tx, parentID, name, blobHash, size, mimeType, physical...,
		)
	} else {
		priorParent, err := liveDirTx(ctx, tx, parentID)
		if err != nil {
			return ContentWriteReceipt{}, err
		}
		authority, scopes, _, err := s.loadAuditedNodeAuthority(ctx, tx, parentID)
		if err != nil {
			return ContentWriteReceipt{}, err
		}
		operation, err := newContentVersionOperation()
		if err != nil {
			return ContentWriteReceipt{}, err
		}
		receipt.Node, receipt.Version, err = s.createFileWithOperationTx(
			ctx, tx, parentID, name, blobHash, size, mimeType, operation, physical...,
		)
		if err != nil {
			return ContentWriteReceipt{}, err
		}
		resultingParent, err := nodeByIDTx(ctx, tx, parentID)
		if err != nil {
			return ContentWriteReceipt{}, err
		}
		if err := s.persistAuditedNodeCreation(ctx, tx, authority, scopes,
			priorParent, resultingParent, receipt.Node, receipt.Version, operation.operationID,
			operation.recordedAt, nil); err != nil {
			return ContentWriteReceipt{}, err
		}
	}
	if err != nil {
		return ContentWriteReceipt{}, err
	}
	receipt.Physical, err = authorizedPhysicalContentTx(ctx, tx, blobHash)
	if err != nil {
		return ContentWriteReceipt{}, err
	}
	return receipt, nil
}

// CreateFile creates a file node pointing at an already-durable blob.
func (s *Store) CreateFile(
	ctx context.Context, parentID int64, name, blobHash string, size int64, mimeType string,
	physical ...BlobPhysical,
) (Node, error) {
	receipt, err := s.CreateFileWithReceipt(
		ctx, parentID, name, blobHash, size, mimeType, physical...,
	)
	return receipt.Node, err
}

// isAncestorTx reports whether maybeAncestor is candidate itself or one of
// its ancestors (walking parent links).
func isAncestorTx(ctx context.Context, tx *sql.Tx, maybeAncestor, candidate int64) (bool, error) {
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

// Move renames and/or reparents a live node in one transaction. Unless
// ifRev is UnconditionalRev, the mutation fails with ErrStaleRevision
// unless ifRev matches the node's current revision. The returned canonical
// path is captured in the mutation transaction with the returned node.
func (s *Store) Move(
	ctx context.Context, id, newParentID int64, newName string, ifRev int64,
) (Node, string, error) {
	var moved Node
	var movedPath string
	err := s.withStorageTx(ctx, func(tx *sql.Tx) error {
		var err error
		active, err := auditAuthorityActiveTx(ctx, tx)
		if err != nil {
			return err
		}
		if active {
			moved, err = s.moveAuditedTx(ctx, tx, id, newParentID, newName, ifRev)
		} else {
			moved, err = s.moveTx(ctx, tx, id, newParentID, newName, ifRev)
		}
		if err == nil {
			movedPath, err = pathOf(ctx, tx, moved.ID)
		}
		return err
	})
	if err != nil {
		return Node{}, "", err
	}
	return moved, movedPath, nil
}

// MovePath resolves srcPath and destPath and moves inside one transaction,
// so a concurrent operation cannot relocate either path between resolution
// and mutation. A destPath naming an existing live directory means "move
// into, keep name"; otherwise its parent must exist and its basename becomes
// the new name, unless destPath ends with a slash. The returned canonical path
// is captured in the mutation transaction with the returned node.
func (s *Store) MovePath(ctx context.Context, srcPath, destPath string) (Node, string, error) {
	return s.MovePathRevision(ctx, srcPath, destPath, UnconditionalRev)
}

// MovePathRevision is MovePath with an exact optional revision precondition.
func (s *Store) MovePathRevision(
	ctx context.Context, srcPath, destPath string, ifRev int64,
) (Node, string, error) {
	var moved Node
	var movedPath string
	err := s.withStorageTx(ctx, func(tx *sql.Tx) error {
		src, err := s.nodeByPath(ctx, tx, srcPath)
		if err != nil {
			return fmt.Errorf("resolving %q: %w", srcPath, err)
		}
		moved, movedPath, err = s.moveNodeToPathTx(
			ctx, tx, src, ifRev, destPath,
		)
		return err
	})
	if err != nil {
		return Node{}, "", err
	}
	return moved, movedPath, nil
}

// MoveToPath moves the stable live node id to destPath while resolving the
// destination and enforcing ifRev in one transaction. Unlike MovePath, source
// identity is unaffected by concurrent ancestor moves.
func (s *Store) MoveToPath(
	ctx context.Context, id, ifRev int64, destPath string,
) (Node, string, error) {
	var moved Node
	var movedPath string
	err := s.withStorageTx(ctx, func(tx *sql.Tx) error {
		src, err := nodeByIDTx(ctx, tx, id)
		if err != nil {
			return err
		}
		moved, movedPath, err = s.moveNodeToPathTx(ctx, tx, src, ifRev, destPath)
		return err
	})
	if err != nil {
		return Node{}, "", err
	}
	return moved, movedPath, nil
}

func (s *Store) moveNodeToPathTx(
	ctx context.Context, tx *sql.Tx, src Node, ifRev int64, destPath string,
) (Node, string, error) {
	if src.ID == s.rootID {
		return Node{}, "", ErrIsRoot
	}
	newParentID, newName, err := s.resolveMoveTargetTx(ctx, tx, destPath, src.Name)
	if err != nil {
		return Node{}, "", err
	}
	active, err := auditAuthorityActiveTx(ctx, tx)
	if err != nil {
		return Node{}, "", err
	}
	var moved Node
	if active {
		moved, err = s.moveAuditedTx(ctx, tx, src.ID, newParentID, newName, ifRev)
	} else {
		moved, err = s.moveTx(ctx, tx, src.ID, newParentID, newName, ifRev)
	}
	if err != nil {
		return Node{}, "", err
	}
	movedPath, err := pathOf(ctx, tx, moved.ID)
	if err != nil {
		return Node{}, "", err
	}
	return moved, movedPath, nil
}

func (s *Store) resolveMoveTargetTx(
	ctx context.Context, tx *sql.Tx, destPath, keepName string,
) (int64, string, error) {
	// Validate every segment up front, literally. Virtual paths have no
	// dot-segment semantics, and deriving the parent with path.Dir would
	// Clean them: "/missing/../renamed" must be rejected, not silently
	// collapsed into a rename at the root.
	segs := splitPath(destPath)
	for i, seg := range segs {
		seg, err := vaultrecord.NormalizeName(seg)
		if err != nil {
			return 0, "", fmt.Errorf("destination %q: %w", destPath, err)
		}
		segs[i] = seg
	}
	if dest, err := s.nodeByPath(ctx, tx, destPath); err == nil {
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
	parent, err := s.nodeByPath(ctx, tx, parentPath)
	if err != nil {
		return 0, "", fmt.Errorf("resolving destination parent %q: %w", parentPath, err)
	}
	return parent.ID, segs[len(segs)-1], nil
}

func (s *Store) moveTx(ctx context.Context, tx *sql.Tx, id, newParentID int64, newName string, ifRev int64) (Node, error) {
	return s.moveAtTx(ctx, tx, id, newParentID, newName, ifRev, catalogTimestamp())
}

func (s *Store) moveAtTx(
	ctx context.Context,
	tx *sql.Tx, id, newParentID int64, newName string, ifRev int64, recordedAt string,
) (Node, error) {
	if id == s.rootID {
		return Node{}, ErrIsRoot
	}
	newName, err := vaultrecord.NormalizeName(newName)
	if err != nil {
		return Node{}, err
	}
	n, err := nodeByIDTx(ctx, tx, id)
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
	if _, err := liveDirTx(ctx, tx, newParentID); err != nil {
		return Node{}, err
	}
	if *n.ParentID == newParentID && n.Name == newName {
		return n, nil
	}
	// The destination may not be the node itself or any of its
	// descendants (equivalently: id may not be an ancestor of dest).
	inCycle, err := isAncestorTx(ctx, tx, id, newParentID)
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
	if s.isUniqueViolation(err) {
		return Node{}, fmt.Errorf("moving node %d to %q: %w", id, newName, ErrExists)
	}
	if err != nil {
		return Node{}, fmt.Errorf("moving node %d: %w", id, err)
	}
	oldParent := *n.ParentID
	if err := bumpRevisionTx(ctx, tx, oldParent, recordedAt); err != nil {
		return Node{}, err
	}
	if newParentID != oldParent {
		if err := bumpRevisionTx(ctx, tx, newParentID, recordedAt); err != nil {
			return Node{}, err
		}
	}
	updated, err := nodeByIDTx(ctx, tx, id)
	if err != nil {
		return Node{}, err
	}
	if err := recordVaultChangesTx(ctx, tx, "moved", id); err != nil {
		return Node{}, err
	}
	return updated, s.refreshNodePhotoWorkTx(ctx, tx, updated, &n)
}
