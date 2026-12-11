package answercard

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/daemonconn"
)

func quoteWindows(text string) func(int, int) (string, bool, error) {
	runes := []rune(text)
	return func(offset, maxChars int) (string, bool, error) {
		end := min(offset+maxChars, len(runes))
		return string(runes[offset:end]), end == len(runes), nil
	}
}

func TestScanExactQuote(t *testing.T) {
	for _, tc := range []struct {
		text, quote   string
		window, start int
		refusal       string
	}{
		{"abc雪🌱déf", "c雪🌱d", 3, 2, ""},
		{"aaaa", "aaa", 2, 0, "ambiguous"},
		{"abcabc", "abc", 3, 0, "ambiguous"},
		{"xxabcxxabc", "abc", 4, 0, "ambiguous"},
		{"xxabc", "abc", 1, 2, ""},
		{"abc", "absent", 2, 0, "missing"},
		{"", "a", 2, 0, "missing"},
	} {
		t.Run(fmt.Sprintf("%q/%q/%d", tc.text, tc.quote, tc.window), func(t *testing.T) {
			start, hash, err := scanExactQuote(tc.quote, tc.window, quoteWindows(tc.text))
			if tc.refusal != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refusal) {
					t.Fatalf("want %s, got %v", tc.refusal, err)
				}
				return
			}
			expectedHash := sha256.Sum256([]byte(tc.text))
			if err != nil || start != tc.start || hash != hex.EncodeToString(expectedHash[:]) {
				t.Fatalf("start=%d hash=%s error=%v", start, hash, err)
			}
		})
	}
	origChars, origBytes := maxRebindChars, maxRebindBytes
	t.Cleanup(func() { maxRebindChars, maxRebindBytes = origChars, origBytes })

	maxRebindChars, maxRebindBytes = 10, 40
	for _, suffix := range []string{"", "z"} {
		if _, _, err := scanExactQuote("quote", 4, quoteWindows("quote"+strings.Repeat("x", 5)+suffix)); (err != nil) != (suffix != "") {
			t.Fatalf("char limit suffix=%q: %v", suffix, err)
		}
	}
	maxRebindChars, maxRebindBytes = 10, 16
	for _, suffix := range []string{"", "🌱"} {
		if _, _, err := scanExactQuote("🧪", 2, quoteWindows("🧪🌱🌱🌱"+suffix)); (err != nil) != (suffix != "") {
			t.Fatalf("byte limit suffix=%q: %v", suffix, err)
		}
	}
	_, _, err := scanExactQuote("a", 1, func(offset, _ int) (string, bool, error) {
		if offset == 0 {
			return "a", false, nil
		}
		return "", false, errors.New("interrupted scan")
	})
	if err == nil || !strings.Contains(err.Error(), "interrupted scan") {
		t.Fatal(err)
	}
}

// Independent oracle enumerates every possible rune start, including overlaps.
func FuzzScanExactQuote(f *testing.F) {
	f.Add("abc雪🌱déf", "c雪🌱d", uint8(3))
	f.Add("aaaa", "aaa", uint8(2))
	f.Add("abc", "absent", uint8(1))
	f.Fuzz(func(t *testing.T, text, quote string, size uint8) {
		if !utf8.ValidString(text) || !utf8.ValidString(quote) || utf8.RuneCountInString(text) > maxRebindChars || len(text) > maxRebindBytes {
			return
		}
		runes, needle := []rune(text), []rune(quote)
		if len(needle) == 0 || len(needle) > rebindWindowChars {
			return
		}
		count, want := 0, 0
		for i := 0; i+len(needle) <= len(runes); i++ {
			if string(runes[i:i+len(needle)]) == quote {
				count, want = count+1, i
			}
		}
		start, _, err := scanExactQuote(quote, int(size)+1, quoteWindows(text))
		if (err == nil) != (count == 1) || (count == 1 && start != want) {
			t.Fatalf("count=%d want=%d got=%d error=%v", count, want, start, err)
		}
	})
}

