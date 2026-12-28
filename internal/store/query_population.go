package store

import (
	"fmt"
	"slices"
	"strings"
)

// matchedPopulation renders the exact current node/version membership selected
// by a compiled query. Required shared relations remain explicit on the
// returned fragment and must be bound in the caller's read snapshot.
// A nil profile searches all headed profiles; a nonnil profile binds content
// predicates to that exact profile, including inside negation and saved queries.
// A per-text query matches a version when one of its texts satisfies the whole
// predicate by itself.
func matchedPopulation(
	compiled CompiledQuery, generationID string, profileFingerprint *string,
) (compiledQueryFragment, error) {
	predicate, err := compiled.bind(generationID, profileFingerprint)
	if err != nil {
		return compiledQueryFragment{}, err
	}
	if compiled.perText {
		texts := searchableTextJoin(generationID, compiled.postgres)
		return compiledQueryFragment{
			sql: `SELECT DISTINCT n.id AS node_id,cv.version_id AS content_version_id
				FROM nodes n JOIN content_versions cv ON cv.node_id=n.id ` + texts.sql + ` WHERE ` + predicate.sql,
			args: append(texts.args, predicate.args...), relations: predicate.relations,
		}, nil
	}
	return selectCompiledPopulation(predicate, compiled.Query.Filters.CollapseDuplicates), nil
}

func selectCompiledPopulation(predicate compiledQueryFragment, collapseDuplicates bool) compiledQueryFragment {
	predicate = joinCompiledFragments([]compiledQueryFragment{
		compiledLiveCurrentPredicate(), predicate,
	}, ` AND `)
	matched := `SELECT n.id AS node_id,cv.version_id AS content_version_id,
		cv.blob_hash,n.modified_at
		FROM nodes n JOIN content_versions cv ON cv.node_id=n.id
		WHERE ` + predicate.sql
	if !collapseDuplicates {
		return compiledQueryFragment{
			sql:  `SELECT DISTINCT node_id,content_version_id FROM (` + matched + `) matched_members`,
			args: predicate.args, relations: predicate.relations,
		}
	}
	return compiledQueryFragment{
		sql: `SELECT node_id,content_version_id FROM (
			SELECT node_id,content_version_id,
				ROW_NUMBER() OVER (PARTITION BY blob_hash ORDER BY ` + DuplicateRepresentativeOrder + `) duplicate_rank
			FROM (` + matched + `) matched_members
		) ranked_members WHERE duplicate_rank=1`,
		args: predicate.args, relations: predicate.relations,
	}
}

// searchableTextJoin adds one report_text row for each searchable text of cv
// in the generation, or one empty row when it has none.
func searchableTextJoin(generation any, postgres bool) compiledQueryFragment {
	return compiledQueryFragment{
		sql: `LEFT JOIN rendition_heads report_text ON report_text.content_version_id=cv.version_id
			AND EXISTS (SELECT 1 FROM rendition_attachments ra
				JOIN rendition_lexical_generation_builds gb ON gb.build_id=ra.build_id
				WHERE ra.attachment_id=report_text.attachment_id AND gb.generation_id=?
				AND ` + renditionHasSearchableTextSQL("ra.build_id", postgres) + `)`,
		args: []any{generation},
	}
}

// anyTextPredicate makes a per-text predicate true when any text of cv satisfies
// it, keeping SQL's unknown when none does but one is unknown.
func anyTextPredicate(nested compiledQueryFragment, postgres bool) compiledQueryFragment {
	texts := searchableTextJoin(compiledGenerationArgument{}, postgres)
	nested.sql = `(SELECT CASE MAX(CASE (` + nested.sql + `) WHEN TRUE THEN 2 WHEN FALSE THEN 0 ELSE 1 END)
		WHEN 2 THEN TRUE WHEN 0 THEN FALSE END FROM (SELECT 1 AS one) one_file ` + texts.sql + `)`
	nested.args = append(slices.Clone(nested.args), texts.args...)
	return nested
}

// noEarlierDuplicateCopy tests, for the node n holding content cv, that no
// earlier matched file holds the same content, in DuplicateRepresentativeOrder.
// The predicate is applied to each candidate copy before it counts, so the
// representative comes from the matched subset. A content held by one file
// costs one index lookup, and nothing else is read.
func noEarlierDuplicateCopy(eligible compiledQueryFragment) compiledQueryFragment {
	return compiledQueryFragment{
		sql: `NOT EXISTS (SELECT 1 FROM content_versions other JOIN nodes copy ON copy.id=other.node_id
			WHERE other.blob_hash=cv.blob_hash AND copy.id<>n.id AND copy.current_version_id=other.version_id
			AND ` + duplicateEarlierThan("copy", "n") + `
			AND copy.id IN (SELECT n.id FROM nodes n CROSS JOIN content_versions cv WHERE n.id=copy.id AND ` + eligible.sql + `))`,
		args: eligible.args, relations: eligible.relations,
	}
}

// bindQueryPopulation supplies every shared relation requested by a population
// fragment. Processing coverage has a distinct configured-profile binding;
// generation arguments inside compiled predicates are already bound by
// matchedPopulation.
func bindQueryPopulation(
	population compiledQueryFragment, selection CoverageSelection, generationID string,
) (string, []any, error) {
	return bindQueryPopulationForBackend(population, selection, generationID, false)
}

func bindQueryPopulationForBackend(
	population compiledQueryFragment, selection CoverageSelection, generationID string, postgres bool,
) (string, []any, error) {
	var ctes []string
	args := make([]any, 0, len(population.args)+2)
	if population.relations&(compiledRelationCurrentContent|compiledRelationProcessingCoverage) != 0 {
		ctes = append(ctes, CurrentContentMembershipCTE)
	}
	if population.relations&compiledRelationProcessingCoverage != 0 {
		normalized, err := normalizeCoverageSelection(selection)
		if err != nil {
			return "", nil, err
		}
		if normalized.Configuration != "configured" {
			return "", nil, fmt.Errorf("%w: text coverage requires a configured profile", ErrInvalidCoverageSelection)
		}
		ctes = append(ctes,
			`coverage_members AS (SELECT node_id FROM current_content_members)`,
			processingCoverageCTEForBackend(postgres),
		)
		args = append(args, normalized.ProfileFingerprint, generationID)
	}
	args = append(args, population.args...)
	if len(ctes) == 0 {
		return population.sql, args, nil
	}
	return `WITH ` + strings.Join(ctes, ",") + ` ` + population.sql, args, nil
}
