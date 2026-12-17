package api

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/store"
)

func TestAuthenticatedSnapshotOwnerIsExplicitAndBrowserRevocationCancelsRequest(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		revoked := make(chan string, 1)
		sessions := newWebSessionRegistry(func(owner string) { revoked <- owner })
		token, _, err := sessions.issue()
		require.NoError(t, err)
		entered := make(chan string, 1)
		canceled := make(chan struct{})
		handler := authMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			owner, ok := workspaceSnapshotOwner(r.Context())
			if !ok {
				entered <- "missing"
				return
			}
			entered <- owner
			<-r.Context().Done()
			close(canceled)
		}), "master-key", sessions, "master-owner")
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/workspace/queries", nil)
		req.Header.Set(WebSessionHeader, token)
		done := make(chan struct{})
		go func() {
			handler.ServeHTTP(httptest.NewRecorder(), req)
			close(done)
		}()
		owner := <-entered
		assert.Len(t, owner, 64)
		assert.NotEqual(t, token, owner)
		sessions.revoke(token)
		synctest.Wait()
		<-canceled
		revokedOwner := <-revoked
		assert.Len(t, revokedOwner, 64)
		assert.NotEqual(t, token, revokedOwner)
		<-done
	})
}

func TestServerShutdownInvalidatesSnapshotsWithCanceledContext(t *testing.T) {
	t.Parallel()
	for _, expired := range []bool{false, true} {
		name := "canceled"
		if expired {
			name = "expired"
		}
		t.Run(name, func(t *testing.T) {
			catalog, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "docbank.db"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, catalog.Close()) })
			_, err = catalog.CreateFile(t.Context(), catalog.RootID(), "bounded.txt",
				"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", 1, "text/plain")
			require.NoError(t, err)
			value, err := query.Parse([]byte(`{}`))
			require.NoError(t, err)
			snapshots := store.NewQuerySnapshotService(catalog)
			t.Cleanup(func() { require.NoError(t, snapshots.Close()) })
			page, err := snapshots.Create(t.Context(), "owner", store.SnapshotRequest{Query: value})
			require.NoError(t, err)
			sessions := newWebSessionRegistry()
			sessions.uploadGroup.Add(1)
			defer sessions.uploadGroup.Done()
			server := &Server{snapshots: snapshots, webSessions: sessions}
			ctx, cancel := context.WithCancel(t.Context())
			wantErr := context.Canceled
			if expired {
				cancel()
				ctx, cancel = context.WithDeadline(t.Context(), time.Time{})
				wantErr = context.DeadlineExceeded
			}
			cancel()
			err = server.Shutdown(ctx)
			require.ErrorIs(t, err, wantErr)
			_, err = snapshots.CopyMembers(t.Context(), "owner", page.SnapshotID, page.MemberHash)
			require.ErrorIs(t, err, store.ErrSnapshotGone)
			_, err = snapshots.Create(t.Context(), "owner", store.SnapshotRequest{Query: value})
			require.ErrorIs(t, err, store.ErrSnapshotGone)
		})
	}
}

func TestAuthenticatedSnapshotOwnerHasNoMissingContextMasterFallback(t *testing.T) {
	t.Parallel()
	owner, ok := workspaceSnapshotOwner(t.Context())
	assert.Empty(t, owner)
	assert.False(t, ok)
}

func TestWorkspaceFacetResponseRetainsSelectedValueBeyondTopFifty(t *testing.T) {
	t.Parallel()
	value, err := query.Parse([]byte(`{}`))
	require.NoError(t, err)
	values := make([]store.SnapshotFacetValue, 51)
	for i := range values {
		values[i] = store.SnapshotFacetValue{Key: string(rune('A' + i)), Count: 1}
	}
	values[50].Selected = true
	zero := int64(0)
	wire, err := fromStoreWorkspacePage(store.SnapshotPage{
		Query: value, Facets: []store.SnapshotFacet{{
			Dimension: "tags", Available: true, Total: &zero,
			Missing: &zero, Other: &zero, Values: values,
		}},
	})
	require.NoError(t, err)
	encoded, err := json.Marshal(wire)
	require.NoError(t, err)
	var decoded WorkspaceQueryResponse
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	require.Len(t, decoded.Facets[0].Values, 51)
	assert.True(t, decoded.Facets[0].Values[50].Selected)
}

func TestWorkspacePagePreservesPhotoRankingStatus(t *testing.T) {
	t.Parallel()
	value, err := query.Parse([]byte(`{"mode":"semantic","text":"sunset","sort":{"field":"relevance","direction":"desc"}}`))
	require.NoError(t, err)
	wire, err := fromStoreWorkspacePage(store.SnapshotPage{
		Query: value, PhotoRanking: &store.PhotoRanking{RequestedMode: "semantic", ActualMode: "semantic", Truncated: true, CoverageIncomplete: true, IndexedPhotos: 3, ScopedPhotos: 12},
	})
	require.NoError(t, err)
	encoded, err := json.Marshal(wire)
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(encoded, &fields))
	assert.Equal(t, "semantic", fields["actual_mode"])
	assert.Equal(t, true, fields["truncated"])
	assert.Equal(t, true, fields["coverage_incomplete"])
	assert.InDelta(t, 3, fields["indexed_photos"], 0.001)
	assert.InDelta(t, 12, fields["scoped_photos"], 0.001)
}
