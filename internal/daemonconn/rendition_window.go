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
	maxRenditionWindowResponseBytes = 1 << 20
	maxRenditionOffset              = 1<<31 - 1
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
	if err := decodeCitationResponse(response, &transport, maxRenditionWindowResponseBytes); err != nil {
		return api.RenditionResolutionPage{}, err
	}
	page := transport.RenditionResolutionPage
	invalid := errors.New("rendition page does not match its selector")
	limit := q.Limit
	if limit == 0 {
		limit = 20
	}
	if len(page.Items) > limit || q.NodeID != 0 && (len(page.Items) > 1 || page.NextAfterNodeID != nil) {
		return api.RenditionResolutionPage{}, invalid
	}
	last := q.AfterNodeID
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
			if r == nil || r.NodeID != item.NodeID || r.ContentVersionID != item.ContentVersionID || r.ContentSHA256 != item.ContentSHA256 || !validUUIDv4(r.VaultUID) || !validSHA256Hex(r.RenditionAttachmentID) || !validSHA256Hex(r.BuildID) || !validSHA256Hex(r.RenditionSHA256) || (item.Completeness != "complete" && item.Completeness != "partial" && item.Completeness != "degraded_provenance") {
				return api.RenditionResolutionPage{}, invalid
			}
		case "processing", "missing", "stale":
			if r != nil || item.Completeness != "" || len(item.Warnings) != 0 {
				return api.RenditionResolutionPage{}, invalid
			}
		default:
			return api.RenditionResolutionPage{}, invalid
		}
	}
	if page.NextAfterNodeID != nil && (len(page.Items) == 0 || *page.NextAfterNodeID != last) {
		return api.RenditionResolutionPage{}, invalid
	}
	return page, nil
}
