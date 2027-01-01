package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"io"
	"mime"
	"net/http"
	"slices"
	"strconv"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/processingstore"
)

const renditionTextMaxBytes int64 = 16 << 20

type renditionTextObserved struct {
	Configuration      string `json:"configuration" enum:"configured,unconfigured,profile_required"`
	ProfileFingerprint string `json:"profile_fingerprint,omitempty" pattern:"^[0-9a-f]{64}$"`
	GenerationID       string `json:"generation_id,omitempty" pattern:"^[0-9a-f]{64}$"`
	CoverageState      string `json:"coverage_state,omitempty" enum:"complete,partial,failed,unprocessed,none,unavailable"`
	AttachmentID       string `json:"attachment_id,omitempty" pattern:"^[0-9a-f]{64}$"`
	BuildID            string `json:"build_id,omitempty" pattern:"^[0-9a-f]{64}$"`
}

type renditionTextRequest struct {
	NodeID         int64                  `json:"node_id" minimum:"1"`
	Revision       int64                  `json:"revision" minimum:"1"`
	VersionID      string                 `json:"version_id" format:"uuid"`
	BlobHash       string                 `json:"blob_hash" pattern:"^[0-9a-f]{64}$"`
	Size           int64                  `json:"size" minimum:"0"`
	Profile        string                 `json:"profile,omitempty" maxLength:"128"`
	ExactRendition bool                   `json:"exact_rendition,omitempty" doc:"Resolve the exact observed active rendition independently of the current default profile"`
	Observed       *renditionTextObserved `json:"observed,omitempty"`
}

type renditionTextSource struct {
	NodeID    int64  `json:"node_id"`
	Revision  int64  `json:"revision"`
	VersionID string `json:"version_id"`
	BlobHash  string `json:"blob_hash"`
	Size      int64  `json:"size"`
	MediaType string `json:"media_type"`
}

type renditionTextProfile struct {
	Name          string `json:"name"`
	Configuration string `json:"configuration" enum:"configured,unconfigured,profile_required"`
	Fingerprint   string `json:"fingerprint"`
}

type renditionTextScanned struct {
	ProfileFingerprint string                 `json:"profile_fingerprint"`
	AttachmentID       string                 `json:"attachment_id"`
	BuildID            string                 `json:"build_id"`
	Artifact           *renditionTextArtifact `json:"artifact"`
}

type renditionTextArtifact struct {
	Pages     []int  `json:"pages,omitempty"`
	ID        string `json:"id"`
	SHA256    string `json:"sha256"`
	Size      int64  `json:"size"`
	MediaType string `json:"media_type"`
}

type renditionTextReceipt struct {
	SuppliedBy       string                 `json:"supplied_by,omitempty"`
	State            string                 `json:"state" enum:"ready,verified_empty,failed,unprocessed,unconfigured,profile_required,historical_unavailable"`
	Source           renditionTextSource    `json:"source"`
	Profile          renditionTextProfile   `json:"profile"`
	GenerationID     string                 `json:"generation_id"`
	AttachmentID     string                 `json:"attachment_id"`
	BuildID          string                 `json:"build_id"`
	Artifact         *renditionTextArtifact `json:"artifact,omitempty"`
	Scanned          *renditionTextScanned  `json:"scanned,omitempty"`
	PagesWithoutText []int                  `json:"pages_without_text,omitzero"`
	PageCoverage     string                 `json:"page_coverage,omitempty" enum:"unavailable"`
}

func exactRenditionTextSource(ctx context.Context, d Deps, request renditionTextRequest) (corestore.ContentVersionView, error) {
	view, err := d.Store.ContentVersionViewByID(ctx, request.NodeID, request.VersionID)
	if err != nil {
		return corestore.ContentVersionView{}, FromStoreError(err)
	}
	if view.Node.IsDir() || view.Node.TrashedAt != nil {
		return corestore.ContentVersionView{}, NewError(http.StatusNotFound, "not_found", "The selected document is not live.")
	}
	if view.Node.Revision != request.Revision || view.Version.BlobHash != request.BlobHash ||
		view.Version.Size != request.Size {
		return corestore.ContentVersionView{}, NewError(http.StatusConflict, "rendition_selection_stale",
			"The selected document or version changed; refresh it before reading text.")
	}
	return view, nil
}

