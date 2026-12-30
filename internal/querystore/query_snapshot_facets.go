package querystore

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/query"
	"golang.org/x/text/cases"
)

var photoFacetDimensions = []string{compiledCameraField, compiledLensField, snapshotFacetYear, compiledLocationField, compiledSetField, snapshotFacetRating, snapshotFacetFlag, snapshotFacetLabel}

var snapshotFacetDimensions = [...]string{
	"collections", snapshotFacetTags, snapshotFacetMediaFamily, "extension", "modified", "size", snapshotFacetTextCoverage, snapshotFacetDuplicates, "person_role", "capture_day",
}

const (
	snapshotFacetTags         = "tags"
	snapshotFacetMediaFamily  = "media_family"
	snapshotFacetTextCoverage = "text_coverage"
	snapshotFacetDuplicates   = "duplicates"
	snapshotFacetYear         = "year"
	snapshotFacetRating       = "rating"
	snapshotFacetFlag         = "flag"
	snapshotFacetLabel        = "label"
)

func normalizeFacetDimensions(values, dimensions []string) ([]string, error) {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		if !slices.Contains(dimensions, value) {
			return nil, errors.New("unknown snapshot facet dimension")
		}
		if _, duplicate := seen[value]; duplicate {
			return nil, errors.New("duplicate snapshot facet dimension")
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result, nil
}

func materializeSnapshotFacets(
	ctx context.Context, q corestore.MetadataQuerier, compiled photostore.CompiledQuery, generationID string,
	coverage photostore.CoverageSelection, dimensions []string, rows []SnapshotRow, options SnapshotMaterializeOptions, used *int64,
) ([]photostore.SnapshotFacet, error) {
	result := make([]photostore.SnapshotFacet, 0, len(dimensions))
	if err := chargeSnapshotMaterialization(options, used, 0, 2); err != nil {
		return nil, err
	}
	if len(dimensions) == 0 {
		return result, nil
	}
	facetCtx, cancel := context.WithTimeout(ctx, options.FacetTimeout)
	defer cancel()
	for index, dimension := range dimensions {
		if dimension == snapshotFacetTextCoverage && coverage.Configuration != "configured" {
			facet := unavailableSnapshotFacet(dimension, "coverage_unconfigured")
			if err := appendChargedSnapshotFacet(&result, facet, options, used); err != nil {
				return nil, err
			}
			continue
		}
		var facet photostore.SnapshotFacet
		var err error
		switch {
		case dimension == "person_role":
			facet, err = materializePersonRoleFacet(facetCtx, q, compiled, generationID, coverage, options.FacetMemberLimit)
		case dimension == "capture_day":
			facet, err = MaterializeCaptureDayFacet(facetCtx, q, compiled, generationID, coverage, options.FacetMemberLimit, options.MaxSerializedBytes, options.SearchRead)
		case options.MaterializeFacet != nil:
			facet, err = options.MaterializeFacet(facetCtx, dimension)
		default:
			facet, err = materializeSnapshotFacet(facetCtx, q, compiled, generationID, coverage, dimension, rows, options.FacetMemberLimit)
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if facetCtx.Err() != nil {
				for _, remaining := range dimensions[index:] {
					facet := unavailableSnapshotFacet(remaining, "time_budget_exceeded")
					if err := appendChargedSnapshotFacet(&result, facet, options, used); err != nil {
						return nil, err
					}
				}
				break
			}
			return nil, err
		}
		if err := appendChargedSnapshotFacet(&result, facet, options, used); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func appendChargedSnapshotFacet(
	result *[]photostore.SnapshotFacet, facet photostore.SnapshotFacet, options SnapshotMaterializeOptions, used *int64,
) error {
	encoded, err := json.Marshal(facet)
	if err != nil {
		return fmt.Errorf("encoding snapshot facet: %w", err)
	}
	bytes := int64(len(encoded))
	if len(*result) != 0 {
		bytes++ // JSON array separator; container brackets are charged by the caller.
	}
	if err := chargeSnapshotMaterialization(options, used, 0, bytes); err != nil {
		return err
	}
	*result = append(*result, facet)
	return nil
}

type snapshotFacetObservation struct {
	counts  map[string]int64
	labels  map[string]string
	total   int64
	missing int64
}

func materializeSnapshotFacet(
	ctx context.Context, q corestore.MetadataQuerier, compiled photostore.CompiledQuery, generationID string,
	coverage photostore.CoverageSelection, dimension string, snapshotRows []SnapshotRow, memberLimit int64,
) (photostore.SnapshotFacet, error) {
	facetQuery := QueryWithoutSnapshotFacet(compiled.Query, dimension)
	if dimension != snapshotFacetDuplicates && reflect.DeepEqual(facetQuery.Filters, compiled.Query.Filters) {
		return materializeSnapshotFacetFromRows(ctx, q, compiled.Query, dimension, snapshotRows, memberLimit)
	}
	facetCompiled, err := (QueryCompiler{}).Compile(ctx, facetQuery, QueryResolver{Q: q, Postgres: compiled.Postgres})
	if err != nil {
		return photostore.SnapshotFacet{}, err
	}
	population, err := photostore.MatchedPopulation(facetCompiled, generationID, nil)
	if err != nil {
		return photostore.SnapshotFacet{}, err
	}
	statement, args, err := photostore.BindQueryPopulationForBackend(population, coverage, generationID, compiled.Postgres)
	if err != nil {
		return photostore.SnapshotFacet{}, err
	}
	identity := `CAST(n.id AS TEXT)`
	ctes, join, key, label := "", "", `''`, `''`
	switch dimension {
	case "collections":
		ctes = `, ` + CollectionMembershipSQL(compiled.Postgres)
		join = `LEFT JOIN collection_members cm ON cm.node_id=n.id LEFT JOIN collection_labels cl ON cl.ingest_id=cm.ingest_id`
		key, label = `COALESCE(cm.ingest_id,'')`, `COALESCE(cl.label,cm.ingest_id,'')`
	case snapshotFacetTags:
		join = `LEFT JOIN node_tags nt ON nt.node_id=n.id LEFT JOIN tags t ON t.id=nt.tag_id`
		key, label = `COALESCE(t.id,'')`, `COALESCE(t.name,'')`
	case snapshotFacetTextCoverage:
		ctes = `, coverage_members AS (SELECT node_id FROM matched_members), ` + photostore.ProcessingCoverageCTEForBackend(compiled.Postgres)
		join = `JOIN processing_coverage pc ON pc.node_id=n.id AND pc.version_id=cv.version_id`
		key, label = `pc.state`, `pc.state`
		args = append(args, coverage.ProfileFingerprint, generationID)
	case snapshotFacetDuplicates:
		ctes = `, ` + processingstore.CurrentContentMembershipCTE
		key = `CASE WHEN EXISTS(SELECT 1 FROM current_content_members peer WHERE peer.blob_hash=cv.blob_hash AND peer.node_id<>n.id) THEN 'duplicate' ELSE 'unique' END`
	}
	order := ""
	if dimension != snapshotFacetDuplicates {
		order = ` ORDER BY ` + identity + `,facet_key`
	}
	read := `WITH matched_members AS (` + statement + `)` + ctes + `
		SELECT ` + identity + `,n.name,COALESCE(cv.mime_type,''),cv.size,n.modified_at,` + key + ` AS facet_key,` + label + `
		FROM matched_members m JOIN nodes n ON n.id=m.node_id
		JOIN content_versions cv ON cv.node_id=n.id AND cv.version_id=m.content_version_id
		` + join + order
	rows, err := q.QueryContext(ctx, photostore.BindCompiledRead(read, compiled.Postgres), args...)
	if err != nil {
		return photostore.SnapshotFacet{}, fmt.Errorf("materializing %s facet: %w", dimension, err)
	}
	defer func() { _ = rows.Close() }()
	observation, limited, err := observeSnapshotFacet(rows, dimension, memberLimit, func() (string, string, string, error) {
		var size int64
		var id, name, mimeType, modifiedAt, value, label string
		err := rows.Scan(&id, &name, &mimeType, &size, &modifiedAt, &value, &label)
		if dimension == snapshotFacetDuplicates {
			label = value
		}
		if dimension != "collections" && dimension != snapshotFacetTags && dimension != snapshotFacetTextCoverage && dimension != snapshotFacetDuplicates {
			value = snapshotFacetScalarValue(dimension, name, mimeType, modifiedAt, size)
			label = value
		}
		return id, value, label, err
	})
	if err != nil {
		return photostore.SnapshotFacet{}, fmt.Errorf("materializing %s facet: %w", dimension, err)
	}
	if limited {
		return unavailableSnapshotFacet(dimension, "member_budget_exceeded"), nil
	}
	return finishSnapshotFacet(ctx, q, compiled.Query, dimension, observation)
}

// MaterializeCaptureDayFacet counts every live photo asset in scope by its
// recorded calendar day. The member limit bounds the number of distinct days,
// not photos, so large libraries still get a timeline.
func MaterializeCaptureDayFacet(
	ctx context.Context, q corestore.MetadataQuerier, compiled photostore.CompiledQuery, generation string,
	coverage photostore.CoverageSelection, dayLimit, maxBytes int64, read *photostore.PhotoSearchRead,
) (photostore.SnapshotFacet, error) {
	defer RaisePhotoScanPageCache(ctx, q, compiled.Postgres)()
	// The counts below cover Library photos only, so duplicate eligibility must too.
	compiled.PhotoHidden = false
	var match photostore.CompiledQueryFragment
	var err error
	if !compiled.Postgres && photostore.PhotoFiltersDisplayOnly(compiled.Query) {
		match, err = photoSearchRemainder(ctx, q, compiled.Query, query.Filters{}, false, generation, coverage)
	} else {
		match, err = photostore.PhotoBrowseMatch(compiled, generation, coverage)
	}
	if err != nil {
		return photostore.SnapshotFacet{}, err
	}
	var yearKey [32]byte
	seedYear := false
	if read != nil {
		unpicked := PhotoSearchUnpicked(compiled.Query)
		listed, searchKey, hit, err := LookupPhotoSearchMatch(ctx, q, unpicked, false, generation, coverage, read)
		if err != nil {
			return photostore.SnapshotFacet{}, err
		}
		if reflect.DeepEqual(QueryWithoutSnapshotFacet(compiled.Query, snapshotFacetYear).Filters, compiled.Query.Filters) {
			options := SnapshotMaterializeOptions{SearchKey: searchKey, SearchFilters: unpicked.Filters, FacetMemberLimit: dayLimit, MaxSerializedBytes: maxBytes}
			yearKey, err = photoFacetKey(options, compiled, coverage, snapshotFacetYear)
			if err != nil {
				return photostore.SnapshotFacet{}, err
			}
			seedYear = true
		}
		if !hit && !reflect.DeepEqual(unpicked.Filters, compiled.Query.Filters) {
			listed, err = ListPhotoSearchMatch(ctx, q, unpicked, false, generation, coverage, read)
			if err != nil {
				return photostore.SnapshotFacet{}, err
			}
			hit = true
		}
		if hit {
			remaining, err := photoSearchRemainder(ctx, q, compiled.Query, unpicked.Filters, false, generation, coverage)
			if err != nil {
				return photostore.SnapshotFacet{}, err
			}
			match = photostore.JoinCompiledFragments([]photostore.CompiledQueryFragment{listed, remaining}, ` AND `)
		}
	}
	statement, args, err := photostore.BindQueryPopulationForBackend(photostore.CompiledQueryFragment{
		SQL: `SELECT COALESCE(pl.day,''),COUNT(*) FROM ` + photostore.PhotoJoins(photostore.PhotoBrowseScopeFrom, compiled.Postgres) +
			` LEFT JOIN photo_timeline pl ON pl.file_id=f.file_id` +
			` WHERE ` + photostore.PhotoBrowseLiveDisplay + ` AND ` + photostore.PhotoVisibilityPredicate(false) + ` AND ` + match.SQL +
			` GROUP BY COALESCE(pl.day,'') ORDER BY COALESCE(pl.day,'') DESC`,
		Args: match.Args, Relations: match.Relations,
	}, coverage, generation, compiled.Postgres)
	if err != nil {
		return photostore.SnapshotFacet{}, err
	}
	rows, err := q.QueryContext(ctx, photostore.BindCompiledRead(statement, compiled.Postgres), args...)
	if err != nil {
		return photostore.SnapshotFacet{}, err
	}
	defer func() { _ = rows.Close() }()
	values := make([]photostore.SnapshotFacetValue, 0)
	var total, missing, yearBytes int64
	var yearCounts map[string]int64
	var yearLabels map[string]string
	if seedYear {
		yearCounts = make(map[string]int64)
		yearLabels = make(map[string]string)
	}
	for rows.Next() {
		var day string
		var count int64
		if err := rows.Scan(&day, &count); err != nil {
			return photostore.SnapshotFacet{}, err
		}
		total += count
		if day == "" {
			missing = count
			continue
		}
		if int64(len(values)) >= dayLimit {
			return unavailableSnapshotFacet("capture_day", "member_budget_exceeded"), nil
		}
		values = append(values, photostore.SnapshotFacetValue{Key: day, Label: day, Count: count})
		if seedYear {
			runes := []rune(day)
			if len(runes) > 4 {
				runes = runes[:4]
			}
			year := string(runes)
			yearCounts[year] += count
			yearLabels[year] = year
			yearBytes += count * int64(len(year))
		}
	}
	if err := rows.Err(); err != nil {
		return photostore.SnapshotFacet{}, err
	}
	if err := ctx.Err(); err != nil {
		return photostore.SnapshotFacet{}, err
	}
	if seedYear && total <= dayLimit && 36*total+yearBytes <= maxBytes {
		value := photostore.PhotoFacetMemoValue{Dimension: snapshotFacetYear, Counts: yearCounts, Labels: yearLabels, Total: total, Missing: missing, Bytes: yearBytes}
		encoded, err := json.Marshal(value)
		if err != nil {
			return photostore.SnapshotFacet{}, err
		}
		read.Remember(yearKey, string(encoded))
	}
	other := int64(0)
	return photostore.SnapshotFacet{
		Dimension: "capture_day", Available: true, Total: &total, Missing: &missing, Other: &other, Values: values,
	}, nil
}

func materializeSnapshotFacetFromRows(
	ctx context.Context, q corestore.MetadataQuerier, value query.Query, dimension string, rows []SnapshotRow, memberLimit int64,
) (photostore.SnapshotFacet, error) {
	observation := snapshotFacetObservation{counts: make(map[string]int64), labels: make(map[string]string)}
	var projectedRows int64
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return photostore.SnapshotFacet{}, err
		}
		memberships := 1
		switch dimension {
		case "collections":
			memberships = max(1, len(row.CollectionIDs))
		case snapshotFacetTags:
			memberships = max(1, len(row.Tags))
		}
		projectedRows += int64(memberships)
		if projectedRows > memberLimit {
			return unavailableSnapshotFacet(dimension, "member_budget_exceeded"), nil
		}
		observation.total++
		switch dimension {
		case "collections":
			for _, id := range row.CollectionIDs {
				observation.counts[id]++
			}
			if len(row.CollectionIDs) == 0 {
				observation.missing++
			}
		case snapshotFacetTags:
			for _, tag := range row.Tags {
				observation.counts[tag.ID]++
				observation.labels[tag.ID] = tag.Name
			}
			if len(row.Tags) == 0 {
				observation.missing++
			}
		default:
			key := row.CoverageState
			if dimension != snapshotFacetTextCoverage {
				key = snapshotFacetScalarValue(dimension, row.Name, row.MIMEType, row.ModifiedAt, row.Size)
			}
			if key == "" {
				observation.missing++
			} else {
				observation.counts[key]++
				observation.labels[key] = key
			}
		}
	}
	return finishSnapshotFacet(ctx, q, value, dimension, observation)
}

func finishSnapshotFacet(
	ctx context.Context, q corestore.MetadataQuerier, value query.Query, dimension string, observation snapshotFacetObservation,
) (photostore.SnapshotFacet, error) {
	if err := ctx.Err(); err != nil {
		return photostore.SnapshotFacet{}, err
	}
	selected := SnapshotFacetSelected(value, dimension)
	if dimension == compiledCameraField || dimension == compiledLensField {
		raw := value.Filters.Cameras
		if dimension == compiledLensField {
			raw = value.Filters.Lenses
		}
		for _, label := range raw {
			key := cases.Fold().String(label)
			if observed, ok := observation.labels[key]; !ok || query.ValidateTextOperand(dimension, observed) != nil {
				observation.labels[key] = label
			}
		}
	}
	fixed := fixedSnapshotFacetValues(dimension)
	for _, value := range fixed {
		if _, ok := observation.counts[value]; !ok {
			observation.counts[value] = 0
		}
		if _, ok := observation.labels[value]; !ok {
			observation.labels[value] = value
		}
	}
	values, other := FinalizeSnapshotFacetValues(observation.counts, observation.labels, selected, len(fixed) != 0)
	visible := make(map[string]bool, len(values))
	for _, value := range values {
		visible[value.Key] = true
	}
	if err := fillSelectedSnapshotFacetLabels(ctx, q, dimension, visible, observation.labels); err != nil {
		return photostore.SnapshotFacet{}, err
	}
	for i := range values {
		values[i].Label = observation.labels[values[i].Key]
		if dimension == compiledCameraField || dimension == compiledLensField {
			values[i].Key = values[i].Label
		}
	}
	total, missing := observation.total, observation.missing
	return photostore.SnapshotFacet{
		Dimension: dimension, Available: true, Total: &total, Values: values,
		Missing: &missing, Other: &other,
	}, nil
}

// QueryWithoutSnapshotFacet: Facet counts omit only their root structured filter. Expression operands and
// nested saved queries retain their constraints in the same read transaction.
func QueryWithoutSnapshotFacet(value query.Query, dimension string) query.Query {
	switch dimension {
	case "person_role":
		value.Filters.People = nil
	case snapshotFacetRating:
		value.Filters.RatingMin, value.Filters.RatingMax = nil, nil
	case snapshotFacetFlag:
		value.Filters.Flags = nil
	case snapshotFacetLabel:
		value.Filters.Labels = nil
	case compiledCameraField:
		value.Filters.Cameras = nil
	case compiledLensField:
		value.Filters.Lenses = nil
	case compiledLocationField:
		value.Filters.Locations = nil
	case snapshotFacetYear:
		if wholeCaptureYear(value) != "" {
			value.Filters.CaptureAfter, value.Filters.CaptureBefore = "", ""
		}
	case compiledSetField:
		value.Filters.SetIDs = nil
	case "collections":
		value.Filters.CollectionIDs, value.Filters.ExcludeCollectionIDs = nil, nil
	case snapshotFacetTags:
		value.Filters.TagIDs, value.Filters.ExcludeTagIDs = nil, nil
		value.Filters.NoTags = false
	case snapshotFacetMediaFamily:
		value.Filters.MediaFamilies = nil
	case "extension":
		value.Filters.Extensions = nil
	case "modified":
		value.Filters.ModifiedAfter, value.Filters.ModifiedBefore = "", ""
	case "size":
		value.Filters.SizeMin, value.Filters.SizeMax = 0, nil
	case snapshotFacetTextCoverage:
		value.Filters.TextCoverage = nil
	case snapshotFacetDuplicates:
		value.Filters.HasDuplicates = false
	}
	return value
}

func unavailableSnapshotFacet(dimension, reason string) photostore.SnapshotFacet {
	return photostore.SnapshotFacet{Dimension: dimension, Available: false, Reason: reason}
}

func snapshotFacetScalarValue(dimension, name, mimeType, modifiedAt string, size int64) string {
	switch dimension {
	case snapshotFacetMediaFamily:
		return query.ClassifyMedia(mimeType, name)
	case "extension":
		return query.FilenameExtension(name)
	case "modified":
		parsed, err := time.Parse(time.RFC3339Nano, modifiedAt)
		if err != nil || parsed.UTC().Year() < 0 || parsed.UTC().Year() > 9999 {
			return ""
		}
		return parsed.UTC().Format("2006-01")
	case "size":
		switch {
		case size < 1<<20:
			return "lt_1_mib"
		case size < 10<<20:
			return "1_mib_to_10_mib"
		case size < 100<<20:
			return "10_mib_to_100_mib"
		case size < 1<<30:
			return "100_mib_to_1_gib"
		default:
			return "gte_1_gib"
		}
	}
	return ""
}

func fixedSnapshotFacetValues(dimension string) []string {
	switch dimension {
	case snapshotFacetMediaFamily:
		return []string{"email", "document", "spreadsheet", "presentation", "image", "audio_video", "text", "source_code", "web", "calendar", "archive", "cad", "unknown"}
	case "size":
		return []string{"lt_1_mib", "1_mib_to_10_mib", "10_mib_to_100_mib", "100_mib_to_1_gib", "gte_1_gib"}
	case snapshotFacetTextCoverage:
		return []string{"complete", "partial", "failed", "unprocessed", "none", "unavailable"}
	case snapshotFacetDuplicates:
		return []string{"duplicate", "unique"}
	default:
		return nil
	}
}

func SnapshotFacetSelected(value query.Query, dimension string) map[string]bool {
	selected := make(map[string]bool)
	var values []string
	switch dimension {
	case snapshotFacetRating:
		if value.Filters.RatingMin != nil && value.Filters.RatingMax != nil && *value.Filters.RatingMin == *value.Filters.RatingMax {
			values = []string{strconv.FormatInt(*value.Filters.RatingMin, 10)}
		}
	case snapshotFacetFlag:
		values = value.Filters.Flags
	case snapshotFacetLabel:
		values = value.Filters.Labels
	case compiledCameraField:
		values = value.Filters.Cameras
	case compiledLensField:
		values = value.Filters.Lenses
	case compiledLocationField:
		values = value.Filters.Locations
	case compiledSetField:
		values = value.Filters.SetIDs
	case snapshotFacetYear:
		if year := wholeCaptureYear(value); year != "" {
			values = []string{year}
		}
	case "collections":
		values = value.Filters.CollectionIDs
	case snapshotFacetTags:
		values = value.Filters.TagIDs
	case snapshotFacetMediaFamily:
		values = value.Filters.MediaFamilies
	case "extension":
		values = value.Filters.Extensions
	case "modified":
		if month := wholeModifiedMonth(value); month != "" {
			values = []string{month}
		}
	case snapshotFacetTextCoverage:
		values = value.Filters.TextCoverage
	case snapshotFacetDuplicates:
		if value.Filters.HasDuplicates {
			values = []string{"duplicate"}
		}
	}
	for _, item := range values {
		if dimension == compiledCameraField || dimension == compiledLensField {
			item = cases.Fold().String(item)
		}
		if item == "" && (dimension == snapshotFacetFlag || dimension == snapshotFacetLabel) {
			item = "none"
		}
		selected[item] = true
	}
	return selected
}

func fillSelectedSnapshotFacetLabels(
	ctx context.Context, q corestore.MetadataQuerier, dimension string, selected map[string]bool, labels map[string]string,
) error {
	for key := range selected {
		if _, ok := labels[key]; ok {
			continue
		}
		switch dimension {
		case compiledSetField:
			var name string
			if err := q.QueryRowContext(ctx, `SELECT name FROM photo_sets WHERE set_id=$1`, key).Scan(&name); err != nil {
				if !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				name = key
			}
			labels[key] = name
		case snapshotFacetTags:
			var name string
			if err := q.QueryRowContext(ctx, `SELECT name FROM tags WHERE id=$1`, key).Scan(&name); err != nil {
				return fmt.Errorf("reading selected tag facet label: %w", err)
			}
			labels[key] = name
		case "collections":
			var value sql.NullString
			if err := q.QueryRowContext(ctx, `SELECT label FROM collection_labels WHERE ingest_id=$1`, key).Scan(&value); err != nil {
				if !errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("reading selected collection facet label: %w", err)
				}
				labels[key] = key
			} else if value.Valid {
				labels[key] = value.String
			} else {
				labels[key] = key
			}
		default:
			labels[key] = key
		}
	}
	return nil
}

