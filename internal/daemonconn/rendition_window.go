package daemonconn

import (
	"net/http"

	"context"
	"encoding/json/v2"
	"errors"
	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"go.kenn.io/docbank/internal/apiclient"
	"io"
	"unicode/utf8"

	"go.kenn.io/docbank/internal/api"
)

const (
	maxRenditionWindowResponseBytes     = 1 << 20
	maxRenditionResolutionResponseBytes = 4 << 20
	maxRenditionOffset                  = 1<<31 - 1
)

func (c *Connection) RenditionTextWindow(
	ctx context.Context, request api.RenditionWindowRequest,
) (api.RenditionTextWindow, error) {
	if !validUUIDv4(request.VaultID) || request.NodeID < 1 ||
		!validUUIDv4(request.ContentVersionID) || !validSHA256Hex(request.AttachmentID) ||
		request.Offset < 0 || request.Offset > maxRenditionOffset ||
		request.MaxChars < 1 || request.MaxChars > 16_000 {
		return api.RenditionTextWindow{}, errors.New("rendition window request is invalid")
	}
	var responseHTTP *http.Response
	_, err := c.apiWithResponse(&responseHTTP).ReadDocumentRenditionWindow(runtime.WithStreamingResponse(ctx), &apiclient.ReadDocumentRenditionWindowRequestOptions{Body: &request})
	if err != nil {
		return api.RenditionTextWindow{}, err
	}
	defer func() { _ = responseHTTP.Body.Close() }()
	encoded, err := io.ReadAll(io.LimitReader(responseHTTP.Body, maxRenditionWindowResponseBytes+1))
	if err != nil {
		return api.RenditionTextWindow{}, errors.New("reading rendition window response")
	}
	if len(encoded) > maxRenditionWindowResponseBytes {
		return api.RenditionTextWindow{}, errors.New("rendition window response is too large")
	}
	var transport struct {
		api.RenditionTextWindow

		Schema string `json:"$schema,omitzero"`
	}
	if err := json.Unmarshal(encoded, &transport, json.RejectUnknownMembers(true)); err != nil {
		return api.RenditionTextWindow{}, errors.New("rendition window response is invalid")
	}
	result := transport.RenditionTextWindow
	if err := validateRenditionTextWindow(request, result); err != nil {
		return api.RenditionTextWindow{}, err
	}

	return result, nil
}

func validateRenditionTextWindow(request api.RenditionWindowRequest, result api.RenditionTextWindow) error {
	runeCount := utf8.RuneCountInString(result.Text)
	if request.Offset < 0 || request.Offset > maxRenditionOffset ||
		result.RequestedOffset < 0 || result.RequestedOffset > maxRenditionOffset ||
		result.ActualStart < 0 || result.ActualStart > maxRenditionOffset ||
		result.ActualEnd < 0 || result.ActualEnd > maxRenditionOffset ||
		result.NextOffset < 0 || result.NextOffset > maxRenditionOffset ||
		result.ResponseBytes < 0 || result.ResponseBytes > maxRenditionWindowResponseBytes ||
		runeCount > request.MaxChars || runeCount > maxRenditionOffset-request.Offset {
		return errors.New("rendition window response does not bind its requested authority")
	}
	expectedEnd := request.Offset + runeCount
	if result.VaultID != request.VaultID || result.NodeID != request.NodeID ||
		result.ContentVersionID != request.ContentVersionID || result.AttachmentID != request.AttachmentID ||
		!validSHA256Hex(result.BuildID) || !validSHA256Hex(result.ProfileFingerprint) ||
		!validSHA256Hex(result.Checksum) || result.MediaType != "text/markdown" || !utf8.ValidString(result.Text) ||
		result.RequestedOffset != request.Offset || result.ActualStart != request.Offset ||
		result.ActualEnd != expectedEnd ||
		result.NextOffset != result.ActualEnd || result.ResponseBytes != len(result.Text) ||
		(!result.EOF && runeCount != request.MaxChars) {
		return errors.New("rendition window response does not bind its requested authority")
	}
	return nil
}

