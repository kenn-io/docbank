package querystore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"time"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
)

// CreatePhotoAlbum copies a caller's complete frozen photo set in one transaction.
func (s *QuerySnapshotService) CreatePhotoAlbum(ctx context.Context, owner, snapshotID, memberHash, name string, mutate func(context.Context, func() error) error) (photostore.PhotoSet, error) {
	cached, err := s.lookup(owner, snapshotID)
	if err != nil {
		return photostore.PhotoSet{}, err
	}
	var metadata SnapshotProjection
	if err := json.Unmarshal(cached.metadata, &metadata); err != nil {
		return photostore.PhotoSet{}, err
	}
	if !metadata.Photos {
		return photostore.PhotoSet{}, fmt.Errorf("%w: Documents snapshots cannot create photo albums; use a Photos snapshot", photostore.ErrInvalidPhotoAlbum)
	}
	members, err := s.CopyMembersBounded(ctx, owner, snapshotID, memberHash, int(querySnapshotMaxRows))
	if err != nil {
		return photostore.PhotoSet{}, err
	}
	ids := make([]string, 0, len(members))
	for _, member := range members {
		ids = append(ids, member.AssetID)
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return photostore.PhotoSet{}, err
	}
	var out photostore.PhotoSet
	write := func() error {
		return s.store.WithLogicalTx(ctx, func(tx *sql.Tx) error {
			if err := s.store.PhotoSnapshotLibraryMembersTx(ctx, tx, encoded, len(ids)); err != nil {
				return err
			}
			var err error
			out, err = photostore.InsertPhotoSet(ctx, tx, name)
			if err != nil {
				return err
			}
			if err = s.store.WritePhotoSetReceipts(ctx, tx, "set_create", photostore.PhotoSet{}, out, nil); err != nil {
				return err
			}
			// Fixed-width timestamps keep the default Added sort in frozen result order.
			stamps := make([]photostore.PhotoSetMemberStamp, len(ids))
			now := s.now().UTC()
			for i, id := range ids {
				stamps[i].ID = id
				stamps[i].AddedAt = now.Add(-time.Duration(i) * time.Nanosecond).Format(corestore.TimestampLayout)
			}
			out, err = s.store.ChangePhotoSetMembersTx(ctx, tx, out, true, ids, stamps)
			if err != nil {
				return err
			}
			_, err = s.lookup(owner, snapshotID)
			return err
		})
	}
	if mutate == nil {
		err = write()
	} else {
		err = mutate(ctx, write)
	}
	return out, err
}
