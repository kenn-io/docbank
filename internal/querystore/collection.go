package querystore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"go.kenn.io/docbank/internal/corestore"
)

// CollectionMembershipCTE is the shared active-file membership relation used
// by every collection summary and member read. It intentionally omits WITH so
// callers can compose it with other CTEs. LOWER preserves the case-insensitive
// embedded-prefix rule on both database engines.
const CollectionMembershipCTE = `collection_members AS (` + collectionMembershipSelect + `)`

const notEmbeddedCollectionKind = "NOT (LOWER(i.source_kind) LIKE 'embedded:%')"

func CollectionMembershipSQL(postgres bool) string {
	return `collection_members AS (` + collectionMembershipSelectSQL(postgres) + `)`
}

func collectionMembershipSelectSQL(postgres bool) string {
	if postgres {
		return collectionMembershipPrefix + "NOT (" + (corestore.ProvenanceSQLDialect{Postgres: true}).Embedded("i.source_kind") + ")" + collectionMembershipSuffix
	}
	return collectionMembershipSelect
}

const collectionMembershipPrefix = `
    SELECT DISTINCT p.ingest_id, p.node_id
    FROM provenance p
    JOIN ingests i ON i.id = p.ingest_id
    JOIN nodes n ON n.id = p.node_id
    WHERE `

const collectionMembershipSuffix = `
      AND n.kind = 'file' AND n.trashed_at IS NULL
      AND NOT EXISTS (SELECT 1 FROM provenance later WHERE later.supersedes = p.identity)
`

const collectionMembershipSelect = collectionMembershipPrefix + notEmbeddedCollectionKind + collectionMembershipSuffix

// matchedCollectionMembershipSQL consumes matched_members(node_id).
func matchedCollectionMembershipSQL(postgres bool) string {
	return `collection_members AS (` + collectionMembershipSelectSQL(postgres) + `
      AND p.node_id IN (SELECT node_id FROM matched_members)
)`
}

// Collection is one document-bearing operational ingest and its current
// membership summary. LabelRevision advances independently of membership.
type Collection struct {
	ID, SourceKind, SourceDescription, StartedAt string
	FileCount, TotalBytes                        int64
	Label                                        *string
	LabelRevision                                int64
	LabelUpdatedAt                               string
}

// CollectionMemberPage binds one collection summary and member page to the
// same read snapshot.
type CollectionMemberPage struct {
	Collection Collection
	Items      []corestore.NodeView
	Total      int
}

const collectionColumns = `i.id, i.source_kind, i.source_desc, i.started_at,
	COUNT(cm.node_id), COALESCE(SUM(cv.size), 0), l.label,
	COALESCE(l.revision, 1), COALESCE(l.updated_at, i.started_at)`

func scanCollection(row interface{ Scan(args ...any) error }) (Collection, error) {
	var collection Collection
	var label sql.NullString
	err := row.Scan(&collection.ID, &collection.SourceKind,
		&collection.SourceDescription, &collection.StartedAt,
		&collection.FileCount, &collection.TotalBytes, &label,
		&collection.LabelRevision, &collection.LabelUpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Collection{}, corestore.ErrNotFound
	}
	if err != nil {
		return Collection{}, fmt.Errorf("scanning collection: %w", err)
	}
	collection.Label = corestore.StringPtr(label)
	return collection, nil
}

func CollectionSummaryByID(
	ctx context.Context, q corestore.RowQuerier, id string, postgres bool,
) (Collection, error) {
	// Bind the membership filter directly so SQLite can apply it before
	// materializing the DISTINCT CTE. Joining through i.id first computes
	// every collection's membership, including unrelated imports.
	collection, err := scanCollection(q.QueryRowContext(ctx, `WITH `+CollectionMembershipSQL(postgres)+`
		SELECT `+collectionColumns+`
		FROM ingests i
		LEFT JOIN collection_members cm ON cm.ingest_id=$1
		LEFT JOIN nodes n ON n.id=cm.node_id
		LEFT JOIN content_versions cv ON cv.version_id=n.current_version_id
		LEFT JOIN collection_labels l ON l.ingest_id=i.id
		WHERE i.id=$2 AND NOT (`+(corestore.ProvenanceSQLDialect{Postgres: postgres}).Embedded("i.source_kind")+`)
		GROUP BY i.id, i.source_kind, i.source_desc, i.started_at,
			l.ingest_id, l.label, l.revision, l.updated_at
		HAVING COUNT(cm.node_id)>0 OR l.ingest_id IS NOT NULL`, id, id))
	if err != nil {
		return Collection{}, fmt.Errorf("collection %q: %w", id, err)
	}
	return collection, nil
}

