package corestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/docbank/internal/vaultrecord"
)

const MaxPageSize = 1000

// TaggedNode is one node carrying a tag plus its resolvable live path. Trashed
// nodes have an empty path.
type TaggedNode struct {
	Node Node
	Path string
}

// TagAssignmentChange is the transactionally consistent result of assigning
// or unassigning one tag. Path is populated only while Node is live.
type TagAssignmentChange struct {
	Node    Node
	Path    string
	Tag     vaultrecord.Tag
	Changed bool
}

// NormalizeNewTagName trims names on create and rename only. Older tags
// must remain addressable by their exact stored names.
func NormalizeNewTagName(name string) (string, error) {
	name, err := vaultrecord.NormalizeTagName(name)
	if err != nil {
		return "", err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("%w: empty", vaultrecord.ErrInvalidTag)
	}
	return name, nil
}

func scanTag(row interface{ Scan(args ...any) error }) (vaultrecord.Tag, error) {
	var tag vaultrecord.Tag
	if err := row.Scan(
		&tag.ID, &tag.Name, &tag.Revision, &tag.AssignmentCount,
	); errors.Is(err, sql.ErrNoRows) {
		return vaultrecord.Tag{}, ErrNotFound
	} else if err != nil {
		return vaultrecord.Tag{}, fmt.Errorf("scanning tag: %w", err)
	}
	return tag, nil
}

// TagByID returns one tag by stable identity.
func (s *Core) TagByID(ctx context.Context, id string) (vaultrecord.Tag, error) {
	return TagByIDQuery(ctx, s.DB, id)
}

const TagByIDSQL = `
		SELECT t.id, t.name, t.revision,
		       t.assignment_count
		FROM tags t WHERE t.id = $1`

func TagByIDQuery(ctx context.Context, queryer RowQuerier, id string) (vaultrecord.Tag, error) {
	if err := ValidateUUIDv4(id); err != nil {
		return vaultrecord.Tag{}, fmt.Errorf("tag %q: %w", id, ErrNotFound)
	}
	tag, err := scanTag(queryer.QueryRowContext(ctx, TagByIDSQL, id))
	if err != nil {
		return vaultrecord.Tag{}, fmt.Errorf("tag %q: %w", id, err)
	}
	return tag, nil
}

// TagByName returns the tag whose normalized name exactly matches name.
func (s *Core) TagByName(ctx context.Context, name string) (vaultrecord.Tag, error) {
	return tagByNameQuery(ctx, s.DB, name)
}

func tagByNameQuery(ctx context.Context, queryer RowQuerier, name string) (vaultrecord.Tag, error) {
	name, err := vaultrecord.NormalizeTagName(name)
	if err != nil {
		return vaultrecord.Tag{}, err
	}
	tag, err := scanTag(queryer.QueryRowContext(ctx, `
		SELECT t.id, t.name, t.revision, t.assignment_count
		FROM tags t WHERE t.name = $1`, name))
	if err != nil {
		return vaultrecord.Tag{}, fmt.Errorf("tag %q: %w", name, err)
	}
	return tag, nil
}

// TagResolutionError identifies a missing or invalid configured watch tag.
type TagResolutionError struct {
	Name string
	Err  error
}

func (e *TagResolutionError) Error() string {
	if errors.Is(e.Err, vaultrecord.ErrInvalidTag) {
		return fmt.Sprintf("tag %q is unavailable: %v", e.Name, e.Err)
	}
	return fmt.Sprintf("tag %q is unavailable", e.Name)
}

func (e *TagResolutionError) Unwrap() error { return e.Err }

// ResolveWatchTag resolves a configured watch tag name.
func (s *Core) ResolveWatchTag(ctx context.Context, name string) (vaultrecord.Tag, error) {
	return ResolveWatchTagQuery(ctx, s.DB, name)
}

