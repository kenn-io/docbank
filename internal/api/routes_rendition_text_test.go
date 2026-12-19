package api_test

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/plaintext"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
)

func renditionTextConfig(d *api.Deps) {
	d.Cfg.RenditionProfiles = map[string]config.RenditionProfileConfig{"primary": {
		AdapterContract: "adapter/v1", AuthorizationFingerprint: testHash("authorization"),
		CredentialBinding: "credential:synthetic", DeploymentFingerprint: testHash("deployment"),
		DescriptorID: "synthetic-pdf", DescriptorFingerprint: testHash("descriptor"),
		DisclosureFingerprint: testHash("disclosure"), MaxDocumentBytes: 1 << 20,
		MaxResponseBytes: 1 << 20, MaxUnits: 10,
		RequestedArtifacts: []string{"structured_evidence"}, TrustBoundary: "synthetic-vault",
		UploadOptionsFingerprint: testHash("upload-options"),
	}}
	d.Cfg.RetrievalProfiles = map[string]config.RetrievalProfileConfig{"local": {LexicalLimit: 10, VectorLimit: 10}}
	d.Cfg.ProcessingProfiles = map[string]config.ProcessingProfileConfig{"archive": {
		Rendition: "primary", Retrieval: "local", AttachmentPolicyFingerprint: testHash("attachments"),
		CompletenessFingerprint: testHash("completeness"), ConsentFingerprint: testHash("consent"),
		LexicalSegmenterFingerprint: testHash("segments"), MaxDocumentChars: 100_000,
		MaxSegmentRunes: 100, MaxUnitRunes: 1_000, NormalizerFingerprint: testHash("normalizer"),
		RetainSanitizedMarkdown: true, SanitizerFingerprint: testHash("sanitizer"), TrustBoundary: "synthetic-vault",
	}}
}

type renditionTextFixture struct {
	node       store.Node
	profile    store.ProcessingProfileRecord
	generation string
	attachment string
	build      string
	artifact   string
	markdown   []byte
}

func publishRenditionTextFixture(t *testing.T, s *testStore, cfg config.Config, node store.Node) renditionTextFixture {
	t.Helper()
	return publishRenditionTextSourceFixture(t, s, cfg, node, "Verified alpha <script>alert('blocked')</script>")
}

