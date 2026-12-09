package answercard

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path"
	"strconv"
	"strings"
	"testing"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/daemonconn"
)

func TestMatchLiveRevalidation(t *testing.T) {
	for _, mode := range []string{
		"fresh", "parameterized text", "oversized", "fractional magnitude", "fractional sign",
		"fractional comma", "fractional Unicode sign", "unicode root", "source changed",
		"source changed during quote", "purged", "quote mismatch", "card edited", "card moved",
		"card trashed", "card deleted", "failure", "not a card", "draft", "invalid",
	} {
		t.Run(mode, func(t *testing.T) {
			root, prefix := "/answer-cards", "/answer-cards"
			if mode == "unicode root" {
				root, prefix = "/Cafe\u0301", "/Café"
			}
			cardPath, input, query := prefix+"/card.md", sample, ""
			switch mode {
			case "fractional magnitude":
				input, query = strings.Replace(input, "When is renewal?", "rate .5 percent", 1), "rate 5 percent"
			case "fractional sign":
				input, query = strings.Replace(input, "When is renewal?", "rate -.5 percent", 1), "rate .5 percent"
			case "fractional comma":
				input, query = strings.Replace(input, "When is renewal?", "rate ,5 percent", 1), "rate 5 percent"
			case "fractional Unicode sign":
				input, query = strings.Replace(input, "When is renewal?", "rate −,5 percent", 1), "rate ,5 percent"
			}
			card, data, contentHash := approveSample(t, input)
			if query == "" {
				query = card.Question
			}
			switch mode {
			case "not a card":
				data = []byte("ordinary text")
			case "draft":
				data = []byte(sample)
			case "invalid":
				data = []byte(strings.Replace(string(data), "question:", "unknown:", 1))
			}
			const version = "00000000-0000-4000-8000-000000000003"
			downloads, resolved := 0, false
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/info":
					_ = json.NewEncoder(w).Encode(map[string]any{"vault_id": card.Citations[0].VaultUID.String()})
				case "/api/v1/documents":
					item := api.DocumentSummary{NodeID: 1, ContentVersionID: version, Path: cardPath, Name: "card.md", MediaType: "text/markdown", Size: int64(len(data)), ModifiedAt: "2026-10-27T00:00:00Z"}
					if mode == "parameterized text" {
						item.MediaType = "text/markdown; charset=utf-8"
					}
					if mode == "oversized" {
						item.Size = MaxBytes + 1
					}
					_ = json.NewEncoder(w).Encode(api.DocumentPage{PathPrefix: prefix, Sort: "path", Direction: "asc", PageSize: 250, Items: []api.DocumentSummary{item}})
				case "/api/v1/versions/" + version + "/content":
					downloads++
					writeVersionContent(w, version, data)
				case "/api/v1/nodes/1":
					n := api.Node{ID: 1, Kind: "file", Path: cardPath, CurrentVersionID: version, BlobHash: contentHash, Size: int64(len(data))}
					switch mode {
					case "card edited":
						n.CurrentVersionID = "00000000-0000-4000-8000-000000000004"
					case "card moved":
						n.Path = "/elsewhere/card.md"
					case "card trashed":
						n.TrashedAt = "2026-10-27T00:00:00Z"
					case "card deleted":
						writeProblem(t, w, http.StatusNotFound, "not_found")
						return
					}
					_ = json.NewEncoder(w).Encode(n)
				case "/api/v1/nodes/42":
					if mode == "failure" {
						writeProblem(t, w, http.StatusInternalServerError, "internal")
						return
					}
					n := api.Node{ID: 42, Kind: "file", CurrentVersionID: card.Citations[0].ContentVersionID.String(), BlobHash: card.Citations[0].ContentSHA256}
					if mode == "source changed" || (mode == "source changed during quote" && resolved) {
						n.CurrentVersionID = "00000000-0000-4000-8000-000000000004"
					}
					_ = json.NewEncoder(w).Encode(n)
				case "/api/v1/versions/" + card.Citations[0].ContentVersionID.String():
					_ = json.NewEncoder(w).Encode(api.ContentVersion{ID: card.Citations[0].ContentVersionID.String(), NodeID: 42})
				case "/api/v1/text-citations/resolve":
					resolved = true
					if mode == "purged" {
						writeProblem(t, w, http.StatusNotFound, "citation_unavailable")
						return
					}
					quote := card.Citations[0].Quote
					if mode == "quote mismatch" {
						quote = strings.Repeat("x", len(quote))
					}
					writeResolvedQuote(t, w, card.Citations[0], quote)
				default:
					t.Errorf("unexpected route %s", r.URL.Path)
					writeProblem(t, w, http.StatusInternalServerError, "internal")
				}
			}))
			defer s.Close()
			m, c := NewMatcher(), daemonconn.New(s.URL, "synthetic-key")
			got, err := m.Match(t.Context(), c, query, root, 3)
			if mode == "failure" {
				if err == nil {
					t.Fatal("expected fail closed")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if mode == "oversized" {
				if got.Excluded.Invalid != 1 || got.Excluded.NotACard != 0 || downloads != 0 {
					t.Fatalf("oversized candidate classification: %+v downloads=%d", got, downloads)
				}
				return
			}
			if mode != "fresh" && mode != "unicode root" && mode != "parameterized text" {
				if got.Status != "no_match" || len(got.Matches) != 0 {
					t.Fatalf("unsafe match: %+v", got)
				}
				return
			}
			if got.Status != "matched" || len(got.Matches) != 1 || got.Matches[0].Answer != card.Answer {
				t.Fatalf("missing match: %+v", got)
			}
			if got, err = m.Match(t.Context(), c, card.Question, root, 3); err != nil || got.Status != "matched" || downloads != 1 {
				t.Fatal(got, err, downloads)
			}
			for _, q := range []string{"unrelated library hours", card.Question + " 2025", "the and"} {
				if got, err = m.Match(t.Context(), c, q, root, 3); err != nil || got.Status != "no_match" {
					t.Fatal(q, got, err)
				}
			}
		})
	}
}

