package querystore

import (
	"context"
	"fmt"
	"strings"

	"cloud.google.com/go/civil"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/query"
)

type safeDocumentDateSearchKey struct{}

// WithSafeDocumentDateSearch excludes sensitive date evidence from searches.
func WithSafeDocumentDateSearch(ctx context.Context) context.Context {
	return context.WithValue(ctx, safeDocumentDateSearchKey{}, true)
}

func documentDateSortExpression(safe bool) string {
	disclosure := "full"
	if safe {
		disclosure = "safe"
	}
	return `(SELECT k.axis_key FROM document_event_heads h JOIN document_event_generations g ON g.generation_id=h.generation_id JOIN document_event_attempts a ON a.content_version_id=h.content_version_id LEFT JOIN document_event_dirty d ON d.content_version_id=h.content_version_id JOIN document_event_primaries p ON p.generation_id=h.generation_id JOIN document_events k ON k.generation_id=p.generation_id AND k.event_id=p.event_id WHERE h.content_version_id=cv.version_id AND p.scope_class='vault' AND p.disclosure='` + disclosure + `' AND ` + DocumentEventFreshIndexedSQL("a", "d", "h", "g", "?", "?", "?") + `)`
}

func datePrecisionGroup(values []string) [][]string {
	if len(values) == 0 {
		return nil
	}
	return [][]string{values}
}

type dateScope struct {
	ranges          [][2]string
	rangePositions  []*query.Expression
	kinds           []string
	precisionGroups [][]string
}

func (scope *dateScope) add(field, value string) error {
	switch field {
	case "date":
		from, to, err := query.ParseDocumentDate(value)
		if err != nil {
			return err
		}
		scope.ranges = append(scope.ranges, [2]string{from, to})
		scope.rangePositions = append(scope.rangePositions, nil)
	case "date_kind":
		if !document.ValidDateKind(document.DateKind(value)) {
			return fmt.Errorf("unknown date kind %q", value)
		}
		scope.kinds = append(scope.kinds, value)
	case "date_precision":
		if !query.ValidDocumentDatePrecision(value) {
			return fmt.Errorf("unknown date precision %q", value)
		}
		scope.precisionGroups = append(scope.precisionGroups, []string{value})
	}
	return nil
}

func (c QueryCompiler) compileDateScope(expression *query.ResolvedExpression, filter *query.DocumentDateFilter) (photostore.CompiledQueryFragment, error) {
	var scope dateScope
	if filter != nil {
		scope.ranges = append(scope.ranges, [2]string{filter.From, filter.To})
		scope.rangePositions = append(scope.rangePositions, nil)
		scope.kinds = append(scope.kinds, filter.Kinds...)
		if len(filter.Precisions) > 0 {
			scope.precisionGroups = append(scope.precisionGroups, filter.Precisions)
		}
	}
	var parts []photostore.CompiledQueryFragment
	var collect func(*query.ResolvedExpression) error
	collect = func(node *query.ResolvedExpression) error {
		if node.Syntax.Kind == query.ExpressionAnd {
			for _, child := range node.Children {
				if err := collect(child); err != nil {
					return err
				}
			}
			return nil
		}
		if !c.pdfOnly && node.Syntax.Kind == query.ExpressionField && query.IsDocumentDateField(node.Syntax.Field) {
			if len(node.Children) != 1 || (node.Children[0].Syntax.Kind != query.ExpressionTerm && node.Children[0].Syntax.Kind != query.ExpressionPhrase) || node.Children[0].Syntax.Prefix {
				return photostore.CompileExpressionError(node.Syntax.Start, node.Syntax.End, "date operand must be a single value")
			}
			if err := scope.add(node.Syntax.Field, node.Children[0].Syntax.Value); err != nil {
				return &query.ExpressionError{Offset: node.Syntax.Start, End: node.Syntax.End, Message: err.Error(), Cause: err}
			}
			if node.Syntax.Field == "date" {
				scope.rangePositions[len(scope.rangePositions)-1] = node.Syntax
			}
			return nil
		}
		part, err := c.compileResolvedExpression(node, "")
		if err != nil {
			return err
		}
		parts = append(parts, part)
		return nil
	}
	if err := collect(expression); err != nil {
		return photostore.CompiledQueryFragment{}, err
	}
	if len(scope.ranges) > 0 || len(scope.kinds) > 0 || len(scope.precisionGroups) > 0 {
		part, err := c.compileDatePredicate(scope)
		if err != nil {
			return photostore.CompiledQueryFragment{}, err
		}
		parts = append(parts, part)
	}
	return photostore.JoinCompiledFragments(parts, ` AND `), nil
}

