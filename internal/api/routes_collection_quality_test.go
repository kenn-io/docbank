package api_test

import (
	"bytes"
	"encoding/json/v2"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/vision"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/processing"
)

func collectionCoverageConfig(d *api.Deps, names ...string) {
	d.Cfg.RetrievalProfiles = map[string]config.RetrievalProfileConfig{"local": {LexicalLimit: 10, VectorLimit: 10}}
	d.Cfg.ProcessingProfiles = map[string]config.ProcessingProfileConfig{}
	for _, name := range names {
		d.Cfg.ProcessingProfiles[name] = config.ProcessingProfileConfig{
			Retrieval: "local", AttachmentPolicyFingerprint: strings.Repeat("a", 64), CompletenessFingerprint: strings.Repeat("b", 64),
			ConsentFingerprint: strings.Repeat("c", 64), LexicalSegmenterFingerprint: strings.Repeat("d", 64),
			MaxDocumentChars: 100000, MaxSegmentRunes: 100, MaxUnitRunes: 1000,
			NormalizerFingerprint: strings.Repeat("e", 64), SanitizerFingerprint: strings.Repeat("f", 64), TrustBoundary: "vault",
		}
	}
}

func TestCollectionQualityHTTPConfigurationAndCoverage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                   string
		profiles               []string
		query, state, selected string
	}{
		{name: "unconfigured", state: "unconfigured"},
		{name: "one", profiles: []string{"archive"}, state: "configured", selected: "archive"},
		{name: "multiple", profiles: []string{"first", "second"}, state: "profile_required"},
		{name: "explicit", profiles: []string{"first", "second"}, query: "?profile=second", state: "configured", selected: "second"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := newTestServer(t, func(d *api.Deps) { collectionCoverageConfig(d, tc.profiles...) })
			imported := importCollection(t, ts.URL, ts.Client(), "manual.txt", "synthetic manual", nil)
			for _, suffix := range []string{"", "/quality", "/members"} {
				raw := getJSON[map[string]any](t, ts, "/api/v1/collections/"+imported.IngestID+suffix+tc.query)
				collection := raw
				if suffix != "" {
					var ok bool
					collection, ok = raw["collection"].(map[string]any)
					require.True(t, ok)
				}
				if suffix != "/quality" {
					assert.NotContains(t, collection, "coverage")
					continue
				}
				require.Contains(t, collection, "coverage")
				coverage, ok := collection["coverage"].(map[string]any)
				require.True(t, ok)
				assert.Equal(t, tc.state, coverage["configuration"])
				assert.Equal(t, tc.selected, coverage["profile"])
				if tc.state == "configured" {
					require.NotNil(t, coverage["counts"])
					counts, ok := coverage["counts"].(map[string]any)
					require.True(t, ok)
					// This HTTP fixture imports bytes but starts no extraction worker.
					assert.InDelta(t, 1, counts["unprocessed"], 0)
				} else {
					assert.Nil(t, coverage["counts"])
				}
			}
			page := getJSON[map[string]any](t, ts, "/api/v1/collections"+tc.query)
			items, ok := page["items"].([]any)
			require.True(t, ok)
			require.Len(t, items, 1)
			item, ok := items[0].(map[string]any)
			require.True(t, ok)
			assert.NotContains(t, item, "coverage")
		})
	}
}

func TestCollectionQualityHTTPRejectsUnknownInputsAndMissingAuth(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, nil)
	imported := importCollection(t, ts.URL, ts.Client(), "manual.txt", "synthetic manual", nil)
	base := "/api/v1/collections/" + imported.IngestID
	for _, suffix := range []string{"/quality?profile=unknown", "/quality?fields=unknown", "/quality?fields=size,size"} {
		resp, body := get(t, ts, base+suffix, nil)
		assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
	}
	resp, body := get(t, ts, base+"/quality", map[string]string{"X-Api-Key": ""})
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, body)
}

