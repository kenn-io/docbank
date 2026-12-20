package store

import (
	"context"
	"errors"
	"fmt"

	"go.kenn.io/kit/packstore"
)

// ContentReference joins one immutable content version to the stable node that
// retains it. Path is populated only for a live node; trashed nodes deliberately
// have no resolvable virtual path.
type ContentReference struct {
	Version   ContentVersion
	Node      Node
	Path      string
	IsCurrent bool
}

// ContentReferenceOptions narrows references before totals and paging.
type ContentReferenceOptions struct {
	LiveCurrent        bool
	VisibleToPrincipal string
	Size               *int64
}

// ContentReferencesByHash returns one bounded, deterministic page of logical
// references to canonical SHA-256 content. A physical blob with no retained
// content version is not a match. Live current references sort first, followed
// by live history and then trashed references.
func (s *Store) ContentReferencesByHash(
	ctx context.Context, hash string, limit, offset int, filter ContentReferenceOptions,
) ([]ContentReference, int, error) {
	if _, err := packstore.ParseHash(hash); err != nil {
		return nil, 0, errors.New("content hash must be canonical lowercase SHA-256")
	}
	if limit < 1 || limit > 1000 {
		return nil, 0, errors.New("content-reference limit must be between 1 and 1000")
	}
	if offset < 0 {
		return nil, 0, errors.New("content-reference offset must not be negative")
	}

	where := "v.blob_hash = $1"
	args := []any{hash}
	if filter.LiveCurrent {
		where += " AND EXISTS (SELECT 1 FROM current_content_members m WHERE m.node_id = v.node_id AND m.version_id = v.version_id)"
	}
	if filter.VisibleToPrincipal != "" {
		where += " AND " + visibleContentVersion("v.version_id", "$2")
		args = append(args, storedString(s.postgresSchema != "", filter.VisibleToPrincipal))
	}
	if filter.Size != nil {
		where += fmt.Sprintf(" AND v.size = $%d", len(args)+1)
		args = append(args, *filter.Size)
	}
	paging := fmt.Sprintf("LIMIT $%d OFFSET $%d", len(args)+1, len(args)+2)
	args = append(args, limit, offset)

	// Totals and page are one statement so concurrent replacement, trash, or
	// trash-empty is observed entirely before or after the mutation. Select the
	// page before loading full metadata, checksums, and live paths.
	rows, err := s.db.QueryContext(ctx, `
		WITH RECURSIVE `+CurrentContentMembershipCTE+`, matching AS (
			SELECT v.version_id, v.node_id, v.node_revision,
			       n.trashed_at IS NOT NULL AS trashed_sort,
			       v.version_id != n.current_version_id AS historical_sort
			FROM content_versions v
			JOIN blobs b ON b.hash = v.blob_hash AND b.size = v.size
			JOIN nodes n ON n.id = v.node_id
			WHERE `+where+`
		), selected AS (
			SELECT * FROM matching
			ORDER BY trashed_sort, historical_sort, node_id, node_revision DESC, version_id
			`+paging+`
		), page AS (
			SELECT v.version_id, v.node_id, v.blob_hash,
			       COALESCE((SELECT md5 FROM blob_checksums WHERE blob_sha256=v.blob_hash), '') AS md5,
			       v.size, v.mime_type,
			       v.recorded_at, v.node_revision, v.introduced_operation_id,
			       v.transition_kind, v.source_version_id,
			       n.parent_id, n.name, n.kind, n.current_version_id,
			       current.blob_hash AS current_blob_hash,
			       COALESCE((SELECT md5 FROM blob_checksums WHERE blob_sha256=current.blob_hash), '') AS current_md5,
			       current.size AS current_size, current.mime_type AS current_mime_type,
			       n.revision, n.created_at, n.modified_at, n.trashed_at,
			       n.trashed_at IS NOT NULL AS trashed_sort,
			       v.version_id != n.current_version_id AS historical_sort
			FROM selected
			JOIN content_versions v ON v.version_id = selected.version_id
			JOIN nodes n ON n.id = v.node_id
			LEFT JOIN content_versions current
			  ON current.node_id = n.id AND current.version_id = n.current_version_id
		), totals AS (
			SELECT COUNT(*) AS total FROM matching
		), ancestry(version_id, id, parent_id, path) AS (
			SELECT version_id, node_id, parent_id, name
			FROM page WHERE trashed_at IS NULL
			UNION ALL
			SELECT a.version_id, n.id, n.parent_id,
			       CASE WHEN n.name = '' THEN '/' || a.path ELSE n.name || '/' || a.path END
			FROM nodes n JOIN ancestry a ON n.id = a.parent_id
			WHERE n.trashed_at IS NULL
		), paths AS (
			SELECT version_id, path FROM ancestry WHERE parent_id IS NULL
		)
		SELECT totals.total,
		       COALESCE(page.version_id, ''), COALESCE(page.node_id, 0),
		       COALESCE(page.blob_hash, ''), COALESCE(page.md5, ''),
		       COALESCE(page.size, 0),
		       COALESCE(page.mime_type, ''), COALESCE(page.recorded_at, ''),
		       COALESCE(page.node_revision, 0),
		       COALESCE(page.introduced_operation_id, ''),
		       COALESCE(page.transition_kind, ''), page.source_version_id,
		       COALESCE(page.node_id, 0), page.parent_id, COALESCE(page.name, ''),
		       COALESCE(page.kind, ''), COALESCE(page.current_version_id, ''),
		       COALESCE(page.current_blob_hash, ''), COALESCE(page.current_md5, ''),
		       COALESCE(page.current_size, 0),
		       COALESCE(page.current_mime_type, ''), COALESCE(page.revision, 0),
		       COALESCE(page.created_at, ''), COALESCE(page.modified_at, ''),
		       page.trashed_at, COALESCE(paths.path, ''),
		       COALESCE(NOT page.historical_sort, false)
		FROM totals LEFT JOIN page ON true
		LEFT JOIN paths ON paths.version_id = page.version_id
		ORDER BY page.trashed_sort, page.historical_sort, page.node_id,
		         page.node_revision DESC, page.version_id`, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("looking up content hash %s: %w", hash, err)
	}
	defer func() { _ = rows.Close() }()

	references := make([]ContentReference, 0)
	var total int
	for rows.Next() {
		var ref ContentReference
		if err := rows.Scan(
			&total,
			&ref.Version.ID, &ref.Version.NodeID, &ref.Version.BlobHash,
			&ref.Version.MD5, &ref.Version.Size, &ref.Version.MimeType, &ref.Version.RecordedAt,
			&ref.Version.NodeRevision, &ref.Version.IntroducedOperationID,
			&ref.Version.TransitionKind, &ref.Version.SourceVersionID,
			&ref.Node.ID, &ref.Node.ParentID, &ref.Node.Name, &ref.Node.Kind,
			&ref.Node.CurrentVersionID, &ref.Node.BlobHash, &ref.Node.MD5, &ref.Node.Size,
			&ref.Node.MimeType, &ref.Node.Revision, &ref.Node.CreatedAt,
			&ref.Node.ModifiedAt, &ref.Node.TrashedAt, &ref.Path, &ref.IsCurrent,
		); err != nil {
			return nil, 0, fmt.Errorf("looking up content hash %s: scanning page: %w", hash, err)
		}
		if ref.Version.ID != "" {
			references = append(references, ref)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("looking up content hash %s: %w", hash, err)
	}
	return references, total, nil
}

// A plain document has no occurrences. A media source or supplied input needs
// at least one visible occurrence belonging to the caller.
func visibleContentVersion(version, principal string) string {
	return `(SELECT COALESCE(MAX(CASE WHEN o.visible=1 AND o.caller_principal=` + principal + ` THEN 1 ELSE 0 END),1)
		FROM media_occurrences o WHERE o.source_version_id IN (SELECT source_version_id FROM media_source_versions WHERE content_version_id=` + version + `)
		OR o.occurrence_id IN (SELECT occurrence_id FROM media_input_artifacts WHERE content_version_id=` + version + `))=1`
}

func (s *Store) ContentVersionVisible(ctx context.Context, version, principal string) (bool, error) {
	var visible bool
	err := s.db.QueryRowContext(ctx, "SELECT "+visibleContentVersion("$2", "$1"), storedString(s.postgresSchema != "", principal), version).Scan(&visible)
	return visible, err
}
