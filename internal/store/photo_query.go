package store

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

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/vaultrecord"
	"go.kenn.io/kit/search/sqlquery"
)

const photoBrowseConfiguredCoverage = "configured"

type PhotoFlagRow struct {
	AssetID string `json:"asset_id" format:"uuid"`
	Flag    string `json:"flag" enum:",pick,reject"`
}

// LookupPhotoFlags returns current display flags for live, visible assets in ID order.
func (s *Store) LookupPhotoFlags(ctx context.Context, assetIDs []string) ([]PhotoFlagRow, error) {
	for _, id := range assetIDs {
		if err := validateUUIDv4(id); err != nil {
			return nil, fmt.Errorf("%w: asset ID %q: %w", vaultrecord.ErrInvalidPhotoAsset, id, err)
		}
	}
	encoded, err := json.Marshal(assetIDs, json.FormatNilSliceAsNull(false))
	if err != nil {
		return nil, err
	}
	postgres := s.postgresSchema != ""
	rows, err := s.db.QueryContext(ctx, `SELECT a.asset_id,f.flag FROM `+photoJoins(photoBrowseDisplayFrom, postgres)+
		` WHERE a.asset_id IN (SELECT value FROM `+(metadataJSONDialect{postgres: postgres}).arrayValues("$1")+`) AND `+photoBrowseLiveDisplay+
		` AND `+photoVisibilityPredicate(false)+` ORDER BY a.asset_id`, string(encoded))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := []PhotoFlagRow{}
	for rows.Next() {
		var row PhotoFlagRow
		if err := rows.Scan(&row.AssetID, &row.Flag); err != nil {
			return nil, err
		}
		items = append(items, row)
	}
	return items, rows.Err()
}

// PhotoBrowseRequest supplies query meaning and exact preview recipe identities.
type PhotoBrowseRequest struct {
	JumpMonth                 string
	SourceMetadataFingerprint string
	Stacks                    bool
	Hidden                    bool
	Query                     query.Query
	Coverage                  CoverageSelection
	PageSize                  int
	Recipes                   map[string]string
	Facets                    []string
	assetIDs                  []string
	// sessionRows replaces photoJumpSessionRows in tests with small fixtures.
	sessionRows int
}

// PhotoBrowsePosition is the selected SQL key bound to the resolved query.
type PhotoBrowsePosition struct {
	Key           string `json:"key"`
	Missing       bool   `json:"missing"`
	AssetID       string `json:"asset_id"`
	QueryIdentity string `json:"query_identity"`
	Total         int64  `json:"total"`
	StackFrontier string `json:"stack_frontier,omitempty"`
}

type PhotoPreviewSlot struct {
	State      string
	Generation *VisualPreviewGeneration
}

type PhotoBrowseRow struct {
	// MatchedAISuggestion marks a row that matches the whole query only with
	// pending suggestion text.
	MatchedAISuggestion bool
	Quality             *document.PhotoQualitySignals
	// QualityUnavailable marks a terminal evaluator result with no signals.
	QualityUnavailable bool
	AssetID            string
	Kind               string
	Revision           int64
	DisplayFileID      string
	Rotation           int
	Rating             int
	Flag               string
	NodeID             int64
	ContentVersionID   string
	Name               string
	MediaType          string
	ImportTime         string
	// FileModifiedTime is set when the file's mtime, not a capture date, placed the photo.
	FileModifiedTime    *string
	Fields              PhotoTechnicalFields
	Previews            map[string]PhotoPreviewSlot
	position            PhotoBrowsePosition
	sourceHash          string
	folderKey           string
	cameraMake          string
	cameraModel         string
	bodySerialNumber    string
	metadataFingerprint string
}

type PhotoBrowsePage struct {
	GroupingIncomplete bool
	Items              []PhotoBrowseRow
	Total              int64
	Next               *PhotoBrowsePosition
	Facets             []SnapshotFacet
	RelevanceAvailable bool
	BurstGapSeconds    int
	// Stacks describes the bursts among Items when the request asked for them.
	Stacks []PhotoStack
}

const (
	// MaxPhotoSortKeyCharacters bounds the sort key compared across pages so
	// every emitted cursor fits the cursor envelope; longer keys tie on this
	// prefix and fall back to asset order.
	MaxPhotoSortKeyCharacters = 1024
	// MaxPhotoSortKeyBytes is the UTF-8 size of the longest bounded sort key.
	MaxPhotoSortKeyBytes = 4 * MaxPhotoSortKeyCharacters
)

