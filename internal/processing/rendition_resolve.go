package processing

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/packstore"
)

var ErrInvalidResolution = errors.New("provide a node and version or a SHA-256 and size, with a valid page")

// ErrResolutionChanged means files matching the selector kept changing while
// a page was read. Retrying the same request reads a fresh page.
var ErrResolutionChanged = errors.New("matching documents changed while the page was read; retry the request")

// errSelectionShifted marks a page whose selected versions were not all
// found, so offsets after it no longer line up.
var errSelectionShifted = errors.New("selected versions changed")

const resolutionAttempts = 3

type ResolveRenditionsRequest struct {
	Profile          string `json:"profile" minLength:"1" maxLength:"128"`
	NodeID           int64  `json:"node_id,omitzero" minimum:"1"`
	ContentVersionID string `json:"content_version_id,omitzero" format:"uuid"`
	SHA256           string `json:"sha256,omitzero" pattern:"^[0-9a-f]{64}$"`
	Size             *int64 `json:"size,omitzero" minimum:"0"`
	Limit            int    `json:"limit,omitzero" minimum:"1" maximum:"100" default:"20"`
	Offset           int    `json:"offset,omitzero" minimum:"0"`
	// LinkBase, when set, adds a web link to each ready item. Callers set it
	// themselves; it is never read from a request body.
	LinkBase string `json:"-"`
}

type RenditionResolution struct {
	NodeID           int64                  `json:"node_id"`
	ContentVersionID string                 `json:"content_version_id"`
	ContentSHA256    string                 `json:"content_sha256"`
	Size             int64                  `json:"size"`
	State            string                 `json:"state" enum:"ready,processing,missing,stale"`
	Reference        *EvidenceWindowRequest `json:"reference,omitzero"`
	Completeness     string                 `json:"completeness,omitzero"`
	Warnings         []string               `json:"warnings,omitzero"`
	Link             string                 `json:"link,omitzero"`
}

type RenditionResolutionPage struct {
	Items  []RenditionResolution `json:"items"`
	Total  int                   `json:"total"`
	Limit  int                   `json:"limit"`
	Offset int                   `json:"offset"`
	// NextOffset is where to continue when the page holds fewer items than
	// the selector matches.
	NextOffset *int `json:"next_offset,omitzero"`
}

const (
	// A page stops growing once its encoded items pass this size, so the
	// caller continues at offset+len(items). A page always holds one item.
	resolutionPageBytes = 2 << 20
	// Matches load a few versions at a time, since each can carry megabytes
	// of warnings.
	resolutionChunk = 4
	// A longer link is left out; the reference still opens the document.
	maxResolutionLinkBytes = 16 << 10
)

// ResolveRenditions reads catalog metadata without scheduling work or opening blobs.
func (service *Service) ResolveRenditions(ctx context.Context, q ResolveRenditionsRequest) (RenditionResolutionPage, error) {
	for range resolutionAttempts {
		page, err := service.resolveRenditionsPage(ctx, q)
		if errors.Is(err, errSelectionShifted) {
			continue
		}
		if err == nil {
			if next := page.Offset + len(page.Items); next < page.Total {
				page.NextOffset = &next
			}
		}
		return page, err
	}
	return RenditionResolutionPage{Items: []RenditionResolution{}, Limit: q.Limit, Offset: q.Offset}, ErrResolutionChanged
}

func (service *Service) resolveRenditionsPage(ctx context.Context, q ResolveRenditionsRequest) (RenditionResolutionPage, error) {
	if q.Limit == 0 {
		q.Limit = 20
	}
	page := RenditionResolutionPage{Items: []RenditionResolution{}, Limit: q.Limit, Offset: q.Offset}
	if q.Limit < 1 || q.Limit > 100 || q.Offset < 0 {
		return page, ErrInvalidResolution
	}
	profile, ok := service.profiles[q.Profile]
	if !ok || profile.hasFaces() || profile.portable.Rendition == nil || profileRenditionInput(profile) != document.RenditionInputOriginalFile {
		return page, ErrProfileNotConfigured
	}
	ids, err := service.selectResolutionIDs(ctx, q, &page)
	if err != nil {
		return page, err
	}
	if len(ids) == 0 {
		return page, nil
	}
	selected := ids
	if err := service.readResolutionItems(ctx, q, profile.record, ids, &page); err != nil {
		return page, err
	}
	if q.SHA256 == "" {
		return page, nil
	}
	// Selecting the same page again shows whether a version was replaced,
	// removed, or revoked while the items were read.
	var again RenditionResolutionPage
	reselected, err := service.selectResolutionIDs(ctx, q, &again)
	if err != nil {
		return page, err
	}
	if again.Total != page.Total || !slices.Equal(reselected, selected) {
		return page, errSelectionShifted
	}
	return page, nil
}

