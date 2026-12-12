package store

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
)

type cancelCaptureDayQuery struct {
	metadataQuerier

	cancel context.CancelFunc
}

type captureSuggestionQuery struct {
	metadataQuerier

	args []any
}

type cancelAfterFacetCheck struct {
	context.Context

	cancel context.CancelFunc
	armed  *atomic.Bool
}

// Cancel after the facet checks its context and before the memo is stored.
func (c cancelAfterFacetCheck) Err() error {
	err := c.Context.Err()
	if err == nil && c.armed.Load() {
		c.cancel()
	}
	return err
}

type detachedFacetQuery struct {
	metadataQuerier

	armed *atomic.Bool
}

func (q detachedFacetQuery) QueryContext(ctx context.Context, statement string, args ...any) (*sql.Rows, error) {
	rows, err := q.metadataQuerier.QueryContext(context.WithoutCancel(ctx), statement, args...)
	q.armed.Store(true)
	return rows, err
}

func (q *captureSuggestionQuery) QueryContext(ctx context.Context, statement string, args ...any) (*sql.Rows, error) {
	if strings.HasPrefix(statement, "SELECT a.asset_id FROM photo_assets a WHERE") {
		q.args = append([]any(nil), args...)
	}
	return q.metadataQuerier.QueryContext(ctx, statement, args...)
}

func (q cancelCaptureDayQuery) QueryContext(ctx context.Context, statement string, args ...any) (*sql.Rows, error) {
	// Let the rows finish after cancellation, as they can if cancellation
	// arrives after the driver has reached EOF.
	rows, err := q.metadataQuerier.QueryContext(context.WithoutCancel(ctx), statement, args...)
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
					followup := value
					followup.Filters.CaptureAfter, followup.Filters.CaptureBefore = tc.pickAfter, tc.pickBefore
					followup.Sort.Field = "capture_time"
					request := PhotoBrowseRequest{Query: followup, Facets: []string{"year"}}
					groups := 0
					recordPhotoStatements(t, s, func(statement string) {
						if strings.Contains(statement, "substr(COALESCE(pl.day,''),1,4)") {
							groups++
						}
					})
					got, err := s.ListPhotoAssets(ctx, request, nil)
					require.NoError(t, err)
					if tc.seed {
						require.Zero(t, groups)
					} else {
						require.NotZero(t, groups)
					}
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
				require.ErrorIs(t, err, context.Canceled)
				groupCtx, cancelGroup := context.WithCancel(ctx)
				defer cancelGroup()
				var armed atomic.Bool
				_, err = materializeSharedPhotoFacets(cancelAfterFacetCheck{Context: groupCtx, cancel: cancelGroup, armed: &armed}, detachedFacetQuery{metadataQuerier: s.db, armed: &armed}, compiled, "", CoverageSelection{}, []string{"year"}, options)
				require.ErrorIs(t, err, context.Canceled)
			} else {
				facet, err := materializeCaptureDayFacet(ctx, s.db, compiled, "", CoverageSelection{}, tc.members, tc.bytes, read)
				require.NoError(t, err)
				require.True(t, facet.Available)
			}
			_, hit, err := photoFacetMemoLoad(ctx, s.db, compiled, CoverageSelection{}, []string{"year"}, options)
			require.NoError(t, err)
			require.False(t, hit)
		})
	}
}

