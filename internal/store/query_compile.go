package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/kit/search/textmatch"
	"golang.org/x/text/unicode/norm"
)

const (
	maxCompiledQuerySQL   = 256 << 10
	maxCompiledQueryArgs  = 4096
	compiledNameField     = "name"
	compiledCameraField   = "camera"
	compiledLensField     = "lens"
	compiledLocationField = "location"
	compiledSetField      = "set"
)

type compiledGenerationArgument struct{}
type compiledProfileArgument struct{}

// compiledSuggestionArgument binds to whether pending suggestion text counts
// as evidence, so one compiled query can also say what matches without it.
type compiledSuggestionArgument struct{}

type compiledQueryRelations uint8

const (
	compiledRelationCurrentContent compiledQueryRelations = 1 << iota
	compiledRelationProcessingCoverage
)

type lexicalOperand struct {
	match   string
	content bool
	negated bool
}

type compiledQueryFragment struct {
	lexical        []lexicalOperand
	sql            string
	args           []any
	relations      compiledQueryRelations
	collapsedSaved bool
}

// CompiledQuery is one resolved QueryV1 value compiled into an internal,
// parameterized document-membership predicate.
type CompiledQuery struct {
	Timezone          string
	TimezoneDefaulted bool
	Query             query.Query
	Dependencies      []query.Dependency

	postgres          bool
	photoHidden       bool
	withoutSuggestion bool
	predicate         compiledQueryFragment
	positiveTextTerms []string
	roleMatches       []compiledRoleMatch
	safePeople        bool
	safeDates         bool
	captureSeek       bool
	eventState        DocumentEventState
}

// compileQuery resolves references and compiles one bounded query without
// selecting a lexical generation or accessing SQLite.
func compileQuery(
	ctx context.Context, value query.Query, resolver query.Resolver,
) (CompiledQuery, error) {
	return queryCompiler{}.compile(ctx, value, resolver)
}

// Photos use display metadata for every member; document queries use each file's metadata.
type queryCompiler struct {
	// supplied limits content operands to one group of a file's texts: the
	// sender's supplied text, or its own. Nil searches them all together.
	supplied             *bool
	dateZone             string
	fullDisclosure       bool
	safeDates            bool
	postgres             bool
	photoDisplayMetadata bool
	photoMetadataSet     bool
	// photoDisplayNode says n is already the asset's display node, so version
	// predicates read its current version without looking the display up.
	photoDisplayNode     bool
	photoMetadataDensity func(string) (bool, error)
	captureSeek          bool
	pdfOnly              bool
	photoHidden          bool
	safePeople           bool
	checkPath            func(string) error
	documentExists       func(compiledQueryFragment) (bool, error)
	personNames          func(string) ([]string, error)
	eventState           DocumentEventState
}

func documentExistsSQL(predicate compiledQueryFragment) string {
	return `SELECT EXISTS (SELECT 1 FROM nodes n WHERE n.kind='file' AND n.trashed_at IS NULL AND ` + predicate.sql + `)`
}

func (c queryCompiler) compile(
	ctx context.Context, value query.Query, resolver query.Resolver,
) (CompiledQuery, error) {
	c.safePeople, _ = ctx.Value(safeRoleSearchKey{}).(bool)
	c.safeDates, _ = ctx.Value(safeDocumentDateSearchKey{}).(bool)
	if c.safePeople {
		c.safeDates = true
	}
	if r, ok := resolver.(queryResolver); ok {
		c.postgres = r.postgres
		c.checkPath = func(path string) error { return r.checkPath(ctx, path) }
		c.documentExists = func(predicate compiledQueryFragment) (bool, error) {
			var found bool
			statement := documentExistsSQL(predicate)
			err := r.q.QueryRowContext(ctx, bindCompiledRead(statement, r.postgres), predicate.args...).Scan(&found)
			return found, err
		}
		if !c.photoDisplayMetadata {
			state, err := effectiveDocumentEventState(ctx, r.q, DocumentEventsDeriverFingerprint)
			if err != nil {
				return CompiledQuery{}, err
			}
			c.eventState = state
		}
		c.personNames = func(id string) ([]string, error) {
			return r.personMentionNames(ctx, id)
		}
	}
	resolved, err := query.ResolveQuery(ctx, value, resolver)
	if err != nil {
		return CompiledQuery{}, err
	}
	zone, defaulted := resolveDocumentDateZones(&resolved, QueryDefaultZone(ctx))
	if r, ok := resolver.(queryResolver); ok && !c.postgres && c.photoDisplayMetadata {
		if c.photoMetadataSet {
			c.photoMetadataDensity = func(value string) (bool, error) {
				return r.photoMetadataHeadsFirst(ctx, value)
			}
		}
		// A capture range covering most of the timeline gains nothing from a seek.
		if seek, args := captureSeekTerms(resolved.Query.Filters); seek != "" {
			if c.captureSeek, err = r.photoCaptureNarrow(ctx, seek, args); err != nil {
				return CompiledQuery{}, err
			}
		}
	}
	predicate, err := c.compileResolvedQuery(resolved)
	if err != nil {
		return CompiledQuery{}, err
	}
	if c.supplied != nil {
		predicate = joinCompiledFragments([]compiledQueryFragment{predicate, groupFiles(*c.supplied, c.postgres)}, ` AND `)
	}
	if c.postgres && c.photoDisplayMetadata && (resolved.Query.Sort.Field == "relevance" || len(predicate.lexical) != 0) {
		return CompiledQuery{}, fmt.Errorf("%w: lexical photo queries require SQLite", ErrInvalidPhotoQuery)
	}
	compiled := CompiledQuery{
		Timezone: zone, TimezoneDefaulted: defaulted,
		Query: resolved.Query, Dependencies: resolved.Dependencies,
		postgres:          c.postgres,
		photoHidden:       c.photoHidden,
		predicate:         predicate,
		positiveTextTerms: query.PositiveTextTerms(resolved),
		eventState:        c.eventState,
		safePeople:        c.safePeople,
		safeDates:         c.safeDates,
		captureSeek:       c.captureSeek,
	}
	compiled.roleMatches, err = c.collectRoleMatches(resolved)
	if err != nil {
		return CompiledQuery{}, err
	}
	if _, err := compiled.bind("", nil); err != nil {
		return CompiledQuery{}, err
	}
	return compiled, nil
}

