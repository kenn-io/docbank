package querystore

import (
	"context"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/query"
)

func photoSearchEligible(compiled photostore.CompiledQuery) bool {
	return !compiled.Postgres && compiled.Query.Text != "" && !photoXMPQueueRestricted(compiled.Query)
}

func PhotoSearchUnpicked(value query.Query) query.Query {
	if value.Filters.CollapseDuplicates {
		return value
	}
	for _, dimension := range photoFacetDimensions {
		value = QueryWithoutSnapshotFacet(value, dimension)
	}
	return value
}

func photoSearchRemainder(ctx context.Context, q corestore.MetadataQuerier, value query.Query, applied query.Filters, hidden bool, generation string, coverage photostore.CoverageSelection) (photostore.CompiledQueryFragment, error) {
	value.Text = ""
	value.Filters = filtersNotIn(value.Filters, applied)
	displayOnly := photostore.PhotoFiltersDisplayOnly(value)
	compiled, err := (QueryCompiler{PhotoDisplayMetadata: true, PhotoMetadataSet: true, photoDisplayNode: displayOnly, photoHidden: hidden}).Compile(ctx, value, QueryResolver{Q: q})
	if err != nil {
		return photostore.CompiledQueryFragment{}, err
	}
	return photoFacetMatch(compiled, displayOnly, generation, coverage)
}

func photoFacetMatch(compiled photostore.CompiledQuery, displayOnly bool, generation string, coverage photostore.CoverageSelection) (photostore.CompiledQueryFragment, error) {
	if displayOnly {
		match := compiled.Predicate
		if match.SQL == "" {
			match = trueCompiledFragment()
		}
		return photostore.WithPhotoCaptureSeek(match, compiled), nil
	}
	return photostore.PhotoBrowseMatch(compiled, generation, coverage)
}

func photoSearchRankKey(compiled photostore.CompiledQuery, generation string, coverage photostore.CoverageSelection, suggestions bool) ([32]byte, error) {
	return photostore.PhotoSearchKey(struct {
		Kind                string
		Query               query.Query
		Generation          string
		Coverage            photostore.CoverageSelection
		Hidden, Suggestions bool
	}{"rank", PhotoSearchUnpicked(compiled.Query), generation, coverage, compiled.PhotoHidden, suggestions})
}