func TestPhotoSearchTimelineOverlapsYearAndKeepsHiddenSeparate(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	s.photoSearchTest = &photoSearchTestHooks{}
	ctx := t.Context()
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	for i, date := range []string{"2024-01-01T12:00:00Z", "2023-01-01T12:00:00Z", "2023-01-01T12:00:00Z"} {
		node := browsePhotoNode(t, s, fmt.Sprintf("harbor-%d.jpg", i), browseHash(fmt.Sprint("timeline-hidden", i)), "image/jpeg")
		browsePhotoMetadata(t, s, node, date, exifCapture(date))
		if i != 1 {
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
	var timeline SnapshotProjection
	var page PhotoBrowsePage
	var pinned atomic.Bool
	var recordTimeline atomic.Bool
	var timelineSearches atomic.Int32
	recordPhotoStatements(t, s, func(statement string) {
		if recordTimeline.Load() && strings.Contains(statement, "FROM nodes_fts WHERE nodes_fts MATCH") {
			timelineSearches.Add(1)
		}
	})
	entered, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	s.photoSearchTest.afterLexicalPinHook = func() {
		if pinned.CompareAndSwap(false, true) {
			close(entered)
			select {
			case <-resume:
			case <-ctx.Done():
			}
		}
	}
	var wg sync.WaitGroup
	// A selected-year request completes while the timeline snapshot is pinned.
	wg.Go(func() {
		timeline, timelineErr = s.MaterializeQuerySnapshot(ctx, SnapshotRequest{Query: value, FacetsOnly: true, Facets: []string{"capture_day"}})
	})
	<-entered
	page, pageErr = s.ListPhotoAssets(ctx, PhotoBrowseRequest{Query: selected, Facets: []string{"year"}}, nil)
	recordTimeline.Store(true)
	release()
	wg.Wait()
	recordTimeline.Store(false)
	s.photoSearchTest.afterLexicalPinHook = nil
	require.NoError(t, timelineErr)
	require.NoError(t, pageErr)
	require.Zero(t, timelineSearches.Load(), "the pinned timeline reuses the match from the selected-year request")
	day := facetByDimension(t, timeline, "capture_day")
	require.True(t, day.Available)
	require.Len(t, day.Values, 1)
	require.Equal(t, "2023-01-01", day.Values[0].Key)
	hiddenValue := value
	hiddenValue.Filters.CollapseDuplicates = true
	hiddenCompiled, err := (queryCompiler{photoDisplayMetadata: true, photoHidden: true}).compile(ctx, hiddenValue, queryResolver{q: s.db})
	require.NoError(t, err)
	libraryDay, err := materializeCaptureDayFacet(ctx, s.db, hiddenCompiled, "", CoverageSelection{}, 100, 1<<20, nil)
	require.NoError(t, err)
	require.Len(t, libraryDay.Values, 1)
	require.Equal(t, "2023-01-01", libraryDay.Values[0].Key)
	revision, idle := s.writeStamp()
	read := s.photoSearchRead(revision, idle)
	options := defaultSnapshotMaterializeOptions()
	options.SearchRead = read
	options.SearchFilters = value.Filters
	visibleCompiled := hiddenCompiled
	visibleCompiled.photoHidden = false
	visibleKey, err := photoFacetKey(options, visibleCompiled, CoverageSelection{}, "year")
	require.NoError(t, err)
	encoded, err := json.Marshal(photoFacetMemoValue{Dimension: "year", Counts: map[string]int64{"2023": 1}, Labels: map[string]string{"2023": "2023"}, Total: 1})
	require.NoError(t, err)
	read.remember(visibleKey, string(encoded))
	_, hit, err := photoFacetMemoLoad(ctx, s.db, visibleCompiled, CoverageSelection{}, []string{"year"}, options)
	require.NoError(t, err)
	require.True(t, hit)
	_, hit, err = photoFacetMemoLoad(ctx, s.db, hiddenCompiled, CoverageSelection{}, []string{"year"}, options)
	require.NoError(t, err)
	require.False(t, hit)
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
			capture := &captureSuggestionQuery{metadataQuerier: s.db}
			compiled := mustPhotoCompiled(t, s, query)
			require.NoError(t, markSuggestionOnlyMatches(ctx, capture, compiled, "", CoverageSelection{}, false, page.Items, false))
			require.Contains(t, fmt.Sprint(capture.args), machine.ID)
			require.NotContains(t, fmt.Sprint(capture.args), plain.ID)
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
			for _, tc := range []struct{ name, raw string }{
				{"positive", `{"text":"harbor","filters":{"collapse_duplicates":true},"sort":{"field":"name","direction":"asc"}}`},
				{"negative name", `{"syntax":"advanced","text":"harbor AND NOT name:other","filters":{"collapse_duplicates":true},"sort":{"field":"name","direction":"asc"}}`},
			} {
				t.Run(tc.name, func(t *testing.T) {
					request.Query = snapshotTestQuery(t, tc.raw)
					compiled := mustPhotoCompiled(t, s, request.Query)
					statement, _, err := rankedPhotoStatement(compiled, "", CoverageSelection{}, 1, false, true, nil, true)
					require.NoError(t, err)
					require.NotContains(t, statement, "suggested AS MATERIALIZED")
					queries = 0
					page, err := s.ListPhotoAssets(ctx, request, nil)
					require.NoError(t, err)
					require.Len(t, page.Items, 1)
					require.Equal(t, plain.ID, page.Items[0].AssetID)
					require.Zero(t, queries)
				})
			}
		})
	}
}
