package photostore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/query"
)

// ErrInvalidPhotoAlbum reports an invalid album name, cover, or member selection.
var ErrInvalidPhotoAlbum = errors.New("invalid photo album")

// PhotoSet is an album. Its membership is independent of photo visibility.
type PhotoSet struct {
	ID           string  `json:"id" db:"set_id"`
	Name         string  `json:"name" db:"name"`
	Starred      bool    `json:"starred" db:"starred"`
	Revision     int64   `json:"revision" db:"revision"`
	CoverAssetID *string `json:"cover_asset_id,omitzero" db:"cover_asset_id"`
	CreatedAt    string  `json:"created_at" db:"created_at"`
	UpdatedAt    string  `json:"updated_at" db:"updated_at"`
	DeletedAt    *string `json:"deleted_at,omitzero" db:"deleted_at"`
}

// PhotoSetSummary adds member counts and the effective ready cover to an album.
type PhotoSetSummary struct {
	PhotoSet

	MemberCount           int64   `json:"member_count"`
	IncludedCount         int64   `json:"included_count"`
	EffectiveCoverAssetID *string `json:"effective_cover_asset_id,omitzero"`
	CoverRotation         int     `json:"cover_rotation"`
	CoverGenerationID     *string `json:"cover_generation_id,omitzero"`
}

// PhotoSetSelection supplies either explicit IDs or the complete browse population.
type PhotoSetSelection struct {
	AssetIDs        []string
	Query           *query.Query
	Coverage        CoverageSelection
	Hidden          bool
	Limit           int
	SkipUnavailable bool
}

func validPhotoSetName(name string) bool {
	return strings.TrimSpace(name) != "" && utf8.ValidString(name) && utf8.RuneCountInString(name) <= 256 && !strings.ContainsRune(name, 0)
}

const photoSetColumns = `set_id,name,starred,revision,cover_asset_id,created_at,updated_at,deleted_at`

func scanPhotoSet(row interface{ Scan(dest ...any) error }) (PhotoSet, error) {
	var set PhotoSet
	err := row.Scan(&set.ID, &set.Name, &set.Starred, &set.Revision, &set.CoverAssetID, &set.CreatedAt, &set.UpdatedAt, &set.DeletedAt)
	return set, err
}

func photoSetByID(ctx context.Context, q corestore.MetadataQuerier, id string) (PhotoSet, error) {
	if corestore.ValidateUUIDv4(id) != nil {
		return PhotoSet{}, corestore.ErrNotFound
	}
	set, err := scanPhotoSet(q.QueryRowContext(ctx, `SELECT `+photoSetColumns+` FROM photo_sets WHERE set_id=$1 AND deleted_at IS NULL`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return PhotoSet{}, corestore.ErrNotFound
	}
	return set, err
}

func (s *Photos) photoSetSummary(ctx context.Context, q corestore.MetadataQuerier, set PhotoSet, recipe string) (PhotoSetSummary, error) {
	visible, err := s.PhotoSetResponse(ctx, q, set)
	if err != nil {
		return PhotoSetSummary{}, err
	}
	out := PhotoSetSummary{PhotoSet: visible}
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*),COUNT(n.id)
 FROM photo_set_members m
 JOIN photo_assets a ON a.asset_id=m.asset_id
 LEFT JOIN photo_files f ON f.file_id=a.display_file_id
 AND a.excluded_at IS NULL AND `+PhotoVisibilityPredicate(false)+`
 LEFT JOIN nodes n ON n.id=f.node_id AND `+PhotoBrowseLiveDisplay+`
 WHERE m.set_id=$1 AND (a.display_file_id IS NOT NULL OR
 EXISTS (SELECT 1 FROM photo_files member WHERE member.asset_id=m.asset_id))`,
		set.ID).Scan(&out.MemberCount, &out.IncludedCount); err != nil {
		return out, err
	}
	if out.IncludedCount == 0 {
		return out, nil
	}
	var id, generation string
	coverSQL := s.PhotoSetCoverSQL()
	if set.CoverAssetID != nil {
		err := q.QueryRowContext(ctx, coverSQL+` AND m.asset_id=$3`, set.ID, recipe, *set.CoverAssetID).Scan(&id, &generation, &out.CoverRotation)
		if err == nil {
			out.EffectiveCoverAssetID, out.CoverGenerationID = &id, &generation
			return out, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return out, err
		}
	}
	err = q.QueryRowContext(ctx, coverSQL+` ORDER BY m.added_at DESC,m.asset_id ASC LIMIT 1`, set.ID, recipe).Scan(&id, &generation, &out.CoverRotation)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err == nil {
		out.EffectiveCoverAssetID = &id
		out.CoverGenerationID = &generation
	}
	return out, err
}

func (s *Photos) PhotoSetCoverSQL() string {
	join := " CROSS JOIN "
	if s.PostgresSchema != "" {
		join = " JOIN "
	}
	return `SELECT a.asset_id,g.generation_id,f.rotation FROM photo_set_members m` + join +
		`photo_assets a ON a.asset_id=m.asset_id` + join +
		`photo_files f ON f.file_id=a.display_file_id` + join +
		`nodes n ON n.id=f.node_id` + join +
		`content_versions v ON v.version_id=n.current_version_id` + join +
		`visual_preview_generations g ON g.content_version_id=v.version_id AND g.source_sha256=v.blob_hash
 WHERE m.set_id=$1 AND ` + PhotoBrowseLiveDisplay + ` AND ` + PhotoVisibilityPredicate(false) + ` AND g.recipe_fingerprint=$2 AND g.state='ready' AND g.output_blob_hash IS NOT NULL`
}

// PhotoSet returns one live album summary using the given grid preview recipe.
func (s *Photos) PhotoSet(ctx context.Context, id, recipe string) (PhotoSetSummary, error) {
	var out PhotoSetSummary
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		set, err := photoSetByID(ctx, tx, id)
		if err != nil {
			return err
		}
		out, err = s.photoSetSummary(ctx, tx, set, recipe)
		return err
	})
	return out, err
}

// ListPhotoSets returns live albums, starred first, then by name.
func (s *Photos) ListPhotoSets(ctx context.Context, recipe string) ([]PhotoSetSummary, error) {
	out := make([]PhotoSetSummary, 0)
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT `+photoSetColumns+` FROM photo_sets WHERE deleted_at IS NULL ORDER BY starred DESC,name,set_id`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		var sets []PhotoSet
		for rows.Next() {
			set, err := scanPhotoSet(rows)
			if err != nil {
				return err
			}
			sets = append(sets, set)
		}
		err = rows.Err()
		closeErr := rows.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		for _, set := range sets {
			summary, err := s.photoSetSummary(ctx, tx, set, recipe)
			if err != nil {
				return err
			}
			out = append(out, summary)
		}
		return nil
	})
	return out, err
}