func TestMatcherCacheBoundsAndVaultSeparation(t *testing.T) {
	m := &Matcher{maxBytes: 16}
	for i := range 5 {
		m.remember(fmt.Sprintf("vault-a/%d", i), make([]byte, 4))
	}
	if m.cached("vault-a/0") != nil || m.bytes > 16 {
		t.Fatal("cache byte limit not enforced")
	}
	m = &Matcher{maxVersions: 4}
	for i := range 5 {
		m.remember(strconv.Itoa(i), []byte{1})
	}
	if m.cached("0") != nil || len(m.entries) > 4 {
		t.Fatal("cache entry limit not enforced")
	}

	const (
		vaultA  = "00000000-0000-4000-8000-000000000001"
		vaultB  = "00000000-0000-4000-8000-000000000099"
		version = "00000000-0000-4000-8000-000000000003"
	)
	type vaultCard struct {
		card Card
		data []byte
		hash string
	}
	byVault := map[string]vaultCard{}
	answers := map[string]string{vaultA: "First vault answer.", vaultB: "Second vault answer."}
	for vaultID, answer := range answers {
		raw := strings.Replace(strings.Replace(sample, "vault_uid: "+vaultA, "vault_uid: "+vaultID, 1), "Test answer.", answer, 1)
		c, data, h := approveSample(t, raw)
		byVault[vaultID] = vaultCard{c, data, h}
	}
	currentVault, infoCalls, downloads := "", 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		v := byVault[currentVault]
		switch r.URL.Path {
		case "/api/v1/info":
			infoCalls++
			currentVault = vaultA
			if infoCalls == 2 {
				currentVault = vaultB
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"vault_id": currentVault})
		case "/api/v1/documents":
			_ = json.NewEncoder(w).Encode(api.DocumentPage{PathPrefix: "/answer-cards", Sort: "path", Direction: "asc", PageSize: 250,
				Items: []api.DocumentSummary{{NodeID: 1, ContentVersionID: version, Path: "/answer-cards/card.md", Name: "card.md", MediaType: "text/markdown", Size: int64(len(v.data)), ModifiedAt: "2026-10-27T00:00:00Z"}}})
		case "/api/v1/versions/" + version + "/content":
			downloads++
			writeVersionContent(w, version, v.data)
		case "/api/v1/nodes/42":
			cite := v.card.Citations[0]
			_ = json.NewEncoder(w).Encode(api.Node{ID: cite.NodeID, Kind: "file", CurrentVersionID: cite.ContentVersionID.String(), BlobHash: cite.ContentSHA256})
		case "/api/v1/text-citations/resolve":
			writeResolvedQuote(t, w, v.card.Citations[0], v.card.Citations[0].Quote)
		case "/api/v1/nodes/1":
			_ = json.NewEncoder(w).Encode(api.Node{ID: 1, Kind: "file", Path: "/answer-cards/card.md", CurrentVersionID: version, BlobHash: v.hash, Size: int64(len(v.data))})
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
			http.Error(w, "unexpected", http.StatusInternalServerError)
		}
	}))
	defer server.Close()

	matcher, conn := NewMatcher(), daemonconn.New(server.URL, "synthetic-key")
	for _, vaultID := range []string{vaultA, vaultB} {
		got, err := matcher.Match(t.Context(), conn, "When is renewal?", "/answer-cards", 3)
		if err != nil || got.Status != "matched" || len(got.Matches) != 1 || got.Matches[0].Answer != answers[vaultID] {
			t.Fatalf("vault %s reused wrong card data: %+v %v", vaultID, got, err)
		}
	}
	if downloads != 2 {
		t.Fatalf("downloaded shared version ID %d times, want 2", downloads)
	}
}