func ResolveWatchTagQuery(ctx context.Context, queryer RowQuerier, name string) (vaultrecord.Tag, error) {
	tag, err := tagByNameQuery(ctx, queryer, name)
	if errors.Is(err, ErrNotFound) || errors.Is(err, vaultrecord.ErrInvalidTag) {
		return vaultrecord.Tag{}, &TagResolutionError{Name: name, Err: err}
	}
	return tag, err
}

// Tags lists one name-sorted page and the total number of definitions.
func (s *Core) Tags(ctx context.Context, limit, offset int) ([]vaultrecord.Tag, int, error) {
	if err := ValidatePage(limit, offset); err != nil {
		return nil, 0, err
	}
	rows, err := s.DB.QueryContext(ctx, `
		WITH page AS (
		  SELECT id, name, revision, assignment_count FROM tags ORDER BY name, id LIMIT $1 OFFSET $2
		), totals AS (SELECT COUNT(*) AS total FROM tags)
		SELECT totals.total, COALESCE(page.id, ''), COALESCE(page.name, ''),
		       COALESCE(page.revision, 0),
		       COALESCE(page.assignment_count, 0)
		FROM totals LEFT JOIN page ON true ORDER BY page.name, page.id`, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("listing tags: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var (
		tags  []vaultrecord.Tag
		total int
	)
	for rows.Next() {
		var tag vaultrecord.Tag
		if err := rows.Scan(
			&total, &tag.ID, &tag.Name, &tag.Revision, &tag.AssignmentCount,
		); err != nil {
			return nil, 0, fmt.Errorf("listing tags: scanning page: %w", err)
		}
		if tag.ID != "" {
			tags = append(tags, tag)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("listing tags: %w", err)
	}
	return tags, total, nil
}

func (s *Core) RenameTagTx(
	ctx context.Context,
	tx *sql.Tx, current vaultrecord.Tag, name, recordedAt string,
) (vaultrecord.Tag, error) {
	renamed, err := s.RenameTagDefinitionTx(ctx, tx, current, name)
	if err != nil {
		return vaultrecord.Tag{}, err
	}
	if err := s.touchTaggedNodesTx(ctx, tx, current.ID, recordedAt); err != nil {
		return vaultrecord.Tag{}, err
	}
	return renamed, nil
}

func (s *Core) RenameTagDefinitionTx(ctx context.Context, tx *sql.Tx, current vaultrecord.Tag, name string) (vaultrecord.Tag, error) {
	if _, err := tx.ExecContext(ctx,
		`UPDATE tags SET name = $1, revision = revision + 1 WHERE id = $2`, name, current.ID,
	); err != nil {
		if s.IsUniqueViolation(err) {
			return vaultrecord.Tag{}, fmt.Errorf("tag %q: %w", name, ErrExists)
		}
		return vaultrecord.Tag{}, fmt.Errorf("renaming tag %s: %w", current.ID, err)
	}
	renamed := current
	renamed.Name = name
	renamed.Revision++
	return renamed, nil
}

func (s *Core) DeleteTagTx(ctx context.Context, tx *sql.Tx, current vaultrecord.Tag, recordedAt string) (vaultrecord.Tag, error) {
	if err := s.touchTaggedNodesTx(ctx, tx, current.ID, recordedAt); err != nil {
		return vaultrecord.Tag{}, err
	}
	if err := s.DeleteTagDefinitionTx(ctx, tx, current.ID); err != nil {
		return vaultrecord.Tag{}, err
	}
	return current, nil
}

func (s *Core) DeleteTagDefinitionTx(ctx context.Context, tx *sql.Tx, tagID string) error {
	mapping := "json_each(CAST(j.job_json AS TEXT), '$.settings.label_tags')"
	if s.PostgresSchema != "" {
		mapping = "jsonb_array_elements_text(j.query_json::jsonb -> 'tag_ids')"
	}
	var active bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM mailbox_jobs j, `+mapping+` mapping
		WHERE j.state IN ('queued','running') AND mapping.value=$1)`, tagID).Scan(&active); err != nil {
		return fmt.Errorf("checking mailbox jobs for tag %s: %w", tagID, err)
	}
	if active {
		return fmt.Errorf("%w: tag %s is used by a queued or running mailbox job; cancel the job before deleting the tag", ErrMailboxConflict, tagID)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM tags WHERE id = $1`, tagID); err != nil {
		return fmt.Errorf("deleting tag %s: %w", tagID, err)
	}
	return nil
}