// PositiveTextTerms returns the compiler-derived, bounded literal document
// terms suitable for inert visual highlighting.
func (compiled CompiledQuery) PositiveTextTerms() []string {
	return slices.Clone(compiled.positiveTextTerms)
}

func (c queryCompiler) compileResolvedQuery(resolved query.ResolvedQuery) (compiledQueryFragment, error) {
	if c.photoDisplayMetadata && query.UsesDocumentDate(resolved.Query) {
		return compiledQueryFragment{}, compileExpressionError(0, len(resolved.Query.Text), "document dates are only supported in Documents")
	}
	c.dateZone = "UTC"
	if resolved.Query.Timezone != nil {
		c.dateZone = *resolved.Query.Timezone
	}
	c.fullDisclosure = !c.safeDates
	if resolved.Query.Sort.Field == "relevance" && !c.photoDisplayMetadata {
		return compiledQueryFragment{},
			compileExpressionError(0, len(resolved.Query.Text), "relevance sort is not supported by bound queries")
	}
	var expression compiledQueryFragment
	var err error
	if resolved.Query.Syntax == "simple" {
		expression = c.compileSimpleLexicalPredicate(resolved.Query.Text)
	} else if filter := resolved.Query.Filters.DocumentDate; filter != nil {
		expression, err = c.compileDateScope(resolved.Expression, filter)
	} else {
		expression, err = c.compileResolvedExpression(resolved.Expression, "")
	}
	if err != nil {
		return compiledQueryFragment{}, err
	}
	if resolved.Query.Syntax == "simple" && resolved.Query.Filters.DocumentDate != nil {
		f := resolved.Query.Filters.DocumentDate
		part, dateErr := c.compileDatePredicate(dateScope{ranges: [][2]string{{f.From, f.To}}, kinds: f.Kinds, precisionGroups: datePrecisionGroup(f.Precisions)})
		if dateErr != nil {
			return compiledQueryFragment{}, dateErr
		}
		expression = joinCompiledFragments([]compiledQueryFragment{expression, part}, ` AND `)
	}
	filters, err := c.compileQueryFilters(resolved.Query.Filters, 0, len(resolved.Query.Text))
	if err != nil {
		return compiledQueryFragment{}, err
	}
	return joinCompiledFragments([]compiledQueryFragment{expression, filters}, ` AND `), nil
}

// Bind renders the predicate for one caller-selected lexical generation.
func (compiled CompiledQuery) Bind(generationID string) (string, []any, error) {
	predicate, err := compiled.bind(generationID, nil)
	if err != nil {
		return "", nil, err
	}
	if predicate.relations != 0 || compiled.Query.Filters.CollapseDuplicates {
		return "", nil, compileExpressionError(
			0, len(compiled.Query.Text), "compiled query requires matched population bindings",
		)
	}
	return bindCompiledRead(predicate.sql, compiled.postgres), predicate.args, nil
}

