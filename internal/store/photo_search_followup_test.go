package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/querystore"
)

type cancelCaptureDayQuery struct {
	corestore.MetadataQuerier

	cancel context.CancelFunc
}

type captureSuggestionQuery struct {
	corestore.MetadataQuerier

	args []any
}

func (q *captureSuggestionQuery) QueryContext(ctx context.Context, statement string, args ...any) (*sql.Rows, error) {
	if strings.HasPrefix(statement, "SELECT a.asset_id FROM photo_assets a WHERE") {
		q.args = append([]any(nil), args...)
	}
	return q.MetadataQuerier.QueryContext(ctx, statement, args...)
}

func (q cancelCaptureDayQuery) QueryContext(ctx context.Context, statement string, args ...any) (*sql.Rows, error) {
	// Let the rows finish after cancellation, as they can if cancellation
	// arrives after the driver has reached EOF.
	rows, err := q.MetadataQuerier.QueryContext(context.WithoutCancel(ctx), statement, args...)
	if strings.HasPrefix(statement, "SELECT COALESCE(pl.day,'')") {
		q.cancel()
	}
	return rows, err
}

func TestPhotoSearchTimelineSeedsYear(t *testing.T) {
	t.Parallel()
	for _, dc := range walkTestDrivers() {
		t.Run(dc.name, func(t *testing.T) {
			for _, tc := range []struct {
				name, after, before, pickAfter, pickBefore string
				seed                                       bool
			}{
				{"unfiltered", "", "", "", "", true},
				{"unfiltered then year", "", "", "2024-01-01", "2025-01-01", true},
				{"whole year", "2024-01-01", "2025-01-01", "2024-01-01", "2025-01-01", false},
				{"partial range", "2023-06-01", "2024-06-01", "2023-06-01", "2024-06-01", true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					s := newTestStoreWithDriver(t, dc.driver)
					s.PhotoSearchTest = &corestore.PhotoSearchTestHooks{}
					ctx := t.Context()
					for i, date := range []string{"2024-01-01T12:00:00Z", "2023-01-01T12:00:00Z", ""} {
						node := browsePhotoNode(t, s, fmt.Sprintf("harbor-%d.jpg", i), browseHash(fmt.Sprint("timeline-seed", i)), "image/jpeg")
						if date != "" {
							browsePhotoMetadata(t, s, node, date, exifCapture(date))
						}
					}
					value := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor","sort":{"field":"relevance","direction":"desc"}}`)
					value.Filters.CaptureAfter, value.Filters.CaptureBefore = tc.after, tc.before
					mustBrowse(t, s, photostore.PhotoBrowseRequest{Query: value}, nil)
					_, err := s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: value, FacetsOnly: true, Facets: []string{"capture_day"}})
					require.NoError(t, err)
					followup := value
					followup.Filters.CaptureAfter, followup.Filters.CaptureBefore = tc.pickAfter, tc.pickBefore
					followup.Sort.Field = "capture_time"
					request := photostore.PhotoBrowseRequest{Query: followup, Facets: []string{"year"}}
					groups := 0
					recordPhotoStatements(t, s, func(statement string) {
						if strings.Contains(statement, "substr(COALESCE(pl.day,''),1,4)") {
							groups++
						}
					})
					got := mustBrowse(t, s, request, nil)
					if tc.seed {
						require.Zero(t, groups)
					} else {
						require.NotZero(t, groups)
					}
					zero := 0
					s.PhotoSearchTest.Budget = &zero
					want := mustBrowse(t, s, request, nil)
					require.Equal(t, want, got)
				})
			}
		})
	}
}

func TestPhotoSearchTimelineYearLimitsAndCancellation(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	for i, date := range []string{"2024-01-01T12:00:00Z", "2024-01-01T12:00:00Z", "2023-01-01T12:00:00Z"} {
		node := browsePhotoNode(t, s, fmt.Sprintf("harbor-%d.jpg", i), browseHash(fmt.Sprint("timeline-limit", i)), "image/jpeg")
		browsePhotoMetadata(t, s, node, fmt.Sprint("timeline-limit", i), exifCapture(date))
	}
	value := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor"}`)
	compiled := mustPhotoCompiled(t, s, value)
	for _, tc := range []struct {
		name    string
		members int64
		bytes   int64
		cancel  bool
	}{
		{"member limit", 2, 1 << 20, false},
		{"byte limit", 100, 50, false},
		{"cancelled read", 100, 1 << 20, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.PhotoSearchMemo = corestore.PhotoSearchMemo{}
			revision, idle := s.WriteStamp()
			read := s.PhotoSearchRead(revision, idle)
			_, _, searchKey, err := querystore.PhotoSearchMatchStatement(ctx, s.DB, value, false, "", photostore.CoverageSelection{})
			require.NoError(t, err)
			options := querystore.SnapshotMaterializeOptions{SearchRead: read, SearchKey: searchKey, SearchFilters: value.Filters, FacetMemberLimit: tc.members, MaxSerializedBytes: tc.bytes}
			if tc.cancel {
				cancelled, cancel := context.WithCancel(ctx)
				defer cancel()
				_, err = querystore.MaterializeCaptureDayFacet(cancelled, cancelCaptureDayQuery{MetadataQuerier: s.DB, cancel: cancel}, compiled, "", photostore.CoverageSelection{}, tc.members, tc.bytes, read)
				require.ErrorIs(t, err, context.Canceled)
			} else {
				facet, err := querystore.MaterializeCaptureDayFacet(ctx, s.DB, compiled, "", photostore.CoverageSelection{}, tc.members, tc.bytes, read)
				require.NoError(t, err)
				require.True(t, facet.Available)
			}
			_, hit, err := querystore.PhotoFacetMemoLoad(ctx, s.DB, compiled, photostore.CoverageSelection{}, []string{"year"}, options)
			require.NoError(t, err)
			require.False(t, hit)
		})
	}
}

