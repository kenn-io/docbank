package querystore

import (
	"context"
	"encoding/json/v2"
	"slices"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/query"
)

func photoFacetKey(options SnapshotMaterializeOptions, compiled photostore.CompiledQuery, coverage photostore.CoverageSelection, dimension string) ([32]byte, error) {
	filters := QueryWithoutSnapshotFacet(compiled.Query, dimension).Filters
	filters = filtersNotIn(filters, options.SearchFilters)
	return photostore.PhotoSearchKey(struct {
		Kind                   string
		Search                 [32]byte
		Dimension              string
		Filters                query.Filters
		Hidden                 bool
		Coverage               photostore.CoverageSelection
		MemberLimit, ByteLimit int64
	}{"facet-dim", options.SearchKey, dimension, filters, compiled.PhotoHidden, coverage, options.FacetMemberLimit, options.MaxSerializedBytes})
}

func PhotoFacetMemoLoad(ctx context.Context, q corestore.MetadataQuerier, compiled photostore.CompiledQuery, coverage photostore.CoverageSelection, dimensions []string, options SnapshotMaterializeOptions) ([]photostore.SnapshotFacet, bool, error) {
	if options.SearchRead == nil {
		return nil, false, nil
	}
	var stored []photostore.PhotoFacetMemoValue
	var bytes, assets, projected int64
	for _, dimension := range dimensions {
		key, err := photoFacetKey(options, compiled, coverage, dimension)
		if err != nil {
			return nil, false, err
		}
		encoded, ok := options.SearchRead.Lookup(key)
		if !ok {
			return nil, false, nil
		}
		var value photostore.PhotoFacetMemoValue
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
	facets := make([]photostore.SnapshotFacet, 0, len(stored))
	for _, value := range stored {
		if reason != "" {
			facets = append(facets, unavailableSnapshotFacet(value.Dimension, reason))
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

func photoFacetMemoStore(ctx context.Context, compiled photostore.CompiledQuery, coverage photostore.CoverageSelection, dimensions []string, options SnapshotMaterializeOptions, observations map[string]*snapshotFacetAccumulator, charges map[string]int64, projected int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if options.SearchRead == nil {
		return nil
	}
	for _, dimension := range dimensions {
		observation := observations[dimension]
		if observation.limited {
			return nil
		}
	}
	for _, dimension := range dimensions {
		observation := observations[dimension]
		value := photostore.PhotoFacetMemoValue{Dimension: dimension, Counts: observation.counts, Labels: observation.labels, Total: observation.total, Missing: observation.missing, Bytes: charges[dimension]}
		if dimension == compiledSetField {
			value.Projected = projected
		}
		key, err := photoFacetKey(options, compiled, coverage, dimension)
		if err != nil {
			return err
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return err
		}
		options.SearchRead.Remember(key, string(encoded))
	}
	return nil
}
