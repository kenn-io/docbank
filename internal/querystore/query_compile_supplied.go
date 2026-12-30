package querystore

import (
	"context"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/query"
)

// A file's texts fall into two groups: the sender's supplied text, and its own,
// which are every other text and can each hold only part of the file. A report
// tests one group at a time.

// SuppliedTextBuild is true for the build aliased sb when it holds a sender's
// supplied text. Only the supplied-text provider writes this operation ID.
func SuppliedTextBuild(postgres bool) string {
	return `sb.provider_operation_id=` + corestore.StoredStringSQL(postgres, `'supplied-text-'||sb.rendition_request_fingerprint`)
}

// groupMatch limits content operands to matches from the tested group's builds.
func (c QueryCompiler) groupMatch() string {
	if c.supplied == nil {
		return ""
	}
	not := ""
	if !*c.supplied {
		not = "NOT "
	}
	return ` AND ` + not + `EXISTS (SELECT 1 FROM rendition_builds sb
		WHERE sb.build_id=a.build_id AND ` + SuppliedTextBuild(c.postgres) + `)`
}

// groupFiles keeps the files that a group applies to: those with a supplied
// text, or those with text of their own or no supplied text. Without this, a
// file lacking the group would satisfy NOT for want of any text.
func groupFiles(supplied, postgres bool) photostore.CompiledQueryFragment {
	join := photostore.OrderedSQLiteJoin(postgres)
	has := func(not string) string {
		return `EXISTS (SELECT 1 FROM rendition_heads h
			` + join + ` rendition_attachments ra ON ra.attachment_id=h.attachment_id
			` + join + ` rendition_builds sb ON sb.build_id=ra.build_id
			` + join + ` rendition_lexical_generation_builds gb ON gb.build_id=ra.build_id AND gb.generation_id=?
			WHERE h.content_version_id=cv.version_id AND ` + not + SuppliedTextBuild(postgres) + `
			AND ` + photostore.RenditionHasSearchableTextSQL("ra.build_id", postgres) + `)`
	}
	marker := photostore.CompiledGenerationArgument{}
	if supplied {
		return photostore.CompiledQueryFragment{SQL: has(""), Args: []any{marker}}
	}
	return photostore.CompiledQueryFragment{SQL: has("NOT ") + ` OR NOT ` + has(""), Args: []any{marker, marker}}
}

// CompileTextGroupQuery compiles a query like CompileQuery. Unless supplied is
// nil, content matches only the sender's supplied text, or only the other texts.
func CompileTextGroupQuery(
	ctx context.Context, value query.Query, resolver query.Resolver, supplied *bool,
) (photostore.CompiledQuery, error) {
	return QueryCompiler{supplied: supplied}.Compile(ctx, value, resolver)
}