func (s *Core) ChangeTagAssignmentTx(
	ctx context.Context,
	tx *sql.Tx,
	tagID string,
	node Node,
	ifRev int64,
	assign bool,
	recordedAt string,
) (TagAssignmentChange, error) {
	tag, err := TagByIDQuery(ctx, tx, tagID)
	if err != nil {
		return TagAssignmentChange{}, err
	}
	if ifRev != UnconditionalRev && node.Revision != ifRev {
		return TagAssignmentChange{}, fmt.Errorf("node %d revision is %d, expected %d: %w",
			node.ID, node.Revision, ifRev, ErrStaleRevision)
	}
	var present int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM node_tags WHERE node_id = $1 AND tag_id = $2`, node.ID, tagID,
	).Scan(&present); err != nil {
		return TagAssignmentChange{}, fmt.Errorf(
			"checking tag %s assignment to node %d: %w", tagID, node.ID, err,
		)
	}
	result := TagAssignmentChange{Node: node, Tag: tag, Changed: (present == 0) == assign}
	if result.Changed {
		if assign {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO node_tags(node_id, tag_id) VALUES($1, $2)`, node.ID, tagID,
			); err != nil {
				return TagAssignmentChange{}, fmt.Errorf(
					"assigning tag %s to node %d: %w", tagID, node.ID, err,
				)
			}
			result.Tag.AssignmentCount++
		} else {
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM node_tags WHERE node_id = $1 AND tag_id = $2`, node.ID, tagID,
			); err != nil {
				return TagAssignmentChange{}, fmt.Errorf(
					"unassigning tag %s from node %d: %w", tagID, node.ID, err,
				)
			}
			result.Tag.AssignmentCount--
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE tags SET revision = revision + 1, assignment_count = assignment_count + $1 WHERE id = $2`,
			result.Tag.AssignmentCount-tag.AssignmentCount, tagID,
		); err != nil {
			return TagAssignmentChange{}, fmt.Errorf(
				"advancing tag %s after assignment change: %w", tagID, err,
			)
		}
		result.Tag.Revision++
		if _, err := tx.ExecContext(ctx,
			`UPDATE nodes SET revision = revision + 1, modified_at = $1 WHERE id = $2`,
			recordedAt, node.ID,
		); err != nil {
			return TagAssignmentChange{}, fmt.Errorf(
				"advancing node %d after tag assignment change: %w", node.ID, err,
			)
		}
		if err := RecordVaultChangesTx(ctx, tx, "tagged", node.ID); err != nil {
			return TagAssignmentChange{}, err
		}
		if err := s.RefreshTagPhotoWorkTx(ctx, tx, `node_id=$1`, node.ID); err != nil {
			return TagAssignmentChange{}, err
		}
		result.Node, err = NodeByIDTx(ctx, tx, node.ID)
		if err != nil {
			return TagAssignmentChange{}, err
		}
	}
	if result.Node.TrashedAt == nil {
		result.Path, err = PathOf(ctx, tx, node.ID)
		if err != nil {
			return TagAssignmentChange{}, err
		}
	}
	return result, nil
}