func publishRenditionTextSourceFixture(
	t *testing.T, s *testStore, cfg config.Config, node store.Node, source string,
) renditionTextFixture {
	t.Helper()
	resolved, err := cfg.ProcessingProfile("archive")
	require.NoError(t, err)
	canonicalProfile, fingerprints, err := document.CanonicalProfile(resolved.Document)
	require.NoError(t, err)
	profile := store.ProcessingProfileRecord{
		Fingerprint: fingerprints.Profile, CanonicalProfile: jsontext.Value(canonicalProfile),
		RenditionRequestFingerprint:    fingerprints.RenditionRequest,
		EvidenceLexicalFingerprint:     fingerprints.EvidenceLexical,
		RetentionDisclosureFingerprint: fingerprints.RetentionDisclosure,
		AttachmentPolicyFingerprint:    resolved.Document.RetentionDisclosure.AttachmentPolicyFingerprint,
		ConsentFingerprint:             resolved.Document.RetentionDisclosure.ConsentFingerprint,
		RenditionDisclosureFingerprint: resolved.Document.Rendition.DisclosureFingerprint,
		TrustBoundary:                  resolved.Document.RetentionDisclosure.TrustBoundary,
	}
	evidencePolicy, renditionPolicy, err := document.RenditionExecutionPoliciesForProfileV1(resolved.Document)
	require.NoError(t, err)
	normalized, err := document.NormalizeEvidenceV1(document.SourceEvidenceV1{
		ContractVersion: document.SourceEvidenceContractV1, Completeness: document.EvidenceComplete,
		Family: "pdf", UnitKind: document.EvidenceUnitPage,
		Units: []document.SourceEvidenceUnitV1{{
			Order: 0, Text: source,
			Locator: document.SourceEvidenceLocatorV1{Kind: document.EvidenceLocatorPage,
				IndexOrigin: document.EvidenceIndexOriginOne, Start: 1, End: 1},
		}},
	}, evidencePolicy)
	require.NoError(t, err)
	evidenceBytes, evidenceHash, err := document.MarshalNormalizedEvidenceV1(normalized)
	require.NoError(t, err)
	rendition, err := document.BuildRenditionV1(normalized, renditionPolicy)
	require.NoError(t, err)
	policy := jsontext.Value(`{"roles":[{"max_count":1,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"}],"version":1}`)
	units := make([]store.RenditionUnitRecord, len(rendition.Units))
	for index, unit := range rendition.Units {
		units[index] = store.RenditionUnitRecord{ID: unit.ID, EvidenceUnitID: unit.EvidenceUnitID,
			Order: unit.Order, Checksum: unit.Checksum, HeadingPath: unit.HeadingPath, Locator: unit.Locator}
	}
	segments := make([]store.RenditionLexicalSegmentRecord, len(rendition.LexicalSegments))
	for index, segment := range rendition.LexicalSegments {
		segments[index] = store.RenditionLexicalSegmentRecord{ID: segment.ID, UnitID: segment.UnitID,
			Order: segment.Order, CharStart: segment.CharStart, CharEnd: segment.CharEnd,
			Checksum: segment.Checksum, Text: segment.Text}
	}
	buildID := testHash("rendition-build:" + node.CurrentVersionID)
	attachmentID := testHash("rendition-attachment:" + node.CurrentVersionID)
	artifactID := "artifact_" + testHash("markdown-artifact:"+node.CurrentVersionID)
	providerReceipt, err := json.Marshal(document.RenditionReceipt{ProviderID: document.PDFTextProviderID, DescriptorFingerprint: testHash("descriptor"), PolicyFingerprint: testHash("policy"), RenditionRequestFingerprint: profile.RenditionRequestFingerprint, AuthorizationFingerprint: testHash("publication-authorization"), SourceSHA256: node.BlobHash, OperationID: "synthetic-pdf-operation", StartedAt: "2026-09-11T12:00:00.000000000Z", CompletedAt: "2026-09-11T12:00:00.000000000Z", Usage: document.RenditionUsage{Requests: 1, InputBytes: node.Size, Units: 1}})
	require.NoError(t, err)
	build := store.RenditionBuildRecord{
		ID: buildID, VaultID: s.VaultID(), SourceSHA256: node.BlobHash,
		RenditionRequestFingerprint:       profile.RenditionRequestFingerprint,
		EvidenceLexicalFingerprint:        profile.EvidenceLexicalFingerprint,
		CapturedArtifactPolicyFingerprint: testHash(string(policy)), CapturedArtifactPolicy: policy,
		AuthorizationChecksum: testHash("publication-authorization"), ProviderOperationID: "synthetic-pdf-operation",
		ProviderReceipt:  jsontext.Value(providerReceipt),
		EvidenceChecksum: evidenceHash, RenditionChecksum: rendition.Checksum,
		MarkdownChecksum: rendition.MarkdownChecksum, Completeness: document.EvidenceComplete,
		CompletedAt: "2026-09-11T12:00:00.000000000Z", DeclaredArtifactCount: 2,
		Artifacts: []store.RenditionArtifactRecord{
			{ID: "artifact_" + testHash("evidence-artifact"), Role: "normalized_evidence", BlobHash: evidenceHash,
				Size: int64(len(evidenceBytes)), Checksum: evidenceHash, State: store.RenditionArtifactVerified},
			{ID: artifactID, Role: "sanitized_markdown", BlobHash: rendition.MarkdownChecksum,
				Size: int64(len(rendition.Markdown)), Checksum: rendition.MarkdownChecksum, State: store.RenditionArtifactVerified},
		},
		Units: units, LexicalSegments: segments,
	}
	attachment := store.RenditionAttachmentRecord{ID: attachmentID, VaultID: s.VaultID(),
		ContentVersionID: node.CurrentVersionID, BuildID: buildID, Profile: profile,
		AttachedAt: "2026-09-11T12:01:00.000000000Z"}
	publisher, err := processing.NewArtifactPublisher(s.Store, s.Blobs)
	require.NoError(t, err)
	published, err := publisher.PublishRendition(t.Context(), processing.StagedRendition{
		Rendition: rendition, RenditionPolicy: renditionPolicy, Build: build, Attachment: attachment,
		Head: store.RenditionHeadRecord{ContentVersionID: node.CurrentVersionID,
			ProcessingProfileFingerprint: profile.Fingerprint, AttachmentID: attachmentID,
			PublishedAt: "2026-09-11T12:02:00.000000000Z"},
		Artifacts: []processing.StagedArtifact{
			{ID: build.Artifacts[0].ID, Payload: bytes.NewReader(evidenceBytes)},
			{ID: artifactID, Payload: bytes.NewReader(rendition.Markdown)},
		},
	})
	require.NoError(t, err)
	return renditionTextFixture{node: node, profile: profile, generation: published.LexicalGeneration.ID,
		attachment: attachmentID, build: buildID, artifact: artifactID, markdown: rendition.Markdown}
}

