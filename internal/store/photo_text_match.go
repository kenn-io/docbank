package store

import (
	"context"
	"reflect"

	"go.kenn.io/docbank/internal/query"
)

// photoTextMatchCTE names the metadata match that photoTextMatchPopulation builds.
const photoTextMatchCTE = "photo_metadata_match"

// photoTextMatchPopulation selects the matched photos of a plain text search by
// the rows its text indexes return, instead of testing every photo against the
// text predicate. It returns the CTE definition, the statement that lists
// asset_id, file_id, and version_id of each matched photo, or false when the
// query is not a plain text search, which the caller then matches per photo.
//
// The candidates are a superset of the rows the text predicate accepts: each
// index below returns every row its predicate branch could accept. The
// compiled predicate itself then decides, so the match stays the same one.
func photoTextMatchPopulation(
	ctx context.Context, q metadataQuerier, resolved CompiledQuery, value query.Query,
	hidden bool, generation string, coverage CoverageSelection, scopeFrom, scopeWhere string,
) (ctes, statement string, args []any, ok bool, err error) {
	if value.Syntax != "simple" || value.Text == "" || !reflect.DeepEqual(value.Filters, query.Filters{}) {
		return "", "", nil, false, nil
	}
	fts := ftsQuery(value.Text)
	if fts == "" {
		return "", "", nil, false, nil
	}
	// Only the known text predicate qualifies: any other shape has no
	// candidate set to derive.
	expected := joinCompiledFragments([]compiledQueryFragment{(queryCompiler{photoDisplayMetadata: true}).compileLexicalPredicate(fts, true)}, ` AND `)
	if resolved.predicate.sql != expected.sql || !reflect.DeepEqual(resolved.predicate.args, expected.args) || resolved.predicate.relations != 0 {
		return "", "", nil, false, nil
	}
	fast, err := (queryCompiler{photoDisplayMetadata: true, photoMetadataSet: true, photoHidden: hidden, photoMetadataMatch: photoTextMatchCTE}).compile(ctx, value, queryResolver{q: q})
	if err != nil {
		return "", "", nil, false, err
	}
	predicate, err := fast.bind(generation, photoBrowseProfile(coverage))
	if err != nil {
		return "", "", nil, false, err
	}
	// Each branch lists content version rows, the unit the predicate tests, so
	// the sorted union is read in row order. The predicate rechecks all of them,
	// so a looser candidate costs time only.
	candidates := []string{
		// file or folder name
		`SELECT cv.rowid AS r FROM nodes_fts JOIN nodes n ON n.id=nodes_fts.rowid JOIN content_versions cv ON cv.version_id=n.current_version_id WHERE nodes_fts MATCH ?`,
		// retained content
		`SELECT cv.rowid FROM content_fts JOIN content_versions cv ON cv.blob_hash=content_fts.blob_hash WHERE content_fts MATCH ?`,
		// rendition text
		`SELECT cv.rowid FROM rendition_lexical_fts JOIN rendition_attachments ra ON ra.build_id=rendition_lexical_fts.build_id JOIN content_versions cv ON cv.version_id=ra.content_version_id WHERE rendition_lexical_fts MATCH ?`,
		// source metadata
		`SELECT r FROM ` + photoTextMatchCTE,
		// authored text, tags, and suggestions of any file of the same photo
		`SELECT cv.rowid FROM photo_files hit JOIN photo_files sibling ON sibling.asset_id=hit.asset_id JOIN nodes n ON n.id=sibling.node_id JOIN content_versions cv ON cv.version_id=n.current_version_id WHERE hit.node_id IN (` +
			`SELECT rowid FROM photo_authored_fts WHERE photo_authored_fts MATCH ?` +
			` UNION SELECT nt.node_id FROM tag_fts JOIN tags t ON t.id=tag_fts.tag_id JOIN node_tags nt ON nt.tag_id=t.id WHERE tag_fts MATCH ?` +
			` UNION SELECT sv.node_id FROM photo_suggestion_fts JOIN photo_suggestions s ON s.id=photo_suggestion_fts.rowid JOIN content_versions sv ON sv.version_id=s.content_version_id WHERE photo_suggestion_fts MATCH ?)`,
	}
	candidateArgs := []any{fts, fts, fts, fts, fts, fts}
	candidateSQL := candidates[0]
	for _, branch := range candidates[1:] {
		candidateSQL += ` UNION ` + branch
	}
	// The metadata candidates come from the CTE, whose match reads the
	// metadata index once for both the candidates and the predicate.
	ctes = photoTextMatchCTE + ` AS MATERIALIZED (SELECT v.rowid AS r ` + photoMetadataMatchFrom + `)`
	args = []any{"text : (" + fts + ")"}
	statement = `SELECT a.asset_id,a.display_file_id AS file_id,n.current_version_id AS version_id FROM ` + scopeFrom + scopeWhere +
		` AND a.rowid IN (SELECT matched_asset.rowid FROM (` + candidateSQL + `) candidate` +
		` CROSS JOIN content_versions cv ON cv.rowid=candidate.r` +
		` CROSS JOIN nodes n ON n.id=cv.node_id` +
		` CROSS JOIN photo_files member ON member.node_id=n.id` +
		` CROSS JOIN photo_assets matched_asset ON matched_asset.asset_id=member.asset_id` +
		` WHERE ` + predicate.sql + `)`
	// Argument order follows the text: the candidates, then the predicate.
	args = append(args, candidateArgs...)
	args = append(args, predicate.args...)
	return ctes, statement, args, true, nil
}
