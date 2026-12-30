package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
)

// ErrInvalidSupersession marks invalid declarations and graph limits.
var ErrInvalidSupersession = errors.New("invalid supersession")

const maxSupersessionNote = 1024

// Supersession records an owner-declared replacement.
type Supersession struct {
	SuccessorID, PredecessorID int64
	Note, RecordedAt           string
}

// SupersessionChange describes a declaration mutation and the affected node.
type SupersessionChange struct {
	Node    corestore.Node
	Path    string
	Changed bool
}

// NodeValidityView is a live node and its direct, live relationships.
type NodeValidityView struct {
	AsOf                     string
	Node                     corestore.Node
	Path                     string
	Window                   document.EffectiveWindow
	Predecessors, Successors []Supersession
	State                    document.ValidityState
	Undated                  bool
}

func validSupersessionNote(note string) error {
	if len(note) > maxSupersessionNote || corestore.ValidateUTF8Field("supersession note", note) != nil {
		return fmt.Errorf("invalid supersession note: %w", ErrInvalidSupersession)
	}
	return nil
}
func liveFileTx(ctx context.Context, tx *sql.Tx, id int64) (corestore.Node, error) {
	n, err := corestore.NodeByIDTx(ctx, tx, id)
	if err != nil {
		return corestore.Node{}, err
	}
	if n.TrashedAt != nil {
		return corestore.Node{}, fmt.Errorf("node %d: %w", id, corestore.ErrNotFound)
	}
	if n.IsDir() {
		return corestore.Node{}, fmt.Errorf("node %d: %w", id, corestore.ErrNotFile)
	}
	return n, nil
}

// PutSupersession declares or updates a replacement. A nil note preserves the
// existing note, or uses an empty note when creating a new declaration.
func (s *Store) PutSupersession(ctx context.Context, successorID, predecessorID, revision int64, note *string) (SupersessionChange, error) {
	return s.changeSupersession(ctx, successorID, predecessorID, revision, note, true)
}

// DeleteSupersession removes a replacement declaration.
func (s *Store) DeleteSupersession(ctx context.Context, successorID, predecessorID, revision int64) (SupersessionChange, error) {
	return s.changeSupersession(ctx, successorID, predecessorID, revision, nil, false)
}
func (s *Store) changeSupersession(ctx context.Context, successorID, predecessorID, revision int64, note *string, put bool) (SupersessionChange, error) {
	var result SupersessionChange
	err := s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		n, err := corestore.NodeByIDTx(ctx, tx, predecessorID)
		if err != nil {
			return err
		}
		if n.IsDir() {
			return corestore.ErrNotFile
		}
		if put && n.TrashedAt != nil {
			return fmt.Errorf("node %d: %w", predecessorID, corestore.ErrNotFound)
		}
		if revision != corestore.UnconditionalRev && n.Revision != revision {
			return corestore.ErrStaleRevision
		}
		if put {
			if _, err = liveFileTx(ctx, tx, successorID); err != nil {
				return err
			}
		} else {
			successor, e := corestore.NodeByIDTx(ctx, tx, successorID)
			if e != nil {
				return e
			}
			if successor.IsDir() {
				return corestore.ErrNotFile
			}
		}
		var existing string
		err = tx.QueryRowContext(ctx, `SELECT note FROM node_supersessions WHERE successor_node_id=$1 AND predecessor_node_id=$2`, successorID, predecessorID).Scan(&existing)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		present := err == nil
		noteValue := ""
		if note != nil {
			noteValue = *note
		} else if present {
			noteValue = existing
		}
		if put {
			if err := validSupersessionNote(noteValue); err != nil {
				return err
			}
		}
		changed := put && (!present || existing != noteValue) || !put && present
		if changed {
			if put {
				_, err = tx.ExecContext(ctx, `INSERT INTO node_supersessions(successor_node_id,predecessor_node_id,note,recorded_at) VALUES($1,$2,$3,$4) ON CONFLICT(successor_node_id,predecessor_node_id) DO UPDATE SET note=excluded.note,recorded_at=excluded.recorded_at`, successorID, predecessorID, corestore.StoredString(s.PostgresSchema != "", noteValue), corestore.NowRFC3339())
			} else {
				_, err = tx.ExecContext(ctx, `DELETE FROM node_supersessions WHERE successor_node_id=$1 AND predecessor_node_id=$2`, successorID, predecessorID)
			}
			if err != nil {
				return err
			}
		}
		if put && !present {
			if err = validateSupersessionComponent(ctx, tx, predecessorID, nil); err != nil {
				return err
			}
		}
		if changed {
			if err = corestore.BumpRevisionTx(ctx, tx, n.ID, corestore.NowRFC3339()); err != nil {
				return err
			}
			n, err = corestore.NodeByIDTx(ctx, tx, n.ID)
			if err != nil {
				return err
			}
			if err = s.RefreshNodePhotoWorkTx(ctx, tx, n, nil); err != nil {
				return err
			}
		}
		view, err := corestore.NodeViewForNode(ctx, tx, n)
		result = SupersessionChange{Node: view.Node, Path: view.Path, Changed: changed}
		return err
	})
	if err != nil {
		return SupersessionChange{}, err
	}
	return result, nil
}

