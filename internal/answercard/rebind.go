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
	"uuid"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
)

const rebindWindowChars = 16_000

var (
	errMissingQuote = errors.New("rebind_refused: missing quote")
	maxRebindChars  = 1 << 20
	maxRebindBytes  = 4 << 20
)

// scanExactQuote scans to EOF, carrying partial matches across window boundaries.
// KMP's fallback also counts overlapping occurrences without buffering the text.
func scanExactQuote(quote string, windowChars int, read func(int, int) (string, bool, error)) (int, string, error) {
	needle := []rune(quote)
	if !utf8.ValidString(quote) || len(needle) == 0 {
		return 0, "", errors.New("rebind_refused: empty or invalid quote")
	}
	if len(needle) > rebindWindowChars || windowChars < 1 || windowChars > rebindWindowChars {
		return 0, "", errors.New("rebind_refused: oversized quote or window")
	}
	fallback := make([]int, len(needle))
	for i, j := 1, 0; i < len(needle); i++ {
		for j > 0 && needle[i] != needle[j] {
			j = fallback[j-1]
		}
		if needle[i] == needle[j] {
			j++
		}
		fallback[i] = j
	}
	hash := sha256.New()
	offset, bytesRead, matched, count, start := 0, 0, 0, 0, 0
	for {
		text, eof, err := read(offset, windowChars)
		if err != nil {
			return 0, "", err
		}
		chars := utf8.RuneCountInString(text)
		if !utf8.ValidString(text) || chars > windowChars || (!eof && chars != windowChars) {
			return 0, "", errors.New("rebind_refused: invalid rendition window")
		}
		if chars > maxRebindChars-offset || len(text) > maxRebindBytes-bytesRead {
			return 0, "", errors.New("rebind_refused: oversized rendition")
		}
		_, _ = hash.Write([]byte(text))
		bytesRead += len(text)
		for _, r := range text {
			for matched > 0 && r != needle[matched] {
				matched = fallback[matched-1]
			}
			if r == needle[matched] {
				matched++
			}
			offset++
			if matched == len(needle) {
				start = offset - len(needle)
				count = min(count+1, 2)
				matched = fallback[matched-1]
			}
		}
		if eof {
			break
		}
		if offset == maxRebindChars || bytesRead == maxRebindBytes {
			return 0, "", errors.New("rebind_refused: oversized rendition")
		}
	}
	if count == 0 {
		return 0, "", errMissingQuote
	}
	if count != 1 {
		return 0, "", errors.New("rebind_refused: ambiguous quote")
	}
	return start, hex.EncodeToString(hash.Sum(nil)), nil
}

func rebindCitation(ctx context.Context, c *daemonconn.Connection, citation Citation) (Citation, error) {
	if citation.Quote == "" {
		return Citation{}, errors.New("rebind_refused: empty saved quote; edit the citation manually")
	}
	source, err := rebindSource(ctx, c, citation.NodeID)
	if err != nil {
		return Citation{}, err
	}
	summaries, err := c.ResolveDocumentSummaries(ctx, api.DocumentSummaryResolveRequest{
		Identities: []api.DocumentIdentity{{NodeID: source.ID, ContentVersionID: source.CurrentVersionID, Path: source.Path}},
	})
	if err != nil {
		return Citation{}, err
	}
	if len(summaries) == 0 || len(summaries[0].ActiveRenditions) == 0 {
		return Citation{}, errors.New("rebind_refused: current rendition unavailable; edit the citation manually")
	}
	renditions := summaries[0].ActiveRenditions
	slices.SortFunc(renditions, func(a, b api.DocumentRenditionIdentity) int {
		return cmp.Or(
			strings.Compare(a.ProfileFingerprint, b.ProfileFingerprint),
			strings.Compare(a.AttachmentID, b.AttachmentID),
			strings.Compare(a.BuildID, b.BuildID),
		)
	})
	for _, selected := range renditions {
		rebound, err := rebindRendition(ctx, c, citation, source, selected)
		if !errors.Is(err, errMissingQuote) {
			return rebound, err
		}
	}
	return Citation{}, errMissingQuote
}

func rebindRendition(ctx context.Context, c *daemonconn.Connection, citation Citation, source api.Node, selected api.DocumentRenditionIdentity) (Citation, error) {
	checksum := ""
	start, digest, err := scanExactQuote(citation.Quote, rebindWindowChars, func(offset, maxChars int) (string, bool, error) {
		window, err := c.RenditionTextWindow(ctx, api.RenditionWindowRequest{
			VaultID: citation.VaultUID.String(), NodeID: source.ID, ContentVersionID: source.CurrentVersionID,
			AttachmentID: selected.AttachmentID, Offset: offset, MaxChars: maxChars,
		})
		if err != nil {
			return "", false, err
		}
		if window.BuildID != selected.BuildID || window.ProfileFingerprint != selected.ProfileFingerprint || (checksum != "" && window.Checksum != checksum) {
			return "", false, errors.New("rebind_refused: rendition identity changed while scanning")
		}
		checksum = window.Checksum
		return window.Text, window.EOF, nil
	})
	if err != nil {
		return Citation{}, err
	}
	if digest != checksum {
		return Citation{}, errors.New("rebind_refused: rendition checksum mismatch")
	}
	current, err := rebindSource(ctx, c, source.ID)
	if err != nil {
		return Citation{}, err
	}
	if current.CurrentVersionID != source.CurrentVersionID || current.BlobHash != source.BlobHash {
		return Citation{}, errors.New("citation_not_current: source changed while rebinding")
	}
	version, err := uuid.Parse(source.CurrentVersionID)
	if err != nil {
		return Citation{}, fmt.Errorf("parsing current source version: %w", err)
	}
	citation.ContentVersionID = version
	citation.ContentSHA256 = source.BlobHash
	citation.RenditionAttachmentID = selected.AttachmentID
	citation.BuildID = selected.BuildID
	citation.RenditionSHA256 = checksum
	citation.Start = start
	citation.End = start + utf8.RuneCountInString(citation.Quote)
	if err := document.ValidateTextCitation(citation.TextCitation()); err != nil {
		return Citation{}, err
	}
	return citation, nil
}

func rebindSource(ctx context.Context, c *daemonconn.Connection, id int64) (api.Node, error) {
	node, err := c.API().GetNode(ctx, &apiclient.GetNodeRequestOptions{PathParams: &apiclient.GetNodePath{ID: id}})
	if err != nil {
		if code, _ := daemonconn.ProblemCode(err); code == "not_found" {
			return api.Node{}, errors.New("citation_not_current: source deleted")
		}
		return api.Node{}, err
	}
	if node.ID != id || node.Kind != "file" || node.TrashedAt != "" {
		return api.Node{}, errors.New("citation_not_current: source is not a live file")
	}
	return *node, nil
}
