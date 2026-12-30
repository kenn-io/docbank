package querystore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/kit/search/textmatch"
	"golang.org/x/text/unicode/norm"
)

const compiledNameField = "name"

const compiledCameraField = "camera"

const compiledLensField = "lens"

const compiledLocationField = "location"

const compiledSetField = "set"

// CompileQuery resolves references and compiles one bounded query without
// selecting a lexical generation or accessing SQLite.
func CompileQuery(
	ctx context.Context, value query.Query, resolver query.Resolver,
) (photostore.CompiledQuery, error) {
	return QueryCompiler{}.Compile(ctx, value, resolver)
}

// QueryCompiler: Photos use display metadata for every member; document queries use each file's metadata.
type QueryCompiler struct {
	// supplied limits content operands to one group of a file's texts: the
	// sender's supplied text, or its own. Nil searches them all together.
	supplied             *bool
	dateZone             string
	fullDisclosure       bool
	safeDates            bool
	postgres             bool
	PhotoDisplayMetadata bool
	PhotoMetadataSet     bool
	// photoDisplayNode says n is already the asset's display node, so version
	// predicates read its current version without looking the display up.
	photoDisplayNode     bool
	PhotoMetadataDensity func(string) (bool, error)
	captureSeek          bool
	pdfOnly              bool
	photoHidden          bool
	safePeople           bool
	checkPath            func(string) error
	documentExists       func(photostore.CompiledQueryFragment) (bool, error)
	personNames          func(string) ([]string, error)
	eventState           photostore.DocumentEventState
}

func DocumentExistsSQL(predicate photostore.CompiledQueryFragment) string {
	return `SELECT EXISTS (SELECT 1 FROM nodes n WHERE n.kind='file' AND n.trashed_at IS NULL AND ` + predicate.SQL + `)`
}

func (c QueryCompiler) Compile(
	ctx context.Context, value query.Query, resolver query.Resolver,
) (photostore.CompiledQuery, error) {
	c.safePeople, _ = ctx.Value(safeRoleSearchKey{}).(bool)
	c.safeDates, _ = ctx.Value(safeDocumentDateSearchKey{}).(bool)
	if c.safePeople {
		c.safeDates = true
	}
	if r, ok := resolver.(QueryResolver); ok {
		c.postgres = r.Postgres
		c.checkPath = func(path string) error { return r.checkPath(ctx, path) }
		c.documentExists = func(predicate photostore.CompiledQueryFragment) (bool, error) {
			var found bool
			statement := DocumentExistsSQL(predicate)
			err := r.Q.QueryRowContext(ctx, photostore.BindCompiledRead(statement, r.Postgres), predicate.Args...).Scan(&found)
			return found, err
		}
		if !c.PhotoDisplayMetadata {
			state, err := EffectiveDocumentEventState(ctx, r.Q, DocumentEventsDeriverFingerprint)
			if err != nil {
				return photostore.CompiledQuery{}, err
			}
			c.eventState = state
		}
		c.personNames = func(id string) ([]string, error) {
			return r.personMentionNames(ctx, id)
		}
	}
	resolved, err := query.ResolveQuery(ctx, value, resolver)
	if err != nil {
		return photostore.CompiledQuery{}, err
	}
	zone, defaulted := resolveDocumentDateZones(&resolved, QueryDefaultZone(ctx))
	if r, ok := resolver.(QueryResolver); ok && !c.postgres && c.PhotoDisplayMetadata {
		if c.PhotoMetadataSet {
			c.PhotoMetadataDensity = func(value string) (bool, error) {
				return r.PhotoMetadataHeadsFirst(ctx, value)
			}
		}
		// A capture range covering most of the timeline gains nothing from a seek.
		if seek, args := photostore.CaptureSeekTerms(resolved.Query.Filters); seek != "" {
			if c.captureSeek, err = r.photoCaptureNarrow(ctx, seek, args); err != nil {
				return photostore.CompiledQuery{}, err
			}
		}
	}
	predicate, err := c.CompileResolvedQuery(resolved)
	if err != nil {
		return photostore.CompiledQuery{}, err
	}
	if c.supplied != nil {
		predicate = photostore.JoinCompiledFragments([]photostore.CompiledQueryFragment{predicate, groupFiles(*c.supplied, c.postgres)}, ` AND `)
	}
	if c.postgres && c.PhotoDisplayMetadata && (resolved.Query.Sort.Field == "relevance" || len(predicate.Lexical) != 0) {
		return photostore.CompiledQuery{}, fmt.Errorf("%w: lexical photo queries require SQLite", corestore.ErrInvalidPhotoQuery)
	}
	compiled := photostore.CompiledQuery{
		Timezone: zone, TimezoneDefaulted: defaulted,
		Query: resolved.Query, Dependencies: resolved.Dependencies,
		Postgres:    c.postgres,
		PhotoHidden: c.photoHidden,
		Predicate:   predicate,
		TextTerms:   query.PositiveTextTerms(resolved),
		EventState:  c.eventState,
		SafePeople:  c.safePeople,
		SafeDates:   c.safeDates,
		CaptureSeek: c.captureSeek,
	}
	compiled.RoleMatches, err = c.collectRoleMatches(resolved)
	if err != nil {
		return photostore.CompiledQuery{}, err
	}
	if _, err := compiled.BindGeneration("", nil); err != nil {
		return photostore.CompiledQuery{}, err
	}
	return compiled, nil
}