// readResolutionItems appends one item per selected version, a few versions
// at a time, until the page is full.
func (service *Service) readResolutionItems(ctx context.Context, q ResolveRenditionsRequest, p store.ProcessingProfileRecord, ids []string, page *RenditionResolutionPage) error {
	used := 0
	for len(ids) > 0 {
		n := min(len(ids), resolutionChunk)
		matches, err := service.catalog.CompatibleRenditions(ctx, ids[:n], service.principal, p.RenditionRequestFingerprint, p.EvidenceLexicalFingerprint)
		if err != nil {
			return err
		}
		ids = ids[n:]
		// A selected version missing or replaced here left the selection
		// after it was picked, so the offsets after this page have moved.
		if q.SHA256 != "" && (len(matches) != n || slices.ContainsFunc(matches, func(m store.CompatibleRendition) bool { return !m.Current })) {
			return errSelectionShifted
		}
		for _, m := range matches {
			if q.SHA256 == "" {
				if m.NodeID != q.NodeID {
					return nil
				}
				page.Total = 1
				if q.Offset > 0 {
					return nil
				}
			}
			item, err := service.resolveMatch(ctx, m)
			if err != nil {
				return err
			}
			if item.Reference != nil && q.LinkBase != "" {
				if link := fmt.Sprintf("%s#node=%d&version=%s&rendition=%s", q.LinkBase, item.NodeID, item.ContentVersionID, item.Reference.RenditionAttachmentID); len(link) <= maxResolutionLinkBytes {
					item.Link = link
				}
			}
			encoded, err := json.Marshal(item)
			if err != nil {
				return err
			}
			if len(page.Items) > 0 && used+len(encoded)+1 > resolutionPageBytes {
				return nil
			}
			used += len(encoded) + 1
			page.Items = append(page.Items, item)
		}
	}
	return nil
}

// selectResolutionIDs picks the versions on the requested page and records
// how many match the selector.
func (service *Service) selectResolutionIDs(ctx context.Context, q ResolveRenditionsRequest, page *RenditionResolutionPage) ([]string, error) {
	if q.SHA256 == "" {
		if q.NodeID < 1 || q.ContentVersionID == "" || q.Size != nil {
			return nil, ErrInvalidResolution
		}
		return []string{q.ContentVersionID}, nil
	}
	if _, err := packstore.ParseHash(q.SHA256); err != nil || q.Size == nil || *q.Size < 0 || q.NodeID != 0 || q.ContentVersionID != "" {
		return nil, ErrInvalidResolution
	}
	refs, total, err := service.catalog.ContentReferencesByHash(ctx, q.SHA256, q.Limit, q.Offset, store.ContentReferenceOptions{LiveCurrent: true, Size: q.Size, VisibleToPrincipal: service.principal})
	if err != nil {
		return nil, err
	}
	page.Total = total
	ids := make([]string, 0, len(refs))
	for _, ref := range refs {
		ids = append(ids, ref.Version.ID)
	}
	return ids, nil
}

// resolveMatch reports a replaced version as stale, so the caller reselects
// the source instead of reading a rendition of earlier bytes.
func (service *Service) resolveMatch(ctx context.Context, m store.CompatibleRendition) (RenditionResolution, error) {
	item := RenditionResolution{NodeID: m.NodeID, ContentVersionID: m.VersionID, ContentSHA256: m.ContentSHA256, Size: m.Size, State: "missing"}
	if !m.Current {
		item.State = "stale"
	} else if m.AttachmentID != "" {
		err := service.checkRenditionInput(ctx, m.VersionID, m.BuildID)
		if errors.Is(err, store.ErrNotFound) {
			// A version revoked since it was selected is absent, not
			// missing; the next attempt selects without it.
			visible, visibleErr := service.catalog.ContentVersionVisible(ctx, m.VersionID, service.principal)
			if visibleErr != nil {
				return item, visibleErr
			}
			if !visible {
				return item, errSelectionShifted
			}
		}
		if err == nil {
			item.State = "ready"
			item.Reference = &EvidenceWindowRequest{
				VaultUID: service.catalog.VaultID(), NodeID: m.NodeID,
				ContentVersionID: m.VersionID, ContentSHA256: m.ContentSHA256,
				RenditionAttachmentID: m.AttachmentID, BuildID: m.BuildID, RenditionSHA256: m.MarkdownSHA256,
			}
			item.Completeness, item.Warnings = m.Completeness, m.Warnings
		} else if !errors.Is(err, store.ErrNotFound) {
			return item, err
		}
	} else if m.Processing {
		item.State = "processing"
	}
	return item, nil
}