func InsertPhotoSet(ctx context.Context, tx *sql.Tx, name string) (PhotoSet, error) {
	if !validPhotoSetName(name) {
		return PhotoSet{}, ErrInvalidPhotoAlbum
	}
	id, err := corestore.NewUUIDv4()
	if err != nil {
		return PhotoSet{}, err
	}
	now := corestore.NowRFC3339()
	set := PhotoSet{ID: id, Name: name, Revision: 1, CreatedAt: now, UpdatedAt: now}
	_, err = tx.ExecContext(ctx, `INSERT INTO photo_sets(set_id,name,revision,created_at,updated_at) VALUES($1,$2,1,$3,$4)`, id, name, now, now)
	return set, err
}

func (s *Photos) photoSetReceiptChunkLimit() int {
	if s.PhotoSetReceiptChunkSize > 0 {
		return s.PhotoSetReceiptChunkSize
	}
	return 256
}

func (s *Photos) WritePhotoSetReceipts(ctx context.Context, tx *sql.Tx, operation string, before, after PhotoSet, ids []string) error {
	chunkSize := s.photoSetReceiptChunkLimit()
	for offset := 0; ; offset += chunkSize {
		end := min(offset+chunkSize, len(ids))
		state := func(set PhotoSet) any {
			return struct {
				Set      PhotoSet `json:"set"`
				AssetIDs []string `json:"asset_ids"`
			}{set, ids[offset:end]}
		}
		if err := s.writePhotoReceiptTx(ctx, tx, photoReceipt{Operation: operation, SetID: after.ID, BeforeRevision: before.Revision, AfterRevision: after.Revision, Before: state(before), After: state(after)}); err != nil {
			return err
		}
		if end == len(ids) {
			return nil
		}
	}
}

// CreatePhotoSet creates an empty album at revision 1.
func (s *Photos) CreatePhotoSet(ctx context.Context, name string) (PhotoSet, error) {
	var out PhotoSet
	err := s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		var err error
		out, err = InsertPhotoSet(ctx, tx, name)
		if err != nil {
			return err
		}
		return s.WritePhotoSetReceipts(ctx, tx, "set_create", PhotoSet{}, out, nil)
	})
	return out, err
}

func PhotoSetForMutation(ctx context.Context, tx *sql.Tx, id string, revision int64) (PhotoSet, error) {
	set, err := photoSetByID(ctx, tx, id)
	if err != nil {
		return set, err
	}
	if revision < 1 || set.Revision != revision {
		return PhotoSet{}, corestore.ErrStaleRevision
	}
	return set, nil
}