func PhotoSearchRankPopulation(ctx context.Context, q corestore.MetadataQuerier, compiled photostore.CompiledQuery, generation string, coverage photostore.CoverageSelection, read *photostore.PhotoSearchRead, suggestions bool) (photostore.CompiledQueryFragment, error) {
	unpicked := PhotoSearchUnpicked(compiled.Query)
	base, err := (QueryCompiler{PhotoDisplayMetadata: true, photoHidden: compiled.PhotoHidden}).Compile(ctx, unpicked, QueryResolver{Q: q})
	if err != nil {
		return photostore.CompiledQueryFragment{}, err
	}
	var profile *string
	if coverage.Configuration == photostore.PhotoBrowseConfiguredCoverage {
		profile = &coverage.ProfileFingerprint
	}
	var population photostore.CompiledQueryFragment
	if base.Query.Filters.CollapseDuplicates {
		population, err = photostore.PhotoBrowsePopulation(base, generation, coverage)
	} else {
		population, err = photostore.MatchedPopulation(base, generation, profile)
	}
	if err != nil {
		return photostore.CompiledQueryFragment{}, err
	}
	matched, args, err := photostore.BindQueryPopulation(population, coverage, generation)
	if err != nil {
		return photostore.CompiledQueryFragment{}, err
	}
	names, content := photostore.PhotoTextOperands(base)
	plainCTE, plainJoin, plainValue := "", "", "1"
	if suggestions && content != "" {
		withoutSuggestion := base
		withoutSuggestion.WithoutSuggestion = true
		plain, err := photostore.PhotoBrowsePopulation(withoutSuggestion, generation, coverage)
		if err != nil {
			return photostore.CompiledQueryFragment{}, err
		}
		plainSQL, plainArgs, err := photostore.BindQueryPopulation(plain, coverage, generation)
		if err != nil {
			return photostore.CompiledQueryFragment{}, err
		}
		plainCTE = `, plain AS MATERIALIZED (SELECT DISTINCT pf.asset_id FROM (` + plainSQL + `) p JOIN photo_files pf ON pf.node_id=p.node_id)`
		plainJoin = ` LEFT JOIN photo_files pm ON pm.node_id=matched.node_id LEFT JOIN plain ON plain.asset_id=pm.asset_id`
		plainValue = `plain.asset_id IS NOT NULL`
		args = append(args, plainArgs...)
	}
	candidates := "SELECT 0 node_id,0 tier,0.0 score WHERE 0"
	if names != "" {
		candidate := photostore.PhotoSearchCandidates(names, content, generation, profile)
		candidates = candidate.SQL
		args = append(args, candidate.Args...)
	}
	statement := `WITH matched AS MATERIALIZED (` + matched + `)` + plainCTE + `, candidates AS MATERIALIZED (` + candidates + `) SELECT json_group_array(json_array(matched.node_id,candidates.tier,CASE WHEN candidates.score IS NULL THEN NULL ELSE json(printf('%!.17g',candidates.score)) END,` + plainValue + `)) FROM matched LEFT JOIN candidates ON candidates.node_id=matched.node_id` + plainJoin
	key, err := photoSearchRankKey(compiled, generation, coverage, suggestions)
	if err != nil {
		return photostore.CompiledQueryFragment{}, err
	}
	listed, hit := read.Lookup(key)
	if !hit {
		if err := q.QueryRowContext(ctx, statement, args...).Scan(&listed); err != nil {
			return photostore.CompiledQueryFragment{}, err
		}
		read.Remember(key, listed)
	}
	_, assetKey, hit, err := LookupPhotoSearchMatch(ctx, q, unpicked, compiled.PhotoHidden, generation, coverage, read)
	if err != nil {
		return photostore.CompiledQueryFragment{}, err
	}
	if !hit {
		var assets string
		statement := `SELECT json_group_array(a.rowid) FROM ` + photostore.PhotoJoins(photostore.PhotoBrowseScopeFrom, false) + ` WHERE ` + photostore.PhotoBrowseLiveDisplay + ` AND ` + photostore.PhotoVisibilityPredicate(compiled.PhotoHidden) + ` AND a.asset_id IN (SELECT pf.asset_id FROM json_each(?) j JOIN photo_files pf ON pf.node_id=json_extract(j.value,'$[0]'))`
		if err := q.QueryRowContext(ctx, statement, listed).Scan(&assets); err != nil {
			return photostore.CompiledQueryFragment{}, err
		}
		read.Remember(assetKey, assets)
	}
	value := compiled.Query
	value.Text = ""
	value.Filters = filtersNotIn(value.Filters, unpicked.Filters)
	remaining, err := (QueryCompiler{PhotoDisplayMetadata: true, PhotoMetadataSet: true, photoHidden: compiled.PhotoHidden}).Compile(ctx, value, QueryResolver{Q: q})
	if err != nil {
		return photostore.CompiledQueryFragment{}, err
	}
	predicate, err := remaining.BindGeneration(generation, profile)
	if err != nil {
		return photostore.CompiledQueryFragment{}, err
	}
	if seek, seekArgs := photostore.PhotoCaptureSeekRange(compiled); seek != "" {
		seek = `n.id IN (SELECT member.node_id FROM photo_timeline pl JOIN photo_assets pa ON pa.display_file_id=pl.file_id JOIN photo_files member ON member.asset_id=pa.asset_id WHERE ` + seek + `)`
		predicate = photostore.JoinCompiledFragments([]photostore.CompiledQueryFragment{{SQL: seek, Args: seekArgs}, predicate}, ` AND `)
	}
	predicate = photostore.JoinCompiledFragments([]photostore.CompiledQueryFragment{photostore.CompiledLiveCurrentPredicate(), predicate}, ` AND `)
	return photostore.CompiledQueryFragment{
		SQL:  `SELECT n.id node_id,cv.version_id content_version_id,json_extract(j.value,'$[1]') tier,json_extract(j.value,'$[2]') score,json_extract(j.value,'$[3]') plain FROM json_each(?) j CROSS JOIN nodes n ON n.id=json_extract(j.value,'$[0]') JOIN content_versions cv ON cv.node_id=n.id WHERE ` + predicate.SQL,
		Args: append([]any{listed}, predicate.Args...), Relations: predicate.Relations,
	}, nil
}
