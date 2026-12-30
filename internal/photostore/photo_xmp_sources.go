package photostore

import (
	"context"
	"database/sql"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
	"slices"
	"strconv"
)

type PhotoXMPSourceVersion struct {
	Path      string
	Digest    string
	VersionID string
	Size      int64
}

// PhotoXMPSourceVersionsTx returns the latest bound version for each live
// outside path on a photo file, ordered by its latest observation, newest
// first. Docbank's own writes and photo checkouts are not outside sources, and
// pruning retains these versions so unchanged imports keep edits.
func (s *Photos) PhotoXMPSourceVersionsTx(ctx context.Context, q corestore.MetadataQuerier, nodeID int64) ([]PhotoXMPSourceVersion, error) {
	result := []PhotoXMPSourceVersion{}
	seen := map[string]bool{}
	err := corestore.QueryRows(ctx, q, `SELECT p.original_path,COALESCE(v.blob_hash,''),COALESCE(v.version_id,''),COALESCE(v.size,0) FROM provenance p
 JOIN ingests i ON i.id=p.ingest_id LEFT JOIN provenance_version_bindings b ON b.provenance_identity=p.identity
 LEFT JOIN content_versions v ON v.version_id=b.content_version_id AND v.node_id=p.node_id
 WHERE p.node_id=$1 AND EXISTS(SELECT 1 FROM photo_files pf WHERE pf.node_id=p.node_id)
 AND NOT (`+(corestore.ProvenanceSQLDialect{Postgres: s.PostgresSchema != ""}).Embedded("i.source_kind")+`) AND i.source_kind<>'photo-checkout'
 AND NOT EXISTS(SELECT 1 FROM provenance successor WHERE successor.supersedes=p.identity)
 ORDER BY b.observed_at DESC NULLS LAST,v.node_revision DESC NULLS LAST,p.identity DESC`, []any{nodeID}, func(rows *sql.Rows) error {
		var s PhotoXMPSourceVersion
		if err := rows.Scan(&s.Path, &s.Digest, &s.VersionID, &s.Size); err != nil {
			return err
		}
		s.Path = normalizePhotoSourcePath(s.Path)
		if !seen[s.Path] {
			seen[s.Path] = true
			result = append(result, s)
		}
		return nil
	})
	return result, err
}

// photoSourceLastReadSQL lists (path, node) pairs whose live node was the last
// to read the source file at path, when it read the bytes hash. anyNode keeps
// one node per path; browser paths that two camera cards share keep one each.
func (s *Photos) photoSourceLastReadSQL(hash string, anyNode bool) string {
	return `(SELECT original_path,node_id FROM (SELECT lr.original_path,lr.node_id,lv.blob_hash,ROW_NUMBER() OVER (PARTITION BY lr.original_path,CASE WHEN ` + strconv.FormatBool(anyNode) + ` THEN 0 ELSE lr.node_id END
 ORDER BY COALESCE(lb.observed_at,li.started_at) DESC,lv.node_revision DESC NULLS LAST,lr.identity DESC) AS age
 FROM provenance lr JOIN ingests li ON li.id=lr.ingest_id JOIN nodes ln ON ln.id=lr.node_id AND ln.trashed_at IS NULL
 LEFT JOIN provenance_version_bindings lb ON lb.provenance_identity=lr.identity
 LEFT JOIN content_versions lv ON lv.version_id=lb.content_version_id AND lv.node_id=lr.node_id
 WHERE lr.original_path IN (SELECT hp.original_path FROM content_versions hv JOIN provenance hp ON hp.node_id=hv.node_id WHERE hv.blob_hash=` + hash + `)
 AND NOT (` + (corestore.ProvenanceSQLDialect{Postgres: s.PostgresSchema != ""}).Embedded("li.source_kind") + `) AND li.source_kind<>'photo-checkout'
 AND NOT EXISTS(SELECT 1 FROM provenance successor WHERE successor.supersedes=lr.identity)) latest WHERE age=1 AND blob_hash=` + hash + `)`
}

// photoXMPHeadsTx lists the sources whose latest version is not the one the
// receipt holds a packet for, oldest observation first. The current version's
// heads go last, because the sidecar's bytes are theirs.
func (s *Photos) photoXMPHeadsTx(ctx context.Context, q corestore.MetadataQuerier, w PhotoXMPWork) ([]PhotoXMPHead, error) {
	sources, err := s.PhotoXMPSourceVersionsTx(ctx, q, w.Sidecar.Node.ID)
	if err != nil {
		return nil, err
	}
	entries := w.outside()
	var heads, current []PhotoXMPHead
	for _, s := range slices.Backward(sources) {
		own := photoXMPSourceIndex(entries, s.Path)
		if s.Digest == "" || own >= 0 && entries[own].VersionID == s.VersionID {
			continue
		}
		head := PhotoXMPHead{Path: s.Path, Digest: s.Digest, VersionID: s.VersionID, Size: s.Size}
		// A source with no packet of its own may hold bytes another source already supplied.
		if own < 0 {
			own = slices.IndexFunc(entries, func(e vaultrecord.PhotoXMPSource) bool { return e.Digest == s.Digest })
		}
		if own >= 0 {
			head.Base = &entries[own].PhotoXMPSnapshot
		}
		if s.VersionID == w.Sidecar.Node.CurrentVersionID {
			current = append(current, head)
		} else {
			heads = append(heads, head)
		}
	}
	return append(heads, current...), nil
}

func (s *Photos) PhotoSourceUnchangedTx(ctx context.Context, tx *sql.Tx, node corestore.Node, member PhotoImportMember) (bool, string, error) {
	sources, err := s.PhotoXMPSourceVersionsTx(ctx, tx, node.ID)
	if err != nil {
		return false, "", err
	}
	for _, source := range sources {
		if source.Path == normalizePhotoSourcePath(member.OriginalPath) {
			return source.Digest == member.BlobHash, source.VersionID, nil
		}
	}
	return false, "", nil
}
