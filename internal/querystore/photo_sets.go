package querystore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/query"
)

func (s *Query) photoSetSelectionIDs(ctx context.Context, tx *sql.Tx, selection photostore.PhotoSetSelection) ([]string, error) {
	if selection.Hidden {
		if _, err := s.HiddenSession(ctx, tx); err != nil {
			return nil, err
		}
	}
	if len(selection.AssetIDs) > s.PhotoAuthoredTargetLimit() {
		return nil, photostore.ErrPhotoSetTooManyAssets
	}
	if selection.SkipUnavailable && selection.Query != nil {
		return nil, photostore.ErrPhotoSetSelector
	}
	if (selection.Query == nil) == (len(selection.AssetIDs) == 0) {
		return nil, photostore.ErrPhotoSetSelector
	}
	if selection.Query == nil {
		return s.photoSetExplicitIDs(ctx, tx, selection)
	}
	return s.photoSetQueryIDs(ctx, tx, selection)
}

func (s *Query) photoSetExplicitIDs(ctx context.Context, tx *sql.Tx, selection photostore.PhotoSetSelection) ([]string, error) {
	if selection.Coverage.Configuration != "" || selection.Coverage.ProfileFingerprint != "" {
		return nil, corestore.ErrInvalidPhotoQuery
	}
	ids := make([]string, 0, len(selection.AssetIDs))
	seen := map[string]bool{}
	for _, id := range selection.AssetIDs {
		if corestore.ValidateUUIDv4(id) != nil {
			return nil, photostore.ErrInvalidPhotoAlbum
		}
		if !seen[id] {
			ids = append(ids, id)
			seen[id] = true
		}
	}
	if selection.SkipUnavailable {
		value, err := query.Parse([]byte(`{}`))
		if err != nil {
			return nil, err
		}
		selection.AssetIDs = nil
		selection.Query = &value
		selection.SkipUnavailable = false
		eligible := make(map[string]bool, len(ids))
		for chunk := range slices.Chunk(ids, query.MaxIDValues) {
			value.Filters.AssetIDs = chunk
			current, err := s.photoSetSelectionIDs(ctx, tx, selection)
			if err != nil {
				return nil, err
			}
			for _, id := range current {
				eligible[id] = true
			}
		}
		return slices.DeleteFunc(ids, func(id string) bool { return !eligible[id] }), nil
	}
	for chunk := range slices.Chunk(ids, processingstore.PhotoSelectionChunkSize) {
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		count, hidden, err := func() (int, bool, error) {
			rows, err := tx.QueryContext(ctx, `SELECT hidden_at FROM photo_assets WHERE asset_id IN (`+corestore.NumberedPlaceholders(len(chunk), 0)+`)`, args...)
			if err != nil {
				return 0, false, err
			}
			defer func() { _ = rows.Close() }()
			count, hidden := 0, false
			for rows.Next() {
				var at sql.NullString
				if err := rows.Scan(&at); err != nil {
					return 0, false, err
				}
				count++
				hidden = hidden || at.Valid
			}
			return count, hidden, rows.Err()
		}()
		if err != nil {
			return nil, err
		}
		if count != len(chunk) {
			return nil, corestore.ErrNotFound
		}
		if hidden {
			if _, err := s.HiddenSession(ctx, tx); err != nil {
				return nil, err
			}
		}
	}
	return ids, nil
}

func (s *Query) photoSetQueryIDs(ctx context.Context, tx *sql.Tx, selection photostore.PhotoSetSelection) ([]string, error) {
	coverage, err := photostore.NormalizeCoverageSelection(selection.Coverage)
	if err != nil {
		return nil, err
	}
	compiled, err := (QueryCompiler{PhotoDisplayMetadata: true, photoHidden: selection.Hidden}).Compile(ctx, *selection.Query, QueryResolver{Q: tx, Postgres: s.PostgresSchema != ""})
	if err != nil {
		return nil, err
	}
	generation, err := CollectionGenerationTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	scope, err := photostore.NewPhotoBrowseScope(ctx, tx, compiled, generation, coverage, selection.Hidden)
	if err != nil {
		return nil, err
	}
	selectionSQL := `SELECT a.asset_id FROM ` + photostore.PhotoJoins(photostore.PhotoBrowseDisplayFrom, compiled.Postgres) + ` WHERE ` + scope.Where() + ` ORDER BY a.asset_id`
	if selection.Limit > 0 {
		selectionSQL += fmt.Sprintf(" LIMIT %d", selection.Limit+1)
	}
	sql, args, err := scope.Bind(selectionSQL)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ChangePhotoSetMembers adds or removes the selected assets at the expected revision.
// A query selection resolves only visible photos, so hidden members stay
// until they are removed by ID.
func (s *Query) ChangePhotoSetMembers(ctx context.Context, id string, revision int64, add bool, selection photostore.PhotoSetSelection) (photostore.PhotoSet, error) {
	var out photostore.PhotoSet
	err := s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		before, err := photostore.PhotoSetForMutation(ctx, tx, id, revision)
		if err != nil {
			return err
		}
		out = before
		ids, err := s.photoSetSelectionIDs(ctx, tx, selection)
		if errors.Is(err, photostore.ErrPhotoSetTooManyAssets) {
			return photostore.ErrInvalidPhotoAlbum
		}
		if err != nil {
			return err
		}
		out, err = s.ChangePhotoSetMembersTx(ctx, tx, before, add, ids, nil)
		if err != nil {
			return err
		}
		out, err = s.PhotoSetResponse(ctx, tx, out)
		return err
	})
	return out, err
}