func TestPhotoSearchTimelineOverlapsYearAndKeepsHiddenSeparate(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	s.PhotoSearchTest = &corestore.PhotoSearchTestHooks{}
	ctx := t.Context()
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	for i, date := range []string{"2024-01-01T12:00:00Z", "2023-01-01T12:00:00Z", "2023-01-01T12:00:00Z"} {
		node := browsePhotoNode(t, s, fmt.Sprintf("harbor-%d.jpg", i), browseHash(fmt.Sprint("timeline-hidden", i)), "image/jpeg")
		browsePhotoMetadata(t, s, node, date, exifCapture(date))
		if i != 1 {
			asset := mustAssetOf(t, s, node.ID)
			mustHideAsset(t, s, asset.ID, asset.Revision, true)
		}
	}
	value := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor","sort":{"field":"capture_time","direction":"desc"}}`)
	selected := value
	selected.Filters.CaptureAfter, selected.Filters.CaptureBefore = "2024-01-01", "2025-01-01"
	page := mustBrowse(t, s, photostore.PhotoBrowseRequest{Query: selected, Facets: []string{"year"}}, nil)
	timeline, err := s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: value, FacetsOnly: true, Facets: []string{"capture_day"}})
	require.NoError(t, err)
	day := facetByDimension(t, timeline, "capture_day")
	require.True(t, day.Available)
	require.Len(t, day.Values, 1)
	require.Equal(t, "2023-01-01", day.Values[0].Key)
	zero := 0
	s.PhotoSearchTest.Budget = &zero
	want := mustBrowse(t, s, photostore.PhotoBrowseRequest{Query: selected, Facets: []string{"year"}}, nil)
	require.Equal(t, want, page)
	s.PhotoSearchTest.Budget = nil
	hiddenCtx := unlockedContext(ctx, t, s, "synthetic-passcode")
	hidden, err := s.ListPhotoAssets(hiddenCtx, photostore.PhotoBrowseRequest{Query: selected, Hidden: true, Facets: []string{"year"}}, nil)
	require.NoError(t, err)
	s.PhotoSearchTest.Budget = &zero
	hiddenWant, err := s.ListPhotoAssets(hiddenCtx, photostore.PhotoBrowseRequest{Query: selected, Hidden: true, Facets: []string{"year"}}, nil)
	require.NoError(t, err)
	require.Equal(t, hiddenWant, hidden)
	require.EqualValues(t, 1, hidden.Total)
}

func TestPhotoSearchSuggestionBadgeCandidates(t *testing.T) {
	t.Parallel()
	for _, dc := range walkTestDrivers() {
		t.Run(dc.name, func(t *testing.T) {
			s := newTestStoreWithDriver(t, dc.driver)
			ctx := t.Context()
			plain := albumAsset(t, s, "harbor.jpg")
			machine := albumAsset(t, s, "machine.jpg")
			putPhotoSuggestion(t, s, machine, document.PhotoDescription{Caption: "harbor"})
			query := snapshotTestQuery(t, `{"syntax":"simple","text":"harbor","sort":{"field":"name","direction":"asc"}}`)
			request := photostore.PhotoBrowseRequest{Query: query}
			page := mustBrowse(t, s, request, nil)
			require.Len(t, page.Items, 2)
			for _, item := range page.Items {
				require.Equal(t, item.AssetID == machine.ID, item.MatchedAISuggestion)
			}
			capture := &captureSuggestionQuery{MetadataQuerier: s.DB}
			compiled := mustPhotoCompiled(t, s, query)
			require.NoError(t, photostore.MarkSuggestionOnlyMatches(ctx, capture, compiled, "", photostore.CoverageSelection{}, false, page.Items, false))
			require.Contains(t, fmt.Sprint(capture.args), machine.ID)
			require.NotContains(t, fmt.Sprint(capture.args), plain.ID)
			request.PageSize = 1
			queries := 0
			recordPhotoStatements(t, s, func(statement string) {
				if strings.HasPrefix(statement, "SELECT a.asset_id FROM photo_assets a WHERE") {
					queries++
				}
			})
			page = mustBrowse(t, s, request, nil)
			require.Len(t, page.Items, 1)
			require.Equal(t, plain.ID, page.Items[0].AssetID)
			require.Zero(t, queries)
			for _, tc := range []struct{ name, raw string }{
				{"positive", `{"text":"harbor","filters":{"collapse_duplicates":true},"sort":{"field":"name","direction":"asc"}}`},
				{"negative name", `{"syntax":"advanced","text":"harbor AND NOT name:other","filters":{"collapse_duplicates":true},"sort":{"field":"name","direction":"asc"}}`},
			} {
				t.Run(tc.name, func(t *testing.T) {
					request.Query = snapshotTestQuery(t, tc.raw)
					queries = 0
					page := mustBrowse(t, s, request, nil)
					require.Len(t, page.Items, 1)
					require.Equal(t, plain.ID, page.Items[0].AssetID)
					require.Zero(t, queries)
				})
			}
		})
	}
}
