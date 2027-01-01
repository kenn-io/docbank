package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
)

// PrepareIngestDirectory resolves as much of path as currently exists without
// creating metadata authority.
func (s *Store) PrepareIngestDirectory(
	ctx context.Context, path string,
) (photostore.IngestDirectoryPlan, error) {
	segments, err := photostore.NormalizeIngestDirectorySegments(path, corestore.SplitPath(path))
	if err != nil {
		return photostore.IngestDirectoryPlan{}, err
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return photostore.IngestDirectoryPlan{}, fmt.Errorf("beginning ingest directory snapshot: %w", err)
	}
	plan, err := prepareIngestDirectoryTx(ctx, tx, s.Root, segments)
	if err != nil {
		_ = tx.Rollback()
		return photostore.IngestDirectoryPlan{}, err
	}
	if err := tx.Commit(); err != nil {
		return photostore.IngestDirectoryPlan{}, fmt.Errorf("closing ingest directory snapshot: %w", err)
	}
	return plan, nil
}

// ExtendIngestDirectory resolves existing child names beneath a stable plan
// without creating metadata authority.
func (s *Store) ExtendIngestDirectory(
	ctx context.Context, plan photostore.IngestDirectoryPlan, names ...string,
) (photostore.IngestDirectoryPlan, error) {
	normalized, err := photostore.NormalizeIngestDirectorySegments("ingest child", names)
	if err != nil {
		return photostore.IngestDirectoryPlan{}, err
	}
	if err := photostore.ValidateIngestDirectoryPlan(plan); err != nil {
		return photostore.IngestDirectoryPlan{}, err
	}
	if len(plan.Segments) != 0 {
		plan.Segments = append(append([]string(nil), plan.Segments...), normalized...)
		return plan, nil
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return photostore.IngestDirectoryPlan{}, fmt.Errorf("beginning ingest directory snapshot: %w", err)
	}
	extended, err := prepareIngestDirectoryTx(ctx, tx, plan.AnchorID, normalized)
	if err != nil {
		_ = tx.Rollback()
		return photostore.IngestDirectoryPlan{}, err
	}
	if err := tx.Commit(); err != nil {
		return photostore.IngestDirectoryPlan{}, fmt.Errorf("closing ingest directory snapshot: %w", err)
	}
	return extended, nil
}

func prepareIngestDirectoryTx(
	ctx context.Context, tx *sql.Tx, anchorID int64, segments []string,
) (photostore.IngestDirectoryPlan, error) {
	anchor, err := corestore.LiveDirTx(ctx, tx, anchorID)
	if err != nil {
		return photostore.IngestDirectoryPlan{}, err
	}
	for i, segment := range segments {
		next, err := corestore.ChildByName(ctx, tx, anchor.ID, segment)
		switch {
		case err == nil:
			if !next.IsDir() {
				return photostore.IngestDirectoryPlan{}, fmt.Errorf("path segment %q: %w", segment, corestore.ErrNotDir)
			}
			anchor = next
		case errors.Is(err, corestore.ErrNotFound):
			return photostore.IngestDirectoryPlan{
				AnchorID: anchor.ID,
				Segments: append([]string(nil), segments[i:]...),
			}, nil
		default:
			return photostore.IngestDirectoryPlan{}, err
		}
	}
	return photostore.IngestDirectoryPlan{AnchorID: anchor.ID}, nil
}

// IsInitialIngestAdmissionError reports whether err rejected the run's initial
// label before the surrounding ingest mutation could publish authority.
func IsInitialIngestAdmissionError(err error) bool {
	var admission photostore.InitialIngestAdmissionError
	return errors.As(err, &admission)
}

// IngestDirectoryError identifies the failed plan in a finalization batch.
type IngestDirectoryError struct {
	Index int
	Err   error
}

func (e *IngestDirectoryError) Error() string { return e.Err.Error() }
func (e *IngestDirectoryError) Unwrap() error { return e.Err }

// FinalizeIngestDirectories commits a labeled filesystem import's remaining
// directories. A zero-document run is admitted inside the transaction and
// removed again before commit, so no collection receipt is published.
func (s *Store) FinalizeIngestDirectories(
	ctx context.Context, run photostore.IngestRun, plans []photostore.IngestDirectoryPlan,
) error {
	if run.InitialLabel == nil {
		return errors.New("finalizing ingest directories requires an initial label")
	}
	for index, plan := range plans {
		if err := photostore.ValidateIngestDirectoryPlan(plan); err != nil {
			return &IngestDirectoryError{Index: index, Err: err}
		}
	}
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		inserted, err := s.EnsureIngestRunForMutationTx(ctx, tx, run)
		if err != nil {
			return err
		}
		for index, plan := range plans {
			_, _, err := s.EnsureIngestDirectoryTx(ctx, tx, plan)
			if err != nil {
				return &IngestDirectoryError{Index: index, Err: err}
			}
		}
		if !inserted {
			return nil
		}
		labelResult, err := tx.ExecContext(ctx,
			`DELETE FROM collection_labels WHERE ingest_id=$1`, run.ID(),
		)
		if err != nil {
			return fmt.Errorf("removing zero-document collection label: %w", err)
		}
		labelRows, err := labelResult.RowsAffected()
		if err != nil {
			return fmt.Errorf("checking zero-document collection label removal: %w", err)
		}
		if labelRows != 1 {
			return fmt.Errorf("removing zero-document collection label changed %d rows", labelRows)
		}
		runResult, err := tx.ExecContext(ctx, `DELETE FROM ingests WHERE id=$1`, run.ID())
		if err != nil {
			return fmt.Errorf("removing zero-document ingest: %w", err)
		}
		runRows, err := runResult.RowsAffected()
		if err != nil {
			return fmt.Errorf("checking zero-document ingest removal: %w", err)
		}
		if runRows != 1 {
			return fmt.Errorf("removing zero-document ingest changed %d rows", runRows)
		}
		return nil
	})
}