func (c QueryCompiler) compileDatePredicate(scope dateScope) (photostore.CompiledQueryFragment, error) {
	zone := c.dateZone
	loc, err := query.LoadZone(zone)
	if err != nil {
		return photostore.CompiledQueryFragment{}, &query.DateError{Code: "invalid_timezone", Err: err}
	}
	predicates := []string{"k.event_id IS NOT NULL"}
	var args []any
	if !c.fullDisclosure {
		predicates = append(predicates, "k.sensitive=0 AND NOT EXISTS (SELECT 1 FROM document_event_actors actor WHERE actor.generation_id=k.generation_id AND actor.event_id=k.event_id AND actor.sensitive=1)")
	}
	if len(scope.kinds) == 0 && len(scope.ranges) > 0 {
		if c.fullDisclosure {
			predicates = append(predicates, "EXISTS (SELECT 1 FROM document_event_primaries p WHERE p.generation_id=k.generation_id AND p.event_id=k.event_id AND p.scope_class='vault' AND p.disclosure='full')")
		} else {
			predicates = append(predicates, "EXISTS (SELECT 1 FROM document_event_primaries p WHERE p.generation_id=k.generation_id AND p.event_id=k.event_id AND p.scope_class='vault' AND p.disclosure='safe')")
		}
	}
	if len(scope.kinds) > 0 {
		var tests []string
		for _, kind := range scope.kinds {
			tests = append(tests, "k.date_kind=?")
			args = append(args, kind)
		}
		predicates = append(predicates, "("+strings.Join(tests, " OR ")+")")
	}
	for _, group := range scope.precisionGroups {
		var alternatives []string
		for _, precision := range group {
			switch precision {
			case "exact":
				alternatives = append(alternatives, "k.precision IN ('hour','minute','second','fraction')")
			case "day":
				alternatives = append(alternatives, "k.precision='date'")
			case "coarse":
				alternatives = append(alternatives, "k.precision IN ('year','month')")
			}
		}
		predicates = append(predicates, "("+strings.Join(alternatives, " OR ")+")")
	}

	var commonFrom, commonTo, commonStart, commonEnd string
	for index, r := range scope.ranges {
		from, _ := civil.ParseDate(r[0])
		to, _ := civil.ParseDate(r[1])
		start, end, err := query.RangeBounds(from, to, loc)
		if err != nil {
			dateErr := &query.DateError{Code: "date_not_in_zone", Err: err}
			if index < len(scope.rangePositions) && scope.rangePositions[index] != nil {
				pos := scope.rangePositions[index]
				return photostore.CompiledQueryFragment{}, &query.ExpressionError{Offset: pos.Start, End: pos.End, Message: dateErr.Error(), Cause: dateErr}
			}
			return photostore.CompiledQueryFragment{}, dateErr
		}
		startKey, err := document.EventInstantUTCKey(start)
		if err != nil {
			return photostore.CompiledQueryFragment{}, dateBoundaryError(err, scope, index)
		}
		endKey, err := document.EventInstantUTCKey(end)
		if err != nil {
			return photostore.CompiledQueryFragment{}, dateBoundaryError(err, scope, index)
		}
		if commonFrom == "" || r[0] > commonFrom {
			commonFrom, commonStart = r[0], startKey
		}
		if commonTo == "" || r[1] < commonTo {
			commonTo, commonEnd = r[1], endKey
		}
	}
	if commonFrom != "" && commonFrom > commonTo {
		predicates = append(predicates, "1=0")
	} else if commonFrom != "" {
		source, endSource := "k.source_key", "ending.source_key"
		start, end := ".start", ".end"
		position := "instr"
		calendarPattern := "%/calendar.event.e______.start%"
		if c.postgres {
			source, endSource = "encode(k.source_key,'hex')", "encode(ending.source_key,'hex')"
			start, end = "2e7374617274", "2e656e64"
			position = "strpos"
			calendarPattern = "%2f63616c656e6461722e6576656e742e65____________2e7374617274%"
		}
		startPos := position + `(` + source + `,'` + start + `')`
		endPos := position + `(` + endSource + `,'` + end + `')`
		sibling := source + ` LIKE '` + calendarPattern + `' AND ` + startPos + `>0 AND ` + endPos + `>0 AND substr(` + source + `,1,` + startPos + `-1)=substr(` + endSource + `,1,` + endPos + `-1)`
		if !c.fullDisclosure {
			sibling += ` AND ending.sensitive=0 AND NOT EXISTS (SELECT 1 FROM document_event_actors actor WHERE actor.generation_id=ending.generation_id AND actor.event_id=ending.event_id AND actor.sensitive=1)`
		}
		predicates = append(predicates, `((k.utc_key IS NOT NULL AND k.utc_key>=? AND k.utc_key<?) OR
			(k.utc_key IS NULL AND k.precision NOT IN ('year','month') AND substr(k.date_value,1,10)<=? AND substr(k.date_value,1,10)>=?) OR
			(k.date_kind='started' AND k.precision='date' AND k.date_value<=? AND EXISTS (SELECT 1 FROM document_events ending WHERE ending.generation_id=k.generation_id AND ending.date_kind='ended' AND ending.precision='date' AND `+sibling+` AND ending.date_value>?)) OR
			(k.precision='month' AND substr(k.date_value,1,7)>=? AND substr(k.date_value,1,7)<=?) OR
			(k.precision='year' AND substr(k.date_value,1,4)>=? AND substr(k.date_value,1,4)<=?))`)
		args = append(args, commonStart, commonEnd, commonTo, commonFrom, commonTo, commonFrom, commonFrom[:7], commonTo[:7], commonFrom[:4], commonTo[:4])
	}
	args = append(args, c.eventState.InputEpoch, c.eventState.ContractVersion, c.eventState.DeriverFingerprint)
	return photostore.CompiledQueryFragment{SQL: `(SELECT MAX(CASE WHEN ` + strings.Join(predicates, " AND ") + ` THEN 1 ELSE 0 END)=1 FROM document_event_heads h JOIN document_event_generations g ON g.generation_id=h.generation_id JOIN document_event_attempts a ON a.content_version_id=h.content_version_id LEFT JOIN document_event_dirty d ON d.content_version_id=h.content_version_id LEFT JOIN document_events k ON k.generation_id=h.generation_id WHERE h.content_version_id=cv.version_id AND ` + DocumentEventFreshIndexedSQL("a", "d", "h", "g", "?", "?", "?") + `)`, Args: args}, nil
}

func dateBoundaryError(err error, scope dateScope, index int) error {
	dateErr := &query.DateError{Code: "invalid_date", Err: err}
	if index < len(scope.rangePositions) && scope.rangePositions[index] != nil {
		pos := scope.rangePositions[index]
		return &query.ExpressionError{Offset: pos.Start, End: pos.End, Message: dateErr.Error(), Cause: dateErr}
	}
	return dateErr
}
