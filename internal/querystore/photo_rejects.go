package querystore

import (
	"context"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
)

// PreflightPhotoRejects evaluates the complete scope in one read snapshot.
func (s *Query) PreflightPhotoRejects(
	ctx context.Context, request photostore.PhotoRejectsRequest,
) (photostore.PhotoRejectsPreflight, error) {
	var out photostore.PhotoRejectsPreflight
	read := func(q corestore.MetadataQuerier, generation processingstore.LexicalGeneration) error {
		var err error
		out, err = s.photoRejects(ctx, q, generation.ID, request)
		return err
	}
	err := s.WithLexicalGenerationRead(ctx, read)
	return out, err
}

func (s *Query) photoRejects(
	ctx context.Context, q corestore.MetadataQuerier, generation string, request photostore.PhotoRejectsRequest,
) (photostore.PhotoRejectsPreflight, error) {
	if request.Hidden {
		if _, err := s.HiddenSession(ctx, q); err != nil {
			return photostore.PhotoRejectsPreflight{}, err
		}
	}
	coverage, err := photostore.NormalizeCoverageSelection(request.Coverage)
	if err != nil {
		return photostore.PhotoRejectsPreflight{}, err
	}
	compiler := QueryCompiler{PhotoDisplayMetadata: true, photoHidden: request.Hidden}
	compiled, err := compiler.Compile(ctx, request.Query, QueryResolver{Q: q, Postgres: s.PostgresSchema != ""})
	if err != nil {
		return photostore.PhotoRejectsPreflight{}, err
	}
	scope, err := photostore.NewPhotoBrowseScope(ctx, q, compiled, generation, coverage, request.Hidden)
	if err != nil {
		return photostore.PhotoRejectsPreflight{}, err
	}
	countSQL, countArgs, err := scope.Bind(`SELECT COUNT(*) FROM ` + photostore.PhotoJoins(photostore.PhotoBrowseDisplayFrom, compiled.Postgres) + ` WHERE ` + scope.Where())
	if err != nil {
		return photostore.PhotoRejectsPreflight{}, err
	}
	batch := photostore.NewPhotoRejectsBatch()
	var scopedCount int
	if err := q.QueryRowContext(ctx, countSQL, countArgs...).Scan(&scopedCount); err != nil {
		return photostore.PhotoRejectsPreflight{}, err
	}
	statement, args, err := scope.Bind(photostore.PhotoJoins(photostore.PhotoRejectsSelect, compiled.Postgres) + ` WHERE ` + scope.Where() +
		` ORDER BY a.asset_id,member.file_id`)
	if err != nil {
		return photostore.PhotoRejectsPreflight{}, err
	}
	rows, err := q.QueryContext(ctx, statement, args...)
	if err != nil {
		return photostore.PhotoRejectsPreflight{}, err
	}
	defer func() { _ = rows.Close() }()
	var members []photostore.RejectedPhotoMember
	for rows.Next() {
		var m photostore.RejectedPhotoMember
		if err := rows.Scan(&m.AssetID, &m.AssetRevision, &m.FileID, &m.Role, &m.Flag,
			&m.NodeRevision, &m.TrashedAt, &m.Name); err != nil {
			return photostore.PhotoRejectsPreflight{}, err
		}
		if len(members) > 0 && m.AssetID != members[0].AssetID {
			batch.Add(members)
			members = members[:0]
		}
		members = append(members, m)
	}
	batch.Add(members)
	err = rows.Err()
	closeErr := rows.Close()
	if err != nil {
		return photostore.PhotoRejectsPreflight{}, err
	}
	if closeErr != nil {
		return photostore.PhotoRejectsPreflight{}, closeErr
	}
	batch.Out.Unchanged = scopedCount - batch.Out.Photos
	return batch.Out, nil
}