func FinalizeSnapshotFacetValues(
	counts map[string]int64, labels map[string]string, selected map[string]bool, fixed bool,
) ([]photostore.SnapshotFacetValue, int64) {
	observed := make([]photostore.SnapshotFacetValue, 0, len(counts))
	for key, count := range counts {
		observed = append(observed, photostore.SnapshotFacetValue{Key: key, Label: labels[key], Count: count, Selected: selected[key]})
	}
	slices.SortFunc(observed, func(left, right photostore.SnapshotFacetValue) int {
		if result := cmp.Compare(right.Count, left.Count); result != 0 {
			return result
		}
		return strings.Compare(left.Key, right.Key)
	})
	limit := 50
	if fixed || len(observed) < limit {
		limit = len(observed)
	}
	values := slices.Clone(observed[:limit])
	included := make(map[string]bool, len(values))
	for _, value := range values {
		included[value.Key] = true
	}
	var appended []photostore.SnapshotFacetValue
	for key := range selected {
		if included[key] {
			continue
		}
		appended = append(appended, photostore.SnapshotFacetValue{Key: key, Label: labels[key], Count: counts[key], Selected: true})
		included[key] = true
	}
	slices.SortFunc(appended, func(left, right photostore.SnapshotFacetValue) int { return strings.Compare(left.Key, right.Key) })
	values = append(values, appended...)
	var other int64
	for _, value := range observed {
		if !included[value.Key] {
			other += value.Count
		}
	}
	if values == nil {
		values = make([]photostore.SnapshotFacetValue, 0)
	}
	return values, other
}