func (c QueryCompiler) CompileResolvedQuery(resolved query.ResolvedQuery) (photostore.CompiledQueryFragment, error) {
	if c.PhotoDisplayMetadata && query.UsesDocumentDate(resolved.Query) {
		return photostore.CompiledQueryFragment{}, photostore.CompileExpressionError(0, len(resolved.Query.Text), "document dates are only supported in Documents")
	}
	c.dateZone = "UTC"
	if resolved.Query.Timezone != nil {
		c.dateZone = *resolved.Query.Timezone
	}
	c.fullDisclosure = !c.safeDates
	if resolved.Query.Sort.Field == "relevance" && !c.PhotoDisplayMetadata {
		return photostore.CompiledQueryFragment{},
			photostore.CompileExpressionError(0, len(resolved.Query.Text), "relevance sort is not supported by bound queries")
	}
	var expression photostore.CompiledQueryFragment
	var err error
	if resolved.Query.Syntax == "simple" {
		expression = c.compileSimpleLexicalPredicate(resolved.Query.Text)
	} else if filter := resolved.Query.Filters.DocumentDate; filter != nil {
		expression, err = c.compileDateScope(resolved.Expression, filter)
	} else {
		expression, err = c.compileResolvedExpression(resolved.Expression, "")
	}
	if err != nil {
		return photostore.CompiledQueryFragment{}, err
	}
	if resolved.Query.Syntax == "simple" && resolved.Query.Filters.DocumentDate != nil {
		f := resolved.Query.Filters.DocumentDate
		part, dateErr := c.compileDatePredicate(dateScope{ranges: [][2]string{{f.From, f.To}}, kinds: f.Kinds, precisionGroups: datePrecisionGroup(f.Precisions)})
		if dateErr != nil {
			return photostore.CompiledQueryFragment{}, dateErr
		}
		expression = photostore.JoinCompiledFragments([]photostore.CompiledQueryFragment{expression, part}, ` AND `)
	}
	filters, err := c.compileQueryFilters(resolved.Query.Filters, 0, len(resolved.Query.Text))
	if err != nil {
		return photostore.CompiledQueryFragment{}, err
	}
	return photostore.JoinCompiledFragments([]photostore.CompiledQueryFragment{expression, filters}, ` AND `), nil
}

func (c QueryCompiler) compileResolvedExpression(expression *query.ResolvedExpression, field string) (photostore.CompiledQueryFragment, error) {
	if expression == nil || expression.Syntax == nil {
		return photostore.CompiledQueryFragment{}, errors.New("resolved query contains an empty expression")
	}
	syntax := expression.Syntax
	switch syntax.Kind {
	case query.ExpressionAll:
		if field != "" || c.pdfOnly {
			return photostore.CompiledQueryFragment{}, photostore.CompileExpressionError(syntax.Start, syntax.End, "field operand cannot be empty")
		}
		return trueCompiledFragment(), nil
	case query.ExpressionField:
		if c.pdfOnly && query.PDFFieldKind(syntax.Field) == "" {
			return photostore.CompiledQueryFragment{}, photostore.CompileExpressionError(syntax.Start, syntax.End, "PDF filters require PDF fact fields")
		}
		if len(expression.Children) != 1 {
			return photostore.CompiledQueryFragment{}, errors.New("resolved field expression has invalid children")
		}
		if syntax.Field == "between" {
			return c.compileBetween(expression)
		}
		if field == "" && query.IsDocumentDateField(syntax.Field) {
			return c.compileDateScope(expression, nil)
		}
		return c.compileResolvedExpression(expression.Children[0], syntax.Field)
	case query.ExpressionAnd, query.ExpressionOr:
		if syntax.Kind == query.ExpressionAnd && field == "" {
			return c.compileDateScope(expression, nil)
		}
		parts, err := c.compileAssociativeChildren(expression, field, syntax.Kind)
		if err != nil {
			return photostore.CompiledQueryFragment{}, err
		}
		operator := ` AND `
		if syntax.Kind == query.ExpressionOr {
			operator = ` OR `
		}
		return photostore.JoinCompiledFragments(parts, operator), nil
	case query.ExpressionNot:
		if len(expression.Children) != 1 {
			return photostore.CompiledQueryFragment{}, errors.New("resolved NOT expression has invalid children")
		}
		child, err := c.compileResolvedExpression(expression.Children[0], field)
		if err != nil {
			return photostore.CompiledQueryFragment{}, err
		}
		return negateCompiledFragment(child), nil
	case query.ExpressionNear:
		return c.compileNearExpression(expression, field)
	case query.ExpressionTerm, query.ExpressionPhrase:
		return c.CompileExpressionLeaf(expression, field)
	default:
		return photostore.CompiledQueryFragment{}, photostore.CompileExpressionError(syntax.Start, syntax.End, "unsupported expression operand")
	}
}