func TestRenditionTextHTTPResolvesAndStreamsOneVerifiedExactArtifact(t *testing.T) {
	t.Parallel()
	var cfg config.Config
	ts, s := newTestServer(t, func(d *api.Deps) { renditionTextConfig(d); cfg = d.Cfg })
	sourceHash, sourceSize, err := s.Blobs.WriteContext(t.Context(), strings.NewReader("%PDF-1.4 synthetic source"))
	require.NoError(t, err)
	node, err := s.CreateFile(t.Context(), s.RootID(), "synthetic.pdf", sourceHash, sourceSize, "application/pdf")
	require.NoError(t, err)
	fixture := publishRenditionTextFixture(t, s, cfg, node)
	observed := map[string]any{
		"configuration": "configured", "profile_fingerprint": fixture.profile.Fingerprint,
		"generation_id": fixture.generation, "coverage_state": "complete",
		"attachment_id": fixture.attachment, "build_id": fixture.build,
	}
	body := map[string]any{
		"node_id": fixture.node.ID, "revision": fixture.node.Revision,
		"version_id": fixture.node.CurrentVersionID, "blob_hash": fixture.node.BlobHash,
		"size": fixture.node.Size, "profile": "archive",
		"observed": observed,
	}
	resp, encoded := do(t, ts, http.MethodPost, "/api/v1/renditions/text", nil, body)
	require.Equal(t, http.StatusOK, resp.StatusCode, encoded)
	var receipt struct {
		State    string `json:"state"`
		Artifact struct {
			ID     string `json:"id"`
			SHA256 string `json:"sha256"`
			Size   int64  `json:"size"`
		} `json:"artifact"`
		AttachmentID string `json:"attachment_id"`
		BuildID      string `json:"build_id"`
	}
	require.NoError(t, json.Unmarshal([]byte(encoded), &receipt))
	require.Equal(t, "ready", receipt.State)
	require.Equal(t, fixture.artifact, receipt.Artifact.ID)
	require.Equal(t, fixture.attachment, receipt.AttachmentID)
	require.Equal(t, fixture.build, receipt.BuildID)

	params := url.Values{
		"node_id": {strconv.FormatInt(fixture.node.ID, 10)}, "revision": {strconv.FormatInt(fixture.node.Revision, 10)},
		"version_id": {fixture.node.CurrentVersionID}, "blob_hash": {fixture.node.BlobHash},
		"size": {strconv.FormatInt(fixture.node.Size, 10)}, "profile_fingerprint": {fixture.profile.Fingerprint},
		"generation_id": {fixture.generation}, "attachment_id": {fixture.attachment},
		"build_id": {fixture.build}, "artifact_id": {fixture.artifact},
	}
	contentResp, content := get(t, ts, "/api/v1/renditions/text/content?"+params.Encode(), nil)
	require.Equal(t, http.StatusOK, contentResp.StatusCode, content)
	require.Equal(t, fixture.markdown, []byte(content))
	assert.Equal(t, document.PDFTextProviderID, contentResp.Header.Get("X-Docbank-Rendition-Provider-Id"))
	require.Equal(t, receipt.Artifact.SHA256, contentResp.Header.Get("X-Docbank-Rendition-Sha256"))
	require.Equal(t, base64.StdEncoding.EncodeToString(mustDecodeTestHash(t, receipt.Artifact.SHA256)),
		strings.TrimSuffix(strings.TrimPrefix(contentResp.Header.Get("Content-Digest"), "sha-256=:"), ":"))
	require.NotContains(t, contentResp.Header.Get("Content-Type"), "html")

	params.Set("artifact_id", "artifact_"+testHash("wrong-artifact"))
	badResp, badBody := get(t, ts, "/api/v1/renditions/text/content?"+params.Encode(), nil)
	assert.Equal(t, http.StatusConflict, badResp.StatusCode, badBody)
}

