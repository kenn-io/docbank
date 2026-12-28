package processing

import (
	"context"
	"encoding/json/v2"
	"errors"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/kit/packstore"
)

var ErrInvalidResolution = errors.New("provide a node and version or a SHA-256 and size, with a valid page")

type ResolveRenditionsRequest struct {
	Profile          string `json:"profile" minLength:"1" maxLength:"128"`
	NodeID           int64  `json:"node_id,omitzero" minimum:"1"`
	ContentVersionID string `json:"content_version_id,omitzero" format:"uuid"`
	SHA256           string `json:"sha256,omitzero" pattern:"^[0-9a-f]{64}$"`
	Size             *int64 `json:"size,omitzero" minimum:"0"`
	Limit            int    `json:"limit,omitzero" minimum:"1" maximum:"100"`
	AfterNodeID      int64  `json:"after_node_id,omitzero" minimum:"0"`
}

type RenditionReference struct {
	VaultUID              string `json:"vault_uid" format:"uuid"`
	NodeID                int64  `json:"node_id" minimum:"1"`
	ContentVersionID      string `json:"content_version_id" format:"uuid"`
	ContentSHA256         string `json:"content_sha256" pattern:"^[0-9a-f]{64}$"`
	RenditionAttachmentID string `json:"rendition_attachment_id" pattern:"^[0-9a-f]{64}$"`
	BuildID               string `json:"build_id" pattern:"^[0-9a-f]{64}$"`
	RenditionSHA256       string `json:"rendition_sha256" pattern:"^[0-9a-f]{64}$"`
}

type RenditionResolution struct {
	Warnings         []string            `json:"warnings,omitzero"`
	NodeID           int64               `json:"node_id"`
	ContentVersionID string              `json:"content_version_id"`
	ContentSHA256    string              `json:"content_sha256"`
	Size             int64               `json:"size"`
	State            string              `json:"state" enum:"ready,processing,missing,stale"`
	Reference        *RenditionReference `json:"reference,omitzero"`
	Completeness     string              `json:"completeness,omitzero" enum:"complete,partial,degraded_provenance"`
}

type RenditionResolutionPage struct {
	Items           []RenditionResolution `json:"items"`
	NextAfterNodeID *int64                `json:"next_after_node_id,omitzero"`
}

// ResolveRenditions reads catalog metadata without scheduling work or opening blobs.
func (service *Service) ResolveRenditions(ctx context.Context, q ResolveRenditionsRequest) (RenditionResolutionPage, error) {
	page := RenditionResolutionPage{Items: []RenditionResolution{}}
	if q.Limit < 0 || q.Limit > 100 || q.AfterNodeID < 0 {
		return page, ErrInvalidResolution
	}
	if q.SHA256 == "" {
		if q.NodeID < 1 || q.ContentVersionID == "" || q.Size != nil || q.Limit != 0 || q.AfterNodeID != 0 {
			return page, ErrInvalidResolution
		}
	} else if _, err := packstore.ParseHash(q.SHA256); err != nil || q.Size == nil || *q.Size < 0 || q.NodeID != 0 || q.ContentVersionID != "" {
		return page, ErrInvalidResolution
	}
	if q.Limit == 0 {
		q.Limit = 20
	}
	profile, ok := service.profiles[q.Profile]
	if !ok || profile.hasFaces() || profile.portable.Rendition == nil || profileRenditionInput(profile) != document.RenditionInputOriginalFile {
		return page, ErrProfileNotConfigured
	}
	rows, more, err := service.catalog.CompatibleRenditions(ctx, processingstore.CompatibleRenditionsQuery{NodeID: q.NodeID, VersionID: q.ContentVersionID, SHA256: q.SHA256, Size: q.Size, Limit: q.Limit, AfterNodeID: q.AfterNodeID}, service.principal, profile.record)
	if err != nil {
		return page, err
	}
	for _, m := range rows {
		item := RenditionResolution{NodeID: m.NodeID, ContentVersionID: m.VersionID, ContentSHA256: m.ContentSHA256, Size: m.Size, State: "missing"}
		switch {
		case !m.Current:
			item.State = "stale"
		case m.AttachmentID != "":
			item.State, item.Completeness = "ready", m.Completeness
			item.Warnings = resolutionWarnings(m.Warnings)
			item.Reference = &RenditionReference{VaultUID: service.catalog.VaultID(), NodeID: m.NodeID, ContentVersionID: m.VersionID, ContentSHA256: m.ContentSHA256, RenditionAttachmentID: m.AttachmentID, BuildID: m.BuildID, RenditionSHA256: m.MarkdownSHA256}
		case m.Processing:
			item.State = "processing"
		}
		page.Items = append(page.Items, item)
	}
	if more {
		page.NextAfterNodeID = &page.Items[len(page.Items)-1].NodeID
	}
	return page, nil
}

// Keep 100 ready items below both the daemon cap and MCP's duplicated
// structured/text response cap, including JSON escaping of the text copy.
func resolutionWarnings(warnings []string) []string {
	const maxWarningsBytes = 2048
	const marker = "warnings_truncated"
	size := len(`[]`) + len(`,"warnings_truncated"`)
	for i, warning := range warnings {
		encoded, _ := json.Marshal(warning) //nolint:errchkjson // only the length counts here
		size += len(encoded) + 1
		if size > maxWarningsBytes {
			return append(append([]string{}, warnings[:i]...), marker)
		}
	}
	return warnings
}