func renditionTextState(request renditionTextRequest, selection collectionProfileSelection) (renditionTextProfile, processingstore.RenditionTextBinding, string, error) {
	profile := renditionTextProfile{Name: selection.Name, Configuration: selection.Coverage.Configuration,
		Fingerprint: selection.Coverage.ProfileFingerprint}
	binding := processingstore.RenditionTextBinding{NodeID: request.NodeID, NodeRevision: request.Revision,
		ContentVersionID: request.VersionID, SourceSHA256: request.BlobHash, SourceSize: request.Size}
	coverageState := ""
	if request.Observed != nil {
		observed := request.Observed
		profile.Configuration = observed.Configuration
		profile.Fingerprint = observed.ProfileFingerprint
		coverageState = observed.CoverageState
		binding.GenerationID = observed.GenerationID
		binding.AttachmentID = observed.AttachmentID
		binding.BuildID = observed.BuildID
		if observed.Configuration == "configured" && observed.ProfileFingerprint == "" {
			return profile, binding, coverageState, NewError(http.StatusUnprocessableEntity,
				"invalid_rendition_selection", "A configured rendition observation requires a profile fingerprint.")
		}
		if selection.Coverage.Configuration == "configured" &&
			observed.Configuration == "configured" &&
			selection.Coverage.ProfileFingerprint != observed.ProfileFingerprint {
			return profile, binding, coverageState, NewError(http.StatusConflict,
				"rendition_selection_stale", "The selected processing profile changed; refresh the snapshot.")
		}
	}
	binding.ProfileFingerprint = profile.Fingerprint
	return profile, binding, coverageState, nil
}

func absentRenditionState(coverage string) string {
	switch coverage {
	case "failed":
		return "failed"
	case "unprocessed", "none", "":
		return "unprocessed"
	default:
		return "historical_unavailable"
	}
}

// Prefer a scan covering every typed page. Otherwise include it only if it adds pages.
func pdfTextSelection(ctx context.Context, d Deps, request renditionTextRequest, version corestore.ContentVersion, selection collectionProfileSelection) (renditionTextRequest, collectionProfileSelection, string, error) {
	if mediaType, _, _ := mime.ParseMediaType(version.MimeType); request.Profile != "" || mediaType != "application/pdf" {
		return request, selection, "", nil
	}
	skips := func(id string) bool { // a profile's name or fingerprint
		return slices.ContainsFunc(d.Processing.Profiles(), func(p processing.ProfileSummary) bool {
			return p.TextSkipsPDFs && (p.Name == id || p.Fingerprint == id)
		})
	}
	if o := request.Observed; o != nil && (o.AttachmentID != "" || o.BuildID != "" || !skips(o.ProfileFingerprint) &&
		(o.Configuration != selection.Coverage.Configuration || o.ProfileFingerprint != selection.Coverage.ProfileFingerprint)) {
		return request, selection, "", nil
	}
	defaults := defaultCollectionProfiles(d.Cfg, selection.Names)
	if !slices.ContainsFunc(defaults, skips) {
		return request, selection, "", nil
	}
	// The one other default reader wins if it has processed the file.
	if other := slices.DeleteFunc(defaults, skips); request.Observed == nil && len(other) == 1 {
		selected, err := selectCollectionProfile(d, other[0], false)
		if err != nil {
			return request, selection, "", err
		}
		_, err = d.Store.ActiveRenditionMetadata(ctx, version.ID, selected.Coverage.ProfileFingerprint)
		if !errors.Is(err, corestore.ErrNotFound) {
			return request, selected, "", FromStoreError(err)
		}
	}
	name, fingerprint := processing.PDFTextProfileName, processingProfileFingerprint(d, processing.PDFTextProfileName)
	scanned := scannedPDFProfileFingerprint(d)
	read, err := d.Store.ActiveRendition(ctx, version.ID, scanned)
	if err != nil && !errors.Is(err, corestore.ErrNotFound) {
		return request, selection, "", FromStoreError(err)
	}
	request.Observed = nil
	if len(read.Build.Units) > 0 {
		layer, err := d.Store.ActiveRendition(ctx, version.ID, fingerprint)
		if err != nil && !errors.Is(err, corestore.ErrNotFound) {
			return request, selection, "", FromStoreError(err)
		}
		// A text layer not read yet may have pages the scanned reading lacks.
		if err == nil {
			typed, pages := renditionTextPages(layer.Build), renditionTextPages(read.Build)
			if !slices.ContainsFunc(typed, func(p int) bool { return !slices.Contains(pages, p) }) {
				return request, selection.configured(d.PDFReader.Profile, scanned), "", nil
			}
			if slices.ContainsFunc(pages, func(p int) bool { return !slices.Contains(typed, p) }) {
				return request, selection.configured(name, fingerprint), scanned, nil
			}
		}
	}
	return request, selection.configured(name, fingerprint), "", nil
}

