package photostore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/kit/search/sqlquery"
)

// ErrLexicalGenerationStale reports a complete immutable generation that no
// longer covers every rendition head current in the publication transaction.
// Callers may safely stage a fresh generation; no provider egress is needed.
var ErrLexicalGenerationStale = errors.New("lexical generation is stale")

type LexicalManifestRow struct {
	BuildID   string
	SegmentID string
	Text      string
}

func ReadCatalogLexicalManifestRowsTx(
	ctx context.Context, tx corestore.MetadataQuerier, buildID string,
) (_ []LexicalManifestRow, retErr error) {
	query := `
		SELECT s.build_id,s.segment_id,s.text,b.provider_operation_id
		FROM rendition_lexical_segments s
		JOIN rendition_builds b ON b.build_id=s.build_id
		ORDER BY s.build_id,s.segment_order,s.segment_id`
	var (
		rows *sql.Rows
		err  error
	)
	if buildID == "" {
		rows, err = tx.QueryContext(ctx, query)
	} else {
		rows, err = tx.QueryContext(ctx, `
			SELECT s.build_id,s.segment_id,s.text,b.provider_operation_id
			FROM rendition_lexical_segments s
			JOIN rendition_builds b ON b.build_id=s.build_id
			WHERE s.build_id=$1
			ORDER BY s.build_id,s.segment_order,s.segment_id`, buildID)
	}
	if err != nil {
		return nil, fmt.Errorf("reading staged lexical manifest: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("closing staged lexical manifest: %w", err))
		}
	}()

	var result []LexicalManifestRow
	for rows.Next() {
		var (
			row               LexicalManifestRow
			providerOperation string
		)
		if err := rows.Scan(&row.BuildID, &row.SegmentID, &row.Text, &providerOperation); err != nil {
			return nil, fmt.Errorf("reading staged lexical manifest row: %w", err)
		}
		if providerOperation == processingstore.LegacyPlainTextProvider && len(result) > 0 &&
			result[len(result)-1].BuildID == row.BuildID {
			result[len(result)-1].Text += row.Text
			continue
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading staged lexical manifest rows: %w", err)
	}
	return result, nil
}

func ReadLexicalManifestRowsTx(
	ctx context.Context, tx corestore.MetadataQuerier, generationID, buildID string,
) ([]LexicalManifestRow, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if buildID == "" {
		rows, err = tx.QueryContext(ctx, `
			SELECT i.build_id,i.segment_id,i.text
			FROM rendition_lexical_generation_builds gb
			JOIN rendition_lexical_index i ON i.build_id=gb.build_id
			WHERE gb.generation_id=$1`, generationID)
	} else {
		rows, err = tx.QueryContext(ctx, `
			SELECT i.build_id,i.segment_id,i.text
			FROM rendition_lexical_generation_builds gb
			JOIN rendition_lexical_index i ON i.build_id=gb.build_id
			WHERE gb.generation_id=$1 AND gb.build_id=$2`, generationID, buildID)
	}
	if err != nil {
		return nil, fmt.Errorf("reading lexical generation %s manifest: %w", generationID, err)
	}
	return ScanLexicalManifestRows(rows, "lexical generation "+generationID+" manifest")
}

func ScanLexicalManifestRows(
	rows *sql.Rows, description string,
) (_ []LexicalManifestRow, retErr error) {
	defer func() {
		if err := rows.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("closing %s: %w", description, err))
		}
	}()
	var result []LexicalManifestRow
	for rows.Next() {
		var row LexicalManifestRow
		if err := rows.Scan(&row.BuildID, &row.SegmentID, &row.Text); err != nil {
			return nil, fmt.Errorf("reading %s row: %w", description, err)
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading %s rows: %w", description, err)
	}
	return result, nil
}