func TestRebindCitationWindowAuthority(t *testing.T) {
	card, err := Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	cite := card.Citations[0]
	text := strings.Repeat("雪", rebindWindowChars-2) + "test tail"
	sum := sha256.Sum256([]byte(text))
	digest := hex.EncodeToString(sum[:])
	selected := api.DocumentRenditionIdentity{ProfileFingerprint: strings.Repeat("b", 64), AttachmentID: strings.Repeat("c", 64), BuildID: strings.Repeat("d", 64)}
	other := api.DocumentRenditionIdentity{ProfileFingerprint: strings.Repeat("e", 64), AttachmentID: strings.Repeat("f", 64), BuildID: strings.Repeat("a", 64)}
	node := api.Node{ID: cite.NodeID, Kind: "file", Path: "/source.txt", CurrentVersionID: "00000000-0000-4000-8000-000000000004", BlobHash: strings.Repeat("b", 64)}

	for _, mutation := range []string{"", "reversed", "build", "profile", "checksum", "bytes", "source", "transport"} {
		t.Run(mutation, func(t *testing.T) {
			reads := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/nodes/42":
					reads++
					current := node
					if mutation == "source" && reads > 1 {
						current.BlobHash = strings.Repeat("e", 64)
					}
					_ = json.NewEncoder(w).Encode(current)
				case "/api/v1/documents/resolve":
					renditions := []api.DocumentRenditionIdentity{other, selected}
					if mutation == "reversed" {
						renditions[0], renditions[1] = renditions[1], renditions[0]
					}
					_ = json.NewEncoder(w).Encode(api.DocumentSummaryResolveResponse{Items: []api.DocumentSummary{{
						NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Path: node.Path, Name: "source.txt", ModifiedAt: "2026-10-27T00:00:00Z", ActiveRenditions: renditions,
					}}})
				case "/api/v1/renditions/windows":
					var req api.RenditionWindowRequest
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Error(err)
						return
					}
					if req.AttachmentID != selected.AttachmentID {
						t.Error("rendition choice depends on response order")
					}
					if mutation == "transport" && req.Offset > 0 {
						http.Error(w, "unavailable", http.StatusServiceUnavailable)
						return
					}
					part, eof, _ := quoteWindows(text)(req.Offset, req.MaxChars)
					win := api.RenditionTextWindow{
						VaultID: req.VaultID, NodeID: req.NodeID, ContentVersionID: req.ContentVersionID, AttachmentID: req.AttachmentID,
						BuildID: selected.BuildID, ProfileFingerprint: selected.ProfileFingerprint, Checksum: digest, MediaType: "text/markdown",
						Text: part, RequestedOffset: req.Offset, ActualStart: req.Offset, ActualEnd: req.Offset + len([]rune(part)),
						NextOffset: req.Offset + len([]rune(part)), EOF: eof, ResponseBytes: len(part),
					}
					if req.Offset > 0 {
						switch mutation {
						case "build":
							win.BuildID = other.BuildID
						case "profile":
							win.ProfileFingerprint = other.ProfileFingerprint
						case "checksum":
							win.Checksum = strings.Repeat("e", 64)
						case "bytes":
							win.Text = strings.Replace(win.Text, "tail", "fail", 1)
						}
					}
					_ = json.NewEncoder(w).Encode(win)
				default:
					t.Errorf("unexpected route %s", r.URL.Path)
					http.Error(w, "unexpected", http.StatusInternalServerError)
				}
			}))
			defer server.Close()
			got, err := rebindCitation(t.Context(), daemonconn.New(server.URL, "key"), cite)
			if mutation != "" && mutation != "reversed" {
				if err == nil {
					t.Fatalf("accepted %s", mutation)
				}
				return
			}
			if err != nil || got.ContentVersionID.String() != node.CurrentVersionID || got.ContentSHA256 != node.BlobHash || got.Start != rebindWindowChars-2 || got.End != rebindWindowChars+2 || got.BuildID != selected.BuildID || got.RenditionSHA256 != digest {
				t.Fatalf("wrong rebound citation: %+v %v", got, err)
			}
		})
	}

	annotated := []byte(strings.Replace(sample, "start: 0", "start: 0 # owner annotation", 1))
	c, _ := Parse(annotated)
	c.Citations[0].Start, c.Citations[0].End, c.Citations[0].ContentSHA256 = 9, 13, strings.Repeat("b", 64)
	out, err := rewriteCard(annotated, Approved, c.Hash(), "2026-10-27T00:00:00Z", nil, c.Citations)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := Parse(out); err != nil || got.Hash() != c.Hash() || got.Effective(nil).State != Approved || !strings.Contains(string(out), "# owner annotation") {
		t.Fatalf("lost rebound content or annotation: %s %v", out, err)
	}
}
