package store

import (
	"context"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
)

// Ambiguity reasons tell the operator why a group was left for manual pairing.

// PreparePhotoImportDestination admits a stable destination without creating directories.
func (s *Store) PreparePhotoImportDestination(
	ctx context.Context, path string,
) (photostore.IngestDirectoryPlan, error) {
	plan, err := s.PrepareIngestDirectory(ctx, path)
	if err != nil {
		return plan, err
	}
	active, err := corestore.AuditAuthorityActiveTx(ctx, s.DB)
	if err != nil {
		return photostore.IngestDirectoryPlan{}, err
	}
	if active {
		return photostore.IngestDirectoryPlan{}, corestore.ErrAuditMutationUnsupported
	}
	return plan, nil
}
