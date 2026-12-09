package store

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
)

func TestQuerySnapshotCachePagesAreOpaqueOwnedAndCallerIsolated(t *testing.T) {
	t.Parallel()
	for _, driverCase := range walkTestDrivers() {
		t.Run(driverCase.name, func(t *testing.T) {
			s := newTestStoreWithDriver(t, driverCase.driver)
			for i := range 51 {
				name := strings.Repeat("0", 2-len(string(rune('0'+i/10)))) + string(rune('0'+i/10)) + string(rune('0'+i%10)) + ".txt"
				_, err := s.CreateFile(t.Context(), s.RootID(), name, fakeHash("cache-"+name), int64(i+1), "text/plain")
				require.NoError(t, err)
			}

			now := time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC)
			service := newQuerySnapshotService(s, querySnapshotServiceOptions{
				Now:     func() time.Time { return now },
				Rand:    bytes.NewReader(bytes.Repeat([]byte{0x11}, snapshotIDBytes)),
				HMACKey: bytes.Repeat([]byte{0x22}, 32),
			})
			t.Cleanup(func() { require.NoError(t, service.Close()) })

			first, err := service.Create(t.Context(), "owner-a", SnapshotRequest{
				Query: snapshotTestQuery(t, `{}`), PageSize: 50, Facets: []string{"size"},
			})
			require.NoError(t, err)
			assert.True(t, first.Snapshot)
			assert.Regexp(t, `^[0-9a-f]{32}$`, first.SnapshotID)
			assert.Equal(t, int64(51), first.Total)
			require.Len(t, first.Rows, 50)
			assert.Empty(t, first.PrevCursor)
			require.NotEmpty(t, first.NextCursor)
			assert.Equal(t, now.Add(querySnapshotIdleTTL), first.ExpiresAt)

			next, err := service.Page(t.Context(), "owner-a", first.SnapshotID, first.NextCursor)
			require.NoError(t, err)
			require.Len(t, next.Rows, 1)
			require.NotEmpty(t, next.PrevCursor)
			assert.Empty(t, next.NextCursor)

			first.Rows[0].Name = "mutated"
			first.Query.Text = "mutated"
			first.Facets[0].Dimension = "mutated"
			next.Rows[0].Tags = append(next.Rows[0].Tags, SnapshotTag{ID: "mutated"})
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
			require.ErrorIs(t, err, ErrSnapshotMemberHash)

			_, err = service.Page(t.Context(), "owner-b", first.SnapshotID, first.NextCursor)
			require.ErrorIs(t, err, ErrSnapshotGone)
			tampered := first.NextCursor[:len(first.NextCursor)-1] + "A"
			_, err = service.Page(t.Context(), "owner-a", first.SnapshotID, tampered)
			require.ErrorIs(t, err, ErrSnapshotCursor)
		})
	}
}

func TestQuerySnapshotCacheReservationsEvictionAndExpiry(t *testing.T) {
	t.Parallel()
	t.Run("capacity pressure expires handles before evicting live rows", func(t *testing.T) {
		s := newTestStore(t)
		_, err := s.CreateFile(t.Context(), s.RootID(), "a.txt", fakeHash("pressure-expiry"), 1, "text/plain")
		require.NoError(t, err)
		now := time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC)
		advanceDuringBuild := false
		service := newQuerySnapshotService(s, querySnapshotServiceOptions{
			Now:    func() time.Time { return now },
			Limits: snapshotCacheLimits{MaxRows: 2, IdleTTL: time.Hour},
			ChargeHook: func(context.Context, string, int64, int64) error {
				if advanceDuringBuild {
					now = now.Add(2 * time.Minute)
					advanceDuringBuild = false
				}
				return nil
			},
		})
		t.Cleanup(func() { require.NoError(t, service.Close()) })
		request := SnapshotRequest{Query: snapshotTestQuery(t, `{}`)}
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
		s := newTestStore(t)
		_, err := s.CreateFile(t.Context(), s.RootID(), "a.txt", fakeHash("batch-reservation"), 1, "text/plain")
		require.NoError(t, err)
		service := newQuerySnapshotService(s, querySnapshotServiceOptions{
			Limits: snapshotCacheLimits{MaxRows: 2},
		})
		t.Cleanup(func() { require.NoError(t, service.Close()) })
		request := SnapshotRequest{Query: snapshotTestQuery(t, `{}`)}
		first, err := service.Create(t.Context(), "owner", request)
		require.NoError(t, err)
		_, err = service.Create(t.Context(), "owner", request)
		require.NoError(t, err)
		_, err = service.CopyMembers(t.Context(), "owner", first.SnapshotID, first.MemberHash)
		require.NoError(t, err, "unused reservations must not evict an existing snapshot")
		stats := service.stats()
		assert.Equal(t, int64(2), stats.CachedRows)
		assert.Zero(t, stats.ReservedRows)
		assert.Zero(t, stats.ReservedBytes)
		assert.Less(t, stats.CachedBytes, int64(256<<10))
	})

	t.Run("incremental row admission releases failed build", func(t *testing.T) {
		s := newTestStore(t)
		for _, name := range []string{"a.txt", "b.txt"} {
			_, err := s.CreateFile(t.Context(), s.RootID(), name, fakeHash("admit-"+name), 1, "text/plain")
			require.NoError(t, err)
		}
		service := newQuerySnapshotService(s, querySnapshotServiceOptions{
			Limits: snapshotCacheLimits{MaxRows: 1}, HMACKey: bytes.Repeat([]byte{1}, 32),
		})
		t.Cleanup(func() { require.NoError(t, service.Close()) })
		_, err := service.Create(t.Context(), "owner", SnapshotRequest{Query: snapshotTestQuery(t, `{}`)})
		require.ErrorIs(t, err, ErrSnapshotAdmission)
		assert.Equal(t, snapshotCacheStats{}, service.stats())
	})

	t.Run("complete least recently used handle is evicted", func(t *testing.T) {
		s := newTestStore(t)
		_, err := s.CreateFile(t.Context(), s.RootID(), "a.txt", fakeHash("lru"), 1, "text/plain")
		require.NoError(t, err)
		ids := append(bytes.Repeat([]byte{1}, snapshotIDBytes), bytes.Repeat([]byte{2}, snapshotIDBytes)...)
		service := newQuerySnapshotService(s, querySnapshotServiceOptions{
			Limits: snapshotCacheLimits{MaxHandles: 1}, Rand: bytes.NewReader(ids), HMACKey: bytes.Repeat([]byte{3}, 32),
		})
		t.Cleanup(func() { require.NoError(t, service.Close()) })
		first, err := service.Create(t.Context(), "owner-a", SnapshotRequest{Query: snapshotTestQuery(t, `{}`)})
		require.NoError(t, err)
		second, err := service.Create(t.Context(), "owner-b", SnapshotRequest{Query: snapshotTestQuery(t, `{}`)})
		require.NoError(t, err)
		_, err = service.CopyMembers(t.Context(), "owner-a", first.SnapshotID, first.MemberHash)
		require.ErrorIs(t, err, ErrSnapshotGone)
		_, err = service.CopyMembers(t.Context(), "owner-b", second.SnapshotID, second.MemberHash)
		require.NoError(t, err)
	})

	t.Run("idle and absolute deadlines are checked without sleeping", func(t *testing.T) {
		s := newTestStore(t)
		_, err := s.CreateFile(t.Context(), s.RootID(), "a.txt", fakeHash("ttl"), 1, "text/plain")
		require.NoError(t, err)
		now := time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC)
		service := newQuerySnapshotService(s, querySnapshotServiceOptions{
			Now: func() time.Time { return now }, HMACKey: bytes.Repeat([]byte{4}, 32),
		})
		t.Cleanup(func() { require.NoError(t, service.Close()) })
		page, err := service.Create(t.Context(), "owner", SnapshotRequest{Query: snapshotTestQuery(t, `{}`)})
		require.NoError(t, err)
		now = now.Add(querySnapshotIdleTTL + time.Nanosecond)
		_, err = service.CopyMembers(t.Context(), "owner", page.SnapshotID, page.MemberHash)
		require.ErrorIs(t, err, ErrSnapshotGone)
		assert.Equal(t, int64(0), service.stats().CachedRows)

		now = time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC)
		absolute, err := service.Create(t.Context(), "owner", SnapshotRequest{Query: snapshotTestQuery(t, `{}`)})
		require.NoError(t, err)
		for range 2 {
			now = now.Add(10 * time.Minute)
			_, err = service.CopyMembers(t.Context(), "owner", absolute.SnapshotID, absolute.MemberHash)
			require.NoError(t, err)
		}
		now = now.Add(10*time.Minute + time.Nanosecond)
		_, err = service.CopyMembers(t.Context(), "owner", absolute.SnapshotID, absolute.MemberHash)
		require.ErrorIs(t, err, ErrSnapshotGone)
	})
}