// PhotoScanPageCacheKiB is the SQLite page cache a first photo page may use.
// Its count, facets, and page revisit the same rows of a 100,000-photo vault
// many times, and the 2 MiB default cache rereads them from the file system on
// every pass.
const PhotoScanPageCacheKiB = 64 << 10

// RaisePhotoScanPageCache lifts the page cache of the connection running
// the first page and returns the function that restores it. PostgreSQL stays
// as it is.
func RaisePhotoScanPageCache(ctx context.Context, q corestore.MetadataQuerier, postgres bool) func() {
	if postgres {
		return func() {}
	}
	var previous, applied int64
	if err := q.QueryRowContext(ctx, `PRAGMA cache_size`).Scan(&previous); err != nil {
		return func() {}
	}
	// Assigning the pragma returns no row, so the scan's error carries nothing.
	_ = q.QueryRowContext(ctx, `PRAGMA cache_size=-`+strconv.Itoa(PhotoScanPageCacheKiB)).Scan(&applied)
	return func() {
		_ = q.QueryRowContext(context.WithoutCancel(ctx), `PRAGMA cache_size=`+strconv.FormatInt(previous, 10)).Scan(&applied)
	}
}

func MaterializePhotoFacets(ctx context.Context, q corestore.MetadataQuerier, compiled photostore.CompiledQuery, generation string, coverage photostore.CoverageSelection, dimensions []string, options SnapshotMaterializeOptions, used *int64) ([]photostore.SnapshotFacet, error) {
	options.FacetTimeout = options.BuildTimeout
	results := make(map[string]photostore.SnapshotFacet)
	// A picked filter splits the counts into groups with and without it. They
	// share one text search that leaves out every counted filter. Which copy
	// represents a set of duplicates depends on all filters, so those search apart.
	unpicked := compiled.Query
	for _, dimension := range dimensions {
		unpicked = QueryWithoutSnapshotFacet(unpicked, dimension)
	}
	searchOnce := !compiled.Postgres && compiled.Query.Text != "" && !compiled.Query.Filters.CollapseDuplicates &&
		len(dimensions) > 1 && !reflect.DeepEqual(unpicked.Filters, compiled.Query.Filters)
	if options.SearchRead != nil {
		unpicked = PhotoSearchUnpicked(compiled.Query)
		searchOnce = !reflect.DeepEqual(unpicked.Filters, compiled.Query.Filters)
	}
	options.MaterializeFacet = func(ctx context.Context, dimension string) (photostore.SnapshotFacet, error) {
		if facet, ok := results[dimension]; ok {
			return facet, nil
		}
		if searchOnce && options.SearchMatch == nil {
			match, err := ListPhotoSearchMatch(ctx, q, unpicked, compiled.PhotoHidden, generation, coverage, options.SearchRead)
			if err != nil {
				return photostore.SnapshotFacet{}, err
			}
			options.SearchMatch, options.SearchFilters = &match, unpicked.Filters
		}
		filters := QueryWithoutSnapshotFacet(compiled.Query, dimension).Filters
		var shared []string
		for _, candidate := range dimensions {
			if slices.Contains(photoFacetDimensions, candidate) && (candidate == compiledSetField) == (dimension == compiledSetField) && reflect.DeepEqual(filters, QueryWithoutSnapshotFacet(compiled.Query, candidate).Filters) {
				shared = append(shared, candidate)
			}
		}
		needPageMatch := options.PageMatch != nil && options.PageMatch.SQL == "" && options.SearchMatch == nil && reflect.DeepEqual(filters, compiled.Query.Filters)
		if !needPageMatch {
			facets, hit, err := PhotoFacetMemoLoad(ctx, q, compiled, coverage, shared, options)
			if err != nil {
				return photostore.SnapshotFacet{}, err
			}
			if hit {
				for _, facet := range facets {
					results[facet.Dimension] = facet
				}
				return results[dimension], nil
			}
		}
		facets, err := MaterializeSharedPhotoFacets(ctx, q, compiled, generation, coverage, shared, options)
		if err != nil {
			return photostore.SnapshotFacet{}, err
		}
		for _, facet := range facets {
			results[facet.Dimension] = facet
		}
		return results[dimension], nil
	}
	return materializeSnapshotFacets(ctx, q, compiled, generation, coverage, dimensions, nil, options, used)
}

