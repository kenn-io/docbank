package processingstore

import (
	"context"
	"database/sql"
)

// ProcessingCoverageScope names one bounded exact-version coverage snapshot.
type ProcessingCoverageScope struct {
	ContentVersionIDs            []string
	ProcessingProfileFingerprint string
	Bindings                     []ProcessingCoverageBinding
}

type ProcessingCoverageBinding struct {
	VectorSpaceID string
	BindingID     string
	Required      bool
}

// ProcessingClassCoverage counts mutually exclusive states. A rebuilding cell
// also records whether its previous complete generation is still available.
type ProcessingClassCoverage struct {
	Name                      string
	Required                  bool
	State                     string
	Complete                  int
	Unavailable               int
	Stale                     int
	Ineligible                int
	Rebuilding                int
	PreviousGenerationServing int
	Total                     int
}

// Add combines counts over disjoint source sets and recomputes the state.
func (c ProcessingClassCoverage) Add(other ProcessingClassCoverage) ProcessingClassCoverage {
	c.Complete += other.Complete
	c.Unavailable += other.Unavailable
	c.Stale += other.Stale
	c.Ineligible += other.Ineligible
	c.Rebuilding += other.Rebuilding
	c.PreviousGenerationServing += other.PreviousGenerationServing
	c.Total += other.Total
	c.State = ProcessingCoverageClassState(c)
	return c
}

type ProcessingCoverageSnapshot struct {
	Renditions ProcessingClassCoverage
	Embeddings []ProcessingClassCoverage
}

func ProcessingRenditionAvailableTx(ctx context.Context, tx *sql.Tx, attachmentID string) (bool, error) {
	if attachmentID == "" {
		return false, nil
	}
	attachment, err := LoadRenditionAttachment(ctx, tx, attachmentID)
	if err != nil {
		return false, err
	}
	build, err := LoadRenditionBuild(ctx, tx, attachment.BuildID)
	if err != nil {
		return false, err
	}
	if err := ValidateRenditionArtifactRolesForProfile(attachment.Profile, build); err != nil {
		return false, err
	}
	return true, nil
}

func CountProcessingCoverage(item *ProcessingClassCoverage, complete, rebuilding bool) {
	switch {
	case rebuilding:
		item.Rebuilding++
		if complete {
			item.PreviousGenerationServing++
		}
	case complete:
		item.Complete++
	default:
		item.Unavailable++
	}
}

func ProcessingCoverageClassState(item ProcessingClassCoverage) string {
	switch {
	case item.Stale == item.Total:
		return "stale"
	case item.Rebuilding > 0:
		return "rebuilding"
	case item.Complete == item.Total:
		return "complete"
	case item.Complete > 0:
		return "partial"
	default:
		return "unavailable"
	}
}
