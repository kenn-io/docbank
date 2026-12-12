package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
)

type cancelCaptureDayQuery struct {
	metadataQuerier

	cancel context.CancelFunc
}

func (q cancelCaptureDayQuery) QueryContext(ctx context.Context, statement string, args ...any) (*sql.Rows, error) {
	rows, err := q.metadataQuerier.QueryContext(ctx, statement, args...)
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
				name, after, before string
				seed                bool
			}{
				{"unfiltered", "", "", true},
				{"whole year", "2024-01-01", "2025-01-01", false},
				{"partial range", "2023-06-01", "2024-06-01", true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					s := newTestStoreWithDriver(t, dc.driver)
					s.photoSearchTest = &photoSearchTestHooks{}
					ctx := t.Context()
					for i, date := range []string{"2024-01-01T12:00:00Z", "2023-01-01T12:00:00Z", ""} {
						node := browsePhotoNode(t, s, fmt.Sprintf("harbor-%d.jpg", i), browseHash(fmt.Sprint("timeline-seed", i)), "image/jpeg")
						if date != "" {
							browsePhotoMetadata(t, s, node, date, exifCapture(date))
						}
					}
					value := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor","sort":{"field":"relevance","direction":"desc"}}`)
					value.Filters.CaptureAfter, value.Filters.CaptureBefore = tc.after, tc.before
					_, err := s.ListPhotoAssets(ctx, PhotoBrowseRequest{Query: value}, nil)
					require.NoError(t, err)
					_, err = s.MaterializeQuerySnapshot(ctx, SnapshotRequest{Query: value, FacetsOnly: true, Facets: []string{"capture_day"}})
					require.NoError(t, err)
					compiled := mustPhotoCompiled(t, s, value)
					revision, idle := s.writeStamp()
					read := s.photoSearchRead(revision, idle)
					unpicked := photoSearchUnpicked(value)
					coverage, err := normalizeCoverageSelection(CoverageSelection{})
					require.NoError(t, err)
					_, _, searchKey, err := photoSearchMatchStatement(ctx, s.db, unpicked, false, "", coverage)
					require.NoError(t, err)
					options := defaultSnapshotMaterializeOptions()
					options.SearchRead, options.SearchKey, options.SearchFilters = read, searchKey, unpicked.Filters
					_, hit, err := photoFacetMemoLoad(ctx, s.db, compiled, coverage, []string{"year"}, options)
					require.NoError(t, err)
					require.Equal(t, tc.seed, hit)
					if tc.name == "unfiltered" {
						value.Filters.CaptureAfter, value.Filters.CaptureBefore = "2024-01-01", "2025-01-01"
					}
					value.Sort.Field = "capture_time"
					request := PhotoBrowseRequest{Query: value, Facets: []string{"camera", "year"}}
					got, err := s.ListPhotoAssets(ctx, request, nil)
					require.NoError(t, err)
					zero := 0
					s.photoSearchTest.budget = &zero
					want, err := s.ListPhotoAssets(ctx, request, nil)
					require.NoError(t, err)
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
		name      string
		members   int64
		bytes     int64
		cancel    bool
		available bool
	}{
		{"member limit", 2, 1 << 20, false, true},
		{"byte limit", 100, 50, false, true},
		{"cancelled read", 100, 1 << 20, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.photoSearchMemo = photoSearchMemo{}
			revision, idle := s.writeStamp()
			read := s.photoSearchRead(revision, idle)
			_, _, searchKey, err := photoSearchMatchStatement(ctx, s.db, value, false, "", CoverageSelection{})
			require.NoError(t, err)
			options := snapshotMaterializeOptions{SearchRead: read, SearchKey: searchKey, SearchFilters: value.Filters, FacetMemberLimit: tc.members, MaxSerializedBytes: tc.bytes}
			if tc.cancel {
				cancelled, cancel := context.WithCancel(ctx)
				defer cancel()
				_, err = materializeCaptureDayFacet(cancelled, cancelCaptureDayQuery{metadataQuerier: s.db, cancel: cancel}, compiled, "", CoverageSelection{}, tc.members, tc.bytes, read)
				require.Error(t, err)
			} else {
				facet, err := materializeCaptureDayFacet(ctx, s.db, compiled, "", CoverageSelection{}, tc.members, tc.bytes, read)
				require.NoError(t, err)
				require.Equal(t, tc.available, facet.Available)
			}
			_, hit, err := photoFacetMemoLoad(ctx, s.db, compiled, CoverageSelection{}, []string{"year"}, options)
			require.NoError(t, err)
			require.False(t, hit)
		})
	}
}

