package store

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

	"go.kenn.io/kit/search/lexical"
	pgsearch "go.kenn.io/kit/search/postgres"
	"go.kenn.io/kit/search/sqlquery"
)

// PostgreSQL search text replaces NUL only in its derived index projection.
// Original text, portable metadata and evidence hashes keep their exact bytes.
func lexicalSearchText(text string) string { return strings.ReplaceAll(text, "\x00", " ") }

func insertExtractedTextMetadata(ctx context.Context, tx *sql.Tx, row metadataExtractedText, postgres bool) error {
	column, value := "", ""
	args := []any{row.BlobHash, storedString(postgres, row.Extractor), row.ExtractorVersion,
		row.Status, storedOptionalString(postgres, row.Error), row.Attempts,
		storedOptionalString(postgres, row.Text), row.ExtractedAt}
	if postgres {
		column, value = ",search_text", ",$9"
		text := ""
		if row.Text != nil {
			text = lexicalSearchText(*row.Text)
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
	natural, quotes, err := analyzeSearch(query)
	if err != nil {
		quotes = query
	}
	return postgresNaturalExpression(natural, quotes, offset, err != nil)
}

func postgresNaturalExpression(natural lexical.Natural, quotes string, offset int, literal bool) sqlquery.Predicate {
	args := []any{}
	bind := func(value string) string {
		args = append(args, value)
		if offset == anonymousSearchParameters {
			return "?"
		}
		return "$" + strconv.Itoa(offset+len(args))
	}
	if literal {
		return sqlquery.Predicate{SQL: "plainto_tsquery('pg_catalog.simple',lexical_text(" + bind(quotes) + "))", Args: args}
	}
	typed := strings.Fields(strings.ReplaceAll(strings.ToLower(quotes), `"`, " "))
	wordless := func(r rune) bool { return unicode.IsPunct(r) || unicode.IsSymbol(r) || unicode.IsSpace(r) }
	groups := []string{}
	for _, word := range natural.Words {
		forms := []string{}
		for _, form := range word.Forms {
			if slices.ContainsFunc(typed, func(text string) bool { return strings.TrimFunc(text, wordless) == form }) {
				forms = append(forms, "to_tsquery('pg_catalog.simple',phraseto_tsquery('pg_catalog.simple',lexical_text("+bind(form)+"))::text||':*')")
			} else {
				forms = append(forms, "phraseto_tsquery('pg_catalog.simple',lexical_text("+bind(form)+"))")
			}
		}
		groups = append(groups, "("+strings.Join(forms, " || ")+")")
	}
	for _, phrase := range natural.Phrases {
		groups = append(groups, "phraseto_tsquery('pg_catalog.simple',lexical_text("+bind(phrase)+"))")
	}
	return sqlquery.Predicate{SQL: strings.Join(groups, " && "), Args: args}
}

func postgresNameSearch(query string, opts SearchOptions, limit int, filesOnly bool) (sqlquery.Query, error) {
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
	filter, args := searchFilterSQL(opts, true, len(names.Args))
	names.Args = append(names.Args, args...)
	statement := `SELECT ` + nodeCols + ` FROM ` + nodeFrom + ` JOIN (` + names.SQL + `) names ON names.doc_key=n.id
 WHERE n.trashed_at IS NULL ` + filter + `
 ORDER BY names.score DESC,n.name,n.id LIMIT $` + strconv.Itoa(len(names.Args)+1)
	return sqlquery.Query{SQL: statement, Args: append(names.Args, limit+1)}, nil
}

func postgresContentSearch(terms contentTerms, generation string, opts SearchOptions) (sqlquery.Query, error) {
	expression := terms.postgresExpression()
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
	predicate := postgresContentCondition(sqlquery.Predicate{SQL: condition}, "d", terms.words)
	var hits sqlquery.Query
	if expression.SQL == "" {
		where, _ := pgsearch.RebasePlaceholders(predicate.SQL, 0)
		hits = sqlquery.Query{SQL: "SELECT d." + key + " AS doc_key,0.0 AS score FROM " + table + " d WHERE " + where, Args: predicate.Args}
	} else {
		var err error
		hits, err = pgsearch.BuildLexical(pgsearch.LexicalRequest{
			Mapping: pgsearch.LexicalMapping{SourceTable: table, SourceKey: key, Vector: `d.search_vector`},
			TSQuery: expression.SQL, TSQueryArgs: expression.Args,
			SourcePredicate: predicate, CandidateLimit: math.MaxInt,
		})
		if err != nil {
			return sqlquery.Query{}, fmt.Errorf("build PostgreSQL content search: %w", err)
		}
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
	filter, args := searchFilterSQL(opts, true, len(hits.Args))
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
	statement := `SELECT ` + nodeCols + `,` + evidence + `,text_index.` + key + ` FROM (` + hits.SQL + `) matches
 JOIN ` + table + ` text_index ON text_index.` + key + `=matches.doc_key ` + outputJoin + `
 WHERE ` + outputCondition + ` AND n.trashed_at IS NULL ` + filter + `
 ORDER BY matches.score DESC,n.name,n.id` + order
	return sqlquery.Query{SQL: statement, Args: hits.Args}, nil
}

// Excerpts use exactly the chosen index rows, on the candidate read's snapshot.
func postgresContentExcerpts(ctx context.Context, q metadataQuerier, terms contentTerms, generation string, rowIDs []int64) (_ []string, retErr error) {
	if len(rowIDs) == 0 {
		return nil, nil
	}
	encoded, err := json.Marshal(rowIDs)
	if err != nil {
		return nil, err
	}
	table, key := "extracted_text", "id"
	if generation != "" {
		table, key = "rendition_lexical_index", "row_id"
	}
	var excerpt string
	var args []any
	if len(terms.words) > 0 {
		excerpt = `(SELECT substr(txt,greatest(1,pos-128),least(128,pos-1))||chr(1)||substr(txt,pos,384)
 FROM (SELECT txt,strpos(txt,normalize($1::text,NFC)) AS pos FROM (SELECT normalize(i.search_text,NFC) AS txt) normalized) located)`
		args = []any{terms.words[0]}
	} else {
		expression := postgresSearchExpression(terms.query, 0)
		excerpt = `ts_headline('pg_catalog.simple',i.search_text,(` + expression.SQL + `),
 'MaxWords=24,MinWords=12,StartSel='||chr(1)||',StopSel='||chr(2))`
		args = expression.Args
	}
	args = append(args, string(encoded))
	rows, err := q.QueryContext(ctx, `SELECT `+excerpt+`
 FROM json_array_elements_text($`+strconv.Itoa(len(args))+`::json) WITH ORDINALITY picked(id,position)
 JOIN `+table+` i ON i.`+key+`=picked.id::bigint ORDER BY picked.position`, args...)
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
