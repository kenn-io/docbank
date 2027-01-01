package photostore

import (
	"fmt"
	"go.kenn.io/docbank/internal/processingstore"
	"strings"
)

// MatchedPopulation renders the exact current node/version membership selected
// by a compiled query. Required shared relations remain explicit on the
// returned fragment and must be bound in the caller's read snapshot.
// A nil profile searches all headed profiles; a nonnil profile binds content
// predicates to that exact profile, including inside negation and saved queries.
func MatchedPopulation(
	compiled CompiledQuery, generationID string, profileFingerprint *string,
) (CompiledQueryFragment, error) {
	predicate, err := compiled.BindGeneration(generationID, profileFingerprint)
	if err != nil {
		return CompiledQueryFragment{}, err
	}
	return selectCompiledPopulation(predicate, compiled.Query.Filters.CollapseDuplicates), nil
}

func selectCompiledPopulation(predicate CompiledQueryFragment, collapseDuplicates bool) CompiledQueryFragment {
	predicate = JoinCompiledFragments([]CompiledQueryFragment{
		CompiledLiveCurrentPredicate(), predicate,
	}, ` AND `)
	matched := `SELECT n.id AS node_id,cv.version_id AS content_version_id,
		cv.blob_hash,n.modified_at
		FROM nodes n JOIN content_versions cv ON cv.node_id=n.id
		WHERE ` + predicate.SQL
	if !collapseDuplicates {
		return CompiledQueryFragment{
			SQL:  `SELECT DISTINCT node_id,content_version_id FROM (` + matched + `) matched_members`,
			Args: predicate.Args, Relations: predicate.Relations,
		}
	}
	return CompiledQueryFragment{
		SQL: `SELECT node_id,content_version_id FROM (
			SELECT node_id,content_version_id,
				ROW_NUMBER() OVER (PARTITION BY blob_hash ORDER BY ` + DuplicateRepresentativeOrder + `) duplicate_rank
			FROM (` + matched + `) matched_members
		) ranked_members WHERE duplicate_rank=1`,
		Args: predicate.Args, Relations: predicate.Relations,
	}
}

// noEarlierDuplicateCopy tests, for the node n holding content cv, that no
// earlier matched file holds the same content, in DuplicateRepresentativeOrder.
// The predicate is applied to each candidate copy before it counts, so the
// representative comes from the matched subset. A content held by one file
// costs one index lookup, and nothing else is read.
func noEarlierDuplicateCopy(eligible CompiledQueryFragment) CompiledQueryFragment {
	return CompiledQueryFragment{
		SQL: `NOT EXISTS (SELECT 1 FROM content_versions other JOIN nodes copy ON copy.id=other.node_id
			WHERE other.blob_hash=cv.blob_hash AND copy.id<>n.id AND copy.current_version_id=other.version_id
			AND ` + DuplicateEarlierThan("copy", "n") + `
			AND copy.id IN (SELECT n.id FROM nodes n CROSS JOIN content_versions cv WHERE n.id=copy.id AND ` + eligible.SQL + `))`,
		Args: eligible.Args, Relations: eligible.Relations,
	}
}

// BindQueryPopulation supplies every shared relation requested by a population
// fragment. Processing coverage has a distinct configured-profile binding;
// generation arguments inside compiled predicates are already bound by
// MatchedPopulation.
func BindQueryPopulation(
	population CompiledQueryFragment, selection CoverageSelection, generationID string,
) (string, []any, error) {
	return BindQueryPopulationForBackend(population, selection, generationID, false)
}

func BindQueryPopulationForBackend(
	population CompiledQueryFragment, selection CoverageSelection, generationID string, postgres bool,
) (string, []any, error) {
	var ctes []string
	args := make([]any, 0, len(population.Args)+2)
	if population.Relations&(CompiledRelationCurrentContent|CompiledRelationProcessingCoverage) != 0 {
		ctes = append(ctes, processingstore.CurrentContentMembershipCTE)
	}
	if population.Relations&CompiledRelationProcessingCoverage != 0 {
		normalized, err := NormalizeCoverageSelection(selection)
		if err != nil {
			return "", nil, err
		}
		if normalized.Configuration != "configured" {
			return "", nil, fmt.Errorf("%w: text coverage requires a configured profile", ErrInvalidCoverageSelection)
		}
		ctes = append(ctes,
			`coverage_members AS (SELECT node_id FROM current_content_members)`,
			ProcessingCoverageCTEForBackend(postgres),
		)
		args = append(args, normalized.ProfileFingerprint, generationID)
	}
	args = append(args, population.Args...)
	if len(ctes) == 0 {
		return population.SQL, args, nil
	}
	return `WITH ` + strings.Join(ctes, ",") + ` ` + population.SQL, args, nil
}
