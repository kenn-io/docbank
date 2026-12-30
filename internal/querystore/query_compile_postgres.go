package querystore

import "go.kenn.io/docbank/internal/photostore"

// Use the lexical indexes' normalizer for literal phrases and prefixes. Form
// prefixes from PostgreSQL's quoted lexemes so user punctuation stays literal.
func postgresLiteralQuery(text string, prefix bool) photostore.CompiledQueryFragment {
	phrase := `phraseto_tsquery('pg_catalog.simple',lexical_text(?))`
	if prefix {
		phrase = `to_tsquery('pg_catalog.simple',NULLIF(CAST(` + phrase + ` AS text),'')||':*')`
	}
	return photostore.CompiledQueryFragment{SQL: phrase, Args: []any{LexicalSearchText(text)}}
}

func (c QueryCompiler) postgresDocumentLexicalPredicate(query photostore.CompiledQueryFragment, includeContent bool) photostore.CompiledQueryFragment {
	name := photostore.CompiledQueryFragment{
		SQL:  `n.id IN (SELECT id FROM nodes WHERE to_tsvector('pg_catalog.simple',lexical_text(name)) @@ (` + query.SQL + `))`,
		Args: query.Args,
	}
	if !includeContent {
		return name
	}
	return photostore.JoinCompiledFragments([]photostore.CompiledQueryFragment{name, c.postgresDocumentContentPredicate(query)}, ` OR `)
}

func (c QueryCompiler) postgresDocumentContentPredicate(query photostore.CompiledQueryFragment) photostore.CompiledQueryFragment {
	generation := photostore.CompiledGenerationArgument{}
	profile := photostore.CompiledProfileArgument{}
	args := append([]any{generation}, query.Args...)
	args = append(args, generation, profile, profile)
	args = append(args, query.Args...)
	args = append(args, generation)
	return photostore.CompiledQueryFragment{
		SQL: `(
			(CAST(? AS text)='' AND cv.blob_hash IN (
				SELECT t.blob_hash FROM extracted_text t WHERE t.status='ok' AND t.search_vector @@ (` + query.SQL + `)
			) AND EXISTS (SELECT 1 FROM text_searchable_versions tsv WHERE tsv.version_id=cv.version_id))
			OR (CAST(? AS text)<>'' AND cv.version_id IN (
				SELECT a.content_version_id FROM rendition_lexical_index li
				JOIN rendition_attachments a ON a.build_id=li.build_id
				JOIN rendition_heads rh
				  ON rh.content_version_id=a.content_version_id
				 AND rh.profile_fingerprint=a.profile_fingerprint
				 AND rh.attachment_id=a.attachment_id
				WHERE (CAST(? AS text) IS NULL OR a.profile_fingerprint=?)` + c.groupMatch() + `
				  AND li.search_vector @@ (` + query.SQL + `)
				  AND EXISTS (
					SELECT 1 FROM rendition_lexical_generation_builds gb
					WHERE gb.generation_id=? AND gb.build_id=li.build_id
				  )
			))
		)`,
		Args: args,
	}
}
