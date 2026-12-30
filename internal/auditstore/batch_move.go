package auditstore

import (
	"context"
	"database/sql"
	"slices"
	"strings"

	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/corestore"
)

type PlannedBatchMove struct {
	RequestIndex    int
	NodeID          int64
	OldParentID     int64
	NewParentID     int64
	NewName         string
	DestinationPath string
	Changed         bool
}

type BatchMovePlan struct {
	PriorNodes map[int64]corestore.Node
	PriorPaths map[int64]string
	FinalPaths map[int64]string
	Moves      []PlannedBatchMove
	ChangedIDs []int64
	MovedIDs   []int64
	ParentIDs  []int64
	RecordedAt string
}

func (s *Audit) addBatchMoveSubtreePaths(ctx context.Context, tx *sql.Tx, plan *BatchMovePlan) error {
	ids := make(map[int64]bool)
	for _, id := range plan.MovedIDs {
		subtree, err := liveSubtreeIDsTx(ctx, tx, id)
		if err != nil {
			return err
		}
		for _, child := range subtree {
			ids[child] = true
		}
	}
	subtreeIDs := SortedBatchMoveIDs(ids)
	paths, err := s.PathsOf(ctx, tx, subtreeIDs)
	if err != nil {
		return err
	}
	destinations := make(map[string]string, len(plan.Moves))
	for _, move := range plan.Moves {
		destinations[plan.PriorPaths[move.NodeID]] = move.DestinationPath
	}
	for index, id := range subtreeIDs {
		priorPath := paths[index]
		for ancestor := priorPath; ancestor != ""; ancestor = ancestor[:strings.LastIndex(ancestor, "/")] {
			if destination, ok := destinations[ancestor]; ok {
				plan.PriorPaths[id] = priorPath
				plan.FinalPaths[id] = destination + strings.TrimPrefix(priorPath, ancestor)
				break
			}
		}
	}
	return nil
}

func SortedBatchMoveIDs(set map[int64]bool) []int64 {
	result := make([]int64, 0, len(set))
	for id := range set {
		result = append(result, id)
	}
	slices.Sort(result)
	return result
}

func batchMoveChangedPathIDs(
	plan BatchMovePlan, members map[uint64]bool,
) ([]int64, error) {
	var result []int64
	for id, priorPath := range plan.PriorPaths {
		auditNodeID, err := audithistory.PositiveAuditNodeID(id)
		if err != nil {
			return nil, err
		}
		if members[auditNodeID] && priorPath != plan.FinalPaths[id] {
			result = append(result, id)
		}
	}
	slices.Sort(result)
	return result, nil
}