// ListPhotoAssets projects complete matching members into one row per included asset.
// The first page counts matching assets; continuations retain that total while
// reading current rows in live order.
func (s *Store) ListPhotoAssets(
	ctx context.Context, request PhotoBrowseRequest, boundary *PhotoBrowsePosition,
) (PhotoBrowsePage, error) {
	request, err := normalizePhotoBrowseRequest(request)
	if err != nil {
		return PhotoBrowsePage{}, err
	}
	dimensions, coverage := request.Facets, request.Coverage
	postgres := s.postgresSchema != ""
	var page PhotoBrowsePage
	revision, idle := s.writeStamp()
	err = s.withLexicalGenerationRead(ctx, func(q metadataQuerier, generation LexicalGeneration) error {
		read := s.photoSearchRead(revision, idle)
		if request.Hidden {
			if _, err := s.hiddenSession(ctx, q); err != nil {
				return err
			}
		}
		compiled, err := (queryCompiler{photoDisplayMetadata: true, photoHidden: request.Hidden}).compile(
			ctx, request.Query, queryResolver{q: q, postgres: postgres})
		if err != nil {
			return err
		}
		for _, operand := range compiled.predicate.lexical {
			if !operand.negated {
				page.RelevanceAvailable = true
				break
			}
		}
		settings, err := photoSettingsTx(ctx, q)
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
		if err := validatePhotoQuerySort(compiled.Query); err != nil {
			return err
		}
		if sortField == "relevance" && boundary != nil {
			return ErrInvalidPhotoCursor
		}
		from, sortKey, ok := photoBrowseOrderForBackend(sortField, postgres)
		if !ok && sortField != "relevance" {
			return fmt.Errorf("%w: unsupported sort", ErrInvalidPhotoQuery)
		}
		if len(request.assetIDs) > 0 {
			// Selected exports seek asset IDs before sorting their small result.
			from = photoJoins(photoBrowseDisplayFrom, postgres)
			if sortField == "added_time" {
				from += photoJoins(` CROSS JOIN photo_set_members sm ON sm.asset_id=a.asset_id`, postgres)
			}
		}
		scope, err := newPhotoBrowseScope(ctx, q, compiled, generation.ID, coverage, request.Hidden)
		if err != nil {
			return err
		}
		if boundary == nil {
			defer raisePhotoScanPageCache(ctx, q, postgres)()
		}
		useSearch := read != nil && photoSearchEligible(compiled) && len(request.assetIDs) == 0
		var searchKey [32]byte
		var searchMatch *compiledQueryFragment
		unpicked := photoSearchUnpicked(compiled.Query)
		if useSearch && (ok || len(dimensions) > 0) {
			listed, key, hit, err := lookupPhotoSearchMatch(ctx, q, unpicked, request.Hidden, generation.ID, coverage, read)
			if err != nil {
				return err
			}
			searchKey = key
			if !hit && (boundary != nil || len(dimensions) == 0 || !reflect.DeepEqual(unpicked.Filters, compiled.Query.Filters)) {
				listed, err = listPhotoSearchMatch(ctx, q, unpicked, request.Hidden, generation.ID, coverage, read)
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
					scope.match = joinCompiledFragments([]compiledQueryFragment{listed, remaining}, ` AND `)
				}
			}
		}

		displayFrom := photoJoins(photoBrowseDisplayFrom, postgres)
		countFrom := photoJoins(photoBrowseScopeFrom, postgres)
		if photoXMPQueueRestricted(compiled.Query) {
			// Seek queued assets before their display files, then sort this small set.
			displayFrom = `photo_xmp_unsettled xq CROSS JOIN ` + displayFrom
			countFrom = `photo_xmp_unsettled xq CROSS JOIN ` + countFrom
			scope.match.sql = `a.asset_id=xq.asset_id AND (` + scope.match.sql + `)`
			scope.queue = ` CROSS JOIN photo_xmp_unsettled xq`
			from = displayFrom
			if sortField == "added_time" {
				from += photoJoins(` CROSS JOIN photo_set_members sm ON sm.asset_id=a.asset_id`, postgres)
			}
		}
		if len(request.assetIDs) > 0 {
			scope.match.sql = `a.asset_id IN (` + placeholders(len(request.assetIDs)) + `) AND (` + scope.match.sql + `)`
			args := make([]any, 0, len(request.assetIDs)+len(scope.match.args))
			for _, id := range request.assetIDs {
				args = append(args, id)
			}
			scope.match.args = append(args, scope.match.args...)
		}
		canonical, err := query.Canonical(compiled.Query)
		if err != nil {
			return err
		}
		binding, err := json.Marshal(struct {
			Query               []byte
			Dependencies        []query.Dependency
			Coverage            CoverageSelection
			Hidden              bool
			PageSize            int
			Facets              []string
			AssetIDs            []string `json:",omitzero"`
			BurstGap            int
			Stacks              bool
			MetadataFingerprint string
		}{canonical, compiled.Dependencies, coverage, request.Hidden, request.PageSize, dimensions, request.assetIDs, cursorGap, request.Stacks, request.SourceMetadataFingerprint})
		if err != nil {
			return err
		}
		digest := sha256.Sum256(binding)
		identity := hex.EncodeToString(digest[:])
		if boundary != nil {
			if boundary.QueryIdentity != identity || validateUUIDv4(boundary.AssetID) != nil ||
				len(boundary.Key) > MaxPhotoSortKeyBytes || boundary.Total < 0 ||
				boundary.Missing && boundary.Key != "" {
				return ErrInvalidPhotoCursor
			}
		}
		if boundary == nil && len(dimensions) > 0 {
			options := defaultSnapshotMaterializeOptions()
			if useSearch {
				options.SearchRead, options.SearchKey = read, searchKey
				options.SearchMatch, options.SearchFilters = searchMatch, unpicked.Filters
			}
			var matched compiledQueryFragment
			// A page sorted by a stored key matches the same photos as its
			// facets. Relevance ranking and the XMP queue match on their own.
			if ok && !photoXMPQueueRestricted(compiled.Query) {
				options.PageMatch = &matched
			}
			page.Facets, err = materializePhotoFacets(ctx, q, compiled, generation.ID, coverage, dimensions, options, new(int64))
			if err != nil {
				return err
			}
			if matched.sql != "" {
				scope.match = matched
				if useSearch && searchMatch == nil && reflect.DeepEqual(unpicked.Filters, compiled.Query.Filters) {
					if listed, ok := matched.args[0].(string); ok {
						read.remember(searchKey, listed)
						searchMatch = &matched
					}
				}
			}
		}
		counted := false
		for _, facet := range page.Facets {
			if facet.Available && reflect.DeepEqual(compiled.Query.Filters, queryWithoutSnapshotFacet(compiled.Query, facet.Dimension).Filters) {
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
			countKey, err = photoSearchKey(struct{ Kind, Identity, Generation string }{"photo-jump-count", identity, generation.ID})
			if err != nil {
				return err
			}
			if boundary == nil && !counted {
				if cached, found := read.lookup(countKey); found {
					if total, parseErr := strconv.ParseInt(cached, 10, 64); parseErr == nil && total >= 0 {
						page.Total, counted = total, true
					}
				}
			}
		}
		// Stored-key sorts count here; relevance ranking counts the matches it ranks.
		if boundary == nil && !counted && ok {
			countScope := scope
			if len(request.assetIDs) == 0 && searchMatch == nil {
				countCompiled, err := (queryCompiler{photoDisplayMetadata: true, photoMetadataSet: true, photoHidden: request.Hidden}).compile(ctx, request.Query, queryResolver{q: q, postgres: postgres})
				if err != nil {
					return err
				}
				countScope, err = scope.withCompiledMatch(countCompiled)
				if err != nil {
					return err
				}
			}
			countSQL, countArgs, err := countScope.bind(`SELECT COUNT(*) FROM ` + countFrom +
				` WHERE ` + countScope.where())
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
			read.remember(countKey, strconv.FormatInt(page.Total, 10))
		}
		if sortField == "relevance" {
			var population *compiledQueryFragment
			var fill *photoSearchFill
			suggestions, err := photoSuggestionsExist(ctx, q)
			if err != nil {
				return err
			}
			if useSearch {
				rankKey, err := photoSearchRankKey(compiled, generation.ID, coverage, suggestions)
				if err != nil {
					return err
				}
				_, hit := read.lookup(rankKey)
				if !hit && reflect.DeepEqual(unpicked.Filters, compiled.Query.Filters) {
					_, _, assetKey, err := photoSearchMatchStatement(ctx, q, unpicked, request.Hidden, generation.ID, coverage)
					if err != nil {
						return err
					}
					fill = &photoSearchFill{read: read, rankKey: rankKey, assetKey: assetKey}
				} else {
					matched, err := photoSearchRankPopulation(ctx, q, compiled, generation.ID, coverage, read, suggestions)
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
				if err := s.groupRankedPhotoPage(ctx, q, &page, request.Hidden, settings.BurstGapSeconds, request.SourceMetadataFingerprint); err != nil {
					return err
				}
			}
			return s.hydratePhotoPreviews(ctx, q, request, page.Items)
		}
		primary, comparison := "ASC", ">"
		if compiled.Query.Sort.Direction == "desc" {
			primary, comparison = "DESC", "<"
		}
		// readRaw returns up to limit rows after boundary. It reads known keys
		// from their index, then missing keys in asset order; keeping these
		// separate avoids sorting the entire library to put NULLs last.
		readRaw := func(boundary *PhotoBrowsePosition, limit int) ([]PhotoBrowseRow, error) {
			result := make([]PhotoBrowseRow, 0, limit)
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
					key = photoBrowseMissingKeyForBackend(sortField, postgres)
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
				pageSQL, pageArgs, err := scope.bind(`SELECT `+photoBrowseSelect+`,`+key+`,0 FROM `+pageFrom+` WHERE `+scope.where()+` AND `+where+
					` ORDER BY `+order+` LIMIT ?`, args...)
				if err != nil {
					return nil, err
				}
				rows, err := q.QueryContext(ctx, pageSQL, pageArgs...)
				if err != nil {
					return nil, err
				}
				items, err := scanPhotoBrowseRows(rows, PhotoBrowsePosition{QueryIdentity: identity, Total: page.Total, Missing: missing})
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
			_, upper := captureKeyBounds("", month.AddDate(0, 1, 0).Format(time.DateOnly))
			if upper != "" {
				boundary = &PhotoBrowsePosition{Key: upper + "T00:00:00.000000000", QueryIdentity: identity, Total: page.Total}
			}
		}
		// Keep the session that crosses the start whole; reaching the newest row
		// means the list must start at the top. One click reads at most
		// photoJumpSessionRows chained rows across every call; past that the
		// list keeps the month-end start.
		sessionRows, sessionBudget := 0, cmp.Or(request.sessionRows, photoJumpSessionRows)
		sessionEdge := func(boundary *PhotoBrowsePosition) (*PhotoBrowsePosition, error) {
			if boundary == nil {
				return nil, nil //nolint:nilnil // A nil boundary starts the list at the top.
			}
			statement, args, err := scope.bind(`SELECT `+sortKey+` FROM `+from+` WHERE `+scope.where()+` AND `+sortKey+`>'' AND `+sortKey+`<=? ORDER BY `+sortKey+` DESC LIMIT 1`, boundary.Key)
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
				limit := min(photoJumpSessionBatch, sessionBudget-sessionRows+1)
				statement, args, err := scope.bind(`SELECT `+sortKey+`,a.asset_id FROM `+from+` WHERE `+scope.where()+` AND `+sortKey+`>=? AND (`+sortKey+`>? OR (`+sortKey+`=? AND a.asset_id>?)) ORDER BY `+sortKey+` ASC,a.asset_id ASC LIMIT ?`, key, key, key, id, limit)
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
					reach, ok := photoStackReach(last, 4*3600, true)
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
			err = s.listPhotoStackPage(ctx, q, scope, settings.BurstGapSeconds, primary == "DESC", request.PageSize, boundary, identity, readRaw, &page, request.SourceMetadataFingerprint, jump, sessionEdge)
		} else {
			page.Items, err = readRaw(boundary, request.PageSize+1)
			if len(page.Items) > request.PageSize {
				page.Items = page.Items[:request.PageSize]
				position := page.Items[len(page.Items)-1].position
				page.Next = &position
			}
		}
		if err != nil {
			return err
		}
		if err := markSuggestionOnlyMatches(ctx, q, compiled, generation.ID, coverage, request.Hidden, page.Items, false); err != nil {
			return err
		}
		return s.hydratePhotoPreviews(ctx, q, request, page.Items)
	})
	return page, err
}

// photoJumpSessionRows bounds how far one jump walks chains of photos taken
// less than four hours apart, photoJumpSessionBatch rows per query.
const (
	photoJumpSessionBatch = 256
	photoJumpSessionRows  = 4 * photoJumpSessionBatch
)

// photoBrowseScopeFrom holds only the relations photoBrowseScope.where reads.
const photoBrowseScopeFrom = `photo_assets a
 CROSS JOIN photo_files f ON f.file_id=a.display_file_id
 CROSS JOIN nodes n ON n.id=f.node_id`

// Force the outer relation to be the indexed sort source. Every following join
// uses an ownership key; the member predicate only visits this asset's files.
const photoBrowseDisplayFrom = photoBrowseScopeFrom + `
 CROSS JOIN content_versions v ON v.version_id=n.current_version_id
 LEFT JOIN source_metadata_heads h ON h.source_sha256=v.blob_hash
 LEFT JOIN source_metadata_generations mg ON mg.generation_id=h.generation_id
 LEFT JOIN photo_technical_metadata p ON p.generation_id=h.generation_id
 LEFT JOIN photo_timeline pl ON pl.file_id=f.file_id`

// These join fragments all have ON clauses. SQLite uses CROSS JOIN to
// preserve the selective outer loop, while PostgreSQL uses ordinary joins.
func photoJoins(fragment string, postgres bool) string {
	if postgres {
		return strings.ReplaceAll(fragment, "CROSS JOIN", "JOIN")
	}
	return fragment
}

// The query compiler emits anonymous slots in static SQL fragments. Number
// them after composition, in argument order, for PostgreSQL execution. Every
// question mark here is a slot. Keep question marks in values bound as args,
// and use function syntax for PostgreSQL operations that have a ? operator.
func bindCompiledRead(statement string, postgres bool) string {
	if !postgres {
		return statement
	}
	return bindCompiledPostgresRead(statement, 0)
}

func bindCompiledPostgresRead(statement string, offset int) string {
	var sql strings.Builder
	sql.Grow(len(statement))
	for index := offset + 1; ; index++ {
		before, after, ok := strings.Cut(statement, "?")
		sql.WriteString(before)
		if !ok {
			return sql.String()
		}
		sql.WriteByte('$')
		sql.WriteString(strconv.Itoa(index))
		statement = after
	}
}

const photoBrowseLiveDisplay = liveIncludedDisplayPredicate + ` AND n.kind='file'`

func photoBrowseEligibleMemberPredicate(hidden bool) string {
	return `EXISTS (
 SELECT 1 FROM photo_files member JOIN photo_assets a ON a.asset_id=member.asset_id
 JOIN photo_files f ON f.file_id=a.display_file_id JOIN nodes n ON n.id=f.node_id
 WHERE member.node_id=cv.node_id AND ` + photoBrowseLiveDisplay + ` AND ` + photoVisibilityPredicate(hidden) + `)`
}

const photoBrowseNodeJoins = `
 CROSS JOIN photo_files f ON f.node_id=n.id
 CROSS JOIN photo_assets a ON a.asset_id=f.asset_id AND a.display_file_id=f.file_id
 CROSS JOIN content_versions v ON v.version_id=n.current_version_id
 LEFT JOIN source_metadata_heads h ON h.source_sha256=v.blob_hash
 LEFT JOIN source_metadata_generations mg ON mg.generation_id=h.generation_id
 LEFT JOIN photo_technical_metadata p ON p.generation_id=h.generation_id
 LEFT JOIN photo_timeline pl ON pl.file_id=f.file_id`

const photoBrowseVersionJoins = `
 CROSS JOIN nodes n ON n.id=v.node_id AND n.current_version_id=v.version_id
 CROSS JOIN photo_files f ON f.node_id=n.id
 CROSS JOIN photo_assets a ON a.asset_id=f.asset_id AND a.display_file_id=f.file_id
 LEFT JOIN source_metadata_heads h ON h.source_sha256=v.blob_hash
 LEFT JOIN source_metadata_generations mg ON mg.generation_id=h.generation_id
 LEFT JOIN photo_technical_metadata p ON p.generation_id=h.generation_id
 LEFT JOIN photo_timeline pl ON pl.file_id=f.file_id`

func photoIndexHint(index string, postgres bool) string {
	if postgres {
		return ""
	}
	return " INDEXED BY " + index
}

func photoBrowseOrderForBackend(field string, postgres bool) (from, key string, ok bool) {
	switch field {
	case "added_time":
		from = `photo_set_members sm CROSS JOIN photo_assets a ON a.asset_id=sm.asset_id ` + strings.TrimPrefix(photoBrowseDisplayFrom, `photo_assets a`)
		key = "sm.added_at"
	case "capture_time":
		from = `photo_timeline pl` + photoIndexHint("photo_timeline_sort_key", postgres) + `
 CROSS JOIN photo_files f ON f.file_id=pl.file_id
 CROSS JOIN photo_assets a ON a.asset_id=f.asset_id AND a.display_file_id=f.file_id
 CROSS JOIN nodes n ON n.id=f.node_id
 CROSS JOIN content_versions v ON v.version_id=n.current_version_id
 LEFT JOIN source_metadata_heads h ON h.source_sha256=v.blob_hash
 LEFT JOIN source_metadata_generations mg ON mg.generation_id=h.generation_id
 LEFT JOIN photo_technical_metadata p ON p.generation_id=h.generation_id`
		key = "pl.sort_key"
	case "import_time":
		from = `nodes n` + photoIndexHint("nodes_photo_import", postgres) + photoBrowseNodeJoins
		key = "n.created_at"
	case "name":
		from = `nodes n` + photoIndexHint("nodes_photo_name", postgres) + photoBrowseNodeJoins
		key = "substr(n.name,1,1024)"
	case "modified_at":
		from = `nodes n` + photoIndexHint("nodes_live_modified", postgres) + photoBrowseNodeJoins
		key = "n.modified_at"
	case "size":
		from = `content_versions v` + photoIndexHint("content_versions_photo_size", postgres) + photoBrowseVersionJoins
		key = "printf('%020d',v.size)"
		if postgres {
			key = `lpad(CAST(v.size AS text),20,'0') COLLATE "C"`
		}
	case "media_type":
		from = `content_versions v` + photoIndexHint("content_versions_photo_media_type", postgres) + photoBrowseVersionJoins
		key = "substr(COALESCE(v.mime_type,''),1,1024)"
		if postgres {
			// SQLite substr(TEXT) counts characters and stops at NUL.
			key = `substr(convert_from(CASE WHEN position('\x00'::bytea in v.mime_type)>0
				THEN substr(v.mime_type,1,position('\x00'::bytea in v.mime_type)-1)
				ELSE COALESCE(v.mime_type,'') END,'UTF8'),1,1024) COLLATE "C"`
		}
	default:
		return "", "", false
	}
	return photoJoins(from, postgres), key, true
}

func validatePhotoQuerySort(value query.Query) error {
	if value.Sort.Field == "added_time" && len(value.Filters.SetIDs) != 1 {
		return fmt.Errorf("%w: added_time requires exactly one filters.set_ids album", ErrInvalidPhotoQuery)
	}
	return nil
}

func photoBrowseMissingKeyForBackend(field string, postgres bool) string {
	if field == "capture_time" {
		return "COALESCE(pl.sort_key,'')"
	}
	_, key, _ := photoBrowseOrderForBackend(field, postgres)
	return key
}

// photoBrowseScope selects the live, visible assets that match a compiled
// photo query in one collection generation.
type photoBrowseScope struct {
	match      compiledQueryFragment
	postgres   bool
	coverage   CoverageSelection
	generation string
	hidden     bool
	// queue joins the unsettled XMP queue that a queue-restricted match refers to as xq.
	queue string
}

// newPhotoBrowseScope checks a configured coverage profile and binds the
// match predicate. The caller normalizes coverage and checks hidden access.
func newPhotoBrowseScope(
	ctx context.Context, q metadataQuerier, compiled CompiledQuery,
	generation string, coverage CoverageSelection, hidden bool,
) (photoBrowseScope, error) {
	if coverage.Configuration == photoBrowseConfiguredCoverage {
		if err := validateSnapshotCoverageProfile(ctx, q, coverage); err != nil {
			return photoBrowseScope{}, err
		}
	}
	match, err := photoBrowseMatch(compiled, generation, coverage)
	if err != nil {
		return photoBrowseScope{}, err
	}
	return photoBrowseScope{match: match, coverage: coverage, generation: generation, hidden: hidden, postgres: compiled.postgres}, nil
}

func (s photoBrowseScope) withCompiledMatch(compiled CompiledQuery) (photoBrowseScope, error) {
	match, err := photoBrowseMatch(compiled, s.generation, s.coverage)
	if err != nil {
		return photoBrowseScope{}, err
	}
	if s.queue != "" {
		match.sql = `a.asset_id=xq.asset_id AND (` + match.sql + `)`
	}
	s.match = match
	return s, nil
}

// where filters rows selected from photoBrowseDisplayFrom to the scope.
func (s photoBrowseScope) where() string {
	return photoBrowseLiveDisplay + ` AND ` + photoVisibilityPredicate(s.hidden) + ` AND ` + s.match.sql
}

// bind supplies the shared relations the match needs. The statement must use
// where() before any placeholder for extra.
func (s photoBrowseScope) bind(statement string, extra ...any) (string, []any, error) {
	statement, args, err := s.bindFragment(statement, extra...)
	return bindCompiledRead(statement, s.postgres), args, err
}

// Leave slots anonymous until the enclosing search has placed its other arguments.
func (s photoBrowseScope) bindFragment(statement string, extra ...any) (string, []any, error) {
	args := append(append([]any(nil), s.match.args...), extra...)
	return bindQueryPopulationForBackend(compiledQueryFragment{
		sql: statement, args: args, relations: s.match.relations,
	}, s.coverage, s.generation, s.postgres)
}

// photoBrowseProfile is the coverage profile that content predicates bind to,
// or nil to search every headed profile.
func photoBrowseProfile(coverage CoverageSelection) *string {
	if coverage.Configuration == photoBrowseConfiguredCoverage {
		return &coverage.ProfileFingerprint
	}
	return nil
}

// withPhotoEligibleMembers limits a compiled query to files of live, visible
// assets. A capture range also limits it to members of assets dated in the
// range, so a ranking window does not cover every photo.
func withPhotoEligibleMembers(compiled CompiledQuery) CompiledQuery {
	parts := []compiledQueryFragment{compiled.predicate, {sql: photoBrowseEligibleMemberPredicate(compiled.photoHidden)}}
	if seek, args := photoCaptureSeekRange(compiled); seek != "" {
		parts = append([]compiledQueryFragment{{sql: `n.id IN (SELECT member.node_id FROM photo_timeline pl JOIN photo_assets pa ON pa.display_file_id=pl.file_id JOIN photo_files member ON member.asset_id=pa.asset_id WHERE ` + seek + `)`, args: args}}, parts...)
	}
	compiled.predicate = joinCompiledFragments(parts, ` AND `)
	return compiled
}

// photoBrowsePopulation lists the matched files of live, visible assets. With
// duplicates collapsed, a file stays only when no earlier matched copy exists.
func photoBrowsePopulation(compiled CompiledQuery, generation string, coverage CoverageSelection) (compiledQueryFragment, error) {
	if compiled.Query.Filters.CollapseDuplicates {
		matched, err := photoBrowseCollapsedMatch(compiled, generation, coverage)
		if err != nil {
			return compiledQueryFragment{}, err
		}
		// The bound predicate joins each version to its node.
		matched.sql = `SELECT n.id AS node_id,cv.version_id AS content_version_id FROM nodes n CROSS JOIN content_versions cv WHERE ` + photoBrowseEligibleMemberPredicate(compiled.photoHidden) + ` AND ` + matched.sql
		return matched, nil
	}
	return matchedPopulation(withPhotoEligibleMembers(compiled), generation, photoBrowseProfile(coverage))
}

// photoBrowseCollapsedMatch binds the query predicate and the exclusion of
// files that have an earlier matched copy. Callers restrict the matched file
// to a live, visible asset; the search for copies also needs that restriction.
func photoBrowseCollapsedMatch(compiled CompiledQuery, generation string, coverage CoverageSelection) (compiledQueryFragment, error) {
	profile := photoBrowseProfile(coverage)
	matched, err := compiled.bind(generation, profile)
	if err != nil {
		return compiledQueryFragment{}, err
	}
	eligible, err := withPhotoEligibleMembers(compiled).bind(generation, profile)
	if err != nil {
		return compiledQueryFragment{}, err
	}
	return joinCompiledFragments([]compiledQueryFragment{matched, noEarlierDuplicateCopy(eligible)}, ` AND `), nil
}

func photoBrowseMatch(compiled CompiledQuery, generation string, coverage CoverageSelection) (compiledQueryFragment, error) {
	var predicate compiledQueryFragment
	var err error
	if compiled.Query.Filters.CollapseDuplicates {
		predicate, err = photoBrowseCollapsedMatch(compiled, generation, coverage)
	} else {
		predicate, err = compiled.bind(generation, photoBrowseProfile(coverage))
	}
	if err != nil {
		return compiledQueryFragment{}, err
	}
	return withPhotoCaptureSeek(compiledQueryFragment{
		sql:       `EXISTS (SELECT 1 FROM photo_files member JOIN nodes n ON n.id=member.node_id CROSS JOIN content_versions cv WHERE member.asset_id=a.asset_id AND ` + predicate.sql + `)`,
		args:      predicate.args,
		relations: predicate.relations,
	}, compiled), nil
}

// withPhotoCaptureSeek puts a seek on the timeline's sort-key index in front
// of a capture date match, so SQLite starts from the dated photos instead of
// testing every asset. The seek only narrows: the exact test still decides.
// PostgreSQL has no seek: its text collation may order sort keys differently.
func withPhotoCaptureSeek(match compiledQueryFragment, compiled CompiledQuery) compiledQueryFragment {
	seek, args := photoCaptureSeekRange(compiled)
	if seek == "" {
		return match
	}
	seek = `a.display_file_id IN (SELECT pl.file_id FROM photo_timeline pl WHERE ` + seek + `)`
	match.sql = seek + ` AND ` + match.sql
	match.args = append(args, match.args...)
	return match
}

// photoCaptureSeekRange is the sort-key range test on pl for the query's
// capture dates, or "" when the backend or the query has none, or when the
// range covers too much of the timeline for a seek to pay.
func photoCaptureSeekRange(compiled CompiledQuery) (string, []any) {
	if compiled.postgres || !compiled.captureSeek {
		return "", nil
	}
	return captureSeekTerms(compiled.Query.Filters)
}

func captureSeekTerms(filters query.Filters) (string, []any) {
	if filters.CaptureAfter == "" && filters.CaptureBefore == "" {
		return "", nil
	}
	lower, upper := captureKeyBounds(filters.CaptureAfter, filters.CaptureBefore)
	var terms []string
	var args []any
	if lower != "" {
		terms = append(terms, `pl.sort_key>=?`)
		args = append(args, lower)
	}
	if upper != "" {
		terms = append(terms, `pl.sort_key<?`)
		args = append(args, upper)
	}
	return strings.Join(terms, ` AND `), args
}

// captureKeyBounds turns capture_after and capture_before dates into timeline
// sort-key bounds, padded by one day because a sort key is UTC for zoned
// captures while the day is local. An empty bound is left open. The upper
// bound is open for 9999-12-31, whose padded day has no key.
func captureKeyBounds(after, before string) (lower, upper string) {
	if t, err := time.Parse(time.DateOnly, after); err == nil {
		lower = t.AddDate(0, 0, -1).Format(time.DateOnly)
	}
	if t, err := time.Parse(time.DateOnly, before); err == nil && t.Before(time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)) {
		upper = t.AddDate(0, 0, 1).Format(time.DateOnly)
	}
	return lower, upper
}

