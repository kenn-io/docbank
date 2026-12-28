package store

// A file's texts fall into two groups: the sender's supplied text, and its own,
// which are every other text and can each hold only part of the file. A report
// tests one group at a time.

// suppliedTextBuild is true for the build aliased sb when it holds a sender's
// supplied text. Only the supplied-text provider writes this operation ID.
func suppliedTextBuild(postgres bool) string {
	return `sb.provider_operation_id=` + storedStringSQL(postgres, `'supplied-text-'||sb.rendition_request_fingerprint`)
}

// groupMatch limits content operands to matches from the tested group's builds.
func (c queryCompiler) groupMatch() string {
	if c.supplied == nil {
		return ""
	}
	not := ""
	if !*c.supplied {
		not = "NOT "
	}
	return ` AND ` + not + `EXISTS (SELECT 1 FROM rendition_builds sb
		WHERE sb.build_id=a.build_id AND ` + suppliedTextBuild(c.postgres) + `)`
}

// groupFiles keeps the files that a group applies to: those with a supplied
// text, or those with text of their own or no supplied text. Without this, a
// file lacking the group would satisfy NOT for want of any text.
func groupFiles(supplied, postgres bool) compiledQueryFragment {
	join := orderedSQLiteJoin(postgres)
	has := func(not string) string {
		return `EXISTS (SELECT 1 FROM rendition_heads h
			` + join + ` rendition_attachments ra ON ra.attachment_id=h.attachment_id
			` + join + ` rendition_builds sb ON sb.build_id=ra.build_id
			` + join + ` rendition_lexical_generation_builds gb ON gb.build_id=ra.build_id AND gb.generation_id=?
			WHERE h.content_version_id=cv.version_id AND ` + not + suppliedTextBuild(postgres) + `
			AND ` + renditionHasSearchableTextSQL("ra.build_id", postgres) + `)`
	}
	marker := compiledGenerationArgument{}
	if supplied {
		return compiledQueryFragment{sql: has(""), args: []any{marker}}
	}
	return compiledQueryFragment{sql: has("NOT ") + ` OR NOT ` + has(""), args: []any{marker, marker}}
}
