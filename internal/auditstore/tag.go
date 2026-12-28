package auditstore

import (
	"context"
	"database/sql"
	"fmt"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

// CreateTag defines a tag with a fresh stable identity.
func (s *Audit) CreateTag(ctx context.Context, name string) (vaultrecord.Tag, error) {
	name, err := corestore.NormalizeNewTagName(name)
	if err != nil {
		return vaultrecord.Tag{}, err
	}
	id, err := corestore.NewDisplayUUID("tag")
	if err != nil {
		return vaultrecord.Tag{}, fmt.Errorf("allocating tag ID: %w", err)
	}
	created := vaultrecord.Tag{ID: id, Name: name, Revision: 1}
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		return s.CreateTagTx(ctx, tx, created)
	})
	if err != nil {
		return vaultrecord.Tag{}, err
	}
	return created, nil
}

func (s *Audit) CreateTagTx(ctx context.Context, tx *sql.Tx, created vaultrecord.Tag) error {
	active, err := corestore.AuditAuthorityActiveTx(ctx, tx)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO tags(id,name) VALUES($1,$2)`, created.ID, created.Name); err != nil {
		if s.IsUniqueViolation(err) {
			return fmt.Errorf("tag %q: %w", created.Name, corestore.ErrExists)
		}
		return fmt.Errorf("creating tag %q: %w", created.Name, err)
	}
	if !active {
		return nil
	}
	return s.persistAuditedTagCreation(ctx, tx, created)
}

// RenameTag changes a tag's display name under an optimistic tag revision and
// advances every assigned node's metadata revision. Repeating the current name
// is an idempotent no-op only when ifRev still matches.
func (s *Audit) RenameTag(ctx context.Context, id string, ifRev int64, name string) (vaultrecord.Tag, error) {
	name, err := corestore.NormalizeNewTagName(name)
	if err != nil {
		return vaultrecord.Tag{}, err
	}
	var renamed vaultrecord.Tag
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		current, err := corestore.TagByIDQuery(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := corestore.CheckTagRevision(current, ifRev); err != nil {
			return err
		}
		if current.Name == name {
			renamed = current
			return nil
		}
		active, err := corestore.AuditAuthorityActiveTx(ctx, tx)
		if err != nil {
			return err
		}
		if active {
			renamed, err = s.renameAuditedTagTx(ctx, tx, current, name)
			return err
		}
		renamed, err = s.RenameTagTx(ctx, tx, current, name, corestore.CatalogTimestamp())
		return err
	})
	if err != nil {
		return vaultrecord.Tag{}, err
	}
	return renamed, nil
}

// DeleteTag removes one definition and all of its assignments, advancing each
// formerly assigned node's metadata revision exactly once.
func (s *Audit) DeleteTag(ctx context.Context, id string, ifRev int64) (vaultrecord.Tag, error) {
	var deleted vaultrecord.Tag
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		current, err := corestore.TagByIDQuery(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := corestore.CheckTagRevision(current, ifRev); err != nil {
			return err
		}
		active, err := corestore.AuditAuthorityActiveTx(ctx, tx)
		if err != nil {
			return err
		}
		if active {
			deleted, err = s.deleteAuditedTagTx(ctx, tx, current)
			return err
		}
		deleted, err = s.DeleteTagTx(ctx, tx, current, corestore.CatalogTimestamp())
		return err
	})
	if err != nil {
		return vaultrecord.Tag{}, err
	}
	return deleted, nil
}

// AssignTag attaches a tag to a node under an optimistic revision check.
// Repeating an existing assignment is an idempotent no-op only when ifRev
// still matches the current node revision.
func (s *Audit) AssignTag(
	ctx context.Context, tagID string, nodeID, ifRev int64,
) (corestore.TagAssignmentChange, error) {
	return s.changeTagAssignment(ctx, tagID, nodeID, ifRev, true)
}

// AssignTagPath resolves a live path and assigns a tag in the same transaction.
func (s *Audit) AssignTagPath(
	ctx context.Context, tagID, path string,
) (corestore.TagAssignmentChange, error) {
	return s.changeTagAssignmentPath(ctx, tagID, path, true)
}

// UnassignTag removes a tag from a node under an optimistic revision check.
// Repeating an absent assignment is an idempotent no-op only when ifRev still
// matches the current node revision.
func (s *Audit) UnassignTag(
	ctx context.Context, tagID string, nodeID, ifRev int64,
) (corestore.TagAssignmentChange, error) {
	return s.changeTagAssignment(ctx, tagID, nodeID, ifRev, false)
}

// UnassignTagPath resolves a live path and removes a tag in the same transaction.
func (s *Audit) UnassignTagPath(
	ctx context.Context, tagID, path string,
) (corestore.TagAssignmentChange, error) {
	return s.changeTagAssignmentPath(ctx, tagID, path, false)
}

func (s *Audit) changeTagAssignment(
	ctx context.Context, tagID string, nodeID, ifRev int64, assign bool,
) (corestore.TagAssignmentChange, error) {
	var result corestore.TagAssignmentChange
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		node, err := corestore.NodeByIDTx(ctx, tx, nodeID)
		if err != nil {
			return err
		}
		active, err := corestore.AuditAuthorityActiveTx(ctx, tx)
		if err != nil {
			return err
		}
		if active {
			result, err = s.ChangeAuditedTagAssignmentTx(
				ctx, tx, tagID, node, ifRev, assign,
			)
			return err
		}
		result, err = s.ChangeTagAssignmentTx(
			ctx, tx, tagID, node, ifRev, assign, corestore.CatalogTimestamp(),
		)
		return err
	})
	if err != nil {
		return corestore.TagAssignmentChange{}, err
	}
	return result, nil
}

func (s *Audit) changeTagAssignmentPath(
	ctx context.Context, tagID, path string, assign bool,
) (corestore.TagAssignmentChange, error) {
	var result corestore.TagAssignmentChange
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		node, err := s.NodeByPathIn(ctx, tx, path)
		if err != nil {
			return err
		}
		active, err := corestore.AuditAuthorityActiveTx(ctx, tx)
		if err != nil {
			return err
		}
		if active {
			result, err = s.ChangeAuditedTagAssignmentTx(
				ctx, tx, tagID, node, corestore.UnconditionalRev, assign,
			)
			return err
		}
		result, err = s.ChangeTagAssignmentTx(
			ctx, tx, tagID, node, corestore.UnconditionalRev, assign, corestore.CatalogTimestamp(),
		)
		return err
	})
	if err != nil {
		return corestore.TagAssignmentChange{}, err
	}
	return result, nil
}