// photoTextOperands joins the matches of the non-negated text operands, all
// of them and those that also search retained content.
func photoTextOperands(compiled CompiledQuery) (names, content string) {
	var all, retained []string
	for _, operand := range compiled.predicate.lexical {
		if operand.negated {
			continue
		}
		all = append(all, "("+operand.match+")")
		if operand.content {
			retained = append(retained, "("+operand.match+")")
		}
	}
	return strings.Join(all, " OR "), strings.Join(retained, " OR ")
}

// Candidate restriction is safe when removing suggestions cannot make a new
// duplicate match and take the place of a suggested photo.
func photoCanLimitSuggestionCandidates(compiled CompiledQuery) bool {
	if compiled.predicate.collapsedSaved {
		return false
	}
	if compiled.Query.Filters.CollapseDuplicates {
		for _, operand := range compiled.predicate.lexical {
			if operand.content && operand.negated {
				return false
			}
		}
	}
	return true
}

// markSuggestionOnlyMatches marks the rows of a page that match the whole
// query only because of a pending suggestion: they drop out when the query
// is evaluated without suggestion text.
func markSuggestionOnlyMatches(
	ctx context.Context, q metadataQuerier, compiled CompiledQuery,
	generation string, coverage CoverageSelection, hidden bool, items []PhotoBrowseRow, hybrid bool,
) error {
	if _, content := photoTextOperands(compiled); content == "" || len(items) == 0 {
		return nil
	}
	if suggestions, err := photoSuggestionsExist(ctx, q); err != nil || !suggestions {
		return err
	}
	var candidates map[string]bool
	// Negated suggestion text can change which duplicate represents a match.
	if !compiled.postgres && photoCanLimitSuggestionCandidates(compiled) {
		ids := make([]string, len(items))
		for i, item := range items {
			ids[i] = item.AssetID
		}
		encoded, err := json.Marshal(ids)
		if err != nil {
			return err
		}
		rows, err := q.QueryContext(ctx, `SELECT DISTINCT asset_id FROM (`+photoSuggestionAssetsSQL+`) WHERE asset_id IN (SELECT value FROM json_each(?))`, photoSuggestionOperands(compiled), string(encoded))
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		candidates = make(map[string]bool)
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			candidates[id] = true
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(candidates) == 0 {
			return nil
		}
	}
	matching := func(withoutSuggestion bool) (map[string]bool, error) {
		compiled.withoutSuggestion = withoutSuggestion
		scope, err := newPhotoBrowseScope(ctx, q, compiled, generation, coverage, hidden)
		if err != nil {
			return nil, err
		}
		ids := make([]string, 0, len(items))
		for _, item := range items {
			if candidates == nil || candidates[item.AssetID] {
				ids = append(ids, item.AssetID)
			}
		}
		encoded, err := json.Marshal(ids)
		if err != nil {
			return nil, err
		}
		statement, args, err := scope.bind(`SELECT a.asset_id FROM photo_assets a WHERE `+scope.match.sql+` AND a.asset_id IN (SELECT value FROM json_each(?))`, string(encoded))
		if err != nil {
			return nil, err
		}
		rows, err := q.QueryContext(ctx, statement, args...)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		matches := map[string]bool{}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			matches[id] = true
		}
		return matches, rows.Err()
	}
	plain, err := matching(true)
	if err != nil {
		return err
	}
	var lexical map[string]bool
	if hybrid {
		lexical, err = matching(false)
		if err != nil {
			return err
		}
	}
	for i := range items {
		id := items[i].AssetID
		items[i].MatchedAISuggestion = (candidates == nil || candidates[id]) && !plain[id] && (lexical == nil || lexical[id])
	}
	return nil
}

