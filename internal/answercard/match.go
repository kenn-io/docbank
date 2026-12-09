package answercard

import (
	"cmp"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
)

const (
	maxCachedVersions     = 4096
	maxCacheBytes         = 8 << 20
	MaxMatchResponseBytes = 512 << 10
)

type CardIdentity struct {
	NodeID           int64  `json:"node_id"`
	ContentVersionID string `json:"content_version_id"`
	Path             string `json:"path"`
}

type MatchItem struct {
	Card            CardIdentity `json:"card"`
	Question        string       `json:"question"`
	MatchedPhrasing string       `json:"matched_phrasing"`
	Score           float64      `json:"score"`
	Answer          string       `json:"answer"`
	Citations       []Citation   `json:"citations"`
}

type Excluded struct {
	Stale    int `json:"stale"`
	Draft    int `json:"draft"`
	Invalid  int `json:"invalid"`
	NotACard int `json:"not_a_card"`
}

type StaleCard struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

type MatchResult struct {
	Status     string      `json:"status"`
	Matches    []MatchItem `json:"matches"`
	Excluded   Excluded    `json:"excluded"`
	StaleCards []StaleCard `json:"stale_cards"`
}

type cachedCard struct {
	key  string
	data []byte
}

// Matcher caches only verified immutable bytes, scoped by vault and version.
// Lifecycle, root membership, source identity and quotations are read live.
type Matcher struct {
	mu          sync.Mutex
	entries     map[string]*list.Element
	lru         list.List
	bytes       int
	maxVersions int // zero means maxCachedVersions
	maxBytes    int // zero means maxCacheBytes
}

func NewMatcher() *Matcher { return &Matcher{entries: map[string]*list.Element{}} }

func (m *Matcher) cached(key string) []byte {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.entries[key]; e != nil {
		m.lru.MoveToFront(e)
		return cachedCardValue(e).data
	}
	return nil
}

func (m *Matcher) remember(key string, data []byte) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.entries == nil {
		m.entries = map[string]*list.Element{}
	}
	if e := m.entries[key]; e != nil {
		m.lru.MoveToFront(e)
		return
	}
	m.entries[key] = m.lru.PushFront(cachedCard{key: key, data: data})
	m.bytes += len(data)
	maxEntries := cmp.Or(m.maxVersions, maxCachedVersions)
	byteLimit := cmp.Or(m.maxBytes, maxCacheBytes)
	for len(m.entries) > maxEntries || m.bytes > byteLimit {
		e := m.lru.Back()
		entry := cachedCardValue(e)
		delete(m.entries, entry.key)
		m.bytes -= len(entry.data)
		m.lru.Remove(e)
	}
}

func cachedCardValue(element *list.Element) cachedCard {
	entry, ok := element.Value.(cachedCard)
	if !ok {
		panic("invalid answer card cache entry")
	}
	return entry
}

