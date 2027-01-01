package querystore_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestQuerySnapshotCachePagesAreOpaqueOwnedAndCallerIsolated(t *testing.T) {
	t.Parallel()
	for _, driverCase := range storetest.WalkTestDrivers() {
		t.Run(driverCase.Name, func(t *testing.T) {
			s := storetest.NewTestStoreWithDriver(t, driverCase.Driver)
			for i := range 51 {
				name := strings.Repeat("0", 2-len(string(rune('0'+i/10)))) + string(rune('0'+i/10)) + string(rune('0'+i%10)) + ".txt"
				storetest.MustFile(t, s, s.RootID(), name, storetest.FakeHash("cache-"+name), int64(i+1), "text/plain")
			}

			now := time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC)
			service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{
				Now:     func() time.Time { return now },
				Rand:    bytes.NewReader(bytes.Repeat([]byte{0x11}, querystore.SnapshotIDBytes)),
				HMACKey: bytes.Repeat([]byte{0x22}, 32),
			})
			t.Cleanup(func() { require.NoError(t, service.Close()) })

			first, err := service.Create(t.Context(), "owner-a", querystore.SnapshotRequest{
				Query: storetest.SnapshotTestQuery(t, `{}`), PageSize: 50, Facets: []string{"size"},
			})
			require.NoError(t, err)
			assert.True(t, first.Snapshot)
			assert.Regexp(t, `^[0-9a-f]{32}$`, first.SnapshotID)
			assert.Equal(t, int64(51), first.Total)
			require.Len(t, first.Rows, 50)
			assert.Empty(t, first.PrevCursor)
			require.NotEmpty(t, first.NextCursor)
			assert.Equal(t, now.Add(querystore.QuerySnapshotIdleTTL), first.ExpiresAt)

			next, err := service.Page(t.Context(), "owner-a", first.SnapshotID, first.NextCursor)
			require.NoError(t, err)
			require.Len(t, next.Rows, 1)
			require.NotEmpty(t, next.PrevCursor)
			assert.Empty(t, next.NextCursor)

			first.Rows[0].Name = "mutated"
			first.Query.Text = "mutated"
			first.Facets[0].Dimension = "mutated"
			next.Rows[0].Tags = append(next.Rows[0].Tags, querystore.SnapshotTag{ID: "mutated"})
			again, err := service.Page(t.Context(), "owner-a", first.SnapshotID, next.PrevCursor)
			require.NoError(t, err)
			assert.NotEqual(t, "mutated", again.Rows[0].Name)
			assert.Empty(t, again.Query.Text)
			assert.Equal(t, "size", again.Facets[0].Dimension)

			members, err := service.CopyMembers(t.Context(), "owner-a", first.SnapshotID, first.MemberHash)
			require.NoError(t, err)
			require.Len(t, members, 51)
			members[0].BlobHash = "mutated"
			membersAgain, err := service.CopyMembers(t.Context(), "owner-a", first.SnapshotID, first.MemberHash)
			require.NoError(t, err)
			assert.NotEqual(t, "mutated", membersAgain[0].BlobHash)
			_, err = service.CopyMembers(t.Context(), "owner-a", first.SnapshotID, strings.Repeat("0", 64))
			require.ErrorIs(t, err, querystore.ErrSnapshotMemberHash)

			_, err = service.Page(t.Context(), "owner-b", first.SnapshotID, first.NextCursor)
			require.ErrorIs(t, err, querystore.ErrSnapshotGone)
			tampered := first.NextCursor[:len(first.NextCursor)-1] + "A"
			_, err = service.Page(t.Context(), "owner-a", first.SnapshotID, tampered)
			require.ErrorIs(t, err, querystore.ErrSnapshotCursor)
		})
	}
}

