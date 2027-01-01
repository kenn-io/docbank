package api

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"go.kenn.io/docbank/internal/config"

	"github.com/stretchr/testify/require"
)

func TestWebSessionDeniesPersonRoutes(t *testing.T) {
	t.Parallel()
	paths := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/v1/people"},
		{http.MethodGet, "/api/v1/people/by-id/11111111-1111-4111-8111-111111111111"},
		{http.MethodPost, "/api/v1/people/by-id/11111111-1111-4111-8111-111111111111/retire"},
		{http.MethodPost, "/api/v1/people/by-id/11111111-1111-4111-8111-111111111111/split"},
		{http.MethodPost, "/api/v1/people/by-id//merge"},
		{http.MethodPost, "/api/v1/people/by-id/11111111-1111-4111-8111-111111111111/merge?extra=1"},
		{http.MethodGet, "/api/v1/people/by-id/11111111-1111-4111-8111-111111111111/merge"},
		{http.MethodPost, "/api/v1/people/by-id/11111111-1111-4111-8111-111111111111/merge/extra"},
	}
	for _, path := range paths {
		require.False(t, webSessionRequestAllowed(httptest.NewRequestWithContext(t.Context(), path.method, path.path, nil)), path.method+" "+path.path)
	}
	zipRoute := "/api/v1/versions/11111111-1111-4111-8111-111111111111/zip-entries"
	require.True(t, webSessionRequestAllowed(httptest.NewRequestWithContext(t.Context(), http.MethodGet, zipRoute+"?limit=1&offset=0", nil)))
	for _, suffix := range []string{"/content?path=empty.txt", "?other=1", "?limit=1&limit=2"} {
		require.False(t, webSessionRequestAllowed(httptest.NewRequestWithContext(t.Context(), http.MethodGet, zipRoute+suffix, nil)))
	}
	version := "/api/v1/photos/versions/11111111-1111-4111-8111-111111111111"
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, version + "/face-decisions"}, {http.MethodPost, version + "/faces?extra=1"}, {http.MethodGet, version + "/faces/extra"},
		{http.MethodGet, "/api/v1/photos/versions/invalid/faces"}, {http.MethodGet, "/api/v1/people?query=Ada&query=Grace"},
		{http.MethodGet, "/api/v1/people?extra=1"},
		{http.MethodGet, "/api/v1/photos/people/11111111-1111-4111-8111-111111111111/face-previews?extra=1"},
		{http.MethodGet, "/api/v1/photos/people/11111111-1111-4111-8111-111111111111/face-previews?hidden=false&hidden=true"},
		{http.MethodGet, "/api/v1/photos/people/11111111-1111-4111-8111-111111111111/face-previews?hidden=%zz"},
	} {
		require.False(t, webSessionRequestAllowed(httptest.NewRequestWithContext(t.Context(), route.method, route.path, nil)), route.path)
	}
}