func (s *Photos) commitPhotoSet(ctx context.Context, tx *sql.Tx, before, after PhotoSet, operation string, ids []string) (PhotoSet, error) {
	after.Revision++
	after.UpdatedAt = corestore.NowRFC3339()
	if _, err := tx.ExecContext(ctx, `UPDATE photo_sets SET name=$1,starred=$2,revision=$3,cover_asset_id=$4,updated_at=$5,deleted_at=$6 WHERE set_id=$7`, after.Name, corestore.BoolInt(after.Starred), after.Revision, nullablePhotoString(after.CoverAssetID), after.UpdatedAt, nullablePhotoString(after.DeletedAt), after.ID); err != nil {
		return PhotoSet{}, err
	}
	return after, s.WritePhotoSetReceipts(ctx, tx, operation, before, after, ids)
}

// UpdatePhotoSet applies one album property decision at the expected revision.
func (s *Photos) UpdatePhotoSet(ctx context.Context, id string, revision int64, name *string, starred *bool, cover **string) (PhotoSet, error) {
	if name != nil && !validPhotoSetName(*name) {
		return PhotoSet{}, ErrInvalidPhotoAlbum
	}
	var out PhotoSet
	err := s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		before, err := PhotoSetForMutation(ctx, tx, id, revision)
		if err != nil {
			return err
		}
		out = before
		if name != nil {
			out.Name = *name
		}
		if starred != nil {
			out.Starred = *starred
		}
		if cover != nil {
			if *cover != nil {
				var hidden, member bool
				if err := tx.QueryRowContext(ctx, `SELECT hidden_at IS NOT NULL, EXISTS(SELECT 1 FROM photo_set_members WHERE set_id=$1 AND asset_id=$2) FROM photo_assets WHERE asset_id=$2`, id, **cover).Scan(&hidden, &member); err != nil {
					if errors.Is(err, sql.ErrNoRows) {
						return ErrInvalidPhotoAlbum
					}
					return err
				}
				if hidden {
					if _, err := s.HiddenSession(ctx, tx); err != nil {
						return err
					}
				}
				if !member {
					return ErrInvalidPhotoAlbum
				}
			}
			out.CoverAssetID = *cover
		}
		if out.Name != before.Name || out.Starred != before.Starred || !equalPhotoOptional(out.CoverAssetID, before.CoverAssetID) {
			out, err = s.commitPhotoSet(ctx, tx, before, out, "set_update", nil)
			if err != nil {
				return err
			}
		}
		out, err = s.PhotoSetResponse(ctx, tx, out)
		return err
	})
	return out, err
}

// DeletePhotoSet clears an album's members and cover and marks it deleted.
func (s *Photos) DeletePhotoSet(ctx context.Context, id string, revision int64) (PhotoSet, error) {
	var out PhotoSet
	err := s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		before, err := PhotoSetForMutation(ctx, tx, id, revision)
		if err != nil {
			return err
		}
		ids, err := PhotoSetMemberIDs(ctx, tx, id)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM photo_set_members WHERE set_id=$1`, id); err != nil {
			return err
		}
		out = before
		out.CoverAssetID = nil
		out.DeletedAt = new(corestore.NowRFC3339())
		out, err = s.commitPhotoSet(ctx, tx, before, out, "set_delete", ids)
		return err
	})
	return out, err
}

func PhotoSetMemberIDs(ctx context.Context, q corestore.MetadataQuerier, id string) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT asset_id FROM photo_set_members WHERE set_id=$1 ORDER BY added_at,asset_id`, id)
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