func TestMatchDiscoveryLimits(t *testing.T) {
	origFiles, origBytes := maxFiles, maxDownloadBytes
	t.Cleanup(func() { maxFiles, maxDownloadBytes = origFiles, origBytes })
	maxFiles, maxDownloadBytes = 4, 32

	for _, mode := range []string{"files", "bytes", "cursor", "empty"} {
		t.Run(mode, func(t *testing.T) {
			data := []byte(strings.Repeat("x", 16))
			const version = "00000000-0000-4000-8000-000000000003"
			requests := 0
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/info":
					_ = json.NewEncoder(w).Encode(map[string]any{"vault_id": "00000000-0000-4000-8000-000000000001"})
				case "/api/v1/documents":
					requests++
					var items []api.DocumentSummary
					switch mode {
					case "files":
						for i := range 5 {
							items = append(items, api.DocumentSummary{NodeID: int64(i + 1), ContentVersionID: version, Path: "/answer-cards/f.pdf", Name: "f.pdf", MediaType: "application/pdf", ModifiedAt: "2026-10-27T00:00:00Z"})
						}
					case "bytes":
						for i := range 3 {
							items = append(items, api.DocumentSummary{NodeID: int64(i + 1), ContentVersionID: version, Path: "/answer-cards/f.txt", Name: "f.txt", MediaType: "text/plain", Size: int64(len(data)), ModifiedAt: "2026-10-27T00:00:00Z"})
						}
					case "cursor":
						items = []api.DocumentSummary{{NodeID: 1, ContentVersionID: version, Path: "/answer-cards/f.pdf", Name: "f.pdf", MediaType: "application/pdf", ModifiedAt: "2026-10-27T00:00:00Z"}}
					}
					cursor := strconv.Itoa(requests)
					if mode == "cursor" {
						cursor = "same"
					}
					_ = json.NewEncoder(w).Encode(api.DocumentPage{PathPrefix: "/answer-cards", Sort: "path", Direction: "asc", PageSize: 250, Items: items, NextCursor: cursor})
				case "/api/v1/versions/" + version + "/content":
					writeVersionContent(w, version, data)
				default:
					t.Errorf("unexpected route %s", r.URL.Path)
				}
			}))
			defer s.Close()
			got, err := NewMatcher().Match(t.Context(), daemonconn.New(s.URL, "synthetic-key"), "library hours", "/answer-cards", 3)
			if err == nil || len(got.Matches) != 0 {
				t.Fatal("discovery did not fail closed", got, err)
			}
			switch mode {
			case "empty":
				if err.Error() != "Document listing stalled." || requests != 1 {
					t.Fatalf("empty page stall: err=%v requests=%d", err, requests)
				}
			case "cursor":
				if err.Error() != "Document listing stalled." || requests != 2 {
					t.Fatalf("repeated cursor stall: err=%v requests=%d", err, requests)
				}
			default:
				if !errors.Is(err, ErrCardLimit) {
					t.Fatal("missing card_limit", err)
				}
			}
		})
	}
}

