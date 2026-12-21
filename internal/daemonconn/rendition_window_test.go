package daemonconn

import (
	"encoding/json/v2"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
)

func TestRenditionTextWindowUsesTypedDaemonRouteAndValidatesAuthority(t *testing.T) {
	vaultID := "11111111-1111-4111-8111-111111111111"
	versionID := "22222222-2222-4222-8222-222222222222"
	attachmentID := strings.Repeat("a", 64)
	request := api.RenditionWindowRequest{VaultID: vaultID, NodeID: 7,
		ContentVersionID: versionID, AttachmentID: attachmentID, Offset: 3, MaxChars: 3}
	want := api.RenditionTextWindow{VaultID: vaultID, NodeID: 7,
		ContentVersionID: versionID, AttachmentID: attachmentID,
		BuildID: strings.Repeat("b", 64), ProfileFingerprint: strings.Repeat("c", 64),
		Text: "é界🙂", MediaType: "text/markdown", Checksum: strings.Repeat("d", 64),
		RequestedOffset: 3, ActualStart: 3, ActualEnd: 6, NextOffset: 6,
		EOF: false, ResponseBytes: len("é界🙂"),
	}
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, daemonRequest *http.Request) {
		assert.Equal(t, http.MethodPost, daemonRequest.Method)
		assert.Equal(t, "/api/v1/renditions/windows", daemonRequest.URL.Path)
		assert.Equal(t, "synthetic-key", daemonRequest.Header.Get("X-Api-Key"))
		var got api.RenditionWindowRequest
		if !assert.NoError(t, json.UnmarshalRead(daemonRequest.Body, &got)) {
			return
		}
		assert.Equal(t, request, got)
		response.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.MarshalWrite(response, struct {
			api.RenditionTextWindow

			Schema string `json:"$schema"`
		}{want, "http://127.0.0.1/schemas/RenditionTextWindow.json"}))
	}))
	t.Cleanup(server.Close)

	got, err := New(server.URL, "synthetic-key").RenditionTextWindow(t.Context(), request)
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestRenditionTextWindowValidatesPublishedOffsetArithmetic(t *testing.T) {
	const maxPublishedOffset = 1<<31 - 1
	vaultID := "11111111-1111-4111-8111-111111111111"
	versionID := "22222222-2222-4222-8222-222222222222"
	attachmentID := strings.Repeat("a", 64)
	request := api.RenditionWindowRequest{VaultID: vaultID, NodeID: 7,
		ContentVersionID: versionID, AttachmentID: attachmentID,
		Offset: maxPublishedOffset, MaxChars: 1}
	valid := api.RenditionTextWindow{VaultID: vaultID, NodeID: 7,
		ContentVersionID: versionID, AttachmentID: attachmentID,
		BuildID: strings.Repeat("b", 64), ProfileFingerprint: strings.Repeat("c", 64),
		MediaType: "text/markdown", Checksum: strings.Repeat("d", 64),
		RequestedOffset: maxPublishedOffset, ActualStart: maxPublishedOffset,
		ActualEnd: maxPublishedOffset, NextOffset: maxPublishedOffset, EOF: true,
	}
	require.NoError(t, validateRenditionTextWindow(request, valid),
		"the published maximum remains a valid empty EOF position")

	for name, mutate := range map[string]func(*api.RenditionTextWindow){
		"semantic overflow": func(window *api.RenditionTextWindow) {
			window.Text = "x"
			window.ActualEnd = maxPublishedOffset + 1
			window.NextOffset = maxPublishedOffset + 1
			window.ResponseBytes = 1
		},
		"max plus one": func(window *api.RenditionTextWindow) {
			window.ActualStart = maxPublishedOffset + 1
		},
		"integer extreme": func(window *api.RenditionTextWindow) {
			window.ActualEnd = math.MaxInt
			window.NextOffset = math.MaxInt
		},
		"interval mismatch": func(window *api.RenditionTextWindow) {
			window.ActualStart--
		},
	} {
		t.Run(name, func(t *testing.T) {
			response := valid
			mutate(&response)
			require.Error(t, validateRenditionTextWindow(request, response))
		})
	}
}