func (compiled CompiledQuery) bind(generationID string, profileFingerprint *string) (compiledQueryFragment, error) {
	predicate := joinCompiledFragments([]compiledQueryFragment{{
		sql: `n.kind='file' AND n.trashed_at IS NULL AND cv.node_id=n.id AND cv.version_id=n.current_version_id`,
	}, compiled.predicate}, ` AND `)
	args := make([]any, len(predicate.args))
	for index, arg := range predicate.args {
		switch arg.(type) {
		case compiledGenerationArgument:
			args[index] = generationID
		case compiledProfileArgument:
			args[index] = profileFingerprint
		case compiledSuggestionArgument:
			args[index] = !compiled.withoutSuggestion
		default:
			args[index] = arg
		}
	}
	if len(predicate.sql) > maxCompiledQuerySQL || len(args) > maxCompiledQueryArgs {
		return compiledQueryFragment{}, compileExpressionError(
			0, len(compiled.Query.Text), "compiled query exceeds 256 KiB or 4096 arguments",
		)
	}
	predicate.args = args
	return predicate, nil
}

func (c queryCompiler) compileResolvedExpression(expression *query.ResolvedExpression, field string) (compiledQueryFragment, error) {
	if expression == nil || expression.Syntax == nil {
		return compiledQueryFragment{}, errors.New("resolved query contains an empty expression")
	}
	syntax := expression.Syntax
	switch syntax.Kind {
	case query.ExpressionAll:
		if field != "" || c.pdfOnly {
			return compiledQueryFragment{}, compileExpressionError(syntax.Start, syntax.End, "field operand cannot be empty")
		}
		return trueCompiledFragment(), nil
	case query.ExpressionField:
		if c.pdfOnly && query.PDFFieldKind(syntax.Field) == "" {
			return compiledQueryFragment{}, compileExpressionError(syntax.Start, syntax.End, "PDF filters require PDF fact fields")
		}
		if len(expression.Children) != 1 {
			return compiledQueryFragment{}, errors.New("resolved field expression has invalid children")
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
			return compiledQueryFragment{}, err
		}
		operator := ` AND `
		if syntax.Kind == query.ExpressionOr {
			operator = ` OR `
		}
		return joinCompiledFragments(parts, operator), nil
	case query.ExpressionNot:
		if len(expression.Children) != 1 {
			return compiledQueryFragment{}, errors.New("resolved NOT expression has invalid children")
		}
		child, err := c.compileResolvedExpression(expression.Children[0], field)
		if err != nil {
			return compiledQueryFragment{}, err
		}
		return negateCompiledFragment(child), nil
	case query.ExpressionNear:
		return c.compileNearExpression(expression, field)
	case query.ExpressionTerm, query.ExpressionPhrase:
		return c.compileExpressionLeaf(expression, field)
	default:
		return compiledQueryFragment{}, compileExpressionError(syntax.Start, syntax.End, "unsupported expression operand")
	}
}

