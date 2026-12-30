package querystore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
)

// ProcessingSourceFenceRequest selects exactly one explicit or metadata-filter mode.
type ProcessingSourceFenceRequest struct {
	ContentVersionIDs []string
	Filters           *SearchOptions
}

// ResolveProcessingSourceFence resolves one bounded exact search population.
func (s *Query) ResolveProcessingSourceFence(
	ctx context.Context, request ProcessingSourceFenceRequest,
) (processingstore.ProcessingSourceFenceResolution, error) {
	explicit := len(request.ContentVersionIDs) != 0
	if explicit == (request.Filters != nil) {
		return processingstore.ProcessingSourceFenceResolution{}, fmt.Errorf(
			"%w: select exactly one request mode", processingstore.ErrInvalidProcessingSourceFence)
	}
	if explicit {
		ids := slices.Clone(request.ContentVersionIDs)
		sort.Strings(ids)
		for index, id := range ids {
			if err := corestore.ValidateUUIDv4(id); err != nil {
				return processingstore.ProcessingSourceFenceResolution{}, fmt.Errorf(
					"%w: content version ID is invalid", processingstore.ErrInvalidProcessingSourceFence)
			}
			if index > 0 && ids[index-1] == id {
				return processingstore.ProcessingSourceFenceResolution{}, fmt.Errorf(
					"%w: content version IDs must be unique", processingstore.ErrInvalidProcessingSourceFence)
			}
		}
		if len(ids) > s.SearchSourceFenceLimit() {
			return processingstore.ProcessingSourceFenceResolution{}, &processingstore.ProcessingSourceFenceScopeError{
				ObservedScopeCount: len(ids),
			}
		}
		return s.ResolveExplicitProcessingSourceFence(ctx, ids)
	}
	if len(request.Filters.ContentVersionIDs) != 0 {
		return processingstore.ProcessingSourceFenceResolution{}, fmt.Errorf(
			"%w: metadata filters cannot contain a source fence", processingstore.ErrInvalidProcessingSourceFence)
	}
	return s.resolveFilteredProcessingSourceFence(ctx, *request.Filters)
}

func (s *Query) resolveFilteredProcessingSourceFence(
	ctx context.Context, filters SearchOptions,
) (_ processingstore.ProcessingSourceFenceResolution, retErr error) {
	defer func() { retErr = corestore.PreserveCanceledDBError(ctx, retErr) }()
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return processingstore.ProcessingSourceFenceResolution{}, fmt.Errorf("starting source-fence snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	resolved, err := s.ResolveFilteredProcessingSourceFenceSnapshot(ctx, tx, filters)
	if err != nil {
		return processingstore.ProcessingSourceFenceResolution{}, err
	}
	if err := tx.Commit(); err != nil {
		return processingstore.ProcessingSourceFenceResolution{}, fmt.Errorf("closing source-fence snapshot: %w", err)
	}
	return resolved, nil
}

func (s *Query) ResolveFilteredProcessingSourceFenceSnapshot(
	ctx context.Context, snapshot *sql.Tx, filters SearchOptions,
) (processingstore.ProcessingSourceFenceResolution, error) {
	normalized, err := s.normalizeProcessingSearchFilters(ctx, snapshot, filters)
	if err != nil {
		return processingstore.ProcessingSourceFenceResolution{}, err
	}
	observed, err := s.liveSearchScopeCount(ctx, snapshot, normalized)
	if err != nil {
		return processingstore.ProcessingSourceFenceResolution{}, fmt.Errorf("counting source-fence scope: %w", err)
	}
	if observed > s.SearchSourceFenceLimit() {
		return processingstore.ProcessingSourceFenceResolution{}, &processingstore.ProcessingSourceFenceScopeError{
			ObservedScopeCount: observed,
		}
	}
	filterSQL, args := SearchFilterSQL(normalized, false, 0)
	rows, err := snapshot.QueryContext(ctx, `SELECT cv.version_id FROM `+corestore.NodeFrom+`
		WHERE n.kind='file' AND n.trashed_at IS NULL `+filterSQL+`
		ORDER BY cv.version_id`, args...)
	if err != nil {
		return processingstore.ProcessingSourceFenceResolution{}, fmt.Errorf("resolving source-fence scope: %w", err)
	}
	defer func() { _ = rows.Close() }()
	ids := make([]string, 0, observed)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return processingstore.ProcessingSourceFenceResolution{}, fmt.Errorf("reading source-fence scope: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return processingstore.ProcessingSourceFenceResolution{}, fmt.Errorf("reading source-fence scope: %w", err)
	}
	if len(ids) != observed {
		return processingstore.ProcessingSourceFenceResolution{}, errors.New("source-fence scope count disagrees")
	}
	return processingstore.ProcessingSourceFenceResolution{ContentVersionIDs: ids, ObservedScopeCount: observed}, nil
}

// NormalizeProcessingSearchFilters validates a filter-only live search population.
func (s *Query) NormalizeProcessingSearchFilters(ctx context.Context, filters SearchOptions) (SearchOptions, error) {
	return s.normalizeProcessingSearchFilters(ctx, s.DB, filters)
}

func (s *Query) normalizeProcessingSearchFilters(ctx context.Context, queryer corestore.RowQuerier, filters SearchOptions) (SearchOptions, error) {
	normalized, err := s.NormalizeSearchOptionsWithQuerier(ctx, queryer, filters)
	if err != nil {
		if errors.Is(err, corestore.ErrNotFound) || errors.Is(err, corestore.ErrNotDir) {
			return SearchOptions{}, err
		}
		return SearchOptions{}, fmt.Errorf("%w: %w", processingstore.ErrInvalidProcessingSourceFence, err)
	}
	return normalized, nil
}