// Match discovers the complete bounded catalog before returning any answers.
// Reads are sequential observations, not an atomic snapshot of the vault.
func (m *Matcher) Match(ctx context.Context, c *daemonconn.Connection, question, root string, limit int) (MatchResult, error) {
	result := MatchResult{Status: "no_match", Matches: []MatchItem{}, StaleCards: []StaleCard{}}
	if utf8.RuneCountInString(question) > 300 || !utf8.ValidString(question) || strings.TrimSpace(question) == "" {
		return MatchResult{}, errors.New("invalid question")
	}
	if limit == 0 {
		limit = 3
	}
	if limit < 1 || limit > 10 {
		return MatchResult{}, errors.New("invalid match limit")
	}
	root, err := NormalizeRoot(root)
	if err != nil {
		return MatchResult{}, fmt.Errorf("invalid card root: %w", err)
	}
	info, err := c.API().VaultInfo(ctx)
	if err != nil {
		return MatchResult{}, err
	}
	type candidate struct {
		item   api.DocumentSummary
		card   Card
		score  float64
		phrase string
		count  int
		hash   string
	}
	var candidates []candidate
	total := int64(0)
	err = walkDocuments(ctx, c, root, true, func(item api.DocumentSummary) error {
		if !isCardMediaType(item.MediaType) {
			result.Excluded.NotACard++
			return nil
		}
		if item.Size < 0 {
			return errors.New("invalid card size")
		}
		if item.Size > MaxBytes {
			result.Excluded.Invalid++
			return nil
		}
		total += item.Size
		if total > int64(maxDownloadBytes) {
			return fmt.Errorf("%w: download limit exceeded", ErrCardLimit)
		}
		key := info.VaultID + "/" + item.ContentVersionID
		data := m.cached(key)
		if data == nil {
			var err error
			data, err = readVersionBytes(ctx, c, item.ContentVersionID, item.Size, "")
			if err != nil {
				return err
			}
			m.remember(key, data)
		}
		if int64(len(data)) != item.Size {
			return errors.New("cached card size mismatch")
		}
		card, parseErr := Parse(data)
		switch {
		case errors.Is(parseErr, ErrNotCard):
			result.Excluded.NotACard++
		case parseErr != nil || !sameVault(card, info.VaultID):
			result.Excluded.Invalid++
		default:
			score, phrase, n := card.score(question)
			state := card.Effective(nil)
			switch state.State {
			case Draft:
				result.Excluded.Draft++
			case Stale:
				result.Excluded.Stale++
				if score >= MatchThreshold && len(result.StaleCards) < 10 {
					result.StaleCards = append(result.StaleCards, StaleCard{Path: item.Path, Reason: state.Reason})
				}
			case Approved:
				if score >= MatchThreshold {
					sum := sha256.Sum256(data)
					candidates = append(candidates, candidate{item, card, score, phrase, n, hex.EncodeToString(sum[:])})
				}
			default:
				result.Excluded.Invalid++
			}
		}
		return nil
	})
	if err != nil {
		return MatchResult{}, err
	}
	slices.SortFunc(candidates, func(a, b candidate) int {
		return cmp.Or(
			cmp.Compare(b.score, a.score),
			cmp.Compare(b.count, a.count),
			strings.Compare(a.item.Path, b.item.Path),
		)
	})
	for _, candidate := range candidates {
		observations, err := observe(ctx, c, candidate.card, true)
		if err != nil {
			return MatchResult{}, err
		}
		// Retained quotations can resolve after replacement. Re-read the live
		// sources after resolving them so a replacement during that read is
		// excluded before the card identity is checked.
		if len(observations) == 0 {
			observations, err = observe(ctx, c, candidate.card, false)
			if err != nil {
				return MatchResult{}, err
			}
		}
		state := candidate.card.Effective(observations)
		if state.State != Approved {
			result.Excluded.Stale++
			if len(result.StaleCards) < 10 {
				result.StaleCards = append(result.StaleCards, StaleCard{Path: candidate.item.Path, Reason: state.Reason})
			}
			continue
		}
		node, err := c.API().GetNode(ctx, &apiclient.GetNodeRequestOptions{PathParams: &apiclient.GetNodePath{ID: candidate.item.NodeID}})
		if err != nil {
			if code, _ := daemonconn.ProblemCode(err); code == "not_found" {
				result.Excluded.Draft++
				continue
			}
			return MatchResult{}, err
		}
		if node.ID != candidate.item.NodeID {
			return MatchResult{}, errors.New("card node identity mismatch")
		}
		if node.Kind != "file" || node.TrashedAt != "" || node.CurrentVersionID != candidate.item.ContentVersionID || !UnderRoot(node.Path, root) || node.Path != candidate.item.Path {
			result.Excluded.Draft++
			continue
		}
		if node.BlobHash != candidate.hash || node.Size != candidate.item.Size {
			return MatchResult{}, errors.New("card content integrity mismatch")
		}
		if len(result.Matches) < limit {
			result.Matches = append(result.Matches, MatchItem{
				Card:            CardIdentity{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Path: node.Path},
				Question:        candidate.card.Question,
				MatchedPhrasing: candidate.phrase,
				Score:           candidate.score,
				Answer:          candidate.card.Answer,
				Citations:       candidate.card.Citations,
			})
		}
	}
	if len(result.Matches) > 0 {
		result.Status = "matched"
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return MatchResult{}, err
	}
	if len(encoded) > MaxMatchResponseBytes {
		return MatchResult{}, fmt.Errorf("%w: response limit exceeded", ErrCardLimit)
	}
	return result, nil
}