func rankedPhotoStatement(compiled CompiledQuery, generation string, coverage CoverageSelection, pageSize int, snapshot, suggestions bool, cached *compiledQueryFragment, fill bool) (string, []any, error) {
	names, content := photoTextOperands(compiled)
	profile := photoBrowseProfile(coverage)
	var population compiledQueryFragment
	var err error
	if cached != nil {
		population = *cached
	} else if compiled.Query.Filters.CollapseDuplicates {
		// Only live, visible files may represent a set of duplicates.
		population, err = photoBrowsePopulation(compiled, generation, coverage)
	} else {
		population, err = matchedPopulation(compiled, generation, profile)
	}
	if err != nil {
		return "", nil, err
	}
	candidates := sqlquery.Query{SQL: `SELECT 0 node_id,0 tier,0.0 score WHERE 0`}
	if names != "" && cached == nil {
		candidates = photoSearchCandidates(names, content, generation, profile)
	}
	// A photo that matches the whole query only with suggestion text ranks no
	// higher than the suggestion tier, below any fully authored match.
	// Without suggestion-searchable text every match is a plain one.
	var plain compiledQueryFragment
	plainCTE, plainJoin, plainMatch := "", "", "1"
	if cached != nil {
		plainMatch = `MAX(eligible.plain)`
	} else if content != "" && suggestions {
		withoutSuggestion := compiled
		withoutSuggestion.withoutSuggestion = true
		if fill && photoCanLimitSuggestionCandidates(compiled) {
			// Compare suggested photos and any files competing to represent them.
			candidates := compiledQueryFragment{sql: `n.id IN (SELECT pf.node_id FROM photo_files pf JOIN suggested ON suggested.asset_id=pf.asset_id)`}
			if compiled.Query.Filters.CollapseDuplicates {
				// Keep every competing file until duplicate representatives are chosen.
				candidates.sql = `cv.blob_hash IN (SELECT sv.blob_hash FROM suggested JOIN photo_files sf ON sf.asset_id=suggested.asset_id JOIN nodes sn ON sn.id=sf.node_id JOIN content_versions sv ON sv.version_id=sn.current_version_id AND sv.node_id=sn.id)`
				// The compiled predicate already applies the dates. A timeline seek
				// makes the smaller candidate comparison slower.
				withoutSuggestion.captureSeek = false
			}
			withoutSuggestion.predicate = joinCompiledFragments([]compiledQueryFragment{candidates, withoutSuggestion.predicate}, ` AND `)
			if plain, err = photoBrowsePopulation(withoutSuggestion, generation, coverage); err != nil {
				return "", nil, err
			}
			plain.args = append([]any{photoSuggestionOperands(compiled)}, plain.args...)
			plainCTE = `suggested AS MATERIALIZED (` + photoSuggestionAssetsSQL + `), plain AS MATERIALIZED (SELECT DISTINCT f.asset_id FROM (` + plain.sql + `) matched JOIN photo_files f ON f.node_id=matched.node_id), suggestion_only AS MATERIALIZED (SELECT DISTINCT suggested.asset_id FROM suggested LEFT JOIN plain ON plain.asset_id=suggested.asset_id WHERE plain.asset_id IS NULL), `
			plainJoin = `LEFT JOIN suggestion_only ON suggestion_only.asset_id=member.asset_id`
			plainMatch = `MAX(suggestion_only.asset_id IS NULL)`
		} else {
			if plain, err = photoBrowsePopulation(withoutSuggestion, generation, coverage); err != nil {
				return "", nil, err
			}
			// Excluding suggestions can change which file in the photo matches.
			plainCTE = `plain AS MATERIALIZED (SELECT DISTINCT f.asset_id FROM (` + plain.sql + `) matched JOIN photo_files f ON f.node_id=matched.node_id), `
			if fill {
				// Cache the full suggestion-free result for each eligible photo.
				plainCTE += `suggestion_only AS MATERIALIZED (SELECT DISTINCT f.asset_id FROM eligible JOIN photo_files f ON f.node_id=eligible.node_id LEFT JOIN plain ON plain.asset_id=f.asset_id WHERE plain.asset_id IS NULL), `
			}
			plainJoin = `LEFT JOIN plain ON plain.asset_id=member.asset_id`
			plainMatch = `MAX(plain.asset_id IS NOT NULL)`
		}
	}
	// Ranking starts from the matching files, so a narrow search reads little, and
	// keeps only the sort key, so display columns are read for the returned rows alone.
	candidateCTE, candidateJoin, candidateColumns := `candidates AS MATERIALIZED (`+candidates.SQL+`), `, `LEFT JOIN candidates ON candidates.node_id=eligible.node_id`, "candidates"
	if cached != nil {
		candidateCTE, candidateJoin, candidateColumns = "", "", "eligible"
	}
	cacheRowID := ""
	if fill {
		cacheRowID = `a.rowid cache_rowid,`
	}
	ranking := `WITH eligible AS MATERIALIZED (` + population.sql + `), ` + plainCTE + candidateCTE + `ranked AS MATERIALIZED (
 SELECT a.asset_id,` + cacheRowID + `n.id node_id,n.current_version_id content_version_id,COALESCE(pl.sort_key,'') capture_key,NOT ` + plainMatch + ` suggestion_only,
 CASE WHEN ` + plainMatch + ` THEN COALESCE(MAX(` + candidateColumns + `.tier),0) ELSE MIN(COALESCE(MAX(` + candidateColumns + `.tier),0),3) END tier,
 COALESCE(CASE WHEN ` + plainMatch + ` THEN MAX(CASE WHEN ` + candidateColumns + `.tier=5 THEN ` + candidateColumns + `.score END) END,CASE WHEN ` + plainMatch + ` THEN MAX(CASE WHEN ` + candidateColumns + `.tier=4 THEN ` + candidateColumns + `.score END) END,MAX(CASE WHEN ` + candidateColumns + `.tier=3 THEN ` + candidateColumns + `.score END),MAX(CASE WHEN ` + candidateColumns + `.tier=2 THEN ` + candidateColumns + `.score END),MAX(CASE WHEN ` + candidateColumns + `.tier=1 THEN ` + candidateColumns + `.score END),0) score
 FROM eligible CROSS JOIN photo_files member ON member.node_id=eligible.node_id
 CROSS JOIN photo_assets a ON a.asset_id=member.asset_id ` + strings.TrimPrefix(photoBrowseScopeFrom, `photo_assets a`) + `
 ` + plainJoin + `
 ` + candidateJoin + `
 LEFT JOIN photo_timeline pl ON pl.file_id=f.file_id
 WHERE ` + photoBrowseLiveDisplay + ` AND ` + photoVisibilityPredicate(compiled.photoHidden) + `
 GROUP BY member.asset_id)`
	args := append(append(append([]any(nil), population.args...), plain.args...), candidates.Args...)
	population.relations |= plain.relations
	order := "DESC"
	if compiled.Query.Sort.Direction == "asc" {
		order = "ASC"
	}
	orderBy := ` ORDER BY member.tier ` + order + `,member.score ` + order + `,member.capture_key DESC,member.asset_id ASC`
	if snapshot {
		ranking += ` SELECT member.node_id,member.content_version_id,member.asset_id,row_number() OVER (` + orderBy + `) photo_position FROM ranked member` + orderBy + ` LIMIT ?`
	} else {
		cacheColumns := ""
		if fill {
			cachePlainJoin, cachePlain := "", "1"
			if plainCTE != "" {
				cachePlainJoin = ` LEFT JOIN photo_files pf ON pf.node_id=eligible.node_id LEFT JOIN suggestion_only ON suggestion_only.asset_id=pf.asset_id`
				cachePlain = `suggestion_only.asset_id IS NULL`
			}
			onFirst := `member.asset_id=(SELECT asset_id FROM page LIMIT 1)`
			cacheColumns = `,CASE WHEN ` + onFirst + ` THEN (SELECT json_group_array(json_array(eligible.node_id,candidates.tier,CASE WHEN candidates.score IS NULL THEN NULL ELSE json(printf('%!.17g',candidates.score)) END,` + cachePlain + `)) FROM eligible LEFT JOIN candidates ON candidates.node_id=eligible.node_id` + cachePlainJoin + `) END,CASE WHEN ` + onFirst + ` THEN (SELECT json_group_array(cache_rowid) FROM ranked) END`
		}
		ranking += `, page AS (SELECT * FROM ranked member` + orderBy + ` LIMIT ?)
 SELECT ` + photoBrowseSelect + `,'',member.suggestion_only,(SELECT COUNT(*) FROM ranked)` + cacheColumns + ` FROM page member
 CROSS JOIN photo_assets a ON a.asset_id=member.asset_id ` + strings.TrimPrefix(photoBrowseDisplayFrom, `photo_assets a`) + orderBy
	}
	args = append(args, pageSize)
	statement, args, err := bindQueryPopulation(compiledQueryFragment{args: args, relations: population.relations}, coverage, generation)
	if err != nil {
		return "", nil, err
	}
	if statement == "" {
		statement = ranking
	} else {
		statement = strings.TrimSpace(statement) + ", " + strings.TrimPrefix(ranking, "WITH ")
	}
	return statement, args, nil
}

