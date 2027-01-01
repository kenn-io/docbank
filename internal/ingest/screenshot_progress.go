//go:build screenshots

package ingest

import (
	"context"
	"os"
	"strconv"

	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
)

func init() {
	configureImportCheckpoint()
}

func configureImportCheckpoint() {
	importCheckpoint = nil
	if checkpoint, err := strconv.Atoi(os.Getenv("DOCBANK_SCREENSHOT_IMPORT_CHECKPOINT")); err == nil && checkpoint > 0 {
		importCheckpoint = func(ctx context.Context, s *store.Store, id string, done int) error {
			if done != checkpoint {
				return nil
			}
			for {
				op, err := s.StorageOperation(ctx, id)
				if err != nil || op.CancelRequested {
					return err
				}
				control, err := s.LaneControl(ctx, processingstore.StorageOperationKindPhotoImport)
				if err != nil || control.Paused {
					return err
				}
				if err := jobs.Wait(ctx, jobs.LanePollInterval); err != nil {
					return err
				}
			}
		}
	}
}