func (c QueryCompiler) compileAssociativeChildren(
	expression *query.ResolvedExpression, field string, kind query.ExpressionKind,
) ([]photostore.CompiledQueryFragment, error) {
	var parts []photostore.CompiledQueryFragment
	for _, child := range expression.Children {
		if child.Syntax.Kind == kind {
			nested, err := c.compileAssociativeChildren(child, field, kind)
			if err != nil {
				return nil, err
			}
			parts = append(parts, nested...)
			continue
		}
		part, err := c.compileResolvedExpression(child, field)
		if err != nil {
			return nil, err
		}
		parts = append(parts, part)
	}
	return parts, nil
}

func (c QueryCompiler) CompileExpressionLeaf(expression *query.ResolvedExpression, field string) (photostore.CompiledQueryFragment, error) {
	syntax := expression.Syntax
	if c.pdfOnly && field == "" {
		return photostore.CompiledQueryFragment{}, photostore.CompileExpressionError(syntax.Start, syntax.End, "PDF filters require PDF fact fields")
	}
	if syntax.Value == "" && field != "flag" && field != "label" {
		return photostore.CompiledQueryFragment{}, photostore.CompileExpressionError(syntax.Start, syntax.End, "field operand cannot be empty")
	}
	if c.PhotoDisplayMetadata && field == "" && syntax.Kind == query.ExpressionTerm && syntax.Value == "pick" && !syntax.Prefix {
		return c.CompileScalarPredicate("flag", "pick", syntax.Start, syntax.End)
	}
	switch {
	case query.PDFFieldKind(field) != "", isPhotoScalarField(field), slices.Contains([]string{"mime", "extension", "media_family", "modified_after", "modified_before", "size_min", "size_max", "text_coverage", "has_duplicates"}, field):
		if syntax.Prefix {
			return photostore.CompiledQueryFragment{}, photostore.CompileExpressionError(syntax.Start, syntax.End, "scalar operands cannot use prefix matching")
		}
		return c.CompileScalarPredicate(field, syntax.Value, syntax.Start, syntax.End)
	case field == "" || field == compiledNameField:
		if c.postgres && !c.PhotoDisplayMetadata {
			return c.postgresDocumentLexicalPredicate(postgresLiteralQuery(syntax.Value, syntax.Prefix), field == ""), nil
		}
		return c.compileLexicalPredicate(quoteFTSOperand(syntax.Value, syntax.Prefix), field == ""), nil
	case field == "id":
		predicate := photostore.CompiledQueryFragment{SQL: "n.id=?", Args: []any{syntax.Value}}
		if strings.Contains(syntax.Value, "-") {
			predicate.SQL = "(n.id=(SELECT node_id FROM content_versions WHERE version_id=?) AND n.current_version_id=?)"
			predicate.Args = append(predicate.Args, syntax.Value)
		}
		if c.documentExists != nil {
			found, err := c.documentExists(predicate)
			if err != nil {
				return photostore.CompiledQueryFragment{}, fmt.Errorf("checking query document: %w", err)
			}
			if !found {
				return photostore.CompiledQueryFragment{}, &query.ExpressionError{Offset: syntax.Start, End: syntax.End, Message: "unknown document reference", Cause: query.ErrUnknownReference}
			}
		}
		return predicate, nil
	case field == "path":
		if syntax.Prefix {
			return photostore.CompiledQueryFragment{}, photostore.CompileExpressionError(syntax.Start, syntax.End, "path operands cannot use prefix matching")
		}
		if err := query.ValidateTextOperand(field, syntax.Value); err != nil {
			return photostore.CompiledQueryFragment{}, photostore.CompileExpressionError(syntax.Start, syntax.End, err.Error())
		}
		return c.compilePath(syntax.Value, syntax.Start, syntax.End)
	case field == "person":
		if expression.Dependency == nil {
			return photostore.CompiledQueryFragment{}, errors.New("resolved person operand lacks a dependency")
		}
		return c.compilePersonPredicate(expression.Dependency.ID), nil
	case query.IsRoleOperand(field):
		if c.PhotoDisplayMetadata {
			return photostore.CompiledQueryFragment{}, photostore.CompileExpressionError(syntax.Start, syntax.End, "Search roles in Documents.")
		}
		if expression.Dependency == nil {
			return photostore.CompiledQueryFragment{}, errors.New("resolved person operand lacks a dependency")
		}
		roles, err := rolesForOperand(field, c.safePeople)
		if err != nil {
			return photostore.CompiledQueryFragment{}, photostore.CompileExpressionError(syntax.Start, syntax.End, err.Error())
		}
		return c.compileRolePredicate(expression.Dependency.ID, roles), nil
	case field == "mentions":
		if c.PhotoDisplayMetadata {
			return photostore.CompiledQueryFragment{}, photostore.CompileExpressionError(syntax.Start, syntax.End, "Search roles in Documents.")
		}
		if expression.Dependency == nil || c.personNames == nil {
			return photostore.CompiledQueryFragment{}, errors.New("resolved mention lacks names")
		}
		names, err := c.personNames(expression.Dependency.ID)
		if err != nil {
			return photostore.CompiledQueryFragment{}, err
		}
		if len(names) == 0 {
			return photostore.CompiledQueryFragment{SQL: `FALSE`}, nil
		}
		if c.postgres {
			phrases := make([]photostore.CompiledQueryFragment, 0, len(names))
			for _, name := range names {
				phrases = append(phrases, postgresLiteralQuery(name, false))
			}
			return c.postgresDocumentContentPredicate(photostore.JoinCompiledFragments(phrases, ` || `)), nil
		}
		parts := make([]string, 0, len(names))
		for _, name := range names {
			parts = append(parts, quoteFTSOperand(name, false))
		}
		return c.compileDocumentContentPredicate(strings.Join(parts, ` OR `)), nil
	case field == "tag":
		if expression.Dependency == nil {
			return photostore.CompiledQueryFragment{}, errors.New("resolved tag operand lacks a dependency")
		}
		return compileTagPredicate(expression.Dependency.ID), nil
	case field == "collection":
		if expression.Dependency == nil {
			return photostore.CompiledQueryFragment{}, errors.New("resolved collection operand lacks a dependency")
		}
		return c.compileCollectionPredicate(expression.Dependency.ID), nil
	case field == "saved":
		if expression.Saved == nil {
			return photostore.CompiledQueryFragment{}, errors.New("resolved saved operand lacks its query")
		}
		return c.compileSavedPredicate(expression)
	default:
		return photostore.CompiledQueryFragment{}, photostore.CompileExpressionError(syntax.Start, syntax.End, "unsupported expression field")
	}
}

