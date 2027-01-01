package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"strings"
	"uuid"
)

// BrowserPhotoImport describes recorded members of one browser selection.
type BrowserPhotoImport struct {
	IngestID        string            `json:"-"`
	SourceID        string            `json:"source_id"`
	Folder          string            `json:"folder"`
	Groups          int               `json:"groups"`
	FolderSelection bool              `json:"folder_selection"`
	Members         map[string]string `json:"-"`
}

// BrowserPhotoImportMember describes one current browser provenance path.
type BrowserPhotoImportMember struct {
	SourceID     uuid.UUID
	RelativePath string
	BlobHash     string
}

// BrowserPhotoImport finds a browser source from its committed provenance.
func (s *Store) BrowserPhotoImport(ctx context.Context, sourceID string) (BrowserPhotoImport, bool, error) {
	pathMatch, wildcard := "LIKE", "%"
	if s.PostgresSchema == "" {
		pathMatch, wildcard = "GLOB", "*"
	}
	pattern := "browser:" + wildcard + "/" + wildcard
	if sourceID != "" {
		if _, err := uuid.Parse(sourceID); err != nil {
			return BrowserPhotoImport{}, false, nil
		}
		pattern = "browser:" + sourceID + "/" + wildcard
	}
	var original, desc, ingestID string
	err := s.DB.QueryRowContext(ctx, `SELECT p.original_path,i.source_desc,i.id
		FROM provenance p JOIN ingests i ON i.id=p.ingest_id JOIN nodes n ON n.id=p.node_id
		WHERE i.source_kind=$1 AND i.source_desc LIKE 'browser: %' AND p.original_path `+pathMatch+` $2
		AND NOT EXISTS (SELECT 1 FROM provenance successor WHERE successor.supersedes=p.identity)
		ORDER BY i.started_at DESC,p.original_path DESC LIMIT 1`, corestore.StoredString(s.PostgresSchema != "", "photo-import"), pattern).Scan(&original, &desc, &ingestID)
	if errors.Is(err, sql.ErrNoRows) {
		return BrowserPhotoImport{}, false, nil
	}
	if err != nil {
		return BrowserPhotoImport{}, false, fmt.Errorf("finding browser photo import: %w", err)
	}
	id, _, ok := strings.Cut(strings.TrimPrefix(original, "browser:"), "/")
	if _, err := uuid.Parse(id); !ok || err != nil {
		return BrowserPhotoImport{}, false, nil
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT p.original_path,cv.blob_hash
		FROM provenance p JOIN ingests i ON i.id=p.ingest_id JOIN nodes n ON n.id=p.node_id
		JOIN provenance_version_bindings b ON b.provenance_identity=p.identity
		JOIN content_versions cv ON cv.version_id=b.content_version_id
		WHERE i.source_kind=$1 AND p.original_path `+pathMatch+` $2
		AND NOT EXISTS (SELECT 1 FROM provenance successor WHERE successor.supersedes=p.identity)`, corestore.StoredString(s.PostgresSchema != "", "photo-import"), "browser:"+id+"/"+wildcard)
	if err != nil {
		return BrowserPhotoImport{}, false, fmt.Errorf("reading browser photo import: %w", err)
	}
	defer func() { _ = rows.Close() }()
	result := BrowserPhotoImport{IngestID: ingestID, SourceID: id, Folder: strings.TrimPrefix(desc, "browser: "), Members: map[string]string{}}
	groups := map[string]bool{}
	for rows.Next() {
		var path, hash string
		if err := rows.Scan(&path, &hash); err != nil {
			return BrowserPhotoImport{}, false, err
		}
		relative := strings.TrimPrefix(path, "browser:"+id+"/")
		if relative == "" {
			continue
		}
		if old, exists := result.Members[relative]; exists && old != hash {
			result.Members[relative] = ""
		} else if !exists {
			result.Members[relative] = hash
		}
		result.FolderSelection = result.FolderSelection || strings.Contains(relative, "/")
		groups[photostore.PhotoImportGroupKey(relative, photostore.ClassifyPhotoSource(relative).Kind)] = true
	}
	if err := rows.Err(); err != nil {
		return BrowserPhotoImport{}, false, err
	}
	result.Groups = len(groups)
	return result, result.Groups > 0, nil
}

// BrowserPhotoImportPaths finds current browser provenance at exact selected
// relative paths.
func (s *Store) BrowserPhotoImportPaths(
	ctx context.Context, relativePaths []string,
) ([]BrowserPhotoImportMember, error) {
	selected := make(map[string]bool, len(relativePaths))
	for _, relativePath := range relativePaths {
		if relativePath != "" {
			selected[relativePath] = true
		}
	}
	if len(selected) == 0 {
		return nil, nil
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT p.original_path,cv.blob_hash
		FROM provenance p JOIN ingests i ON i.id=p.ingest_id
		JOIN provenance_version_bindings b ON b.provenance_identity=p.identity
		JOIN content_versions cv ON cv.version_id=b.content_version_id
		WHERE i.source_kind='photo-import' AND i.source_desc LIKE 'browser: %'
		AND NOT EXISTS (SELECT 1 FROM provenance successor WHERE successor.supersedes=p.identity)`)
	if err != nil {
		return nil, fmt.Errorf("finding browser photo import paths: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var members []BrowserPhotoImportMember
	for rows.Next() {
		var original, hash string
		if err := rows.Scan(&original, &hash); err != nil {
			return nil, err
		}
		original, ok := strings.CutPrefix(original, "browser:")
		if !ok {
			continue
		}
		id, relativePath, ok := strings.Cut(original, "/")
		sourceID, err := uuid.Parse(id)
		if !ok || err != nil {
			continue
		}
		if !selected[relativePath] {
			continue
		}
		members = append(members, BrowserPhotoImportMember{
			SourceID: sourceID, RelativePath: relativePath, BlobHash: hash,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return members, nil
}