func TestQuerySnapshotCacheReservationsEvictionAndExpiry(t *testing.T) {
	t.Parallel()
	t.Run("capacity pressure expires handles before evicting live rows", func(t *testing.T) {
		s := storetest.New(t)
		storetest.MustFile(t, s, s.RootID(), "a.txt", storetest.FakeHash("pressure-expiry"), 1, "text/plain")
		now := time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC)
		advanceDuringBuild := false
		service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{
			Now:    func() time.Time { return now },
			Limits: querystore.SnapshotCacheLimits{MaxRows: 2, IdleTTL: time.Hour},
			ChargeHook: func(context.Context, string, int64, int64) error {
				if advanceDuringBuild {
					now = now.Add(2 * time.Minute)
					advanceDuringBuild = false
				}
				return nil
			},
		})
		t.Cleanup(func() { require.NoError(t, service.Close()) })
		request := querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{}`)}
		first, err := service.Create(t.Context(), "owner", request)
		require.NoError(t, err)
		now = now.Add(20 * time.Minute)
		second, err := service.Create(t.Context(), "owner", request)
		require.NoError(t, err)
		now = now.Add(9 * time.Minute)
		_, err = service.CopyMembers(t.Context(), "owner", first.SnapshotID, first.MemberHash)
		require.NoError(t, err)
		advanceDuringBuild = true
		_, err = service.Create(t.Context(), "owner", request)
		require.NoError(t, err)
		_, err = service.CopyMembers(t.Context(), "owner", second.SnapshotID, second.MemberHash)
		require.NoError(t, err, "the older live handle must survive when a newer-used handle expires during a build")
	})

	t.Run("publication releases unused batch reservations", func(t *testing.T) {
		s := storetest.New(t)
		storetest.MustFile(t, s, s.RootID(), "a.txt", storetest.FakeHash("batch-reservation"), 1, "text/plain")
		service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{
			Limits: querystore.SnapshotCacheLimits{MaxRows: 2},
		})
		t.Cleanup(func() { require.NoError(t, service.Close()) })
		request := querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{}`)}
		first, err := service.Create(t.Context(), "owner", request)
		require.NoError(t, err)
		_, err = service.Create(t.Context(), "owner", request)
		require.NoError(t, err)
		_, err = service.CopyMembers(t.Context(), "owner", first.SnapshotID, first.MemberHash)
		require.NoError(t, err, "unused reservations must not evict an existing snapshot")
		stats := service.Stats()
		assert.Equal(t, int64(2), stats.CachedRows)
		assert.Zero(t, stats.ReservedRows)
		assert.Zero(t, stats.ReservedBytes)
		assert.Less(t, stats.CachedBytes, int64(256<<10))
	})

	t.Run("incremental row admission releases failed build", func(t *testing.T) {
		s := storetest.New(t)
		for _, name := range []string{"a.txt", "b.txt"} {
			storetest.MustFile(t, s, s.RootID(), name, storetest.FakeHash("admit-"+name), 1, "text/plain")
		}
		service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{
			Limits: querystore.SnapshotCacheLimits{MaxRows: 1}, HMACKey: bytes.Repeat([]byte{1}, 32),
		})
		t.Cleanup(func() { require.NoError(t, service.Close()) })
		_, err := service.Create(t.Context(), "owner", querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{}`)})
		require.ErrorIs(t, err, querystore.ErrSnapshotAdmission)
		assert.Equal(t, querystore.SnapshotCacheStats{}, service.Stats())
	})

	t.Run("complete least recently used handle is evicted", func(t *testing.T) {
		s := storetest.New(t)
		storetest.MustFile(t, s, s.RootID(), "a.txt", storetest.FakeHash("lru"), 1, "text/plain")
		ids := append(bytes.Repeat([]byte{1}, querystore.SnapshotIDBytes), bytes.Repeat([]byte{2}, querystore.SnapshotIDBytes)...)
		service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{
			Limits: querystore.SnapshotCacheLimits{MaxHandles: 1}, Rand: bytes.NewReader(ids), HMACKey: bytes.Repeat([]byte{3}, 32),
		})
		t.Cleanup(func() { require.NoError(t, service.Close()) })
		first, err := service.Create(t.Context(), "owner-a", querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{}`)})
		require.NoError(t, err)
		second, err := service.Create(t.Context(), "owner-b", querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{}`)})
		require.NoError(t, err)
		_, err = service.CopyMembers(t.Context(), "owner-a", first.SnapshotID, first.MemberHash)
		require.ErrorIs(t, err, querystore.ErrSnapshotGone)
		_, err = service.CopyMembers(t.Context(), "owner-b", second.SnapshotID, second.MemberHash)
		require.NoError(t, err)
	})

	t.Run("idle and absolute deadlines are checked without sleeping", func(t *testing.T) {
		s := storetest.New(t)
		storetest.MustFile(t, s, s.RootID(), "a.txt", storetest.FakeHash("ttl"), 1, "text/plain")
		now := time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC)
		service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{
			Now: func() time.Time { return now }, HMACKey: bytes.Repeat([]byte{4}, 32),
		})
		t.Cleanup(func() { require.NoError(t, service.Close()) })
		page, err := service.Create(t.Context(), "owner", querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{}`)})
		require.NoError(t, err)
		now = now.Add(querystore.QuerySnapshotIdleTTL + time.Nanosecond)
		_, err = service.CopyMembers(t.Context(), "owner", page.SnapshotID, page.MemberHash)
		require.ErrorIs(t, err, querystore.ErrSnapshotGone)
		assert.Equal(t, int64(0), service.Stats().CachedRows)

		now = time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC)
		absolute, err := service.Create(t.Context(), "owner", querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{}`)})
		require.NoError(t, err)
		for range 2 {
			now = now.Add(10 * time.Minute)
			_, err = service.CopyMembers(t.Context(), "owner", absolute.SnapshotID, absolute.MemberHash)
			require.NoError(t, err)
		}
		now = now.Add(10*time.Minute + time.Nanosecond)
		_, err = service.CopyMembers(t.Context(), "owner", absolute.SnapshotID, absolute.MemberHash)
		require.ErrorIs(t, err, querystore.ErrSnapshotGone)
	})
}

func TestQuerySnapshotCacheReplacementPreservesAcceptedHandle(t *testing.T) {
	t.Parallel()
	for _, budget := range []string{"owner", "rows"} {
		t.Run(budget, func(t *testing.T) {
			s := storetest.New(t)
			storetest.BrowsePhotoNode(t, s, "accepted.jpg", storetest.BrowseHash("accepted"), "image/jpeg")
			definition, err := s.CreateSavedQuery(t.Context(), "Photos", "", querystore.SavedQueryKindQuery, []byte(`{}`))
			require.NoError(t, err)
			options := querystore.QuerySnapshotServiceOptions{Limits: querystore.SnapshotCacheLimits{MaxOwnerHandles: 2}}
			if budget == "rows" {
				options.Limits.MaxRows = 1
			}
			service := querystore.NewQuerySnapshotServiceWith(s.Query, options)
			t.Cleanup(func() { require.NoError(t, service.Close()) })
			request := querystore.SnapshotRequest{Photos: true}
			_, accepted, err := service.RunSaved(t.Context(), "owner", definition.ID, definition.Revision, request, nil)
			require.NoError(t, err)
			if budget == "owner" {
				_, _, err = service.RunSaved(t.Context(), "owner", definition.ID, definition.Revision, request, nil)
				require.NoError(t, err)
			}
			request.ReplacesSnapshotID = accepted.SnapshotID
			if budget == "rows" {
				_, _, err = service.RunSaved(t.Context(), "owner", definition.ID, definition.Revision, request, nil)
				require.ErrorIs(t, err, querystore.ErrSnapshotAdmission, "row budget rejects replacement")
				_, err = service.CopyMembers(t.Context(), "owner", accepted.SnapshotID, accepted.MemberHash)
				require.NoError(t, err, "row budget rejection preserves accepted handle")
			} else {
				_, _, err = service.RunSaved(t.Context(), "owner", definition.ID, definition.Revision, request, nil)
				require.NoError(t, err)
				_, err = service.CopyMembers(t.Context(), "owner", accepted.SnapshotID, accepted.MemberHash)
				require.NoError(t, err, "owner budget replacement preserves the accepted LRU handle")
			}
		})
	}
}

func TestQuerySnapshotCacheRevokeAndShutdownCancelBuilders(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.MustFile(t, s, s.RootID(), "a.txt", storetest.FakeHash("cancel"), 1, "text/plain")

	entered := make(chan string, 2)
	release := make(chan struct{})
	releaseBuilder := sync.OnceFunc(func() { close(release) })
	canceled := make(chan struct{})
	service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{
		HMACKey: bytes.Repeat([]byte{5}, 32),
		ChargeHook: func(ctx context.Context, owner string, rows, _ int64) error {
			if rows == 0 {
				return nil
			}
			entered <- owner
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				if owner == "owner-b" {
					close(canceled)
					<-release
				}
				return ctx.Err()
			}
		},
	})
	t.Cleanup(func() {
		releaseBuilder()
		require.NoError(t, service.Close())
	})
	value := storetest.SnapshotTestQuery(t, `{}`)

	result := make(chan error, 1)
	go func() {
		_, createErr := service.Create(context.Background(), "owner-a", querystore.SnapshotRequest{Query: value})
		result <- createErr
	}()
	require.Equal(t, "owner-a", <-entered)
	assert.Positive(t, service.Stats().ReservedBytes)
	service.Revoke("owner-a")
	require.ErrorIs(t, <-result, context.Canceled)
	assert.Equal(t, int64(0), service.Stats().ReservedBytes)

	go func() {
		_, createErr := service.Create(context.Background(), "owner-b", querystore.SnapshotRequest{Query: value})
		result <- createErr
	}()
	require.Equal(t, "owner-b", <-entered)
	service.Stop()
	<-canceled
	deadline, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, service.Shutdown(deadline), context.Canceled)
	releaseBuilder()
	require.ErrorIs(t, <-result, context.Canceled)
	require.NoError(t, service.Close())
	require.NoError(t, service.Close())
	assert.Equal(t, querystore.SnapshotCacheStats{}, service.Stats())
}

func TestQuerySnapshotCacheRejectsBusyAndCanceledAdmission(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.MustFile(t, s, s.RootID(), "a.txt", storetest.FakeHash("busy"), 1, "text/plain")
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{
		HMACKey: bytes.Repeat([]byte{6}, 32),
		ChargeHook: func(ctx context.Context, _ string, rows, _ int64) error {
			if rows > 0 {
				entered <- struct{}{}
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		},
	})
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	value := storetest.SnapshotTestQuery(t, `{}`)
	var wg sync.WaitGroup
	for i := range querystore.QuerySnapshotMaxBuilders {
		wg.Add(1)
		go func(owner string) {
			defer wg.Done()
			_, createErr := service.Create(context.Background(), owner, querystore.SnapshotRequest{Query: value})
			assert.NoError(t, createErr)
		}(string(rune('a' + i)))
	}
	for range querystore.QuerySnapshotMaxBuilders {
		<-entered
	}
	_, err := service.Create(t.Context(), "third", querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{}`)})
	require.ErrorIs(t, err, querystore.ErrSnapshotBusy)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = service.Create(canceled, "canceled", querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{}`)})
	require.ErrorIs(t, err, context.Canceled)
	close(release)
	wg.Wait()
}

func TestQuerySnapshotCachePreparationPanicReleasesReservation(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.MustFile(t, s, s.RootID(), "a.txt", storetest.FakeHash("snapshot-panic"), 1, "text/plain")
	service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{
		HMACKey: bytes.Repeat([]byte{0x77}, 32),
		ChargeHook: func(context.Context, string, int64, int64) error {
			panic("synthetic snapshot preparation panic")
		},
	})
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_, _ = service.Create(t.Context(), "owner", querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{}`)})
	}()
	assert.Equal(t, "synthetic snapshot preparation panic", recovered)
	stats := service.Stats()
	assert.Equal(t, querystore.SnapshotCacheStats{}, stats)
	if stats == (querystore.SnapshotCacheStats{}) {
		require.NoError(t, service.Close())
	}
}

