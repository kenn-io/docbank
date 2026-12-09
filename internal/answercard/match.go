package answercard

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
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

// Match discovers the complete bounded catalog before returning any answers.
// Reads are sequential observations, not an atomic snapshot of the vault.
func Match(ctx context.Context, c *daemonconn.Connection, question, root string, limit int) (MatchResult, error) {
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
		data, err := readVersionBytes(ctx, c, item.ContentVersionID, item.Size, "")
		if err != nil {
			return err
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
		if len(result.Matches) >= limit {
			break
		}
		observations, err := verifyCandidateSources(ctx, c, candidate.card)
		if err != nil {
			return MatchResult{}, err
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
				continue
			}
			return MatchResult{}, err
		}
		if node.ID != candidate.item.NodeID {
			return MatchResult{}, errors.New("card node identity mismatch")
		}
		if node.Kind != "file" || node.TrashedAt != "" || node.CurrentVersionID != candidate.item.ContentVersionID || !UnderRoot(node.Path, root) || node.Path != candidate.item.Path {
			continue
		}
		if node.BlobHash != candidate.hash || node.Size != candidate.item.Size {
			return MatchResult{}, errors.New("card content integrity mismatch")
		}
		result.Matches = append(result.Matches, MatchItem{
			Card:            CardIdentity{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Path: node.Path},
			Question:        candidate.card.Question,
			MatchedPhrasing: candidate.phrase,
			Score:           candidate.score,
			Answer:          candidate.card.Answer,
			Citations:       candidate.card.Citations,
		})
	}
	if len(result.Matches) > 0 {
		result.Status = "matched"
	}
	return result, nil
}

// verifyCandidateSources resolves retained quotations first and then reads
// live source nodes once so a source replacement during quote resolution is
// caught without issuing a second node read per citation.
func verifyCandidateSources(ctx context.Context, c *daemonconn.Connection, card Card) ([]Observation, error) {
	var quoteObs []Observation
	for i, citation := range card.Citations {
		resolved, err := c.ResolveTextCitation(ctx, citation.TextCitation())
		if err != nil {
			if code, _ := daemonconn.ProblemCode(err); code == "citation_unavailable" || code == "invalid_citation_range" {
				quoteObs = append(quoteObs, Observation{Reason: "quote_unavailable", Citation: i})
				continue
			}
			return nil, err
		}
		if resolved.Text != citation.Quote {
			quoteObs = append(quoteObs, Observation{Reason: "quote_mismatch", Citation: i})
		}
	}
	liveObs, err := observe(ctx, c, card, false)
	if err != nil {
		return nil, err
	}
	return deduplicateObservations(append(liveObs, quoteObs...)), nil
}