func TestRenditionTextWindowRejectsMismatchedOrOversizedResponses(t *testing.T) {
	vaultID := "11111111-1111-4111-8111-111111111111"
	versionID := "22222222-2222-4222-8222-222222222222"
	attachmentID := strings.Repeat("a", 64)
	request := api.RenditionWindowRequest{VaultID: vaultID, NodeID: 7,
		ContentVersionID: versionID, AttachmentID: attachmentID, MaxChars: 1}
	valid := api.RenditionTextWindow{VaultID: vaultID, NodeID: 7,
		ContentVersionID: versionID, AttachmentID: attachmentID,
		BuildID: strings.Repeat("b", 64), ProfileFingerprint: strings.Repeat("c", 64),
		Text: "x", MediaType: "text/markdown", Checksum: strings.Repeat("d", 64),
		ActualEnd: 1, NextOffset: 1, EOF: true, ResponseBytes: 1,
	}
	for name, mutate := range map[string]func(*api.RenditionTextWindow){
		"node": func(window *api.RenditionTextWindow) { window.NodeID++ },
		"version": func(window *api.RenditionTextWindow) {
			window.ContentVersionID = "33333333-3333-4333-8333-333333333333"
		},
		"attachment": func(window *api.RenditionTextWindow) { window.AttachmentID = strings.Repeat("e", 64) },
		"media":      func(window *api.RenditionTextWindow) { window.MediaType = "application/octet-stream" },
		"text bound": func(window *api.RenditionTextWindow) {
			window.Text, window.ActualEnd, window.NextOffset, window.ResponseBytes = "xx", 2, 2, 2
		},
	} {
		t.Run(name, func(t *testing.T) {
			responseBody := valid
			mutate(&responseBody)
			server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
				response.Header().Set("Content-Type", "application/json")
				assert.NoError(t, json.MarshalWrite(response, responseBody))
			}))
			t.Cleanup(server.Close)
			_, err := New(server.URL, "").RenditionTextWindow(t.Context(), request)
			require.Error(t, err)
		})
	}

	t.Run("oversized body", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
			_, err := response.Write([]byte(strings.Repeat("x", maxRenditionWindowResponseBytes+1)))
			assert.NoError(t, err)
		}))
		t.Cleanup(server.Close)
		_, err := New(server.URL, "").RenditionTextWindow(t.Context(), request)
		require.Error(t, err)
	})
	t.Run("unknown field", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			assert.NoError(t, json.MarshalWrite(w, struct {
				api.RenditionTextWindow

				Unexpected bool `json:"unexpected"`
			}{valid, true}))
		}))
		t.Cleanup(server.Close)
		_, err := New(server.URL, "").RenditionTextWindow(t.Context(), request)
		require.ErrorContains(t, err, "response is invalid")
	})
}

func TestResolveAndReadEvidenceRejectMismatchedAuthority(t *testing.T) {
	ref := api.EvidenceWindowRequest{VaultUID: "11111111-1111-4111-8111-111111111111", NodeID: 7, ContentVersionID: "22222222-2222-4222-8222-222222222222", ContentSHA256: strings.Repeat("a", 64), BuildID: strings.Repeat("b", 64), RenditionSHA256: strings.Repeat("c", 64), RenditionAttachmentID: strings.Repeat("d", 64)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/renditions/resolve":
			wrong := ref
			wrong.NodeID++
			assert.NoError(t, json.MarshalWrite(w, api.RenditionResolutionPage{Limit: 20, Total: 1, Items: []api.RenditionResolution{{NodeID: 7, ContentVersionID: ref.ContentVersionID, ContentSHA256: ref.ContentSHA256, State: "ready", Reference: &wrong, Completeness: "complete"}}}))
		case "/api/v1/evidence/windows":
			assert.NoError(t, json.MarshalWrite(w, api.EvidenceWindow{VaultUID: ref.VaultUID, NodeID: 7, ContentVersionID: ref.ContentVersionID, ContentSHA256: ref.ContentSHA256, RenditionAttachmentID: ref.RenditionAttachmentID, BuildID: strings.Repeat("e", 64), RenditionSHA256: ref.RenditionSHA256, MediaType: "text/markdown", EOF: true}))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)
	c := New(server.URL, "synthetic-key")
	_, err := c.ResolveRenditions(t.Context(), api.ResolveRenditionsRequest{Profile: "private", NodeID: 7, ContentVersionID: ref.ContentVersionID})
	require.ErrorContains(t, err, "does not match")
	_, err = c.EvidenceWindow(t.Context(), ref)
	require.ErrorContains(t, err, "does not match")
}