// NodeTags lists one name-sorted page of tags assigned to a node.
func (s *Core) NodeTags(ctx context.Context, nodeID int64, limit, offset int) ([]vaultrecord.Tag, int, error) {
	if err := ValidatePage(limit, offset); err != nil {
		return nil, 0, err
	}
	rows, err := s.DB.QueryContext(ctx, `
		WITH target AS (SELECT id FROM nodes WHERE id = $1),
		page AS (
		  SELECT t.id, t.name, t.revision, t.assignment_count
		  FROM tags t JOIN node_tags nt ON nt.tag_id = t.id
		  WHERE nt.node_id = $2 ORDER BY t.name, t.id LIMIT $3 OFFSET $4
		), totals AS (SELECT COUNT(*) AS total FROM node_tags WHERE node_id = $5)
		SELECT totals.total, COALESCE(page.id, ''), COALESCE(page.name, ''),
		       COALESCE(page.revision, 0),
		       COALESCE(page.assignment_count, 0)
		FROM target CROSS JOIN totals LEFT JOIN page ON true ORDER BY page.name, page.id`,
		nodeID, nodeID, limit, offset, nodeID)
	if err != nil {
		return nil, 0, fmt.Errorf("listing tags of node %d: %w", nodeID, err)
	}
	defer func() { _ = rows.Close() }()
	var tags []vaultrecord.Tag
	var total int
	found := false
	for rows.Next() {
		found = true
		var tag vaultrecord.Tag
		if err := rows.Scan(
			&total, &tag.ID, &tag.Name, &tag.Revision, &tag.AssignmentCount,
		); err != nil {
			return nil, 0, fmt.Errorf("listing tags of node %d: scanning page: %w", nodeID, err)
		}
		if tag.ID != "" {
			tags = append(tags, tag)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("listing tags of node %d: %w", nodeID, err)
	}
	if !found {
		return nil, 0, fmt.Errorf("node %d: %w", nodeID, ErrNotFound)
	}
	return tags, total, nil
}

// TaggedNodes lists one ID-sorted page of nodes carrying tagID.
func (s *Core) TaggedNodes(ctx context.Context, tagID string, limit, offset int) ([]TaggedNode, int, error) {
	nodes, total, _, err := s.TaggedNodesPage(ctx, tagID, limit, offset, false)
	return nodes, total, err
}

// LiveTaggedNodes lists one ID-sorted page of live nodes carrying tagID. The
// omitted count covers trashed assignments in the same read snapshot.
func (s *Core) LiveTaggedNodes(
	ctx context.Context, tagID string, limit, offset int,
) ([]TaggedNode, int, int, error) {
	return s.TaggedNodesPage(ctx, tagID, limit, offset, true)
}

const TaggedTrashedByTagSQL = `SELECT COUNT(*) FROM node_tags nt CROSS JOIN nodes n
	WHERE nt.tag_id=$1 AND n.id=nt.node_id AND n.trashed_at IS NOT NULL`

const TaggedTrashedByTrashSQL = `SELECT COUNT(*) FROM nodes n CROSS JOIN node_tags nt
	WHERE n.trashed_at IS NOT NULL AND nt.node_id=n.id AND nt.tag_id=$1`

const TagTrashChangedSQL = `SELECT EXISTS(SELECT 1 FROM vault_changes
	WHERE seq > $1 AND seq <= $2 AND kind IN ('trashed','restored'))`

type tagTrashMemo struct {
	revision, assignments, sequence int64
	epoch                           string
	count                           int
}

func (s *Core) TagTrashedCount(ctx context.Context, tx *sql.Tx, tagID string) (int, error) {
	var key tagTrashMemo
	var oldest int64
	err := tx.QueryRowContext(ctx, `SELECT t.revision,t.assignment_count,h.epoch,
		COALESCE((SELECT MAX(seq) FROM vault_changes),0),
		COALESCE((SELECT MIN(seq)-1 FROM vault_changes),0)
		FROM tags t CROSS JOIN vault_change_head h WHERE t.id=$1 AND h.singleton=1`, tagID).
		Scan(&key.revision, &key.assignments, &key.epoch, &key.sequence, &oldest)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("tag %q: %w", tagID, ErrNotFound)
	}
	if err != nil {
		return 0, fmt.Errorf("reading tag count snapshot: %w", err)
	}
	s.TagTrashMemoMu.Lock()
	memo, ok := s.TagTrashMemos[tagID]
	s.TagTrashMemoMu.Unlock()
	reuse := ok && memo.revision == key.revision && memo.assignments == key.assignments && memo.epoch == key.epoch && oldest <= memo.sequence && memo.sequence <= key.sequence
	if reuse && memo.sequence < key.sequence {
		var changed bool
		if err := tx.QueryRowContext(ctx, TagTrashChangedSQL, memo.sequence, key.sequence).Scan(&changed); err != nil {
			return 0, fmt.Errorf("checking tag count changes: %w", err)
		}
		reuse = !changed
	}
	if reuse {
		key.count = memo.count
	} else {
		var trashCount int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM
		(SELECT id FROM nodes WHERE trashed_at IS NOT NULL LIMIT $1) AS trash`, key.assignments+1).Scan(&trashCount); err != nil {
			return 0, fmt.Errorf("probing trashed nodes: %w", err)
		}
		query := TaggedTrashedByTagSQL
		if trashCount <= key.assignments {
			query = TaggedTrashedByTrashSQL
		}
		if err := tx.QueryRowContext(ctx, query, tagID).Scan(&key.count); err != nil {
			return 0, fmt.Errorf("counting trashed tag assignments: %w", err)
		}
	}
	s.TagTrashMemoMu.Lock()
	if s.TagTrashMemos == nil {
		s.TagTrashMemos = make(map[string]tagTrashMemo)
	}
	prior, exists := s.TagTrashMemos[tagID]
	if !exists || prior.epoch != key.epoch || prior.sequence <= key.sequence {
		if !exists && len(s.TagTrashMemos) >= 64 {
			clear(s.TagTrashMemos)
		}
		s.TagTrashMemos[tagID] = key
	}
	s.TagTrashMemoMu.Unlock()
	return key.count, nil
}

func (s *Core) TaggedNodesPage(
	ctx context.Context, tagID string, limit, offset int, liveOnly bool,
) ([]TaggedNode, int, int, error) {
	if err := ValidatePage(limit, offset); err != nil {
		return nil, 0, 0, err
	}
	if err := ValidateUUIDv4(tagID); err != nil {
		return nil, 0, 0, fmt.Errorf("tag %q: %w", tagID, ErrNotFound)
	}
	pageFilter := ""
	if liveOnly {
		pageFilter = " AND n.trashed_at IS NULL"
	}
	// Read the count key and the page from one snapshot.
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, 0, 0, fmt.Errorf("listing nodes for tag %s: %w", tagID, err)
	}
	defer func() { _ = tx.Rollback() }()
	trashed := 0
	if liveOnly {
		if trashed, err = s.TagTrashedCount(ctx, tx, tagID); err != nil {
			return nil, 0, 0, err
		}
	}
	rows, err := tx.QueryContext(ctx, `
		WITH RECURSIVE target AS (SELECT id, assignment_count FROM tags WHERE id = $1),
		page AS (
		  SELECT n.id AS id, n.parent_id AS parent_id, n.name AS name, n.kind AS kind,
		         COALESCE(n.current_version_id, '') AS current_version_id,
		         COALESCE(cv.blob_hash, '') AS blob_hash,
		         COALESCE((SELECT md5 FROM blob_checksums WHERE blob_sha256=cv.blob_hash), '') AS md5,
		         COALESCE(cv.size, 0) AS size, COALESCE(cv.mime_type, '') AS mime_type,
		         n.revision AS revision, n.created_at AS created_at,
		         n.modified_at AS modified_at, n.trashed_at AS trashed_at
		  FROM `+NodeFrom+`
		  WHERE n.id IN (
		    SELECT nt.node_id FROM node_tags nt JOIN nodes n ON n.id=nt.node_id
		    WHERE nt.tag_id=$2`+pageFilter+` ORDER BY nt.node_id LIMIT $3 OFFSET $4
		  )
		), totals AS (
		  SELECT assignment_count AS total, assignment_count - $5 AS live_total FROM target
		),
		ancestry(node_id, id, parent_id, path) AS (
		  SELECT id, id, parent_id, CASE WHEN name = '' THEN '/' ELSE name END
		  FROM page WHERE trashed_at IS NULL
		  UNION ALL
		  SELECT a.node_id, n.id, n.parent_id,
		         CASE WHEN n.name = '' THEN '/' || a.path ELSE n.name || '/' || a.path END
		  FROM nodes n JOIN ancestry a ON n.id = a.parent_id
		  WHERE n.trashed_at IS NULL
		), paths AS (SELECT node_id, path FROM ancestry WHERE parent_id IS NULL)
		SELECT totals.total, totals.live_total, COALESCE(page.id, 0), page.parent_id,
		       COALESCE(page.name, ''), COALESCE(page.kind, ''),
		       COALESCE(page.current_version_id, ''), COALESCE(page.blob_hash, ''),
		       COALESCE(page.md5, ''), COALESCE(page.size, 0), COALESCE(page.mime_type, ''),
		       COALESCE(page.revision, 0), COALESCE(page.created_at, ''),
		       COALESCE(page.modified_at, ''), page.trashed_at,
		       COALESCE(paths.path, '')
		FROM target CROSS JOIN totals LEFT JOIN page ON true
		LEFT JOIN paths ON paths.node_id = page.id ORDER BY page.id`,
		tagID, tagID, limit, offset, trashed)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("listing nodes for tag %s: %w", tagID, err)
	}
	defer func() { _ = rows.Close() }()
	var nodes []TaggedNode
	var assignmentTotal, liveTotal int
	found := false
	for rows.Next() {
		found = true
		var tagged TaggedNode
		if err := rows.Scan(&assignmentTotal, &liveTotal, &tagged.Node.ID, &tagged.Node.ParentID,
			&tagged.Node.Name, &tagged.Node.Kind, &tagged.Node.CurrentVersionID,
			&tagged.Node.BlobHash, &tagged.Node.MD5, &tagged.Node.Size, &tagged.Node.MimeType,
			&tagged.Node.Revision, &tagged.Node.CreatedAt, &tagged.Node.ModifiedAt,
			&tagged.Node.TrashedAt, &tagged.Path); err != nil {
			return nil, 0, 0, fmt.Errorf("listing nodes for tag %s: scanning page: %w", tagID, err)
		}
		if tagged.Node.ID != 0 {
			nodes = append(nodes, tagged)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, 0, fmt.Errorf("listing nodes for tag %s: %w", tagID, err)
	}
	if !found {
		return nil, 0, 0, fmt.Errorf("tag %q: %w", tagID, ErrNotFound)
	}
	if liveOnly {
		return nodes, liveTotal, assignmentTotal - liveTotal, nil
	}
	return nodes, assignmentTotal, 0, nil
}

func CheckTagRevision(tag vaultrecord.Tag, expected int64) error {
	if expected != UnconditionalRev && tag.Revision != expected {
		return fmt.Errorf("tag %s revision is %d, expected %d: %w",
			tag.ID, tag.Revision, expected, ErrStaleRevision)
	}
	return nil
}

func (s *Core) touchTaggedNodesTx(ctx context.Context, tx *sql.Tx, tagID, timestamp string) error {
	ids, err := TagAssignmentNodeIDsTx(ctx, tx, tagID)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE nodes SET revision = revision + 1, modified_at = $1
		WHERE id IN (SELECT node_id FROM node_tags WHERE tag_id = $2)`, timestamp, tagID); err != nil {
		return fmt.Errorf("advancing nodes assigned tag %s: %w", tagID, err)
	}
	if err := RecordVaultChangesTx(ctx, tx, "tagged", ids...); err != nil {
		return err
	}
	return s.RefreshTagPhotoWorkTx(ctx, tx, `node_id IN (SELECT node_id FROM node_tags WHERE tag_id=$1)`, tagID)
}

func ValidatePage(limit, offset int) error {
	if limit < 1 || limit > MaxPageSize {
		return fmt.Errorf("limit must be between 1 and %d", MaxPageSize)
	}
	if offset < 0 {
		return errors.New("offset must not be negative")
	}
	return nil
}
