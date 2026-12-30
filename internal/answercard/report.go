package answercard

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"mime"
	"path"
	"strings"
	"time"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/querystore"
)

const (
	MaxFiles         = 2000
	MaxDownloadBytes = 32 << 20
)

var (
	ErrCardLimit              = errors.New("card_limit")
	errDocumentListingStalled = errors.New("Document listing stalled.") //nolint:revive,staticcheck // Printed verbatim to CLI users.
	maxFiles                  = MaxFiles
	maxDownloadBytes          = MaxDownloadBytes
)

type ReportItem struct {
	Path           string        `json:"path"`
	NodeID         int64         `json:"node_id"`
	State          string        `json:"state"`
	Reason         string        `json:"reason,omitempty"`
	Citation       *int          `json:"citation,omitempty"`
	CitationIssues []Observation `json:"citation_issues,omitempty"`
}

type Report struct {
	Items []ReportItem `json:"items"`
}

// Check reports cards under root. Any failed read aborts the report; only a
// daemon's explicit not-found response is treated as deletion or pruning.
func Check(ctx context.Context, c *daemonconn.Connection, root string, deep bool) (Report, error) {
	return check(ctx, c, root, deep, false)
}

// CheckRun records newly observed stale states using a revision precondition.
func CheckRun(ctx context.Context, c *daemonconn.Connection, root string, deep bool) (Report, error) {
	return check(ctx, c, root, deep, true)
}

func shouldLatch(card Card, state Result) bool {
	return card.State == Approved && card.Effective(nil).State == Approved && state.State == Stale
}

// NormalizeRoot normalizes a card folder prefix using the store catalog rules.
func NormalizeRoot(root string) (string, error) {
	if root == "" {
		root = "/answer-cards"
	}
	normalized, err := querystore.NormalizeDocumentCatalogQuery(querystore.DocumentCatalogQuery{PathPrefix: root})
	if err != nil {
		return "", err
	}
	return normalized.PathPrefix, nil
}

// UnderRoot reports whether p is a clean path strictly inside root.
func UnderRoot(p, root string) bool {
	return strings.HasPrefix(p, strings.TrimSuffix(root, "/")+"/") && path.Clean(p) == p
}

func isCardMediaType(raw string) bool {
	mediaType, _, err := mime.ParseMediaType(raw)
	return err == nil && (mediaType == "text/markdown" || mediaType == "text/plain")
}

func sameVault(card Card, vaultID string) bool {
	for _, cite := range card.Citations {
		if cite.VaultUID.String() != vaultID {
			return false
		}
	}
	return true
}