func TestQuerySnapshotCursorRejectsValidlySignedWrongBounds(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.MustFile(t, s, s.RootID(), "a.txt", storetest.FakeHash("cursor"), 1, "text/plain")
	service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{HMACKey: bytes.Repeat([]byte{7}, 32)})
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	page, err := service.Create(t.Context(), "owner", querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{}`)})
	require.NoError(t, err)
	cursor, err := service.EncodeCursor("owner", querystore.SnapshotCursorPayload{
		SnapshotID: page.SnapshotID, QueryFingerprint: page.QueryFingerprint,
		SortField: page.Query.Sort.Field, SortDirection: page.Query.Sort.Direction,
		PageDirection: "next", PageSize: page.PageSize, Offset: 1,
	})
	require.NoError(t, err)
	payloadPart, _, ok := strings.Cut(cursor, ".")
	require.True(t, ok)
	rawPayload, err := base64.RawURLEncoding.DecodeString(payloadPart)
	require.NoError(t, err)
	assert.NotContains(t, string(rawPayload), "owner")
	assert.NotContains(t, string(rawPayload), base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	var payload querystore.SnapshotCursorPayload
	require.NoError(t, json.Unmarshal(rawPayload, &payload))
	assert.Equal(t, page.SnapshotID, payload.SnapshotID)
	_, err = service.Page(t.Context(), "owner", page.SnapshotID, cursor)
	require.ErrorIs(t, err, querystore.ErrSnapshotCursor)
	_, err = service.Page(t.Context(), "owner", page.SnapshotID, strings.Repeat("x", querystore.MaxSnapshotCursorBytes+1))
	require.ErrorIs(t, err, querystore.ErrSnapshotCursor)
}

func TestQuerySnapshotCacheEmptyPopulationHasOneCursorlessPage(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	service := querystore.NewQuerySnapshotService(s.Query)
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	page, err := service.Create(t.Context(), "owner", querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{}`)})
	require.NoError(t, err)
	assert.True(t, page.Snapshot)
	assert.Zero(t, page.Total)
	assert.Empty(t, page.Rows)
	assert.Empty(t, page.PrevCursor)
	assert.Empty(t, page.NextCursor)
}