// PhotoSearchMatchStatement describes the asset match shared across photo requests.
func PhotoSearchMatchStatement(ctx context.Context, q corestore.MetadataQuerier, value query.Query, hidden bool, generation string, coverage photostore.CoverageSelection) (string, []any, [32]byte, error) {
	resolved, err := (QueryCompiler{PhotoDisplayMetadata: true, PhotoMetadataSet: true, photoHidden: hidden}).Compile(ctx, value, QueryResolver{Q: q})
	if err != nil {
		return "", nil, [32]byte{}, err
	}
	scope, err := (photostore.PhotoBrowseScope{Coverage: coverage, Generation: generation, Hidden: hidden}).WithCompiledMatch(resolved)
	if err != nil {
		return "", nil, [32]byte{}, err
	}
	statement, args, err := scope.Bind(`SELECT json_group_array(a.rowid) FROM ` + photostore.PhotoJoins(photostore.PhotoBrowseScopeFrom, false) + ` WHERE ` + scope.Where())
	if err != nil {
		return "", nil, [32]byte{}, err
	}
	key, err := photostore.PhotoSearchStatementKey(statement, args)
	return statement, args, key, err
}

func photoListedAssets(value string) photostore.CompiledQueryFragment {
	return photostore.CompiledQueryFragment{SQL: `a.rowid IN (SELECT value FROM json_each(?))`, Args: []any{value}}
}