func (c QueryCompiler) compileNearExpression(expression *query.ResolvedExpression, field string) (photostore.CompiledQueryFragment, error) {
	syntax := expression.Syntax
	if c.pdfOnly || field != "" && field != compiledNameField {
		return photostore.CompiledQueryFragment{}, photostore.CompileExpressionError(syntax.Start, syntax.End, "NEAR is supported only for text and name operands")
	}
	if len(expression.Children) != 2 {
		return photostore.CompiledQueryFragment{}, errors.New("resolved NEAR expression has invalid children")
	}
	if c.postgres && !c.PhotoDisplayMetadata {
		return photostore.CompiledQueryFragment{}, photostore.CompileExpressionError(syntax.Start, syntax.End, "NEAR queries require SQLite")
	}
	operands := make([]string, 2)
	for index, child := range expression.Children {
		kind := child.Syntax.Kind
		if kind != query.ExpressionTerm && kind != query.ExpressionPhrase || child.Syntax.Value == "" {
			return photostore.CompiledQueryFragment{}, photostore.CompileExpressionError(
				child.Syntax.Start, child.Syntax.End, "NEAR requires two direct term or phrase operands",
			)
		}
		operands[index] = quoteFTSOperand(child.Syntax.Value, child.Syntax.Prefix)
	}
	fts := `NEAR(` + operands[0] + ` ` + operands[1] + `,` + strconv.Itoa(syntax.Distance) + `)`
	return c.compileLexicalPredicate(fts, field == ""), nil
}

func (c QueryCompiler) compileSavedPredicate(expression *query.ResolvedExpression) (photostore.CompiledQueryFragment, error) {
	nested, err := c.CompileResolvedQuery(*expression.Saved)
	if err != nil {
		if expressionErr, ok := errors.AsType[*query.ExpressionError](err); ok {
			return photostore.CompiledQueryFragment{}, &query.ExpressionError{
				Offset: expression.Syntax.Start, End: expression.Syntax.End, Message: expressionErr.Message, Cause: expressionErr.Cause,
			}
		}
		return photostore.CompiledQueryFragment{}, err
	}
	if !expression.Saved.Query.Filters.CollapseDuplicates {
		return nested, nil
	}
	if c.PhotoDisplayMetadata {
		nested = photostore.JoinCompiledFragments([]photostore.CompiledQueryFragment{
			nested, {SQL: photostore.PhotoBrowseEligibleMemberPredicate(c.photoHidden)},
		}, ` AND `)
	}
	if c.supplied != nil {
		// Duplicate copies compare as whole files: a file is in the saved query
		// when either group matches. The tested group must match as well.
		other := c
		other.supplied = new(!*c.supplied)
		rest, err := other.CompileResolvedQuery(*expression.Saved)
		if err != nil {
			return photostore.CompiledQueryFragment{}, err
		}
		either := photostore.JoinCompiledFragments([]photostore.CompiledQueryFragment{
			photostore.JoinCompiledFragments([]photostore.CompiledQueryFragment{nested, groupFiles(*c.supplied, c.postgres)}, ` AND `),
			photostore.JoinCompiledFragments([]photostore.CompiledQueryFragment{rest, groupFiles(*other.supplied, c.postgres)}, ` AND `),
		}, ` OR `)
		return photostore.JoinCompiledFragments([]photostore.CompiledQueryFragment{
			nested, collapsedSavedMembershipForBackend(either, c.postgres),
		}, ` AND `), nil
	}
	return collapsedSavedMembershipForBackend(nested, c.postgres), nil
}

