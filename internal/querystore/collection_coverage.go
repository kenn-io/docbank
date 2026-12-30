package querystore

import (
	"context"
	"errors"
	"fmt"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
)

// CoverageCounts partitions the distinct current collection members.
type CoverageCounts struct{ Complete, Partial, Failed, Unprocessed, None int64 }

// ProcessingCoverage describes the policy and serving snapshot behind its counts.
// Unavailable configurations carry nil Counts, never fabricated zero coverage.
type ProcessingCoverage struct {
	Configuration, ProfileFingerprint, GenerationID string
	Counts                                          *CoverageCounts
}

// CollectionGenerationTx distinguishes an absent head from broken catalog
// authority. Every caller keeps this read and its aggregates in one snapshot.
func CollectionGenerationTx(ctx context.Context, q corestore.MetadataQuerier) (string, error) {
	var exists bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM rendition_lexical_heads WHERE singleton=1)`).Scan(&exists); err != nil {
		return "", err
	}
	if !exists {
		return "", nil
	}
	generation, err := readActiveLexicalGeneration(ctx, q)
	if errors.Is(err, corestore.ErrNotFound) {
		return "", errors.New("collection serving generation has missing catalog authority")
	}
	if err != nil {
		return "", fmt.Errorf("reading collection serving generation: %w", err)
	}
	return generation.ID, nil
}

// processingCoverageCTE consumes coverage_members(node_id) and two bound
// parameters (profile, generation). It emits one processing_coverage row per
// exact live current version. Callers own both membership and the read snapshot.
// Build integrity is validated when staging, publishing, and restoring the catalog.
func processingCoverageCTE() string {
	return photostore.ProcessingCoverageCTEForBackend(false)
}

func addCoverageCount(counts *CoverageCounts, state string, count int64) {
	switch state {
	case "complete":
		counts.Complete += count
	case "partial":
		counts.Partial += count
	case "failed":
		counts.Failed += count
	case "none":
		counts.None += count
	default:
		counts.Unprocessed += count
	}
}
