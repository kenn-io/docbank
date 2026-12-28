package photostore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/vaultrecord"
	"go.kenn.io/kit/search/sqlquery"
)

const PhotoBrowseConfiguredCoverage = "configured"

type PhotoFlagRow struct {
	AssetID string `json:"asset_id" format:"uuid"`
	Flag    string `json:"flag" enum:",pick,reject"`
}

// LookupPhotoFlags returns current display flags for live, visible assets in ID order.
func (s *Photos) LookupPhotoFlags(ctx context.Context, assetIDs []string) ([]PhotoFlagRow, error) {
	for _, id := range assetIDs {
		if err := corestore.ValidateUUIDv4(id); err != nil {
			return nil, fmt.Errorf("%w: asset ID %q: %w", vaultrecord.ErrInvalidPhotoAsset, id, err)
		}
	}
	encoded, err := json.Marshal(assetIDs, json.FormatNilSliceAsNull(false))
	if err != nil {
		return nil, err
	}
	postgres := s.PostgresSchema != ""
	rows, err := s.DB.QueryContext(ctx, `SELECT a.asset_id,f.flag FROM `+PhotoJoins(PhotoBrowseDisplayFrom, postgres)+
		` WHERE a.asset_id IN (SELECT value FROM `+(corestore.MetadataJSONDialect{Postgres: postgres}).ArrayValues("$1")+`) AND `+PhotoBrowseLiveDisplay+
		` AND `+PhotoVisibilityPredicate(false)+` ORDER BY a.asset_id`, string(encoded))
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
	AssetIDs                  []string `json:"-"`
	// sessionRows replaces PhotoJumpSessionRows in tests with small fixtures.
	SessionRows int `json:"-"`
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
	Generation *processingstore.VisualPreviewGeneration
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
	Position            PhotoBrowsePosition `json:"-"`
	SourceHash          string              `json:"-"`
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

// MaxPhotoSortKeyCharacters bounds the sort key compared across pages so
// every emitted cursor fits the cursor envelope; longer keys tie on this
// prefix and fall back to asset order.
const MaxPhotoSortKeyCharacters = 1024

// MaxPhotoSortKeyBytes is the UTF-8 size of the longest bounded sort key.
const MaxPhotoSortKeyBytes = 4 * MaxPhotoSortKeyCharacters

const PhotoJumpSessionBatch = 256

const PhotoJumpSessionRows = 4 * PhotoJumpSessionBatch

// PhotoBrowseScopeFrom holds only the relations photoBrowseScope.where reads.
const PhotoBrowseScopeFrom = `photo_assets a
 CROSS JOIN photo_files f ON f.file_id=a.display_file_id
 CROSS JOIN nodes n ON n.id=f.node_id`

// PhotoBrowseDisplayFrom: Force the outer relation to be the indexed sort source. Every following join
// uses an ownership key; the member predicate only visits this asset's files.
const PhotoBrowseDisplayFrom = PhotoBrowseScopeFrom + `
 CROSS JOIN content_versions v ON v.version_id=n.current_version_id
 LEFT JOIN source_metadata_heads h ON h.source_sha256=v.blob_hash
 LEFT JOIN source_metadata_generations mg ON mg.generation_id=h.generation_id
 LEFT JOIN photo_technical_metadata p ON p.generation_id=h.generation_id
 LEFT JOIN photo_timeline pl ON pl.file_id=f.file_id`

// PhotoJoins: These join fragments all have ON clauses. SQLite uses CROSS JOIN to
// preserve the selective outer loop, while PostgreSQL uses ordinary joins.
func PhotoJoins(fragment string, postgres bool) string {
	if postgres {
		return strings.ReplaceAll(fragment, "CROSS JOIN", "JOIN")
	}
	return fragment
}

// BindCompiledRead: The query compiler emits anonymous slots in static SQL fragments. Number
// them after composition, in argument order, for PostgreSQL execution. Every
// question mark here is a slot. Keep question marks in values bound as args,
// and use function syntax for PostgreSQL operations that have a ? operator.
func BindCompiledRead(statement string, postgres bool) string {
	if !postgres {
		return statement
	}
	return BindCompiledPostgresRead(statement, 0)
}

func BindCompiledPostgresRead(statement string, offset int) string {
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

const PhotoBrowseLiveDisplay = processingstore.LiveIncludedDisplayPredicate + ` AND n.kind='file'`

func PhotoBrowseEligibleMemberPredicate(hidden bool) string {
	return `EXISTS (
 SELECT 1 FROM photo_files member JOIN photo_assets a ON a.asset_id=member.asset_id
 JOIN photo_files f ON f.file_id=a.display_file_id JOIN nodes n ON n.id=f.node_id
 WHERE member.node_id=cv.node_id AND ` + PhotoBrowseLiveDisplay + ` AND ` + PhotoVisibilityPredicate(hidden) + `)`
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

func PhotoBrowseOrderForBackend(field string, postgres bool) (from, key string, ok bool) {
	switch field {
	case "added_time":
		from = `photo_set_members sm CROSS JOIN photo_assets a ON a.asset_id=sm.asset_id ` + strings.TrimPrefix(PhotoBrowseDisplayFrom, `photo_assets a`)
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
	return PhotoJoins(from, postgres), key, true
}

func ValidatePhotoQuerySort(value query.Query) error {
	if value.Sort.Field == "added_time" && len(value.Filters.SetIDs) != 1 {
		return fmt.Errorf("%w: added_time requires exactly one filters.set_ids album", corestore.ErrInvalidPhotoQuery)
	}
	return nil
}

func PhotoBrowseMissingKeyForBackend(field string, postgres bool) string {
	if field == "capture_time" {
		return "COALESCE(pl.sort_key,'')"
	}
	_, key, _ := PhotoBrowseOrderForBackend(field, postgres)
	return key
}

// PhotoBrowseScope selects the live, visible assets that match a compiled
// photo query in one collection generation.
type PhotoBrowseScope struct {
	Match      CompiledQueryFragment
	postgres   bool
	Coverage   CoverageSelection
	Generation string
	Hidden     bool
	// queue joins the unsettled XMP queue that a queue-restricted match refers to as xq.
	Queue string
}

// NewPhotoBrowseScope checks a configured coverage profile and binds the
// match predicate. The caller normalizes coverage and checks hidden access.
func NewPhotoBrowseScope(
	ctx context.Context, q corestore.MetadataQuerier, compiled CompiledQuery,
	generation string, coverage CoverageSelection, hidden bool,
) (PhotoBrowseScope, error) {
	if coverage.Configuration == PhotoBrowseConfiguredCoverage {
		if err := ValidateSnapshotCoverageProfile(ctx, q, coverage); err != nil {
			return PhotoBrowseScope{}, err
		}
	}
	match, err := PhotoBrowseMatch(compiled, generation, coverage)
	if err != nil {
		return PhotoBrowseScope{}, err
	}
	return PhotoBrowseScope{Match: match, Coverage: coverage, Generation: generation, Hidden: hidden, postgres: compiled.Postgres}, nil
}

func (s PhotoBrowseScope) WithCompiledMatch(compiled CompiledQuery) (PhotoBrowseScope, error) {
	match, err := PhotoBrowseMatch(compiled, s.Generation, s.Coverage)
	if err != nil {
		return PhotoBrowseScope{}, err
	}
	if s.Queue != "" {
		match.SQL = `a.asset_id=xq.asset_id AND (` + match.SQL + `)`
	}
	s.Match = match
	return s, nil
}

// Where filters rows selected from photoBrowseDisplayFrom to the scope.
func (s PhotoBrowseScope) Where() string {
	return PhotoBrowseLiveDisplay + ` AND ` + PhotoVisibilityPredicate(s.Hidden) + ` AND ` + s.Match.SQL
}

// Bind supplies the shared relations the match needs. The statement must use
// where() before any placeholder for extra.
func (s PhotoBrowseScope) Bind(statement string, extra ...any) (string, []any, error) {
	statement, args, err := s.BindFragment(statement, extra...)
	return BindCompiledRead(statement, s.postgres), args, err
}

// BindFragment: Leave slots anonymous until the enclosing search has placed its other arguments.
func (s PhotoBrowseScope) BindFragment(statement string, extra ...any) (string, []any, error) {
	args := append(append([]any(nil), s.Match.Args...), extra...)
	return BindQueryPopulationForBackend(CompiledQueryFragment{
		SQL: statement, Args: args, Relations: s.Match.Relations,
	}, s.Coverage, s.Generation, s.postgres)
}

// photoBrowseProfile is the coverage profile that content predicates bind to,
// or nil to search every headed profile.
func photoBrowseProfile(coverage CoverageSelection) *string {
	if coverage.Configuration == PhotoBrowseConfiguredCoverage {
		return &coverage.ProfileFingerprint
	}
	return nil
}

// withPhotoEligibleMembers limits a compiled query to files of live, visible
// assets. A capture range also limits it to members of assets dated in the
// range, so a ranking window does not cover every photo.
func withPhotoEligibleMembers(compiled CompiledQuery) CompiledQuery {
	parts := []CompiledQueryFragment{compiled.Predicate, {SQL: PhotoBrowseEligibleMemberPredicate(compiled.PhotoHidden)}}
	if seek, args := PhotoCaptureSeekRange(compiled); seek != "" {
		parts = append([]CompiledQueryFragment{{SQL: `n.id IN (SELECT member.node_id FROM photo_timeline pl JOIN photo_assets pa ON pa.display_file_id=pl.file_id JOIN photo_files member ON member.asset_id=pa.asset_id WHERE ` + seek + `)`, Args: args}}, parts...)
	}
	compiled.Predicate = JoinCompiledFragments(parts, ` AND `)
	return compiled
}

// PhotoBrowsePopulation lists the matched files of live, visible assets. With
// duplicates collapsed, a file stays only when no earlier matched copy exists.
func PhotoBrowsePopulation(compiled CompiledQuery, generation string, coverage CoverageSelection) (CompiledQueryFragment, error) {
	if compiled.Query.Filters.CollapseDuplicates {
		matched, err := photoBrowseCollapsedMatch(compiled, generation, coverage)
		if err != nil {
			return CompiledQueryFragment{}, err
		}
		// The bound predicate joins each version to its node.
		matched.SQL = `SELECT n.id AS node_id,cv.version_id AS content_version_id FROM nodes n CROSS JOIN content_versions cv WHERE ` + PhotoBrowseEligibleMemberPredicate(compiled.PhotoHidden) + ` AND ` + matched.SQL
		return matched, nil
	}
	return MatchedPopulation(withPhotoEligibleMembers(compiled), generation, photoBrowseProfile(coverage))
}

// photoBrowseCollapsedMatch binds the query predicate and the exclusion of
// files that have an earlier matched copy. Callers restrict the matched file
// to a live, visible asset; the search for copies also needs that restriction.
func photoBrowseCollapsedMatch(compiled CompiledQuery, generation string, coverage CoverageSelection) (CompiledQueryFragment, error) {
	profile := photoBrowseProfile(coverage)
	matched, err := compiled.BindGeneration(generation, profile)
	if err != nil {
		return CompiledQueryFragment{}, err
	}
	eligible, err := withPhotoEligibleMembers(compiled).BindGeneration(generation, profile)
	if err != nil {
		return CompiledQueryFragment{}, err
	}
	return JoinCompiledFragments([]CompiledQueryFragment{matched, noEarlierDuplicateCopy(eligible)}, ` AND `), nil
}

func PhotoBrowseMatch(compiled CompiledQuery, generation string, coverage CoverageSelection) (CompiledQueryFragment, error) {
	var predicate CompiledQueryFragment
	var err error
	if compiled.Query.Filters.CollapseDuplicates {
		predicate, err = photoBrowseCollapsedMatch(compiled, generation, coverage)
	} else {
		predicate, err = compiled.BindGeneration(generation, photoBrowseProfile(coverage))
	}
	if err != nil {
		return CompiledQueryFragment{}, err
	}
	return WithPhotoCaptureSeek(CompiledQueryFragment{
		SQL:       `EXISTS (SELECT 1 FROM photo_files member JOIN nodes n ON n.id=member.node_id CROSS JOIN content_versions cv WHERE member.asset_id=a.asset_id AND ` + predicate.SQL + `)`,
		Args:      predicate.Args,
		Relations: predicate.Relations,
	}, compiled), nil
}

// WithPhotoCaptureSeek puts a seek on the timeline's sort-key index in front
// of a capture date match, so SQLite starts from the dated photos instead of
// testing every asset. The seek only narrows: the exact test still decides.
// PostgreSQL has no seek: its text collation may order sort keys differently.
func WithPhotoCaptureSeek(match CompiledQueryFragment, compiled CompiledQuery) CompiledQueryFragment {
	seek, args := PhotoCaptureSeekRange(compiled)
	if seek == "" {
		return match
	}
	seek = `a.display_file_id IN (SELECT pl.file_id FROM photo_timeline pl WHERE ` + seek + `)`
	match.SQL = seek + ` AND ` + match.SQL
	match.Args = append(args, match.Args...)
	return match
}

// PhotoCaptureSeekRange is the sort-key range test on pl for the query's
// capture dates, or "" when the backend or the query has none, or when the
// range covers too much of the timeline for a seek to pay.
func PhotoCaptureSeekRange(compiled CompiledQuery) (string, []any) {
	if compiled.Postgres || !compiled.CaptureSeek {
		return "", nil
	}
	return CaptureSeekTerms(compiled.Query.Filters)
}

func CaptureSeekTerms(filters query.Filters) (string, []any) {
	if filters.CaptureAfter == "" && filters.CaptureBefore == "" {
		return "", nil
	}
	lower, upper := CaptureKeyBounds(filters.CaptureAfter, filters.CaptureBefore)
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

// CaptureKeyBounds turns capture_after and capture_before dates into timeline
// sort-key bounds, padded by one day because a sort key is UTC for zoned
// captures while the day is local. An empty bound is left open. The upper
// bound is open for 9999-12-31, whose padded day has no key.
func CaptureKeyBounds(after, before string) (lower, upper string) {
	if t, err := time.Parse(time.DateOnly, after); err == nil {
		lower = t.AddDate(0, 0, -1).Format(time.DateOnly)
	}
	if t, err := time.Parse(time.DateOnly, before); err == nil && t.Before(time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)) {
		upper = t.AddDate(0, 0, 1).Format(time.DateOnly)
	}
	return lower, upper
}

// PhotoTextOperands joins the matches of the non-negated text operands, all
// of them and those that also search retained content.
func PhotoTextOperands(compiled CompiledQuery) (names, content string) {
	var all, retained []string
	for _, operand := range compiled.Predicate.Lexical {
		if operand.Negated {
			continue
		}
		all = append(all, "("+operand.Match+")")
		if operand.Content {
			retained = append(retained, "("+operand.Match+")")
		}
	}
	return strings.Join(all, " OR "), strings.Join(retained, " OR ")
}

// Candidate restriction is safe when removing suggestions cannot make a new
// duplicate match and take the place of a suggested photo.
func photoCanLimitSuggestionCandidates(compiled CompiledQuery) bool {
	if compiled.Predicate.CollapsedSaved {
		return false
	}
	if compiled.Query.Filters.CollapseDuplicates {
		for _, operand := range compiled.Predicate.Lexical {
			if operand.Content && operand.Negated {
				return false
			}
		}
	}
	return true
}

// MarkSuggestionOnlyMatches marks the rows of a page that match the whole
// query only because of a pending suggestion: they drop out when the query
// is evaluated without suggestion text.
func MarkSuggestionOnlyMatches(
	ctx context.Context, q corestore.MetadataQuerier, compiled CompiledQuery,
	generation string, coverage CoverageSelection, hidden bool, items []PhotoBrowseRow, hybrid bool,
) error {
	if _, content := PhotoTextOperands(compiled); content == "" || len(items) == 0 {
		return nil
	}
	if suggestions, err := PhotoSuggestionsExist(ctx, q); err != nil || !suggestions {
		return err
	}
	var candidates map[string]bool
	// Negated suggestion text can change which duplicate represents a match.
	if !compiled.Postgres && photoCanLimitSuggestionCandidates(compiled) {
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
		compiled.WithoutSuggestion = withoutSuggestion
		scope, err := NewPhotoBrowseScope(ctx, q, compiled, generation, coverage, hidden)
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
		statement, args, err := scope.Bind(`SELECT a.asset_id FROM photo_assets a WHERE `+scope.Match.SQL+` AND a.asset_id IN (SELECT value FROM json_each(?))`, string(encoded))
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

func RankedPhotoStatement(compiled CompiledQuery, generation string, coverage CoverageSelection, pageSize int, snapshot, suggestions bool, cached *CompiledQueryFragment, fill bool) (string, []any, error) {
	names, content := PhotoTextOperands(compiled)
	profile := photoBrowseProfile(coverage)
	var population CompiledQueryFragment
	var err error
	if cached != nil {
		population = *cached
	} else if compiled.Query.Filters.CollapseDuplicates {
		// Only live, visible files may represent a set of duplicates.
		population, err = PhotoBrowsePopulation(compiled, generation, coverage)
	} else {
		population, err = MatchedPopulation(compiled, generation, profile)
	}
	if err != nil {
		return "", nil, err
	}
	candidates := sqlquery.Query{SQL: `SELECT 0 node_id,0 tier,0.0 score WHERE 0`}
	if names != "" && cached == nil {
		candidates = PhotoSearchCandidates(names, content, generation, profile)
	}
	// A photo that matches the whole query only with suggestion text ranks no
	// higher than the suggestion tier, below any fully authored match.
	// Without suggestion-searchable text every match is a plain one.
	var plain CompiledQueryFragment
	plainCTE, plainJoin, plainMatch := "", "", "1"
	if cached != nil {
		plainMatch = `MAX(eligible.plain)`
	} else if content != "" && suggestions {
		withoutSuggestion := compiled
		withoutSuggestion.WithoutSuggestion = true
		if fill && photoCanLimitSuggestionCandidates(compiled) {
			// Compare suggested photos and any files competing to represent them.
			candidates := CompiledQueryFragment{SQL: `n.id IN (SELECT pf.node_id FROM photo_files pf JOIN suggested ON suggested.asset_id=pf.asset_id)`}
			if compiled.Query.Filters.CollapseDuplicates {
				// Keep every competing file until duplicate representatives are chosen.
				candidates.SQL = `cv.blob_hash IN (SELECT sv.blob_hash FROM suggested JOIN photo_files sf ON sf.asset_id=suggested.asset_id JOIN nodes sn ON sn.id=sf.node_id JOIN content_versions sv ON sv.version_id=sn.current_version_id AND sv.node_id=sn.id)`
				// The compiled predicate already applies the dates. A timeline seek
				// makes the smaller candidate comparison slower.
				withoutSuggestion.CaptureSeek = false
			}
			withoutSuggestion.Predicate = JoinCompiledFragments([]CompiledQueryFragment{candidates, withoutSuggestion.Predicate}, ` AND `)
			if plain, err = PhotoBrowsePopulation(withoutSuggestion, generation, coverage); err != nil {
				return "", nil, err
			}
			plain.Args = append([]any{photoSuggestionOperands(compiled)}, plain.Args...)
			plainCTE = `suggested AS MATERIALIZED (` + photoSuggestionAssetsSQL + `), plain AS MATERIALIZED (SELECT DISTINCT f.asset_id FROM (` + plain.SQL + `) matched JOIN photo_files f ON f.node_id=matched.node_id), suggestion_only AS MATERIALIZED (SELECT DISTINCT suggested.asset_id FROM suggested LEFT JOIN plain ON plain.asset_id=suggested.asset_id WHERE plain.asset_id IS NULL), `
			plainJoin = `LEFT JOIN suggestion_only ON suggestion_only.asset_id=member.asset_id`
			plainMatch = `MAX(suggestion_only.asset_id IS NULL)`
		} else {
			if plain, err = PhotoBrowsePopulation(withoutSuggestion, generation, coverage); err != nil {
				return "", nil, err
			}
			// Excluding suggestions can change which file in the photo matches.
			plainCTE = `plain AS MATERIALIZED (SELECT DISTINCT f.asset_id FROM (` + plain.SQL + `) matched JOIN photo_files f ON f.node_id=matched.node_id), `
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
	ranking := `WITH eligible AS MATERIALIZED (` + population.SQL + `), ` + plainCTE + candidateCTE + `ranked AS MATERIALIZED (
 SELECT a.asset_id,` + cacheRowID + `n.id node_id,n.current_version_id content_version_id,COALESCE(pl.sort_key,'') capture_key,NOT ` + plainMatch + ` suggestion_only,
 CASE WHEN ` + plainMatch + ` THEN COALESCE(MAX(` + candidateColumns + `.tier),0) ELSE MIN(COALESCE(MAX(` + candidateColumns + `.tier),0),3) END tier,
 COALESCE(CASE WHEN ` + plainMatch + ` THEN MAX(CASE WHEN ` + candidateColumns + `.tier=5 THEN ` + candidateColumns + `.score END) END,CASE WHEN ` + plainMatch + ` THEN MAX(CASE WHEN ` + candidateColumns + `.tier=4 THEN ` + candidateColumns + `.score END) END,MAX(CASE WHEN ` + candidateColumns + `.tier=3 THEN ` + candidateColumns + `.score END),MAX(CASE WHEN ` + candidateColumns + `.tier=2 THEN ` + candidateColumns + `.score END),MAX(CASE WHEN ` + candidateColumns + `.tier=1 THEN ` + candidateColumns + `.score END),0) score
 FROM eligible CROSS JOIN photo_files member ON member.node_id=eligible.node_id
 CROSS JOIN photo_assets a ON a.asset_id=member.asset_id ` + strings.TrimPrefix(PhotoBrowseScopeFrom, `photo_assets a`) + `
 ` + plainJoin + `
 ` + candidateJoin + `
 LEFT JOIN photo_timeline pl ON pl.file_id=f.file_id
 WHERE ` + PhotoBrowseLiveDisplay + ` AND ` + PhotoVisibilityPredicate(compiled.PhotoHidden) + `
 GROUP BY member.asset_id)`
	args := append(append(append([]any(nil), population.Args...), plain.Args...), candidates.Args...)
	population.Relations |= plain.Relations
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
 SELECT ` + PhotoBrowseSelect + `,'',member.suggestion_only,(SELECT COUNT(*) FROM ranked)` + cacheColumns + ` FROM page member
 CROSS JOIN photo_assets a ON a.asset_id=member.asset_id ` + strings.TrimPrefix(PhotoBrowseDisplayFrom, `photo_assets a`) + orderBy
	}
	args = append(args, pageSize)
	statement, args, err := BindQueryPopulation(CompiledQueryFragment{Args: args, Relations: population.Relations}, coverage, generation)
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

// PhotoSuggestionsExist reports whether any pending suggestion text exists, so
// a library with all suggestions decided skips the suggestion-aware passes.
func PhotoSuggestionsExist(ctx context.Context, q corestore.MetadataQuerier) (bool, error) {
	var exists bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM photo_suggestion_fts)`).Scan(&exists)
	return exists, err
}

func photoSuggestionOperands(compiled CompiledQuery) string {
	var operands []string
	for _, operand := range compiled.Predicate.Lexical {
		if operand.Content {
			operands = append(operands, "("+operand.Match+")")
		}
	}
	return strings.Join(operands, " OR ")
}

// PhotoSearchFill: rankedPhotoRows returns the best matches and the number of matching photos.
type PhotoSearchFill struct {
	Read              *PhotoSearchRead
	RankKey, AssetKey [32]byte
}

type PhotoSearchFirstValue struct{ Value string }

func (value *PhotoSearchFirstValue) Scan(src any) error {
	if src == nil {
		return nil
	}
	var scanned sql.NullString
	if err := scanned.Scan(src); err != nil {
		return err
	}
	value.Value = scanned.String
	return nil
}

var PhotoBrowseSelect = `a.asset_id,a.kind,a.revision,f.file_id,n.id,v.version_id,n.name,COALESCE(v.mime_type,''),n.created_at,v.blob_hash,f.rotation,f.rating,f.flag,` +
	// Set only when the file's mtime, not a capture date, placed the photo.
	`pl.modified_time,CASE WHEN a.kind='photo' THEN COALESCE(pl.folder_key,'') ELSE '' END,` + photoStackCameraColumns + `,COALESCE(mg.extractor_fingerprint,''),` + photoTechnicalSelect +
	// The sidecar date counts only when the file has none of its own.
	`,CASE WHEN COALESCE(p.capture_sort_key,'')='' THEN (SELECT capture_time FROM photo_sidecar_dates WHERE blob_sha256=v.blob_hash) END`

// ScanPhotoBrowseRows scans any columns selected after the browse row into extra.
func ScanPhotoBrowseRows(rows *sql.Rows, position PhotoBrowsePosition, extra ...any) ([]PhotoBrowseRow, error) {
	defer func() { _ = rows.Close() }()
	result := make([]PhotoBrowseRow, 0)
	for rows.Next() {
		row := PhotoBrowseRow{Position: position}
		dest := []any{&row.AssetID, &row.Kind, &row.Revision, &row.DisplayFileID, &row.NodeID, &row.ContentVersionID, &row.Name, &row.MediaType, &row.ImportTime, &row.SourceHash, &row.Rotation, &row.Rating, &row.Flag, &row.FileModifiedTime, &row.folderKey, &row.cameraMake, &row.cameraModel, &row.bodySerialNumber, &row.metadataFingerprint}
		dest = append(dest, row.Fields.columnPointers()...)
		var sidecarCapture *string
		dest = append(dest, &sidecarCapture, &row.Position.Key, &row.MatchedAISuggestion)
		dest = append(dest, extra...)
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		if sidecarCapture != nil {
			precision := string(document.SourceMetadataPrecisionSecond)
			timezone, offset := processingstore.SidecarCaptureZone(*sidecarCapture)
			row.Fields.CaptureTime = sidecarCapture
			row.Fields.CaptureTimePrecision, row.Fields.CaptureTimeTimezone, row.Fields.CaptureTimeOffset = &precision, &timezone, &offset
		}
		row.Position.AssetID = row.AssetID
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return result, rows.Close()
}

func (s *Photos) HydratePhotoPreviews(ctx context.Context, q corestore.MetadataQuerier, request PhotoBrowseRequest, items []PhotoBrowseRow) error {
	versions := make([]string, len(items))
	for i, row := range items {
		versions[i] = row.ContentVersionID
	}
	previews, err := PhotoPreviewGenerations(ctx, q, versions, request.Recipes)
	if err != nil {
		return err
	}
	qualities, err := s.PhotoQualityForVersions(ctx, q, versions)
	if err != nil {
		return err
	}
	for i := range items {
		row := &items[i]
		if signals, ok := qualities.Signals[row.ContentVersionID]; ok {
			row.Quality = &signals
		}
		row.QualityUnavailable = qualities.Unavailable[row.ContentVersionID]
		row.Previews = make(map[string]PhotoPreviewSlot, 3)
		for _, size := range []string{"grid", "fit", "large"} {
			slot := PhotoPreviewSlot{State: "missing"}
			if row.Kind == PhotoKindVideo && (size == "grid" || !PhotoPreviewable(row.MediaType)) {
				slot.State = "unsupported"
			}
			if preview, ok := previews[row.ContentVersionID][request.Recipes[size]]; ok {
				if preview.VaultID != s.Vault || preview.Preview.SourceSHA256 != row.SourceHash {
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
