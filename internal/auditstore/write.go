package auditstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

// Mkdir creates a directory under parentID.
func (s *Audit) Mkdir(ctx context.Context, parentID int64, name string) (corestore.Node, error) {
	created, _, err := s.MkdirWithPath(ctx, parentID, name)
	return created, err
}

// MkdirWithPath creates a directory under a stable parent identity and returns
// the new node's canonical path from the same mutation transaction.
func (s *Audit) MkdirWithPath(
	ctx context.Context, parentID int64, name string,
) (corestore.Node, string, error) {
	name, err := vaultrecord.NormalizeName(name)
	if err != nil {
		return corestore.Node{}, "", err
	}
	var created corestore.Node
	var createdPath string
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		created, err = s.MkdirNodeTx(ctx, tx, parentID, name)
		if err != nil {
			return err
		}
		createdPath, err = corestore.PathOf(ctx, tx, created.ID)
		return err
	})
	if err != nil {
		return corestore.Node{}, "", err
	}
	return created, createdPath, nil
}

// MkdirPath resolves the parent and creates one directory in the same
// transaction. This is the path-coordinate form for callers whose intent is
// tied to an exact virtual location rather than a previously resolved parent
// identity.
func (s *Audit) MkdirPath(ctx context.Context, path string) (corestore.Node, string, error) {
	if !strings.HasPrefix(path, "/") {
		return corestore.Node{}, "", fmt.Errorf("directory path must be absolute: %w", vaultrecord.ErrInvalidName)
	}
	segments := corestore.SplitPath(path)
	for index, segment := range segments {
		normalized, err := vaultrecord.NormalizeName(segment)
		if err != nil {
			return corestore.Node{}, "", fmt.Errorf("directory path %q: %w", path, err)
		}
		segments[index] = normalized
	}
	if len(segments) == 0 {
		return corestore.Node{}, "", fmt.Errorf("directory path %q: %w", path, corestore.ErrExists)
	}
	parentPath := "/" + strings.Join(segments[:len(segments)-1], "/")
	name := segments[len(segments)-1]

	var created corestore.Node
	var createdPath string
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		parent, err := s.NodeByPathIn(ctx, tx, parentPath)
		if err != nil {
			return fmt.Errorf("resolving directory parent %q: %w", parentPath, err)
		}
		created, err = s.MkdirNodeTx(ctx, tx, parent.ID, name)
		if err != nil {
			return err
		}
		createdPath, err = corestore.PathOf(ctx, tx, created.ID)
		return err
	})
	if err != nil {
		return corestore.Node{}, "", err
	}
	return created, createdPath, nil
}

func (s *Audit) MkdirNodeTx(
	ctx context.Context, tx *sql.Tx, parentID int64, name string,
) (corestore.Node, error) {
	active, err := corestore.AuditAuthorityActiveTx(ctx, tx)
	if err != nil {
		return corestore.Node{}, err
	}
	if !active {
		return s.MkdirTx(ctx, tx, parentID, name, corestore.CatalogTimestamp())
	}
	priorParent, err := corestore.LiveDirTx(ctx, tx, parentID)
	if err != nil {
		return corestore.Node{}, err
	}
	authority, scopes, _, err := s.LoadAuditedNodeAuthority(ctx, tx, parentID)
	if err != nil {
		return corestore.Node{}, err
	}
	operationID, err := corestore.NewUUIDv4()
	if err != nil {
		return corestore.Node{}, err
	}
	recordedAt := corestore.CatalogTimestamp()
	created, err := s.MkdirTx(ctx, tx, parentID, name, recordedAt)
	if err != nil {
		return corestore.Node{}, err
	}
	resultingParent, err := corestore.NodeByIDTx(ctx, tx, parentID)
	if err != nil {
		return corestore.Node{}, err
	}
	if err := s.PersistAuditedNodeCreation(ctx, tx, authority, scopes,
		priorParent, resultingParent, created, corestore.ContentVersion{}, operationID, recordedAt, nil); err != nil {
		return corestore.Node{}, err
	}
	return created, nil
}

// MkdirAll creates every missing directory along path and returns the leaf.
func (s *Audit) MkdirAll(ctx context.Context, path string) (corestore.Node, error) {
	n, err := s.NodeByID(ctx, s.Root)
	if err != nil {
		return corestore.Node{}, err
	}
	for _, seg := range corestore.SplitPath(path) {
		n, err = s.EnsureDir(ctx, n.ID, seg)
		if err != nil {
			return corestore.Node{}, fmt.Errorf("mkdir -p %q: %w", path, err)
		}
	}
	return n, nil
}