func renditionTextPages(build processingstore.RenditionBuildRecord) []int {
	hasText := make(map[string]bool)
	for _, segment := range build.LexicalSegments {
		hasText[segment.UnitID] = true
	}
	var pages []int
	for _, unit := range build.Units {
		if hasText[unit.ID] && unit.Locator.Kind == document.EvidenceLocatorPage {
			pages = append(pages, int(unit.Locator.Start))
		}
	}
	return pages
}

// A recording request keeps an active rendition for the selected profile, else reads supplied text.
// A saved result with no recorded reading can also use decoded web page text.
func recordingTextSelection(ctx context.Context, d Deps, request renditionTextRequest, selection collectionProfileSelection) (renditionTextRequest, collectionProfileSelection, error) {
	// Show decoded page text unless the caller pinned a reader or a reading.
	observed := request.Observed
	if observed != nil && (observed.AttachmentID != "" || observed.BuildID != "") {
		return request, selection, nil
	}
	if request.Profile == "" {
		if fingerprint := processingProfileFingerprint(d, processing.WebPageTextProfileName); fingerprint != "" {
			_, err := d.Store.ActiveRenditionMetadata(ctx, request.VersionID, fingerprint)
			if err == nil {
				request.Observed = nil
				return request, selection.configured(processing.WebPageTextProfileName, fingerprint), nil
			}
			if !errors.Is(err, corestore.ErrNotFound) {
				return request, selection, FromStoreError(err)
			}
		}
	}
	if fingerprint := selection.Coverage.ProfileFingerprint; observed == nil && fingerprint != "" {
		_, err := d.Store.ActiveRenditionMetadata(ctx, request.VersionID, fingerprint)
		if err == nil {
			return request, selection, nil
		}
		if !errors.Is(err, corestore.ErrNotFound) {
			return request, selection, FromStoreError(err)
		}
	}
	for _, name := range []string{processing.SuppliedMediaProfileName, processing.SuppliedCaptionProfileName} {
		fingerprint := processingProfileFingerprint(d, name)
		if fingerprint == "" {
			continue
		}
		_, err := d.Store.ActiveRenditionMetadata(ctx, request.VersionID, fingerprint)
		if errors.Is(err, corestore.ErrNotFound) {
			continue
		}
		if err != nil {
			return request, selection, FromStoreError(err)
		}
		request.Observed = nil
		return request, selection.configured(name, fingerprint), nil
	}
	return request, selection, nil
}