func TestCollectionQualityKeepsAutomaticPDFProfileUnconfigured(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, func(d *api.Deps) { configureAutomaticPDFText(t, d) })
	imported := importCollection(t, ts.URL, ts.Client(), "manual.txt", "synthetic manual", nil)
	resp, body := get(t, ts, "/api/v1/collections/"+imported.IngestID+"/quality", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var quality struct {
		Collection struct {
			Coverage api.ProcessingCoverage `json:"coverage"`
		} `json:"collection"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &quality))
	require.Equal(t, "unconfigured", quality.Collection.Coverage.Configuration)
	require.Empty(t, quality.Collection.Coverage.Profile)
	require.Nil(t, quality.Collection.Coverage.Counts)

	// Its lists measure with the profile the Text tab reads.
	resp, body = do(t, ts, http.MethodPost, "/api/v1/workspace/queries", nil, map[string]any{"query": map[string]any{}})
	require.False(t, decodeReply[api.WorkspaceQueryResponse](t, http.StatusOK, resp, body).Coverage.TextDefaultDiffers)
}

//nolint:paralleltest // PDFium uses process-wide resources.
func TestCollectionQualityDoesNotMeasureDocumentsAgainstPhotoReader(t *testing.T) {
	var runner *processing.PDFTextRunner
	ts, _ := newTestServer(t, func(d *api.Deps) {
		runner = configureAutomaticPDFText(t, d)
		withReader, err := d.Cfg.WithImageReader(config.ImageReaderConfig{Manager: "Example", Provider: "Provider", Model: "synthetic", Endpoint: "http://127.0.0.1:4100", CredentialEnv: "READER_KEY"})
		require.NoError(t, err)
		d.Cfg, err = withReader.WithPDFReader(config.ImageReaderProfile)
		require.NoError(t, err)
	})
	imported := importCollection(t, ts.URL, ts.Client(), "manual.txt", "synthetic manual", nil)
	quality := func(query string) api.ProcessingCoverage {
		resp, body := get(t, ts, "/api/v1/collections/"+imported.IngestID+"/quality"+query, nil)
		reply := decodeReply[struct {
			Collection struct {
				Coverage api.ProcessingCoverage `json:"coverage"`
			} `json:"collection"`
		}](t, http.StatusOK, resp, body)
		return reply.Collection.Coverage
	}
	byDefault := quality("")
	require.Equal(t, "unconfigured", byDefault.Configuration)
	require.Nil(t, byDefault.Counts)
	require.Equal(t, []string{config.ImageReaderProfile, config.ImageReaderProfile + "-pdf-pages"}, byDefault.Profiles)
	require.Equal(t, config.ImageReaderProfile, quality("?profile="+config.ImageReaderProfile).Profile)

	// The Text coverage filter measures with the built-in PDF reader.
	builtin := runner.Service.Profiles()
	require.Len(t, builtin, 1)
	resp, body := do(t, ts, http.MethodPost, "/api/v1/workspace/queries", nil, map[string]any{"query": map[string]any{}})
	snapshot := decodeReply[api.WorkspaceQueryResponse](t, http.StatusOK, resp, body)
	require.Equal(t, builtin[0].Fingerprint, snapshot.Coverage.ProfileFingerprint)
	require.True(t, snapshot.Coverage.TextDefaultDiffers)
}

func TestCollectionQualityKeepsCustomTextProfileBesidePhotoReader(t *testing.T) {
	t.Parallel()
	var cfg config.Config
	ts, s := newTestServer(t, func(d *api.Deps) {
		renditionTextConfig(d)
		var err error
		d.Cfg, err = d.Cfg.WithImageReader(config.ImageReaderConfig{Manager: "Example", Provider: "Provider", Model: "synthetic", Endpoint: "http://127.0.0.1:4100", CredentialEnv: "READER_KEY"})
		require.NoError(t, err)
		cfg = d.Cfg
	})
	node := createStoredFile(t, s, s.RootID(), "notes.txt", "synthetic notes", "text/plain")
	publishRenditionTextFixture(t, s, cfg, node)

	resp, body := do(t, ts, http.MethodPost, "/api/v1/workspace/queries", nil, map[string]any{"query": map[string]any{}})
	snapshot := decodeReply[api.WorkspaceQueryResponse](t, http.StatusOK, resp, body)
	require.Len(t, snapshot.Rows, 1)
	row := snapshot.Rows[0]
	require.Equal(t, "complete", row.CoverageState)
	require.True(t, snapshot.Coverage.TextDefaultDiffers)

	// Sending the list's observation explicitly still shows the text the list counted.
	resp, body = do(t, ts, http.MethodPost, "/api/v1/renditions/text", nil, map[string]any{
		"node_id": node.ID, "revision": node.Revision, "version_id": node.CurrentVersionID,
		"blob_hash": node.BlobHash, "size": node.Size,
		"observed": map[string]any{"configuration": snapshot.Coverage.Configuration,
			"profile_fingerprint": snapshot.Coverage.ProfileFingerprint, "coverage_state": row.CoverageState,
			"attachment_id": row.CoverageAttachmentID, "build_id": row.CoverageBuildID}})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	require.Contains(t, body, `"state":"ready"`)
}

//nolint:paralleltest // PDFium uses process-wide resources.
func TestWorkspaceSnapshotDoesNotHideBuiltinPDFTextWithCustomProfileBesidePhotoReader(t *testing.T) {
	var service *processing.Service
	ts, s := newTestServer(t, func(d *api.Deps) {
		renditionTextConfig(d)
		var err error
		d.Cfg, err = d.Cfg.WithImageReader(config.ImageReaderConfig{Manager: "Example", Provider: "Provider", Model: "synthetic", Endpoint: "http://127.0.0.1:4100", CredentialEnv: "READER_KEY"})
		require.NoError(t, err)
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
		service, err = processing.NewService(t.Context(), processing.ServiceConfig{Catalog: d.Store, Blobs: d.Blobs, Gate: d.Gate, SpoolDirectory: filepath.Join(d.VaultRoot, "blobs", "tmp"), Profiles: map[string]processing.ProfileConfig{
			processing.PDFTextProfileName: textProfile,
			config.ImageReaderProfile:     {Profile: photoProfile, RenditionProvider: photo, RenditionDisclosure: processing.RuntimeDisclosure{Endpoint: "http://127.0.0.1:4100"}},
		}})
		require.NoError(t, err)
		t.Cleanup(service.Stop)
		d.Processing = service
	})

	data, err := os.ReadFile("../../document/testdata/scanassessment/born-digital.pdf")
	require.NoError(t, err)
	hash, size, err := s.Blobs.WriteContext(t.Context(), bytes.NewReader(data))
	require.NoError(t, err)
	node, err := s.CreateFile(t.Context(), s.RootID(), "born-digital.pdf", hash, size, "application/pdf")
	require.NoError(t, err)
	selector := processing.Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: processing.PDFTextProfileName}
	plan, err := service.Plan(t.Context(), selector)
	require.NoError(t, err)
	_, err = service.Start(t.Context(), processing.StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
	require.NoError(t, err)

	resp, body := do(t, ts, http.MethodPost, "/api/v1/workspace/queries", nil, map[string]any{"query": map[string]any{}})
	snapshot := decodeReply[api.WorkspaceQueryResponse](t, http.StatusOK, resp, body)
	require.Len(t, snapshot.Rows, 1)
	row := snapshot.Rows[0]
	require.Equal(t, "unprocessed", row.CoverageState)

	// Mimic the web Text tab: forward snapshot observation only when text_default_differs is false.
	req := map[string]any{
		"node_id": node.ID, "revision": node.Revision, "version_id": node.CurrentVersionID,
		"blob_hash": node.BlobHash, "size": node.Size,
	}
	if !snapshot.Coverage.TextDefaultDiffers {
		observed := map[string]any{
			"configuration":       snapshot.Coverage.Configuration,
			"profile_fingerprint": snapshot.Coverage.ProfileFingerprint,
			"coverage_state":      row.CoverageState,
		}
		if row.CoverageAttachmentID != "" {
			observed["attachment_id"] = row.CoverageAttachmentID
		}
		if row.CoverageBuildID != "" {
			observed["build_id"] = row.CoverageBuildID
		}
		req["observed"] = observed
	}
	resp, body = do(t, ts, http.MethodPost, "/api/v1/renditions/text", nil, req)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	assert.True(t, snapshot.Coverage.TextDefaultDiffers)
	assert.Contains(t, body, `"state":"ready"`)
	assert.Contains(t, body, `"name":"docbank-pdf-text"`)
}