// PutEffectiveWindow sets a node's inclusive effective dates.
func (s *Store) PutEffectiveWindow(ctx context.Context, id, revision int64, from, to string) (SupersessionChange, error) {
	return s.changeWindow(ctx, id, revision, document.EffectiveWindow{From: from, To: to}, true)
}

// DeleteEffectiveWindow clears a node's effective dates.
func (s *Store) DeleteEffectiveWindow(ctx context.Context, id, revision int64) (SupersessionChange, error) {
	return s.changeWindow(ctx, id, revision, document.EffectiveWindow{}, false)
}
func (s *Store) changeWindow(ctx context.Context, id, revision int64, w document.EffectiveWindow, put bool) (SupersessionChange, error) {
	var result SupersessionChange
	if put && w.From == "" && w.To == "" {
		return result, fmt.Errorf("empty effective window: %w", ErrInvalidSupersession)
	}
	if err := document.ValidateEffectiveWindow(w); err != nil {
		return result, fmt.Errorf("%w: %w", ErrInvalidSupersession, err)
	}
	err := s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		n, err := corestore.NodeByIDTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if n.IsDir() {
			return corestore.ErrNotFile
		}
		if put && n.TrashedAt != nil {
			return fmt.Errorf("node %d: %w", id, corestore.ErrNotFound)
		}
		if revision != corestore.UnconditionalRev && n.Revision != revision {
			return corestore.ErrStaleRevision
		}
		var from, to sql.NullString
		err = tx.QueryRowContext(ctx, `SELECT effective_from,effective_to FROM node_effective_windows WHERE node_id=$1`, id).Scan(&from, &to)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		present := err == nil
		changed := put && (!present || from.String != w.From || to.String != w.To) || !put && present
		if changed {
			if put {
				_, err = tx.ExecContext(ctx, `INSERT INTO node_effective_windows(node_id,effective_from,effective_to) VALUES($1,NULLIF($2,''),NULLIF($3,'')) ON CONFLICT(node_id) DO UPDATE SET effective_from=excluded.effective_from,effective_to=excluded.effective_to`, id, w.From, w.To)
			} else {
				_, err = tx.ExecContext(ctx, `DELETE FROM node_effective_windows WHERE node_id=$1`, id)
			}
			if err != nil {
				return err
			}
			if err = corestore.BumpRevisionTx(ctx, tx, id, corestore.NowRFC3339()); err != nil {
				return err
			}
			n, err = corestore.NodeByIDTx(ctx, tx, id)
			if err != nil {
				return err
			}
			if err = s.RefreshNodePhotoWorkTx(ctx, tx, n, nil); err != nil {
				return err
			}
		}
		view, err := corestore.NodeViewForNode(ctx, tx, n)
		result = SupersessionChange{Node: view.Node, Path: view.Path, Changed: changed}
		return err
	})
	if err != nil {
		return SupersessionChange{}, err
	}
	return result, nil
}