// configured answers the selection from one named profile.
func (selection collectionProfileSelection) configured(name, fingerprint string) collectionProfileSelection {
	selection.Name = name
	selection.Coverage = photostore.CoverageSelection{Configuration: "configured", ProfileFingerprint: fingerprint}
	return selection
}

func resolveRenditionText(ctx context.Context, d Deps, request renditionTextRequest) (renditionTextReceipt, error) {
	sourceView, err := exactRenditionTextSource(ctx, d, request)
	if err != nil {
		return renditionTextReceipt{}, err
	}
	var selection collectionProfileSelection
	var scanned, suppliedFingerprint string
	var supplied bool
	if d.Processing != nil {
		suppliedFingerprint, err = processing.SuppliedDocumentFingerprint(sourceView.Version.MimeType)
		if err != nil {
			return renditionTextReceipt{}, FromStoreError(err)
		}
		if !request.ExactRendition && suppliedFingerprint != "" {
			_, err = d.Store.ActiveRenditionMetadata(ctx, sourceView.Version.ID, suppliedFingerprint)
			supplied = err == nil
			if err != nil && !errors.Is(err, corestore.ErrNotFound) {
				return renditionTextReceipt{}, FromStoreError(err)
			}
		}
	}
	if request.ExactRendition {
		if request.Profile != "" || request.Observed == nil || request.Observed.Configuration != "configured" ||
			request.Observed.ProfileFingerprint == "" || request.Observed.AttachmentID == "" || request.Observed.BuildID == "" {
			return renditionTextReceipt{}, NewError(http.StatusUnprocessableEntity, "invalid_rendition_selection", "An exact rendition requires an observed profile fingerprint, attachment, and build.")
		}
		selection.Coverage = photostore.CoverageSelection{Configuration: "configured", ProfileFingerprint: request.Observed.ProfileFingerprint}
	} else {
		if !supplied || request.Profile != "" && request.Profile != processing.SuppliedDocumentProfileName {
			selection, err = selectCollectionProfile(d, request.Profile, true)
			if err != nil {
				return renditionTextReceipt{}, err
			}
		}
		if supplied {
			request.Observed = nil
			selection = selection.configured(processing.SuppliedDocumentProfileName, suppliedFingerprint)
		} else if d.Processing != nil {
			request, selection, scanned, err = pdfTextSelection(ctx, d, request, sourceView.Version, selection)
			if err == nil {
				request, selection, err = recordingTextSelection(ctx, d, request, selection)
			}
			if err != nil {
				return renditionTextReceipt{}, err
			}
		}
	}
	profile, binding, coverage, err := renditionTextState(request, selection)
	if err != nil {
		return renditionTextReceipt{}, err
	}
	receipt := renditionTextReceipt{Source: renditionTextSource{NodeID: sourceView.Node.ID,
		Revision: sourceView.Node.Revision, VersionID: sourceView.Version.ID,
		BlobHash: sourceView.Version.BlobHash, Size: sourceView.Version.Size,
		MediaType: sourceView.Version.MimeType}, Profile: profile,
		GenerationID: binding.GenerationID, AttachmentID: binding.AttachmentID, BuildID: binding.BuildID}
	if d.Processing != nil {
		pages, coverageErr := d.Processing.PDFSourcePagesWithoutText(ctx, request.VersionID)
		if coverageErr == nil {
			receipt.PagesWithoutText = pages
		} else {
			receipt.PageCoverage = "unavailable"
		}
		if ctx.Err() != nil {
			return renditionTextReceipt{}, ctx.Err()
		}
	}
	if profile.Configuration != "configured" {
		receipt.State = profile.Configuration
		return receipt, nil
	}
	if request.Observed != nil && binding.AttachmentID == "" && binding.BuildID == "" {
		// A collection-wide generation does not establish a rendition for this row.
		// Keep its absence frozen instead of adopting a later attachment.
		if coverage == "complete" { // the file's own text; no rendition was recorded
			coverage = "unprocessed"
		}
		receipt.State = absentRenditionState(coverage)
		return receipt, nil
	}
	view, err := d.Store.ResolveRenditionText(ctx, binding)
	if errors.Is(err, corestore.ErrNotFound) || errors.Is(err, processingstore.ErrRenditionTextUnavailable) ||
		errors.Is(err, processingstore.ErrRenditionTextFailed) {
		if request.Observed == nil && errors.Is(err, processingstore.ErrRenditionTextFailed) {
			coverage = "failed"
		}
		receipt.State = absentRenditionState(coverage)
		return receipt, nil
	}
	if errors.Is(err, processingstore.ErrRenditionTextStale) {
		return renditionTextReceipt{}, NewError(http.StatusConflict, "rendition_selection_stale",
			"The selected rendition generation changed; refresh the snapshot.")
	}
	if err != nil {
		return renditionTextReceipt{}, FromStoreError(err)
	}
	receipt.GenerationID = binding.GenerationID
	receipt.AttachmentID = view.Rendition.Attachment.ID
	receipt.BuildID = view.Rendition.Build.ID
	if view.Empty {
		receipt.State = "verified_empty"
		return receipt, nil
	}
	if view.Artifact.Size > renditionTextMaxBytes {
		return renditionTextReceipt{}, NewError(http.StatusRequestEntityTooLarge, "rendition_text_too_large",
			"The verified text rendition exceeds the browser text limit.")
	}
	if suppliedFingerprint != "" && profile.Fingerprint == suppliedFingerprint {
		receipt.SuppliedBy, err = d.Processing.SuppliedDocumentProvider(ctx, view.Rendition.Build)
		if err != nil {
			return renditionTextReceipt{}, NewError(http.StatusInternalServerError, "rendition_text_corrupt", "Cannot verify the source of the supplied text.")
		}
	}
	receipt.State = "ready"
	receipt.Artifact = &renditionTextArtifact{ID: view.Artifact.ID, SHA256: view.Artifact.BlobHash,
		Size: view.Artifact.Size, MediaType: "text/markdown; charset=utf-8"}
	if scanned != "" {
		binding.ProfileFingerprint = scanned
		second, err := d.Store.ResolveRenditionText(ctx, binding)
		if err != nil {
			return renditionTextReceipt{}, NewError(http.StatusServiceUnavailable, "rendition_text_unavailable", "The scanned text is unavailable.")
		}
		receipt.Scanned = &renditionTextScanned{ProfileFingerprint: scanned, AttachmentID: second.Rendition.Attachment.ID,
			BuildID: second.Rendition.Build.ID, Artifact: &renditionTextArtifact{ID: second.Artifact.ID, SHA256: second.Artifact.BlobHash,
				Size: second.Artifact.Size, MediaType: receipt.Artifact.MediaType, Pages: renditionTextPages(second.Rendition.Build)}}
		receipt.Artifact.Pages = renditionTextPages(view.Rendition.Build)
	}
	return receipt, nil
}