func LookupPhotoSearchMatch(ctx context.Context, q corestore.MetadataQuerier, value query.Query, hidden bool, generation string, coverage photostore.CoverageSelection, read *photostore.PhotoSearchRead) (photostore.CompiledQueryFragment, [32]byte, bool, error) {
	_, _, key, err := PhotoSearchMatchStatement(ctx, q, value, hidden, generation, coverage)
	if err != nil {
		return photostore.CompiledQueryFragment{}, key, false, err
	}
	listed, ok := read.Lookup(key)
	return photoListedAssets(listed), key, ok, nil
}

// ListPhotoSearchMatch runs a SQLite photo search and lists what it matches.
func ListPhotoSearchMatch(ctx context.Context, q corestore.MetadataQuerier, value query.Query, hidden bool, generation string, coverage photostore.CoverageSelection, read *photostore.PhotoSearchRead) (photostore.CompiledQueryFragment, error) {
	statement, args, _, err := PhotoSearchMatchStatement(ctx, q, value, hidden, generation, coverage)
	if err != nil {
		return photostore.CompiledQueryFragment{}, err
	}
	listed, err := read.List(ctx, q, statement, args)
	if err != nil {
		return photostore.CompiledQueryFragment{}, err
	}
	return photoListedAssets(listed), nil
}

