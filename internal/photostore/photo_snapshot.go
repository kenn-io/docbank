package photostore

import (
	"context"
	"encoding/json/v2"
	"strings"

	"go.kenn.io/docbank/internal/corestore"
)

func PhotoSnapshotPopulation(compiled CompiledQuery, generation string, coverage CoverageSelection, limit int64, suggestions bool) (CompiledQueryFragment, error) {
	if err := ValidatePhotoQuerySort(compiled.Query); err != nil {
		return CompiledQueryFragment{}, err
	}
	if compiled.Query.Sort.Field == "relevance" {
		statement, args, err := RankedPhotoStatement(compiled, generation, coverage, int(limit+1), true, suggestions, nil, false)
		return CompiledQueryFragment{SQL: statement, Args: args}, err
	}
	key := PhotoBrowseMissingKeyForBackend(compiled.Query.Sort.Field, compiled.Postgres)
	from := PhotoJoins(PhotoBrowseDisplayFrom, compiled.Postgres)
	if compiled.Query.Sort.Field == "added_time" {
		from, key, _ = PhotoBrowseOrderForBackend("added_time", compiled.Postgres)
	}
	if key == "" {
		return CompiledQueryFragment{}, corestore.ErrInvalidPhotoQuery
	}
	match, err := PhotoBrowseMatch(compiled, generation, coverage)
	if err != nil {
		return CompiledQueryFragment{}, err
	}
	if compiled.Query.Sort.Field == "added_time" {
		match = JoinCompiledFragments([]CompiledQueryFragment{match, {SQL: `sm.set_id=?`, Args: []any{compiled.Query.Filters.SetIDs[0]}}}, ` AND `)
	}
	direction := "ASC"
	if compiled.Query.Sort.Direction == "desc" {
		direction = "DESC"
	}
	order := `(` + key + `='') ASC,` + key + ` ` + direction + `,a.asset_id ASC`
	return CompiledQueryFragment{SQL: `SELECT n.id node_id,v.version_id content_version_id,a.asset_id,row_number() OVER (ORDER BY ` + order + `) photo_position FROM ` + from + ` WHERE ` + PhotoBrowseLiveDisplay + ` AND ` + PhotoVisibilityPredicate(compiled.PhotoHidden) + ` AND ` + match.SQL + ` ORDER BY ` + order + ` LIMIT ?`, Args: append(match.Args, limit+1), Relations: match.Relations}, nil
}

func (s *Photos) PhotoSnapshotLibraryMembersTx(ctx context.Context, tx corestore.RowQuerier, encoded []byte, count int) error {
	var eligible int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM (`+s.JSONArrayRowsSQL()+`) frozen JOIN photo_assets a ON a.asset_id=frozen.value `+strings.TrimPrefix(PhotoJoins(PhotoBrowseDisplayFrom, s.PostgresSchema != ""), `photo_assets a`)+` WHERE `+PhotoBrowseLiveDisplay+` AND `+PhotoVisibilityPredicate(false), string(encoded)).Scan(&eligible); err != nil {
		return err
	}
	if eligible != count {
		return ErrPhotoSnapshotMemberNotInLibrary
	}
	return nil
}

func RankedPhotoSnapshotPopulation(ranking *PhotoRanking) (CompiledQueryFragment, error) {
	encoded, err := json.Marshal(ranking.Members)
	if err != nil {
		return CompiledQueryFragment{}, err
	}
	return CompiledQueryFragment{SQL: `SELECT n.id node_id,v.version_id content_version_id,a.asset_id,CAST(rank.key AS INTEGER)+1 photo_position FROM json_each(?) rank JOIN photo_assets a ON a.asset_id=json_extract(rank.value,'$.asset_id') ` + strings.TrimPrefix(PhotoBrowseDisplayFrom, `photo_assets a`) + ` WHERE n.id=json_extract(rank.value,'$.node_id') AND v.version_id=json_extract(rank.value,'$.content_version_id') AND ` + PhotoBrowseLiveDisplay + ` AND ` + PhotoVisibilityPredicate(false) + ` ORDER BY CAST(rank.key AS INTEGER)`, Args: []any{string(encoded)}}, nil
}
