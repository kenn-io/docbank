package querystore

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/query"
)

// ListPhotoAssets projects complete matching members into one row per included asset.
// The first page counts matching assets; continuations retain that total while
// reading current rows in live order.
func (s *Query) ListPhotoAssets(
	ctx context.Context, request photostore.PhotoBrowseRequest, boundary *photostore.PhotoBrowsePosition,
) (photostore.PhotoBrowsePage, error) {
	request, err := normalizePhotoBrowseRequest(request)
	if err != nil {
		return photostore.PhotoBrowsePage{}, err
	}
	dimensions, coverage := request.Facets, request.Coverage
	postgres := s.PostgresSchema != ""
	var page photostore.PhotoBrowsePage
	revision, idle := s.WriteStamp()
	err = s.WithLexicalGenerationRead(ctx, func(q corestore.MetadataQuerier, generation processingstore.LexicalGeneration) error {
		read := s.PhotoSearchRead(revision, idle)
		if request.Hidden {
			if _, err := s.HiddenSession(ctx, q); err != nil {
				return err
			}
		}
		compiled, err := (QueryCompiler{PhotoDisplayMetadata: true, photoHidden: request.Hidden}).Compile(
			ctx, request.Query, QueryResolver{Q: q, Postgres: postgres})
		if err != nil {
			return err
		}
		for _, operand := range compiled.Predicate.Lexical {
			if !operand.Negated {
				page.RelevanceAvailable = true
				break
			}
		}
		settings, err := photostore.PhotoSettingsTx(ctx, q)
		if err != nil {
			return err
		}
		page.BurstGapSeconds = settings.BurstGapSeconds
		sortField := compiled.Query.Sort.Field
		stackSort := sortField == "capture_time" && request.Stacks
		cursorGap := 0
		if stackSort {
			cursorGap = settings.BurstGapSeconds
		}
		if err := photostore.ValidatePhotoQuerySort(compiled.Query); err != nil {
			return err
		}
		if sortField == "relevance" && boundary != nil {
			return corestore.ErrInvalidPhotoCursor
		}
		from, sortKey, ok := photostore.PhotoBrowseOrderForBackend(sortField, postgres)
		if !ok && sortField != "relevance" {
			return fmt.Errorf("%w: unsupported sort", corestore.ErrInvalidPhotoQuery)
		}
		if len(request.AssetIDs) > 0 {
			// Selected exports seek asset IDs before sorting their small result.
			from = photostore.PhotoJoins(photostore.PhotoBrowseDisplayFrom, postgres)
			if sortField == "added_time" {
				from += photostore.PhotoJoins(` CROSS JOIN photo_set_members sm ON sm.asset_id=a.asset_id`, postgres)
			}
		}
		scope, err := photostore.NewPhotoBrowseScope(ctx, q, compiled, generation.ID, coverage, request.Hidden)
		if err != nil {
			return err
		}
		if boundary == nil {
			defer RaisePhotoScanPageCache(ctx, q, postgres)()
		}
		useSearch := read != nil && photoSearchEligible(compiled) && len(request.AssetIDs) == 0
		var searchKey [32]byte
		var searchMatch *photostore.CompiledQueryFragment
		unpicked := PhotoSearchUnpicked(compiled.Query)
		if useSearch && (ok || len(dimensions) > 0) {
			listed, key, hit, err := LookupPhotoSearchMatch(ctx, q, unpicked, request.Hidden, generation.ID, coverage, read)
			if err != nil {
				return err
			}
			searchKey = key
			if !hit && (boundary != nil || len(dimensions) == 0 || !reflect.DeepEqual(unpicked.Filters, compiled.Query.Filters)) {
				listed, err = ListPhotoSearchMatch(ctx, q, unpicked, request.Hidden, generation.ID, coverage, read)
				if err != nil {
					return err
				}
				hit = true
			}
			if hit {
				searchMatch = &listed
				if ok {
					remaining, err := photoSearchRemainder(ctx, q, compiled.Query, unpicked.Filters, request.Hidden, generation.ID, coverage)
					if err != nil {
						return err
					}
					scope.Match = photostore.JoinCompiledFragments([]photostore.CompiledQueryFragment{listed, remaining}, ` AND `)
				}
			}
		}

		displayFrom := photostore.PhotoJoins(photostore.PhotoBrowseDisplayFrom, postgres)
		countFrom := photostore.PhotoJoins(photostore.PhotoBrowseScopeFrom, postgres)
		if photoXMPQueueRestricted(compiled.Query) {
			// Seek queued assets before their display files, then sort this small set.
			displayFrom = `photo_xmp_unsettled xq CROSS JOIN ` + displayFrom
			countFrom = `photo_xmp_unsettled xq CROSS JOIN ` + countFrom
			scope.Match.SQL = `a.asset_id=xq.asset_id AND (` + scope.Match.SQL + `)`
			scope.Queue = ` CROSS JOIN photo_xmp_unsettled xq`
			from = displayFrom
			if sortField == "added_time" {
				from += photostore.PhotoJoins(` CROSS JOIN photo_set_members sm ON sm.asset_id=a.asset_id`, postgres)
			}
		}
		if len(request.AssetIDs) > 0 {
			scope.Match.SQL = `a.asset_id IN (` + photostore.Placeholders(len(request.AssetIDs)) + `) AND (` + scope.Match.SQL + `)`
			args := make([]any, 0, len(request.AssetIDs)+len(scope.Match.Args))
			for _, id := range request.AssetIDs {
				args = append(args, id)
			}
			scope.Match.Args = append(args, scope.Match.Args...)
		}
		canonical, err := query.Canonical(compiled.Query)
		if err != nil {
			return err
		}
		binding, err := json.Marshal(struct {
			Query               []byte
			Dependencies        []query.Dependency
			Coverage            photostore.CoverageSelection
			Hidden              bool
			PageSize            int
			Facets              []string
			AssetIDs            []string `json:",omitzero"`
			BurstGap            int
			Stacks              bool
			MetadataFingerprint string
		}{canonical, compiled.Dependencies, coverage, request.Hidden, request.PageSize, dimensions, request.AssetIDs, cursorGap, request.Stacks, request.SourceMetadataFingerprint})
		if err != nil {
			return err
		}
		digest := sha256.Sum256(binding)
		identity := hex.EncodeToString(digest[:])
		if boundary != nil {
			if boundary.QueryIdentity != identity || corestore.ValidateUUIDv4(boundary.AssetID) != nil ||
				len(boundary.Key) > photostore.MaxPhotoSortKeyBytes || boundary.Total < 0 ||
				boundary.Missing && boundary.Key != "" {
				return corestore.ErrInvalidPhotoCursor
			}
		}
		if boundary == nil && len(dimensions) > 0 {
			options := DefaultSnapshotMaterializeOptions()
			if useSearch {
				options.SearchRead, options.SearchKey = read, searchKey
				options.SearchMatch, options.SearchFilters = searchMatch, unpicked.Filters
			}
			var matched photostore.CompiledQueryFragment
			// A page sorted by a stored key matches the same photos as its
			// facets. Relevance ranking and the XMP queue match on their own.
			if ok && !photoXMPQueueRestricted(compiled.Query) {
				options.PageMatch = &matched
			}
			page.Facets, err = MaterializePhotoFacets(ctx, q, compiled, generation.ID, coverage, dimensions, options, new(int64))
			if err != nil {
				return err
			}
			if matched.SQL != "" {
				scope.Match = matched
				if useSearch && searchMatch == nil && reflect.DeepEqual(unpicked.Filters, compiled.Query.Filters) {
					if listed, ok := matched.Args[0].(string); ok {
						read.Remember(searchKey, listed)
						searchMatch = &matched
					}
				}
			}
		}
		counted := false
		for _, facet := range page.Facets {
			if facet.Available && reflect.DeepEqual(compiled.Query.Filters, QueryWithoutSnapshotFacet(compiled.Query, facet.Dimension).Filters) {
				page.Total = *facet.Total
				counted = true
				break
			}
		}
		// Reuse the current list's count after a timeline restart. The search memo
		// invalidates it when a photo write changes the scoped results.
		var countKey [32]byte
		memoCount := !postgres && sortField == "capture_time" && compiled.Query.Sort.Direction == "desc" && read != nil
		if memoCount {
			countKey, err = photostore.PhotoSearchKey(struct{ Kind, Identity, Generation string }{"photo-jump-count", identity, generation.ID})
			if err != nil {
				return err
			}
			if boundary == nil && !counted {
				if cached, found := read.Lookup(countKey); found {
					if total, parseErr := strconv.ParseInt(cached, 10, 64); parseErr == nil && total >= 0 {
						page.Total, counted = total, true
					}
				}
			}
		}
		// Stored-key sorts count here; relevance ranking counts the matches it ranks.
		if boundary == nil && !counted && ok {
			countScope := scope
			if len(request.AssetIDs) == 0 && searchMatch == nil {
				countCompiled, err := (QueryCompiler{PhotoDisplayMetadata: true, PhotoMetadataSet: true, photoHidden: request.Hidden}).Compile(ctx, request.Query, QueryResolver{Q: q, Postgres: postgres})
				if err != nil {
					return err
				}
				countScope, err = scope.WithCompiledMatch(countCompiled)
				if err != nil {
					return err
				}
			}
			countSQL, countArgs, err := countScope.Bind(`SELECT COUNT(*) FROM ` + countFrom +
				` WHERE ` + countScope.Where())
			if err != nil {
				return err
			}
			if err := q.QueryRowContext(ctx, countSQL, countArgs...).Scan(&page.Total); err != nil {
				return err
			}
		} else if boundary != nil {
			page.Total = boundary.Total
		}
		if memoCount && boundary == nil {
			read.Remember(countKey, strconv.FormatInt(page.Total, 10))
		}
		if sortField == "relevance" {
			var population *photostore.CompiledQueryFragment
			var fill *photostore.PhotoSearchFill
			suggestions, err := photostore.PhotoSuggestionsExist(ctx, q)
			if err != nil {
				return err
			}
			if useSearch {
				rankKey, err := photoSearchRankKey(compiled, generation.ID, coverage, suggestions)
				if err != nil {
					return err
				}
				_, hit := read.Lookup(rankKey)
				if !hit && reflect.DeepEqual(unpicked.Filters, compiled.Query.Filters) {
					_, _, assetKey, err := PhotoSearchMatchStatement(ctx, q, unpicked, request.Hidden, generation.ID, coverage)
					if err != nil {
						return err
					}
					fill = &photostore.PhotoSearchFill{Read: read, RankKey: rankKey, AssetKey: assetKey}
				} else {
					matched, err := PhotoSearchRankPopulation(ctx, q, compiled, generation.ID, coverage, read, suggestions)
					if err != nil {
						return err
					}
					population = &matched
				}
			}
			items, total, err := rankedPhotoRows(ctx, q, compiled, generation.ID, coverage, request.PageSize, population, suggestions, fill)
			if err != nil {
				return err
			}
			page.Items = items
			if !counted {
				page.Total = total
			}
			if request.Stacks {
				if err := s.GroupRankedPhotoPage(ctx, q, &page, request.Hidden, settings.BurstGapSeconds, request.SourceMetadataFingerprint); err != nil {
					return err
				}
			}
			return s.HydratePhotoPreviews(ctx, q, request, page.Items)
		}
		primary, comparison := "ASC", ">"
		if compiled.Query.Sort.Direction == "desc" {
			primary, comparison = "DESC", "<"
		}
		// readRaw returns up to limit rows after boundary. It reads known keys
		// from their index, then missing keys in asset order; keeping these
		// separate avoids sorting the entire library to put NULLs last.
		readRaw := func(boundary *photostore.PhotoBrowsePosition, limit int) ([]photostore.PhotoBrowseRow, error) {
			result := make([]photostore.PhotoBrowseRow, 0, limit)
			for _, missing := range []bool{false, true} {
				if !missing && boundary != nil && boundary.Missing {
					continue
				}
				pageFrom, key := from, sortKey
				order := key + ` ` + primary + `,a.asset_id ASC`
				where := key + `>''`
				var args []any
				if sortField == "added_time" {
					where = `sm.set_id=? AND ` + where
					args = append(args, compiled.Query.Filters.SetIDs[0])
				}
				if missing {
					pageFrom = displayFrom
					if sortField == "added_time" {
						continue
					}
					key = photostore.PhotoBrowseMissingKeyForBackend(sortField, postgres)
					where = key + `=''`
					order = `a.asset_id ASC`
					if boundary != nil && boundary.Missing {
						where += ` AND a.asset_id>?`
						args = append(args, boundary.AssetID)
					}
				} else if boundary != nil {
					// The inclusive range gives SQLite a seek even when the tie-break
					// below is an OR involving a joined asset.
					where += ` AND ` + key + comparison + `=? AND (` + key + comparison +
						`? OR (` + key + `=? AND a.asset_id>?))`
					args = append(args, boundary.Key, boundary.Key, boundary.Key, boundary.AssetID)
				}
				args = append(args, limit-len(result))
				pageSQL, pageArgs, err := scope.Bind(`SELECT `+photostore.PhotoBrowseSelect+`,`+key+`,0 FROM `+pageFrom+` WHERE `+scope.Where()+` AND `+where+
					` ORDER BY `+order+` LIMIT ?`, args...)
				if err != nil {
					return nil, err
				}
				rows, err := q.QueryContext(ctx, pageSQL, pageArgs...) //nolint:rowserrcheck // ScanPhotoBrowseRows checks rows.Err and closes rows.
				if err != nil {
					return nil, err
				}
				items, err := photostore.ScanPhotoBrowseRows(rows, photostore.PhotoBrowsePosition{QueryIdentity: identity, Total: page.Total, Missing: missing})
				if err != nil {
					return nil, err
				}
				result = append(result, items...)
				if len(result) >= limit {
					break
				}
			}
			return result, nil
		}
		jump := request.JumpMonth != "" && boundary == nil
		if jump {
			month, _ := time.Parse("2006-01", request.JumpMonth)
			_, upper := photostore.CaptureKeyBounds("", month.AddDate(0, 1, 0).Format(time.DateOnly))
			if upper != "" {
				boundary = &photostore.PhotoBrowsePosition{Key: upper + "T00:00:00.000000000", QueryIdentity: identity, Total: page.Total}
			}
		}
		// Keep the session that crosses the start whole; reaching the newest row
		// means the list must start at the top. One click reads at most
		// PhotoJumpSessionRows chained rows across every call; past that the
		// list keeps the month-end start.
		sessionRows, sessionBudget := 0, cmp.Or(request.SessionRows, photostore.PhotoJumpSessionRows)
		sessionEdge := func(boundary *photostore.PhotoBrowsePosition) (*photostore.PhotoBrowsePosition, error) {
			if boundary == nil {
				return nil, nil //nolint:nilnil // A nil boundary starts the list at the top.
			}
			statement, args, err := scope.Bind(`SELECT `+sortKey+` FROM `+from+` WHERE `+scope.Where()+` AND `+sortKey+`>'' AND `+sortKey+`<=? ORDER BY `+sortKey+` DESC LIMIT 1`, boundary.Key)
			if err != nil {
				return nil, err
			}
			var last string
			if err := q.QueryRowContext(ctx, statement, args...).Scan(&last); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return new(*boundary), nil
				}
				return nil, err
			}
			key, id := boundary.Key, ""
			for sessionRows <= sessionBudget {
				// One row past the budget tells a chain that ends exactly at the
				// budget from one that goes on.
				limit := min(photostore.PhotoJumpSessionBatch, sessionBudget-sessionRows+1)
				statement, args, err := scope.Bind(`SELECT `+sortKey+`,a.asset_id FROM `+from+` WHERE `+scope.Where()+` AND `+sortKey+`>=? AND (`+sortKey+`>? OR (`+sortKey+`=? AND a.asset_id>?)) ORDER BY `+sortKey+` ASC,a.asset_id ASC LIMIT ?`, key, key, key, id, limit)
				if err != nil {
					return nil, err
				}
				rows, err := q.QueryContext(ctx, statement, args...)
				if err != nil {
					return nil, err
				}
				count := 0
				for rows.Next() {
					var next, asset string
					if err := rows.Scan(&next, &asset); err != nil {
						return nil, errors.Join(err, rows.Close()) //nolint:sqlclosecheck // Close before returning the scan error.
					}
					reach, ok := photostore.PhotoStackReach(last, 4*3600, true)
					if !ok || next > reach {
						if err := rows.Close(); err != nil {
							return nil, err
						}
						result := *boundary
						if last > result.Key {
							result.Key = last
						}
						return &result, nil
					}
					last, key, id = next, next, asset
					count++
					sessionRows++
					if sessionRows > sessionBudget {
						break
					}
				}
				if err := errors.Join(rows.Err(), rows.Close()); err != nil {
					return nil, err
				}
				if count < limit {
					return nil, nil //nolint:nilnil // Reaching the newest row starts the list at the top.
				}
			}
			result := *boundary
			return &result, nil
		}
		if jump && boundary != nil && !stackSort {
			boundary, err = sessionEdge(boundary)
			if err != nil {
				return err
			}
		}
		if stackSort {
			err = s.ListPhotoStackPage(ctx, q, scope, settings.BurstGapSeconds, primary == "DESC", request.PageSize, boundary, identity, readRaw, &page, request.SourceMetadataFingerprint, jump, sessionEdge)
		} else {
			page.Items, err = readRaw(boundary, request.PageSize+1)
			if len(page.Items) > request.PageSize {
				page.Items = page.Items[:request.PageSize]
				position := page.Items[len(page.Items)-1].Position
				page.Next = &position
			}
		}
		if err != nil {
			return err
		}
		if err := photostore.MarkSuggestionOnlyMatches(ctx, q, compiled, generation.ID, coverage, request.Hidden, page.Items, false); err != nil {
			return err
		}
		return s.HydratePhotoPreviews(ctx, q, request, page.Items)
	})
	return page, err
}

