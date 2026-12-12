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
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/docbank/internal/query"
)

const (
	querySnapshotMaxRows      = int64(250000)
	querySnapshotMaxRowBytes  = int64(64 << 10)
	querySnapshotMaxBytes     = int64(512 << 20)
	querySnapshotBuildTimeout = 30 * time.Second
	querySnapshotFacetTimeout = 5 * time.Second
	querySnapshotFacetMembers = int64(250000)
	querySnapshotDefaultPage  = 100
	// querySnapshotPhotoLexicalCap bounds a lexical fallback photo ranking.
	querySnapshotPhotoLexicalCap = int64(1000)
)

// ErrInvalidSnapshotRequest reports an unsupported page size, facet list, or
// facets_only combination.
var ErrInvalidSnapshotRequest = errors.New("invalid snapshot request")

// ErrQuerySnapshotTooLarge reports a row, population, or serialized projection
// that cannot be retained within the snapshot materialization bounds.
var ErrQuerySnapshotTooLarge = errors.New("query snapshot exceeds its materialization limit")

// SnapshotRequest selects one frozen QueryV1 projection and its optional facets.
type SnapshotRequest struct {
	RankPhotos         func(context.Context) (PhotoRanking, error) `json:"-"`
	PhotoProjection    string                                      `json:"-"`
	PhotoRanking       *PhotoRanking                               `json:"-"`
	PhotoHidden        bool                                        `json:"-"`
	ReplacesSnapshotID string                                      `json:"replaces_snapshot_id,omitempty"`
	Photos             bool                                        `json:"photos,omitempty"`
	FacetsOnly         bool                                        `json:"facets_only,omitempty"`
	Query              query.Query                                 `json:"query"`
	Coverage           CoverageSelection                           `json:"coverage"`
	PageSize           int                                         `json:"page_size"`
	Facets             []string                                    `json:"facets"`
}

// SnapshotMember is the exact node/content authority frozen by a snapshot.
type SnapshotMember struct {
	AssetID          string `json:"asset_id,omitempty"`
	NodeID           int64  `json:"node_id"`
	ContentVersionID string `json:"content_version_id"`
	BlobHash         string `json:"blob_hash"`
	Size             int64  `json:"size"`
	Revision         int64  `json:"revision"`
}

// SnapshotTag is one assigned tag observation without live aggregate counts.
type SnapshotTag struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Revision int64  `json:"revision"`
}

// SnapshotRow freezes display metadata around one exact snapshot member.
type SnapshotRow struct {
	SnapshotMember

	SuggestionMatch bool     `json:"suggestion_match,omitzero"`
	MatchedRoles    []string `json:"matched_roles,omitzero"`

	Flag                   *string       `json:"flag,omitzero"`
	Name                   string        `json:"name"`
	Path                   string        `json:"path"`
	MIMEType               string        `json:"mime_type"`
	MediaFamily            string        `json:"media_family"`
	ModifiedAt             string        `json:"modified_at"`
	SortKey                string        `json:"sort_key"`
	Tags                   []SnapshotTag `json:"tags"`
	CollectionIDs          []string      `json:"collection_ids"`
	DisplayCollectionID    string        `json:"display_collection_id"`
	DisplayCollectionLabel *string       `json:"display_collection_label"`
	CoverageState          string        `json:"coverage_state"`
	CoverageBuildID        string        `json:"coverage_build_id"`
	CoverageAttachmentID   string        `json:"coverage_attachment_id"`
	Excerpt                string        `json:"excerpt"`
}

// SnapshotGeneration identifies the native or rendition lexical source used.
type SnapshotGeneration struct {
	Kind         string `json:"kind"`
	GenerationID string `json:"generation_id"`
}

// SnapshotFacetValue is one counted and optionally selected facet value.
type SnapshotFacetValue struct {
	SelectedPersonIDs []string `json:"selected_person_ids,omitzero"`
	Key               string   `json:"key"`
	Label             string   `json:"label"`
	Count             int64    `json:"count"`
	Selected          bool     `json:"selected"`
	Roles             []string `json:"roles,omitzero"`
}