func readVersionBytes(ctx context.Context, c *daemonconn.Connection, versionID string, expectedSize int64, expectedHash string) ([]byte, error) {
	stream, err := c.VersionContent(ctx, versionID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stream.Close() }()
	if stream.VersionID != versionID || stream.Size != expectedSize || (expectedHash != "" && stream.BlobHash != expectedHash) {
		return nil, errors.New("card content identity changed")
	}
	var buf bytes.Buffer
	if _, err := stream.CopyVerified(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func walkDocuments(ctx context.Context, c *daemonconn.Connection, root string, verifyUnderRoot bool, visit func(api.DocumentSummary) error) error {
	query := api.DocumentQuery{PathPrefix: root, PageSize: 250}
	count := 0
	cursors := map[string]bool{}
	for {
		page, err := c.ListDocuments(ctx, query)
		if err != nil {
			return err
		}
		if len(page.Items) == 0 && page.NextCursor != "" {
			return errDocumentListingStalled
		}
		for _, item := range page.Items {
			count++
			if count > maxFiles {
				return fmt.Errorf("%w: too many files", ErrCardLimit)
			}
			if verifyUnderRoot && !UnderRoot(item.Path, root) {
				return errors.New("card discovery outside root")
			}
			if err := visit(item); err != nil {
				return err
			}
		}
		if page.NextCursor == "" {
			return nil
		}
		if cursors[page.NextCursor] {
			return errDocumentListingStalled
		}
		cursors[page.NextCursor] = true
		query.Cursor = page.NextCursor
	}
}

func check(ctx context.Context, c *daemonconn.Connection, root string, deep, run bool) (Report, error) {
	report := Report{Items: []ReportItem{}}
	info, err := c.API().VaultInfo(ctx)
	if err != nil {
		return Report{}, err
	}
	total := int64(0)
	err = walkDocuments(ctx, c, root, false, func(item api.DocumentSummary) error {
		row := ReportItem{Path: item.Path, NodeID: item.NodeID, State: "not_a_card"}
		if !isCardMediaType(item.MediaType) {
			report.Items = append(report.Items, row)
			return nil
		}
		if item.Size > MaxBytes {
			row.State = "invalid"
			row.Reason = "oversized"
			report.Items = append(report.Items, row)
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
			report.Items = append(report.Items, row)
			return nil
		case parseErr != nil:
			row.State = "invalid"
			row.Reason = parseErr.Error()
			report.Items = append(report.Items, row)
		case !sameVault(card, info.VaultID):
			row.State = "invalid"
			row.Reason = "citation belongs to another vault"
			report.Items = append(report.Items, row)
		default:
			state := card.Effective(nil)
			if state.State == Approved || deep {
				observations, err := observe(ctx, c, card, deep)
				if err != nil {
					return fmt.Errorf("checking card %s: %w", item.Path, err)
				}
				if deep {
					row.CitationIssues = observations
				}
				state = card.Effective(observations)
			}
			if run && shouldLatch(card, state) {
				skipReason, err := latchStale(ctx, c, item, card, data, state)
				if err != nil {
					return err
				}
				if skipReason != "" {
					row.State = string(state.State)
					row.Reason = skipReason
					report.Items = append(report.Items, row)
					return nil
				}
			}
			row.State = string(state.State)
			row.Reason = state.Reason
			if state.State == Stale {
				index := state.Citation
				row.Citation = &index
			}
			report.Items = append(report.Items, row)
		}
		return nil
	})
	if err != nil {
		return Report{}, err
	}
	return report, nil
}

func latchStale(ctx context.Context, c *daemonconn.Connection, item api.DocumentSummary, card Card, data []byte, state Result) (string, error) {
	node, err := c.API().GetNode(ctx, &apiclient.GetNodeRequestOptions{PathParams: &apiclient.GetNodePath{ID: item.NodeID}})
	if err != nil {
		if code, _ := daemonconn.ProblemCode(err); code == "not_found" {
			return "stale_revision", nil
		}
		return "", err
	}
	if node.ID != item.NodeID || node.Path != item.Path || node.TrashedAt != "" || node.CurrentVersionID != item.ContentVersionID {
		return "stale_revision", nil
	}
	stale := &StaleInfo{Reason: state.Reason, Citation: state.Citation, ObservedAt: time.Now().UTC().Format(time.RFC3339)}
	out, err := rewriteCard(data, Stale, card.ApprovedHash, card.ApprovedAt, stale, nil)
	switch {
	case errors.Is(err, errUnsafeRewrite):
		return "rewrite_unsupported", nil
	case errors.Is(err, errRewriteTooLarge):
		return "rewrite_too_large", nil
	case err != nil:
		return "", err
	}
	if err := writeCard(ctx, c, *node, out); err != nil {
		if code, _ := daemonconn.ProblemCode(err); errors.Is(err, corestore.ErrStaleRevision) || code == "not_found" {
			return "stale_revision", nil
		}
		return "", err
	}
	return "", nil
}

func observe(ctx context.Context, c *daemonconn.Connection, card Card, deep bool) ([]Observation, error) {
	var result []Observation
	for i, citation := range card.Citations {
		node, err := c.API().GetNode(ctx, &apiclient.GetNodeRequestOptions{PathParams: &apiclient.GetNodePath{ID: citation.NodeID}})
		if err != nil {
			if code, _ := daemonconn.ProblemCode(err); code == "not_found" {
				result = append(result, Observation{Reason: "deleted", Citation: i})
				if deep {
					_, resolveErr := c.ResolveTextCitation(ctx, citation.TextCitation())
					if resolveErr != nil {
						if code, _ := daemonconn.ProblemCode(resolveErr); code != "citation_unavailable" && code != "invalid_citation_range" {
							return nil, resolveErr
						}
						result = append(result, Observation{Reason: "quote_unavailable", Citation: i})
					}
				}
				continue
			}
			return nil, err
		}
		if node.ID != citation.NodeID {
			return nil, errors.New("citation node identity mismatch")
		}
		reason := ""
		if node.TrashedAt != "" {
			reason = "trashed"
		} else if node.Kind != "file" {
			reason = "quote_unavailable"
		} else if node.CurrentVersionID != citation.ContentVersionID.String() {
			version, e := c.API().GetContentVersion(ctx, &apiclient.GetContentVersionRequestOptions{PathParams: &apiclient.GetContentVersionPath{VersionID: citation.ContentVersionID.String()}})
			if e != nil {
				if code, _ := daemonconn.ProblemCode(e); code == "not_found" {
					reason = "version_pruned"
				} else {
					return nil, e
				}
			} else if version.ID != citation.ContentVersionID.String() {
				return nil, errors.New("citation version identity mismatch")
			} else if version.NodeID != citation.NodeID {
				reason = "quote_unavailable"
			} else {
				reason = "new_version"
			}
		} else if node.BlobHash != citation.ContentSHA256 {
			reason = "quote_unavailable"
		}
		if reason != "" {
			result = append(result, Observation{Reason: reason, Citation: i})
		}
		if deep {
			resolved, e := c.ResolveTextCitation(ctx, citation.TextCitation())
			if e != nil {
				if code, _ := daemonconn.ProblemCode(e); code == "citation_unavailable" || code == "invalid_citation_range" {
					result = append(result, Observation{Reason: "quote_unavailable", Citation: i})
				} else {
					return nil, e
				}
			} else if resolved.Text != citation.Quote {
				result = append(result, Observation{Reason: "quote_mismatch", Citation: i})
			}
		}
	}
	return deduplicateObservations(result), nil
}

func deduplicateObservations(observations []Observation) []Observation {
	type key struct {
		citation int
		reason   string
	}
	seen := make(map[key]struct{}, len(observations))
	unique := observations[:0]
	for _, observation := range observations {
		observationKey := key{citation: observation.Citation, reason: observation.Reason}
		if _, ok := seen[observationKey]; ok {
			continue
		}
		seen[observationKey] = struct{}{}
		unique = append(unique, observation)
	}
	return unique
}
