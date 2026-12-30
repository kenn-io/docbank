package processingstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/query"
)

// PromoteContentBlobTx: Released SQLite triggers own these effects. PostgreSQL writers perform them
// in the same transaction as the authoritative mutation, never after commit.
func (s *Processing) PromoteContentBlobTx(ctx context.Context, tx *sql.Tx, hash string) error {
	if s.PostgresSchema == "" {
		return nil
	}
	for _, statement := range []string{
		`DELETE FROM rendition_blob_staging WHERE blob_hash=$1`,
		`DELETE FROM derivative_blob_purge_pending WHERE blob_hash=$1`,
	} {
		if _, err := tx.ExecContext(ctx, statement, hash); err != nil {
			return err
		}
	}
	return nil
}

// RefreshPhotoTimelineTx applies the released timeline projection to current
// bytes, including claims bound to another retained version of the same bytes.
// Folder eligibility uses the same Go function registered with SQLite.
func (s *Processing) RefreshPhotoTimelineTx(ctx context.Context, tx *sql.Tx, nodeID int64) error {
	if s.PostgresSchema == "" {
		return nil
	}
	var fileID string
	var sidecar *string
	err := tx.QueryRowContext(ctx, `SELECT f.file_id,d.capture_time FROM photo_files f
  LEFT JOIN nodes n ON n.id=f.node_id LEFT JOIN content_versions v ON v.version_id=n.current_version_id
  LEFT JOIN photo_sidecar_dates d ON d.blob_sha256=v.blob_hash WHERE f.node_id=$1`, nodeID).Scan(&fileID, &sidecar)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var path, mtime, folder *string
	err = corestore.QueryRows(ctx, tx, `WITH RECURSIVE chain(observed_at,identity) AS (
   SELECT b.observed_at,b.provenance_identity FROM nodes n
   JOIN content_versions v ON v.version_id=n.current_version_id
   JOIN content_versions cv ON cv.node_id=n.id AND cv.blob_hash=v.blob_hash
   JOIN provenance_version_bindings b ON b.content_version_id=cv.version_id WHERE n.id=$1
   UNION SELECT chain.observed_at,p.identity FROM chain JOIN provenance p ON p.supersedes=chain.identity
  ) SELECT c.original_path,c.original_mtime,i.source_kind,i.source_desc
  FROM chain JOIN provenance c ON c.identity=chain.identity JOIN ingests i ON i.id=c.ingest_id
  WHERE NOT EXISTS(SELECT 1 FROM provenance successor WHERE successor.supersedes=c.identity)
  ORDER BY chain.observed_at,c.identity`, []any{nodeID}, func(rows *sql.Rows) error {
		var claimPath, kind, desc string
		var claimTime *string
		if err := rows.Scan(&claimPath, &claimTime, &kind, &desc); err != nil {
			return err
		}
		if folder == nil {
			if key, ok := query.PhotoFolderKey(kind, desc, claimPath); ok {
				path, folder = new(claimPath), new(key)
			}
		}
		if mtime == nil && claimTime != nil && !strings.HasPrefix(*claimTime, "0000") {
			mtime = claimTime
		}
		return nil
	})
	if err != nil {
		return err
	}
	var pathBytes []byte
	if path != nil {
		pathBytes = []byte(*path)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO photo_source_claims(file_id,original_path,original_mtime,folder_key) VALUES($1,$2,$3,$4)
  ON CONFLICT(file_id) DO UPDATE SET original_path=excluded.original_path,original_mtime=excluded.original_mtime,folder_key=excluded.folder_key`, fileID, pathBytes, mtime, folder); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM photo_timeline WHERE file_id=$1`, fileID); err != nil {
		return err
	}
	var sidecarKey, sidecarDay *string
	if sidecar != nil {
		timezone, offset := SidecarCaptureZone(*sidecar)
		if key := query.CaptureTimeKey(*sidecar, string(document.SourceMetadataPrecisionSecond), timezone, offset); key != "" {
			sidecarKey, sidecarDay = &key, new((*sidecar)[:len("2006-01-02")])
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO photo_timeline(file_id,sort_key,day,modified_time,folder_key)
  SELECT f.file_id,
   COALESCE(NULLIF(t.capture_sort_key,''),$2,substr(c.original_mtime,1,19)||'.'||substr(
    CASE WHEN substr(c.original_mtime,20,1)='.' THEN substr(c.original_mtime,21,length(c.original_mtime)-21) ELSE '' END||'000000000',1,9)),
   COALESCE(NULLIF(t.capture_date,''),$3,substr(c.original_mtime,1,10)),
   CASE WHEN NULLIF(t.capture_sort_key,'') IS NULL AND d.capture_time IS NULL THEN c.original_mtime END,
   CASE WHEN NULLIF(t.capture_sort_key,'') IS NOT NULL AND t.capture_time_precision IN ('second','fraction')
    THEN CASE WHEN t.capture_time_timezone IN ('utc','offset') THEN 'z' ELSE 'f' END||c.folder_key END
  FROM photo_files f JOIN nodes n ON n.id=f.node_id
  JOIN content_versions v ON v.version_id=n.current_version_id
  JOIN photo_source_claims c ON c.file_id=f.file_id
  LEFT JOIN source_metadata_heads h ON h.source_sha256=v.blob_hash
  LEFT JOIN photo_technical_metadata t ON t.generation_id=h.generation_id
  LEFT JOIN photo_sidecar_dates d ON d.blob_sha256=v.blob_hash
  WHERE f.file_id=$1 AND f.role<>'sidecar' AND (NULLIF(t.capture_sort_key,'') IS NOT NULL
   OR d.capture_time IS NOT NULL OR c.original_mtime IS NOT NULL)`, fileID, sidecarKey, sidecarDay)
	return err
}

// RefreshSourceMetadataPhotosTx mirrors the source-head and technical-projection
// triggers. Retained versions may share bytes, so visit each photo and asset
// once. An empty source selects all headed photos after a full re-projection.
func (s *Processing) RefreshSourceMetadataPhotosTx(ctx context.Context, tx *sql.Tx, source string) error {
	if s.PostgresSchema == "" {
		return nil
	}
	statement := `SELECT DISTINCT f.node_id,f.asset_id FROM photo_files f
		JOIN content_versions v ON v.node_id=f.node_id
		JOIN source_metadata_heads h ON h.source_sha256=v.blob_hash`
	var args []any
	if source != "" {
		statement += ` WHERE v.blob_hash=$1`
		args = []any{source}
	}
	var nodes []int64
	assets := map[string]bool{}
	if err := corestore.QueryRows(ctx, tx, statement, args, func(rows *sql.Rows) error {
		var nodeID int64
		var asset *string
		if err := rows.Scan(&nodeID, &asset); err != nil {
			return err
		}
		nodes = append(nodes, nodeID)
		if asset != nil {
			assets[*asset] = true
		}
		return nil
	}); err != nil {
		return fmt.Errorf("finding photos for source metadata: %w", err)
	}
	for _, nodeID := range nodes {
		if err := s.RefreshPhotoTimelineTx(ctx, tx, nodeID); err != nil {
			return fmt.Errorf("refreshing source metadata timeline: %w", err)
		}
	}
	for asset := range assets {
		if err := s.RefreshPhotoAssetWorkTx(ctx, tx, asset); err != nil {
			return err
		}
	}
	return nil
}