func TestRenditionTextDefaultsToPublishedPDFReader(t *testing.T) {
	var cfg config.Config
	ts, s := newTestServer(t, func(d *api.Deps) {
		var err error
		d.Cfg, err = d.Cfg.WithImageReader(config.ImageReaderConfig{Manager: "test", Provider: "test", Model: "test", Endpoint: "http://127.0.0.1:4100", CredentialEnv: "TEST_KEY"})
		require.NoError(t, err)
		d.Cfg, err = d.Cfg.WithPDFReader(config.ImageReaderProfile)
		require.NoError(t, err)
		name := config.ImageReaderProfile + "-pdf-pages"
		d.Cfg.ProcessingProfiles["archive"] = d.Cfg.ProcessingProfiles[name]
		delete(d.Cfg.ProcessingProfiles, name)
		cfg = d.Cfg
	})
	hash, size, err := s.Blobs.WriteContext(t.Context(), strings.NewReader("%PDF-1.4 synthetic source"))
	require.NoError(t, err)
	node, err := s.CreateFile(t.Context(), s.RootID(), "scan.pdf", hash, size, "application/pdf")
	require.NoError(t, err)
	fixture := publishRenditionTextFixture(t, s, cfg, node)
	resp, body := do(t, ts, http.MethodPost, "/api/v1/renditions/text", nil, map[string]any{
		"node_id": node.ID, "revision": node.Revision, "version_id": node.CurrentVersionID,
		"blob_hash": node.BlobHash, "size": node.Size,
	})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var receipt struct {
		State    string `json:"state"`
		Artifact struct {
			ID string `json:"id"`
		} `json:"artifact"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &receipt))
	require.Equal(t, "ready", receipt.State)
	require.Equal(t, fixture.artifact, receipt.Artifact.ID)
}

func TestRenditionTextHTTPExactRendition(t *testing.T) {
	t.Parallel()
	var cfg config.Config
	ts, s := newTestServer(t, func(d *api.Deps) {
		renditionTextConfig(d)
		cfg = d.Cfg
		configureLoomManualTestService(t, nil)(d)
	})
	sourceHash, sourceSize, err := s.Blobs.WriteContext(t.Context(), strings.NewReader("%PDF-1.4 synthetic source"))
	require.NoError(t, err)
	node, err := s.CreateFile(t.Context(), s.RootID(), "synthetic.pdf", sourceHash, sourceSize, "application/pdf")
	require.NoError(t, err)
	fixture := publishRenditionTextFixture(t, s, cfg, node)
	observed := map[string]any{
		"configuration": "configured", "profile_fingerprint": fixture.profile.Fingerprint,
		"generation_id": fixture.generation, "coverage_state": "complete",
		"attachment_id": fixture.attachment, "build_id": fixture.build,
	}
	body := map[string]any{"node_id": node.ID, "revision": node.Revision,
		"version_id": node.CurrentVersionID, "blob_hash": node.BlobHash, "size": node.Size,
		"observed": observed, "exact_rendition": true}
	changed := cfg.ProcessingProfiles["archive"]
	changed.MaxSegmentRunes--
	cfg.ProcessingProfiles["archive"] = changed
	resp, encoded := do(t, ts, http.MethodPost, "/api/v1/renditions/text", nil, body)
	require.Equal(t, http.StatusOK, resp.StatusCode, encoded)
	require.Contains(t, encoded, `"state":"ready"`)
	observed["attachment_id"] = testHash("stale-attachment")
	resp, encoded = do(t, ts, http.MethodPost, "/api/v1/renditions/text", nil, body)
	require.Equal(t, http.StatusConflict, resp.StatusCode, encoded)
	require.Contains(t, encoded, `"code":"rendition_selection_stale"`)
	delete(cfg.ProcessingProfiles, "archive")
	resp, encoded = do(t, ts, http.MethodPost, "/api/v1/renditions/windows", nil,
		map[string]any{"vault_id": s.VaultID(), "node_id": node.ID, "content_version_id": node.CurrentVersionID,
			"attachment_id": fixture.attachment, "offset": 5, "max_chars": 5})
	require.Equal(t, http.StatusOK, resp.StatusCode, encoded)
	var window api.RenditionTextWindow
	require.NoError(t, json.Unmarshal([]byte(encoded), &window))
	require.Equal(t, string([]rune(string(fixture.markdown))[5:10]), window.Text)
	require.Equal(t, 5, window.ActualStart)
	require.Equal(t, fixture.attachment, window.AttachmentID)
}

//nolint:paralleltest // PDFium uses process-wide resources.
func TestRenditionTextHTTPReportsMissingPDFPages(t *testing.T) {
	var runner *processing.PDFTextRunner
	ts, s := newTestServer(t, func(d *api.Deps) {
		renditionTextConfig(d)
		runner = configureAutomaticPDFText(t, d)
	})
	pdf, err := os.ReadFile("../../document/testdata/scanassessment/mixed-below-ratio.pdf")
	require.NoError(t, err)
	hash, size, err := s.Blobs.WriteContext(t.Context(), bytes.NewReader(pdf))
	require.NoError(t, err)
	node, err := s.CreateFile(t.Context(), s.RootID(), "mixed.pdf", hash, size, "application/pdf")
	require.NoError(t, err)
	selector := processing.Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: processing.PDFTextProfileName}
	plan, err := runner.Service.Plan(t.Context(), selector)
	require.NoError(t, err)
	_, err = runner.Service.Start(t.Context(), processing.StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint})
	require.NoError(t, err)
	resp, body := get(t, ts, "/api/v1/search/text-coverage", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	require.Contains(t, body, `"pages_without_text":1`)
	request := map[string]any{"node_id": node.ID, "revision": node.Revision, "version_id": node.CurrentVersionID, "blob_hash": node.BlobHash, "size": node.Size, "profile": processing.PDFTextProfileName}
	resp, body = do(t, ts, http.MethodPost, "/api/v1/renditions/text", nil, request)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var receipt struct {
		Pages   []int  `json:"pages_without_text"`
		BuildID string `json:"build_id"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &receipt))
	require.Equal(t, []int{2}, receipt.Pages)
	buildID := receipt.BuildID
	request["profile"] = "archive"
	resp, body = do(t, ts, http.MethodPost, "/api/v1/renditions/text", nil, request)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var archiveReceipt struct {
		Pages []int `json:"pages_without_text"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &archiveReceipt))
	require.Contains(t, body, `"state":"unprocessed"`)
	require.Equal(t, []int{2}, archiveReceipt.Pages)
	build, err := s.RenditionBuild(t.Context(), buildID)
	require.NoError(t, err)
	for _, artifact := range build.Artifacts {
		if artifact.Role == "normalized_evidence" {
			require.NoError(t, s.Blobs.Remove(artifact.BlobHash))
		}
	}
	request["profile"] = processing.PDFTextProfileName
	resp, body = do(t, ts, http.MethodPost, "/api/v1/renditions/text", nil, request)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	require.Contains(t, body, `"state":"ready"`)
	require.NotContains(t, body, `"pages_without_text"`)
	require.Contains(t, body, `"page_coverage":"unavailable"`)
}

func TestRenditionTextHTTPKeepsUnavailableStatesDistinct(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	node := createFileWithContent(t, ts, s, "/notes.txt", "eligible original text")
	base := map[string]any{"node_id": node.ID, "revision": node.Revision,
		"version_id": node.CurrentVersionID, "blob_hash": node.BlobHash, "size": node.Size}
	resp, body := do(t, ts, http.MethodPost, "/api/v1/renditions/text", nil, base)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	require.Contains(t, body, `"state":"unconfigured"`)

	var configured config.Config
	tsConfigured, configuredStore := newTestServer(t, func(d *api.Deps) {
		renditionTextConfig(d)
		configured = d.Cfg
	})
	pdfHash, pdfSize, err := configuredStore.Blobs.WriteContext(t.Context(), strings.NewReader("%PDF unprocessed"))
	require.NoError(t, err)
	pdf, err := configuredStore.CreateFile(t.Context(), configuredStore.RootID(), "unprocessed.pdf", pdfHash, pdfSize, "application/pdf")
	require.NoError(t, err)
	request := map[string]any{"node_id": pdf.ID, "revision": pdf.Revision,
		"version_id": pdf.CurrentVersionID, "blob_hash": pdf.BlobHash, "size": pdf.Size,
		"profile": "archive"}
	for state, observed := range map[string]map[string]any{
		"failed":      {"configuration": "configured", "coverage_state": "failed"},
		"unprocessed": {"configuration": "configured", "coverage_state": "unprocessed"},
		"historical_unavailable": {"configuration": "configured", "coverage_state": "complete",
			"attachment_id": testHash("gone-attachment"), "build_id": testHash("gone-build")},
	} {
		resolved, err := configured.ProcessingProfile("archive")
		require.NoError(t, err)
		_, fingerprints, err := document.CanonicalProfile(resolved.Document)
		require.NoError(t, err)
		observed["profile_fingerprint"] = fingerprints.Profile
		request["observed"] = observed
		resp, body = do(t, tsConfigured, http.MethodPost, "/api/v1/renditions/text", nil, request)
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		require.Contains(t, body, `"state":"`+state+`"`)
	}
}

func TestRenditionTextHTTPKeepsSnapshotWithoutRenditionFrozenAfterPublication(t *testing.T) {
	t.Parallel()
	for _, sharedBuild := range []bool{false, true} {
		t.Run("shared_build="+strconv.FormatBool(sharedBuild), func(t *testing.T) {
			var cfg config.Config
			ts, s := newTestServer(t, func(d *api.Deps) { renditionTextConfig(d); cfg = d.Cfg })
			hash, size, err := s.Blobs.WriteContext(t.Context(), strings.NewReader("%PDF-1.4 synthetic source"))
			require.NoError(t, err)
			node, err := s.CreateFile(t.Context(), s.RootID(), "synthetic.pdf", hash, size, "application/pdf")
			require.NoError(t, err)
			var fixture renditionTextFixture
			if sharedBuild {
				processed, err := s.CreateFile(t.Context(), s.RootID(), "processed.pdf", hash, size, "application/pdf")
				require.NoError(t, err)
				fixture = publishRenditionTextFixture(t, s, cfg, processed)
			}
			resp, body := do(t, ts, http.MethodPost, "/api/v1/workspace/queries", nil,
				map[string]any{"query": map[string]any{}, "profile": "archive"})
			require.Equal(t, http.StatusOK, resp.StatusCode, body)
			var snapshot api.WorkspaceQueryResponse
			require.NoError(t, json.Unmarshal([]byte(body), &snapshot))
			require.NotEmpty(t, snapshot.Rows)
			row := snapshot.Rows[0]
			for _, candidate := range snapshot.Rows {
				if candidate.NodeID == node.ID {
					row = candidate
					break
				}
			}
			require.Equal(t, node.ID, row.NodeID)
			require.Equal(t, "unprocessed", row.CoverageState)
			require.Empty(t, row.CoverageAttachmentID)
			require.Empty(t, row.CoverageBuildID)
			require.Equal(t, fixture.generation, snapshot.Generation.GenerationID)
			observed := map[string]any{
				"configuration":       snapshot.Coverage.Configuration,
				"profile_fingerprint": snapshot.Coverage.ProfileFingerprint, "coverage_state": row.CoverageState,
			}
			if snapshot.Generation.GenerationID != "" {
				observed["generation_id"] = snapshot.Generation.GenerationID
			}
			request := map[string]any{"node_id": row.NodeID, "revision": row.Revision,
				"version_id": row.ContentVersionID, "blob_hash": row.BlobHash, "size": row.Size,
				"profile": "archive", "observed": observed}

			if sharedBuild {
				// The build is already in the frozen generation, but this row was not attached to it.
				fixture.attachment = testHash("later-attachment")
				require.NoError(t, s.PublishRenditionAndLexicalHeads(t.Context(), store.RenditionAttachmentRecord{
					ID: fixture.attachment, VaultID: s.VaultID(), ContentVersionID: node.CurrentVersionID,
					BuildID: fixture.build, Profile: fixture.profile, AttachedAt: "2026-09-11T12:03:00.000000000Z",
				}, store.RenditionHeadRecord{
					ContentVersionID: node.CurrentVersionID, ProcessingProfileFingerprint: fixture.profile.Fingerprint,
					AttachmentID: fixture.attachment, PublishedAt: "2026-09-11T12:04:00.000000000Z",
				}, fixture.generation))
			} else {
				fixture = publishRenditionTextFixture(t, s, cfg, node)
			}
			resp, body = do(t, ts, http.MethodPost, "/api/v1/renditions/text", nil, request)
			require.Equal(t, http.StatusOK, resp.StatusCode, body)
			var frozen map[string]any
			require.NoError(t, json.Unmarshal([]byte(body), &frozen))
			require.Equal(t, "unprocessed", frozen["state"])
			require.Empty(t, frozen["attachment_id"])
			require.Empty(t, frozen["build_id"])
			require.NotContains(t, frozen, "artifact")

			delete(request, "observed")
			resp, body = do(t, ts, http.MethodPost, "/api/v1/renditions/text", nil, request)
			require.Equal(t, http.StatusOK, resp.StatusCode, body)
			var live map[string]any
			require.NoError(t, json.Unmarshal([]byte(body), &live))
			require.Equal(t, "ready", live["state"])
			require.Equal(t, fixture.attachment, live["attachment_id"])
			require.Equal(t, fixture.build, live["build_id"])
		})
	}
}

func mustDecodeTestHash(t *testing.T, value string) []byte {
	t.Helper()
	decoded, err := hex.DecodeString(value)
	require.NoError(t, err)
	require.Len(t, decoded, 32)
	return decoded
}

func TestRenditionTextHTTPRejectsChangedNamedAndImplicitProfiles(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, renditionTextConfig)
	node := createFileWithContent(t, ts, s, "/notes.txt", "synthetic original text")
	for _, profile := range []string{"archive", ""} {
		t.Run("profile="+profile, func(t *testing.T) {
			resp, body := do(t, ts, http.MethodPost, "/api/v1/renditions/text", nil, map[string]any{
				"node_id": node.ID, "revision": node.Revision, "version_id": node.CurrentVersionID,
				"blob_hash": node.BlobHash, "size": node.Size, "profile": profile,
				"observed": map[string]any{"configuration": "configured", "profile_fingerprint": testHash("old-profile")},
			})
			require.Equal(t, http.StatusConflict, resp.StatusCode, body)
			require.Contains(t, body, `"code":"rendition_selection_stale"`)
		})
	}
}

func TestRenditionTextHTTPReportsFailedLiveProcessing(t *testing.T) {
	t.Parallel()
	provider, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: 1 << 20})
	require.NoError(t, err)
	ts, s := newTestServer(t, func(d *api.Deps) {
		renditionTextConfig(d)
		binding := d.Cfg.RenditionProfiles["primary"]
		binding.AdapterContract = "plaintext.in-process/v1"
		binding.DescriptorID = provider.Descriptor().ID
		binding.DescriptorFingerprint = provider.Descriptor().Fingerprint
		binding.TrustBoundary = string(provider.Descriptor().TrustBoundary)
		d.Cfg.RenditionProfiles["primary"] = binding
		profile, err := d.Cfg.ProcessingProfile("archive")
		require.NoError(t, err)
		d.Gate = api.NewOperationGate()
		d.Processing, err = processing.NewService(t.Context(), processing.ServiceConfig{
			Catalog: d.Store, Blobs: d.Blobs, Gate: d.Gate,
			SpoolDirectory: filepath.Join(d.VaultRoot, "blobs", "tmp"),
			Profiles: map[string]processing.ProfileConfig{"archive": {
				Profile: profile.Document, RenditionProvider: provider,
			}},
		})
		require.NoError(t, err)
	})
	// Blank evidence is rejected by the real rendition worker.
	node := createFileWithContent(t, ts, s, "/blank.txt", "   \n")
	selector := map[string]any{"node_id": node.ID, "content_version_id": node.CurrentVersionID, "profile": "archive"}
	resp, body := do(t, ts, http.MethodPost, "/api/v1/processing/plans", nil, map[string]any{"selector": selector})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var plan api.ProcessingPlan
	require.NoError(t, json.Unmarshal([]byte(body), &plan))
	resp, body = do(t, ts, http.MethodPost, "/api/v1/processing/jobs", nil, map[string]any{
		"selector": selector, "plan_fingerprint": plan.Fingerprint, "consent": true,
	})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	require.Contains(t, body, `"failure_code":"rendition_failed"`)
	request := map[string]any{"node_id": node.ID, "revision": node.Revision,
		"version_id": node.CurrentVersionID, "blob_hash": node.BlobHash, "size": node.Size}
	resp, body = do(t, ts, http.MethodPost, "/api/v1/renditions/text", nil, request)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	require.Contains(t, body, `"state":"failed"`)

	request["observed"] = map[string]any{"configuration": "configured",
		"profile_fingerprint": plan.ProfileFingerprint, "coverage_state": "unprocessed"}
	resp, body = do(t, ts, http.MethodPost, "/api/v1/renditions/text", nil, request)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	require.Contains(t, body, `"state":"unprocessed"`, "a frozen observation must not become a live failure")
}

func TestRenditionTextHTTPPreservesActiveSnapshotGenerationAcrossNewPublications(t *testing.T) {
	t.Parallel()
	var cfg config.Config
	ts, s := newTestServer(t, func(d *api.Deps) { renditionTextConfig(d); cfg = d.Cfg })

	firstHash, firstSize, err := s.Blobs.WriteContext(t.Context(), strings.NewReader("%PDF-1.7 first synthetic source"))
	require.NoError(t, err)
	firstNode, err := s.CreateFile(t.Context(), s.RootID(), "Sample.pdf", firstHash, firstSize, "application/pdf")
	require.NoError(t, err)
	secondHash, secondSize, err := s.Blobs.WriteContext(t.Context(), strings.NewReader("%PDF-1.7 second synthetic source"))
	require.NoError(t, err)
	secondNode, err := s.CreateFile(t.Context(), s.RootID(), "Links.pdf", secondHash, secondSize, "application/pdf")
	require.NoError(t, err)

	first := publishRenditionTextSourceFixture(t, s, cfg, firstNode, "Synthetic PDF preview")

	// Open a workspace query snapshot observing the first lexical generation.
	resp, encoded := do(t, ts, http.MethodPost, "/api/v1/workspace/queries", nil, map[string]any{
		"query":     map[string]any{"v": 1, "mode": "lexical", "syntax": "advanced", "text": "Sample"},
		"page_size": 100,
	})
	require.Equal(t, http.StatusOK, resp.StatusCode, encoded)
	var page api.WorkspaceQueryResponse
	require.NoError(t, json.Unmarshal([]byte(encoded), &page))
	require.Equal(t, "rendition", page.Generation.Kind)
	require.Equal(t, first.generation, page.Generation.GenerationID)
	require.Len(t, page.Rows, 1)
	row := page.Rows[0]
	require.Equal(t, firstNode.ID, row.NodeID)
	require.Equal(t, first.attachment, row.CoverageAttachmentID)
	require.Equal(t, first.build, row.CoverageBuildID)

	// Publishing an unrelated rendition advances the lexical head and collects
	// unpinned superseded generations; the live snapshot must keep its pinned generation readable.
	second := publishRenditionTextSourceFixture(t, s, cfg, secondNode, "Second synthetic PDF")
	require.NotEqual(t, first.generation, second.generation)

	resp, encoded = do(t, ts, http.MethodPost, "/api/v1/renditions/text", nil, map[string]any{
		"node_id":    row.NodeID,
		"revision":   row.Revision,
		"version_id": row.ContentVersionID,
		"blob_hash":  row.BlobHash,
		"size":       row.Size,
		"observed": map[string]any{
			"configuration":       page.Coverage.Configuration,
			"profile_fingerprint": page.Coverage.ProfileFingerprint,
			"generation_id":       page.Generation.GenerationID,
			"coverage_state":      row.CoverageState,
			"attachment_id":       row.CoverageAttachmentID,
			"build_id":            row.CoverageBuildID,
		},
	})
	require.Equal(t, http.StatusOK, resp.StatusCode, encoded)
	var receipt struct {
		State    string `json:"state"`
		Artifact struct {
			ID string `json:"id"`
		} `json:"artifact"`
	}
	require.NoError(t, json.Unmarshal([]byte(encoded), &receipt))
	require.Equal(t, "ready", receipt.State)
	require.Equal(t, first.artifact, receipt.Artifact.ID)

	params := url.Values{
		"node_id":             {strconv.FormatInt(row.NodeID, 10)},
		"revision":            {strconv.FormatInt(row.Revision, 10)},
		"version_id":          {row.ContentVersionID},
		"blob_hash":           {row.BlobHash},
		"size":                {strconv.FormatInt(row.Size, 10)},
		"profile_fingerprint": {page.Coverage.ProfileFingerprint},
		"generation_id":       {page.Generation.GenerationID},
		"attachment_id":       {row.CoverageAttachmentID},
		"build_id":            {row.CoverageBuildID},
		"artifact_id":         {receipt.Artifact.ID},
	}
	contentResp, content := get(t, ts, "/api/v1/renditions/text/content?"+params.Encode(), nil)
	require.Equal(t, http.StatusOK, contentResp.StatusCode, content)
	require.Equal(t, first.markdown, []byte(content))
}

func configureAutomaticPDFText(t *testing.T, d *api.Deps) *processing.PDFTextRunner {
	t.Helper()
	name, profile, err := processing.NewPDFTextProfile()
	require.NoError(t, err)
	d.Gate = api.NewOperationGate()
	service, err := processing.NewService(t.Context(), processing.ServiceConfig{Catalog: d.Store, Blobs: d.Blobs, Gate: d.Gate, SpoolDirectory: filepath.Join(d.VaultRoot, "blobs", "tmp"), Profiles: map[string]processing.ProfileConfig{name: profile}})
	require.NoError(t, err)
	t.Cleanup(service.Stop)
	runner := &processing.PDFTextRunner{Service: service}
	d.Processing = service
	d.PDFText = runner
	require.NoError(t, runner.Initialize(t.Context()))
	return runner
}
