package photostore

import (
	"slices"
	"strings"

	"go.kenn.io/docbank/internal/query"
)

const MaxCompiledQuerySQL = 256 << 10

const MaxCompiledQueryArgs = 4096

type CompiledGenerationArgument struct{}

type CompiledProfileArgument struct{}

// CompiledSuggestionArgument binds to whether pending suggestion text counts
// as evidence, so one compiled query can also say what matches without it.
type CompiledSuggestionArgument struct{}

type compiledQueryRelations uint8

const (
	CompiledRelationCurrentContent compiledQueryRelations = 1 << iota
	CompiledRelationProcessingCoverage
)

type LexicalOperand struct {
	Match   string
	Content bool
	Negated bool
}

type CompiledQueryFragment struct {
	Lexical        []LexicalOperand
	SQL            string
	Args           []any
	Relations      compiledQueryRelations
	CollapsedSaved bool
}

// CompiledQuery is one resolved QueryV1 value compiled into an internal,
// parameterized document-membership predicate.
type CompiledQuery struct {
	Timezone          string
	TimezoneDefaulted bool
	Query             query.Query
	Dependencies      []query.Dependency

	Postgres          bool                  `json:"-"`
	PhotoHidden       bool                  `json:"-"`
	WithoutSuggestion bool                  `json:"-"`
	Predicate         CompiledQueryFragment `json:"-"`
	TextTerms         []string              `json:"-"`
	RoleMatches       []CompiledRoleMatch   `json:"-"`
	SafePeople        bool                  `json:"-"`
	SafeDates         bool                  `json:"-"`
	CaptureSeek       bool                  `json:"-"`
	EventState        DocumentEventState    `json:"-"`
}

// PositiveTextTerms returns the compiler-derived, bounded literal document
// terms suitable for inert visual highlighting.
func (compiled CompiledQuery) PositiveTextTerms() []string {
	return slices.Clone(compiled.TextTerms)
}

// Bind renders the predicate for one caller-selected lexical generation.
func (compiled CompiledQuery) Bind(generationID string) (string, []any, error) {
	predicate, err := compiled.BindGeneration(generationID, nil)
	if err != nil {
		return "", nil, err
	}
	if predicate.Relations != 0 || compiled.Query.Filters.CollapseDuplicates {
		return "", nil, CompileExpressionError(
			0, len(compiled.Query.Text), "compiled query requires matched population bindings",
		)
	}
	return BindCompiledRead(predicate.SQL, compiled.Postgres), predicate.Args, nil
}

func (compiled CompiledQuery) BindGeneration(generationID string, profileFingerprint *string) (CompiledQueryFragment, error) {
	predicate := JoinCompiledFragments([]CompiledQueryFragment{{
		SQL: `n.kind='file' AND n.trashed_at IS NULL AND cv.node_id=n.id AND cv.version_id=n.current_version_id`,
	}, compiled.Predicate}, ` AND `)
	args := make([]any, len(predicate.Args))
	for index, arg := range predicate.Args {
		switch arg.(type) {
		case CompiledGenerationArgument:
			args[index] = generationID
		case CompiledProfileArgument:
			args[index] = profileFingerprint
		case CompiledSuggestionArgument:
			args[index] = !compiled.WithoutSuggestion
		default:
			args[index] = arg
		}
	}
	if len(predicate.SQL) > MaxCompiledQuerySQL || len(args) > MaxCompiledQueryArgs {
		return CompiledQueryFragment{}, CompileExpressionError(
			0, len(compiled.Query.Text), "compiled query exceeds 256 KiB or 4096 arguments",
		)
	}
	predicate.Args = args
	return predicate, nil
}

func CompiledLiveCurrentPredicate() CompiledQueryFragment {
	return CompiledQueryFragment{
		SQL: `n.kind='file' AND n.trashed_at IS NULL AND cv.node_id=n.id AND cv.version_id=n.current_version_id`,
	}
}

func JoinCompiledFragments(parts []CompiledQueryFragment, operator string) CompiledQueryFragment {
	var sqlParts []string
	var args []any
	var relations compiledQueryRelations
	var lexical []LexicalOperand
	var collapsedSaved bool
	for _, part := range parts {
		if part.SQL == "" {
			continue
		}
		sqlParts = append(sqlParts, `(`+part.SQL+`)`)
		args = append(args, part.Args...)
		relations |= part.Relations
		lexical = append(lexical, part.Lexical...)
		collapsedSaved = collapsedSaved || part.CollapsedSaved
	}
	return CompiledQueryFragment{SQL: strings.Join(sqlParts, operator), Args: args, Relations: relations, Lexical: lexical, CollapsedSaved: collapsedSaved}
}

func CompileExpressionError(start, end int, message string) *query.ExpressionError {
	return &query.ExpressionError{Offset: start, End: end, Message: message}
}