func TestPhotoSearchTimelineYearHiddenAndConcurrent(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	s.photoSearchTest = &photoSearchTestHooks{}
	ctx := t.Context()
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	for i, date := range []string{"2024-01-01T12:00:00Z", "2023-01-01T12:00:00Z"} {
		node := browsePhotoNode(t, s, fmt.Sprintf("harbor-%d.jpg", i), browseHash(fmt.Sprint("timeline-hidden", i)), "image/jpeg")
		browsePhotoMetadata(t, s, node, date, exifCapture(date))
		if i == 0 {
			asset, err := s.PhotoAssetForNode(ctx, node.ID)
			require.NoError(t, err)
			_, err = s.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
			require.NoError(t, err)
		}
	}
	value := snapshotTestQuery(t, `{"syntax":"advanced","text":"name:harbor","sort":{"field":"capture_time","direction":"desc"}}`)
	selected := value
	selected.Filters.CaptureAfter, selected.Filters.CaptureBefore = "2024-01-01", "2025-01-01"
	var timelineErr, pageErr error
	var page PhotoBrowsePage
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, timelineErr = s.MaterializeQuerySnapshot(ctx, SnapshotRequest{Query: value, FacetsOnly: true, Facets: []string{"capture_day"}})
	}()
	go func() {
		defer wg.Done()
		page, pageErr = s.ListPhotoAssets(ctx, PhotoBrowseRequest{Query: selected, Facets: []string{"year"}}, nil)
	}()
	wg.Wait()
	require.NoError(t, timelineErr)
	require.NoError(t, pageErr)
	zero := 0
	s.photoSearchTest.budget = &zero
	want, err := s.ListPhotoAssets(ctx, PhotoBrowseRequest{Query: selected, Facets: []string{"year"}}, nil)
	require.NoError(t, err)
	require.Equal(t, want, page)
	s.photoSearchTest.budget = nil
	token, _, err := s.UnlockPhotoHidden(ctx, "synthetic-passcode")
	require.NoError(t, err)
	hiddenCtx := WithPhotoHiddenToken(ctx, token)
	hidden, err := s.ListPhotoAssets(hiddenCtx, PhotoBrowseRequest{Query: selected, Hidden: true, Facets: []string{"year"}}, nil)
	require.NoError(t, err)
	s.photoSearchTest.budget = &zero
	hiddenWant, err := s.ListPhotoAssets(hiddenCtx, PhotoBrowseRequest{Query: selected, Hidden: true, Facets: []string{"year"}}, nil)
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
			request := PhotoBrowseRequest{Query: query}
			page, err := s.ListPhotoAssets(ctx, request, nil)
			require.NoError(t, err)
			require.Len(t, page.Items, 2)
			for _, item := range page.Items {
				require.Equal(t, item.AssetID == machine.ID, item.MatchedAISuggestion)
			}
			require.NotEqual(t, plain.ID, machine.ID)
			request.PageSize = 1
			queries := 0
			recordPhotoStatements(t, s, func(statement string) {
				if strings.HasPrefix(statement, "SELECT a.asset_id FROM photo_assets a WHERE") {
					queries++
				}
			})
			page, err = s.ListPhotoAssets(ctx, request, nil)
			require.NoError(t, err)
			require.Len(t, page.Items, 1)
			require.Equal(t, plain.ID, page.Items[0].AssetID)
			require.Zero(t, queries)
		})
	}
}
