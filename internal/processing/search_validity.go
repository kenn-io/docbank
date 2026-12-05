package processing

import (
	"cmp"
	"context"
	"slices"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/retrieval"
	"go.kenn.io/docbank/internal/store"
)

func (service *Service) resolveValidity(ctx context.Context, results []retrieval.Result, scope store.SearchOptions, asOf string) ([]retrieval.Result, error) {
	ids := make([]int64, len(results))
	for i, r := range results {
		ids[i] = r.Document.NodeID
	}
	declarations, err := service.catalog.SearchResultValidity(ctx, scope, ids)
	if err != nil {
		return nil, err
	}
	kept := results[:0]
	for i := range results {
		r := &results[i]
		if _, ok := declarations[r.Document.NodeID]; !ok {
			continue
		}
		kept = append(kept, *r)
		r = &kept[len(kept)-1]
		r.Validity = nil
		n := declarations[r.Document.NodeID]
		if !n.Declared {
			continue
		}
		starts := make([]document.SuccessorStart, len(n.Successors))
		for j, next := range n.Successors {
			starts[j] = document.SuccessorStart{From: next.EffectiveFrom}
		}
		state, _ := document.EvaluateValidity(asOf, n.Window, starts)
		v := &retrieval.ResultValidity{State: state, EffectiveFrom: n.Window.From, EffectiveTo: n.Window.To, SupersededBy: []retrieval.ValiditySuccessor{}}
		if state != document.ValidityCurrent {
			for _, next := range n.Successors {
				if document.SuccessorApplies(asOf, n.Window, document.SuccessorStart{From: next.EffectiveFrom}) {
					v.SupersededBy = append(v.SupersededBy, retrieval.ValiditySuccessor{NodeID: next.NodeID, Path: next.Path, EffectiveFrom: next.EffectiveFrom})
				}
			}
		}
		r.Validity = v
	}
	outdated := func(r retrieval.Result) int {
		if r.Validity != nil && r.Validity.State != document.ValidityCurrent {
			return 1
		}
		return 0
	}
	slices.SortStableFunc(kept, func(a, b retrieval.Result) int { return cmp.Compare(outdated(a), outdated(b)) })
	for i := range kept {
		kept[i].Rank = i + 1
	}
	return kept, nil
}

func (service *Service) applyValidity(ctx context.Context, report *retrieval.Report, scope store.SearchOptions, asOf string) error {
	results, err := service.resolveValidity(ctx, report.Results, scope, asOf)
	if err != nil {
		return err
	}
	if len(results) != len(report.Results) {
		report.Truncated = true
	}
	report.Results = results
	return nil
}