// collapsedSavedMembership keeps SQL three-valued logic across the duplicate
// collapse. Candidates whose membership is not false are ranked in
// representative order: a row is false when a proven member precedes it, true
// when it is a proven member with no unknown predecessor, and NULL otherwise.
// Rows outside the candidates are proven absent.
func collapsedSavedMembershipForBackend(nested photostore.CompiledQueryFragment, postgres bool) photostore.CompiledQueryFragment {
	live := photostore.CompiledLiveCurrentPredicate()
	suffix := ""
	if postgres {
		suffix = "=1"
	}
	return photostore.CompiledQueryFragment{
		SQL: `NULLIF(COALESCE((SELECT membership FROM (
			SELECT node_id,content_version_id,CASE
				WHEN COUNT(CASE WHEN state IS TRUE THEN 1 END) OVER earlier>0 THEN 0
				WHEN state IS TRUE AND COUNT(CASE WHEN state IS NULL THEN 1 END) OVER earlier=0 THEN 1
				ELSE 2 END membership
			FROM (SELECT n.id AS node_id,cv.version_id AS content_version_id,
					cv.blob_hash,n.modified_at,(` + nested.SQL + `) AS state
				FROM nodes n JOIN content_versions cv ON cv.node_id=n.id
				WHERE ` + live.SQL + `) candidates
			WHERE state IS NOT FALSE
			WINDOW earlier AS (PARTITION BY blob_hash ORDER BY ` + photostore.DuplicateRepresentativeOrder + `
				ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING)
		) saved_membership
		WHERE saved_membership.node_id=n.id
		  AND saved_membership.content_version_id=cv.version_id),0),2)` + suffix,
		Args: nested.Args, Relations: nested.Relations, Lexical: nested.Lexical, CollapsedSaved: true,
	}
}

func (c QueryCompiler) CompileScalarPredicate(field, value string, start, end int) (photostore.CompiledQueryFragment, error) {
	if c.postgres && c.PhotoDisplayMetadata && query.PDFFieldKind(field) != "" {
		return photostore.CompiledQueryFragment{}, photostore.CompileExpressionError(start, end, "this filter is unavailable on PostgreSQL")
	}
	if query.PDFFieldKind(field) != "" {
		return c.compilePDFPredicate(field, value, start, end)
	}
	if field == "person" {
		return c.compilePersonPredicate(value), nil
	}
	if isPhotoScalarField(field) {
		part, err := c.compilePhotoScalarPredicate(field, value)
		if err != nil {
			if probeErr, ok := errors.AsType[photoMetadataDensityError](err); ok {
				return photostore.CompiledQueryFragment{}, probeErr.error
			}
			return photostore.CompiledQueryFragment{}, photostore.CompileExpressionError(start, end, err.Error())
		}
		return part, nil
	}
	switch field {
	case "mime", "extension", "media_family":
		if err := query.ValidateTextOperand(field, value); err != nil {
			return photostore.CompiledQueryFragment{}, photostore.CompileExpressionError(start, end, err.Error())
		}
		switch field {
		case "mime":
			return c.compileMIMEPredicate(value), nil
		case "extension":
			return compileExtensionPredicate(value), nil
		default:
			return c.compileMediaFamilyFilter([]string{value}), nil
		}
	case "modified_after", "modified_before":
		key, err := query.TimestampKey(value)
		if err != nil {
			return photostore.CompiledQueryFragment{}, photostore.CompileExpressionError(start, end, err.Error())
		}
		operator := `>=`
		if field == "modified_before" {
			operator = `<`
		}
		return photostore.CompiledQueryFragment{
			SQL: `n.modified_at ` + operator + ` ?`, Args: []any{key},
		}, nil
	case "size_min", "size_max":
		bound, err := query.ParseSizeOperand(value)
		if err != nil {
			return photostore.CompiledQueryFragment{}, photostore.CompileExpressionError(start, end, err.Error())
		}
		return compileSizePredicate(field, bound), nil
	case "text_coverage":
		return compileTextCoveragePredicate(value, start, end)
	case "has_duplicates":
		return compileHasDuplicatesPredicate(value, start, end)
	default:
		return photostore.CompiledQueryFragment{}, photostore.CompileExpressionError(start, end, "unsupported scalar field")
	}
}