// filtersNotIn returns the filters of value that applied does not already hold.
func filtersNotIn(value, applied query.Filters) query.Filters {
	fields, held := reflect.ValueOf(&value).Elem(), reflect.ValueOf(applied)
	for i := range fields.NumField() {
		if reflect.DeepEqual(fields.Field(i).Interface(), held.Field(i).Interface()) {
			fields.Field(i).SetZero()
		}
	}
	return value
}

func MaterializeSharedPhotoFacets(ctx context.Context, q corestore.MetadataQuerier, compiled photostore.CompiledQuery, generation string, coverage photostore.CoverageSelection, dimensions []string, options SnapshotMaterializeOptions) ([]photostore.SnapshotFacet, error) {
	value := QueryWithoutSnapshotFacet(compiled.Query, dimensions[0])
	// Clearing a filter can select a different duplicate representative.
	if compiled.Query.Filters.CollapseDuplicates && !reflect.DeepEqual(value.Filters, options.SearchFilters) {
		options.SearchMatch = nil
	}
	// The page matches the group's original filters; the group tests only those
	// the listed search has not applied.
	pageFilters := value.Filters
	if options.SearchMatch != nil {
		value.Text = ""
		value.Filters = filtersNotIn(value.Filters, options.SearchFilters)
	}
	// These filters read only the display file, so they can test it directly.
	displayOnly := photostore.PhotoFiltersDisplayOnly(value)
	resolved, err := (QueryCompiler{PhotoDisplayMetadata: true, PhotoMetadataSet: true, photoDisplayNode: displayOnly, photoHidden: compiled.PhotoHidden}).Compile(ctx, value, QueryResolver{Q: q, Postgres: compiled.Postgres})
	if err != nil {
		return nil, err
	}
	match, err := photostore.PhotoBrowseMatch(resolved, generation, coverage)
	if err != nil {
		return nil, err
	}
	if displayOnly {
		match = resolved.Predicate
		if match.SQL == "" {
			match = trueCompiledFragment()
		}
		match = photostore.WithPhotoCaptureSeek(match, resolved)
	}
	if list := options.SearchMatch; list != nil {
		match.SQL = list.SQL + ` AND ` + match.SQL
		match.Args = append(slices.Clone(list.Args), match.Args...)
	}
	from := photostore.PhotoJoins(photostore.PhotoBrowseScopeFrom, compiled.Postgres)
	where := ` WHERE ` + photostore.PhotoBrowseLiveDisplay + ` AND ` + photostore.PhotoVisibilityPredicate(compiled.PhotoHidden)
	prefix := ""
	var args []any
	// Every leg reads the matched assets once from m and joins only what it adds.
	asset := `a.asset_id`
	// A group that matches the page's photos reads them from an earlier group,
	// or lists them for the later ones.
	listMatch := false
	if options.SearchMatch != nil || value.Text != "" || !reflect.DeepEqual(value.Filters, query.Filters{}) {
		// PostgreSQL tables have no row ID, and only SQLite lists the match.
		columns := ""
		if !compiled.Postgres {
			columns = `a.rowid AS arowid,`
			if options.PageMatch != nil && reflect.DeepEqual(pageFilters, compiled.Query.Filters) {
				if options.PageMatch.SQL == "" {
					listMatch = true
				} else {
					match = *options.PageMatch
				}
			}
		}
		matched, bound, err := photostore.BindQueryPopulationForBackend(photostore.CompiledQueryFragment{
			SQL:  `SELECT ` + columns + `a.asset_id,a.display_file_id AS file_id,n.current_version_id AS version_id FROM ` + from + where + ` AND ` + match.SQL,
			Args: match.Args, Relations: match.Relations,
		}, coverage, generation, compiled.Postgres)
		if err != nil {
			return nil, err
		}
		prefix, args = `WITH m AS MATERIALIZED (`+matched+`) `, bound
		asset = `m.asset_id`
	}
	// source returns the relations of one leg: the scope when nothing matched
	// narrows it, else m plus the joins the leg reads.
	source := func(scope, joins string) string {
		if prefix == "" {
			return from + photostore.PhotoJoins(scope, compiled.Postgres) + where
		}
		return `m` + photostore.PhotoJoins(joins, compiled.Postgres)
	}
	// Each leg groups only the requested values over its own one-to-one joins.
	// Keep raw strings distinct here; the accumulator folds and deduplicates them.
	observations := make(map[string]*snapshotFacetAccumulator, len(dimensions))
	for _, dimension := range dimensions {
		observations[dimension] = newSnapshotFacetAccumulator()
	}
	var legs []string
	var grouped []string
	blank := `''`
	if compiled.Postgres {
		blank = `CAST('' AS bytea)`
	}
	blankMetadata := strings.TrimSuffix(strings.Repeat(blank+",", 5), ",")
	project := func(dimension, expression string) string {
		if observations[dimension] == nil {
			if dimension == compiledCameraField || dimension == compiledLensField || dimension == compiledLocationField {
				return blank
			}
			return `''`
		}
		grouped = append(grouped, expression)
		return expression
	}
	year := project(snapshotFacetYear, `substr(COALESCE(pl.day,''),1,4)`)
	rating := project(snapshotFacetRating, `CAST(f.rating AS TEXT)`)
	flag := project(snapshotFacetFlag, `f.flag`)
	label := project(snapshotFacetLabel, `f.label`)
	if len(grouped) > 0 {
		scope, joins := "", ""
		if observations[snapshotFacetYear] != nil {
			scope = ` LEFT JOIN photo_timeline pl ON pl.file_id=f.file_id`
			joins = ` LEFT JOIN photo_timeline pl ON pl.file_id=m.file_id`
		}
		if observations[snapshotFacetRating] != nil || observations[snapshotFacetFlag] != nil || observations[snapshotFacetLabel] != nil {
			joins = ` CROSS JOIN photo_files f ON f.file_id=m.file_id` + joins
		}
		legs = append(legs, `SELECT 'decision' AS leg,`+year+` AS year,`+rating+` AS rating,`+flag+` AS flag,`+label+` AS label,
 `+blankMetadata+`,'' AS set_id,'' AS set_name,
 0 AS missing,COUNT(*) AS members FROM `+source(scope, joins)+` GROUP BY `+strings.Join(grouped, ","))
	}
	grouped = nil
	cameraMake := project(compiledCameraField, `COALESCE(p.camera_make,'')`)
	cameraModel := project(compiledCameraField, `COALESCE(p.camera_model,'')`)
	lensMake := project(compiledLensField, `COALESCE(p.lens_make,'')`)
	lensModel := project(compiledLensField, `COALESCE(p.lens_model,'')`)
	location := project(compiledLocationField, `COALESCE(p.location_label,'')`)
	if len(grouped) > 0 {
		metadata := ` LEFT JOIN source_metadata_heads h ON h.source_sha256=v.blob_hash
 LEFT JOIN photo_technical_metadata p ON p.generation_id=h.generation_id`
		legs = append(legs, `SELECT 'metadata','','','','',`+cameraMake+` AS camera_make,`+cameraModel+` AS camera_model,
 `+lensMake+` AS lens_make,`+lensModel+` AS lens_model,`+location+` AS location,'','',0,COUNT(*)
 FROM `+source(` CROSS JOIN content_versions v ON v.version_id=n.current_version_id`+metadata, ` CROSS JOIN content_versions v ON v.version_id=m.version_id`+metadata)+` GROUP BY `+strings.Join(grouped, ","))
	}
	if observations[compiledSetField] != nil {
		live := `EXISTS (SELECT 1 FROM photo_set_members sm JOIN photo_sets ps ON ps.set_id=sm.set_id AND ps.deleted_at IS NULL WHERE sm.asset_id=` + asset + `)`
		members := ` CROSS JOIN photo_set_members sm ON sm.asset_id=` + asset + `
 CROSS JOIN photo_sets ps ON ps.set_id=sm.set_id AND ps.deleted_at IS NULL`
		legs = append(legs, `SELECT 'totals','','','','',`+blankMetadata+`,'','',
 COALESCE(SUM(CASE WHEN `+live+` THEN 0 ELSE 1 END),0) AS missing,COUNT(*) FROM `+source("", ""),
			`SELECT 'set','','','','',`+blankMetadata+`,ps.set_id,ps.name,0,COUNT(*) FROM `+source(members, members)+` GROUP BY ps.set_id,ps.name`)
	}
	if listMatch {
		legs = append(legs, `SELECT 'match','','','','',`+blankMetadata+`,json_group_array(m.arowid),'',0,0 FROM m`)
	}
	rows, err := q.QueryContext(ctx, photostore.BindCompiledRead(prefix+strings.Join(legs, ` UNION ALL `), compiled.Postgres), args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var bytes, projected int64
	charges := make(map[string]int64, len(dimensions))
	var group int64
	var listed string
	for rows.Next() {
		group++
		id := strconv.FormatInt(group, 10)
		var tag, year, rating, flag, label, cameraMake, cameraModel, lensMake, lensModel, location, setID, setName string
		var missing, count int64
		if err := rows.Scan(&tag, &year, &rating, &flag, &label, &cameraMake, &cameraModel, &lensMake, &lensModel, &location, &setID, &setName, &missing, &count); err != nil {
			return nil, err
		}
		add := func(dimension string, labels ...string) {
			observation := observations[dimension]
			if observation == nil {
				return
			}
			added := false
			for _, label := range labels {
				charge := count * int64(len(label))
				bytes += charge
				charges[dimension] += charge
				key := label
				switch dimension {
				case compiledCameraField, compiledLensField:
					key = cases.Fold().String(label)
				case snapshotFacetFlag, snapshotFacetLabel:
					if key == "" {
						key, label = "none", "None"
					}
				}
				if key != "" {
					observation.add(dimension, id, key, label, count, options.FacetMemberLimit)
					added = true
				}
			}
			if !added {
				observation.add(dimension, id, "", "", count, options.FacetMemberLimit)
			}
		}
		switch tag {
		case "match":
			listed = setID
		case "decision":
			add(snapshotFacetYear, year)
			add(snapshotFacetRating, rating)
			add(snapshotFacetFlag, flag)
			add(snapshotFacetLabel, label)
		case "metadata":
			add(compiledCameraField, cameraMake, cameraModel)
			add(compiledLensField, lensMake, lensModel)
			add(compiledLocationField, location)
		case "totals":
			set := observations[compiledSetField]
			set.total, set.missing = count, missing
			projected += missing
			bytes += 36 * missing
			charges[compiledSetField] += 36 * missing
		case "set":
			set := observations[compiledSetField]
			set.counts[setID] += count
			set.preferLabel(compiledSetField, setID, setName)
			projected += count
			charge := count * int64(36+len(setID)+len(setName))
			bytes += charge
			charges[compiledSetField] += charge
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	// Only a completed read lists every matched photo.
	if listMatch {
		*options.PageMatch = photostore.CompiledQueryFragment{SQL: `a.rowid IN (SELECT value FROM json_each(?))`, Args: []any{listed}}
	}
	if !slices.Contains(dimensions, compiledSetField) {
		// Charge the asset ID once, even when two legs read the same assets.
		var assets int64
		for _, observation := range observations {
			assets = max(assets, observation.total)
		}
		bytes += 36 * assets
		projected = assets
	}
	exceeded := projected > options.FacetMemberLimit || bytes > options.MaxSerializedBytes
	result := make([]photostore.SnapshotFacet, 0, len(dimensions))
	for _, dimension := range dimensions {
		observation := observations[dimension]
		if exceeded || observation.limited {
			reason := "member_budget_exceeded"
			if bytes > options.MaxSerializedBytes {
				reason = "byte_budget_exceeded"
			}
			result = append(result, unavailableSnapshotFacet(dimension, reason))
			continue
		}
		value := observation.snapshotFacetObservation
		value.counts, value.labels = maps.Clone(value.counts), maps.Clone(value.labels)
		facet, err := finishSnapshotFacet(ctx, q, compiled.Query, dimension, value)
		if err != nil {
			return nil, err
		}
		result = append(result, facet)
	}
	if !exceeded {
		if err := photoFacetMemoStore(ctx, compiled, coverage, dimensions, options, observations, charges, projected); err != nil {
			return nil, err
		}
	}
	return result, nil
}

type snapshotFacetAccumulator struct {
	snapshotFacetObservation

	previous  string
	seen      map[string]bool
	projected int64
	limited   bool
}

func newSnapshotFacetAccumulator() *snapshotFacetAccumulator {
	return &snapshotFacetAccumulator{counts: map[string]int64{}, labels: map[string]string{}, seen: map[string]bool{}}
}

func (observation *snapshotFacetAccumulator) add(dimension, id, value, label string, count, limit int64) {
	if id != observation.previous {
		observation.total += count
		observation.missing += count
		observation.previous = id
		clear(observation.seen)
	}
	// Totals still count every group after a dimension reaches its member limit.
	if observation.limited {
		return
	}
	if !observation.seen[value] {
		observation.projected += count
		if observation.projected > limit {
			observation.limited = true
			return
		}
		if value != "" {
			if len(observation.seen) == 0 || len(observation.seen) == 1 && observation.seen[""] {
				observation.missing -= count
			}
			observation.counts[value] += count
		}
		observation.seen[value] = true
	}
	if value == "" {
		return
	}
	observation.preferLabel(dimension, value, label)
}

func (observation *snapshotFacetAccumulator) preferLabel(dimension, value, label string) {
	prior, ok := observation.labels[value]
	if ok && label == prior {
		return
	}
	prefer := label < prior
	if dimension == compiledCameraField || dimension == compiledLensField {
		valid, priorValid := query.ValidateTextOperand(dimension, label) == nil, query.ValidateTextOperand(dimension, prior) == nil
		prefer = valid && !priorValid || valid == priorValid && prefer
	}
	if !ok || prefer {
		observation.labels[value] = label
	}
}

func observeSnapshotFacet(rows *sql.Rows, dimension string, limit int64, scan func() (string, string, string, error)) (snapshotFacetObservation, bool, error) {
	defer func() { _ = rows.Close() }()
	observation := newSnapshotFacetAccumulator()
	for rows.Next() {
		id, value, label, err := scan()
		if err != nil {
			return observation.snapshotFacetObservation, false, err
		}
		observation.add(dimension, id, value, label, 1, limit)
		if observation.limited {
			return observation.snapshotFacetObservation, true, rows.Close()
		}
	}
	if err := rows.Err(); err != nil {
		return observation.snapshotFacetObservation, false, err
	}
	return observation.snapshotFacetObservation, false, rows.Close()
}

func wholeModifiedMonth(value query.Query) string {
	after, err := time.Parse(time.RFC3339, value.Filters.ModifiedAfter)
	if err != nil || after.Format(time.RFC3339) != value.Filters.ModifiedAfter || after.Location() != time.UTC ||
		after.Day() != 1 || after.Hour() != 0 || after.Minute() != 0 || after.Second() != 0 ||
		value.Filters.ModifiedBefore != after.AddDate(0, 1, 0).Format(time.RFC3339) {
		return ""
	}
	return after.Format("2006-01")
}

func wholeCaptureYear(value query.Query) string {
	if len(value.Filters.CaptureAfter) != 10 || value.Filters.CaptureAfter[4:] != "-01-01" {
		return ""
	}
	year, _ := strconv.Atoi(value.Filters.CaptureAfter[:4])
	before := ""
	if year < 9999 {
		before = fmt.Sprintf("%04d-01-01", year+1)
	}
	if value.Filters.CaptureBefore != before {
		return ""
	}
	return value.Filters.CaptureAfter[:4]
}