// SnapshotFacet is either a complete count projection or an explicit unavailable result.
type SnapshotFacet struct {
	Dimension string               `json:"dimension"`
	Available bool                 `json:"available"`
	Reason    string               `json:"reason"`
	Total     *int64               `json:"total"`
	Values    []SnapshotFacetValue `json:"values"`
	Missing   *int64               `json:"missing"`
	Other     *int64               `json:"other"`
}

// SnapshotProjection is a complete immutable materialization without cache ownership.
type SnapshotProjection struct {
	SafeDates           bool               `json:"safe_dates,omitempty"`
	Timezone            string             `json:"timezone,omitempty"`
	TimezoneDefaulted   bool               `json:"timezone_defaulted"`
	PhotoProjection     string             `json:"photo_projection,omitempty"`
	PhotoRanking        *PhotoRanking      `json:"photo_ranking,omitempty"`
	Photos              bool               `json:"photos,omitempty"`
	Query               query.Query        `json:"query"`
	Dependencies        []query.Dependency `json:"dependencies"`
	QueryFingerprint    string             `json:"query_fingerprint"`
	MemberHash          string             `json:"member_hash"`
	SnapshotFingerprint string             `json:"snapshot_fingerprint"`
	Generation          SnapshotGeneration `json:"generation"`
	Coverage            CoverageSelection  `json:"coverage"`
	ObservedAt          time.Time          `json:"observed_at"`
	PageSize            int                `json:"page_size"`
	Total               int64              `json:"total"`
	TotalBytes          int64              `json:"total_bytes"`
	Rows                []SnapshotRow      `json:"rows"`
	Facets              []SnapshotFacet    `json:"facets"`
	SerializedBytes     int64              `json:"-"`
}

type snapshotMaterializeOptions struct {
	SearchRead              *photoSearchRead
	SearchKey               [32]byte
	PhotoRanking            *PhotoRanking
	MaterializeFacet        func(context.Context, string) (SnapshotFacet, error)
	MaxRows                 int64
	MaxRowBytes             int64
	MaxSerializedBytes      int64
	FacetMemberLimit        int64
	PhotoLexicalFallbackCap int64
	BuildTimeout            time.Duration
	FacetTimeout            time.Duration
	Now                     func() time.Time
	Charge                  func(rows, bytes int64) error
	Photos                  bool
	SavedQuery              *savedQuerySnapshotInput
	// PageMatch, when set, receives the photos the first page matches, so
	// later facet groups and the page read them instead of searching again.
	PageMatch *compiledQueryFragment
	// SearchMatch, when set, lists the photos the search text matches without
	// the counted filters, so facet groups filter it instead of searching.
	SearchMatch *compiledQueryFragment
	// SearchFilters are the filters SearchMatch already applied.
	SearchFilters query.Filters
}

type savedQuerySnapshotInput struct {
	ID               string
	ExpectedRevision int64
}

func defaultSnapshotMaterializeOptions() snapshotMaterializeOptions {
	return snapshotMaterializeOptions{
		MaxRows: querySnapshotMaxRows, MaxRowBytes: querySnapshotMaxRowBytes,
		MaxSerializedBytes:      querySnapshotMaxBytes,
		FacetMemberLimit:        querySnapshotFacetMembers,
		PhotoLexicalFallbackCap: querySnapshotPhotoLexicalCap,
		BuildTimeout:            querySnapshotBuildTimeout, FacetTimeout: querySnapshotFacetTimeout,
		Now:    time.Now,
		Charge: func(int64, int64) error { return nil },
	}
}

func (options snapshotMaterializeOptions) withDefaults() snapshotMaterializeOptions {
	defaults := defaultSnapshotMaterializeOptions()
	if options.MaxRows == 0 {
		options.MaxRows = defaults.MaxRows
	}
	if options.MaxRowBytes == 0 {
		options.MaxRowBytes = defaults.MaxRowBytes
	}
	if options.MaxSerializedBytes == 0 {
		options.MaxSerializedBytes = defaults.MaxSerializedBytes
	}
	if options.FacetMemberLimit == 0 {
		options.FacetMemberLimit = defaults.FacetMemberLimit
	}
	if options.PhotoLexicalFallbackCap == 0 {
		options.PhotoLexicalFallbackCap = defaults.PhotoLexicalFallbackCap
	}
	if options.BuildTimeout == 0 {
		options.BuildTimeout = defaults.BuildTimeout
	}
	if options.FacetTimeout == 0 {
		options.FacetTimeout = defaults.FacetTimeout
	}
	if options.Now == nil {
		options.Now = defaults.Now
	}
	if options.Charge == nil {
		options.Charge = defaults.Charge
	}
	return options
}

