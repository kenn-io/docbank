package store

import (
	"context"
	"encoding/json/v2"
	"slices"

	"go.kenn.io/docbank/internal/query"
)

type photoFacetMemoValue struct {
	Dimension                        string
	Counts                           map[string]int64
	Labels                           map[string]string
	Total, Missing, Bytes, Projected int64
	Reason                           string
}

func photoFacetKey(options snapshotMaterializeOptions, compiled CompiledQuery, coverage CoverageSelection, dimensions []string, group bool) ([32]byte, error) {
	filters := queryWithoutSnapshotFacet(compiled.Query, dimensions[0]).Filters
	filters = filtersNotIn(filters, options.SearchFilters)
	kind := "facet-dim"
	if group {
		kind = "facet"
	}
	return photoSearchKey(struct {
		Kind                   string
		Search                 [32]byte
		Dimensions             []string
		Filters                query.Filters
		Hidden                 bool
		Coverage               CoverageSelection
		MemberLimit, ByteLimit int64
	}{kind, options.SearchKey, dimensions, filters, compiled.photoHidden, coverage, options.FacetMemberLimit, options.MaxSerializedBytes})
}

func photoFacetMemoLoad(ctx context.Context, q metadataQuerier, compiled CompiledQuery, coverage CoverageSelection, dimensions []string, options snapshotMaterializeOptions) ([]SnapshotFacet, bool, error) {
	if options.SearchRead == nil {
		return nil, false, nil
	}
	key, err := photoFacetKey(options, compiled, coverage, dimensions, true)
	if err != nil {
		return nil, false, err
	}
	var stored []photoFacetMemoValue
	if encoded, ok := options.SearchRead.lookup(key); ok {
		if err := json.Unmarshal([]byte(encoded), &stored); err != nil {
			return nil, false, err
		}
	} else {
		var bytes, assets, projected int64
		for _, dimension := range dimensions {
			key, err := photoFacetKey(options, compiled, coverage, []string{dimension}, false)
			if err != nil {
				return nil, false, err
			}
			encoded, ok := options.SearchRead.lookup(key)
			if !ok {
				return nil, false, nil
			}
			var value photoFacetMemoValue
			if err := json.Unmarshal([]byte(encoded), &value); err != nil {
				return nil, false, err
			}
			stored = append(stored, value)
			bytes += value.Bytes
			assets = max(assets, value.Total)
			projected += value.Projected
		}
		if !slices.Contains(dimensions, compiledSetField) {
			bytes += 36 * assets
			projected = assets
		}
		reason := ""
		if projected > options.FacetMemberLimit {
			reason = "member_budget_exceeded"
		}
		if bytes > options.MaxSerializedBytes {
			reason = "byte_budget_exceeded"
		}
		if reason != "" {
			for i := range stored {
				stored[i].Reason = reason
			}
		}
	}
	facets := make([]SnapshotFacet, 0, len(stored))
	for _, value := range stored {
		if value.Reason != "" {
			facets = append(facets, unavailableSnapshotFacet(value.Dimension, value.Reason))
			continue
		}
		observation := snapshotFacetObservation{counts: value.Counts, labels: value.Labels, total: value.Total, missing: value.Missing}
		facet, err := finishSnapshotFacet(ctx, q, compiled.Query, value.Dimension, observation)
		if err != nil {
			return nil, false, err
		}
		facets = append(facets, facet)
	}
	return facets, true, nil
}

func photoFacetMemoStore(ctx context.Context, compiled CompiledQuery, coverage CoverageSelection, dimensions []string, options snapshotMaterializeOptions, observations map[string]*snapshotFacetAccumulator, charges map[string]int64, projected int64, reason string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if options.SearchRead == nil {
		return nil
	}
	values := make([]photoFacetMemoValue, 0, len(dimensions))
	for _, dimension := range dimensions {
		observation := observations[dimension]
		value := photoFacetMemoValue{Dimension: dimension, Counts: observation.counts, Labels: observation.labels, Total: observation.total, Missing: observation.missing, Bytes: charges[dimension], Projected: projected, Reason: reason}
		if observation.limited && value.Reason == "" {
			value.Reason = "member_budget_exceeded"
		}
		values = append(values, value)
		if value.Reason == "" {
			key, err := photoFacetKey(options, compiled, coverage, []string{dimension}, false)
			if err != nil {
				return err
			}
			encoded, err := json.Marshal(value)
			if err != nil {
				return err
			}
			options.SearchRead.remember(key, string(encoded))
		}
	}
	key, err := photoFacetKey(options, compiled, coverage, dimensions, true)
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return err
	}
	options.SearchRead.remember(key, string(encoded))
	return nil
}
