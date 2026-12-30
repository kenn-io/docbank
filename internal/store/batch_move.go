package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
	"path"
	"strings"
)

// MaxBatchMoves bounds one atomic reorganization and its response.
const MaxBatchMoves = 1000

// BatchMoveRequest identifies a live source either by SourcePath or by the
// stable NodeID plus IfRevision, and gives its absolute final destination.
type BatchMoveRequest struct {
	SourcePath      string
	NodeID          int64
	IfRevision      int64
	DestinationPath string
}

// BatchMoveResult is the transactionally captured receipt for one request.
type BatchMoveResult struct {
	Node     corestore.Node
	FromPath string
	Path     string
}

// BatchMove applies the requested reorganization as one metadata transaction.
// Sources resolve against one pre-state. Exact destination coordinates resolve
// against the planned final tree, which is checked before any row changes.
func (s *Store) BatchMove(ctx context.Context, requests []BatchMoveRequest) ([]BatchMoveResult, error) {
	if len(requests) == 0 || len(requests) > MaxBatchMoves {
		return nil, fmt.Errorf("batch move requires 1-%d items: %w", MaxBatchMoves, corestore.ErrInvalidBatchMove)
	}
	var results []BatchMoveResult
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		plan, err := s.planBatchMove(ctx, tx, requests)
		if err != nil {
			return err
		}
		if len(plan.MovedIDs) == 0 {
			results, err = s.batchMoveResults(ctx, tx, plan)
			return err
		}
		active, err := corestore.AuditAuthorityActiveTx(ctx, tx)
		if err != nil {
			return err
		}
		var audited *auditstore.AuditedBatchMoveSnapshot
		if active {
			audited, err = s.PrepareAuditedBatchMove(ctx, tx, &plan)
			if err != nil {
				return err
			}
			plan.RecordedAt = audited.RecordedAt
		}
		if err := s.applyBatchMove(ctx, tx, plan); err != nil {
			return err
		}
		if audited != nil {
			if err := s.PersistAuditedBatchMove(ctx, tx, *audited, plan); err != nil {
				return err
			}
		}
		results, err = s.batchMoveResults(ctx, tx, plan)
		if err != nil || s.PostgresSchema == "" {
			return err
		}
		// Refresh from the completed topology so swaps never project staging names.
		for _, move := range plan.Moves {
			if move.Changed {
				prior := plan.PriorNodes[move.NodeID]
				if err := s.RefreshNodePhotoWorkTx(ctx, tx, results[move.RequestIndex].Node, &prior); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}

func (s *Store) planBatchMove(
	ctx context.Context, tx *sql.Tx, requests []BatchMoveRequest,
) (auditstore.BatchMovePlan, error) {
	root, err := corestore.NodeByIDTx(ctx, tx, s.Root)
	if err != nil {
		return auditstore.BatchMovePlan{}, err
	}
	preState := map[string]corestore.Node{"/": root}
	plan := auditstore.BatchMovePlan{
		PriorPaths: make(map[int64]string, len(requests)),
		FinalPaths: make(map[int64]string, len(requests)), RecordedAt: corestore.CatalogTimestamp(),
	}
	sources := make(map[int64]corestore.Node, len(requests))
	destinations := make(map[string]corestore.Node, len(requests))
	var byID []int64
	for index, request := range requests {
		source, priorPath, err := resolveBatchMoveSource(ctx, tx, request, preState)
		if err != nil {
			return auditstore.BatchMovePlan{}, fmt.Errorf("batch move item %d: %w", index, err)
		}
		if source.ID == s.Root {
			return auditstore.BatchMovePlan{}, fmt.Errorf("batch move item %d: %w", index, corestore.ErrIsRoot)
		}
		if _, ok := sources[source.ID]; ok {
			return auditstore.BatchMovePlan{}, fmt.Errorf(
				"batch move item %d repeats node %d: %w", index, source.ID, corestore.ErrInvalidBatchMove,
			)
		}
		destinationPath, err := canonicalBatchMoveDestination(request.DestinationPath)
		if err != nil {
			return auditstore.BatchMovePlan{}, fmt.Errorf("batch move item %d: %w", index, err)
		}
		// A trailing slash reads as "into this folder", but a plan names each
		// final path, so the folder's name would replace the file's own.
		if !source.IsDir() && strings.HasSuffix(request.DestinationPath, "/") && path.Base(destinationPath) != source.Name {
			return auditstore.BatchMovePlan{}, fmt.Errorf("batch move item %d: destination %q ends with \"/\"; add the file's name: %w",
				index, request.DestinationPath, corestore.ErrInvalidBatchMove)
		}
		sources[source.ID] = source
		plan.PriorPaths[source.ID] = priorPath
		plan.FinalPaths[source.ID] = destinationPath
		if priorPath == "" {
			byID = append(byID, source.ID)
		}
		plan.Moves = append(plan.Moves, auditstore.PlannedBatchMove{
			RequestIndex: index, NodeID: source.ID, OldParentID: *source.ParentID,
			DestinationPath: destinationPath,
		})
	}
	paths, err := s.PathsOf(ctx, tx, byID)
	if err != nil {
		return auditstore.BatchMovePlan{}, err
	}
	for index, id := range byID {
		plan.PriorPaths[id] = paths[index]
	}
	for _, move := range plan.Moves {
		if prior, ok := destinations[move.DestinationPath]; ok {
			return auditstore.BatchMovePlan{}, fmt.Errorf(
				"batch move nodes %d and %d collide at %q: %w",
				prior.ID, move.NodeID, move.DestinationPath, corestore.ErrExists,
			)
		}
		destinations[move.DestinationPath] = sources[move.NodeID]
	}
	finalState := map[string]corestore.Node{"/": root}
	var parentError error
	for index := range plan.Moves {
		move := &plan.Moves[index]
		segments := corestore.SplitPath(move.DestinationPath)
		parentPath := "/" + strings.Join(segments[:len(segments)-1], "/")
		parent, err := resolveBatchMovePath(ctx, tx, parentPath, finalState, destinations, sources)
		if err == nil && parent.Kind != vaultrecord.NodeKindDir {
			err = corestore.ErrNotDir
		}
		if err != nil {
			if !errors.Is(err, corestore.ErrNotFound) && !errors.Is(err, corestore.ErrNotDir) {
				return auditstore.BatchMovePlan{}, err
			}
			if parentError == nil {
				parentError = fmt.Errorf("batch move item %d destination parent %q: %w",
					move.RequestIndex, parentPath, err)
			}
			continue
		}
		move.NewParentID, move.NewName = parent.ID, segments[len(segments)-1]
		move.Changed = move.OldParentID != move.NewParentID || sources[move.NodeID].Name != move.NewName
		if !move.Changed {
			// The source already occupies this coordinate, so it cannot collide.
			continue
		}
		existing, err := corestore.ChildByName(ctx, tx, parent.ID, move.NewName)
		if err != nil && !errors.Is(err, corestore.ErrNotFound) {
			return auditstore.BatchMovePlan{}, err
		}
		if _, moving := sources[existing.ID]; err == nil && !moving {
			return auditstore.BatchMovePlan{}, fmt.Errorf("batch move nodes %d and %d collide at %q: %w",
				existing.ID, move.NodeID, move.DestinationPath, corestore.ErrExists)
		}
	}
	if parentError != nil {
		return auditstore.BatchMovePlan{}, parentError
	}
	changed, moved, parents := map[int64]bool{}, map[int64]bool{}, map[int64]bool{}
	for _, move := range plan.Moves {
		if !move.Changed {
			continue
		}
		changed[move.NodeID], moved[move.NodeID] = true, true
		changed[move.OldParentID], parents[move.OldParentID] = true, true
		changed[move.NewParentID], parents[move.NewParentID] = true, true
	}
	plan.ChangedIDs, plan.MovedIDs, plan.ParentIDs = auditstore.SortedBatchMoveIDs(changed),
		auditstore.SortedBatchMoveIDs(moved), auditstore.SortedBatchMoveIDs(parents)
	plan.PriorNodes = sources
	return plan, nil
}

// resolveBatchMovePath resolves final coordinates through requested destinations
// or live children. Every requested destination has its parent checked separately.
func resolveBatchMovePath(
	ctx context.Context, tx *sql.Tx, path string, memo, destinations map[string]corestore.Node, sources map[int64]corestore.Node,
) (corestore.Node, error) {
	if node, ok := memo[path]; ok {
		return node, nil
	}
	if node, ok := destinations[path]; ok {
		memo[path] = node
		return node, nil
	}
	separator := strings.LastIndex(path, "/")
	parentPath := path[:separator]
	if parentPath == "" {
		parentPath = "/"
	}
	parent, err := resolveBatchMovePath(ctx, tx, parentPath, memo, destinations, sources)
	if err != nil {
		return corestore.Node{}, err
	}
	if parent.Kind != vaultrecord.NodeKindDir {
		return corestore.Node{}, corestore.ErrNotFound
	}
	node, err := corestore.ChildByName(ctx, tx, parent.ID, path[separator+1:])
	if err != nil {
		return corestore.Node{}, err
	}
	if _, moving := sources[node.ID]; moving {
		return corestore.Node{}, corestore.ErrNotFound
	}
	memo[path] = node
	return node, nil
}

func resolveBatchMoveSource(
	ctx context.Context, tx *sql.Tx, request BatchMoveRequest, memo map[string]corestore.Node,
) (corestore.Node, string, error) {
	byPath, byID := request.SourcePath != "", request.NodeID != 0
	if byPath == byID {
		return corestore.Node{}, "", fmt.Errorf("source must use exactly one of path or node ID: %w", corestore.ErrInvalidBatchMove)
	}
	if byPath {
		if !strings.HasPrefix(request.SourcePath, "/") {
			return corestore.Node{}, "", fmt.Errorf("source path must be absolute: %w", corestore.ErrInvalidBatchMove)
		}
		canonical, err := canonicalBatchMovePath(request.SourcePath)
		if err != nil {
			return corestore.Node{}, "", err
		}
		node, err := resolveBatchMovePath(ctx, tx, canonical, memo, nil, nil)
		if err != nil {
			return corestore.Node{}, "", fmt.Errorf("source path %q: %w", request.SourcePath, err)
		}
		if request.IfRevision != 0 {
			return corestore.Node{}, "", fmt.Errorf("path source cannot carry a revision: %w", corestore.ErrInvalidBatchMove)
		}
		return node, canonical, nil
	}
	if request.NodeID < 1 || request.IfRevision < 1 {
		return corestore.Node{}, "", fmt.Errorf("node source requires positive ID and revision: %w", corestore.ErrInvalidBatchMove)
	}
	node, err := corestore.NodeByIDTx(ctx, tx, request.NodeID)
	if err != nil {
		return corestore.Node{}, "", err
	}
	if node.TrashedAt != nil {
		return corestore.Node{}, "", fmt.Errorf("node %d: %w", node.ID, corestore.ErrNotFound)
	}
	if node.Revision != request.IfRevision {
		return corestore.Node{}, "", fmt.Errorf("node %d at revision %d, expected %d: %w",
			node.ID, node.Revision, request.IfRevision, corestore.ErrStaleRevision)
	}
	return node, "", nil
}

func canonicalBatchMoveDestination(destination string) (string, error) {
	if !strings.HasPrefix(destination, "/") {
		return "", fmt.Errorf("destination path must be absolute: %w", corestore.ErrInvalidBatchMove)
	}
	canonical, err := canonicalBatchMovePath(destination)
	if err != nil {
		return "", fmt.Errorf("destination %q: %w", destination, err)
	}
	if canonical == "/" {
		return "", fmt.Errorf("destination %q: %w", destination, corestore.ErrIsRoot)
	}
	return canonical, nil
}

func canonicalBatchMovePath(value string) (string, error) {
	segments := corestore.SplitPath(value)
	for index, segment := range segments {
		normalized, err := vaultrecord.NormalizeName(segment)
		if err != nil {
			return "", err
		}
		segments[index] = normalized
	}
	return "/" + strings.Join(segments, "/"), nil
}

func (s *Store) applyBatchMove(ctx context.Context, tx *sql.Tx, plan auditstore.BatchMovePlan) error {
	for _, id := range plan.MovedIDs {
		// Live names cannot contain a slash, so no final coordinate can
		// conflict with a staging name inside this transaction.
		temporaryName := fmt.Sprintf("/docbank-batch-%d", id)
		if _, err := tx.ExecContext(ctx,
			`UPDATE nodes SET name=$1 WHERE id=$2`, temporaryName, id); err != nil {
			return fmt.Errorf("staging batch move node %d: %w", id, err)
		}
	}
	moved := make(map[int64]bool, len(plan.MovedIDs))
	for _, move := range plan.Moves {
		if !move.Changed {
			continue
		}
		moved[move.NodeID] = true
		if _, err := tx.ExecContext(ctx,
			`UPDATE nodes SET parent_id=$1,name=$2,revision=revision+1,modified_at=$3 WHERE id=$4`,
			move.NewParentID, move.NewName, plan.RecordedAt, move.NodeID); err != nil {
			return fmt.Errorf("applying batch move node %d: %w", move.NodeID, err)
		}
	}
	for _, id := range plan.ParentIDs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if moved[id] {
			continue
		}
		if err := corestore.BumpRevisionTx(ctx, tx, id, plan.RecordedAt); err != nil {
			return err
		}
	}
	return corestore.RecordVaultChangesTx(ctx, tx, "moved", auditstore.SortedBatchMoveIDs(moved)...)
}

func (s *Store) batchMoveResults(
	ctx context.Context, tx *sql.Tx, plan auditstore.BatchMovePlan,
) ([]BatchMoveResult, error) {
	results := make([]BatchMoveResult, len(plan.Moves))
	for _, move := range plan.Moves {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		node, err := corestore.NodeByIDTx(ctx, tx, move.NodeID)
		if err != nil {
			return nil, err
		}
		// The validated plan supplies canonical paths for this same transaction.
		results[move.RequestIndex] = BatchMoveResult{
			Node: node, FromPath: plan.PriorPaths[move.NodeID], Path: plan.FinalPaths[move.NodeID],
		}
	}
	return results, nil
}