func (s *Store) MaterializeQuerySnapshot(
	ctx context.Context, request SnapshotRequest,
) (SnapshotProjection, error) {
	return s.materializeQuerySnapshot(ctx, request, defaultSnapshotMaterializeOptions())
}

func (s *Store) materializeQuerySnapshot(
	ctx context.Context, request SnapshotRequest, options snapshotMaterializeOptions,
) (SnapshotProjection, error) {
	normalized, err := normalizeQuerySnapshotRequest(request)
	if err != nil {
		return SnapshotProjection{}, err
	}
	projection, _, _, err := s.materializeNormalizedQuerySnapshot(ctx, normalized, options, false)
	return projection, err
}

func (s *Store) materializeNormalizedQuerySnapshot(
	ctx context.Context, request SnapshotRequest, options snapshotMaterializeOptions, retainLease bool,
) (SnapshotProjection, *LexicalGenerationLease, bool, error) {
	postgres := s.postgresSchema != ""
	options = options.withDefaults()
	options.PhotoRanking = request.PhotoRanking
	pageSize, facets := request.PageSize, request.Facets
	coverage, err := normalizeCoverageSelection(request.Coverage)
	if err != nil {
		return SnapshotProjection{}, nil, false, err
	}
	ctx, cancel := context.WithTimeout(ctx, options.BuildTimeout)
	defer cancel()

	var projection SnapshotProjection
	var version uint64
	var observed bool
	if !postgres && request.FacetsOnly && slices.Contains(request.Facets, "capture_day") {
		version, observed = s.syncPhotoSearchVersion(ctx)
	}
	revision, idle := s.writeStamp()
	lease, needsConfirm, err := s.withLexicalGenerationReadLease(ctx, retainLease, func(q metadataQuerier, generation LexicalGeneration) error {
		if request.FacetsOnly {
			options.SearchRead = s.photoSearchReadAfterSync(ctx, revision, idle, version, observed)
		}
		if postgres && request.PhotoRanking != nil {
			return fmt.Errorf("%w: ranked photo snapshots require SQLite", ErrInvalidPhotoQuery)
		}
		value := request.Query
		if options.SavedQuery != nil {
			resolved, resolveErr := (queryResolver{q: q, postgres: postgres}).Resolve(
				ctx, query.ReferenceSaved, options.SavedQuery.ID, true,
			)
			if resolveErr != nil {
				if errors.Is(resolveErr, query.ErrUnknownReference) {
					return fmt.Errorf("saved query %q: %w", options.SavedQuery.ID, ErrNotFound)
				}
				return resolveErr
			}
			if resolved.Dependency.Revision != options.SavedQuery.ExpectedRevision {
				return fmt.Errorf("saved query %s revision is %d, expected %d: %w",
					options.SavedQuery.ID, resolved.Dependency.Revision,
					options.SavedQuery.ExpectedRevision, ErrStaleRevision)
			}
			value = *resolved.Query
		}
		executionValue := value
		if request.PhotoRanking != nil || request.Photos && strings.TrimSpace(value.Text) == "" {
			executionValue.Mode = query.ModeLexical
		}
		options.Photos = request.Photos
		compiler := queryCompiler{photoDisplayMetadata: request.FacetsOnly || options.Photos, photoMetadataSet: request.FacetsOnly}
		compiled, err := compiler.compile(ctx, executionValue, queryResolver{q: q, postgres: postgres})
		if err != nil {
			return err
		}
		if options.SearchRead != nil && !photoSearchEligible(compiled) {
			options.SearchRead = nil
		}
		photoSort := slices.Contains([]string{"capture_time", "import_time", "added_time"}, compiled.Query.Sort.Field)
		if !request.FacetsOnly && !options.Photos && photoSort {
			return compileExpressionError(0, len(compiled.Query.Text), fmt.Sprintf("sort %q is only supported in Photos", compiled.Query.Sort.Field))
		}
		if coverage.Configuration == "configured" {
			if err := validateSnapshotCoverageProfile(ctx, q, coverage); err != nil {
				return err
			}
		}
		projection = SnapshotProjection{
			SafeDates: compiled.safeDates && compiled.Timezone != "",
			Timezone:  compiled.Timezone, TimezoneDefaulted: compiled.TimezoneDefaulted,
			PhotoProjection: request.PhotoProjection, PhotoRanking: request.PhotoRanking, Photos: options.Photos, Query: value, Dependencies: slices.Clone(compiled.Dependencies),
			Coverage: coverage, PageSize: pageSize,
			ObservedAt: options.Now().UTC(), Rows: make([]SnapshotRow, 0), Facets: make([]SnapshotFacet, 0, len(facets)),
			Generation: SnapshotGeneration{Kind: "native"},
		}
		if generation.ID != "" {
			projection.Generation = SnapshotGeneration{Kind: "rendition", GenerationID: generation.ID}
		}
		if !request.FacetsOnly {
			projection.QueryFingerprint, err = query.Fingerprint(projection.Query)
			if err != nil {
				return err
			}
			execution := compiled
			if options.PhotoRanking != nil {
				execution.Query.Sort = query.Sort{Field: "relevance", Direction: "desc"}
			}
			if options.Photos && execution.Query.Sort.Field == "path" {
				execution.Query.Sort.Field = "name"
				execution.Query.Sort.Direction = "asc"
			}
			err = materializeSnapshotRows(ctx, q, execution, generation.ID, coverage, options, &projection)
			if err != nil {
				return err
			}
			projection.MemberHash = snapshotMemberHash(snapshotMembers(projection.Rows))
			if projection.PhotoRanking != nil {
				ranking := *projection.PhotoRanking
				ranking.Members = nil
				projection.PhotoRanking = &ranking
			}
		}
		projection.Facets, err = materializeSnapshotFacets(ctx, q, compiled, generation.ID, coverage, facets, projection.Rows, options, &projection.SerializedBytes)
		if err != nil {
			return err
		}
		if !request.FacetsOnly {
			projection.SnapshotFingerprint, err = snapshotProjectionFingerprint(projection)
			if err != nil {
				return err
			}
		}
		metadataBytes, err := snapshotProjectionMetadataBytes(projection)
		if err != nil {
			return err
		}
		if err := chargeSnapshotMaterialization(options, &projection.SerializedBytes, 0, metadataBytes); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return SnapshotProjection{}, nil, false, err
	}
	return projection, lease, needsConfirm, nil
}

// normalizeQuerySnapshotRequest applies the default page size and validates the
// facet list. A facets_only request must ask for exactly capture_day, and
// capture_day is only available to facets_only requests. Errors wrap
// ErrInvalidSnapshotRequest.
func normalizeQuerySnapshotRequest(request SnapshotRequest) (SnapshotRequest, error) {
	pageSize, err := normalizeSnapshotPageSize(request.PageSize)
	if request.Photos {
		pageSize = request.PageSize
		if pageSize == 0 {
			pageSize = querySnapshotDefaultPage
		}
		err = nil
		if pageSize < 1 || pageSize > 250 {
			err = ErrInvalidPhotoQuery
		}
	}
	if err != nil {
		return SnapshotRequest{}, fmt.Errorf("%w: %w", ErrInvalidSnapshotRequest, err)
	}
	if request.Photos && len(request.Facets) > 0 {
		return SnapshotRequest{}, fmt.Errorf("%w: photo snapshots do not support facets", ErrInvalidSnapshotRequest)
	}
	facets, err := normalizeFacetDimensions(request.Facets, snapshotFacetDimensions[:])
	if err != nil {
		return SnapshotRequest{}, fmt.Errorf("%w: %w", ErrInvalidSnapshotRequest, err)
	}
	if request.FacetsOnly {
		if len(facets) != 1 || facets[0] != "capture_day" {
			return SnapshotRequest{}, fmt.Errorf("%w: facets_only requires capture_day", ErrInvalidSnapshotRequest)
		}
	} else if slices.Contains(facets, "capture_day") {
		return SnapshotRequest{}, fmt.Errorf("%w: capture_day requires facets_only", ErrInvalidSnapshotRequest)
	}
	request.PageSize, request.Facets = pageSize, facets
	return request, nil
}

func normalizeSnapshotPageSize(value int) (int, error) {
	if value == 0 {
		return querySnapshotDefaultPage, nil
	}
	if value != 50 && value != 100 && value != 250 {
		return 0, errors.New("snapshot page size must be 50, 100, or 250")
	}
	return value, nil
}

func validateSnapshotCoverageProfile(ctx context.Context, q metadataQuerier, selection CoverageSelection) error {
	var exists bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM processing_profiles WHERE profile_fingerprint=$1)`, selection.ProfileFingerprint).Scan(&exists); err != nil {
		return err
	}
	if exists {
		_, err := loadProcessingProfile(ctx, q, selection.ProfileFingerprint)
		return err
	}
	return nil
}

func materializeSnapshotRows(
	ctx context.Context, q metadataQuerier, compiled CompiledQuery, generationID string,
	coverage CoverageSelection, options snapshotMaterializeOptions, projection *SnapshotProjection,
) error {
	if err := chargeSnapshotMaterialization(options, &projection.SerializedBytes, 0, 2); err != nil {
		return err
	}
	var population compiledQueryFragment
	var err error
	if options.Photos {
		var suggestions bool
		if !compiled.postgres {
			suggestions, err = photoSuggestionsExist(ctx, q)
			if err != nil {
				return err
			}
		}
		limit := options.MaxRows
		if options.PhotoRanking != nil && options.PhotoRanking.ActualMode == query.ModeLexical {
			limit = min(limit, options.PhotoLexicalFallbackCap)
		}
		population, err = photoSnapshotPopulation(compiled, generationID, coverage, limit, suggestions)
		if options.PhotoRanking != nil && (options.PhotoRanking.Members != nil || options.PhotoRanking.ActualMode != query.ModeLexical) {
			population, err = rankedPhotoSnapshotPopulation(options.PhotoRanking)
		}
	} else {
		population, err = matchedPopulation(compiled, generationID, nil)
	}
	if err != nil {
		return err
	}
	statement, args, err := bindQueryPopulationForBackend(population, coverage, generationID, compiled.postgres)
	if err != nil {
		return err
	}
	var photos []PhotoBrowseRow
	var photoRowBytes []int64
	var roleRowBytes []int64
	annotatePhotos := options.Photos && options.PhotoRanking != nil &&
		(options.PhotoRanking.ActualMode == query.ModeLexical || options.PhotoRanking.ActualMode == "hybrid")
	photoColumns := `'','',NULL`
	photoOrder := ""
	if options.Photos {
		position := "printf('%020d',m.photo_position)"
		if compiled.postgres {
			position = "lpad(CAST(m.photo_position AS text),20,'0')"
		}
		photoColumns = `m.asset_id,` + position + `,(SELECT f.flag FROM photo_files f JOIN photo_assets a ON a.display_file_id=f.file_id WHERE a.asset_id=m.asset_id)`
		photoOrder = ` ORDER BY m.photo_position`
	}
	coverageCTE, coverageJoin, coverageColumns := "", "", `'', '', ''`
	if coverage.Configuration == "configured" {
		coverageCTE = `, coverage_members AS (SELECT node_id FROM matched_members), ` + processingCoverageCTEForBackend(compiled.postgres)
		coverageJoin = `LEFT JOIN processing_coverage pc ON pc.node_id=n.id AND pc.version_id=cv.version_id`
		coverageColumns = `COALESCE(pc.state,''), COALESCE(pc.build_id,''), COALESCE(pc.attachment_id,'')`
		args = append(args, coverage.ProfileFingerprint, generationID)
	}
	if !options.Photos && compiled.Query.Sort.Field == "document_date" {
		photoColumns = `'',COALESCE(` + documentDateSortExpression(compiled.safeDates) + `,''),NULL`
		args = append(args, compiled.eventState.InputEpoch, compiled.eventState.ContractVersion, compiled.eventState.DeriverFingerprint)
	}
	collections := "json_group_array(ingest_id ORDER BY ingest_id)"
	tags := "json_group_array(json_object('id',id,'name',name,'revision',revision))"
	if compiled.postgres {
		collections = "CAST(json_agg(ingest_id ORDER BY ingest_id) AS text)"
		tags = "CAST(json_agg(json_build_object('id',id,'name',name,'revision',revision) ORDER BY id) AS text)"
	}
	// Read scoped collections once: repeated references expand the photo
	// population enough to exceed SQLite's subquery limit.
	read := `WITH RECURSIVE
		matched_members AS MATERIALIZED (` + statement + `),
		parent_dirs AS (
			SELECT DISTINCT n.parent_id FROM nodes n JOIN matched_members m ON m.node_id=n.id
		), dir_paths(dir_id,id,parent_id,path) AS (
			SELECT n.id,n.id,n.parent_id,n.name FROM nodes n JOIN parent_dirs d ON d.parent_id=n.id
			UNION ALL
			SELECT p.dir_id,n.id,n.parent_id,
				CASE WHEN n.name='' THEN '/'||p.path ELSE n.name||'/'||p.path END
			FROM nodes n JOIN dir_paths p ON n.id=p.parent_id
		), ` + matchedCollectionMembershipSQL(compiled.postgres) + `,
		row_collections AS (
			SELECT node_id,` + collections + ` collection_ids,
				MIN(ingest_id) display_collection_id
			FROM collection_members GROUP BY node_id
		)` + coverageCTE + `
		SELECT n.id,cv.version_id,cv.blob_hash,cv.size,n.revision,n.name,dp.path||'/'||n.name,
			COALESCE(cv.mime_type,''),n.modified_at,
			COALESCE((SELECT ` + tags + `
				FROM (SELECT t.id,t.name,t.revision FROM node_tags nt JOIN tags t ON t.id=nt.tag_id
					WHERE nt.node_id=n.id ORDER BY t.id)),'[]'),
			COALESCE(rc.collection_ids,'[]'),COALESCE(rc.display_collection_id,''),l.label,
			` + coverageColumns + `,` + photoColumns + `
		FROM matched_members m JOIN nodes n ON n.id=m.node_id
		JOIN content_versions cv ON cv.node_id=n.id AND cv.version_id=m.content_version_id
		LEFT JOIN row_collections rc ON rc.node_id=n.id
		LEFT JOIN collection_labels l ON l.ingest_id=rc.display_collection_id
		JOIN dir_paths dp ON dp.dir_id=n.parent_id AND dp.parent_id IS NULL ` + coverageJoin + photoOrder
	rows, err := q.QueryContext(ctx, bindCompiledRead(read, compiled.postgres), args...)
	if err != nil {
		return fmt.Errorf("materializing query snapshot rows: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if options.Photos && options.PhotoRanking != nil && options.PhotoRanking.ActualMode == query.ModeLexical && int64(len(projection.Rows)) == options.PhotoLexicalFallbackCap {
			ranking := *projection.PhotoRanking
			ranking.Truncated = true
			projection.PhotoRanking = &ranking
			break
		}
		if int64(len(projection.Rows)) >= options.MaxRows {
			return fmt.Errorf("%w: more than %d rows", ErrQuerySnapshotTooLarge, options.MaxRows)
		}
		var row SnapshotRow
		var tagsJSON, collectionsJSON []byte
		var displayLabel sql.NullString
		if err := rows.Scan(&row.NodeID, &row.ContentVersionID, &row.BlobHash, &row.Size, &row.Revision,
			&row.Name, &row.Path, &row.MIMEType, &row.ModifiedAt, &tagsJSON, &collectionsJSON,
			&row.DisplayCollectionID, &displayLabel, &row.CoverageState, &row.CoverageBuildID,
			&row.CoverageAttachmentID, &row.AssetID, &row.SortKey, &row.Flag); err != nil {
			return fmt.Errorf("scanning query snapshot row: %w", err)
		}
		if int64(len(tagsJSON)) > options.MaxRowBytes || int64(len(collectionsJSON)) > options.MaxRowBytes {
			return fmt.Errorf("%w: row %d membership projection exceeds %d bytes", ErrQuerySnapshotTooLarge, row.NodeID, options.MaxRowBytes)
		}
		if string(tagsJSON) != "[]" {
			if err := json.Unmarshal(tagsJSON, &row.Tags); err != nil {
				return fmt.Errorf("decoding snapshot tags: %w", err)
			}
		}
		if err := json.Unmarshal(collectionsJSON, &row.CollectionIDs); err != nil {
			return fmt.Errorf("decoding snapshot collections: %w", err)
		}
		if row.Tags == nil {
			row.Tags = make([]SnapshotTag, 0)
		}
		if row.CollectionIDs == nil {
			row.CollectionIDs = make([]string, 0)
		}
		if displayLabel.Valid {
			row.DisplayCollectionLabel = new(displayLabel.String)
		}
		row.MediaFamily = query.ClassifyMedia(row.MIMEType, row.Name)
		if !options.Photos && compiled.Query.Sort.Field != "document_date" {
			row.SortKey, err = snapshotSortKey(row, compiled.Query.Sort.Field)
		}
		if err != nil {
			return err
		}
		encoded, err := json.Marshal(row)
		if err != nil {
			return fmt.Errorf("encoding query snapshot row: %w", err)
		}
		rowBytes := int64(len(encoded))
		if rowBytes > options.MaxRowBytes {
			return fmt.Errorf("%w: row %d encodes to %d bytes", ErrQuerySnapshotTooLarge, row.NodeID, rowBytes)
		}
		if len(projection.Rows) != 0 {
			rowBytes++ // JSON array separator; container brackets were charged before the query.
		}
		if err := chargeSnapshotMaterialization(options, &projection.SerializedBytes, 1, rowBytes); err != nil {
			return err
		}
		projection.TotalBytes += row.Size
		projection.Rows = append(projection.Rows, row)
		if !options.Photos && len(compiled.roleMatches) > 0 {
			roleRowBytes = append(roleRowBytes, int64(len(encoded)))
		}
		if annotatePhotos {
			photos = append(photos, PhotoBrowseRow{AssetID: row.AssetID})
			photoRowBytes = append(photoRowBytes, int64(len(encoded)))
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("materializing query snapshot rows: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("closing query snapshot rows: %w", err)
	}
	if annotatePhotos {
		if err := markSuggestionOnlyMatches(ctx, q, compiled, generationID, coverage, compiled.photoHidden, photos, options.PhotoRanking.ActualMode == "hybrid"); err != nil {
			return err
		}
		for i, photo := range photos {
			if !photo.MatchedAISuggestion {
				continue
			}
			row := &projection.Rows[i]
			row.SuggestionMatch = true
			encoded, err := json.Marshal(row)
			if err != nil {
				return fmt.Errorf("encoding query snapshot row: %w", err)
			}
			rowBytes := int64(len(encoded))
			if rowBytes > options.MaxRowBytes {
				return fmt.Errorf("%w: row %d encodes to %d bytes", ErrQuerySnapshotTooLarge, row.NodeID, options.MaxRowBytes)
			}
			if err := chargeSnapshotMaterialization(options, &projection.SerializedBytes, 0, rowBytes-photoRowBytes[i]); err != nil {
				return err
			}
		}
	}
	if !options.Photos && len(compiled.roleMatches) > 0 {
		if err := annotateMatchedRoles(ctx, q, compiled, generationID, coverage, projection.Rows); err != nil {
			return err
		}
		for i, row := range projection.Rows {
			encoded, err := json.Marshal(row)
			if err != nil {
				return err
			}
			size := int64(len(encoded))
			if size > options.MaxRowBytes {
				return ErrQuerySnapshotTooLarge
			}
			if err := chargeSnapshotMaterialization(options, &projection.SerializedBytes, 0, size-roleRowBytes[i]); err != nil {
				return err
			}
		}
	}
	projection.Total = int64(len(projection.Rows))
	if options.Photos {
		slices.SortFunc(projection.Rows, func(a, b SnapshotRow) int { return strings.Compare(a.SortKey, b.SortKey) })
	} else {
		sortSnapshotRows(projection.Rows, compiled.Query.Sort)
	}
	return nil
}

func snapshotSortKey(row SnapshotRow, field string) (string, error) {
	switch field {
	case "name":
		return row.Name, nil
	case "path":
		return row.Path, nil
	case "modified_at":
		key, err := query.TimestampKey(row.ModifiedAt)
		if err != nil {
			return "", fmt.Errorf("node %d has invalid modified timestamp: %w", row.NodeID, err)
		}
		return key, nil
	case "size":
		return strconv.FormatInt(row.Size, 10), nil
	case "media_type":
		return query.NormalizeMediaType(row.MIMEType), nil
	default:
		return "", errors.New("unsupported snapshot sort")
	}
}

func sortSnapshotRows(rows []SnapshotRow, order query.Sort) {
	slices.SortStableFunc(rows, func(left, right SnapshotRow) int {
		var result int
		if order.Field == "document_date" {
			if left.SortKey == "" && right.SortKey != "" {
				return 1
			}
			if right.SortKey == "" && left.SortKey != "" {
				return -1
			}
		}
		if order.Field == "size" {
			result = cmp.Compare(left.Size, right.Size)
		} else {
			result = strings.Compare(left.SortKey, right.SortKey)
		}
		if order.Direction == "desc" {
			result = -result
		}
		if result != 0 {
			return result
		}
		if order.Field == "document_date" {
			if result = strings.Compare(left.Path, right.Path); result != 0 {
				return result
			}
		}
		if result = cmp.Compare(left.NodeID, right.NodeID); result != 0 {
			return result
		}
		return strings.Compare(left.ContentVersionID, right.ContentVersionID)
	})
}

func snapshotMembers(rows []SnapshotRow) []SnapshotMember {
	members := make([]SnapshotMember, len(rows))
	for i := range rows {
		members[i] = rows[i].SnapshotMember
	}
	return members
}

func snapshotMemberHash(members []SnapshotMember) string {
	members = slices.Clone(members)
	slices.SortFunc(members, func(left, right SnapshotMember) int {
		if result := cmp.Compare(left.NodeID, right.NodeID); result != 0 {
			return result
		}
		return strings.Compare(left.ContentVersionID, right.ContentVersionID)
	})
	digest := sha256.New()
	for _, member := range members {
		_, _ = fmt.Fprintf(digest, "%d:%s\n", member.NodeID, member.ContentVersionID)
		if member.AssetID != "" {
			_, _ = fmt.Fprintf(digest, "asset:%s\n", member.AssetID)
		}
	}
	return hex.EncodeToString(digest.Sum(nil))
}

type snapshotFingerprintPayload struct {
	SafeDates         bool               `json:"safe_dates,omitempty"`
	Timezone          string             `json:"timezone,omitempty"`
	TimezoneDefaulted bool               `json:"timezone_defaulted,omitempty"`
	PhotoRanking      *PhotoRanking      `json:"photo_ranking,omitempty"`
	Photos            bool               `json:"photos"`
	Query             query.Query        `json:"query"`
	Dependencies      []query.Dependency `json:"dependencies"`
	Generation        SnapshotGeneration `json:"generation"`
	Coverage          CoverageSelection  `json:"coverage"`
	Rows              []SnapshotRow      `json:"rows"`
	Facets            []SnapshotFacet    `json:"facets"`
}

func snapshotProjectionFingerprint(projection SnapshotProjection) (string, error) {
	digest := sha256.New()
	err := json.MarshalWrite(digest, snapshotFingerprintPayload{
		SafeDates: projection.SafeDates,
		Timezone:  projection.Timezone, TimezoneDefaulted: projection.TimezoneDefaulted,
		PhotoRanking: projection.PhotoRanking, Photos: projection.Photos, Query: projection.Query, Dependencies: projection.Dependencies, Generation: projection.Generation,
		Coverage: projection.Coverage, Rows: projection.Rows, Facets: projection.Facets,
	}, json.Deterministic(true))
	if err != nil {
		return "", fmt.Errorf("encoding snapshot fingerprint: %w", err)
	}
	return "sha256:" + hex.EncodeToString(digest.Sum(nil)), nil
}

func snapshotProjectionMetadataBytes(projection SnapshotProjection) (int64, error) {
	metadata := projection
	metadata.Rows = nil
	metadata.Facets = nil
	encoded, err := json.Marshal(metadata)
	if err != nil {
		return 0, fmt.Errorf("encoding snapshot metadata: %w", err)
	}
	return int64(len(encoded)), nil
}

func chargeSnapshotMaterialization(
	options snapshotMaterializeOptions, used *int64, rows, bytes int64,
) error {
	if bytes < 0 || *used > options.MaxSerializedBytes-bytes {
		return fmt.Errorf("%w: serialized projection exceeds %d bytes", ErrQuerySnapshotTooLarge, options.MaxSerializedBytes)
	}
	if err := options.Charge(rows, bytes); err != nil {
		return err
	}
	*used += bytes
	return nil
}