func LexicalManifestDigest(rows []LexicalManifestRow) string {
	ordered := append([]LexicalManifestRow(nil), rows...)
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].BuildID != ordered[j].BuildID {
			return ordered[i].BuildID < ordered[j].BuildID
		}
		if ordered[i].SegmentID != ordered[j].SegmentID {
			return ordered[i].SegmentID < ordered[j].SegmentID
		}
		return ordered[i].Text < ordered[j].Text
	})
	hash := sha256.New()
	for _, row := range ordered {
		for _, field := range [...]string{row.BuildID, row.SegmentID, row.Text} {
			_, _ = io.WriteString(hash, strconv.Itoa(len(field)))
			_, _ = io.WriteString(hash, ":")
			_, _ = io.WriteString(hash, field)
		}
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func LexicalGenerationBuildIDsTx(
	ctx context.Context, tx corestore.MetadataQuerier, generationID string,
) ([]string, error) {
	return LexicalBuildIDsTx(ctx, tx, `
		SELECT build_id FROM rendition_lexical_generation_builds
		WHERE generation_id=$1 ORDER BY build_id`, []any{generationID})
}

func LexicalBuildIDsTx(
	ctx context.Context, tx corestore.MetadataQuerier, query string, args []any,
) (_ []string, retErr error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("reading lexical generation build membership: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf(
				"closing lexical generation build membership: %w", err))
		}
	}()
	var buildIDs []string
	for rows.Next() {
		var buildID string
		if err := rows.Scan(&buildID); err != nil {
			return nil, fmt.Errorf("scanning lexical generation build membership: %w", err)
		}
		buildIDs = append(buildIDs, buildID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading lexical generation build membership: %w", err)
	}
	return buildIDs, nil
}

