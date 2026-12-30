package querystore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"go.kenn.io/docbank/internal/corestore"
	pgsearch "go.kenn.io/kit/search/postgres"
	"go.kenn.io/kit/search/sqlquery"
)

// LexicalSearchText: PostgreSQL search text replaces NUL only in its derived index projection.
// Original text, portable metadata and evidence hashes keep their exact bytes.
func LexicalSearchText(text string) string { return strings.ReplaceAll(text, "\x00", " ") }

func InsertExtractedTextMetadata(ctx context.Context, tx *sql.Tx, row MetadataExtractedText, postgres bool) error {
	column, value := "", ""
	args := []any{row.BlobHash, corestore.StoredString(postgres, row.Extractor), row.ExtractorVersion,
		row.Status, corestore.StoredOptionalString(postgres, row.Error), row.Attempts,
		corestore.StoredOptionalString(postgres, row.Text), row.ExtractedAt}
	if postgres {
		column, value = ",search_text", ",$9"
		text := ""
		if row.Text != nil {
			text = LexicalSearchText(*row.Text)
		}
		args = append(args, text)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO extracted_text(blob_hash,extractor,extractor_version,
 status,error,attempts,text,extracted_at`+column+`) VALUES($1,$2,$3,$4,$5,$6,$7,$8`+value+`)`, args...)
	return err
}

// Kit rebases anonymous query parameters; standalone expressions use numbered binds.
const anonymousSearchParameters = -1

// PostgreSQL shares the natural-query policy; native constructors own tokenization.
func postgresSearchExpression(query string, offset int) sqlquery.Predicate {
	return postgresTermsExpression(query, offset, "lexical_text")
}

// postgresTermsExpression applies normalize, a SQL function, to each term.
// An empty name keeps the terms as typed.
func postgresTermsExpression(query string, offset int, normalize string) sqlquery.Predicate {
	args := []any{}
	bind := func(value string) string {
		args = append(args, value)
		if offset == anonymousSearchParameters {
			return "?"
		}
		return "$" + strconv.Itoa(offset+len(args))
	}
	natural, quotes, err := analyzeSearch(query)
	if err != nil {
		return sqlquery.Predicate{SQL: "plainto_tsquery('pg_catalog.simple'," + normalize + "(" + bind(query) + "))", Args: args}
	}
	typed := strings.Fields(strings.ReplaceAll(strings.ToLower(quotes), `"`, " "))
	wordless := func(r rune) bool { return unicode.IsPunct(r) || unicode.IsSymbol(r) || unicode.IsSpace(r) }
	groups := []string{}
	for _, word := range natural.Words {
		forms := []string{}
		for _, form := range word.Forms {
			if slices.ContainsFunc(typed, func(text string) bool { return strings.TrimFunc(text, wordless) == form }) {
				forms = append(forms, "to_tsquery('pg_catalog.simple',phraseto_tsquery('pg_catalog.simple',"+normalize+"("+bind(form)+"))::text||':*')")
			} else {
				forms = append(forms, "phraseto_tsquery('pg_catalog.simple',"+normalize+"("+bind(form)+"))")
			}
		}
		groups = append(groups, "("+strings.Join(forms, " || ")+")")
	}
	for _, phrase := range natural.Phrases {
		groups = append(groups, "phraseto_tsquery('pg_catalog.simple',"+normalize+"("+bind(phrase)+"))")
	}
	return sqlquery.Predicate{SQL: strings.Join(groups, " && "), Args: args}
}

func PostgresNameSearch(query string, opts SearchOptions, limit int, filesOnly bool) (sqlquery.Query, error) {
	expression := postgresSearchExpression(query, anonymousSearchParameters)
	predicate := "d.trashed_at IS NULL"
	if filesOnly {
		predicate += " AND d.kind='file' AND d.current_version_id IS NOT NULL"
	}
	names, err := pgsearch.BuildLexical(pgsearch.LexicalRequest{
		Mapping: pgsearch.LexicalMapping{SourceTable: "nodes", SourceKey: "id", Vector: `to_tsvector('pg_catalog.simple',lexical_text(d.name))`},
		TSQuery: expression.SQL, TSQueryArgs: expression.Args, SourcePredicate: sqlquery.Predicate{SQL: predicate}, CandidateLimit: math.MaxInt,
	})
	if err != nil {
		return sqlquery.Query{}, fmt.Errorf("build PostgreSQL filename search: %w", err)
	}
	filter, args := SearchFilterSQL(opts, true, len(names.Args))
	names.Args = append(names.Args, args...)
	statement := `SELECT ` + corestore.NodeCols + ` FROM ` + corestore.NodeFrom + ` JOIN (` + names.SQL + `) names ON names.doc_key=n.id
 WHERE n.trashed_at IS NULL ` + filter + `
 ORDER BY names.score DESC,n.name,n.id LIMIT $` + strconv.Itoa(len(names.Args)+1)
	return sqlquery.Query{SQL: statement, Args: append(names.Args, limit+1)}, nil
}

func PostgresContentSearch(query, generation string, opts SearchOptions) (sqlquery.Query, error) {
	expression := postgresSearchExpression(query, anonymousSearchParameters)
	table, key := "extracted_text", "id"
	relation := `content_versions cv
 JOIN nodes n ON n.id=cv.node_id AND n.current_version_id=cv.version_id
 JOIN text_searchable_versions tsv ON tsv.version_id=cv.version_id`
	binding, column := "cv.blob_hash", "blob_hash"
	condition := "d.status='ok'"
	if generation != "" {
		table, key = "rendition_lexical_index", "row_id"
		relation = `rendition_lexical_generation_builds gb
 JOIN rendition_attachments a ON a.build_id=gb.build_id
 JOIN rendition_heads rh ON rh.content_version_id=a.content_version_id
  AND rh.profile_fingerprint=a.profile_fingerprint AND rh.attachment_id=a.attachment_id
 JOIN content_versions cv ON cv.version_id=a.content_version_id
 JOIN nodes n ON n.id=cv.node_id AND n.current_version_id=cv.version_id`
		binding, column = "gb.build_id", "build_id"
		condition = "TRUE"
	}
	hits, err := pgsearch.BuildLexical(pgsearch.LexicalRequest{
		Mapping: pgsearch.LexicalMapping{SourceTable: table, SourceKey: key, Vector: `d.search_vector`},
		TSQuery: expression.SQL, TSQueryArgs: expression.Args,
		SourcePredicate: sqlquery.Predicate{SQL: condition}, CandidateLimit: math.MaxInt,
	})
	if err != nil {
		return sqlquery.Query{}, fmt.Errorf("build PostgreSQL content search: %w", err)
	}
	// Resolve every output membership before bounding: one immutable build can serve several files.
	outputJoin := `JOIN (` + relation + `) ON ` + binding + `=text_index.` + column
	outputCondition := "text_index.status='ok'"
	if generation != "" {
		outputCondition = "$" + strconv.Itoa(len(hits.Args)+1) + "=gb.generation_id"
		hits.Args = append(hits.Args, generation)
		outputJoin += ` JOIN rendition_lexical_segments ls ON ls.build_id=text_index.build_id AND ls.segment_id=text_index.segment_id
 JOIN rendition_units ru ON ru.build_id=ls.build_id AND ru.unit_id=ls.unit_id
 JOIN rendition_builds rb ON rb.build_id=ls.build_id`
	}
	filter, args := SearchFilterSQL(opts, true, len(hits.Args))
	if len(opts.SelectedBuilds) > 0 {
		if generation == "" {
			return sqlquery.Query{}, errors.New("selected media builds have no lexical generation")
		}
		encoded, err := json.Marshal(opts.SelectedBuilds)
		if err != nil {
			return sqlquery.Query{}, err
		}
		filter += ` AND EXISTS(SELECT 1 FROM json_array_elements($` + strconv.Itoa(len(hits.Args)+len(args)+1) + `::json) selection
   WHERE selection->>'content_version_id'=a.content_version_id AND selection->>'build_id'=a.build_id)`
		args = append(args, string(encoded))
	}
	hits.Args = append(hits.Args, args...)
	evidence := `'' AS build_id,'' AS segment_id,'' AS excerpt,'' AS locator_json,'' AS headings_json,'' AS provider_id`
	order := ",text_index.id"
	if generation != "" {
		evidence = `text_index.build_id,text_index.segment_id,'' AS excerpt,ru.locator_json,ru.heading_path_json,
 coalesce(rb.provider_receipt_json::json->>'provider_id','')`
		order = ",text_index.build_id,text_index.segment_id"
	}
	statement := `SELECT ` + corestore.NodeCols + `,` + evidence + `,text_index.` + key + ` FROM (` + hits.SQL + `) matches
 JOIN ` + table + ` text_index ON text_index.` + key + `=matches.doc_key ` + outputJoin + `
 WHERE ` + outputCondition + ` AND n.trashed_at IS NULL ` + filter + `
 ORDER BY matches.score DESC,n.name,n.id` + order
	return sqlquery.Query{SQL: statement, Args: hits.Args}, nil
}

// PostgresContentExcerpts: Excerpts use exactly the chosen index rows, on the candidate read's snapshot.
func PostgresContentExcerpts(ctx context.Context, q corestore.MetadataQuerier, query, generation string, rowIDs []int64) (_ []string, retErr error) {
	if len(rowIDs) == 0 {
		return nil, nil
	}
	encoded, err := json.Marshal(rowIDs)
	if err != nil {
		return nil, err
	}
	// Headlines read the original text, so mark words as stored: folded or as typed.
	// Only when that marks nothing, add the document's own spellings that fold to a
	// query word, because rereading a file costs much more. Query words take
	// turns under a cap that keeps PostgreSQL's stack safe. Blanks can hold the
	// chr(1) separator. Hyphenated words are left to parts, to mark only one half.
	folded := postgresSearchExpression(query, 0)
	typed := postgresTermsExpression(query, len(folded.Args), "")
	expression := sqlquery.Predicate{
		SQL:  "(" + folded.SQL + ") || (" + typed.SQL + ")",
		Args: slices.Concat(folded.Args, typed.Args),
	}
	table, key := "extracted_text", "id"
	if generation != "" {
		table, key = "rendition_lexical_index", "row_id"
	}
	args := slices.Concat(expression.Args, []any{string(encoded)})
	rows, err := q.QueryContext(ctx, `WITH requested_query AS(SELECT `+expression.SQL+` AS tsq,
 regexp_replace((`+folded.SQL+`)::text,'&|<[^>]*>','|','g')::tsquery AS anyterm,
 'MaxWords=24,MinWords=12,StartSel='||chr(1)||',StopSel='||chr(2) AS options)
 SELECT CASE WHEN plain.headline ~ (chr(1)||'[^'||chr(1)||chr(2)||']*'||chr(2)) THEN plain.headline
 ELSE ts_headline('pg_catalog.simple',translate(i.search_text,chr(1)||chr(2),'  '),coalesce(q.tsq || (
  SELECT string_agg(nullif(plainto_tsquery('pg_catalog.simple',token)::text,''),'|')::tsquery
  FROM (SELECT token FROM (SELECT array_agg(DISTINCT token COLLATE "C") AS tokens FROM ts_parse('pg_catalog.default',i.search_text)
    WHERE octet_length(i.search_text)<>length(i.search_text) AND tokid NOT IN (12,13,15,17) AND octet_length(token)<>length(token)) words, unnest(tokens,string_to_array(lexical_text(array_to_string(tokens,chr(1))),chr(1))) spelled(token,folded)
   , regexp_matches(q.anyterm::text,'''[^'']*''(?::\*)?','g') asked(term) WHERE to_tsvector('pg_catalog.simple',folded) @@ q.anyterm
     AND to_tsvector('pg_catalog.simple',folded) @@ term[1]::tsquery ORDER BY row_number() OVER (PARTITION BY term) LIMIT 1000) matched), q.tsq),
 q.options) END
 FROM json_array_elements_text($`+strconv.Itoa(len(args))+`::json) WITH ORDINALITY picked(id,position)
 JOIN `+table+` i ON i.`+key+`=picked.id::bigint CROSS JOIN requested_query q
 CROSS JOIN LATERAL (SELECT ts_headline('pg_catalog.simple',translate(i.search_text,chr(1)||chr(2),'  '),q.tsq,q.options) AS headline OFFSET 0) plain
 ORDER BY picked.position`, args...)
	if err != nil {
		return nil, fmt.Errorf("reading PostgreSQL content excerpts: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()
	excerpts := make([]string, 0, len(rowIDs))
	for rows.Next() {
		var excerpt string
		if err := rows.Scan(&excerpt); err != nil {
			return nil, fmt.Errorf("scanning PostgreSQL content excerpt: %w", err)
		}
		excerpts = append(excerpts, excerpt)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading PostgreSQL content excerpts: %w", err)
	}
	if len(excerpts) != len(rowIDs) {
		return nil, errors.New("selected lexical index rows disappeared inside the read snapshot")
	}
	return excerpts, nil
}
