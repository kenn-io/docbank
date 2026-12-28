package store

import (
	"context"
	"errors"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
)

// IngestFileWithMembership performs one logical operational import. When the
// bytes already identify an existing node, it records that node as a member of
// run without creating a content version or reporting added content.
func (s *Store) IngestFileWithMembership(
	ctx context.Context, run photostore.IngestRun, parentID int64,
	name, blobHash string, size int64, mimeType, originalPath, originalMtime string,
	physical ...corestore.BlobPhysical,
) (corestore.Node, bool, error) {
	if err := photostore.RequireOperationalIngestRun(run); err != nil {
		return corestore.Node{}, false, err
	}
	receipt, added, _, err := s.ingestFile(
		ctx, run, parentID, name, blobHash, size, mimeType, originalPath, originalMtime,
		photostore.IngestFileOptions{ObserveMembership: true}, physical...,
	)
	return receipt.Node, added, err
}

// IngestFileWithMembershipPlanned binds directory resolution and creation to
// the transaction that publishes the labeled filesystem observation.
func (s *Store) IngestFileWithMembershipPlanned(
	ctx context.Context, run photostore.IngestRun, plan photostore.IngestDirectoryPlan,
	name, blobHash string, size int64, mimeType, originalPath, originalMtime string,
	physical ...corestore.BlobPhysical,
) (corestore.Node, bool, photostore.IngestDirectoryResolution, error) {
	if err := photostore.RequireOperationalIngestRun(run); err != nil {
		return corestore.Node{}, false, photostore.IngestDirectoryResolution{}, err
	}
	if run.InitialLabel == nil {
		return corestore.Node{}, false, photostore.IngestDirectoryResolution{},
			errors.New("planned filesystem ingest requires an initial label")
	}
	receipt, added, resolution, err := s.ingestFile(
		ctx, run, 0, name, blobHash, size, mimeType, originalPath, originalMtime,
		photostore.IngestFileOptions{ObserveMembership: true, DirectoryPlan: &plan}, physical...,
	)
	return receipt.Node, added, resolution, err
}

// IngestFileExactPlanned is the exact-create form of a planned labeled
// filesystem import.
func (s *Store) IngestFileExactPlanned(
	ctx context.Context, run photostore.IngestRun, plan photostore.IngestDirectoryPlan,
	name, blobHash string, size int64, mimeType, originalPath, originalMtime string,
	physical ...corestore.BlobPhysical,
) (corestore.Node, photostore.IngestDirectoryResolution, error) {
	if err := photostore.RequireOperationalIngestRun(run); err != nil {
		return corestore.Node{}, photostore.IngestDirectoryResolution{}, err
	}
	if run.InitialLabel == nil {
		return corestore.Node{}, photostore.IngestDirectoryResolution{},
			errors.New("planned filesystem ingest requires an initial label")
	}
	receipt, _, resolution, err := s.ingestFile(
		ctx, run, 0, name, blobHash, size, mimeType, originalPath, originalMtime,
		photostore.IngestFileOptions{Exact: true, DirectoryPlan: &plan}, physical...,
	)
	return receipt.Node, resolution, err
}