func (c QueryCompiler) compileQueryFilters(filters query.Filters, start, end int) (photostore.CompiledQueryFragment, error) {
	var people photostore.CompiledQueryFragment
	if len(filters.People) > 0 {
		if c.PhotoDisplayMetadata {
			return photostore.CompiledQueryFragment{}, photostore.CompileExpressionError(start, end, "Search roles in Documents.")
		}
		for _, entry := range filters.People {
			if c.safePeople && slices.Contains(entry.Roles, "blind_copy") {
				return photostore.CompiledQueryFragment{}, photostore.CompileExpressionError(start, end, "Bcc searches are unavailable here.")
			}
		}
		var err error
		if people, err = c.compileRoleGroup(filters.People); err != nil {
			return photostore.CompiledQueryFragment{}, err
		}
	}
	photo, err := c.compilePhotoFilters(filters, start, end)
	if err != nil {
		return photostore.CompiledQueryFragment{}, err
	}
	paths, err := c.compilePaths(filters.Paths)
	if err != nil {
		return photostore.CompiledQueryFragment{}, err
	}
	excluded, err := c.compilePaths(filters.ExcludePaths)
	if err != nil {
		return photostore.CompiledQueryFragment{}, err
	}
	parts := []photostore.CompiledQueryFragment{photo, people, paths, negateCompiledFragment(excluded),
		compileValuePredicates(filters.CollectionIDs, c.compileCollectionPredicate),
		negateCompiledFragment(compileValuePredicates(filters.ExcludeCollectionIDs, c.compileCollectionPredicate)),
		compileValuePredicates(filters.TagIDs, compileTagPredicate),
		negateCompiledFragment(compileValuePredicates(filters.ExcludeTagIDs, compileTagPredicate)),
	}
	if filters.NoTags {
		parts = append(parts, photostore.CompiledQueryFragment{SQL: `NOT EXISTS (SELECT 1 FROM node_tags nt WHERE nt.node_id=n.id)`})
	}
	parts = append(parts,
		c.compileMediaFamilyFilter(filters.MediaFamilies),
		compileValuePredicates(filters.MIMETypes, c.compileMIMEPredicate),
		compileValuePredicates(filters.Extensions, compileExtensionPredicate),
	)
	for _, bound := range []struct{ field, value string }{
		{"modified_after", filters.ModifiedAfter},
		{"modified_before", filters.ModifiedBefore},
	} {
		if bound.value == "" {
			continue
		}
		part, err := c.CompileScalarPredicate(bound.field, bound.value, start, end)
		if err != nil {
			return photostore.CompiledQueryFragment{}, err
		}
		parts = append(parts, part)
	}
	if filters.SizeMin > 0 {
		parts = append(parts, compileSizePredicate("size_min", filters.SizeMin))
	}
	if filters.SizeMax != nil {
		parts = append(parts, compileSizePredicate("size_max", *filters.SizeMax))
	}
	parts = append(parts, compileValuePredicates(filters.TextCoverage, func(value string) photostore.CompiledQueryFragment {
		predicate, _ := compileTextCoveragePredicate(value, start, end)
		return predicate
	}))
	if filters.HasDuplicates {
		predicate, _ := compileHasDuplicatesPredicate("true", start, end)
		parts = append(parts, predicate)
	}
	return photostore.JoinCompiledFragments(parts, ` AND `), nil
}

func compileSizePredicate(field string, bound int64) photostore.CompiledQueryFragment {
	operator := `>=`
	if field == "size_max" {
		operator = `<=`
	}
	return photostore.CompiledQueryFragment{SQL: `cv.size ` + operator + ` ?`, Args: []any{bound}}
}

func compileTextCoveragePredicate(value string, start, end int) (photostore.CompiledQueryFragment, error) {
	switch value {
	case "complete", "partial", "failed", "unprocessed", "none", "unavailable":
		return photostore.CompiledQueryFragment{
			SQL: `EXISTS (SELECT 1 FROM processing_coverage pc
				WHERE pc.node_id=n.id AND pc.version_id=cv.version_id AND pc.state=?)`,
			Args: []any{value}, Relations: photostore.CompiledRelationProcessingCoverage,
		}, nil
	default:
		return photostore.CompiledQueryFragment{}, photostore.CompileExpressionError(start, end, "invalid text_coverage operand")
	}
}

func compileHasDuplicatesPredicate(value string, start, end int) (photostore.CompiledQueryFragment, error) {
	var negate string
	switch value {
	case "true":
	case "false":
		negate = "NOT "
	default:
		return photostore.CompiledQueryFragment{}, photostore.CompileExpressionError(start, end, "has_duplicates operand must be true or false")
	}
	return photostore.CompiledQueryFragment{
		SQL: negate + `EXISTS (SELECT 1 FROM current_content_members duplicate_member
			WHERE duplicate_member.blob_hash=cv.blob_hash
			  AND duplicate_member.size=cv.size
			  AND duplicate_member.node_id<>n.id)`,
		Relations: photostore.CompiledRelationCurrentContent,
	}, nil
}

func compileValuePredicates(
	values []string, compile func(string) photostore.CompiledQueryFragment,
) photostore.CompiledQueryFragment {
	parts := make([]photostore.CompiledQueryFragment, 0, len(values))
	for _, value := range values {
		parts = append(parts, compile(value))
	}
	return photostore.JoinCompiledFragments(parts, ` OR `)
}

func (c QueryCompiler) compilePath(path string, start, end int) (photostore.CompiledQueryFragment, error) {
	path = norm.NFC.String(path)
	if c.checkPath != nil {
		if err := c.checkPath(path); err != nil {
			if errors.Is(err, query.ErrUnknownReference) {
				return photostore.CompiledQueryFragment{}, &query.ExpressionError{Offset: start, End: end, Message: "unknown path reference: " + path, Cause: err}
			}
			return photostore.CompiledQueryFragment{}, err
		}
	}
	return compilePathPredicate(path), nil
}

func (c QueryCompiler) compilePaths(paths []string) (photostore.CompiledQueryFragment, error) {
	parts := make([]photostore.CompiledQueryFragment, 0, len(paths))
	for _, path := range paths {
		part, err := c.compilePath(path, 0, 0)
		if err != nil {
			return photostore.CompiledQueryFragment{}, err
		}
		parts = append(parts, part)
	}
	return photostore.JoinCompiledFragments(parts, " OR "), nil
}

