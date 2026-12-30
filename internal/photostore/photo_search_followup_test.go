package photostore_test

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
	"go.kenn.io/docbank/internal/storetest"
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
	for _, dc := range storetest.WalkTestDrivers() {
		t.Run(dc.Name, func(t *testing.T) {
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
					s := storetest.NewTestStoreWithDriver(t, dc.Driver)
					s.PhotoSearchTest = &corestore.PhotoSearchTestHooks{}
					ctx := t.Context()
					for i, date := range []string{"2024-01-01T12:00:00Z", "2023-01-01T12:00:00Z", ""} {
						node := storetest.BrowsePhotoNode(t, s, fmt.Sprintf("harbor-%d.jpg", i), storetest.BrowseHash(fmt.Sprint("timeline-seed", i)), "image/jpeg")
						if date != "" {
							storetest.BrowsePhotoMetadata(t, s, node, date, storetest.EXIFCapture(date))
						}
					}
					value := storetest.SnapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor","sort":{"field":"relevance","direction":"desc"}}`)
					value.Filters.CaptureAfter, value.Filters.CaptureBefore = tc.after, tc.before
					storetest.MustBrowse(t, s, photostore.PhotoBrowseRequest{Query: value}, nil)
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
					got := storetest.MustBrowse(t, s, request, nil)
					if tc.seed {
						require.Zero(t, groups)
					} else {
						require.NotZero(t, groups)
					}
					zero := 0
					s.PhotoSearchTest.Budget = &zero
					want := storetest.MustBrowse(t, s, request, nil)
					require.Equal(t, want, got)
				})
			}
		})
	}
}

func TestPhotoSearchTimelineYearLimitsAndCancellation(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	for i, date := range []string{"2024-01-01T12:00:00Z", "2024-01-01T12:00:00Z", "2023-01-01T12:00:00Z"} {
		node := storetest.BrowsePhotoNode(t, s, fmt.Sprintf("harbor-%d.jpg", i), storetest.BrowseHash(fmt.Sprint("timeline-limit", i)), "image/jpeg")
		storetest.BrowsePhotoMetadata(t, s, node, fmt.Sprint("timeline-limit", i), storetest.EXIFCapture(date))
	}
	value := storetest.SnapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor"}`)
	compiled := storetest.MustPhotoCompiled(t, s, value)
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
	s := storetest.New(t)
	s.PhotoSearchTest = &corestore.PhotoSearchTestHooks{}
	ctx := t.Context()
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	for i, date := range []string{"2024-01-01T12:00:00Z", "2023-01-01T12:00:00Z", "2023-01-01T12:00:00Z"} {
		node := storetest.BrowsePhotoNode(t, s, fmt.Sprintf("harbor-%d.jpg", i), storetest.BrowseHash(fmt.Sprint("timeline-hidden", i)), "image/jpeg")
		storetest.BrowsePhotoMetadata(t, s, node, date, storetest.EXIFCapture(date))
		if i != 1 {
			asset := storetest.MustAssetOf(t, s, node.ID)
			storetest.MustHideAsset(t, s, asset.ID, asset.Revision, true)
		}
	}
	value := storetest.SnapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor","sort":{"field":"capture_time","direction":"desc"}}`)
	selected := value
	selected.Filters.CaptureAfter, selected.Filters.CaptureBefore = "2024-01-01", "2025-01-01"
	page := storetest.MustBrowse(t, s, photostore.PhotoBrowseRequest{Query: selected, Facets: []string{"year"}}, nil)
	timeline, err := s.MaterializeQuerySnapshot(ctx, querystore.SnapshotRequest{Query: value, FacetsOnly: true, Facets: []string{"capture_day"}})
	require.NoError(t, err)
	day := storetest.FacetByDimension(t, timeline, "capture_day")
	require.True(t, day.Available)
	require.Len(t, day.Values, 1)
	require.Equal(t, "2023-01-01", day.Values[0].Key)
	zero := 0
	s.PhotoSearchTest.Budget = &zero
	want := storetest.MustBrowse(t, s, photostore.PhotoBrowseRequest{Query: selected, Facets: []string{"year"}}, nil)
	require.Equal(t, want, page)
	s.PhotoSearchTest.Budget = nil
	hiddenCtx := storetest.UnlockedContext(ctx, t, s, "synthetic-passcode")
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
	for _, dc := range storetest.WalkTestDrivers() {
		t.Run(dc.Name, func(t *testing.T) {
			s := storetest.NewTestStoreWithDriver(t, dc.Driver)
			ctx := t.Context()
			plain := storetest.AlbumAsset(t, s, "harbor.jpg")
			machine := storetest.AlbumAsset(t, s, "machine.jpg")
			storetest.PutPhotoSuggestion(t, s, machine, document.PhotoDescription{Caption: "harbor"})
			query := storetest.SnapshotTestQuery(t, `{"syntax":"simple","text":"harbor","sort":{"field":"name","direction":"asc"}}`)
			request := photostore.PhotoBrowseRequest{Query: query}
			page := storetest.MustBrowse(t, s, request, nil)
			require.Len(t, page.Items, 2)
			for _, item := range page.Items {
				require.Equal(t, item.AssetID == machine.ID, item.MatchedAISuggestion)
			}
			capture := &captureSuggestionQuery{MetadataQuerier: s.DB}
			compiled := storetest.MustPhotoCompiled(t, s, query)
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
			page = storetest.MustBrowse(t, s, request, nil)
			require.Len(t, page.Items, 1)
			require.Equal(t, plain.ID, page.Items[0].AssetID)
			require.Zero(t, queries)
			for _, tc := range []struct{ name, raw string }{
				{"positive", `{"text":"harbor","filters":{"collapse_duplicates":true},"sort":{"field":"name","direction":"asc"}}`},
				{"negative name", `{"syntax":"advanced","text":"harbor AND NOT name:other","filters":{"collapse_duplicates":true},"sort":{"field":"name","direction":"asc"}}`},
			} {
				t.Run(tc.name, func(t *testing.T) {
					request.Query = storetest.SnapshotTestQuery(t, tc.raw)
					queries = 0
					page := storetest.MustBrowse(t, s, request, nil)
					require.Len(t, page.Items, 1)
					require.Equal(t, plain.ID, page.Items[0].AssetID)
					require.Zero(t, queries)
				})
			}
		})
	}
}