func (c queryCompiler) compileAssociativeChildren(
	expression *query.ResolvedExpression, field string, kind query.ExpressionKind,
) ([]compiledQueryFragment, error) {
	var parts []compiledQueryFragment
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

func (c queryCompiler) compileExpressionLeaf(expression *query.ResolvedExpression, field string) (compiledQueryFragment, error) {
	syntax := expression.Syntax
	if c.pdfOnly && field == "" {
		return compiledQueryFragment{}, compileExpressionError(syntax.Start, syntax.End, "PDF filters require PDF fact fields")
	}
	if syntax.Value == "" && field != "flag" && field != "label" {
		return compiledQueryFragment{}, compileExpressionError(syntax.Start, syntax.End, "field operand cannot be empty")
	}
	if c.photoDisplayMetadata && field == "" && syntax.Kind == query.ExpressionTerm && syntax.Value == "pick" && !syntax.Prefix {
		return c.compileScalarPredicate("flag", "pick", syntax.Start, syntax.End)
	}
	switch {
	case query.PDFFieldKind(field) != "", isPhotoScalarField(field), slices.Contains([]string{"mime", "extension", "media_family", "modified_after", "modified_before", "size_min", "size_max", "text_coverage", "has_duplicates"}, field):
		if syntax.Prefix {
			return compiledQueryFragment{}, compileExpressionError(syntax.Start, syntax.End, "scalar operands cannot use prefix matching")
		}
		return c.compileScalarPredicate(field, syntax.Value, syntax.Start, syntax.End)
	case field == "" || field == compiledNameField:
		if c.postgres && !c.photoDisplayMetadata {
			return c.postgresDocumentLexicalPredicate(postgresLiteralQuery(syntax.Value, syntax.Prefix), field == ""), nil
		}
		return c.compileLexicalPredicate(quoteFTSOperand(syntax.Value, syntax.Prefix), field == ""), nil
	case field == "id":
		predicate := compiledQueryFragment{sql: "n.id=?", args: []any{syntax.Value}}
		if strings.Contains(syntax.Value, "-") {
			predicate.sql = "(n.id=(SELECT node_id FROM content_versions WHERE version_id=?) AND n.current_version_id=?)"
			predicate.args = append(predicate.args, syntax.Value)
		}
		if c.documentExists != nil {
			found, err := c.documentExists(predicate)
			if err != nil {
				return compiledQueryFragment{}, fmt.Errorf("checking query document: %w", err)
			}
			if !found {
				return compiledQueryFragment{}, &query.ExpressionError{Offset: syntax.Start, End: syntax.End, Message: "unknown document reference", Cause: query.ErrUnknownReference}
			}
		}
		return predicate, nil
	case field == "path":
		if syntax.Prefix {
			return compiledQueryFragment{}, compileExpressionError(syntax.Start, syntax.End, "path operands cannot use prefix matching")
		}
		if err := query.ValidateTextOperand(field, syntax.Value); err != nil {
			return compiledQueryFragment{}, compileExpressionError(syntax.Start, syntax.End, err.Error())
		}
		return c.compilePath(syntax.Value, syntax.Start, syntax.End)
	case field == "person":
		if expression.Dependency == nil {
			return compiledQueryFragment{}, errors.New("resolved person operand lacks a dependency")
		}
		return c.compilePersonPredicate(expression.Dependency.ID), nil
	case query.IsRoleOperand(field):
		if c.photoDisplayMetadata {
			return compiledQueryFragment{}, compileExpressionError(syntax.Start, syntax.End, "Search roles in Documents.")
		}
		if expression.Dependency == nil {
			return compiledQueryFragment{}, errors.New("resolved person operand lacks a dependency")
		}
		roles, err := rolesForOperand(field, c.safePeople)
		if err != nil {
			return compiledQueryFragment{}, compileExpressionError(syntax.Start, syntax.End, err.Error())
		}
		return c.compileRolePredicate(expression.Dependency.ID, roles), nil
	case field == "mentions":
		if c.photoDisplayMetadata {
			return compiledQueryFragment{}, compileExpressionError(syntax.Start, syntax.End, "Search roles in Documents.")
		}
		if expression.Dependency == nil || c.personNames == nil {
			return compiledQueryFragment{}, errors.New("resolved mention lacks names")
		}
		names, err := c.personNames(expression.Dependency.ID)
		if err != nil {
			return compiledQueryFragment{}, err
		}
		if len(names) == 0 {
			return compiledQueryFragment{sql: `FALSE`}, nil
		}
		if c.postgres {
			phrases := make([]compiledQueryFragment, 0, len(names))
			for _, name := range names {
				phrases = append(phrases, postgresLiteralQuery(name, false))
			}
			return c.postgresDocumentContentPredicate(joinCompiledFragments(phrases, ` || `)), nil
		}
		parts := make([]string, 0, len(names))
		for _, name := range names {
			parts = append(parts, quoteFTSOperand(name, false))
		}
		return c.compileDocumentContentPredicate(strings.Join(parts, ` OR `)), nil
	case field == "tag":
		if expression.Dependency == nil {
			return compiledQueryFragment{}, errors.New("resolved tag operand lacks a dependency")
		}
		return compileTagPredicate(expression.Dependency.ID), nil
	case field == "collection":
		if expression.Dependency == nil {
			return compiledQueryFragment{}, errors.New("resolved collection operand lacks a dependency")
		}
		return c.compileCollectionPredicate(expression.Dependency.ID), nil
	case field == "saved":
		if expression.Saved == nil {
			return compiledQueryFragment{}, errors.New("resolved saved operand lacks its query")
		}
		return c.compileSavedPredicate(expression)
	default:
		return compiledQueryFragment{}, compileExpressionError(syntax.Start, syntax.End, "unsupported expression field")
	}
}

func (c queryCompiler) compileNearExpression(expression *query.ResolvedExpression, field string) (compiledQueryFragment, error) {
	syntax := expression.Syntax
	if c.pdfOnly || field != "" && field != compiledNameField {
		return compiledQueryFragment{}, compileExpressionError(syntax.Start, syntax.End, "NEAR is supported only for text and name operands")
	}
	if len(expression.Children) != 2 {
		return compiledQueryFragment{}, errors.New("resolved NEAR expression has invalid children")
	}
	if c.postgres && !c.photoDisplayMetadata {
		return compiledQueryFragment{}, compileExpressionError(syntax.Start, syntax.End, "NEAR queries require SQLite")
	}
	operands := make([]string, 2)
	for index, child := range expression.Children {
		kind := child.Syntax.Kind
		if kind != query.ExpressionTerm && kind != query.ExpressionPhrase || child.Syntax.Value == "" {
			return compiledQueryFragment{}, compileExpressionError(
				child.Syntax.Start, child.Syntax.End, "NEAR requires two direct term or phrase operands",
			)
		}
		operands[index] = quoteFTSOperand(child.Syntax.Value, child.Syntax.Prefix)
	}
	fts := `NEAR(` + operands[0] + ` ` + operands[1] + `,` + strconv.Itoa(syntax.Distance) + `)`
	return c.compileLexicalPredicate(fts, field == ""), nil
}

func (c queryCompiler) compileSavedPredicate(expression *query.ResolvedExpression) (compiledQueryFragment, error) {
	nested, err := c.compileResolvedQuery(*expression.Saved)
	if err != nil {
		if expressionErr, ok := errors.AsType[*query.ExpressionError](err); ok {
			return compiledQueryFragment{}, &query.ExpressionError{
				Offset: expression.Syntax.Start, End: expression.Syntax.End, Message: expressionErr.Message, Cause: expressionErr.Cause,
			}
		}
		return compiledQueryFragment{}, err
	}
	if !expression.Saved.Query.Filters.CollapseDuplicates {
		return nested, nil
	}
	if c.photoDisplayMetadata {
		nested = joinCompiledFragments([]compiledQueryFragment{
			nested, {sql: photoBrowseEligibleMemberPredicate(c.photoHidden)},
		}, ` AND `)
	}
	if c.supplied != nil {
		// Duplicate copies compare as whole files: a file is in the saved query
		// when either group matches. The tested group must match as well.
		other := c
		other.supplied = new(!*c.supplied)
		rest, err := other.compileResolvedQuery(*expression.Saved)
		if err != nil {
			return compiledQueryFragment{}, err
		}
		either := joinCompiledFragments([]compiledQueryFragment{
			joinCompiledFragments([]compiledQueryFragment{nested, groupFiles(*c.supplied, c.postgres)}, ` AND `),
			joinCompiledFragments([]compiledQueryFragment{rest, groupFiles(*other.supplied, c.postgres)}, ` AND `),
		}, ` OR `)
		return joinCompiledFragments([]compiledQueryFragment{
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
func collapsedSavedMembershipForBackend(nested compiledQueryFragment, postgres bool) compiledQueryFragment {
	live := compiledLiveCurrentPredicate()
	suffix := ""
	if postgres {
		suffix = "=1"
	}
	return compiledQueryFragment{
		sql: `NULLIF(COALESCE((SELECT membership FROM (
			SELECT node_id,content_version_id,CASE
				WHEN COUNT(CASE WHEN state IS TRUE THEN 1 END) OVER earlier>0 THEN 0
				WHEN state IS TRUE AND COUNT(CASE WHEN state IS NULL THEN 1 END) OVER earlier=0 THEN 1
				ELSE 2 END membership
			FROM (SELECT n.id AS node_id,cv.version_id AS content_version_id,
					cv.blob_hash,n.modified_at,(` + nested.sql + `) AS state
				FROM nodes n JOIN content_versions cv ON cv.node_id=n.id
				WHERE ` + live.sql + `) candidates
			WHERE state IS NOT FALSE
			WINDOW earlier AS (PARTITION BY blob_hash ORDER BY ` + DuplicateRepresentativeOrder + `
				ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING)
		) saved_membership
		WHERE saved_membership.node_id=n.id
		  AND saved_membership.content_version_id=cv.version_id),0),2)` + suffix,
		args: nested.args, relations: nested.relations, lexical: nested.lexical, collapsedSaved: true,
	}
}

func (c queryCompiler) compileScalarPredicate(field, value string, start, end int) (compiledQueryFragment, error) {
	if c.postgres && c.photoDisplayMetadata && query.PDFFieldKind(field) != "" {
		return compiledQueryFragment{}, compileExpressionError(start, end, "this filter is unavailable on PostgreSQL")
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
				return compiledQueryFragment{}, probeErr.error
			}
			return compiledQueryFragment{}, compileExpressionError(start, end, err.Error())
		}
		return part, nil
	}
	switch field {
	case "mime", "extension", "media_family":
		if err := query.ValidateTextOperand(field, value); err != nil {
			return compiledQueryFragment{}, compileExpressionError(start, end, err.Error())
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
			return compiledQueryFragment{}, compileExpressionError(start, end, err.Error())
		}
		operator := `>=`
		if field == "modified_before" {
			operator = `<`
		}
		return compiledQueryFragment{
			sql: `n.modified_at ` + operator + ` ?`, args: []any{key},
		}, nil
	case "size_min", "size_max":
		bound, err := query.ParseSizeOperand(value)
		if err != nil {
			return compiledQueryFragment{}, compileExpressionError(start, end, err.Error())
		}
		return compileSizePredicate(field, bound), nil
	case "text_coverage":
		return compileTextCoveragePredicate(value, start, end)
	case "has_duplicates":
		return compileHasDuplicatesPredicate(value, start, end)
	default:
		return compiledQueryFragment{}, compileExpressionError(start, end, "unsupported scalar field")
	}
}

func (c queryCompiler) compileQueryFilters(filters query.Filters, start, end int) (compiledQueryFragment, error) {
	var people compiledQueryFragment
	if len(filters.People) > 0 {
		if c.photoDisplayMetadata {
			return compiledQueryFragment{}, compileExpressionError(start, end, "Search roles in Documents.")
		}
		for _, entry := range filters.People {
			if c.safePeople && slices.Contains(entry.Roles, "blind_copy") {
				return compiledQueryFragment{}, compileExpressionError(start, end, "Bcc searches are unavailable here.")
			}
		}
		var err error
		if people, err = c.compileRoleGroup(filters.People); err != nil {
			return compiledQueryFragment{}, err
		}
	}
	photo, err := c.compilePhotoFilters(filters, start, end)
	if err != nil {
		return compiledQueryFragment{}, err
	}
	paths, err := c.compilePaths(filters.Paths)
	if err != nil {
		return compiledQueryFragment{}, err
	}
	excluded, err := c.compilePaths(filters.ExcludePaths)
	if err != nil {
		return compiledQueryFragment{}, err
	}
	parts := []compiledQueryFragment{photo, people, paths, negateCompiledFragment(excluded),
		compileValuePredicates(filters.CollectionIDs, c.compileCollectionPredicate),
		negateCompiledFragment(compileValuePredicates(filters.ExcludeCollectionIDs, c.compileCollectionPredicate)),
		compileValuePredicates(filters.TagIDs, compileTagPredicate),
		negateCompiledFragment(compileValuePredicates(filters.ExcludeTagIDs, compileTagPredicate)),
	}
	if filters.NoTags {
		parts = append(parts, compiledQueryFragment{sql: `NOT EXISTS (SELECT 1 FROM node_tags nt WHERE nt.node_id=n.id)`})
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
		part, err := c.compileScalarPredicate(bound.field, bound.value, start, end)
		if err != nil {
			return compiledQueryFragment{}, err
		}
		parts = append(parts, part)
	}
	if filters.SizeMin > 0 {
		parts = append(parts, compileSizePredicate("size_min", filters.SizeMin))
	}
	if filters.SizeMax != nil {
		parts = append(parts, compileSizePredicate("size_max", *filters.SizeMax))
	}
	parts = append(parts, compileValuePredicates(filters.TextCoverage, func(value string) compiledQueryFragment {
		predicate, _ := compileTextCoveragePredicate(value, start, end)
		return predicate
	}))
	if filters.HasDuplicates {
		predicate, _ := compileHasDuplicatesPredicate("true", start, end)
		parts = append(parts, predicate)
	}
	return joinCompiledFragments(parts, ` AND `), nil
}

func compileSizePredicate(field string, bound int64) compiledQueryFragment {
	operator := `>=`
	if field == "size_max" {
		operator = `<=`
	}
	return compiledQueryFragment{sql: `cv.size ` + operator + ` ?`, args: []any{bound}}
}

func compileTextCoveragePredicate(value string, start, end int) (compiledQueryFragment, error) {
	switch value {
	case "complete", "partial", "failed", "unprocessed", "none", "unavailable":
		return compiledQueryFragment{
			sql: `EXISTS (SELECT 1 FROM processing_coverage pc
				WHERE pc.node_id=n.id AND pc.version_id=cv.version_id AND pc.state=?)`,
			args: []any{value}, relations: compiledRelationProcessingCoverage,
		}, nil
	default:
		return compiledQueryFragment{}, compileExpressionError(start, end, "invalid text_coverage operand")
	}
}

func compileHasDuplicatesPredicate(value string, start, end int) (compiledQueryFragment, error) {
	var negate string
	switch value {
	case "true":
	case "false":
		negate = "NOT "
	default:
		return compiledQueryFragment{}, compileExpressionError(start, end, "has_duplicates operand must be true or false")
	}
	return compiledQueryFragment{
		sql: negate + `EXISTS (SELECT 1 FROM current_content_members duplicate_member
			WHERE duplicate_member.blob_hash=cv.blob_hash
			  AND duplicate_member.size=cv.size
			  AND duplicate_member.node_id<>n.id)`,
		relations: compiledRelationCurrentContent,
	}, nil
}

func compileValuePredicates(
	values []string, compile func(string) compiledQueryFragment,
) compiledQueryFragment {
	parts := make([]compiledQueryFragment, 0, len(values))
	for _, value := range values {
		parts = append(parts, compile(value))
	}
	return joinCompiledFragments(parts, ` OR `)
}

func (c queryCompiler) compilePath(path string, start, end int) (compiledQueryFragment, error) {
	path = norm.NFC.String(path)
	if c.checkPath != nil {
		if err := c.checkPath(path); err != nil {
			if errors.Is(err, query.ErrUnknownReference) {
				return compiledQueryFragment{}, &query.ExpressionError{Offset: start, End: end, Message: "unknown path reference: " + path, Cause: err}
			}
			return compiledQueryFragment{}, err
		}
	}
	return compilePathPredicate(path), nil
}

func (c queryCompiler) compilePaths(paths []string) (compiledQueryFragment, error) {
	parts := make([]compiledQueryFragment, 0, len(paths))
	for _, path := range paths {
		part, err := c.compilePath(path, 0, 0)
		if err != nil {
			return compiledQueryFragment{}, err
		}
		parts = append(parts, part)
	}
	return joinCompiledFragments(parts, " OR "), nil
}

func compilePathPredicate(path string) compiledQueryFragment {
	if path == "/" {
		return trueCompiledFragment()
	}
	return compiledQueryFragment{
		sql: `EXISTS (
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
		args: []any{path, path, path},
	}
}

func compileTagPredicate(id string) compiledQueryFragment {
	return compiledQueryFragment{
		sql:  `EXISTS (SELECT 1 FROM node_tags nt WHERE nt.node_id=n.id AND nt.tag_id=?)`,
		args: []any{id},
	}
}

func (c queryCompiler) compileCollectionPredicate(id string) compiledQueryFragment {
	return compiledQueryFragment{
		sql: `EXISTS (WITH ` + collectionMembershipSQL(c.postgres) + `
			SELECT 1 FROM collection_members cm WHERE cm.node_id=n.id AND cm.ingest_id=?)`,
		args: []any{id},
	}
}

func (c queryCompiler) compileMIMEPredicate(value string) compiledQueryFragment {
	return compiledQueryFragment{sql: mimeBaseSQL(c.postgres, "cv.mime_type") + "=?", args: []any{value}}
}

func compileExtensionPredicate(value string) compiledQueryFragment {
	escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(value)
	// Require a basename before the extension dot: .pdf has no extension.
	return compiledQueryFragment{
		sql: `lower(n.name) LIKE ? ESCAPE '\'`, args: []any{`_%.` + escaped},
	}
}

var queryExtensionFamiliesJSON = mustCatalogJSON(query.ExtensionMediaFamilies())

func (c queryCompiler) compileMediaFamilyFilter(values []string) compiledQueryFragment {
	if len(values) == 0 {
		return compiledQueryFragment{}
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
	return compiledQueryFragment{
		sql:  family + " IN (" + strings.TrimSuffix(strings.Repeat("?,", len(values)), ",") + ")",
		args: args,
	}
}

func (c queryCompiler) compileSimpleLexicalPredicate(text string) compiledQueryFragment {
	if c.postgres && !c.photoDisplayMetadata {
		words := strings.Fields(text)
		if len(words) == 0 {
			return trueCompiledFragment()
		}
		terms := make([]compiledQueryFragment, 0, len(words))
		for _, word := range words {
			terms = append(terms, postgresLiteralQuery(word, true))
		}
		return c.postgresDocumentLexicalPredicate(joinCompiledFragments(terms, ` && `), true)
	}
	fts := ftsQuery(text)
	if fts == "" {
		return trueCompiledFragment()
	}
	return c.compileLexicalPredicate(fts, true)
}

func (c queryCompiler) compileLexicalPredicate(fts string, includeContent bool) compiledQueryFragment {
	name := compiledQueryFragment{
		sql: `n.id IN (SELECT rowid FROM nodes_fts WHERE nodes_fts MATCH ?)`, args: []any{fts},
	}
	if c.photoDisplayMetadata {
		name.lexical = []lexicalOperand{{match: fts, content: includeContent}}
	}
	if !includeContent {
		return name
	}
	content := c.compileDocumentContentPredicate(fts)
	metadata := compiledQueryFragment{sql: `cv.rowid IN (SELECT v.rowid FROM photo_metadata_fts JOIN source_metadata_heads h ON h.generation_id=photo_metadata_fts.generation_id JOIN content_versions v ON v.blob_hash=h.source_sha256 WHERE photo_metadata_fts MATCH ?)`, args: []any{"text : (" + fts + ")"}}
	parts := []compiledQueryFragment{name, content}
	if c.photoDisplayMetadata {
		parts = append(parts, metadata, photoAssetTextPredicate(fts))
	}
	return joinCompiledFragments(parts, ` OR `)
}

func (c queryCompiler) compileDocumentContentPredicate(fts string) compiledQueryFragment {
	marker := compiledGenerationArgument{}
	return compiledQueryFragment{
		sql: `(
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
		args: []any{marker, fts, marker, compiledProfileArgument{}, compiledProfileArgument{}, fts, marker},
	}
}

// photoAssetTextPredicate matches a photo when any live, non-sidecar file of
// its asset has authored text, an assigned tag name, or a pending suggestion
// that matches, so all three read as one fact about the photo.
func photoAssetTextPredicate(fts string) compiledQueryFragment {
	return compiledQueryFragment{sql: `EXISTS (SELECT 1 FROM photo_files candidate JOIN photo_files pf ON pf.asset_id=candidate.asset_id JOIN nodes sibling ON sibling.id=pf.node_id JOIN content_versions sibling_version ON sibling_version.version_id=sibling.current_version_id AND sibling_version.node_id=sibling.id WHERE candidate.node_id=n.id AND pf.role<>'sidecar' AND sibling.kind='file' AND sibling.trashed_at IS NULL AND (` +
		`pf.node_id IN (SELECT rowid FROM photo_authored_fts WHERE photo_authored_fts MATCH ?)` +
		` OR pf.node_id IN (SELECT nt.node_id FROM tag_fts JOIN tags t ON t.id=tag_fts.tag_id JOIN node_tags nt ON nt.tag_id=t.id WHERE tag_fts MATCH ?)` +
		` OR pf.node_id IN (SELECT sv.node_id FROM photo_suggestion_fts JOIN photo_suggestions s ON s.id=photo_suggestion_fts.rowid JOIN content_versions sv ON sv.version_id=s.content_version_id JOIN nodes cur ON cur.id=sv.node_id AND cur.current_version_id=sv.version_id JOIN photo_files df ON df.node_id=sv.node_id JOIN photo_assets da ON da.asset_id=df.asset_id AND da.display_file_id=df.file_id WHERE photo_suggestion_fts MATCH ? AND ?)))`,
		args: []any{fts, fts, fts, compiledSuggestionArgument{}}}
}

func quoteFTSOperand(value string, prefix bool) string {
	quoted := `"` + strings.ReplaceAll(textmatch.Fold(value), `"`, `""`) + `"`
	if prefix {
		quoted += `*`
	}
	return quoted
}

func negateCompiledFragment(fragment compiledQueryFragment) compiledQueryFragment {
	if fragment.sql == "" {
		return compiledQueryFragment{}
	}
	lexical := slices.Clone(fragment.lexical)
	for i := range lexical {
		lexical[i].negated = !lexical[i].negated
	}
	return compiledQueryFragment{
		sql: `NOT (` + fragment.sql + `)`, args: fragment.args, relations: fragment.relations, lexical: lexical, collapsedSaved: fragment.collapsedSaved,
	}
}

func compiledLiveCurrentPredicate() compiledQueryFragment {
	return compiledQueryFragment{
		sql: `n.kind='file' AND n.trashed_at IS NULL AND cv.node_id=n.id AND cv.version_id=n.current_version_id`,
	}
}

func trueCompiledFragment() compiledQueryFragment {
	return compiledQueryFragment{sql: `TRUE`}
}

func joinCompiledFragments(parts []compiledQueryFragment, operator string) compiledQueryFragment {
	var sqlParts []string
	var args []any
	var relations compiledQueryRelations
	var lexical []lexicalOperand
	var collapsedSaved bool
	for _, part := range parts {
		if part.sql == "" {
			continue
		}
		sqlParts = append(sqlParts, `(`+part.sql+`)`)
		args = append(args, part.args...)
		relations |= part.relations
		lexical = append(lexical, part.lexical...)
		collapsedSaved = collapsedSaved || part.collapsedSaved
	}
	return compiledQueryFragment{sql: strings.Join(sqlParts, operator), args: args, relations: relations, lexical: lexical, collapsedSaved: collapsedSaved}
}

func compileExpressionError(start, end int, message string) *query.ExpressionError {
	return &query.ExpressionError{Offset: start, End: end, Message: message}
}

func (c queryCompiler) compileBetween(expression *query.ResolvedExpression) (compiledQueryFragment, error) {
	syntax := expression.Syntax
	if c.photoDisplayMetadata {
		return compiledQueryFragment{}, compileExpressionError(syntax.Start, syntax.End, "Search roles in Documents.")
	}
	if len(expression.Children) != 1 || len(expression.Children[0].Children) != 2 {
		return compiledQueryFragment{}, compileExpressionError(syntax.Start, syntax.End, "between: needs two different people")
	}
	children := expression.Children[0].Children
	if children[0].Dependency == nil || children[1].Dependency == nil || children[0].Dependency.ID == children[1].Dependency.ID {
		return compiledQueryFragment{}, compileExpressionError(syntax.Start, syntax.End, "between: needs two different people")
	}
	return joinCompiledFragments([]compiledQueryFragment{c.compileRolePredicate(children[0].Dependency.ID, betweenPersonRoles), c.compileRolePredicate(children[1].Dependency.ID, betweenPersonRoles)}, ` AND `), nil
}