// A page with no items and no continuation while matches remain would end
// the caller's walk early, so the client rejects it instead of reporting it
// as the last page.
func TestResolveRenditionsRejectsPageThatStopsBeforeTotal(t *testing.T) {
	total := 1
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.MarshalWrite(w, api.RenditionResolutionPage{Limit: 20, Total: total, Items: []api.RenditionResolution{}}))
	}))
	t.Cleanup(server.Close)
	c := New(server.URL, "synthetic-key")
	size := int64(10)
	q := api.ResolveRenditionsRequest{Profile: "private", SHA256: strings.Repeat("a", 64), Size: &size}
	_, err := c.ResolveRenditions(t.Context(), q)
	require.ErrorContains(t, err, "does not match")
	total = 0
	page, err := c.ResolveRenditions(t.Context(), q)
	require.NoError(t, err)
	require.Empty(t, page.Items)
	require.Nil(t, page.NextOffset)
}

// The daemon answers a selection that kept changing with a conflict; the
// client reports it as an error the caller can retry.
func TestResolveRenditionsReportsChangedSelection(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusConflict)
		assert.NoError(t, json.MarshalWrite(w, map[string]any{"title": "Conflict", "status": http.StatusConflict, "detail": "matching documents changed while the page was read; retry the request", "code": "resolution_changed"}))
	}))
	t.Cleanup(server.Close)
	size := int64(10)
	_, err := New(server.URL, "synthetic-key").ResolveRenditions(t.Context(), api.ResolveRenditionsRequest{Profile: "private", SHA256: strings.Repeat("a", 64), Size: &size})
	require.ErrorContains(t, err, "retry the request")
}

