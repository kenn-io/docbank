package answercard

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/daemonconn"
)

func TestRewriteLifecycleAndLatch(t *testing.T) {
	c, err := Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	out, err := rewriteCard([]byte(sample), Approved, c.Hash(), "2026-10-27T00:00:00Z", nil, nil)
	if err != nil || strings.Contains(string(out), "\n\n---\n") {
		t.Fatalf("approve rewrite failed: err=%v", err)
	}
	got, err := Parse(out)
	if err != nil || got.Effective(nil).State != Approved || got.Hash() != c.Hash() {
		t.Fatalf("changed content or failed approval: %+v %v", got, err)
	}
	out, err = rewriteCard(out, Stale, got.ApprovedHash, got.ApprovedAt, &StaleInfo{Reason: "new_version", Citation: 0, ObservedAt: "2026-10-27T00:00:00Z"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, err = Parse(out); err != nil || got.Effective(nil).State != Stale {
		t.Fatalf("stale: %+v %v", got, err)
	}
	unknown := strings.Replace(sample, "state: draft", "future_field: valuable\nstate: draft", 1)
	if _, err := rewriteCard([]byte(unknown), Approved, "x", "now", nil, nil); err == nil {
		t.Fatal("discarded unknown field")
	}

	c.State, c.ApprovedHash = Approved, c.Hash()
	if !shouldLatch(c, c.Effective([]Observation{{Reason: "new_version", Citation: 0}})) {
		t.Fatal("newly stale card not latched")
	}
	c.State, c.Stale = Stale, &StaleInfo{Reason: "new_version"}
	if shouldLatch(c, c.Effective(nil)) {
		t.Fatal("already stale card would be rewritten")
	}
	c.State, c.Answer = Approved, c.Answer+" edited"
	if shouldLatch(c, c.Effective([]Observation{{Reason: "new_version", Citation: 0}})) {
		t.Fatal("edited draft would be latched")
	}

	annotated := []byte(strings.Replace(sample, "quote: test", `quote: "" # owner review note`, 1))
	card, err := Parse(annotated)
	if err != nil {
		t.Fatal(err)
	}
	card.Citations[0].Quote = "test"
	out, err = rewriteCard(annotated, Approved, card.Hash(), "2026-10-27T00:00:00Z", nil, card.Citations)
	if err != nil || !strings.Contains(string(out), "# owner review note") {
		t.Fatalf("approval lost citation annotation: %v", err)
	}
	if got, err = Parse(out); err != nil || got.Effective(nil).State != Approved {
		t.Fatalf("filled approval invalid: %+v %v", got, err)
	}
}

func TestApproveRechecksSourcesAfterConfirmation(t *testing.T) {
	card, err := Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(sample))
	const version = "00000000-0000-4000-8000-000000000003"
	changed, writes := false, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/info":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"vault_id": card.Citations[0].VaultUID.String()})
		case strings.HasSuffix(r.URL.Path, "/content") && r.Method == http.MethodGet:
			writeVersionContent(w, version, []byte(sample))
		case r.URL.Path == "/api/v1/nodes/42":
			n := api.Node{ID: 42, Kind: "file", Path: "/source.txt", CurrentVersionID: card.Citations[0].ContentVersionID.String(), BlobHash: card.Citations[0].ContentSHA256}
			if changed {
				n.TrashedAt = "2026-01-01T00:00:00Z"
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(n)
		case r.URL.Path == "/api/v1/text-citations/resolve":
			w.Header().Set("Content-Type", "application/json")
			writeResolvedQuote(t, w, card.Citations[0], "test")
		default:
			writes++
			http.Error(w, "unexpected", http.StatusInternalServerError)
		}
	}))
	defer server.Close()
	n := api.Node{ID: 1, Kind: "file", MimeType: "text/markdown; charset=utf-8", Size: int64(len(sample)), BlobHash: hex.EncodeToString(digest[:]), CurrentVersionID: version, Revision: 1}
	err = Approve(t.Context(), daemonconn.New(server.URL, "key"), n, false, func(Card, []string) (bool, error) { changed = true; return true, nil })
	if err == nil || !strings.Contains(err.Error(), "citation_not_current") || writes != 0 {
		t.Fatalf("expected citation_not_current with 0 writes, got err=%v writes=%d", err, writes)
	}
}

func TestApproveRejectsUnsafeYAMLBeforeConfirmation(t *testing.T) {
	card, err := Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	cite := card.Citations[0]
	alias := strings.Replace(strings.Replace(sample, "content_sha256: ", "content_sha256: &digest ", 1), "rendition_attachment_id: "+strings.Repeat("a", 64), "rendition_attachment_id: *digest", 1)
	inlineMerge := fmt.Sprintf("---\ndocbank_answer_card: 1\nquestion: When is renewal?\ncitations:\n  - <<: {version: %d, vault_uid: %s, node_id: %d, content_version_id: %s, content_sha256: %s, rendition_attachment_id: %s, build_id: %s, rendition_sha256: %s, start: %d, end: %d}\n    quote: \"\"\nstate: draft\n---\nTest answer.\n",
		cite.Version, cite.VaultUID, cite.NodeID, cite.ContentVersionID, cite.ContentSHA256,
		cite.RenditionAttachmentID, cite.BuildID, cite.RenditionSHA256, cite.Start, cite.End)

	const version = "00000000-0000-4000-8000-000000000003"
	for _, tc := range []struct{ name, data string }{{"anchor alias", alias}, {"inline merge", inlineMerge}} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.data)); err != nil {
				t.Fatalf("fixture must parse: %v", err)
			}
			digest := sha256.Sum256([]byte(tc.data))
			writes := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasSuffix(r.URL.Path, "/content") {
					writes++
					t.Errorf("unexpected request before rejecting unsafe YAML: %s %s", r.Method, r.URL.Path)
					http.Error(w, "unexpected", http.StatusInternalServerError)
					return
				}
				writeVersionContent(w, version, []byte(tc.data))
			}))
			defer server.Close()
			n := api.Node{ID: 1, Kind: "file", MimeType: "text/plain", Size: int64(len(tc.data)), BlobHash: hex.EncodeToString(digest[:]), CurrentVersionID: version}
			confirmed := false
			err := Approve(t.Context(), daemonconn.New(server.URL, "key"), n, false, func(Card, []string) (bool, error) { confirmed = true; return true, nil })
			if err == nil || !strings.Contains(err.Error(), "aliases or merges") || confirmed || writes != 0 {
				t.Fatalf("unsafe YAML not rejected pre-confirm: err=%v confirmed=%v writes=%d", err, confirmed, writes)
			}
		})
	}
}
