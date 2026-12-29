package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"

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

type PreparedIngestFile struct {
	ParentID                              int64
	DirectoryPlan                         *photostore.IngestDirectoryPlan
	Replacement                           *corestore.Node // nil for an ordinary add; ID zero requires an absent target.
	BlobHash                              string
	Size                                  int64
	MimeType, OriginalPath, OriginalMtime string
	Physical                              corestore.BlobPhysical
}

type IngestedFile struct {
	Added      bool
	Resolution photostore.IngestDirectoryResolution
}

// IngestFiles records the prepared files in order and returns results only after commit.
func (s *Store) IngestFiles(ctx context.Context, run photostore.IngestRun, files []PreparedIngestFile) ([]IngestedFile, error) {
	if len(files) == 0 {
		return nil, nil
	}
	if err := photostore.RequireOperationalIngestRun(run); err != nil {
		return nil, err
	}
	for _, file := range files {
		if file.DirectoryPlan != nil && run.InitialLabel == nil {
			return nil, errors.New("planned filesystem ingest requires an initial label")
		}
	}
	results := make([]IngestedFile, len(files))
	err := s.WithIngestTx(ctx, run, func(tx *sql.Tx) error {
		for i, file := range files {
			var err error
			observed := file.Replacement
			if observed != nil && observed.ID != 0 {
				_, results[i].Added, err = s.ReplaceContentForIngestTx(ctx, tx, run, observed.ID, observed.Revision,
					file.BlobHash, file.Size, file.MimeType, file.OriginalPath, file.OriginalMtime, file.Physical)
			} else {
				options := photostore.IngestFileOptions{
					Exact: observed != nil, ObserveMembership: observed == nil, DirectoryPlan: file.DirectoryPlan,
				}
				_, results[i].Added, results[i].Resolution, err = s.IngestFileTx(ctx, tx, run, file.ParentID,
					filepath.Base(file.OriginalPath), file.BlobHash, file.Size, file.MimeType, file.OriginalPath, file.OriginalMtime, options, file.Physical)
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}