func TestQuerySnapshotCacheConcurrentPageAndRevoke(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	for i := range 51 {
		name := string(rune('a'+i%26)) + string(rune('a'+i/26)) + ".txt"
		storetest.MustFile(t, s, s.RootID(), name, storetest.FakeHash("race-"+name), 1, "text/plain")
	}
	service := querystore.NewQuerySnapshotService(s.Query)
	page, err := service.Create(t.Context(), "owner", querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{}`), PageSize: 50})
	require.NoError(t, err)
	require.NotEmpty(t, page.NextCursor)
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			_, pageErr := service.Page(context.Background(), "owner", page.SnapshotID, page.NextCursor)
			if pageErr != nil {
				assert.ErrorIs(t, pageErr, querystore.ErrSnapshotGone)
			}
		})
	}
	service.Revoke("owner")
	wg.Wait()
	require.NoError(t, service.Close())
}

func TestQuerySnapshotCacheRejectsNilStoreAtOperationTime(t *testing.T) {
	t.Parallel()
	service := querystore.NewQuerySnapshotService(nil)
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	_, err := service.Create(t.Context(), "owner", querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{}`)})
	require.Error(t, err)
}

func TestCaptureDayCountsPreservePageableSnapshots(t *testing.T) {
	t.Parallel()
	for _, driverCase := range storetest.WalkTestDrivers() {
		t.Run(driverCase.Name, func(t *testing.T) {
			s := storetest.NewTestStoreWithDriver(t, driverCase.Driver)
			for i := range 51 {
				storetest.MustFile(t, s, s.RootID(), fmt.Sprintf("doc-%02d.txt", i), storetest.FakeHash(fmt.Sprintf("counts-doc-%d", i)), 1, "text/plain")
			}
			photo := storetest.MustFile(t, s, s.RootID(), "photo.jpg", storetest.FakeHash("counts-photo"), 1, "image/jpeg")
			service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{Limits: querystore.SnapshotCacheLimits{MaxHandles: 1}})
			t.Cleanup(func() { require.NoError(t, service.Close()) })
			first, err := service.Create(t.Context(), "owner", querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{}`), PageSize: 50})
			require.NoError(t, err)
			baseline := service.Stats()
			tag := storetest.MustTag(t, s, strings.Repeat("x", 65<<10))
			storetest.MustAssignTag(t, s, tag.ID, photo.ID, photo.Revision)
			request := querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{}`), FacetsOnly: true, Facets: []string{"capture_day"}}
			for range 10 {
				counts, err := service.CreateFacets(t.Context(), "owner", request)
				require.NoError(t, err)
				require.Equal(t, int64(1), *counts.Facets[0].Total)
				assert.Empty(t, counts.Rows)
				assert.Equal(t, baseline, service.Stats())
			}
			original := service.Limits
			service.Limits.MaxRows = baseline.CachedRows
			_, err = service.CreateFacets(t.Context(), "owner", request)
			require.NoError(t, err)
			assert.Equal(t, baseline, service.Stats())
			service.Limits = original
			page, err := service.Page(t.Context(), "owner", first.SnapshotID, first.NextCursor)
			require.NoError(t, err)
			require.Len(t, page.Rows, 2)
		})
	}
}

