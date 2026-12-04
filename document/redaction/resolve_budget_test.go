package redaction

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResolverBoundsFragmentedKeepComplement(t *testing.T) {
	const (
		workLimit = 4_000
		count     = 50
	)
	frame := strings.Repeat("d", 64)
	m := TextMap{
		Contract: "aligned-text/v1", PDFSHA256: strings.Repeat("a", 64), EvidenceSHA256: strings.Repeat("b", 64),
		Text: strings.Repeat("A", count), Pages: []Page{{Number: 1, FrameSHA256: frame, Width: count * 1000, Height: 1000, Span: Span{Start: 0, End: count}}},
		Atoms: make([]Atom, count), Units: []Unit{{ID: "all", Kind: "paragraph", Spans: []Span{{Start: 0, End: count}}}},
	}
	for index := range count {
		m.Atoms[index] = Atom{Span: Span{Start: int64(index), End: int64(index + 1)}, Boxes: []Box{{
			Page: 1, FrameSHA256: frame, X0: int64(index*1000 + 100), X1: int64(index*1000 + 200), Y1: 100,
		}}}
	}
	m = sealInternalMap(t, m)
	keep := internalKeepDecision(1, Selector{Kind: "paragraph", MapSHA256: m.SHA256, UnitID: "all"})
	_, err := resolveWithWorkLimit(m, "keep_selected", []Decision{keep}, internalTestRecipe(), workLimit)
	requireInternalProblem(t, err, "render_limit")
}

func TestResolverSharesWorkBudgetAcrossRepeatedRectangleSweeps(t *testing.T) {
	// Each sweep performs count * (2*count-1) rectangle comparisons plus sort
	// and merge charges: one sweep fits workLimit, while two sweeps exceed it.
	const (
		workLimit = 18_000
		count     = 60
	)
	frame := strings.Repeat("d", 64)
	m := sealInternalMap(t, TextMap{
		Contract: "aligned-text/v1", PDFSHA256: strings.Repeat("a", 64), EvidenceSHA256: strings.Repeat("b", 64),
		Pages: []Page{{Number: 1, FrameSHA256: frame, Width: count*100 + 100, Height: 1000}},
	})
	boxes := make([]Box, count)
	for index := range count {
		boxes[index] = Box{
			Page: 1, FrameSHA256: frame, X0: int64(index * 100), X1: int64(index*100 + 50), Y1: 100,
		}
	}
	selector := Selector{Kind: "rectangle", MapSHA256: m.SHA256, Boxes: boxes}
	first := internalKeepDecision(1, selector)
	second := internalKeepDecision(2, selector)

	_, err := resolveWithWorkLimit(m, "redact_selected", []Decision{first}, internalTestRecipe(), workLimit)
	require.NoError(t, err, "one rectangle sweep remains within the operation budget")

	_, err = resolveWithWorkLimit(m, "redact_selected", []Decision{first, second}, internalTestRecipe(), workLimit)
	requireInternalProblem(t, err, "render_limit")
}

func TestResolverAcceptsLargeGridAtomSelectionsWithinLinearBudget(t *testing.T) {
	// 200 adjacent grid atoms merge cleanly within workLimit (matching the
	// 2*N^2 union preflight margin of 4,000 atoms against maxResolveWork).
	const (
		workLimit = 100_000
		columns   = 20
		rows      = 10
		count     = columns * rows
	)
	frame := strings.Repeat("d", 64)
	m := TextMap{
		Contract: "aligned-text/v1", PDFSHA256: strings.Repeat("a", 64), EvidenceSHA256: strings.Repeat("b", 64),
		Text: strings.Repeat("A", count), Pages: []Page{{
			Number: 1, FrameSHA256: frame, Width: columns * 500, Height: rows * 500, Span: Span{Start: 0, End: count},
		}}, Atoms: make([]Atom, count),
	}
	for index := range count {
		x, y := int64(index%columns*500), int64(index/columns*500)
		m.Atoms[index] = Atom{Span: Span{Start: int64(index), End: int64(index + 1)}, Boxes: []Box{{
			Page: 1, FrameSHA256: frame, X0: x, Y0: y, X1: x + 500, Y1: y + 500,
		}}}
	}
	m = sealInternalMap(t, m)
	for _, selector := range []Selector{
		{Kind: "text", MapSHA256: m.SHA256, Span: &Span{Start: 0, End: count}},
		{Kind: "page", MapSHA256: m.SHA256, Pages: []int{1}},
	} {
		for _, mode := range []string{"keep_selected", "redact_selected"} {
			t.Run(selector.Kind+"/"+mode, func(t *testing.T) {
				plan, err := resolveWithWorkLimit(m, mode, []Decision{internalKeepDecision(1, selector)}, internalTestRecipe(), workLimit)
				require.NoError(t, err, "an ordinary grid keep must fit the operation budget")
				text, err := Text(plan)
				require.NoError(t, err)
				require.Equal(t, strings.Repeat("A", count)+"\f", string(text))
				require.Empty(t, plan.Removed)
				require.Empty(t, plan.RedactBoxes)
			})
		}
	}
}

func internalKeepDecision(index int, selector Selector) Decision {
	return Decision{
		ID:       fmt.Sprintf("%08x-0000-4000-8000-%012x", index, index),
		MemberID: "22222222-2222-4222-8222-222222222222", Action: "keep", Selector: selector,
	}
}

func internalTestRecipe() Recipe {
	return qualifiedRecipeAtDPI(300, "docbank-fresh-objects/v3")
}

func sealInternalMap(t *testing.T, m TextMap) TextMap {
	t.Helper()
	m = NormalizeTextMap(m)
	_, digest, err := CanonicalTextMap(m)
	require.NoError(t, err)
	m.SHA256 = digest
	require.NoError(t, ValidateMap(m))
	return m
}

func requireInternalProblem(t *testing.T, err error, code string) {
	t.Helper()
	var problem *Problem
	require.ErrorAs(t, err, &problem, "error %v is not a redaction problem", err)
	require.Equal(t, code, problem.Code)
}