func CollectionsPageSQL(postgres bool) string {
	return `WITH
		eligible AS (
			SELECT i.* FROM ingests i
			WHERE NOT (` + (corestore.ProvenanceSQLDialect{Postgres: postgres}).Embedded("i.source_kind") + `)
			AND EXISTS (SELECT 1 FROM provenance p JOIN nodes n ON n.id=p.node_id
				WHERE p.ingest_id=i.id AND n.kind='file' AND n.trashed_at IS NULL
				AND NOT EXISTS (SELECT 1 FROM provenance later WHERE later.supersedes=p.identity))
		),
		totals AS (SELECT COUNT(*) AS total FROM eligible),
		selected AS (SELECT * FROM eligible ORDER BY started_at DESC, id LIMIT $1 OFFSET $2),
		collection_members AS (` + collectionMembershipSelectSQL(postgres) + ` AND p.ingest_id IN (SELECT id FROM selected))
		SELECT totals.total, COALESCE(i.id, ''), COALESCE(i.source_kind, ''),
			COALESCE(i.source_desc, ''), COALESCE(i.started_at, ''),
			COUNT(cm.node_id), COALESCE(SUM(cv.size), 0), l.label,
			COALESCE(l.revision, 1), COALESCE(l.updated_at, i.started_at, '')
		FROM totals LEFT JOIN selected i ON true
		LEFT JOIN collection_members cm ON cm.ingest_id=i.id
		LEFT JOIN nodes n ON n.id=cm.node_id
		LEFT JOIN content_versions cv ON cv.version_id=n.current_version_id
		LEFT JOIN collection_labels l ON l.ingest_id=i.id
		GROUP BY totals.total, i.id, i.source_kind, i.source_desc, i.started_at,
			l.label, l.revision, l.updated_at
		ORDER BY i.started_at DESC, i.id`
}

// Collections lists current nonempty operational collections and the total
// number of such runs. The limit must be between 1 and 1000.
func (s *Query) Collections(
	ctx context.Context, limit, offset int,
) ([]Collection, int, error) {
	if err := corestore.ValidatePage(limit, offset); err != nil {
		return nil, 0, err
	}
	// Find eligible imports through their indexed provenance, then aggregate only
	// the selected imports. An empty page still returns the total.
	rows, err := s.DB.QueryContext(ctx, CollectionsPageSQL(s.PostgresSchema != ""), limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("listing collections: %w", err)
	}
	defer func() { _ = rows.Close() }()
	collections := make([]Collection, 0)
	var total int
	for rows.Next() {
		var collection Collection
		var label sql.NullString
		if err := rows.Scan(&total, &collection.ID, &collection.SourceKind,
			&collection.SourceDescription, &collection.StartedAt,
			&collection.FileCount, &collection.TotalBytes, &label,
			&collection.LabelRevision, &collection.LabelUpdatedAt); err != nil {
			return nil, 0, fmt.Errorf("scanning collection: %w", err)
		}
		if collection.ID != "" {
			collection.Label = corestore.StringPtr(label)
			collections = append(collections, collection)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("listing collections: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, 0, fmt.Errorf("closing collections: %w", err)
	}
	return collections, total, nil
}

// CollectionByID returns one current operational collection. Retained label
// authority keeps direct access available when current membership is empty.
func (s *Query) CollectionByID(ctx context.Context, id string) (Collection, error) {
	if err := corestore.ValidateUUIDv4(id); err != nil {
		return Collection{}, fmt.Errorf("collection %q: %w", id, corestore.ErrNotFound)
	}
	return CollectionSummaryByID(ctx, s.DB, id, s.PostgresSchema != "")
}

// CollectionMembers returns one current member page and collection summary
// from the same read transaction.
func (s *Query) CollectionMembers(
	ctx context.Context, id string, limit, offset int,
) (CollectionMemberPage, error) {
	if err := corestore.ValidateUUIDv4(id); err != nil {
		return CollectionMemberPage{}, fmt.Errorf("collection %q: %w", id, corestore.ErrNotFound)
	}
	if err := corestore.ValidatePage(limit, offset); err != nil {
		return CollectionMemberPage{}, err
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return CollectionMemberPage{}, fmt.Errorf("starting collection member snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	collection, err := CollectionSummaryByID(ctx, tx, id, s.PostgresSchema != "")
	if err != nil {
		return CollectionMemberPage{}, err
	}
	rows, err := tx.QueryContext(ctx, `WITH `+CollectionMembershipSQL(s.PostgresSchema != "")+`
		SELECT `+corestore.NodeCols+`
		FROM `+corestore.NodeFrom+`
		JOIN collection_members cm ON cm.node_id=n.id
		WHERE cm.ingest_id=$1
		ORDER BY n.name, n.id
		LIMIT $2 OFFSET $3`, id, limit, offset)
	if err != nil {
		return CollectionMemberPage{}, fmt.Errorf("listing collection %q members: %w", id, err)
	}
	defer func() { _ = rows.Close() }()
	nodes := make([]corestore.Node, 0)
	ids := make([]int64, 0)
	for rows.Next() {
		node, scanErr := corestore.ScanNode(rows)
		if scanErr != nil {
			_ = rows.Close()
			return CollectionMemberPage{}, scanErr
		}
		nodes = append(nodes, node)
		ids = append(ids, node.ID)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return CollectionMemberPage{}, fmt.Errorf("listing collection %q members: %w", id, err)
	}
	if err := rows.Close(); err != nil {
		return CollectionMemberPage{}, fmt.Errorf("closing collection %q members: %w", id, err)
	}
	paths, err := s.PathsOf(ctx, tx, ids)
	if err != nil {
		return CollectionMemberPage{}, err
	}
	items := make([]corestore.NodeView, len(nodes))
	for i, node := range nodes {
		items[i] = corestore.NodeView{Node: node, Path: paths[i]}
	}
	if err := tx.Commit(); err != nil {
		return CollectionMemberPage{}, fmt.Errorf("closing collection member snapshot: %w", err)
	}
	return CollectionMemberPage{
		Collection: collection, Items: items, Total: int(collection.FileCount),
	}, nil
}