type SupplyDocumentTextBody struct {
	Provider string `json:"provider"`
	Text     string `json:"text"`
}

type SuppliedDocumentTextReceipt struct {
	VersionID    string `json:"version_id"`
	AttachmentID string `json:"attachment_id"`
}

func registerRenditionTextRoutes(api huma.API, d Deps, g *gate) {
	huma.Register(api, huma.Operation{OperationID: "supplyDocumentText", Method: http.MethodPut, Path: "/api/v1/versions/{version_id}/text", Summary: "Supply or replace searchable text for a PDF or image", MaxBodyBytes: 4 << 20}, func(ctx context.Context, in *struct {
		VersionID string `path:"version_id"`
		Body      SupplyDocumentTextBody
	}) (*struct{ Body SuppliedDocumentTextReceipt }, error) {
		if d.Processing == nil {
			return nil, NewError(http.StatusServiceUnavailable, "processing_unavailable", "Processing is unavailable.")
		}
		out := SuppliedDocumentTextReceipt{VersionID: in.VersionID}
		err := g.mutate(ctx, func() error {
			var err error
			out.AttachmentID, err = d.Processing.SupplyDocumentText(ctx, in.VersionID, in.Body.Provider, in.Body.Text)
			if errors.Is(err, processing.ErrInvalidSuppliedText) {
				return NewError(http.StatusUnprocessableEntity, "invalid_supplied_text", err.Error())
			}
			return FromStoreError(err)
		})
		if err != nil {
			return nil, err
		}
		return &struct{ Body SuppliedDocumentTextReceipt }{Body: out}, nil
	})

	huma.Register(api, huma.Operation{OperationID: "resolveRenditionText", Method: http.MethodPost,
		Path: "/api/v1/renditions/text", Summary: "Resolve exact verified text for one selected document version",
		MaxBodyBytes: 8192}, func(ctx context.Context, in *struct{ Body renditionTextRequest }) (*struct{ Body renditionTextReceipt }, error) {
		receipt, err := resolveRenditionText(ctx, d, in.Body)
		if err != nil {
			return nil, err
		}
		return &struct{ Body renditionTextReceipt }{Body: receipt}, nil
	})

	huma.Register(api, huma.Operation{OperationID: "readRenditionText", Method: http.MethodGet,
		Path: "/api/v1/renditions/text/content", Summary: "Read one exact verified text rendition artifact"},
		func(ctx context.Context, in *struct {
			NodeID             int64  `query:"node_id" minimum:"1"`
			Revision           int64  `query:"revision" minimum:"1"`
			VersionID          string `query:"version_id" format:"uuid"`
			BlobHash           string `query:"blob_hash" pattern:"^[0-9a-f]{64}$"`
			Size               int64  `query:"size" minimum:"0"`
			ProfileFingerprint string `query:"profile_fingerprint" pattern:"^[0-9a-f]{64}$"`
			GenerationID       string `query:"generation_id,omitempty" pattern:"^[0-9a-f]{64}$"`
			AttachmentID       string `query:"attachment_id" pattern:"^[0-9a-f]{64}$"`
			BuildID            string `query:"build_id" pattern:"^[0-9a-f]{64}$"`
			ArtifactID         string `query:"artifact_id" maxLength:"128"`
		}) (*huma.StreamResponse, error) {
			view, err := d.Store.ResolveRenditionText(ctx, processingstore.RenditionTextBinding{NodeID: in.NodeID,
				NodeRevision: in.Revision, ContentVersionID: in.VersionID, SourceSHA256: in.BlobHash,
				SourceSize: in.Size, ProfileFingerprint: in.ProfileFingerprint,
				GenerationID: in.GenerationID, AttachmentID: in.AttachmentID, BuildID: in.BuildID})
			if errors.Is(err, processingstore.ErrRenditionTextStale) || errors.Is(err, corestore.ErrNotFound) ||
				errors.Is(err, processingstore.ErrRenditionTextUnavailable) || errors.Is(err, processingstore.ErrRenditionTextFailed) {
				return nil, NewError(http.StatusConflict, "rendition_selection_stale",
					"The selected rendition is no longer available; refresh the snapshot.")
			}
			if err != nil {
				return nil, FromStoreError(err)
			}
			if view.Empty || view.Artifact == nil || view.Artifact.ID != in.ArtifactID {
				return nil, NewError(http.StatusConflict, "rendition_selection_stale",
					"The selected rendition artifact changed; refresh the snapshot.")
			}
			if view.Artifact.Size > renditionTextMaxBytes {
				return nil, NewError(http.StatusRequestEntityTooLarge, "rendition_text_too_large",
					"The verified text rendition exceeds the browser text limit.")
			}
			var receipt document.RenditionReceipt
			if err := json.Unmarshal(view.Rendition.Build.ProviderReceipt, &receipt); err != nil {
				return nil, NewError(http.StatusInternalServerError, "rendition_text_corrupt", "Cannot verify the saved text.")
			}
			stream, size, err := d.Blobs.OpenStreamContext(ctx, view.Artifact.BlobHash)
			if err != nil {
				return nil, NewError(http.StatusServiceUnavailable, "rendition_text_unavailable",
					"The verified text rendition bytes are unavailable.")
			}
			defer func() { _ = stream.Close() }()
			if size != view.Artifact.Size {
				return nil, NewError(http.StatusInternalServerError, "rendition_text_corrupt",
					"The verified text rendition size does not match its catalog authority.")
			}
			body, err := io.ReadAll(io.LimitReader(stream, renditionTextMaxBytes+1))
			if err != nil || int64(len(body)) != size || !stream.Verified() {
				return nil, NewError(http.StatusInternalServerError, "rendition_text_corrupt",
					"The verified text rendition failed content verification.")
			}
			digest := sha256.Sum256(body)
			if hex.EncodeToString(digest[:]) != view.Artifact.BlobHash {
				return nil, NewError(http.StatusInternalServerError, "rendition_text_corrupt",
					"The verified text rendition digest does not match its catalog authority.")
			}
			return &huma.StreamResponse{Body: func(hctx huma.Context) {
				hctx.SetHeader("Cache-Control", "no-store")
				hctx.SetHeader("Content-Type", "text/markdown; charset=utf-8")
				hctx.SetHeader("Content-Length", strconv.FormatInt(size, 10))
				hctx.SetHeader("X-Content-Type-Options", "nosniff")
				hctx.SetHeader("X-Docbank-Rendition-SHA256", view.Artifact.BlobHash)
				hctx.SetHeader("X-Docbank-Rendition-Size", strconv.FormatInt(size, 10))
				hctx.SetHeader("X-Docbank-Rendition-Profile", in.ProfileFingerprint)
				hctx.SetHeader("X-Docbank-Rendition-Generation", in.GenerationID)
				hctx.SetHeader("X-Docbank-Rendition-Attachment", in.AttachmentID)
				hctx.SetHeader("X-Docbank-Rendition-Build", in.BuildID)
				hctx.SetHeader("X-Docbank-Rendition-Artifact", in.ArtifactID)
				hctx.SetHeader("X-Docbank-Rendition-Provider-ID", receipt.ProviderID)
				hctx.SetHeader("Content-Digest", contentDigest(digest[:]))
				_, _ = hctx.BodyWriter().Write(body)
			}}, nil
		})
}