// EnsureDir returns the live directory named name under parentID, creating
// it if missing and converging on a concurrent creation. ID-based on
// purpose: callers that resolved a destination once (ingest) must not
// re-derive it from a path, which a concurrent move or trash can redirect.
func (s *Audit) EnsureDir(ctx context.Context, parentID int64, name string) (corestore.Node, error) {
	name, err := vaultrecord.NormalizeName(name)
	if err != nil {
		return corestore.Node{}, err
	}
	next, err := s.LookupChild(ctx, parentID, name)
	switch {
	case err == nil:
	case errors.Is(err, corestore.ErrNotFound):
		created, mkErr := s.Mkdir(ctx, parentID, name)
		if mkErr == nil {
			return created, nil
		}
		if !errors.Is(mkErr, corestore.ErrExists) {
			return corestore.Node{}, mkErr
		}
		// Lost a race with a concurrent create: re-read the now-existing
		// child and converge on it.
		next, err = s.LookupChild(ctx, parentID, name)
		if err != nil {
			return corestore.Node{}, err
		}
	default:
		return corestore.Node{}, err
	}
	if !next.IsDir() {
		return corestore.Node{}, fmt.Errorf("%q is a file: %w", name, corestore.ErrNotDir)
	}
	return next, nil
}

// Move renames and/or reparents a live node in one transaction. Unless
// ifRev is UnconditionalRev, the mutation fails with ErrStaleRevision
// unless ifRev matches the node's current revision. The returned canonical
// path is captured in the mutation transaction with the returned node.
func (s *Audit) Move(
	ctx context.Context, id, newParentID int64, newName string, ifRev int64,
) (corestore.Node, string, error) {
	var moved corestore.Node
	var movedPath string
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		var err error
		active, err := corestore.AuditAuthorityActiveTx(ctx, tx)
		if err != nil {
			return err
		}
		if active {
			moved, err = s.moveAuditedTx(ctx, tx, id, newParentID, newName, ifRev)
		} else {
			moved, err = s.MoveTx(ctx, tx, id, newParentID, newName, ifRev)
		}
		if err == nil {
			movedPath, err = corestore.PathOf(ctx, tx, moved.ID)
		}
		return err
	})
	if err != nil {
		return corestore.Node{}, "", err
	}
	return moved, movedPath, nil
}

// MovePath resolves srcPath and destPath and moves inside one transaction,
// so a concurrent operation cannot relocate either path between resolution
// and mutation. A destPath naming an existing live directory means "move
// into, keep name"; otherwise its parent must exist and its basename becomes
// the new name, unless destPath ends with a slash. The returned canonical path
// is captured in the mutation transaction with the returned node.
func (s *Audit) MovePath(ctx context.Context, srcPath, destPath string) (corestore.Node, string, error) {
	return s.MovePathRevision(ctx, srcPath, destPath, corestore.UnconditionalRev)
}

// MovePathRevision is MovePath with an exact optional revision precondition.
func (s *Audit) MovePathRevision(
	ctx context.Context, srcPath, destPath string, ifRev int64,
) (corestore.Node, string, error) {
	var moved corestore.Node
	var movedPath string
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		src, err := s.NodeByPathIn(ctx, tx, srcPath)
		if err != nil {
			return fmt.Errorf("resolving %q: %w", srcPath, err)
		}
		moved, movedPath, err = s.moveNodeToPathTx(
			ctx, tx, src, ifRev, destPath,
		)
		return err
	})
	if err != nil {
		return corestore.Node{}, "", err
	}
	return moved, movedPath, nil
}

// MoveToPath moves the stable live node id to destPath while resolving the
// destination and enforcing ifRev in one transaction. Unlike MovePath, source
// identity is unaffected by concurrent ancestor moves.
func (s *Audit) MoveToPath(
	ctx context.Context, id, ifRev int64, destPath string,
) (corestore.Node, string, error) {
	var moved corestore.Node
	var movedPath string
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		src, err := corestore.NodeByIDTx(ctx, tx, id)
		if err != nil {
			return err
		}
		moved, movedPath, err = s.moveNodeToPathTx(ctx, tx, src, ifRev, destPath)
		return err
	})
	if err != nil {
		return corestore.Node{}, "", err
	}
	return moved, movedPath, nil
}

func (s *Audit) moveNodeToPathTx(
	ctx context.Context, tx *sql.Tx, src corestore.Node, ifRev int64, destPath string,
) (corestore.Node, string, error) {
	if src.ID == s.Root {
		return corestore.Node{}, "", corestore.ErrIsRoot
	}
	newParentID, newName, err := s.ResolveMoveTargetTx(ctx, tx, destPath, src.Name)
	if err != nil {
		return corestore.Node{}, "", err
	}
	active, err := corestore.AuditAuthorityActiveTx(ctx, tx)
	if err != nil {
		return corestore.Node{}, "", err
	}
	var moved corestore.Node
	if active {
		moved, err = s.moveAuditedTx(ctx, tx, src.ID, newParentID, newName, ifRev)
	} else {
		moved, err = s.MoveTx(ctx, tx, src.ID, newParentID, newName, ifRev)
	}
	if err != nil {
		return corestore.Node{}, "", err
	}
	movedPath, err := corestore.PathOf(ctx, tx, moved.ID)
	if err != nil {
		return corestore.Node{}, "", err
	}
	return moved, movedPath, nil
}