func TestCreateFacetsCaptureDayDeadline(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.MustFile(t, s, s.RootID(), "photo.jpg", storetest.FakeHash("counts-deadline"), 1, "image/jpeg")
	ready := make(chan struct{})
	close(ready)
	var deadline time.Time
	db := s.DB
	s.DB = sql.OpenDB(storetest.PhotoSearchBeginConnector{
		Db: db, Start: func() {}, Release: ready,
		Query: func(ctx context.Context, query string) {
			if strings.Contains(query, "GROUP BY COALESCE(pl.day") {
				deadline, _ = ctx.Deadline()
			}
		},
	})
	t.Cleanup(func() {
		require.NoError(t, s.DB.Close())
		s.DB = db
	})
	service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{})
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	request := querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{}`), FacetsOnly: true, Facets: []string{"capture_day"}}

	start := time.Now()
	_, err := service.CreateFacets(t.Context(), "photos", request)
	require.NoError(t, err)
	require.WithinRange(t, deadline, start.Add(25*time.Second), time.Now().Add(25*time.Second))
}

func TestCaptureDayCountsEvictIdleSnapshotsWhenBytesAreFull(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.MustFile(t, s, s.RootID(), "photo.jpg", storetest.FakeHash("counts-evict"), 1, "image/jpeg")
	service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{})
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	idle, err := service.Create(t.Context(), "documents", querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{}`)})
	require.NoError(t, err)
	service.Limits.MaxBytes = service.Stats().CachedBytes
	request := querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{}`), FacetsOnly: true, Facets: []string{"capture_day"}}
	counts, err := service.CreateFacets(t.Context(), "photos", request)
	require.NoError(t, err)
	require.Equal(t, int64(1), *counts.Facets[0].Total)
	_, err = service.Page(t.Context(), "documents", idle.SnapshotID, "")
	require.ErrorIs(t, err, querystore.ErrSnapshotGone)
	assert.Equal(t, querystore.SnapshotCacheStats{}, service.Stats())
}

func TestCaptureDayCountsUseSeparateBuilderSlots(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.MustFile(t, s, s.RootID(), "photo.jpg", storetest.FakeHash("counts-slots"), 1, "image/jpeg")
	entered := make(chan struct{})
	release := make(chan struct{})
	var block sync.Once
	service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{
		Limits: querystore.SnapshotCacheLimits{MaxBuilders: 1},
		ChargeHook: func(_ context.Context, owner string, _, bytes int64) error {
			if owner == "photos" && bytes > 0 {
				block.Do(func() { close(entered); <-release })
			}
			return nil
		},
	})
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	request := querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{}`), FacetsOnly: true, Facets: []string{"capture_day"}}
	done := make(chan error, 1)
	go func() { _, err := service.CreateFacets(t.Context(), "photos", request); done <- err }()
	<-entered
	_, err := service.Create(t.Context(), "documents", querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{}`)})
	require.NoError(t, err)
	_, err = service.CreateFacets(t.Context(), "documents", request)
	require.ErrorIs(t, err, querystore.ErrSnapshotBusy)
	unblock()
	require.NoError(t, <-done)
}

func TestCaptureDayCountsCancellationKeepsReservationsUntilStopped(t *testing.T) {
	t.Parallel()
	for _, revoke := range []bool{false, true} {
		t.Run(strconv.FormatBool(revoke), func(t *testing.T) {
			s := storetest.New(t)
			storetest.MustFile(t, s, s.RootID(), "photo.jpg", storetest.FakeHash("counts-cancel"), 1, "image/jpeg")
			entered := make(chan struct{})
			release := make(chan struct{})
			service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{Limits: querystore.SnapshotCacheLimits{MaxBuilders: 1}, ChargeHook: func(ctx context.Context, _ string, _, bytes int64) error {
				if bytes > 0 {
					close(entered)
					<-release
					return ctx.Err()
				}
				return nil
			}})
			t.Cleanup(func() { require.NoError(t, service.Close()) })
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			request := querystore.SnapshotRequest{Query: storetest.SnapshotTestQuery(t, `{}`), FacetsOnly: true, Facets: []string{"capture_day"}}
			done := make(chan error, 1)
			go func() { _, err := service.CreateFacets(ctx, "owner", request); done <- err }()
			<-entered
			_, err := service.CreateFacets(t.Context(), "other", request)
			require.ErrorIs(t, err, querystore.ErrSnapshotBusy)
			if revoke {
				service.Revoke("owner")
			} else {
				cancel()
			}
			assert.Equal(t, int64(1), service.Stats().ActiveBuilders)
			assert.Zero(t, service.Stats().ReservedHandles)
			assert.Zero(t, service.Stats().ReservedRows)
			assert.Positive(t, service.Stats().ReservedBytes)
			close(release)
			require.ErrorIs(t, <-done, context.Canceled)
			assert.Equal(t, querystore.SnapshotCacheStats{}, service.Stats())
		})
	}
}

func TestQuerySnapshotCachePinsLexicalGenerationUntilSnapshotRemoved(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T, opts querystore.QuerySnapshotServiceOptions) (*store.Store, *querystore.QuerySnapshotService, processingstore.ProcessingProfileRecord, corestore.Node, corestore.Node, corestore.Node, querystore.SnapshotPage) {
		t.Helper()
		s, profile, first := publishedPinStore(t)
		second := pinFile(t, s, "second.pdf")
		third := pinFile(t, s, "third.pdf")
		service := querystore.NewQuerySnapshotServiceWith(s.Query, opts)
		t.Cleanup(func() { require.NoError(t, service.Close()) })
		page, err := service.Create(t.Context(), "owner-a", renditionCoverageRequest(t, profile))
		require.NoError(t, err)
		require.Equal(t, "rendition", page.Generation.Kind)
		require.NotEmpty(t, page.Generation.GenerationID)
		return s, service, profile, first, second, third, page
	}

	releases := []struct {
		name    string
		options func(now *time.Time) querystore.QuerySnapshotServiceOptions
		release func(*testing.T, *querystore.QuerySnapshotService, *time.Time, querystore.SnapshotPage)
	}{
		{name: "revoke", release: func(_ *testing.T, service *querystore.QuerySnapshotService, _ *time.Time, _ querystore.SnapshotPage) {
			service.Revoke("owner-a")
		}},
		{name: "close", release: func(t *testing.T, service *querystore.QuerySnapshotService, _ *time.Time, _ querystore.SnapshotPage) {
			t.Helper()

			require.NoError(t, service.Close())
		}},
		{
			name: "expiry",
			options: func(now *time.Time) querystore.QuerySnapshotServiceOptions {
				return querystore.QuerySnapshotServiceOptions{Now: func() time.Time { return *now }}
			},
			release: func(t *testing.T, service *querystore.QuerySnapshotService, now *time.Time, page querystore.SnapshotPage) {
				t.Helper()

				*now = now.Add(querystore.QuerySnapshotIdleTTL + time.Second)
				_, err := service.CopyMembers(t.Context(), "owner-a", page.SnapshotID, page.MemberHash)
				require.ErrorIs(t, err, querystore.ErrSnapshotGone)
			},
		},
	}
	for _, test := range releases {
		t.Run(test.name+" releases pin so the next publication collects the generation", func(t *testing.T) {
			t.Parallel()
			now := time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC)
			var options querystore.QuerySnapshotServiceOptions
			if test.options != nil {
				options = test.options(&now)
			}
			s, service, profile, first, second, third, page := setup(t, options)
			gen1 := page.Generation.GenerationID
			assert.Equal(t, []querystore.LexicalGenerationRoot{{GenerationID: gen1, ReaderCount: 1}}, s.LeasedLexicalGenerationRoots())

			// A second publication advances the lexical head; the active snapshot pins gen1.
			storetest.CollectionCoveragePublish(t, s, second, profile, "complete")
			_, err := s.ResolveRenditionText(t.Context(), snapshotRenditionBinding(first, profile, page))
			require.NoError(t, err)
			plan, err := s.DerivativeGCPlan(t.Context())
			require.NoError(t, err)
			assert.NotContains(t, plan.LexicalGenerations, gen1)

			test.release(t, service, &now, page)
			assert.Empty(t, s.LeasedLexicalGenerationRoots())

			// A subsequent head flip collects the now-unpinned superseded generation.
			storetest.CollectionCoveragePublish(t, s, third, profile, "complete")
			_, err = s.ResolveRenditionText(t.Context(), snapshotRenditionBinding(first, profile, page))
			require.ErrorIs(t, err, processingstore.ErrRenditionTextStale)
		})
	}

	t.Run("LRU eviction releases old pin", func(t *testing.T) {
		t.Parallel()
		s, service, profile, first, second, third, page := setup(t, querystore.QuerySnapshotServiceOptions{
			Limits: querystore.SnapshotCacheLimits{MaxOwnerHandles: 1},
		})
		gen1 := page.Generation.GenerationID
		storetest.CollectionCoveragePublish(t, s, second, profile, "complete")

		secondPage, err := service.Create(t.Context(), "owner-a", renditionCoverageRequest(t, profile))
		require.NoError(t, err)
		require.NotEqual(t, gen1, secondPage.Generation.GenerationID)
		assert.Equal(t, []querystore.LexicalGenerationRoot{{GenerationID: secondPage.Generation.GenerationID, ReaderCount: 1}}, s.LeasedLexicalGenerationRoots())

		storetest.CollectionCoveragePublish(t, s, third, profile, "complete")
		_, err = s.ResolveRenditionText(t.Context(), snapshotRenditionBinding(first, profile, page))
		require.ErrorIs(t, err, processingstore.ErrRenditionTextStale)
		_, err = s.ResolveRenditionText(t.Context(), snapshotRenditionBinding(second, profile, secondPage))
		require.NoError(t, err)
	})

	t.Run("publication after pin during snapshot build preserves pinned generation", func(t *testing.T) {
		t.Parallel()
		s, profile, first := publishedPinStore(t)
		second := pinFile(t, s, "second.pdf")

		var publishOnce sync.Once
		service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{
			ChargeHook: func(_ context.Context, _ string, rows, _ int64) error {
				if rows > 0 {
					publishOnce.Do(func() {
						storetest.CollectionCoveragePublish(t, s, second, profile, "complete")
					})
				}
				return nil
			},
		})
		t.Cleanup(func() { require.NoError(t, service.Close()) })

		page, err := service.Create(t.Context(), "owner-a", renditionCoverageRequest(t, profile))
		require.NoError(t, err)
		head, err := s.ActiveLexicalGeneration(t.Context())
		require.NoError(t, err)
		require.NotEqual(t, head.ID, page.Generation.GenerationID, "second publication advanced head while snapshot built")
		_, err = s.ResolveRenditionText(t.Context(), snapshotRenditionBinding(first, profile, page))
		require.NoError(t, err)
	})

	t.Run("pre-pin collection triggers confirmation and retries onto newer generation", func(t *testing.T) {
		t.Parallel()
		s, profile, _ := publishedPinStore(t)
		second := pinFile(t, s, "second.pdf")
		gen1, err := s.ActiveLexicalGeneration(t.Context())
		require.NoError(t, err)

		var publishOnce sync.Once
		s.BeforeLexicalPinHook = func() {
			publishOnce.Do(func() {
				storetest.CollectionCoveragePublish(t, s, second, profile, "complete")
			})
		}
		var maxReservedRows int64
		var service *querystore.QuerySnapshotService
		service = querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{
			Limits: querystore.SnapshotCacheLimits{MaxRows: 4},
			ChargeHook: func(context.Context, string, int64, int64) error {
				if reserved := service.Stats().ReservedRows; reserved > maxReservedRows {
					maxReservedRows = reserved
				}
				return nil
			},
		})
		t.Cleanup(func() { require.NoError(t, service.Close()) })

		page, err := service.Create(t.Context(), "owner-a", renditionCoverageRequest(t, profile))
		require.NoError(t, err)
		gen2, err := s.ActiveLexicalGeneration(t.Context())
		require.NoError(t, err)
		require.NotEqual(t, gen1.ID, gen2.ID)
		assert.Equal(t, gen2.ID, page.Generation.GenerationID)
		assert.Equal(t, []querystore.LexicalGenerationRoot{{GenerationID: gen2.ID, ReaderCount: 1}}, s.LeasedLexicalGenerationRoots())
		_, err = s.ResolveRenditionText(t.Context(), snapshotRenditionBinding(second, profile, page))
		require.NoError(t, err)

		assert.Equal(t, int64(len(page.Rows)), maxReservedRows, "retry must reuse existing build reservations without double-charging")
		stats := service.Stats()
		assert.Zero(t, stats.ActiveBuilders)
		assert.Zero(t, stats.ReservedHandles)
		assert.Zero(t, stats.ReservedRows)
		assert.Zero(t, stats.ReservedBytes)
		assert.Equal(t, int64(1), stats.CachedHandles)
		assert.Equal(t, int64(len(page.Rows)), stats.CachedRows)
	})

	t.Run("cancellation during pin retry releases lease and reservations", func(t *testing.T) {
		t.Parallel()
		s, profile, _ := publishedPinStore(t)
		second := pinFile(t, s, "second.pdf")

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		attempts := 0
		s.BeforeLexicalPinHook = func() {
			attempts++
			if attempts == 1 {
				storetest.CollectionCoveragePublish(t, s, second, profile, "complete")
				return
			}
			cancel()
		}
		service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{})
		t.Cleanup(func() { require.NoError(t, service.Close()) })

		_, err := service.Create(ctx, "owner-a", renditionCoverageRequest(t, profile))
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 2, attempts)
		assert.Empty(t, s.LeasedLexicalGenerationRoots())
		assert.Equal(t, querystore.SnapshotCacheStats{}, service.Stats())
	})

	t.Run("exhausting pin retries returns ErrSnapshotBusy without leaking leases", func(t *testing.T) {
		t.Parallel()
		s := storetest.New(t)
		storetest.SeedRenditionCatalogVersions(t, s)
		profile := storetest.CatalogProcessingProfile(t, false)
		nodes := make([]corestore.Node, 5)
		for i := range nodes {
			node := storetest.MustFile(t, s, s.RootID(), fmt.Sprintf("file-%d.pdf", i), storetest.CatalogSourceHash, 20, "application/pdf")
			nodes[i] = node
		}
		storetest.CollectionCoveragePublish(t, s, nodes[0], profile, "complete")

		nextIdx := 1
		s.BeforeLexicalPinHook = func() {
			if nextIdx < len(nodes) {
				storetest.CollectionCoveragePublish(t, s, nodes[nextIdx], profile, "complete")
				nextIdx++
			}
		}
		service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{})
		t.Cleanup(func() { require.NoError(t, service.Close()) })

		_, err := service.Create(t.Context(), "owner-a", renditionCoverageRequest(t, profile))
		require.ErrorIs(t, err, querystore.ErrSnapshotBusy)
		assert.Empty(t, s.LeasedLexicalGenerationRoots())
		assert.Equal(t, querystore.SnapshotCacheStats{}, service.Stats())
	})

	t.Run("facets-only, aborted, and post-commit revoked saved query runs do not leak lexical leases", func(t *testing.T) {
		t.Parallel()
		s, profile, _ := publishedPinStore(t)
		saved, err := s.CreateSavedQuery(t.Context(), "All", "", querystore.SavedQueryKindQuery, []byte(`{}`))
		require.NoError(t, err)

		sentinel := errors.New("abort before saved-run commit")
		service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{
			SavedRunBeforeCommitHook: func(context.Context) error { return sentinel },
		})
		t.Cleanup(func() { require.NoError(t, service.Close()) })

		_, err = service.CreateFacets(t.Context(), "owner-a", querystore.SnapshotRequest{
			Query: storetest.SnapshotTestQuery(t, `{}`), FacetsOnly: true, Facets: []string{"capture_day"},
		})
		require.NoError(t, err)
		assert.Empty(t, s.LeasedLexicalGenerationRoots())

		_, _, err = service.RunSaved(t.Context(), "owner-a", saved.ID, saved.Revision, querystore.SnapshotRequest{
			Coverage: photostore.CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint},
		}, nil)
		require.ErrorIs(t, err, sentinel)
		assert.Empty(t, s.LeasedLexicalGenerationRoots())

		var revokeService *querystore.QuerySnapshotService
		revokeService = querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{
			SavedRunCommittedHook: func() { revokeService.Revoke("owner-a") },
		})
		t.Cleanup(func() { require.NoError(t, revokeService.Close()) })

		_, _, err = revokeService.RunSaved(t.Context(), "owner-a", saved.ID, saved.Revision, querystore.SnapshotRequest{
			Coverage: photostore.CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint},
		}, nil)
		require.NoError(t, err)
		assert.Empty(t, s.LeasedLexicalGenerationRoots())
		assert.Equal(t, querystore.SnapshotCacheStats{}, revokeService.Stats())
	})

	t.Run("panic inside retained lexical read releases lease", func(t *testing.T) {
		t.Parallel()
		s, _, _ := publishedPinStore(t)

		assert.PanicsWithValue(t, "simulated reader panic", func() {
			_, _, _ = s.WithLexicalGenerationReadLease(t.Context(), true, func(corestore.MetadataQuerier, processingstore.LexicalGeneration) error {
				panic("simulated reader panic")
			})
		})
		assert.Empty(t, s.LeasedLexicalGenerationRoots())
	})

	t.Run("uncontended snapshot creation does not block on an unrelated storage writer", func(t *testing.T) {
		t.Parallel()
		s, profile, _ := publishedPinStore(t)

		service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{})
		t.Cleanup(func() { require.NoError(t, service.Close()) })

		entered := make(chan struct{})
		release := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- s.WithStorageTx(t.Context(), func(*sql.Tx) error {
				close(entered)
				<-release
				return nil
			})
		}()
		var releaseOnce sync.Once
		releaseWriter := func() { releaseOnce.Do(func() { close(release) }) }
		waited := false
		defer func() {
			releaseWriter()
			if !waited {
				if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
					t.Errorf("background writer failed: %v", err)
				}
			}
		}()
		<-entered

		createCtx, cancelCreate := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancelCreate()
		page, err := service.Create(createCtx, "owner-a", renditionCoverageRequest(t, profile))
		releaseWriter()
		waited = true
		require.NoError(t, <-done)
		require.NoError(t, err)
		require.NotEmpty(t, page.Generation.GenerationID)
		assert.Len(t, s.LeasedLexicalGenerationRoots(), 1)
	})

	t.Run("explicit derivative purge removes purged text despite cached snapshot", func(t *testing.T) {
		t.Parallel()
		s, service, profile, first, _, _, page := setup(t, querystore.QuerySnapshotServiceOptions{})
		require.Equal(t, []querystore.LexicalGenerationRoot{{GenerationID: page.Generation.GenerationID, ReaderCount: 1}}, s.LeasedLexicalGenerationRoots())

		report, err := s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{All: true})
		require.NoError(t, err)
		assert.Equal(t, 1, report.RemovedBuilds)
		assert.Equal(t, 1, report.RemovedLexicalGenerations)
		assert.Empty(t, report.RetainedLexicalGenerations)
		assert.Empty(t, report.RetainedBuildIDs)

		_, err = s.ResolveRenditionText(t.Context(), snapshotRenditionBinding(first, profile, page))
		require.ErrorIs(t, err, corestore.ErrNotFound)

		service.Revoke("owner-a")
		assert.Empty(t, s.LeasedLexicalGenerationRoots())
	})

	t.Run("in-flight collector spanning read-to-pin triggers confirmation and retries", func(t *testing.T) {
		t.Parallel()
		s, profile, first := publishedPinStore(t)
		gen1, err := s.ActiveLexicalGeneration(t.Context())
		require.NoError(t, err)

		gen2ID := storetest.TestSHA256([]byte("overlap-gen2"))
		require.NotEqual(t, gen1.ID, gen2ID)
		_, err = s.StageLexicalGeneration(t.Context(), gen2ID)
		require.NoError(t, err)

		collected := make(chan struct{})
		allowCommit := make(chan struct{})
		commitDone := make(chan error, 1)
		go func() {
			commitDone <- s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
				if err := s.PublishLexicalHeadTx(t.Context(), tx, gen2ID); err != nil {
					return err
				}
				// beginLexicalCollection has already run and deleted gen1 uncommitted;
				// keep the collector active across Create's read and pin so collectSeq
				// stays constant between R1 and R4 and only activeBefore/activeAfter triggers confirm.
				close(collected)
				<-allowCommit
				return nil
			})
		}()
		var releaseOnce sync.Once
		releaseCommit := func() { releaseOnce.Do(func() { close(allowCommit) }) }
		waited := false
		defer func() {
			releaseCommit()
			if !waited {
				if err := <-commitDone; err != nil && !errors.Is(err, context.Canceled) {
					t.Errorf("overlapping collector failed: %v", err)
				}
			}
		}()
		<-collected

		var chargeOnce sync.Once
		var commitErr error
		service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{
			ChargeHook: func(context.Context, string, int64, int64) error {
				chargeOnce.Do(func() {
					// ChargeHook runs after pinLexicalGeneration has already computed needsConfirm
					// while the collector was still paused (seqBefore == seqAfter, activeBefore && activeAfter).
					releaseCommit()
					waited = true
					commitErr = <-commitDone
				})
				return nil
			},
		})
		t.Cleanup(func() { require.NoError(t, service.Close()) })

		page, err := service.Create(t.Context(), "owner-a", renditionCoverageRequest(t, profile))
		if !waited {
			releaseCommit()
			waited = true
			commitErr = <-commitDone
		}
		require.NoError(t, commitErr)
		require.NoError(t, err)
		assert.Equal(t, gen2ID, page.Generation.GenerationID)
		assert.Equal(t, []querystore.LexicalGenerationRoot{{GenerationID: gen2ID, ReaderCount: 1}}, s.LeasedLexicalGenerationRoots())
		_, err = s.ResolveRenditionText(t.Context(), snapshotRenditionBinding(first, profile, page))
		require.NoError(t, err)
	})
}

// publishedPinStore publishes first.pdf's rendition. Files added with pinFile
// share its source, so publishing one of them advances the lexical head.
func publishedPinStore(t *testing.T) (s *store.Store, profile processingstore.ProcessingProfileRecord, first corestore.Node) {
	t.Helper()
	s = storetest.New(t)
	storetest.SeedRenditionCatalogVersions(t, s)
	profile = storetest.CatalogProcessingProfile(t, false)
	first = storetest.MustFile(t, s, s.RootID(), "first.pdf", storetest.CatalogSourceHash, 20, "application/pdf")
	storetest.CollectionCoveragePublish(t, s, first, profile, "complete")
	return s, profile, first
}

func pinFile(t *testing.T, s *store.Store, name string) corestore.Node {
	t.Helper()
	return storetest.MustFile(t, s, s.RootID(), name, storetest.CatalogSourceHash, 20, "application/pdf")
}

func renditionCoverageRequest(t *testing.T, profile processingstore.ProcessingProfileRecord) querystore.SnapshotRequest {
	t.Helper()
	return querystore.SnapshotRequest{
		Query:    storetest.SnapshotTestQuery(t, `{}`),
		Coverage: photostore.CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint},
	}
}

func snapshotRenditionBinding(node corestore.Node, profile processingstore.ProcessingProfileRecord, page querystore.SnapshotPage) processingstore.RenditionTextBinding {
	var row querystore.SnapshotRow
	for _, candidate := range page.Rows {
		if candidate.NodeID == node.ID {
			row = candidate
			break
		}
	}
	return processingstore.RenditionTextBinding{
		NodeID: node.ID, NodeRevision: node.Revision, ContentVersionID: node.CurrentVersionID,
		SourceSHA256: node.BlobHash, SourceSize: node.Size,
		ProfileFingerprint: profile.Fingerprint, GenerationID: page.Generation.GenerationID,
		AttachmentID: row.CoverageAttachmentID, BuildID: row.CoverageBuildID,
	}
}

func checkQuerySnapshotLexicalGenerationPinning(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()

	s := open(t)
	storetest.SeedRenditionCatalogVersions(t, s)
	profile := storetest.CatalogProcessingProfile(t, false)
	first := storetest.MustFile(t, s, s.RootID(), "first.pdf", storetest.CatalogSourceHash, 20, "application/pdf")
	second := storetest.MustFile(t, s, s.RootID(), "second.pdf", storetest.CatalogSourceHash, 20, "application/pdf")
	third := storetest.MustFile(t, s, s.RootID(), "third.pdf", storetest.CatalogSourceHash, 20, "application/pdf")
	storetest.CollectionCoveragePublish(t, s, first, profile, "complete")

	// Snapshot creation and pin confirmation must stay silent on photo events.
	events := storetest.WatchPhotoChanges(t, s)
	service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{})
	t.Cleanup(func() { require.NoError(t, service.Close()) })

	page, err := service.Create(t.Context(), "owner-a", renditionCoverageRequest(t, profile))
	require.NoError(t, err)
	require.Equal(t, "rendition", page.Generation.Kind)
	require.NotEmpty(t, page.Generation.GenerationID)
	require.Empty(t, events, "snapshot creation must not signal photo changes")

	retained, err := s.ConfirmLexicalGenerationRetained(t.Context(), page.Generation.GenerationID)
	require.NoError(t, err)
	require.True(t, retained)
	require.Empty(t, events, "lexical pin confirmation must not signal photo changes")

	// A newer publication cannot collect the generation pinned by the active snapshot.
	storetest.CollectionCoveragePublish(t, s, second, profile, "complete")
	_, err = s.ResolveRenditionText(t.Context(), snapshotRenditionBinding(first, profile, page))
	require.NoError(t, err)

	// Revoking the snapshot releases its pin so a pre-pin collector on the next build
	// triggers confirmation and retries cleanly onto the newest generation.
	service.Revoke("owner-a")
	assert.Empty(t, s.LeasedLexicalGenerationRoots())

	var publishOnce sync.Once
	s.BeforeLexicalPinHook = func() {
		publishOnce.Do(func() {
			storetest.CollectionCoveragePublish(t, s, third, profile, "complete")
		})
	}
	retriedPage, err := service.Create(t.Context(), "owner-b", renditionCoverageRequest(t, profile))
	s.BeforeLexicalPinHook = nil
	require.NoError(t, err)
	head, err := s.ActiveLexicalGeneration(t.Context())
	require.NoError(t, err)
	assert.Equal(t, head.ID, retriedPage.Generation.GenerationID)
	assert.Equal(t, []querystore.LexicalGenerationRoot{{GenerationID: head.ID, ReaderCount: 1}}, s.LeasedLexicalGenerationRoots())
	_, err = s.ResolveRenditionText(t.Context(), snapshotRenditionBinding(third, profile, retriedPage))
	require.NoError(t, err)
	_, err = s.ResolveRenditionText(t.Context(), snapshotRenditionBinding(first, profile, page))
	require.ErrorIs(t, err, processingstore.ErrRenditionTextStale)
}
