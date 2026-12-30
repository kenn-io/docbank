package photostore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

// IngestDirectoryPlan is an authority-free directory coordinate anchored at
// the deepest live directory identity observed during preparation.
type IngestDirectoryPlan struct {
	AnchorID int64
	Segments []string
}

// IngestDirectoryResolution identifies the directory prefixes resolved by one
// committed ingest mutation.
type IngestDirectoryResolution struct {
	anchorID int64
	segments []string
	nodeIDs  []int64
}

// ResolvedID returns the stable directory identity when the whole plan was
// already resolved.
func (p IngestDirectoryPlan) ResolvedID() (int64, bool) {
	return p.AnchorID, len(p.Segments) == 0
}

// Rebase anchors plan at the deepest directory identity shared with this
// committed resolution and retains any still-unresolved suffix.
func (r IngestDirectoryResolution) Rebase(plan IngestDirectoryPlan) IngestDirectoryPlan {
	if len(plan.Segments) == 0 || plan.AnchorID != r.anchorID {
		return plan
	}
	common := 0
	for common < len(plan.Segments) && common < len(r.segments) &&
		plan.Segments[common] == r.segments[common] {
		common++
	}
	if common == 0 {
		return plan
	}
	return IngestDirectoryPlan{
		AnchorID: r.nodeIDs[common-1],
		Segments: append([]string(nil), plan.Segments[common:]...),
	}
}

func NormalizeIngestDirectorySegments(path string, segments []string) ([]string, error) {
	normalized := make([]string, len(segments))
	for i, segment := range segments {
		name, err := vaultrecord.NormalizeName(segment)
		if err != nil {
			return nil, fmt.Errorf("path %q: %w", path, err)
		}
		normalized[i] = name
	}
	return normalized, nil
}

func ValidateIngestDirectoryPlan(plan IngestDirectoryPlan) error {
	if plan.AnchorID <= 0 {
		return errors.New("ingest directory plan has no anchor")
	}
	for _, segment := range plan.Segments {
		if _, err := vaultrecord.NormalizeName(segment); err != nil {
			return fmt.Errorf("invalid ingest directory plan: %w", err)
		}
	}
	return nil
}

func (s *Photos) EnsureIngestDirectoryTx(
	ctx context.Context, tx *sql.Tx, plan IngestDirectoryPlan,
) (corestore.Node, IngestDirectoryResolution, error) {
	if err := ValidateIngestDirectoryPlan(plan); err != nil {
		return corestore.Node{}, IngestDirectoryResolution{}, err
	}
	leaf, err := corestore.LiveDirTx(ctx, tx, plan.AnchorID)
	if err != nil {
		return corestore.Node{}, IngestDirectoryResolution{}, err
	}
	resolution := IngestDirectoryResolution{
		anchorID: plan.AnchorID,
		segments: append([]string(nil), plan.Segments...),
		nodeIDs:  make([]int64, 0, len(plan.Segments)),
	}
	for _, segment := range plan.Segments {
		next, childErr := corestore.ChildByName(ctx, tx, leaf.ID, segment)
		switch {
		case childErr == nil:
			if !next.IsDir() {
				return corestore.Node{}, IngestDirectoryResolution{}, fmt.Errorf(
					"path segment %q: %w", segment, corestore.ErrNotDir,
				)
			}
		case errors.Is(childErr, corestore.ErrNotFound):
			next, childErr = s.MkdirNodeTx(ctx, tx, leaf.ID, segment)
			if childErr != nil {
				return corestore.Node{}, IngestDirectoryResolution{}, childErr
			}
		default:
			return corestore.Node{}, IngestDirectoryResolution{}, childErr
		}
		leaf = next
		resolution.nodeIDs = append(resolution.nodeIDs, leaf.ID)
	}
	return leaf, resolution, nil
}

type InitialIngestAdmissionError struct{ cause error }

func (e InitialIngestAdmissionError) Error() string { return e.cause.Error() }

func (e InitialIngestAdmissionError) Unwrap() error { return e.cause }

func (s *Photos) EnsureIngestRunForMutationTx(
	ctx context.Context, tx *sql.Tx, run IngestRun,
) (bool, error) {
	inserted, err := s.EnsureIngestRunTx(ctx, tx, run)
	if err == nil || run.InitialLabel == nil {
		return inserted, err
	}
	if s.IsUniqueViolation(err) {
		return false, InitialIngestAdmissionError{cause: fmt.Errorf(
			"collection label %q: %w", *run.InitialLabel, corestore.ErrExists,
		)}
	}
	if errors.Is(err, corestore.ErrAuditMutationUnsupported) {
		return false, InitialIngestAdmissionError{cause: err}
	}
	return false, err
}