// DuplicatePhotoSet copies an album's star, cover, members, and added dates.
func (s *Photos) DuplicatePhotoSet(ctx context.Context, id string, revision int64, name string) (PhotoSet, error) {
	var out PhotoSet
	err := s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		before, err := PhotoSetForMutation(ctx, tx, id, revision)
		if err != nil {
			return err
		}
		out, err = InsertPhotoSet(ctx, tx, name)
		if err != nil {
			return err
		}
		out.Starred = before.Starred
		out.CoverAssetID = before.CoverAssetID
		if _, err := tx.ExecContext(ctx, `UPDATE photo_sets SET starred=$1,cover_asset_id=$2 WHERE set_id=$3`, corestore.BoolInt(out.Starred), nullablePhotoString(out.CoverAssetID), out.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO photo_set_members(set_id,asset_id,added_at) SELECT $1,asset_id,added_at FROM photo_set_members WHERE set_id=$2`, out.ID, id); err != nil {
			return err
		}
		ids, err := PhotoSetMemberIDs(ctx, tx, out.ID)
		if err != nil {
			return err
		}
		if err := s.WritePhotoSetReceipts(ctx, tx, "set_duplicate", PhotoSet{}, out, ids); err != nil {
			return err
		}
		out, err = s.PhotoSetResponse(ctx, tx, out)
		return err
	})
	return out, err
}

var ErrPhotoSetSelector = fmt.Errorf("provide either asset_ids or query: %w", ErrInvalidPhotoAlbum)

// ErrPhotoSetTooManyAssets reports more explicit asset IDs than one selection accepts.
// Callers map it to their own public limit error.
var ErrPhotoSetTooManyAssets = fmt.Errorf("select at most %d asset IDs", corestore.MaxBatchTagTargets)

type PhotoSetMemberStamp struct {
	ID      string `json:"id"`
	AddedAt string `json:"added_at"`
}

func (s *Photos) ChangePhotoSetMembersTx(ctx context.Context, tx *sql.Tx, before PhotoSet, add bool, ids []string, stamps []PhotoSetMemberStamp) (PhotoSet, error) {
	out := before
	encoded, err := json.Marshal(ids)
	if err != nil {
		return PhotoSet{}, err
	}
	condition := `EXISTS(SELECT 1 FROM photo_set_members m WHERE m.set_id=$2 AND m.asset_id=j.value)`
	if add {
		condition = `NOT ` + condition
	}
	rows, err := tx.QueryContext(ctx, `SELECT j.value FROM (`+s.JSONArrayRowsSQL()+`) j WHERE `+condition+` GROUP BY j.value ORDER BY MIN(j.position)`, string(encoded), before.ID)
	if err != nil {
		return PhotoSet{}, err
	}
	defer func() { _ = rows.Close() }()
	var changed []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return PhotoSet{}, err
		}
		changed = append(changed, id)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return PhotoSet{}, err
	}
	if add {
		if len(stamps) != 0 {
			ordered, marshalErr := json.Marshal(stamps)
			if marshalErr != nil {
				return PhotoSet{}, marshalErr
			}
			d := corestore.MetadataJSONDialect{Postgres: s.PostgresSchema != ""}
			_, err = tx.ExecContext(ctx, `WITH members AS (`+s.JSONArrayRowsSQL()+`)
 INSERT INTO photo_set_members(set_id,asset_id,added_at) SELECT $2,`+d.Text("member.value", "id")+`,`+d.Text("member.value", "added_at")+`
 FROM members member WHERE true ON CONFLICT(set_id,asset_id) DO NOTHING`, string(ordered), before.ID)
		} else {
			// SQLite needs a WHERE before ON CONFLICT on INSERT ... SELECT.
			_, err = tx.ExecContext(ctx, `WITH members AS (`+s.JSONArrayRowsSQL()+`)
 INSERT INTO photo_set_members(set_id,asset_id,added_at) SELECT $2,value,$3 FROM members WHERE true ON CONFLICT(set_id,asset_id) DO NOTHING`, string(encoded), before.ID, corestore.NowRFC3339())
		}
	} else {
		_, err = tx.ExecContext(ctx, `WITH members AS (`+s.JSONArrayRowsSQL()+`)
 DELETE FROM photo_set_members WHERE set_id=$2 AND asset_id IN (SELECT value FROM members)`, string(encoded), before.ID)
		if out.CoverAssetID != nil && slices.Contains(changed, *out.CoverAssetID) {
			out.CoverAssetID = nil
		}
	}
	if err != nil {
		return PhotoSet{}, err
	}
	if len(changed) == 0 {
		return out, nil
	}
	operation := "set_remove"
	if add {
		operation = "set_add"
	}
	return s.commitPhotoSet(ctx, tx, before, out, operation, changed)
}

func (s *Photos) PhotoSetResponse(ctx context.Context, q corestore.MetadataQuerier, set PhotoSet) (PhotoSet, error) {
	if set.CoverAssetID == nil {
		return set, nil
	}
	hidden, err := photoAssetHiddenQuery(ctx, q, *set.CoverAssetID)
	if err != nil {
		return PhotoSet{}, err
	}
	if hidden {
		if _, err := s.HiddenSession(ctx, q); errors.Is(err, ErrHiddenLocked) {
			set.CoverAssetID = nil
		} else if err != nil {
			return PhotoSet{}, err
		}
	}
	return set, nil
}

func photoAssetHiddenQuery(ctx context.Context, q corestore.MetadataQuerier, id string) (bool, error) {
	var hidden bool
	err := q.QueryRowContext(ctx, `SELECT hidden_at IS NOT NULL FROM photo_assets WHERE asset_id=$1`, id).Scan(&hidden)
	if errors.Is(err, sql.ErrNoRows) {
		return false, corestore.ErrNotFound
	}
	return hidden, err
}