func compilePathPredicate(path string) photostore.CompiledQueryFragment {
	if path == "/" {
		return trueCompiledFragment()
	}
	return photostore.CompiledQueryFragment{
		SQL: `EXISTS (
			WITH RECURSIVE query_ancestry(id,parent_id,path) AS (
				SELECT n.id,n.parent_id,n.name
				UNION ALL
				SELECT parent.id,parent.parent_id,
					CASE WHEN parent.parent_id IS NULL THEN '/' || child.path
					ELSE parent.name || '/' || child.path END
				FROM nodes parent JOIN query_ancestry child ON parent.id=child.parent_id
				WHERE parent.trashed_at IS NULL
			)
			SELECT 1 FROM query_ancestry
			WHERE parent_id IS NULL
			  AND (path=? OR substr(path,1,length(CAST(? AS TEXT))+1)=? || '/')
		)`,
		Args: []any{path, path, path},
	}
}

func compileTagPredicate(id string) photostore.CompiledQueryFragment {
	return photostore.CompiledQueryFragment{
		SQL:  `EXISTS (SELECT 1 FROM node_tags nt WHERE nt.node_id=n.id AND nt.tag_id=?)`,
		Args: []any{id},
	}
}

func (c QueryCompiler) compileCollectionPredicate(id string) photostore.CompiledQueryFragment {
	return photostore.CompiledQueryFragment{
		SQL: `EXISTS (WITH ` + CollectionMembershipSQL(c.postgres) + `
			SELECT 1 FROM collection_members cm WHERE cm.node_id=n.id AND cm.ingest_id=?)`,
		Args: []any{id},
	}
}

func (c QueryCompiler) compileMIMEPredicate(value string) photostore.CompiledQueryFragment {
	return photostore.CompiledQueryFragment{SQL: processingstore.MimeBaseSQL(c.postgres, "cv.mime_type") + "=?", Args: []any{value}}
}

func compileExtensionPredicate(value string) photostore.CompiledQueryFragment {
	escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(value)
	// Require a basename before the extension dot: .pdf has no extension.
	return photostore.CompiledQueryFragment{
		SQL: `lower(n.name) LIKE ? ESCAPE '\'`, Args: []any{`_%.` + escaped},
	}
}

var queryExtensionFamiliesJSON = corestore.MustCatalogJSON(query.ExtensionMediaFamilies())

func (c QueryCompiler) compileMediaFamilyFilter(values []string) photostore.CompiledQueryFragment {
	if len(values) == 0 {
		return photostore.CompiledQueryFragment{}
	}
	family := `docbank_query_media_family_v1(COALESCE(cv.mime_type,''),n.name)`
	args := make([]any, 0, len(values)+1)
	if c.postgres {
		family = `COALESCE(cv.query_mime_family,jsonb_extract_path_text(CAST(? AS jsonb),lower(
			substring(split_part(replace(n.name,chr(92),'/'),'/',-1) from '^.+[.]([^.]+)$') COLLATE "C")),'unknown')`
		args = append(args, queryExtensionFamiliesJSON)
	}
	for _, value := range values {
		args = append(args, value)
	}
	return photostore.CompiledQueryFragment{
		SQL:  family + " IN (" + strings.TrimSuffix(strings.Repeat("?,", len(values)), ",") + ")",
		Args: args,
	}
}

func (c QueryCompiler) compileSimpleLexicalPredicate(text string) photostore.CompiledQueryFragment {
	if c.postgres && !c.PhotoDisplayMetadata {
		words := strings.Fields(text)
		if len(words) == 0 {
			return trueCompiledFragment()
		}
		terms := make([]photostore.CompiledQueryFragment, 0, len(words))
		for _, word := range words {
			terms = append(terms, postgresLiteralQuery(word, true))
		}
		return c.postgresDocumentLexicalPredicate(photostore.JoinCompiledFragments(terms, ` && `), true)
	}
	fts := FTSQuery(text)
	if fts == "" {
		return trueCompiledFragment()
	}
	return c.compileLexicalPredicate(fts, true)
}

func (c QueryCompiler) compileLexicalPredicate(fts string, includeContent bool) photostore.CompiledQueryFragment {
	name := photostore.CompiledQueryFragment{
		SQL: `n.id IN (SELECT rowid FROM nodes_fts WHERE nodes_fts MATCH ?)`, Args: []any{fts},
	}
	if c.PhotoDisplayMetadata {
		name.Lexical = []photostore.LexicalOperand{{Match: fts, Content: includeContent}}
	}
	if !includeContent {
		return name
	}
	content := c.compileDocumentContentPredicate(fts)
	metadata := photostore.CompiledQueryFragment{SQL: `cv.rowid IN (SELECT v.rowid FROM photo_metadata_fts JOIN source_metadata_heads h ON h.generation_id=photo_metadata_fts.generation_id JOIN content_versions v ON v.blob_hash=h.source_sha256 WHERE photo_metadata_fts MATCH ?)`, Args: []any{"text : (" + fts + ")"}}
	parts := []photostore.CompiledQueryFragment{name, content}
	if c.PhotoDisplayMetadata {
		parts = append(parts, metadata, photoAssetTextPredicate(fts))
	}
	return photostore.JoinCompiledFragments(parts, ` OR `)
}