func TestMatchRanksPagesAndLimit(t *testing.T) {
	base, _, _ := approveSample(t, sample)
	type fixture struct {
		node api.Node
		data []byte
	}
	cards := map[int64]fixture{}
	// Path order opposes relevance: only score, then phrasing count, then path yields [4, 2, 3].
	specs := []struct {
		id         int64
		name, q, a string
	}{
		{1, "a.md", "policy renewal date", ""},
		{2, "d.md", "policy renewal", "alternates: [policy renewal date]\n"},
		{3, "b.md", "policy renewal", ""},
		{4, "c.md", "policy renewal", "alternates: [policy renewal date]\n"},
	}
	for _, sp := range specs {
		_, data, hash := approveSample(t, strings.Replace(sample, "question: When is renewal?", "question: "+sp.q+"\n"+sp.a, 1))
		cards[sp.id] = fixture{
			api.Node{ID: sp.id, Kind: "file", Path: "/answer-cards/" + sp.name, CurrentVersionID: fmt.Sprintf("00000000-0000-4000-8000-%012d", sp.id+10), BlobHash: hash, Size: int64(len(data))},
			data,
		}
	}
	pages := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/info":
			_ = json.NewEncoder(w).Encode(map[string]any{"vault_id": base.Citations[0].VaultUID.String()})
		case "/api/v1/documents":
			pages++
			ids, next := []int64{1, 3}, "next"
			if r.URL.Query().Get("cursor") == "next" {
				ids, next = []int64{4, 2}, ""
			}
			var items []api.DocumentSummary
			for _, id := range ids {
				n := cards[id].node
				items = append(items, api.DocumentSummary{NodeID: n.ID, Path: n.Path, Name: path.Base(n.Path), ContentVersionID: n.CurrentVersionID, MediaType: "text/markdown", Size: n.Size, ModifiedAt: "2026-10-27T00:00:00Z"})
			}
			_ = json.NewEncoder(w).Encode(api.DocumentPage{PathPrefix: "/answer-cards", Sort: "path", Direction: "asc", PageSize: 250, Items: items, NextCursor: next})
		case "/api/v1/nodes/42":
			_ = json.NewEncoder(w).Encode(api.Node{ID: 42, Kind: "file", CurrentVersionID: base.Citations[0].ContentVersionID.String(), BlobHash: base.Citations[0].ContentSHA256})
		case "/api/v1/text-citations/resolve":
			writeResolvedQuote(t, w, base.Citations[0], base.Citations[0].Quote)
		default:
			for _, f := range cards {
				if r.URL.Path == fmt.Sprintf("/api/v1/nodes/%d", f.node.ID) {
					_ = json.NewEncoder(w).Encode(f.node)
					return
				}
				if r.URL.Path == "/api/v1/versions/"+f.node.CurrentVersionID+"/content" {
					writeVersionContent(w, f.node.CurrentVersionID, f.data)
					return
				}
			}
			t.Errorf("unexpected route %s", r.URL.Path)
			http.Error(w, "unexpected", http.StatusInternalServerError)
		}
	}))
	defer s.Close()
	got, err := NewMatcher().Match(t.Context(), daemonconn.New(s.URL, "synthetic-key"), "policy renewal", "/answer-cards", 3)
	if err != nil || pages != 2 || len(got.Matches) != 3 {
		t.Fatal(pages, got, err)
	}
	for i, id := range []int64{4, 2, 3} {
		if got.Matches[i].Card.NodeID != id {
			t.Fatalf("wrong rank %d: %+v", i, got.Matches)
		}
	}
}
