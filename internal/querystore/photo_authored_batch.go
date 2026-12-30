package querystore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func (s *Query) PreparePhotoAuthored(ctx context.Context, selection photostore.PhotoSetSelection) (photostore.PhotoAuthoredPreparation, error) {
	if selection.Limit != photostore.MaxPhotoStackTargets {
		selection.Limit = s.PhotoAuthoredTargetLimit()
	}
	result := photostore.PhotoAuthoredPreparation{Assets: []photostore.PhotoAsset{}, Targets: []photostore.PhotoPreparedTarget{}}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		ids, err := s.photoAuthoredSelectionIDs(ctx, tx, selection)
		if err != nil {
			return err
		}
		settings, err := photostore.PhotoSettingsTx(ctx, tx)
		if err != nil {
			return err
		}
		var loaded map[string]photostore.PhotoAuthoredLoaded
		if selection.Limit == photostore.MaxPhotoStackTargets {
			loaded = map[string]photostore.PhotoAuthoredLoaded{}
		}
		preparer := photostore.PhotoAuthoredPreparer{Store: s.Photos, Tx: tx, Hidden: selection.Hidden, Single: len(ids) == 1, Settings: settings, Result: &result, Limit: selection.Limit, Loaded: loaded}
		for chunk := range slices.Chunk(ids, s.PhotoSelectChunkLimit()) {
			if err := preparer.Prepare(ctx, chunk); err != nil {
				return err
			}
		}
		if selection.Limit == photostore.MaxPhotoStackTargets && len(ids) > 1 {
			if offers, offerErr := s.BestShotsTx(ctx, tx, ids, result, loaded); offerErr == nil {
				result.Proposals = offers
			} else {
				slog.WarnContext(ctx, "compute prepared photo best shots", "error", offerErr)
			}
		}
		if len(result.Assets) == 1 {
			result.Suggestions, err = s.PhotoSuggestionsQuery(ctx, tx, result.Assets[0].ID)
			return err
		}
		return nil
	})
	return result, err
}

// photoAuthoredSelectionIDs resolves a metadata-edit selection and maps album
// selection errors to their photo-edit equivalents.
func (s *Query) photoAuthoredSelectionIDs(ctx context.Context, tx *sql.Tx, selection photostore.PhotoSetSelection) ([]string, error) {
	ids, err := s.photoSetSelectionIDs(ctx, tx, selection)
	switch {
	case errors.Is(err, photostore.ErrPhotoSetTooManyAssets):
		return nil, photostore.ErrPhotoEditFileLimit
	case errors.Is(err, photostore.ErrPhotoSetSelector):
		return nil, fmt.Errorf("provide either asset_ids or query: %w", vaultrecord.ErrInvalidPhotoAsset)
	case selection.Query == nil && !selection.Hidden && errors.Is(err, photostore.ErrHiddenLocked):
		return nil, corestore.ErrNotFound
	case err != nil:
		return nil, err
	}
	if len(ids) == 0 && !selection.SkipUnavailable {
		return nil, vaultrecord.ErrInvalidPhotoAsset
	}
	return ids, nil
}