// validateSupersessionComponent walks both directions, including trashed nodes.
func validateSupersessionComponent(ctx context.Context, q corestore.MetadataQuerier, start int64, visited map[int64]bool) error {
	const batchSize = 256
	seen := map[int64]bool{start: true}
	queue := []int64{start}
	edges := map[[2]int64]bool{}
	next := map[int64][]int64{}
	indegree := map[int64]int{}
	outdegree := map[int64]int{}
	for len(queue) > 0 {
		n := min(len(queue), batchSize)
		batch := queue[:n]
		queue = queue[n:]
		placeholders := corestore.NumberedPlaceholders(len(batch), 0)
		query := `SELECT predecessor_node_id,successor_node_id FROM node_supersessions WHERE predecessor_node_id IN (` + placeholders + `) OR successor_node_id IN (` + placeholders + `) ORDER BY predecessor_node_id,successor_node_id`
		err := corestore.QueryRows(ctx, q, query, auditstore.AnyArgs(batch), func(rows *sql.Rows) error {
			var a, b int64
			if err := rows.Scan(&a, &b); err != nil {
				return err
			}
			edge := [2]int64{a, b}
			if edges[edge] {
				return nil
			}
			edges[edge] = true
			outdegree[a]++
			indegree[b]++
			if outdegree[a] > 16 || indegree[b] > 16 {
				return fmt.Errorf("too many direct links: %w", ErrInvalidSupersession)
			}
			next[a] = append(next[a], b)
			for _, id := range []int64{a, b} {
				if !seen[id] {
					seen[id] = true
					queue = append(queue, id)
					if len(seen) > 4096 {
						return fmt.Errorf("too many linked files: %w", ErrInvalidSupersession)
					}
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	for id := range seen {
		if visited != nil {
			visited[id] = true
		}
	}
	queue = queue[:0]
	for n := range seen {
		if indegree[n] == 0 {
			queue = append(queue, n)
		}
	}
	count := 0
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		count++
		for _, v := range next[n] {
			indegree[v]--
			if indegree[v] == 0 {
				queue = append(queue, v)
			}
		}
	}
	if count != len(seen) {
		return fmt.Errorf("supersession cycle: %w", ErrInvalidSupersession)
	}
	return nil
}

// NodeValidity evaluates a live file against its direct live successors.
func (s *Store) NodeValidity(ctx context.Context, id int64, asOf string) (NodeValidityView, error) {
	var v NodeValidityView
	var err error
	asOf, err = document.ResolveValidityDate(asOf)
	if err != nil {
		return v, fmt.Errorf("%w: %w", ErrInvalidSupersession, err)
	}
	err = s.WithReadTx(ctx, func(tx *sql.Tx) error {
		v.AsOf = asOf
		var err error
		v.Node, err = liveFileTx(ctx, tx, id)
		if err != nil {
			return err
		}
		v.Path, err = corestore.PathOf(ctx, tx, id)
		if err != nil {
			return err
		}
		var from, to sql.NullString
		err = tx.QueryRowContext(ctx, `SELECT effective_from,effective_to FROM node_effective_windows WHERE node_id=$1`, id).Scan(&from, &to)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		v.Window = document.EffectiveWindow{From: from.String, To: to.String}
		var starts []document.SuccessorStart
		err = corestore.QueryRows(ctx, tx, `SELECT l.successor_node_id,l.predecessor_node_id,l.note,l.recorded_at,COALESCE(w.effective_from,'') FROM node_supersessions l JOIN nodes n ON n.id=CASE WHEN l.predecessor_node_id=$1 THEN l.successor_node_id ELSE l.predecessor_node_id END LEFT JOIN node_effective_windows w ON w.node_id=l.successor_node_id WHERE (l.predecessor_node_id=$1 OR l.successor_node_id=$1) AND n.kind='file' AND n.trashed_at IS NULL ORDER BY l.successor_node_id,l.predecessor_node_id`, []any{id}, func(rows *sql.Rows) error {
			var link Supersession
			var start string
			if err := rows.Scan(&link.SuccessorID, &link.PredecessorID, &link.Note, &link.RecordedAt, &start); err != nil {
				return err
			}
			if link.PredecessorID == id {
				v.Successors = append(v.Successors, link)
				starts = append(starts, document.SuccessorStart{From: start})
			} else {
				v.Predecessors = append(v.Predecessors, link)
			}
			return nil
		})
		if err != nil {
			return err
		}
		v.State, v.Undated = document.EvaluateValidity(asOf, v.Window, starts)
		return nil
	})
	if err != nil {
		return NodeValidityView{}, err
	}
	return v, nil
}