func TestWebSessionAllowsPhotoAlbumAuthoredAndEventRoutes(t *testing.T) {
	t.Parallel()
	album := "/api/v1/photos/albums/11111111-1111-4111-8111-111111111111"
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/photos/versions/11111111-1111-4111-8111-111111111111/faces"},
		{http.MethodPost, "/api/v1/photos/versions/11111111-1111-4111-8111-111111111111/faces"},
		{http.MethodPost, "/api/v1/photos/versions/11111111-1111-4111-8111-111111111111/face-decisions"},
		{http.MethodGet, "/api/v1/people?query=Ada&limit=100&cursor=next"},
		{http.MethodGet, "/api/v1/people?photo_summary=true&recent_first=true"},
		{http.MethodPatch, "/api/v1/people/by-id/11111111-1111-4111-8111-111111111111"},
		{http.MethodPost, "/api/v1/people/by-id/11111111-1111-4111-8111-111111111111/merge"},
		{http.MethodGet, "/api/v1/photos/people/11111111-1111-4111-8111-111111111111/face-previews"},
		{http.MethodGet, "/api/v1/photos/people/11111111-1111-4111-8111-111111111111/face-previews?hidden=false"},
	} {
		require.True(t, webSessionRequestAllowed(httptest.NewRequestWithContext(t.Context(), route.method, route.path, nil)), route.path)
	}
	for _, route := range []struct{ method, path string }{
		{http.MethodPost, "/api/v1/nodes"},
		{http.MethodGet, photoEventsPath},
		{http.MethodGet, "/api/v1/photos/albums"},
		{http.MethodPost, "/api/v1/photos/albums"},
		{http.MethodPut, album},
		{http.MethodDelete, album},
		{http.MethodPut, album + "/cover"},
		{http.MethodPost, album + "/duplicate"},
		{http.MethodPost, album + "/members/add"},
		{http.MethodPost, album + "/members/remove"},
		{http.MethodPost, "/api/v1/photos/authored/prepare"},
		{http.MethodPost, "/api/v1/photos/authored/edit"},
		{http.MethodPost, "/api/v1/photos/authored/stack"},
		{http.MethodPost, "/api/v1/photos/authored/40000000-0000-4000-8000-000000000001/undo"},
	} {
		require.True(t, webSessionRequestAllowed(httptest.NewRequestWithContext(t.Context(), route.method, route.path, nil)), route.method+" "+route.path)
		require.False(t, webSessionRequestAllowed(httptest.NewRequestWithContext(t.Context(), route.method, route.path+"?extra=1", nil)))
		if route.method == http.MethodPost && route.path != "/api/v1/photos/albums" {
			require.False(t, webSessionRequestAllowed(httptest.NewRequestWithContext(t.Context(), http.MethodGet, route.path, nil)))
		}
	}
	require.False(t, webSessionRequestAllowed(httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/nodes?parent_id=1", nil)))
	xmp := "/api/v1/photos/authored/40000000-0000-4000-8000-000000000001/xmp"
	require.True(t, webSessionRequestAllowed(httptest.NewRequestWithContext(t.Context(), http.MethodPost, xmp, nil)))
	require.False(t, webSessionRequestAllowed(httptest.NewRequestWithContext(t.Context(), http.MethodGet, xmp, nil)))
	for _, path := range []string{album + "/extra", album + "/members/add/extra", "/api/v1/photos/authored/photos/undo", "/api/v1/photos/authored/invalid/xmp", xmp + "/extra"} {
		require.False(t, webSessionRequestAllowed(httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, nil)), path)
	}
	for _, path := range []string{"/api/v1/photos/albums/invalid", "/api/v1/photos/albums/11111111-1111-4111-8111-11111111111A", "/api/v1/photos/albums/"} {
		require.False(t, webSessionRequestAllowed(httptest.NewRequestWithContext(t.Context(), http.MethodPut, path, nil)), path)
	}
	checkout := "/api/v1/photos/checkouts/11111111-1111-4111-8111-111111111111"
	for _, route := range []struct{ method, path string }{
		{http.MethodPost, "/api/v1/photos/checkouts/estimate"},
		{http.MethodPost, "/api/v1/photos/checkouts"},
		{http.MethodGet, "/api/v1/photos/checkouts"},
		{http.MethodGet, checkout},
		{http.MethodPost, checkout + "/retire"},
		{http.MethodPost, checkout + "/scan"},
		{http.MethodPost, checkout + "/commit"},
		{http.MethodPost, checkout + "/rebind"},
	} {
		require.False(t, webSessionRequestAllowed(httptest.NewRequestWithContext(t.Context(), route.method, route.path, nil)), route.method+" "+route.path)
	}
	require.False(t, webSessionRequestAllowed(httptest.NewRequestWithContext(t.Context(), http.MethodGet, album, nil)))
	require.False(t, webSessionRequestAllowed(httptest.NewRequestWithContext(t.Context(), http.MethodPatch, album, nil)))
	require.False(t, webSessionRequestAllowed(httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/photos/assets", nil)))
}

func TestWebSessionPhotoGroupingAndCheckpointMethods(t *testing.T) {
	t.Parallel()
	for _, route := range []struct {
		path    string
		methods []string
	}{
		{photoCheckpointPath, []string{http.MethodGet, http.MethodPut}},
		{photoCheckpointPath + "/header", []string{http.MethodGet}},
		{"/api/v1/photos/settings", []string{http.MethodGet, http.MethodPut}},
		{"/api/v1/photos/stacks/group", []string{http.MethodPost}},
	} {
		for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodPost, http.MethodPatch, http.MethodDelete, http.MethodHead} {
			allowed := slices.Contains(route.methods, method)
			require.Equal(t, allowed, webSessionRequestAllowed(httptest.NewRequestWithContext(t.Context(), method, route.path, nil)), method+" "+route.path)
			require.False(t, webSessionRequestAllowed(httptest.NewRequestWithContext(t.Context(), method, route.path+"?extra=1", nil)))
			require.False(t, webSessionRequestAllowed(httptest.NewRequestWithContext(t.Context(), method, route.path+"/extra", nil)))
		}
	}
}

func TestWebSessionAllowsBrowserPhotoImportLookup(t *testing.T) {
	t.Parallel()
	path := "/api/v1/photos/browser-imports"
	validSource := "11111111-1111-4111-8111-111111111111"
	for _, test := range []struct {
		method string
		path   string
		allow  bool
	}{
		{http.MethodGet, path, true},
		{http.MethodGet, path + "?source_id=" + validSource, true},
		{http.MethodPost, path, false},
		{http.MethodGet, path + "?source_id=invalid", false},
		{http.MethodGet, path + "?source_id=" + validSource + "&extra=1", false},
		{http.MethodGet, path + "?source_id=" + validSource + "&source_id=" + validSource, false},
		{http.MethodGet, path + "/extra", false},
	} {
		require.Equal(t, test.allow,
			webSessionRequestAllowed(httptest.NewRequestWithContext(t.Context(), test.method, test.path, nil)),
			test.method+" "+test.path)
	}
}

func TestWebPages(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	registerWeb(mux, true, "http://localhost", "", "", config.MapTilesConfig{}, nil)
	for _, tc := range []struct {
		path    string
		allowed bool
	}{
		{"/photos/albums", true},
		{"/photos/albums/11111111-1111-4111-8111-111111111111", true},
		{"/photos/albums/invalid", false},
		{"/searches", true},
		{"/productions", true},
		{"/imports", true},
		{"/trash", true},
		{"/settings", true},
		{"/settings/other", false},
		{"/searches/x", false},
	} {
		require.Equal(t, tc.allowed, authExempt(tc.path), tc.path)
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path, nil))
		status := http.StatusNotFound
		if tc.allowed {
			status = http.StatusOK
			require.Contains(t, response.Header().Get("Content-Type"), "text/html")
		}
		require.Equal(t, status, response.Code, tc.path)
	}
}