func rankedPhotoRows(ctx context.Context, q corestore.MetadataQuerier, compiled photostore.CompiledQuery, generation string, coverage photostore.CoverageSelection, pageSize int, population *photostore.CompiledQueryFragment, suggestions bool, fill *photostore.PhotoSearchFill) ([]photostore.PhotoBrowseRow, int64, error) {
	run := func(capture bool) ([]photostore.PhotoBrowseRow, int64, error) {
		statement, args, err := photostore.RankedPhotoStatement(compiled, generation, coverage, pageSize, false, suggestions, population, capture)
		if err != nil {
			return nil, 0, err
		}
		rows, err := q.QueryContext(ctx, statement, args...) //nolint:rowserrcheck // ScanPhotoBrowseRows checks rows.Err and closes rows.
		if err != nil {
			return nil, 0, err
		}
		var total int64
		var items []photostore.PhotoBrowseRow
		if capture {
			var ranked, assets photostore.PhotoSearchFirstValue
			items, err = photostore.ScanPhotoBrowseRows(rows, photostore.PhotoBrowsePosition{}, &total, &ranked, &assets)
			if err == nil && len(items) == 0 {
				ranked.Value, assets.Value = "[]", "[]"
			}
			if err == nil && ranked.Value != "" && assets.Value != "" {
				fill.Read.Remember(fill.RankKey, ranked.Value)
				fill.Read.Remember(fill.AssetKey, assets.Value)
			}
		} else {
			items, err = photostore.ScanPhotoBrowseRows(rows, photostore.PhotoBrowsePosition{}, &total)
		}
		return items, total, err
	}
	items, total, err := run(fill != nil)
	if fill != nil && err != nil && strings.Contains(err.Error(), "subqueries nested too deep") {
		items, total, err = run(false)
		if err == nil {
			_, err = PhotoSearchRankPopulation(ctx, q, compiled, generation, coverage, fill.Read, suggestions)
		}
	}
	return items, total, err
}

func normalizePhotoBrowseRequest(request photostore.PhotoBrowseRequest) (photostore.PhotoBrowseRequest, error) {
	if request.JumpMonth != "" {
		if _, err := time.Parse("2006-01", request.JumpMonth); err != nil {
			return request, fmt.Errorf("%w: jump_month must be YYYY-MM", corestore.ErrInvalidPhotoQuery)
		}
		if request.Query.Sort.Field != "capture_time" || request.Query.Sort.Direction != "desc" {
			return request, fmt.Errorf("%w: jump_month requires sort capture_time descending", corestore.ErrInvalidPhotoQuery)
		}
	}
	if request.PageSize == 0 {
		request.PageSize = DefaultDocumentCatalogPageSize
	}
	if request.PageSize < 1 || request.PageSize > MaxPhotoMapPageSize {
		return request, corestore.ErrInvalidPhotoQuery
	}
	var err error
	request.Coverage, err = photostore.NormalizeCoverageSelection(request.Coverage)
	if err != nil {
		return request, err
	}
	request.Facets, err = normalizeFacetDimensions(request.Facets, photoFacetDimensions)
	if err != nil {
		return request, fmt.Errorf("%w: %w", corestore.ErrInvalidPhotoQuery, err)
	}
	return request, nil
}