func TestResolveRenditionsResponseSizeLimit(t *testing.T) {
	ref := api.EvidenceWindowRequest{VaultUID: "11111111-1111-4111-8111-111111111111", ContentVersionID: "22222222-2222-4222-8222-222222222222", ContentSHA256: strings.Repeat("a", 64), BuildID: strings.Repeat("b", 64), RenditionSHA256: strings.Repeat("c", 64), RenditionAttachmentID: strings.Repeat("d", 64)}
	items := make([]api.RenditionResolution, 100)
	for i := range items {
		r := ref
		r.NodeID = int64(i + 1)
		items[i] = api.RenditionResolution{NodeID: r.NodeID, ContentVersionID: r.ContentVersionID, ContentSHA256: r.ContentSHA256, Size: 10, State: "ready", Reference: &r, Completeness: "partial", Warnings: []string{strings.Repeat(`\`, 2046)}, Link: "https://example.test/" + strings.Repeat("x", 16363)}
	}
	tooLarge := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if tooLarge {
			_, _ = w.Write([]byte(strings.Repeat(" ", maxRenditionResolutionResponseBytes+1)))
			return
		}
		assert.NoError(t, json.MarshalWrite(w, api.RenditionResolutionPage{Limit: 100, Total: 100, Items: items}))
	}))
	t.Cleanup(server.Close)
	c := New(server.URL, "synthetic-key")
	size := int64(10)
	q := api.ResolveRenditionsRequest{Profile: "private", SHA256: ref.ContentSHA256, Size: &size, Limit: 100}
	page, err := c.ResolveRenditions(t.Context(), q)
	require.NoError(t, err)
	require.Equal(t, items, page.Items)
	tooLarge = true
	_, err = c.ResolveRenditions(t.Context(), q)
	require.Error(t, err)
}

func TestResolveRenditionsCarriesAndChecksNextOffset(t *testing.T) {
	ref := api.EvidenceWindowRequest{VaultUID: "11111111-1111-4111-8111-111111111111", NodeID: 1, ContentVersionID: "22222222-2222-4222-8222-222222222222", ContentSHA256: strings.Repeat("a", 64), BuildID: strings.Repeat("b", 64), RenditionSHA256: strings.Repeat("c", 64), RenditionAttachmentID: strings.Repeat("d", 64)}
	next := 1
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		item := api.RenditionResolution{NodeID: 1, ContentVersionID: ref.ContentVersionID, ContentSHA256: ref.ContentSHA256, Size: 10, State: "ready", Reference: &ref, Completeness: "complete"}
		assert.NoError(t, json.MarshalWrite(w, api.RenditionResolutionPage{Limit: 20, Total: 3, Items: []api.RenditionResolution{item}, NextOffset: &next}))
	}))
	t.Cleanup(server.Close)
	c := New(server.URL, "synthetic-key")
	size := int64(10)
	q := api.ResolveRenditionsRequest{Profile: "private", SHA256: ref.ContentSHA256, Size: &size}
	page, err := c.ResolveRenditions(t.Context(), q)
	require.NoError(t, err)
	require.NotNil(t, page.NextOffset)
	require.Equal(t, 1, *page.NextOffset)
	for _, bad := range []int{0, 2, 3} {
		next = bad
		_, err = c.ResolveRenditions(t.Context(), q)
		require.ErrorContains(t, err, "does not match", bad)
	}
}

// The client accepts a page only when its continuation follows from what it
// holds: the next offset sits right after the items and before the total, and
// is absent only once the items reach the total.
func TestResolveRenditionsChecksContinuationRule(t *testing.T) {
	ref := api.EvidenceWindowRequest{VaultUID: "11111111-1111-4111-8111-111111111111", ContentVersionID: "22222222-2222-4222-8222-222222222222", ContentSHA256: strings.Repeat("a", 64), BuildID: strings.Repeat("b", 64), RenditionSHA256: strings.Repeat("c", 64), RenditionAttachmentID: strings.Repeat("d", 64)}
	ptr := func(n int) *int { return &n }
	cases := []struct {
		name   string
		items  int
		total  int
		next   *int
		accept bool
	}{
		{"last page", 2, 2, nil, true},
		{"empty result", 0, 0, nil, true},
		{"short page with its continuation", 2, 5, ptr(2), true},
		{"nonempty page ending early", 2, 5, nil, false},
		{"empty page ending early", 0, 1, nil, false},
		{"continuation not after the items", 2, 5, ptr(1), false},
		{"continuation past the items", 2, 5, ptr(3), false},
		{"continuation at the total", 2, 2, ptr(2), false},
		{"continuation past the total", 2, 2, ptr(3), false},
		{"continuation on an empty page", 0, 5, ptr(0), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			items := make([]api.RenditionResolution, tc.items)
			for i := range items {
				r := ref
				r.NodeID = int64(i + 1)
				items[i] = api.RenditionResolution{NodeID: r.NodeID, ContentVersionID: ref.ContentVersionID, ContentSHA256: ref.ContentSHA256, Size: 10, State: "ready", Reference: &r, Completeness: "complete"}
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				assert.NoError(t, json.MarshalWrite(w, api.RenditionResolutionPage{Limit: 20, Total: tc.total, Items: items, NextOffset: tc.next}))
			}))
			t.Cleanup(server.Close)
			size := int64(10)
			_, err := New(server.URL, "synthetic-key").ResolveRenditions(t.Context(), api.ResolveRenditionsRequest{Profile: "private", SHA256: ref.ContentSHA256, Size: &size})
			if tc.accept {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "does not match")
			}
		})
	}
}