func TestQuerySnapshotCacheReplacementPreservesAcceptedHandle(t *testing.T) {
	t.Parallel()
	for _, budget := range []string{"owner", "rows"} {
		t.Run(budget, func(t *testing.T) {
			s := newTestStore(t)
			browsePhotoNode(t, s, "accepted.jpg", browseHash("accepted"), "image/jpeg")
			definition, err := s.CreateSavedQuery(t.Context(), "Photos", "", SavedQueryKindQuery, []byte(`{}`))
			require.NoError(t, err)
			options := querySnapshotServiceOptions{Limits: snapshotCacheLimits{MaxOwnerHandles: 2}}
			if budget == "rows" {
				options.Limits.MaxRows = 1
			}
			service := newQuerySnapshotService(s, options)
			t.Cleanup(func() { require.NoError(t, service.Close()) })
			request := SnapshotRequest{Photos: true}
			_, accepted, err := service.RunSaved(t.Context(), "owner", definition.ID, definition.Revision, request, nil)
			require.NoError(t, err)
			if budget == "owner" {
				_, _, err = service.RunSaved(t.Context(), "owner", definition.ID, definition.Revision, request, nil)
				require.NoError(t, err)
			}
			request.ReplacesSnapshotID = accepted.SnapshotID
			if budget == "rows" {
				_, _, err = service.RunSaved(t.Context(), "owner", definition.ID, definition.Revision, request, nil)
				require.ErrorIs(t, err, ErrSnapshotAdmission, "row budget rejects replacement")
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
	s := newTestStore(t)
	_, err := s.CreateFile(t.Context(), s.RootID(), "a.txt", fakeHash("cancel"), 1, "text/plain")
	require.NoError(t, err)

	entered := make(chan string, 2)
	release := make(chan struct{})
	releaseBuilder := sync.OnceFunc(func() { close(release) })
	canceled := make(chan struct{})
	service := newQuerySnapshotService(s, querySnapshotServiceOptions{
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
	value := snapshotTestQuery(t, `{}`)

	result := make(chan error, 1)
	go func() {
		_, createErr := service.Create(context.Background(), "owner-a", SnapshotRequest{Query: value})
		result <- createErr
	}()
	require.Equal(t, "owner-a", <-entered)
	assert.Positive(t, service.stats().ReservedBytes)
	service.Revoke("owner-a")
	require.ErrorIs(t, <-result, context.Canceled)
	assert.Equal(t, int64(0), service.stats().ReservedBytes)

	go func() {
		_, createErr := service.Create(context.Background(), "owner-b", SnapshotRequest{Query: value})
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
	assert.Equal(t, snapshotCacheStats{}, service.stats())
}

func TestQuerySnapshotCacheRejectsBusyAndCanceledAdmission(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	_, err := s.CreateFile(t.Context(), s.RootID(), "a.txt", fakeHash("busy"), 1, "text/plain")
	require.NoError(t, err)
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	service := newQuerySnapshotService(s, querySnapshotServiceOptions{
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
	value := snapshotTestQuery(t, `{}`)
	var wg sync.WaitGroup
	for i := range querySnapshotMaxBuilders {
		wg.Add(1)
		go func(owner string) {
			defer wg.Done()
			_, createErr := service.Create(context.Background(), owner, SnapshotRequest{Query: value})
			assert.NoError(t, createErr)
		}(string(rune('a' + i)))
	}
	for range querySnapshotMaxBuilders {
		<-entered
	}
	_, err = service.Create(t.Context(), "third", SnapshotRequest{Query: snapshotTestQuery(t, `{}`)})
	require.ErrorIs(t, err, ErrSnapshotBusy)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = service.Create(canceled, "canceled", SnapshotRequest{Query: snapshotTestQuery(t, `{}`)})
	require.ErrorIs(t, err, context.Canceled)
	close(release)
	wg.Wait()
}

func TestQuerySnapshotCachePreparationPanicReleasesReservation(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	_, err := s.CreateFile(t.Context(), s.RootID(), "a.txt", fakeHash("snapshot-panic"), 1, "text/plain")
	require.NoError(t, err)
	service := newQuerySnapshotService(s, querySnapshotServiceOptions{
		HMACKey: bytes.Repeat([]byte{0x77}, 32),
		ChargeHook: func(context.Context, string, int64, int64) error {
			panic("synthetic snapshot preparation panic")
		},
	})
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_, _ = service.Create(t.Context(), "owner", SnapshotRequest{Query: snapshotTestQuery(t, `{}`)})
	}()
	assert.Equal(t, "synthetic snapshot preparation panic", recovered)
	stats := service.stats()
	assert.Equal(t, snapshotCacheStats{}, stats)
	if stats == (snapshotCacheStats{}) {
		require.NoError(t, service.Close())
	}
}

func TestQuerySnapshotCursorRejectsValidlySignedWrongBounds(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	_, err := s.CreateFile(t.Context(), s.RootID(), "a.txt", fakeHash("cursor"), 1, "text/plain")
	require.NoError(t, err)
	service := newQuerySnapshotService(s, querySnapshotServiceOptions{HMACKey: bytes.Repeat([]byte{7}, 32)})
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	page, err := service.Create(t.Context(), "owner", SnapshotRequest{Query: snapshotTestQuery(t, `{}`)})
	require.NoError(t, err)
	cursor, err := service.encodeCursor("owner", snapshotCursorPayload{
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
	var payload snapshotCursorPayload
	require.NoError(t, json.Unmarshal(rawPayload, &payload))
	assert.Equal(t, page.SnapshotID, payload.SnapshotID)
	_, err = service.Page(t.Context(), "owner", page.SnapshotID, cursor)
	require.ErrorIs(t, err, ErrSnapshotCursor)
	_, err = service.Page(t.Context(), "owner", page.SnapshotID, strings.Repeat("x", maxSnapshotCursorBytes+1))
	require.ErrorIs(t, err, ErrSnapshotCursor)
}

func TestQuerySnapshotCacheEmptyPopulationHasOneCursorlessPage(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	service := NewQuerySnapshotService(s)
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	page, err := service.Create(t.Context(), "owner", SnapshotRequest{Query: snapshotTestQuery(t, `{}`)})
	require.NoError(t, err)
	assert.True(t, page.Snapshot)
	assert.Zero(t, page.Total)
	assert.Empty(t, page.Rows)
	assert.Empty(t, page.PrevCursor)
	assert.Empty(t, page.NextCursor)
}

func TestQuerySnapshotCacheConcurrentPageAndRevoke(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	for i := range 51 {
		name := string(rune('a'+i%26)) + string(rune('a'+i/26)) + ".txt"
		_, err := s.CreateFile(t.Context(), s.RootID(), name, fakeHash("race-"+name), 1, "text/plain")
		require.NoError(t, err)
	}
	service := NewQuerySnapshotService(s)
	page, err := service.Create(t.Context(), "owner", SnapshotRequest{Query: snapshotTestQuery(t, `{}`), PageSize: 50})
	require.NoError(t, err)
	require.NotEmpty(t, page.NextCursor)
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			_, pageErr := service.Page(context.Background(), "owner", page.SnapshotID, page.NextCursor)
			if pageErr != nil {
				assert.ErrorIs(t, pageErr, ErrSnapshotGone)
			}
		})
	}
	service.Revoke("owner")
	wg.Wait()
	require.NoError(t, service.Close())
}

func TestQuerySnapshotCacheRejectsNilStoreAtOperationTime(t *testing.T) {
	t.Parallel()
	service := NewQuerySnapshotService(nil)
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	_, err := service.Create(t.Context(), "owner", SnapshotRequest{Query: snapshotTestQuery(t, `{}`)})
	require.Error(t, err)
}

func TestCaptureDayCountsPreservePageableSnapshots(t *testing.T) {
	t.Parallel()
	for _, driverCase := range walkTestDrivers() {
		t.Run(driverCase.name, func(t *testing.T) {
			s := newTestStoreWithDriver(t, driverCase.driver)
			for i := range 51 {
				_, err := s.CreateFile(t.Context(), s.RootID(), fmt.Sprintf("doc-%02d.txt", i), fakeHash(fmt.Sprintf("counts-doc-%d", i)), 1, "text/plain")
				require.NoError(t, err)
			}
			photo, err := s.CreateFile(t.Context(), s.RootID(), "photo.jpg", fakeHash("counts-photo"), 1, "image/jpeg")
			require.NoError(t, err)
			service := newQuerySnapshotService(s, querySnapshotServiceOptions{Limits: snapshotCacheLimits{MaxHandles: 1}})
			t.Cleanup(func() { require.NoError(t, service.Close()) })
			first, err := service.Create(t.Context(), "owner", SnapshotRequest{Query: snapshotTestQuery(t, `{}`), PageSize: 50})
			require.NoError(t, err)
			baseline := service.stats()
			tag, err := s.CreateTag(t.Context(), strings.Repeat("x", 65<<10))
			require.NoError(t, err)
			_, err = s.AssignTag(t.Context(), tag.ID, photo.ID, photo.Revision)
			require.NoError(t, err)
			request := SnapshotRequest{Query: snapshotTestQuery(t, `{}`), FacetsOnly: true, Facets: []string{"capture_day"}}
			for range 10 {
				counts, err := service.CreateFacets(t.Context(), "owner", request)
				require.NoError(t, err)
				require.Equal(t, int64(1), *counts.Facets[0].Total)
				assert.Empty(t, counts.Rows)
				assert.Equal(t, baseline, service.stats())
			}
			original := service.limits
			service.limits.MaxRows = baseline.CachedRows
			_, err = service.CreateFacets(t.Context(), "owner", request)
			require.NoError(t, err)
			assert.Equal(t, baseline, service.stats())
			service.limits = original
			page, err := service.Page(t.Context(), "owner", first.SnapshotID, first.NextCursor)
			require.NoError(t, err)
			require.Len(t, page.Rows, 2)
		})
	}
}

func TestCaptureDayCountsEvictIdleSnapshotsWhenBytesAreFull(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	_, err := s.CreateFile(t.Context(), s.RootID(), "photo.jpg", fakeHash("counts-evict"), 1, "image/jpeg")
	require.NoError(t, err)
	service := newQuerySnapshotService(s, querySnapshotServiceOptions{})
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	idle, err := service.Create(t.Context(), "documents", SnapshotRequest{Query: snapshotTestQuery(t, `{}`)})
	require.NoError(t, err)
	service.limits.MaxBytes = service.stats().CachedBytes
	request := SnapshotRequest{Query: snapshotTestQuery(t, `{}`), FacetsOnly: true, Facets: []string{"capture_day"}}
	counts, err := service.CreateFacets(t.Context(), "photos", request)
	require.NoError(t, err)
	require.Equal(t, int64(1), *counts.Facets[0].Total)
	_, err = service.Page(t.Context(), "documents", idle.SnapshotID, "")
	require.ErrorIs(t, err, ErrSnapshotGone)
	assert.Equal(t, snapshotCacheStats{}, service.stats())
}

func TestCaptureDayCountsUseSeparateBuilderSlots(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	_, err := s.CreateFile(t.Context(), s.RootID(), "photo.jpg", fakeHash("counts-slots"), 1, "image/jpeg")
	require.NoError(t, err)
	entered := make(chan struct{})
	release := make(chan struct{})
	var block sync.Once
	service := newQuerySnapshotService(s, querySnapshotServiceOptions{
		Limits: snapshotCacheLimits{MaxBuilders: 1},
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
	request := SnapshotRequest{Query: snapshotTestQuery(t, `{}`), FacetsOnly: true, Facets: []string{"capture_day"}}
	done := make(chan error, 1)
	go func() { _, err := service.CreateFacets(t.Context(), "photos", request); done <- err }()
	<-entered
	_, err = service.Create(t.Context(), "documents", SnapshotRequest{Query: snapshotTestQuery(t, `{}`)})
	require.NoError(t, err)
	_, err = service.CreateFacets(t.Context(), "documents", request)
	require.ErrorIs(t, err, ErrSnapshotBusy)
	unblock()
	require.NoError(t, <-done)
}

func TestCaptureDayCountsCancellationKeepsReservationsUntilStopped(t *testing.T) {
	t.Parallel()
	for _, revoke := range []bool{false, true} {
		t.Run(strconv.FormatBool(revoke), func(t *testing.T) {
			s := newTestStore(t)
			_, err := s.CreateFile(t.Context(), s.RootID(), "photo.jpg", fakeHash("counts-cancel"), 1, "image/jpeg")
			require.NoError(t, err)
			entered := make(chan struct{})
			release := make(chan struct{})
			service := newQuerySnapshotService(s, querySnapshotServiceOptions{Limits: snapshotCacheLimits{MaxBuilders: 1}, ChargeHook: func(ctx context.Context, _ string, _, bytes int64) error {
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
			request := SnapshotRequest{Query: snapshotTestQuery(t, `{}`), FacetsOnly: true, Facets: []string{"capture_day"}}
			done := make(chan error, 1)
			go func() { _, err := service.CreateFacets(ctx, "owner", request); done <- err }()
			<-entered
			_, err = service.CreateFacets(t.Context(), "other", request)
			require.ErrorIs(t, err, ErrSnapshotBusy)
			if revoke {
				service.Revoke("owner")
			} else {
				cancel()
			}
			assert.Equal(t, int64(1), service.stats().ActiveBuilders)
			assert.Zero(t, service.stats().ReservedHandles)
			assert.Zero(t, service.stats().ReservedRows)
			assert.Positive(t, service.stats().ReservedBytes)
			close(release)
			require.ErrorIs(t, <-done, context.Canceled)
			assert.Equal(t, snapshotCacheStats{}, service.stats())
		})
	}
}

func TestQuerySnapshotCachePinsLexicalGenerationUntilSnapshotRemoved(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T, opts querySnapshotServiceOptions) (*Store, *QuerySnapshotService, ProcessingProfileRecord, Node, Node, Node, SnapshotPage) {
		t.Helper()
		s := newTestStore(t)
		seedRenditionCatalogVersions(t, s)
		profile := catalogProcessingProfile(t, false)
		first, err := s.CreateFile(t.Context(), s.RootID(), "first.pdf", catalogSourceHash, 20, "application/pdf")
		require.NoError(t, err)
		second, err := s.CreateFile(t.Context(), s.RootID(), "second.pdf", catalogSourceHash, 20, "application/pdf")
		require.NoError(t, err)
		third, err := s.CreateFile(t.Context(), s.RootID(), "third.pdf", catalogSourceHash, 20, "application/pdf")
		require.NoError(t, err)
		collectionCoveragePublish(t, s, first, profile, "complete")

		service := newQuerySnapshotService(s, opts)
		t.Cleanup(func() { require.NoError(t, service.Close()) })
		page, err := service.Create(t.Context(), "owner-a", SnapshotRequest{
			Query:    snapshotTestQuery(t, `{}`),
			Coverage: CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint},
		})
		require.NoError(t, err)
		require.Equal(t, "rendition", page.Generation.Kind)
		require.NotEmpty(t, page.Generation.GenerationID)
		return s, service, profile, first, second, third, page
	}

	bindingFor := func(node Node, profile ProcessingProfileRecord, page SnapshotPage) RenditionTextBinding {
		var row SnapshotRow
		for _, candidate := range page.Rows {
			if candidate.NodeID == node.ID {
				row = candidate
				break
			}
		}
		return RenditionTextBinding{
			NodeID: node.ID, NodeRevision: node.Revision, ContentVersionID: node.CurrentVersionID,
			SourceSHA256: node.BlobHash, SourceSize: node.Size,
			ProfileFingerprint: profile.Fingerprint, GenerationID: page.Generation.GenerationID,
			AttachmentID: row.CoverageAttachmentID, BuildID: row.CoverageBuildID,
		}
	}

	t.Run("revoke releases pin so next publication collects superseded generation", func(t *testing.T) {
		t.Parallel()
		s, service, profile, first, second, third, page := setup(t, querySnapshotServiceOptions{})
		gen1 := page.Generation.GenerationID
		assert.Equal(t, []LexicalGenerationRoot{{GenerationID: gen1, ReaderCount: 1}}, s.LeasedLexicalGenerationRoots())

		// Publishing a second rendition advances the lexical head; the active snapshot pins gen1.
		collectionCoveragePublish(t, s, second, profile, "complete")
		_, err := s.ResolveRenditionText(t.Context(), bindingFor(first, profile, page))
		require.NoError(t, err)
		plan, err := s.DerivativeGCPlan(t.Context())
		require.NoError(t, err)
		assert.NotContains(t, plan.LexicalGenerations, gen1)

		service.Revoke("owner-a")
		assert.Empty(t, s.LeasedLexicalGenerationRoots())

		// A subsequent head flip collects the now-unpinned superseded generation.
		collectionCoveragePublish(t, s, third, profile, "complete")
		_, err = s.ResolveRenditionText(t.Context(), bindingFor(first, profile, page))
		require.ErrorIs(t, err, ErrRenditionTextStale)
	})

	t.Run("LRU eviction releases old pin", func(t *testing.T) {
		t.Parallel()
		s, service, profile, first, second, third, page := setup(t, querySnapshotServiceOptions{
			Limits: snapshotCacheLimits{MaxOwnerHandles: 1},
		})
		gen1 := page.Generation.GenerationID
		collectionCoveragePublish(t, s, second, profile, "complete")

		secondPage, err := service.Create(t.Context(), "owner-a", SnapshotRequest{
			Query:    snapshotTestQuery(t, `{}`),
			Coverage: CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint},
		})
		require.NoError(t, err)
		require.NotEqual(t, gen1, secondPage.Generation.GenerationID)
		assert.Equal(t, []LexicalGenerationRoot{{GenerationID: secondPage.Generation.GenerationID, ReaderCount: 1}}, s.LeasedLexicalGenerationRoots())

		collectionCoveragePublish(t, s, third, profile, "complete")
		_, err = s.ResolveRenditionText(t.Context(), bindingFor(first, profile, page))
		require.ErrorIs(t, err, ErrRenditionTextStale)
		_, err = s.ResolveRenditionText(t.Context(), bindingFor(second, profile, secondPage))
		require.NoError(t, err)
	})

	t.Run("expiry releases pin", func(t *testing.T) {
		t.Parallel()
		now := time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC)
		s, service, profile, first, second, third, page := setup(t, querySnapshotServiceOptions{
			Now: func() time.Time { return now },
		})
		collectionCoveragePublish(t, s, second, profile, "complete")
		_, err := s.ResolveRenditionText(t.Context(), bindingFor(first, profile, page))
		require.NoError(t, err)

		now = now.Add(querySnapshotIdleTTL + time.Second)
		_, err = service.CopyMembers(t.Context(), "owner-a", page.SnapshotID, page.MemberHash)
		require.ErrorIs(t, err, ErrSnapshotGone)
		assert.Empty(t, s.LeasedLexicalGenerationRoots())

		collectionCoveragePublish(t, s, third, profile, "complete")
		_, err = s.ResolveRenditionText(t.Context(), bindingFor(first, profile, page))
		require.ErrorIs(t, err, ErrRenditionTextStale)
	})

	t.Run("close releases pin", func(t *testing.T) {
		t.Parallel()
		s, service, profile, first, second, third, page := setup(t, querySnapshotServiceOptions{})
		collectionCoveragePublish(t, s, second, profile, "complete")
		require.NoError(t, service.Close())
		assert.Empty(t, s.LeasedLexicalGenerationRoots())

		collectionCoveragePublish(t, s, third, profile, "complete")
		_, err := s.ResolveRenditionText(t.Context(), bindingFor(first, profile, page))
		require.ErrorIs(t, err, ErrRenditionTextStale)
	})

	t.Run("publication after pin during snapshot build preserves pinned generation", func(t *testing.T) {
		t.Parallel()
		s := newTestStore(t)
		seedRenditionCatalogVersions(t, s)
		profile := catalogProcessingProfile(t, false)
		first, err := s.CreateFile(t.Context(), s.RootID(), "first.pdf", catalogSourceHash, 20, "application/pdf")
		require.NoError(t, err)
		second, err := s.CreateFile(t.Context(), s.RootID(), "second.pdf", catalogSourceHash, 20, "application/pdf")
		require.NoError(t, err)
		collectionCoveragePublish(t, s, first, profile, "complete")

		var publishOnce sync.Once
		service := newQuerySnapshotService(s, querySnapshotServiceOptions{
			ChargeHook: func(_ context.Context, _ string, rows, _ int64) error {
				if rows > 0 {
					publishOnce.Do(func() {
						collectionCoveragePublish(t, s, second, profile, "complete")
					})
				}
				return nil
			},
		})
		t.Cleanup(func() { require.NoError(t, service.Close()) })

		page, err := service.Create(t.Context(), "owner-a", SnapshotRequest{
			Query:    snapshotTestQuery(t, `{}`),
			Coverage: CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint},
		})
		require.NoError(t, err)
		head, err := s.ActiveLexicalGeneration(t.Context())
		require.NoError(t, err)
		require.NotEqual(t, head.ID, page.Generation.GenerationID, "second publication advanced head while snapshot built")
		_, err = s.ResolveRenditionText(t.Context(), bindingFor(first, profile, page))
		require.NoError(t, err)
	})

	t.Run("pre-pin collection triggers confirmation and retries onto newer generation", func(t *testing.T) {
		t.Parallel()
		s := newTestStore(t)
		seedRenditionCatalogVersions(t, s)
		profile := catalogProcessingProfile(t, false)
		first, err := s.CreateFile(t.Context(), s.RootID(), "first.pdf", catalogSourceHash, 20, "application/pdf")
		require.NoError(t, err)
		second, err := s.CreateFile(t.Context(), s.RootID(), "second.pdf", catalogSourceHash, 20, "application/pdf")
		require.NoError(t, err)
		collectionCoveragePublish(t, s, first, profile, "complete")
		gen1, err := s.ActiveLexicalGeneration(t.Context())
		require.NoError(t, err)

		var publishOnce sync.Once
		s.beforeLexicalPinHook = func() {
			publishOnce.Do(func() {
				collectionCoveragePublish(t, s, second, profile, "complete")
			})
		}
		var maxReservedRows int64
		var service *QuerySnapshotService
		service = newQuerySnapshotService(s, querySnapshotServiceOptions{
			Limits: snapshotCacheLimits{MaxRows: 4},
			ChargeHook: func(context.Context, string, int64, int64) error {
				if reserved := service.stats().ReservedRows; reserved > maxReservedRows {
					maxReservedRows = reserved
				}
				return nil
			},
		})
		t.Cleanup(func() { require.NoError(t, service.Close()) })

		page, err := service.Create(t.Context(), "owner-a", SnapshotRequest{
			Query:    snapshotTestQuery(t, `{}`),
			Coverage: CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint},
		})
		require.NoError(t, err)
		gen2, err := s.ActiveLexicalGeneration(t.Context())
		require.NoError(t, err)
		require.NotEqual(t, gen1.ID, gen2.ID)
		assert.Equal(t, gen2.ID, page.Generation.GenerationID)
		assert.Equal(t, []LexicalGenerationRoot{{GenerationID: gen2.ID, ReaderCount: 1}}, s.LeasedLexicalGenerationRoots())
		_, err = s.ResolveRenditionText(t.Context(), bindingFor(second, profile, page))
		require.NoError(t, err)

		assert.Equal(t, int64(len(page.Rows)), maxReservedRows, "retry must reuse existing build reservations without double-charging")
		stats := service.stats()
		assert.Zero(t, stats.ActiveBuilders)
		assert.Zero(t, stats.ReservedHandles)
		assert.Zero(t, stats.ReservedRows)
		assert.Zero(t, stats.ReservedBytes)
		assert.Equal(t, int64(1), stats.CachedHandles)
		assert.Equal(t, int64(len(page.Rows)), stats.CachedRows)
	})

	t.Run("cancellation during pin retry releases lease and reservations", func(t *testing.T) {
		t.Parallel()
		s := newTestStore(t)
		seedRenditionCatalogVersions(t, s)
		profile := catalogProcessingProfile(t, false)
		first, err := s.CreateFile(t.Context(), s.RootID(), "first.pdf", catalogSourceHash, 20, "application/pdf")
		require.NoError(t, err)
		second, err := s.CreateFile(t.Context(), s.RootID(), "second.pdf", catalogSourceHash, 20, "application/pdf")
		require.NoError(t, err)
		collectionCoveragePublish(t, s, first, profile, "complete")

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		attempts := 0
		s.beforeLexicalPinHook = func() {
			attempts++
			if attempts == 1 {
				collectionCoveragePublish(t, s, second, profile, "complete")
				return
			}
			cancel()
		}
		service := newQuerySnapshotService(s, querySnapshotServiceOptions{})
		t.Cleanup(func() { require.NoError(t, service.Close()) })

		_, err = service.Create(ctx, "owner-a", SnapshotRequest{
			Query:    snapshotTestQuery(t, `{}`),
			Coverage: CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint},
		})
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 2, attempts)
		assert.Empty(t, s.LeasedLexicalGenerationRoots())
		assert.Equal(t, snapshotCacheStats{}, service.stats())
	})

	t.Run("exhausting pin retries returns ErrSnapshotBusy without leaking leases", func(t *testing.T) {
		t.Parallel()
		s := newTestStore(t)
		seedRenditionCatalogVersions(t, s)
		profile := catalogProcessingProfile(t, false)
		nodes := make([]Node, 5)
		for i := range nodes {
			node, err := s.CreateFile(t.Context(), s.RootID(), fmt.Sprintf("file-%d.pdf", i), catalogSourceHash, 20, "application/pdf")
			require.NoError(t, err)
			nodes[i] = node
		}
		collectionCoveragePublish(t, s, nodes[0], profile, "complete")

		nextIdx := 1
		s.beforeLexicalPinHook = func() {
			if nextIdx < len(nodes) {
				collectionCoveragePublish(t, s, nodes[nextIdx], profile, "complete")
				nextIdx++
			}
		}
		service := newQuerySnapshotService(s, querySnapshotServiceOptions{})
		t.Cleanup(func() { require.NoError(t, service.Close()) })

		_, err := service.Create(t.Context(), "owner-a", SnapshotRequest{
			Query:    snapshotTestQuery(t, `{}`),
			Coverage: CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint},
		})
		require.ErrorIs(t, err, ErrSnapshotBusy)
		assert.Empty(t, s.LeasedLexicalGenerationRoots())
		assert.Equal(t, snapshotCacheStats{}, service.stats())
	})

	t.Run("facets-only, aborted, and post-commit revoked saved query runs do not leak lexical leases", func(t *testing.T) {
		t.Parallel()
		s := newTestStore(t)
		seedRenditionCatalogVersions(t, s)
		profile := catalogProcessingProfile(t, false)
		first, err := s.CreateFile(t.Context(), s.RootID(), "first.pdf", catalogSourceHash, 20, "application/pdf")
		require.NoError(t, err)
		collectionCoveragePublish(t, s, first, profile, "complete")
		saved, err := s.CreateSavedQuery(t.Context(), "All", "", SavedQueryKindQuery, []byte(`{}`))
		require.NoError(t, err)

		sentinel := errors.New("abort before saved-run commit")
		service := newQuerySnapshotService(s, querySnapshotServiceOptions{
			SavedRunBeforeCommitHook: func(context.Context) error { return sentinel },
		})
		t.Cleanup(func() { require.NoError(t, service.Close()) })

		_, err = service.CreateFacets(t.Context(), "owner-a", SnapshotRequest{
			Query: snapshotTestQuery(t, `{}`), FacetsOnly: true, Facets: []string{"capture_day"},
		})
		require.NoError(t, err)
		assert.Empty(t, s.LeasedLexicalGenerationRoots())

		_, _, err = service.RunSaved(t.Context(), "owner-a", saved.ID, saved.Revision, SnapshotRequest{
			Coverage: CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint},
		}, nil)
		require.ErrorIs(t, err, sentinel)
		assert.Empty(t, s.LeasedLexicalGenerationRoots())

		var revokeService *QuerySnapshotService
		revokeService = newQuerySnapshotService(s, querySnapshotServiceOptions{
			SavedRunCommittedHook: func() { revokeService.Revoke("owner-a") },
		})
		t.Cleanup(func() { require.NoError(t, revokeService.Close()) })

		_, _, err = revokeService.RunSaved(t.Context(), "owner-a", saved.ID, saved.Revision, SnapshotRequest{
			Coverage: CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint},
		}, nil)
		require.NoError(t, err)
		assert.Empty(t, s.LeasedLexicalGenerationRoots())
		assert.Equal(t, snapshotCacheStats{}, revokeService.stats())
	})

	t.Run("snapshot creation and pin confirmation emit no photo change events", func(t *testing.T) {
		t.Parallel()
		s := newTestStore(t)
		seedRenditionCatalogVersions(t, s)
		profile := catalogProcessingProfile(t, false)
		first, err := s.CreateFile(t.Context(), s.RootID(), "first.pdf", catalogSourceHash, 20, "application/pdf")
		require.NoError(t, err)
		collectionCoveragePublish(t, s, first, profile, "complete")

		events := watchPhotoChanges(t, s)
		service := newQuerySnapshotService(s, querySnapshotServiceOptions{})
		t.Cleanup(func() { require.NoError(t, service.Close()) })

		page, err := service.Create(t.Context(), "owner-a", SnapshotRequest{
			Query:    snapshotTestQuery(t, `{}`),
			Coverage: CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint},
		})
		require.NoError(t, err)
		require.Empty(t, events, "snapshot creation must not signal photo changes")

		retained, err := s.confirmLexicalGenerationRetained(t.Context(), page.Generation.GenerationID)
		require.NoError(t, err)
		require.True(t, retained)
		require.Empty(t, events, "lexical pin confirmation must not signal photo changes")
	})

	t.Run("panic inside retained lexical read releases lease", func(t *testing.T) {
		t.Parallel()
		s := newTestStore(t)
		seedRenditionCatalogVersions(t, s)
		profile := catalogProcessingProfile(t, false)
		first, err := s.CreateFile(t.Context(), s.RootID(), "first.pdf", catalogSourceHash, 20, "application/pdf")
		require.NoError(t, err)
		collectionCoveragePublish(t, s, first, profile, "complete")

		assert.PanicsWithValue(t, "simulated reader panic", func() {
			_, _, _ = s.withLexicalGenerationReadLease(t.Context(), true, func(metadataQuerier, LexicalGeneration) error {
				panic("simulated reader panic")
			})
		})
		assert.Empty(t, s.LeasedLexicalGenerationRoots())
	})

	t.Run("uncontended snapshot creation does not block on an unrelated storage writer", func(t *testing.T) {
		t.Parallel()
		s := newTestStore(t)
		seedRenditionCatalogVersions(t, s)
		profile := catalogProcessingProfile(t, false)
		first, err := s.CreateFile(t.Context(), s.RootID(), "first.pdf", catalogSourceHash, 20, "application/pdf")
		require.NoError(t, err)
		collectionCoveragePublish(t, s, first, profile, "complete")

		service := newQuerySnapshotService(s, querySnapshotServiceOptions{})
		t.Cleanup(func() { require.NoError(t, service.Close()) })

		entered := make(chan struct{})
		release := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- s.withStorageTx(t.Context(), func(*sql.Tx) error {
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
		page, err := service.Create(createCtx, "owner-a", SnapshotRequest{
			Query:    snapshotTestQuery(t, `{}`),
			Coverage: CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint},
		})
		releaseWriter()
		waited = true
		require.NoError(t, <-done)
		require.NoError(t, err)
		require.NotEmpty(t, page.Generation.GenerationID)
		assert.Len(t, s.LeasedLexicalGenerationRoots(), 1)
	})

	t.Run("explicit derivative purge removes purged text despite cached snapshot", func(t *testing.T) {
		t.Parallel()
		s, service, profile, first, _, _, page := setup(t, querySnapshotServiceOptions{})
		require.Equal(t, []LexicalGenerationRoot{{GenerationID: page.Generation.GenerationID, ReaderCount: 1}}, s.LeasedLexicalGenerationRoots())

		report, err := s.PurgeDerivatives(t.Context(), PurgeRequest{All: true})
		require.NoError(t, err)
		assert.Equal(t, 1, report.RemovedBuilds)
		assert.Equal(t, 1, report.RemovedLexicalGenerations)
		assert.Empty(t, report.RetainedLexicalGenerations)
		assert.Empty(t, report.RetainedBuildIDs)

		_, err = s.ResolveRenditionText(t.Context(), bindingFor(first, profile, page))
		require.ErrorIs(t, err, ErrNotFound)

		service.Revoke("owner-a")
		assert.Empty(t, s.LeasedLexicalGenerationRoots())
	})

	t.Run("in-flight collector spanning read-to-pin triggers confirmation and retries", func(t *testing.T) {
		t.Parallel()
		s := newTestStore(t)
		seedRenditionCatalogVersions(t, s)
		profile := catalogProcessingProfile(t, false)
		first, err := s.CreateFile(t.Context(), s.RootID(), "first.pdf", catalogSourceHash, 20, "application/pdf")
		require.NoError(t, err)
		collectionCoveragePublish(t, s, first, profile, "complete")
		gen1, err := s.ActiveLexicalGeneration(t.Context())
		require.NoError(t, err)

		gen2ID := testSHA256([]byte("overlap-gen2"))
		require.NotEqual(t, gen1.ID, gen2ID)
		_, err = s.StageLexicalGeneration(t.Context(), gen2ID)
		require.NoError(t, err)

		collected := make(chan struct{})
		allowCommit := make(chan struct{})
		commitDone := make(chan error, 1)
		go func() {
			commitDone <- s.withStorageTx(t.Context(), func(tx *sql.Tx) error {
				if err := s.publishLexicalHeadTx(t.Context(), tx, gen2ID); err != nil {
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
		service := newQuerySnapshotService(s, querySnapshotServiceOptions{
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

		page, err := service.Create(t.Context(), "owner-a", SnapshotRequest{
			Query:    snapshotTestQuery(t, `{}`),
			Coverage: CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint},
		})
		if !waited {
			releaseCommit()
			waited = true
			commitErr = <-commitDone
		}
		require.NoError(t, commitErr)
		require.NoError(t, err)
		assert.Equal(t, gen2ID, page.Generation.GenerationID)
		assert.Equal(t, []LexicalGenerationRoot{{GenerationID: gen2ID, ReaderCount: 1}}, s.LeasedLexicalGenerationRoots())
		_, err = s.ResolveRenditionText(t.Context(), bindingFor(first, profile, page))
		require.NoError(t, err)
	})
}

func checkQuerySnapshotLexicalGenerationPinning(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	bindingFor := func(node Node, profile ProcessingProfileRecord, page SnapshotPage) RenditionTextBinding {
		var row SnapshotRow
		for _, candidate := range page.Rows {
			if candidate.NodeID == node.ID {
				row = candidate
				break
			}
		}
		return RenditionTextBinding{
			NodeID: node.ID, NodeRevision: node.Revision, ContentVersionID: node.CurrentVersionID,
			SourceSHA256: node.BlobHash, SourceSize: node.Size,
			ProfileFingerprint: profile.Fingerprint, GenerationID: page.Generation.GenerationID,
			AttachmentID: row.CoverageAttachmentID, BuildID: row.CoverageBuildID,
		}
	}

	s := open(t)
	seedRenditionCatalogVersions(t, s)
	profile := catalogProcessingProfile(t, false)
	first, err := s.CreateFile(t.Context(), s.RootID(), "first.pdf", catalogSourceHash, 20, "application/pdf")
	require.NoError(t, err)
	second, err := s.CreateFile(t.Context(), s.RootID(), "second.pdf", catalogSourceHash, 20, "application/pdf")
	require.NoError(t, err)
	third, err := s.CreateFile(t.Context(), s.RootID(), "third.pdf", catalogSourceHash, 20, "application/pdf")
	require.NoError(t, err)
	collectionCoveragePublish(t, s, first, profile, "complete")

	// Snapshot creation and pin confirmation must stay silent on photo events.
	events := watchPhotoChanges(t, s)
	service := newQuerySnapshotService(s, querySnapshotServiceOptions{})
	t.Cleanup(func() { require.NoError(t, service.Close()) })

	page, err := service.Create(t.Context(), "owner-a", SnapshotRequest{
		Query:    snapshotTestQuery(t, `{}`),
		Coverage: CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint},
	})
	require.NoError(t, err)
	require.Equal(t, "rendition", page.Generation.Kind)
	require.NotEmpty(t, page.Generation.GenerationID)
	require.Empty(t, events, "snapshot creation must not signal photo changes")

	retained, err := s.confirmLexicalGenerationRetained(t.Context(), page.Generation.GenerationID)
	require.NoError(t, err)
	require.True(t, retained)
	require.Empty(t, events, "lexical pin confirmation must not signal photo changes")

	// A newer publication cannot collect the generation pinned by the active snapshot.
	collectionCoveragePublish(t, s, second, profile, "complete")
	_, err = s.ResolveRenditionText(t.Context(), bindingFor(first, profile, page))
	require.NoError(t, err)

	// Revoking the snapshot releases its pin so a pre-pin collector on the next build
	// triggers confirmation and retries cleanly onto the newest generation.
	service.Revoke("owner-a")
	assert.Empty(t, s.LeasedLexicalGenerationRoots())

	var publishOnce sync.Once
	s.beforeLexicalPinHook = func() {
		publishOnce.Do(func() {
			collectionCoveragePublish(t, s, third, profile, "complete")
		})
	}
	retriedPage, err := service.Create(t.Context(), "owner-b", SnapshotRequest{
		Query:    snapshotTestQuery(t, `{}`),
		Coverage: CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint},
	})
	s.beforeLexicalPinHook = nil
	require.NoError(t, err)
	head, err := s.ActiveLexicalGeneration(t.Context())
	require.NoError(t, err)
	assert.Equal(t, head.ID, retriedPage.Generation.GenerationID)
	assert.Equal(t, []LexicalGenerationRoot{{GenerationID: head.ID, ReaderCount: 1}}, s.LeasedLexicalGenerationRoots())
	_, err = s.ResolveRenditionText(t.Context(), bindingFor(third, profile, retriedPage))
	require.NoError(t, err)
	_, err = s.ResolveRenditionText(t.Context(), bindingFor(first, profile, page))
	require.ErrorIs(t, err, ErrRenditionTextStale)
}
