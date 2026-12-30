package auditstore

import (
	"context"
	"fmt"

	"go.kenn.io/docbank/internal/corestore"
)

// RequireNoValidityDeclarations: Audit history cannot yet record or replay document validity declarations.
func RequireNoValidityDeclarations(ctx context.Context, q corestore.MetadataQuerier) error {
	var present bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM node_supersessions) OR EXISTS(SELECT 1 FROM node_effective_windows)`).Scan(&present); err != nil {
		return fmt.Errorf("checking document validity declarations: %w", err)
	}
	if present {
		return fmt.Errorf("document validity declarations cannot coexist with audit authority: %w", corestore.ErrAuditMutationUnsupported)
	}
	return nil
}
