package api_test

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/document/plaintext"
	"go.kenn.io/docbank/document/vision"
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
	node := createStoredFile(t, s, s.RootID(), "synthetic.pdf", "%PDF-1.4 synthetic source", "application/pdf")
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

func TestRenditionTextHTTPExactRendition(t *testing.T) {
	t.Parallel()
	var cfg config.Config
	ts, s := newTestServer(t, func(d *api.Deps) {
		renditionTextConfig(d)
		cfg = d.Cfg
		configureLoomManualTestService(t, nil)(d)
	})
	node := createStoredFile(t, s, s.RootID(), "synthetic.pdf", "%PDF-1.4 synthetic source", "application/pdf")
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
	window := decodeReply[api.RenditionTextWindow](t, http.StatusOK, resp, encoded)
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
	pdf := createStoredFile(t, configuredStore, configuredStore.RootID(), "unprocessed.pdf", "%PDF unprocessed", "application/pdf")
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
			snapshot := decodeReply[api.WorkspaceQueryResponse](t, http.StatusOK, resp, body)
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
			frozen := decodeReply[map[string]any](t, http.StatusOK, resp, body)
			require.Equal(t, "unprocessed", frozen["state"])
			require.Empty(t, frozen["attachment_id"])
			require.Empty(t, frozen["build_id"])
			require.NotContains(t, frozen, "artifact")

			delete(request, "observed")
			resp, body = do(t, ts, http.MethodPost, "/api/v1/renditions/text", nil, request)
			live := decodeReply[map[string]any](t, http.StatusOK, resp, body)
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
	plan := decodeReply[api.ProcessingPlan](t, http.StatusOK, resp, body)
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

	firstNode := createStoredFile(t, s, s.RootID(), "Sample.pdf", "%PDF-1.7 first synthetic source", "application/pdf")
	secondNode := createStoredFile(t, s, s.RootID(), "Links.pdf", "%PDF-1.7 second synthetic source", "application/pdf")

	first := publishRenditionTextSourceFixture(t, s, cfg, firstNode, "Synthetic PDF preview")

	// Open a workspace query snapshot observing the first lexical generation.
	resp, encoded := do(t, ts, http.MethodPost, "/api/v1/workspace/queries", nil, map[string]any{
		"query":     map[string]any{"v": 1, "mode": "lexical", "syntax": "advanced", "text": "Sample"},
		"page_size": 100,
	})
	page := decodeReply[api.WorkspaceQueryResponse](t, http.StatusOK, resp, encoded)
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

type scannedReaderFixture struct {
	ts      *httptest.Server
	cfg     config.Config
	pages   string
	blank   *atomic.Bool // makes the reader find no words
	process func(store.Node, string)
	add     func(name, mediaType string, data []byte) store.Node
	// text answers the receipt's profile, state, and Markdown for a request with extra fields.
	text func(store.Node, map[string]any) (string, string, string)
}

const scannedWords = "LEASE AGREEMENT scanned words"

// newScannedReaderFixture serves an image reader and its scanned PDF reader. textChars bounds the
// built-in PDF text profile when positive.
func newScannedReaderFixture(t *testing.T, textChars int) scannedReaderFixture {
	t.Helper()
	blank := new(atomic.Bool)
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		reply := `{"text":"` + scannedWords + `"}`
		if blank.Load() {
			reply = `{"text":""}`
		}
		if mediatest.IsVisionProbe(body) {
			reply = "red,blue"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(mediatest.VisionCompletion(reply))
	}))
	t.Cleanup(endpoint.Close)
	pagesName := config.ImageReaderProfile + "-pdf-pages"
	var (
		cfg     config.Config
		service *processing.Service
	)
	ts, s := newTestServer(t, func(d *api.Deps) {
		var err error
		cfg, err = d.Cfg.WithImageReader(config.ImageReaderConfig{Manager: "Example", Provider: "Provider", Model: "synthetic", Endpoint: endpoint.URL, CredentialEnv: "READER_KEY"})
		require.NoError(t, err)
		cfg, err = cfg.WithPDFReader(config.ImageReaderProfile)
		require.NoError(t, err)
		d.Cfg = cfg
		textName, textProfile, err := processing.NewPDFTextProfile()
		require.NoError(t, err)
		if textChars > 0 {
			textProfile.Profile.EvidenceLexical.MaxDocumentChars = textChars
		}
		profiles := map[string]processing.ProfileConfig{textName: textProfile}
		for name, task := range map[string]string{config.ImageReaderProfile: vision.ProviderID, pagesName: document.PDFPagesProviderID} {
			provider, err := vision.New(vision.Profile{DescriptorID: task, Origin: endpoint.URL, Model: "synthetic", TrustBoundary: document.RenditionTrustOperatorNetwork, RequestTimeout: time.Minute, MaxResponseBytes: 1 << 20}, nil, endpoint.Client())
			require.NoError(t, err)
			// The daemon's own profile, so a request naming it finds what it saved.
			resolved, err := cfg.ProcessingProfile(name)
			require.NoError(t, err)
			profiles[name] = processing.ProfileConfig{Profile: resolved.Document, RenditionProvider: provider, RenditionDisclosure: processing.RuntimeDisclosure{Endpoint: endpoint.URL}}
		}
		d.Gate = api.NewOperationGate()
		service, err = processing.NewService(t.Context(), processing.ServiceConfig{Catalog: d.Store, Blobs: d.Blobs, Gate: d.Gate, SpoolDirectory: filepath.Join(d.VaultRoot, "blobs", "tmp"), Profiles: profiles})
		require.NoError(t, err)
		t.Cleanup(service.Stop)
		d.Processing = service
		d.PDFReader = &processing.ImageReaderSetup{Service: service, Profile: pagesName}
	})
	process := func(node store.Node, profile string) {
		selector := processing.Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: profile}
		plan, err := service.Plan(t.Context(), selector)
		require.NoError(t, err)
		_, err = service.Start(t.Context(), processing.StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
		require.NoError(t, err)
	}
	add := func(name, mediaType string, data []byte) store.Node {
		hash, size, err := s.Blobs.WriteContext(t.Context(), bytes.NewReader(data))
		require.NoError(t, err)
		node, err := s.CreateFile(t.Context(), s.RootID(), name, hash, size, mediaType)
		require.NoError(t, err)
		process(node, processing.PDFTextProfileName)
		return node
	}
	text := func(node store.Node, extra map[string]any) (string, string, string) {
		request := map[string]any{"node_id": node.ID, "revision": node.Revision, "version_id": node.CurrentVersionID, "blob_hash": node.BlobHash, "size": node.Size}
		maps.Copy(request, extra)
		resp, body := do(t, ts, http.MethodPost, "/api/v1/renditions/text", nil, request)
		receipt := decodeReply[struct {
			State   string `json:"state"`
			Profile struct {
				Name        string `json:"name"`
				Fingerprint string `json:"fingerprint"`
			} `json:"profile"`
			Substituted  bool   `json:"pdf_text_substituted"`
			AttachmentID string `json:"attachment_id"`
			BuildID      string `json:"build_id"`
			Artifact     struct {
				ID     string `json:"id"`
				SHA256 string `json:"sha256"`
			} `json:"artifact"`
		}](t, http.StatusOK, resp, body)
		assert.Equal(t, extra["observed"] != nil, receipt.Substituted, node.Name)
		if receipt.State != "ready" {
			return receipt.Profile.Name, receipt.State, ""
		}
		params := url.Values{
			"node_id": {strconv.FormatInt(node.ID, 10)}, "revision": {strconv.FormatInt(node.Revision, 10)},
			"version_id": {node.CurrentVersionID}, "blob_hash": {node.BlobHash}, "size": {strconv.FormatInt(node.Size, 10)},
			"profile_fingerprint": {receipt.Profile.Fingerprint}, "attachment_id": {receipt.AttachmentID},
			"build_id": {receipt.BuildID}, "artifact_id": {receipt.Artifact.ID},
		}
		content, markdown := get(t, ts, "/api/v1/renditions/text/content?"+params.Encode(), nil)
		require.Equal(t, http.StatusOK, content.StatusCode, markdown)
		assert.Equal(t, receipt.Artifact.SHA256, content.Header.Get("X-Docbank-Rendition-Sha256"))
		return receipt.Profile.Name, receipt.State, markdown
	}
	return scannedReaderFixture{ts: ts, cfg: cfg, pages: pagesName, blank: blank, process: process, add: add, text: text}
}