func (c *Connection) ResolveRenditions(ctx context.Context, q api.ResolveRenditionsRequest) (api.RenditionResolutionPage, error) {
	if q.Limit == 0 {
		q.Limit = 20
	}
	var response *http.Response
	_, err := c.apiWithResponse(&response).ResolveRenditions(runtime.WithStreamingResponse(ctx), &apiclient.ResolveRenditionsRequestOptions{Body: &q})
	if err != nil {
		return api.RenditionResolutionPage{}, err
	}
	defer func() { _ = response.Body.Close() }()
	var transport struct {
		api.RenditionResolutionPage

		Schema string `json:"$schema,omitzero"`
	}
	if err := decodeCitationResponse(response, &transport, maxRenditionResolutionResponseBytes); err != nil {
		return api.RenditionResolutionPage{}, err
	}
	page := transport.RenditionResolutionPage
	invalid := errors.New("rendition page does not match its selector")
	if page.Offset != q.Offset || page.Limit != q.Limit || page.Total < 0 || len(page.Items) > min(q.Limit, max(0, page.Total-q.Offset)) || q.NodeID != 0 && page.Total > 1 ||
		!validContinuation(page) {
		return api.RenditionResolutionPage{}, invalid
	}
	var last int64
	for _, item := range page.Items {
		if item.NodeID <= last || !validUUIDv4(item.ContentVersionID) || !validSHA256Hex(item.ContentSHA256) || item.Size < 0 ||
			q.NodeID != 0 && (item.NodeID != q.NodeID || item.ContentVersionID != q.ContentVersionID) ||
			q.SHA256 != "" && (item.ContentSHA256 != q.SHA256 || q.Size == nil || item.Size != *q.Size) {
			return api.RenditionResolutionPage{}, invalid
		}
		last = item.NodeID
		r := item.Reference
		switch item.State {
		case "ready":
			if r == nil || r.NodeID != item.NodeID || r.ContentVersionID != item.ContentVersionID || r.ContentSHA256 != item.ContentSHA256 || r.Validate() != nil || r.Offset != 0 || r.MaxChars != 0 || item.Completeness == "" {
				return api.RenditionResolutionPage{}, invalid
			}
		case "processing", "missing", "stale":
			if r != nil {
				return api.RenditionResolutionPage{}, invalid
			}
		default:
			return api.RenditionResolutionPage{}, invalid
		}
	}
	return page, nil
}

// validContinuation reports whether the page's next offset follows from its
// items: absent only when they reach the total, otherwise right after them.
func validContinuation(page api.RenditionResolutionPage) bool {
	end := page.Offset + len(page.Items)
	if end >= page.Total {
		return page.NextOffset == nil
	}
	return len(page.Items) > 0 && page.NextOffset != nil && *page.NextOffset == end
}

func (c *Connection) EvidenceWindow(ctx context.Context, q api.EvidenceWindowRequest) (api.EvidenceWindow, error) {
	if q.MaxChars == 0 {
		q.MaxChars = 8000
	}
	if err := q.Validate(); err != nil {
		return api.EvidenceWindow{}, err
	}
	var response *http.Response
	_, err := c.apiWithResponse(&response).ReadEvidenceWindow(runtime.WithStreamingResponse(ctx), &apiclient.ReadEvidenceWindowRequestOptions{Body: &q})
	if err != nil {
		return api.EvidenceWindow{}, err
	}
	defer func() { _ = response.Body.Close() }()
	var transport struct {
		api.EvidenceWindow

		Schema string `json:"$schema,omitzero"`
	}
	if err := decodeCitationResponse(response, &transport, maxRenditionWindowResponseBytes); err != nil {
		return api.EvidenceWindow{}, err
	}
	w := transport.EvidenceWindow
	if w.VaultUID != q.VaultUID || w.NodeID != q.NodeID || w.ContentVersionID != q.ContentVersionID || w.ContentSHA256 != q.ContentSHA256 ||
		w.RenditionAttachmentID != q.RenditionAttachmentID || w.BuildID != q.BuildID || w.RenditionSHA256 != q.RenditionSHA256 ||
		w.MediaType != "text/markdown" || w.ActualStart != q.Offset || w.ActualEnd < w.ActualStart || w.ActualEnd-w.ActualStart != utf8.RuneCountInString(w.Text) ||
		w.NextOffset != w.ActualEnd || w.ResponseBytes != len(w.Text) || w.ActualEnd-w.ActualStart > q.MaxChars || (!w.EOF && w.ActualEnd-w.ActualStart != q.MaxChars) {
		return api.EvidenceWindow{}, errors.New("evidence window does not match its reference")
	}
	return w, nil
}