const photoSuggestionAssetsSQL = `SELECT df.asset_id FROM photo_suggestion_fts JOIN photo_suggestions ps ON ps.id=photo_suggestion_fts.rowid JOIN content_versions sv ON sv.version_id=ps.content_version_id JOIN nodes cur ON cur.id=sv.node_id AND cur.current_version_id=sv.version_id JOIN photo_files df ON df.node_id=sv.node_id JOIN photo_assets da ON da.asset_id=df.asset_id AND da.display_file_id=df.file_id WHERE photo_suggestion_fts MATCH ?`

// photoSuggestionsExist reports whether any pending suggestion text exists, so
// a library with all suggestions decided skips the suggestion-aware passes.
func photoSuggestionsExist(ctx context.Context, q metadataQuerier) (bool, error) {
	var exists bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM photo_suggestion_fts)`).Scan(&exists)
	return exists, err
}

func photoSuggestionOperands(compiled CompiledQuery) string {
	var operands []string
	for _, operand := range compiled.predicate.lexical {
		if operand.content {
			operands = append(operands, "("+operand.match+")")
		}
	}
	return strings.Join(operands, " OR ")
}

// rankedPhotoRows returns the best matches and the number of matching photos.
type photoSearchFill struct {
	read              *photoSearchRead
	rankKey, assetKey [32]byte
}

type photoSearchFirstValue struct{ value string }

func (value *photoSearchFirstValue) Scan(src any) error {
	if src == nil {
		return nil
	}
	var scanned sql.NullString
	if err := scanned.Scan(src); err != nil {
		return err
	}
	value.value = scanned.String
	return nil
}

func rankedPhotoRows(ctx context.Context, q metadataQuerier, compiled CompiledQuery, generation string, coverage CoverageSelection, pageSize int, population *compiledQueryFragment, suggestions bool, fill *photoSearchFill) ([]PhotoBrowseRow, int64, error) {
	run := func(capture bool) ([]PhotoBrowseRow, int64, error) {
		statement, args, err := rankedPhotoStatement(compiled, generation, coverage, pageSize, false, suggestions, population, capture)
		if err != nil {
			return nil, 0, err
		}
		rows, err := q.QueryContext(ctx, statement, args...)
		if err != nil {
			return nil, 0, err
		}
		var total int64
		var items []PhotoBrowseRow
		if capture {
			var ranked, assets photoSearchFirstValue
			items, err = scanPhotoBrowseRows(rows, PhotoBrowsePosition{}, &total, &ranked, &assets)
			if err == nil && len(items) == 0 {
				ranked.value, assets.value = "[]", "[]"
			}
			if err == nil && ranked.value != "" && assets.value != "" {
				fill.read.remember(fill.rankKey, ranked.value)
				fill.read.remember(fill.assetKey, assets.value)
			}
		} else {
			items, err = scanPhotoBrowseRows(rows, PhotoBrowsePosition{}, &total)
		}
		return items, total, err
	}
	items, total, err := run(fill != nil)
	if fill != nil && err != nil && strings.Contains(err.Error(), "subqueries nested too deep") {
		items, total, err = run(false)
		if err == nil {
			_, err = photoSearchRankPopulation(ctx, q, compiled, generation, coverage, fill.read, suggestions)
		}
	}
	return items, total, err
}

var photoBrowseSelect = `a.asset_id,a.kind,a.revision,f.file_id,n.id,v.version_id,n.name,COALESCE(v.mime_type,''),n.created_at,v.blob_hash,f.rotation,f.rating,f.flag,` +
	// Set only when the file's mtime, not a capture date, placed the photo.
	`pl.modified_time,CASE WHEN a.kind='photo' THEN COALESCE(pl.folder_key,'') ELSE '' END,` + photoStackCameraColumns + `,COALESCE(mg.extractor_fingerprint,''),` + photoTechnicalSelect +
	// The sidecar date counts only when the file has none of its own.
	`,CASE WHEN COALESCE(p.capture_sort_key,'')='' THEN (SELECT capture_time FROM photo_sidecar_dates WHERE blob_sha256=v.blob_hash) END`

// scanPhotoBrowseRows scans any columns selected after the browse row into extra.
func scanPhotoBrowseRows(rows *sql.Rows, position PhotoBrowsePosition, extra ...any) ([]PhotoBrowseRow, error) {
	defer func() { _ = rows.Close() }()
	result := make([]PhotoBrowseRow, 0)
	for rows.Next() {
		row := PhotoBrowseRow{position: position}
		dest := []any{&row.AssetID, &row.Kind, &row.Revision, &row.DisplayFileID, &row.NodeID, &row.ContentVersionID, &row.Name, &row.MediaType, &row.ImportTime, &row.sourceHash, &row.Rotation, &row.Rating, &row.Flag, &row.FileModifiedTime, &row.folderKey, &row.cameraMake, &row.cameraModel, &row.bodySerialNumber, &row.metadataFingerprint}
		dest = append(dest, row.Fields.columnPointers()...)
		var sidecarCapture *string
		dest = append(dest, &sidecarCapture, &row.position.Key, &row.MatchedAISuggestion)
		dest = append(dest, extra...)
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		if sidecarCapture != nil {
			precision := string(document.SourceMetadataPrecisionSecond)
			timezone, offset := sidecarCaptureZone(*sidecarCapture)
			row.Fields.CaptureTime = sidecarCapture
			row.Fields.CaptureTimePrecision, row.Fields.CaptureTimeTimezone, row.Fields.CaptureTimeOffset = &precision, &timezone, &offset
		}
		row.position.AssetID = row.AssetID
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, rows.Close()
}

func (s *Store) hydratePhotoPreviews(ctx context.Context, q metadataQuerier, request PhotoBrowseRequest, items []PhotoBrowseRow) error {
	versions := make([]string, len(items))
	for i, row := range items {
		versions[i] = row.ContentVersionID
	}
	previews, err := photoPreviewGenerations(ctx, q, versions, request.Recipes)
	if err != nil {
		return err
	}
	qualities, err := s.photoQualityForVersions(ctx, q, versions)
	if err != nil {
		return err
	}
	for i := range items {
		row := &items[i]
		if signals, ok := qualities.signals[row.ContentVersionID]; ok {
			row.Quality = &signals
		}
		row.QualityUnavailable = qualities.unavailable[row.ContentVersionID]
		row.Previews = make(map[string]PhotoPreviewSlot, 3)
		for _, size := range []string{"grid", "fit", "large"} {
			slot := PhotoPreviewSlot{State: "missing"}
			if row.Kind == PhotoKindVideo && (size == "grid" || !photoPreviewable(row.MediaType)) {
				slot.State = "unsupported"
			}
			if preview, ok := previews[row.ContentVersionID][request.Recipes[size]]; ok {
				if preview.VaultID != s.vaultID || preview.Preview.SourceSHA256 != row.sourceHash {
					return errors.New("preview source binding mismatch")
				}
				slot.State = string(preview.Preview.State)
				slot.Generation = &preview
				if preview.Preview.State == document.VisualPreviewReady && preview.Preview.Output == nil {
					return errors.New("ready preview lacks output")
				}
			}
			row.Previews[size] = slot
		}
	}
	return nil
}

func normalizePhotoBrowseRequest(request PhotoBrowseRequest) (PhotoBrowseRequest, error) {
	if request.JumpMonth != "" {
		if _, err := time.Parse("2006-01", request.JumpMonth); err != nil {
			return request, fmt.Errorf("%w: jump_month must be YYYY-MM", ErrInvalidPhotoQuery)
		}
		if request.Query.Sort.Field != "capture_time" || request.Query.Sort.Direction != "desc" {
			return request, fmt.Errorf("%w: jump_month requires sort capture_time descending", ErrInvalidPhotoQuery)
		}
	}
	if request.PageSize == 0 {
		request.PageSize = DefaultDocumentCatalogPageSize
	}
	if request.PageSize < 1 || request.PageSize > MaxPhotoMapPageSize {
		return request, ErrInvalidPhotoQuery
	}
	var err error
	request.Coverage, err = normalizeCoverageSelection(request.Coverage)
	if err != nil {
		return request, err
	}
	request.Facets, err = normalizeFacetDimensions(request.Facets, photoFacetDimensions)
	if err != nil {
		return request, fmt.Errorf("%w: %w", ErrInvalidPhotoQuery, err)
	}
	return request, nil
}