//nolint:paralleltest // PDFium uses process-wide resources.
func TestRenditionTextHTTPReadsPDFsWhenTheDefaultProfileCannot(t *testing.T) {
	f := newScannedReaderFixture(t, 0)
	cfg, pagesName, process, add, text := f.cfg, f.pages, f.process, f.add, f.text
	fixture := func(name string) store.Node {
		data, err := os.ReadFile("../../document/testdata/scanassessment/" + name)
		require.NoError(t, err)
		return add(name, "application/pdf", data)
	}
	digital, scanned, mixed := fixture("born-digital.pdf"), fixture("image-only.pdf"), fixture("mixed-below-ratio.pdf")
	// Every page is a scan with a typed stamp, so the reader reads all of them.
	stamped := add("stamped.pdf", "application/pdf", mediatest.PDFScanPages(2, "Exhibit stamp on the first scanned page", "Exhibit stamp on the second scanned page"))
	// The reader stops after 20 pages; only the text layer has page 21.
	long := add("long.pdf", "application/pdf", mediatest.PDFScanPages(21, append(make([]string, 20), "Typed appendix on the twenty-first page")...))

	// A declared media type may carry parameters.
	data, err := os.ReadFile("../../document/testdata/scanassessment/mixed-below-ratio.pdf")
	require.NoError(t, err)
	declared := add("declared.pdf", "application/pdf; version=1.7", append(data, '\n'))

	name, state, _ := text(scanned, nil)
	assert.Equal(t, []string{processing.PDFTextProfileName, "verified_empty"}, []string{name, state})

	for _, node := range []store.Node{digital, scanned, mixed, stamped, long, declared} {
		process(node, pagesName)
	}
	for _, want := range []struct {
		node    store.Node
		profile string
		shows   []string
	}{
		{digital, processing.PDFTextProfileName, nil},
		{scanned, pagesName, []string{scannedWords}},
		{stamped, pagesName, []string{scannedWords}},
		// The reader skips the typed page of one and stops after 20 pages of the other.
		{mixed, pagesName, []string{scannedWords, "Mixed synthetic pages contain readable text."}},
		{long, pagesName, []string{scannedWords, "Typed appendix on the twenty-first page"}},
		{declared, pagesName, []string{scannedWords, "Mixed synthetic pages contain readable text."}},
	} {
		var markdown string
		name, state, markdown = text(want.node, nil)
		assert.Equal(t, []string{want.profile, "ready"}, []string{name, state}, want.node.Name)
		for _, words := range want.shows {
			// Saved Markdown escapes punctuation.
			assert.Contains(t, strings.ReplaceAll(markdown, `\`, ""), words, want.node.Name)
		}
	}

	// Naming the scanned reader shows only what it read, even when that is nothing.
	named := map[string]any{"profile": pagesName}
	_, _, markdown := text(mixed, named)
	assert.NotContains(t, markdown, "Mixed synthetic pages")
	f.blank.Store(true)
	unread := add("unread.pdf", "application/pdf", append(data, "\n\n"...))
	process(unread, pagesName)
	name, state, _ = text(unread, named)
	assert.Equal(t, []string{pagesName, "verified_empty"}, []string{name, state})

	// A search result's saved coverage names the photo reader, which recorded no rendition.
	resolved, err := cfg.ProcessingProfile(config.ImageReaderProfile)
	require.NoError(t, err)
	_, fingerprints, err := document.CanonicalProfile(resolved.Document)
	require.NoError(t, err)
	name, state, _ = text(scanned, map[string]any{"observed": map[string]any{"configuration": "configured", "profile_fingerprint": fingerprints.Profile, "coverage_state": "unprocessed"}})
	assert.Equal(t, []string{pagesName, "ready"}, []string{name, state})
}

//nolint:paralleltest // PDFium uses process-wide resources.
func TestRenditionTextHTTPBoundsCombinedPDFText(t *testing.T) {
	// The typed page and the scanned reading each fit; together they don't.
	f := newScannedReaderFixture(t, 60)
	data, err := os.ReadFile("../../document/testdata/scanassessment/mixed-below-ratio.pdf")
	require.NoError(t, err)
	node := f.add("mixed.pdf", "application/pdf", data)
	f.process(node, f.pages)

	resp, body := do(t, f.ts, http.MethodPost, "/api/v1/renditions/text", nil, map[string]any{"node_id": node.ID,
		"revision": node.Revision, "version_id": node.CurrentVersionID, "blob_hash": node.BlobHash, "size": node.Size})
	assert.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode, body)
	assert.Contains(t, body, `"code":"rendition_text_too_large"`)
}

func TestRenditionTextHTTPKeepsDefaultProfilesThatReadPDFs(t *testing.T) {
	t.Parallel()
	var cfg config.Config
	ts, s := newTestServer(t, func(d *api.Deps) {
		renditionTextConfig(d)
		var err error
		cfg, err = d.Cfg.WithImageReader(config.ImageReaderConfig{Manager: "Example", Provider: "Provider", Model: "synthetic", Endpoint: "http://127.0.0.1:4100", CredentialEnv: "READER_KEY"})
		require.NoError(t, err)
		d.Cfg = cfg
		_, textProfile, err := processing.NewPDFTextProfile()
		require.NoError(t, err)
		photo, err := vision.New(vision.Profile{DescriptorID: vision.ProviderID, Origin: "http://127.0.0.1:4100", Model: "synthetic", TrustBoundary: document.RenditionTrustOperatorNetwork, RequestTimeout: time.Minute, MaxResponseBytes: 1 << 20}, nil, http.DefaultClient)
		require.NoError(t, err)
		photoProfile := processingTestProfile(photo.Descriptor())
		photoProfile.Rendition.Name = config.ImageReaderProfile
		photoProfile.Rendition.AdapterContract = vision.AdapterContract
		photoProfile.Rendition.DiscloseFilename = false
		photoProfile.RetentionDisclosure.RetainSanitizedMarkdown = false
		d.Gate = api.NewOperationGate()
		d.Processing, err = processing.NewService(t.Context(), processing.ServiceConfig{Catalog: d.Store, Blobs: d.Blobs, Gate: d.Gate, SpoolDirectory: filepath.Join(d.VaultRoot, "blobs", "tmp"), Profiles: map[string]processing.ProfileConfig{
			"archive":                     textProfile,
			processing.PDFTextProfileName: textProfile,
			config.ImageReaderProfile:     {Profile: photoProfile, RenditionProvider: photo, RenditionDisclosure: processing.RuntimeDisclosure{Endpoint: "http://127.0.0.1:4100"}},
		}})
		require.NoError(t, err)
		t.Cleanup(d.Processing.Stop)
	})
	node := createStoredFile(t, s, s.RootID(), "synthetic.pdf", "%PDF-1.4 synthetic source", "application/pdf")
	request := map[string]any{"node_id": node.ID, "revision": node.Revision, "version_id": node.CurrentVersionID, "blob_hash": node.BlobHash, "size": node.Size}
	text := func(want int) string {
		resp, body := do(t, ts, http.MethodPost, "/api/v1/renditions/text", nil, request)
		require.Equal(t, want, resp.StatusCode, body)
		return body
	}
	// A reader that hasn't processed the file leaves the built-in text on screen.
	assert.Contains(t, text(http.StatusOK), `"name":"docbank-pdf-text"`)
	archive := publishRenditionTextFixture(t, s, cfg, node)
	body := text(http.StatusOK)
	assert.Contains(t, body, `"name":"archive"`)
	assert.Contains(t, body, `"state":"ready"`)

	// A saved result claiming a profile without naming it is refused.
	request["observed"] = map[string]any{"configuration": "configured"}
	assert.Contains(t, text(http.StatusUnprocessableEntity), `"code":"invalid_rendition_selection"`)
	delete(request, "observed")

	cfg.ProcessingProfiles["binder"] = cfg.ProcessingProfiles["archive"]
	assert.Contains(t, text(http.StatusOK), `"name":"docbank-pdf-text"`)

	// A saved result under the same default is answered again.
	request["observed"] = map[string]any{"configuration": "profile_required"}
	assert.Contains(t, text(http.StatusOK), `"name":"docbank-pdf-text"`)

	// One saved when "archive" was the only default keeps what it recorded.
	request["observed"] = map[string]any{"configuration": "configured",
		"profile_fingerprint": archive.profile.Fingerprint, "coverage_state": "unprocessed"}
	body = text(http.StatusOK)
	assert.Contains(t, body, `"state":"unprocessed"`)
	assert.Contains(t, body, `"fingerprint":"`+archive.profile.Fingerprint+`"`)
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