func (c QueryCompiler) compileDocumentContentPredicate(fts string) photostore.CompiledQueryFragment {
	marker := photostore.CompiledGenerationArgument{}
	return photostore.CompiledQueryFragment{
		SQL: `(
			(?='' AND cv.blob_hash IN (
				SELECT content_fts.blob_hash FROM content_fts WHERE content_fts MATCH ?
			) AND EXISTS (SELECT 1 FROM text_searchable_versions tsv WHERE tsv.version_id=cv.version_id))
			OR (?<>'' AND cv.version_id IN (
				SELECT a.content_version_id FROM rendition_lexical_fts
				JOIN rendition_attachments a ON a.build_id=rendition_lexical_fts.build_id
				JOIN rendition_heads rh
				  ON rh.content_version_id=a.content_version_id
				 AND rh.profile_fingerprint=a.profile_fingerprint
				 AND rh.attachment_id=a.attachment_id
				WHERE (? IS NULL OR a.profile_fingerprint=?)` + c.groupMatch() + `
				  AND rendition_lexical_fts MATCH ?
				  AND EXISTS (
					SELECT 1 FROM rendition_lexical_generation_builds gb
					WHERE gb.generation_id=? AND gb.build_id=rendition_lexical_fts.build_id
				  )
			))
		)`,
		Args: []any{marker, fts, marker, photostore.CompiledProfileArgument{}, photostore.CompiledProfileArgument{}, fts, marker},
	}
}

// photoAssetTextPredicate matches a photo when any live, non-sidecar file of
// its asset has authored text, an assigned tag name, or a pending suggestion
// that matches, so all three read as one fact about the photo.
func photoAssetTextPredicate(fts string) photostore.CompiledQueryFragment {
	return photostore.CompiledQueryFragment{SQL: `EXISTS (SELECT 1 FROM photo_files candidate JOIN photo_files pf ON pf.asset_id=candidate.asset_id JOIN nodes sibling ON sibling.id=pf.node_id JOIN content_versions sibling_version ON sibling_version.version_id=sibling.current_version_id AND sibling_version.node_id=sibling.id WHERE candidate.node_id=n.id AND pf.role<>'sidecar' AND sibling.kind='file' AND sibling.trashed_at IS NULL AND (` +
		`pf.node_id IN (SELECT rowid FROM photo_authored_fts WHERE photo_authored_fts MATCH ?)` +
		` OR pf.node_id IN (SELECT nt.node_id FROM tag_fts JOIN tags t ON t.id=tag_fts.tag_id JOIN node_tags nt ON nt.tag_id=t.id WHERE tag_fts MATCH ?)` +
		` OR pf.node_id IN (SELECT sv.node_id FROM photo_suggestion_fts JOIN photo_suggestions s ON s.id=photo_suggestion_fts.rowid JOIN content_versions sv ON sv.version_id=s.content_version_id JOIN nodes cur ON cur.id=sv.node_id AND cur.current_version_id=sv.version_id JOIN photo_files df ON df.node_id=sv.node_id JOIN photo_assets da ON da.asset_id=df.asset_id AND da.display_file_id=df.file_id WHERE photo_suggestion_fts MATCH ? AND ?)))`,
		Args: []any{fts, fts, fts, photostore.CompiledSuggestionArgument{}}}
}

func quoteFTSOperand(value string, prefix bool) string {
	quoted := `"` + strings.ReplaceAll(textmatch.Fold(value), `"`, `""`) + `"`
	if prefix {
		quoted += `*`
	}
	return quoted
}

func negateCompiledFragment(fragment photostore.CompiledQueryFragment) photostore.CompiledQueryFragment {
	if fragment.SQL == "" {
		return photostore.CompiledQueryFragment{}
	}
	lexical := slices.Clone(fragment.Lexical)
	for i := range lexical {
		lexical[i].Negated = !lexical[i].Negated
	}
	return photostore.CompiledQueryFragment{
		SQL: `NOT (` + fragment.SQL + `)`, Args: fragment.Args, Relations: fragment.Relations, Lexical: lexical, CollapsedSaved: fragment.CollapsedSaved,
	}
}

func trueCompiledFragment() photostore.CompiledQueryFragment {
	return photostore.CompiledQueryFragment{SQL: `TRUE`}
}

func (c QueryCompiler) compileBetween(expression *query.ResolvedExpression) (photostore.CompiledQueryFragment, error) {
	syntax := expression.Syntax
	if c.PhotoDisplayMetadata {
		return photostore.CompiledQueryFragment{}, photostore.CompileExpressionError(syntax.Start, syntax.End, "Search roles in Documents.")
	}
	if len(expression.Children) != 1 || len(expression.Children[0].Children) != 2 {
		return photostore.CompiledQueryFragment{}, photostore.CompileExpressionError(syntax.Start, syntax.End, "between: needs two different people")
	}
	children := expression.Children[0].Children
	if children[0].Dependency == nil || children[1].Dependency == nil || children[0].Dependency.ID == children[1].Dependency.ID {
		return photostore.CompiledQueryFragment{}, photostore.CompileExpressionError(syntax.Start, syntax.End, "between: needs two different people")
	}
	return photostore.JoinCompiledFragments([]photostore.CompiledQueryFragment{c.compileRolePredicate(children[0].Dependency.ID, betweenPersonRoles), c.compileRolePredicate(children[1].Dependency.ID, betweenPersonRoles)}, ` AND `), nil
}