// searchTextProfiles supplies the automatic readers and retained PDF evidence reader.
func searchTextProfiles(d Deps) (string, string, string, func(context.Context, string) ([]int, error)) {
	if d.Processing == nil {
		return "", "", "", nil
	}
	builtin := processingProfileFingerprint(d, processing.PDFTextProfileName)
	web := processingProfileFingerprint(d, processing.WebPageTextProfileName)
	return builtin, scannedPDFProfileFingerprint(d), web, d.Processing.PDFPagesWithoutText
}

func scannedPDFProfileFingerprint(d Deps) string {
	if d.PDFReader == nil {
		return ""
	}
	return processingProfileFingerprint(d, d.PDFReader.Profile)
}

func processingProfileFingerprint(d Deps, name string) string {
	for _, summary := range d.Processing.Profiles() {
		if summary.Name == name {
			return summary.Fingerprint
		}
	}
	return ""
}

// pdfUnqueuedPending reports the sources the built-in and scanned PDF lanes have yet to queue.
func pdfUnqueuedPending(ctx context.Context, d Deps) (builtin, scanned func(string, int64) bool, err error) {
	if d.PDFText != nil {
		if builtin, err = d.PDFText.UnqueuedPending(ctx); err != nil {
			return nil, nil, err
		}
	}
	if d.ScannedPDF != nil {
		scanned, err = d.ScannedPDF.UnqueuedPending(ctx)
	}
	return builtin, scanned, err
}