func LexicalBuildDigest(buildIDs []string) string {
	ordered := append([]string(nil), buildIDs...)
	sort.Strings(ordered)
	hash := sha256.New()
	for _, buildID := range ordered {
		_, _ = io.WriteString(hash, strconv.Itoa(len(buildID)))
		_, _ = io.WriteString(hash, ":")
		_, _ = io.WriteString(hash, buildID)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func ValidateLexicalGenerationCoversCurrentHeadsTx(
	ctx context.Context, tx corestore.MetadataQuerier, generationID string,
) error {
	buildIDs, err := currentRenditionHeadBuildIDsTx(ctx, tx)
	if err != nil {
		return err
	}
	generationBuildIDs, err := LexicalGenerationBuildIDsTx(ctx, tx, generationID)
	if err != nil {
		return err
	}
	generationBuildSet := StringSet(generationBuildIDs)
	for _, buildID := range buildIDs {
		if _, ok := generationBuildSet[buildID]; !ok {
			return fmt.Errorf("lexical generation %s does not cover published rendition build %s (current rendition head build): %w",
				generationID, buildID, ErrLexicalGenerationStale)
		}
		expected, err := ReadCatalogLexicalManifestRowsTx(ctx, tx, buildID)
		if err != nil {
			return err
		}
		indexed, err := ReadLexicalManifestRowsTx(ctx, tx, generationID, buildID)
		if err != nil {
			return err
		}
		if len(indexed) != len(expected) || LexicalManifestDigest(indexed) != LexicalManifestDigest(expected) {
			return fmt.Errorf("lexical generation %s does not exactly contain current rendition head build %s",
				generationID, buildID)
		}
	}
	return nil
}

func currentRenditionHeadBuildIDsTx(
	ctx context.Context, tx corestore.MetadataQuerier,
) (_ []string, retErr error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT a.build_id
		FROM rendition_heads h
		JOIN rendition_attachments a ON a.attachment_id=h.attachment_id
		ORDER BY a.build_id`)
	if err != nil {
		return nil, fmt.Errorf("reading current rendition head builds: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()
	var buildIDs []string
	for rows.Next() {
		var buildID string
		if err := rows.Scan(&buildID); err != nil {
			return nil, fmt.Errorf("scanning current rendition head build: %w", err)
		}
		buildIDs = append(buildIDs, buildID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading current rendition head builds: %w", err)
	}
	return buildIDs, nil
}

// ContentSearchSource shares FTS eligibility between grouped and streaming reads.
func ContentSearchSource(match, generation string, profile *string, join string) (from, where string, args []any) {
	if generation == "" {
		return `content_fts`, `content_fts MATCH ?`, []any{match}
	}
	from = `rendition_lexical_fts
  ` + join + ` rendition_attachments a ON a.build_id=rendition_lexical_fts.build_id
  ` + join + ` rendition_heads rh ON rh.content_version_id=a.content_version_id AND rh.profile_fingerprint=a.profile_fingerprint AND rh.attachment_id=a.attachment_id`
	where = `rendition_lexical_fts MATCH ? AND EXISTS (SELECT 1 FROM rendition_lexical_generation_builds gb WHERE gb.generation_id=? AND gb.build_id=rendition_lexical_fts.build_id)`
	args = []any{match, generation}
	if profile != nil {
		where += ` AND a.profile_fingerprint=?`
		args = append(args, *profile)
	}
	return from, where, args
}

// ContentSearchMatches shares retained-text ranking and publication bindings with Photos.
func ContentSearchMatches(match, generation string, profile *string) (cte, from, rank string, args []any) {
	source, where, args := ContentSearchSource(match, generation, profile, "JOIN")
	if generation == "" {
		return `matched_blobs AS (SELECT blob_hash,MIN(rank) best_rank FROM ` + source + ` WHERE ` + where + ` GROUP BY blob_hash)`,
			`matched_blobs mb CROSS JOIN content_versions cv ON cv.blob_hash=mb.blob_hash CROSS JOIN nodes n ON n.id=cv.node_id AND n.current_version_id=cv.version_id JOIN text_searchable_versions tsv ON tsv.version_id=cv.version_id`, `mb.best_rank`, args
	}
	return `matched_versions AS (SELECT a.content_version_id version_id,MIN(rendition_lexical_fts.rank) best_rank FROM ` + source + `
  WHERE ` + where + ` GROUP BY a.content_version_id)`,
		`matched_versions mv CROSS JOIN content_versions cv ON cv.version_id=mv.version_id CROSS JOIN nodes n ON n.id=cv.node_id AND n.current_version_id=cv.version_id`, `mv.best_rank`, args
}

// photoAssetTextCandidates ranks every member of the asset that owns matching
// evidence. evidenceJoin joins the index to evidence, a photo_files row, and
// extra narrows the evidence further.
func photoAssetTextCandidates(tier int, index, evidenceJoin, extra string) string {
	return ` UNION ALL SELECT member.node_id,` + strconv.Itoa(tier) + ` tier,-bm25(` + index + `) score FROM ` + index + ` ` + evidenceJoin +
		` JOIN nodes sibling ON sibling.id=evidence.node_id JOIN content_versions sibling_version ON sibling_version.version_id=sibling.current_version_id AND sibling_version.node_id=sibling.id` +
		` JOIN photo_files member ON member.asset_id=evidence.asset_id WHERE evidence.role<>'sidecar' AND sibling.kind='file' AND sibling.trashed_at IS NULL` + extra +
		` AND ` + index + ` MATCH ?`
}

// photoEvidenceCandidates ranks filename, tag-name, authored-text, and suggestion
// matches, which precede technical metadata and retained content evidence.
// The ranking query orders the matches, so these index reads leave them unsorted.
func photoEvidenceCandidates(namesMatch, textMatch string) sqlquery.Query {
	result := sqlquery.Query{SQL: `SELECT rowid node_id,5 tier,-bm25(nodes_fts) score FROM nodes_fts WHERE nodes_fts MATCH ?`, Args: []any{namesMatch}}
	if textMatch == "" {
		return result
	}
	result.SQL += photoAssetTextCandidates(4, "photo_authored_fts", `JOIN photo_files evidence ON evidence.node_id=photo_authored_fts.rowid`, ``) +
		photoAssetTextCandidates(4, "tag_fts", `JOIN tags t ON t.id=tag_fts.tag_id JOIN node_tags nt ON nt.tag_id=t.id JOIN photo_files evidence ON evidence.node_id=nt.node_id`, ``) +
		photoAssetTextCandidates(3, "photo_suggestion_fts", `JOIN photo_suggestions s ON s.id=photo_suggestion_fts.rowid JOIN content_versions sv ON sv.version_id=s.content_version_id JOIN photo_files evidence ON evidence.node_id=sv.node_id`,
			` AND s.content_version_id=sibling.current_version_id AND evidence.file_id=(SELECT display_file_id FROM photo_assets WHERE asset_id=evidence.asset_id)`)
	result.Args = append(result.Args, textMatch, textMatch, textMatch)
	return result
}

// PhotoSearchCandidates adds technical metadata and retained content evidence.
func PhotoSearchCandidates(namesMatch, textMatch, generation string, profile *string) sqlquery.Query {
	result := photoEvidenceCandidates(namesMatch, textMatch)
	if textMatch == "" {
		return result
	}
	result.SQL += ` UNION ALL SELECT n.id node_id,2 tier,matched.score FROM (SELECT generation_id,-bm25(photo_metadata_fts) score FROM photo_metadata_fts WHERE photo_metadata_fts MATCH ?) matched
  JOIN source_metadata_heads h ON h.generation_id=matched.generation_id
  JOIN content_versions cv ON cv.blob_hash=h.source_sha256 JOIN nodes n ON n.id=cv.node_id AND n.current_version_id=cv.version_id`
	result.Args = append(result.Args, "text : ("+textMatch+")")
	cte, from, rank, args := ContentSearchMatches(textMatch, generation, profile)
	result.SQL += ` UNION ALL SELECT node_id,1 tier,score FROM (WITH ` + cte + ` SELECT n.id node_id,-` + rank + ` score FROM ` + from + `)`
	result.Args = append(result.Args, args...)
	return result
}
