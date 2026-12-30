package photostore

import (
	"context"
	"database/sql"
	"fmt"
	"go.kenn.io/docbank/internal/corestore"
	"strings"
)

type photoSource struct {
	identity, path, asset, target string
	eligible                      bool
}

const photoSourceObservedSQL = `COALESCE((SELECT MIN(b.observed_at) FROM provenance_version_bindings b WHERE b.provenance_identity=p.identity),i.started_at,'')`

func (s *Photos) BackfillPhotoSourcesTx(ctx context.Context, tx *sql.Tx) error {
	sources, err := s.photoSourcesTx(ctx, tx, "", false)
	if err != nil {
		return err
	}
	for file, source := range sources {
		if source.identity != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE photo_files SET source_provenance_identity=$1 WHERE file_id=$2 AND source_provenance_identity IS NULL`, source.identity, file); err != nil {
				return fmt.Errorf("backfilling photo source: %w", err)
			}
		}
	}
	return nil
}

func (s *Photos) photoSourcesTx(ctx context.Context, tx corestore.MetadataQuerier, assets string, checkout bool) (map[string]photoSource, error) {
	filter, bound := s.photoSourceAssetsFilter(assets)
	name := "n.name"
	if s.PostgresSchema != "" {
		name = "convert_to(n.name,'UTF8')"
	}
	rows, err := tx.QueryContext(ctx, `SELECT COALESCE(f.asset_id,CAST(f.node_id AS TEXT)),f.file_id,COALESCE(p.identity,''),CASE WHEN i.source_kind='url' THEN `+name+` ELSE COALESCE(p.original_path,`+name+`) END,
 COALESCE(f.sidecar_of_file_id,''),EXISTS(SELECT 1 FROM photo_assets a WHERE a.asset_id=f.asset_id AND a.hidden_at IS NULL AND a.excluded_at IS NULL) AND n.trashed_at IS NULL
 FROM photo_files f JOIN nodes n ON n.id=f.node_id LEFT JOIN provenance p ON p.node_id=f.node_id
 AND (($1 AND p.identity=f.source_provenance_identity) OR (NOT $1
 AND EXISTS(SELECT 1 FROM ingests origin WHERE origin.id=p.ingest_id AND NOT (`+(corestore.ProvenanceSQLDialect{Postgres: s.PostgresSchema != ""}).Embedded("origin.source_kind")+`))
 AND NOT EXISTS(SELECT 1 FROM provenance successor WHERE successor.supersedes=p.identity)))
 LEFT JOIN ingests i ON i.id=p.ingest_id WHERE `+filter+`($1 OR EXISTS(SELECT 1 FROM photo_files missing WHERE missing.source_provenance_identity IS NULL AND (missing.asset_id=f.asset_id OR missing.node_id=f.node_id)))
 ORDER BY `+photoSourceObservedSQL+`,i.started_at,p.ingest_id,p.original_path,p.identity`, append([]any{checkout}, bound...)...)
	if err != nil {
		return nil, fmt.Errorf("loading photo sources: %w", err)
	}
	defer func() { _ = rows.Close() }()
	sources := map[string]photoSource{}
	for rows.Next() {
		var source photoSource
		var file string
		if err := rows.Scan(&source.asset, &file, &source.identity, &source.path, &source.target, &source.eligible); err != nil {
			return nil, err
		}
		if source.identity != "" {
			source.path = normalizePhotoSourcePath(source.path)
		}
		if _, exists := sources[file]; !exists {
			sources[file] = source
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return sources, nil
}

// photoSourceAssetsFilter limits photo sources to a JSON list of asset IDs. An
// empty list adds no condition: an OR around it would keep the asset index unused.
func (s *Photos) photoSourceAssetsFilter(assets string) (string, []any) {
	if assets == "" {
		return "", nil
	}
	list := "json_each($2)"
	if s.PostgresSchema != "" {
		list = "json_array_elements_text($2::json)"
	}
	return "f.asset_id IN (SELECT value FROM " + list + ") AND ", []any{assets}
}

func normalizePhotoSourcePath(path string) string {
	windowsDrive := len(path) >= 3 && ((path[0] >= 'A' && path[0] <= 'Z') || (path[0] >= 'a' && path[0] <= 'z')) && path[1] == ':' && (path[2] == '\\' || path[2] == '/')
	if windowsDrive || strings.HasPrefix(path, `\\`) {
		return normalizePhotoWindowsSourcePath(path, windowsDrive)
	}
	return path
}

func normalizePhotoWindowsSourcePath(path string, drive bool) string {
	if drive {
		path = strings.ToUpper(path[:1]) + path[1:]
	}
	return strings.ReplaceAll(path, "\\", "/")
}
