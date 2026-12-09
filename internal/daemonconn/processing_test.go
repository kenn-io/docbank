package daemonconn_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/store"
)

const processingStreamVersionID = "11111111-1111-4111-8111-111111111111"
const processingStreamProfile = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"

func TestProcessingClientUsesTypedRoutesAndVerifiesRenditionStream(t *testing.T) {
	const versionID = "11111111-1111-4111-8111-111111111111"
	const attachmentID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const buildID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	const artifactID = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	const jobID = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	const profileFingerprint = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	body := []byte("# Needle\n\nneedle\n\n---\n\nAfter the horizontal rule.\n")
	bodyHash := sha256.Sum256(body)
	rendered, _, err := document.EnvelopeRenditionV1(document.RenditionV1{
		ContractVersion: document.RenditionContractV1, Completeness: document.EvidenceComplete,
		EvidenceChecksum: profileFingerprint, Markdown: body, MarkdownChecksum: hex.EncodeToString(bodyHash[:]),
		Units: []document.NormalizedUnitV1{{EvidenceUnitID: "section:000000", Order: 0,
			Text: string(body), Locator: document.EvidenceLocatorV1{Kind: document.EvidenceLocatorSection,
				IndexOrigin: document.EvidenceIndexOriginNone}}},
	}, document.RenditionEnvelopeV1{BuildID: buildID, SourceSHA256: artifactID,
		SourceFormat: "txt", SourceMediaType: "text/plain",
		RenditionRequestFingerprint: profileFingerprint, EvidenceLexicalFingerprint: jobID,
		NormalizedEvidenceContract: document.NormalizedEvidenceContractV1, UnitKind: document.EvidenceUnitSection})
	require.NoError(t, err)
	renditionBody := string(rendered.Markdown)
	renderedHash := sha256.Sum256([]byte(renditionBody))
	headerCompleteness := "complete"
	headerVersionID := versionID
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, serverKey, r.Header.Get("X-Api-Key"))
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/processing/profiles":
			_ = json.MarshalWrite(w, []api.ProcessingProfileSummary{{Name: "private",
				Fingerprint: profileFingerprint, Rendition: true, EmbeddingBindings: []string{}}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/processing/plans":
			_ = json.MarshalWrite(w, api.ProcessingPlan{Fingerprint: profileFingerprint,
				VaultUID: versionID, Selector: api.ProcessingSelector{NodeID: 7,
					ContentVersionID: versionID, Profile: "private"}, ProfileFingerprint: profileFingerprint,
				Flow: []api.ProcessingFlowHop{}, DisclosedClasses: []string{}, RetainedClasses: []string{},
				ConsentRequired: true})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/processing/consent/grants":
			_ = json.MarshalWrite(w, api.ProcessingConsentGrant{PlanFingerprint: profileFingerprint,
				ProfileFingerprint: profileFingerprint})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/processing/consent/revocations":
			_ = json.MarshalWrite(w, api.ProcessingConsentRevocation{RevokedAt: "2026-08-28T00:00:00Z"})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/derivatives/purge-plans":
			_ = json.MarshalWrite(w, api.DerivativePurgePlan{Fingerprint: profileFingerprint,
				VaultUID: versionID, AttachmentIDs: []string{attachmentID},
				ImmutableBackupCopiesUntouched: true})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/derivatives/purge-jobs":
			w.Header().Set("Content-Type", "application/x-ndjson")
			receipt := api.DerivativePurgeReceipt{ID: jobID,
				PlanFingerprint: profileFingerprint, RemovedAttachments: 1,
				ImmutableBackupCopiesUntouched: true}
			_ = json.MarshalWrite(w, api.DerivativePurgeEvent{Sequence: 1, Type: "result",
				Receipt: &receipt, Terminal: true})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/processing/jobs":
			w.Header().Set("Content-Type", "application/x-ndjson")
			job := api.ProcessingJob{ID: jobID, AttachmentID: attachmentID,
				EmbeddingJobIDs: []string{}, ProfileFingerprint: profileFingerprint, ContentVersionID: versionID}
			status := api.ProcessingStatus{JobID: jobID, State: "completed", Phase: "published",
				EmbeddingJobIDs: []string{}}
			_ = json.MarshalWrite(w, api.ProcessingJobEvent{Sequence: 1, Type: "job", Job: &job})
			_ = json.MarshalWrite(w, api.ProcessingJobEvent{Sequence: 2, Type: "status",
				Status: &status, Terminal: true})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/processing/jobs/"+jobID:
			_ = json.MarshalWrite(w, api.ProcessingStatus{JobID: jobID, State: "completed",
				Phase: "published", EmbeddingJobIDs: []string{}})
		case (r.Method == http.MethodGet && r.URL.Path == "/api/v1/renditions/"+attachmentID) ||
			(r.Method == http.MethodPost && r.URL.Path == "/api/v1/renditions/select"):
			if r.Method == http.MethodPost {
				var request api.RenditionSelectorRequest
				if err := json.UnmarshalRead(r.Body, &request); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				if request.Selector != (api.ProcessingSelector{NodeID: 7, ContentVersionID: versionID, Profile: "private"}) {
					http.Error(w, "unexpected rendition selector", http.StatusBadRequest)
					return
				}
			}
			w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
			w.Header().Set(api.RenditionAttachmentHeader, attachmentID)
			w.Header().Set(api.RenditionBuildHeader, buildID)
			w.Header().Set(api.RenditionArtifactHeader, artifactID)
			w.Header().Set(api.RenditionProfileHeader, profileFingerprint)
			w.Header().Set(api.RenditionCompletenessHeader, headerCompleteness)
			w.Header().Set(api.RenditionWarningsHeader, "degraded_provenance")
			w.Header().Set(api.ContentVersionHeader, headerVersionID)
			w.Header().Set(api.BlobHashHeader, hex.EncodeToString(renderedHash[:]))
			w.Header().Set(api.BlobSizeHeader, strconv.Itoa(len(renditionBody)))
			w.Header().Set("Trailer", "Content-Digest")
			if r.Header.Get("Range") != "" {
				selected := []byte(renditionBody[:16])
				digest := sha256.Sum256(selected)
				w.Header().Set("Content-Range", "bytes 0-15/"+strconv.Itoa(len(renditionBody)))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(selected)
				w.Header().Set("Content-Digest", "sha-256=:"+base64.StdEncoding.EncodeToString(digest[:])+":")
			} else {
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, renditionBody)
				w.Header().Set("Content-Digest", "sha-256=:"+base64.StdEncoding.EncodeToString(renderedHash[:])+":")
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	c := daemonconn.New(server.URL, serverKey)
	profiles, err := c.API().ListDocumentProcessingProfiles(t.Context(), &apiclient.ListDocumentProcessingProfilesRequestOptions{})

	require.NoError(t, err)
	require.Len(t, *profiles, 1)
	assert.Equal(t, "private", (*profiles)[0].Name)
	selector := api.ProcessingSelector{NodeID: 7, ContentVersionID: versionID, Profile: "private"}
	plan, err := c.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})

	require.NoError(t, err)
	assert.Equal(t, profileFingerprint, plan.Fingerprint)
	grant, err := c.API().GrantDocumentProcessingConsent(t.Context(), &apiclient.GrantDocumentProcessingConsentRequestOptions{Body: &api.ProcessingConsentGrantRequest{Selector: selector, PlanFingerprint: plan.Fingerprint}})

	require.NoError(t, err)
	assert.Equal(t, profileFingerprint, grant.ProfileFingerprint)
	job, err := c.StartProcessing(t.Context(), api.StartProcessingRequest{Selector: selector,
		PlanFingerprint: plan.Fingerprint}, plan.ProfileFingerprint)
	require.NoError(t, err)
	status, err := c.ProcessingStatus(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, "completed", status.State)
	stream, err := c.Rendition(t.Context(), job.AttachmentID, 0)
	require.NoError(t, err)
	var copied strings.Builder
	written, err := stream.CopyVerified(&copied)
	require.NoError(t, err)
	assert.Equal(t, int64(len(renditionBody)), written)
	assert.Equal(t, renditionBody, copied.String())
	assert.Equal(t, buildID, stream.FrontMatter.Rendition.BuildID)
	assert.Equal(t, profileFingerprint, stream.ProfileFingerprint)
	assert.Equal(t, "complete", stream.Completeness)
	assert.Equal(t, []string{"degraded_provenance"}, stream.Warnings)
	selectedStream, err := c.RenditionForSelector(t.Context(), selector, int64(len(renditionBody)))
	require.NoError(t, err)
	var selected strings.Builder
	_, err = selectedStream.CopyVerified(&selected)
	require.NoError(t, err)
	assert.Equal(t, renditionBody, selected.String())
	headerVersionID = "22222222-2222-4222-8222-222222222222"
	wrongVersion, err := c.RenditionForSelector(t.Context(), selector, int64(len(renditionBody)))
	if wrongVersion != nil {
		require.NoError(t, wrongVersion.Close())
	}
	require.ErrorIs(t, err, daemonconn.ErrIntegrity)
	assert.Nil(t, wrongVersion)
	headerVersionID = versionID
	rangeStream, err := c.RenditionRange(t.Context(), job.AttachmentID, 0, 16)
	require.NoError(t, err)
	var ranged strings.Builder
	written, err = rangeStream.CopyVerified(&ranged)
	require.NoError(t, err)
	assert.Equal(t, int64(16), written)
	assert.Equal(t, renditionBody[:16], ranged.String())
	assert.Equal(t, int64(len(renditionBody)), rangeStream.TotalSize)
	headerCompleteness = "partial"
	mismatched, err := c.Rendition(t.Context(), job.AttachmentID, 0)
	require.NoError(t, err)
	_, err = mismatched.CopyVerified(io.Discard)
	require.ErrorContains(t, err, "completeness")
	headerCompleteness = "complete"
	revocation, err := c.API().RevokeDocumentProcessingConsent(t.Context())

	require.NoError(t, err)
	assert.Equal(t, "2026-08-28T00:00:00Z", revocation.RevokedAt)
	purgePlan, err := c.API().PlanDerivativePurge(t.Context(), &apiclient.PlanDerivativePurgeRequestOptions{Body: &api.DerivativePurgePlanRequest{AttachmentIDs: []string{attachmentID}}})

	require.NoError(t, err)
	receipt, err := c.RunDerivativePurge(t.Context(), api.DerivativePurgeJobRequest{
		AttachmentIDs: []string{attachmentID}, PlanFingerprint: purgePlan.Fingerprint})
	require.NoError(t, err)
	assert.Equal(t, 1, receipt.RemovedAttachments)
}

func TestProcessingClientPreservesRenditionOutcomes(t *testing.T) {
	for _, test := range []struct {
		code string
		want error
	}{
		{"rendition_failed", store.ErrRenditionJobTerminal},
		{"rendition_operator_required", store.ErrRenditionJobOperatorRequired},
	} {
		t.Run(test.code, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusConflict)
				_ = json.MarshalWrite(w, api.NewError(http.StatusConflict, test.code, "processing stopped"))
			}))
			defer server.Close()
			_, err := daemonconn.New(server.URL, serverKey).StartProcessing(t.Context(), api.StartProcessingRequest{Selector: api.ProcessingSelector{ContentVersionID: processingStreamVersionID}}, processingStreamProfile)
			require.ErrorIs(t, err, test.want)
		})
	}
}

func TestProcessingClientRejectsFailedStatesAndPreservesOptionalResults(t *testing.T) {
	for _, test := range []struct {
		state       string
		code        string
		want        error
		wantMessage string
	}{
		{"failed", "provider_unavailable", nil, ""},
		{"failed", "authorization", nil, ""},
		{"failed", "invalid_response", nil, ""},
		{"failed", "input_rejected", nil, ""},
		{"failed", "stale_authority", nil, ""},
		{"abandoned", "stale_authority", nil, ""},
		{"failed", "rendition_failed", store.ErrRenditionJobTerminal, ""},
		{"failed", "pdf_password_required", store.ErrRenditionJobTerminal, "no configured PDF password opens this PDF; add its password to media.pdf_passwords_file and build again"},
		{
			"failed", "provider_task_failed", store.ErrRenditionJobTerminal,
			"the conversion worker kept the file; correct the worker's backend key or restore Docling. " +
				"If you change the key, restart the worker with the same job storage directory. Then build again",
		},
		{"operator_required", "rendition_operator_required", store.ErrRenditionJobOperatorRequired, ""},
		{"failed", "processing_consent_expired", daemonconn.ErrProcessingConsent, ""},
		{"partial", "authorization", nil, ""},
	} {
		t.Run(test.state+"/"+test.code, func(t *testing.T) {
			job := api.ProcessingJob{ContentVersionID: processingStreamVersionID, ProfileFingerprint: processingStreamProfile, ID: strings.Repeat("a", 64)}
			status := api.ProcessingStatus{JobID: job.ID, State: test.state, Phase: "embedding", FailureCode: test.code,
				EmbeddingJobIDs: []string{strings.Repeat("b", 64)}}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/x-ndjson")
				assert.NoError(t, json.MarshalWrite(w, api.ProcessingJobEvent{Sequence: 1, Type: "job", Job: &job}))
				assert.NoError(t, json.MarshalWrite(w, api.ProcessingJobEvent{
					Sequence: 2, Type: "status", Status: &status, Terminal: true}))
			}))
			t.Cleanup(server.Close)
			got, err := daemonconn.New(server.URL, serverKey).StartProcessing(t.Context(), api.StartProcessingRequest{Selector: api.ProcessingSelector{ContentVersionID: processingStreamVersionID}}, processingStreamProfile)
			if test.state == "partial" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				if test.code != "" {
					code, ok := daemonconn.ProblemCode(err)
					require.True(t, ok)
					assert.Equal(t, test.code, code)
				}
				if test.want != nil {
					require.ErrorIs(t, err, test.want)
				}
				if test.wantMessage != "" {
					require.ErrorContains(t, err, test.wantMessage)
				}
			}
			assert.Equal(t, job.ID, got.ID)
			assert.Equal(t, status.EmbeddingJobIDs, got.EmbeddingJobIDs)
		})
	}
}

func TestProcessingClientPreservesJobAfterStreamFailure(t *testing.T) {
	for _, suffix := range []string{"", `{"sequence":2,"type":"status","status":`, `{}`} {
		t.Run(suffix, func(t *testing.T) {
			job := api.ProcessingJob{ContentVersionID: processingStreamVersionID, ProfileFingerprint: processingStreamProfile, ID: strings.Repeat("a", 64),
				EmbeddingJobIDs: []string{strings.Repeat("b", 64)}}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/x-ndjson")
				assert.NoError(t, json.MarshalWrite(w, api.ProcessingJobEvent{Sequence: 1, Type: "job", Job: &job}))
				_, err := io.WriteString(w, "\n"+suffix)
				assert.NoError(t, err)
			}))
			t.Cleanup(server.Close)
			got, err := daemonconn.New(server.URL, serverKey).StartProcessing(t.Context(), api.StartProcessingRequest{Selector: api.ProcessingSelector{ContentVersionID: processingStreamVersionID}}, processingStreamProfile)
			require.Error(t, err)
			assert.Equal(t, job, got)
		})
	}
}

func TestProcessingClientPreservesCompletedJobWhenStatusIsUnavailable(t *testing.T) {
	jobID, embeddingID := strings.Repeat("a", 64), strings.Repeat("b", 64)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		assert.NoError(t, json.MarshalWrite(w, api.ProcessingJobEvent{
			Sequence: 1, Type: "job", Job: &api.ProcessingJob{ID: jobID, ContentVersionID: processingStreamVersionID, ProfileFingerprint: processingStreamProfile}}))
		_, err := io.WriteString(w, `{"sequence":2,"type":"error","terminal":true,"job":{"id":"`+jobID+
			`","content_version_id":"`+processingStreamVersionID+`","profile_fingerprint":"`+processingStreamProfile+`","embedding_job_ids":["`+embeddingID+`"]},"error":{"status":503,"code":"processing_status_unavailable",`+
			`"detail":"document processing status is unavailable; check the job status"}}`)
		assert.NoError(t, err)
	}))
	t.Cleanup(server.Close)
	job, err := daemonconn.New(server.URL, serverKey).StartProcessing(t.Context(), api.StartProcessingRequest{Selector: api.ProcessingSelector{ContentVersionID: processingStreamVersionID}}, processingStreamProfile)
	require.Error(t, err)
	code, ok := daemonconn.ProblemCode(err)
	require.True(t, ok)
	assert.Equal(t, "processing_status_unavailable", code)
	assert.Equal(t, jobID, job.ID)
	assert.Equal(t, []string{embeddingID}, job.EmbeddingJobIDs)
}

func TestDerivativePurgeClientPreservesDeferredReceipt(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		_ = json.MarshalWrite(w, api.DerivativePurgeEvent{Sequence: 1, Type: "result", Terminal: true,
			Receipt: &api.DerivativePurgeReceipt{ID: strings.Repeat("a", 64), Outcome: "deferred", RemovedAttachments: 1},
			Error:   api.NewError(http.StatusServiceUnavailable, "pack_retirement_deferred", "source-file cleanup was deferred")})
	}))
	t.Cleanup(server.Close)
	receipt, err := daemonconn.New(server.URL, serverKey).RunDerivativePurge(t.Context(), api.DerivativePurgeJobRequest{})
	require.Error(t, err)
	code, ok := daemonconn.ProblemCode(err)
	require.True(t, ok)
	assert.Equal(t, "pack_retirement_deferred", code)
	assert.Equal(t, "deferred", receipt.Outcome)
	assert.Equal(t, 1, receipt.RemovedAttachments)
}

func TestProcessingClientDeliversDurableJobBeforeBlockedTerminal(t *testing.T) {
	const jobID = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	terminalRelease := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(terminalRelease) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		job := api.ProcessingJob{ID: jobID, EmbeddingJobIDs: []string{},
			ProfileFingerprint: strings.Repeat("e", 64), ContentVersionID: "11111111-1111-4111-8111-111111111111"}
		if !assert.NoError(t, json.MarshalWrite(w, api.ProcessingJobEvent{Sequence: 1, Type: "job", Job: &job})) {
			return
		}
		flusher, ok := w.(http.Flusher)
		if !assert.True(t, ok) {
			return
		}
		flusher.Flush()
		<-terminalRelease
		status := api.ProcessingStatus{JobID: jobID, State: "completed", Phase: "published", EmbeddingJobIDs: []string{}}
		assert.NoError(t, json.MarshalWrite(w, api.ProcessingJobEvent{Sequence: 2, Type: "status", Status: &status, Terminal: true}))
	}))
	t.Cleanup(server.Close)
	stream, err := daemonconn.New(server.URL, serverKey).StartProcessingStream(t.Context(), api.StartProcessingRequest{Selector: api.ProcessingSelector{ContentVersionID: processingStreamVersionID}}, processingStreamProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, stream.Close()) })

	first, err := stream.Next()
	require.NoError(t, err)
	require.NotNil(t, first.Job)
	assert.Equal(t, jobID, first.Job.ID)
	releaseOnce.Do(func() { close(terminalRelease) })
	second, err := stream.Next()
	require.NoError(t, err)
	require.NotNil(t, second.Status)
	assert.Equal(t, "completed", second.Status.State)
	_, err = stream.Next()
	require.ErrorIs(t, err, io.EOF)
}

func TestProcessingClientRejectsMalformedAndTrailingIncrementalEvents(t *testing.T) {
	const jobID = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	job := `{"sequence":1,"type":"job","job":{"id":"` + jobID + `","embedding_job_ids":[],"profile_fingerprint":"` +
		strings.Repeat("e", 64) + `","content_version_id":"11111111-1111-4111-8111-111111111111"}}` + "\n"
	for _, testCase := range []struct {
		name string
		body string
		want string
	}{
		{name: "mismatched terminal job", body: job + `{"sequence":2,"type":"status","status":{"job_id":"` +
			strings.Repeat("f", 64) + `","state":"completed","phase":"published","embedding_job_ids":[],"completed_bindings":0},"terminal":true}` + "\n",
			want: "malformed terminal status"},
		{name: "trailing event", body: job + `{"sequence":2,"type":"status","status":{"job_id":"` + jobID +
			`","state":"completed","phase":"published","embedding_job_ids":[],"completed_bindings":0},"terminal":true}` + "\n" +
			`{"sequence":3,"type":"status"}` + "\n", want: "continued after"},
		{name: "oversized stream", body: job + strings.Repeat(" ", 64<<10), want: "too large"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/x-ndjson")
				_, _ = io.WriteString(w, testCase.body)
			}))
			t.Cleanup(server.Close)
			stream, err := daemonconn.New(server.URL, serverKey).StartProcessingStream(t.Context(), api.StartProcessingRequest{Selector: api.ProcessingSelector{ContentVersionID: processingStreamVersionID}}, processingStreamProfile)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, stream.Close()) })
			_, err = stream.Next()
			require.NoError(t, err)
			_, err = stream.Next()
			require.ErrorContains(t, err, testCase.want)
		})
	}
}

func TestProcessingClientValidatesSearchResponseAgainstExactFence(t *testing.T) {
	const (
		vaultID        = "11111111-1111-4111-8111-111111111111"
		versionID      = "22222222-2222-4222-8222-222222222222"
		otherVersionID = "55555555-5555-4555-8555-555555555555"
	)
	request := api.DocumentSearchRequest{Query: "visible", Mode: "semantic", Limit: 20,
		Profile: "private", Fence: api.DocumentSourceFence{VaultUID: vaultID,
			ContentVersionIDs: []string{versionID, otherVersionID}}}
	validReport := func() api.DocumentSearchReport {
		return api.DocumentSearchReport{RequestedMode: "semantic", ActualMode: "semantic",
			Coverage:     api.DocumentSearchCoverage{ScopedDocuments: 1, CompleteDocuments: 1, State: "complete"},
			Degradations: []string{}, Trace: []api.DocumentSearchTrace{}, Results: []api.DocumentSearchResult{{
				VaultUID: vaultID, NodeID: 7, ContentVersionID: versionID, Rank: 1, SemanticRank: 1,
				Score: 0.9, Path: "/visible.pdf", Evidence: []api.DocumentEvidenceReference{{
					Kind: "embedding", BuildID: strings.Repeat("f", 64), VectorSpaceID: strings.Repeat("a", 64),
					EmbeddingSetID: strings.Repeat("b", 64), InputGenerationID: strings.Repeat("c", 64),
					InputID: "chunk-000000-aaaaaaaaaaaa", InputKind: "rendition_chunk",
					SourceManifestChecksum: strings.Repeat("d", 64),
					TimeSpan:               &api.MediaTimeSpan{StartMS: 0, EndMS: 1000},
				}},
			}}}
	}
	imageEvidence := func(report *api.DocumentSearchReport) *api.DocumentEvidenceReference {
		evidence := &report.Results[0].Evidence[0]
		evidence.InputKind, evidence.InputID = "image", "preview"
		evidence.BuildID, evidence.TimeSpan = "", nil
		return evidence
	}
	tests := []struct {
		name   string
		mutate func(*api.DocumentSearchReport)
	}{
		{name: "foreign vault", mutate: func(report *api.DocumentSearchReport) {
			report.Results[0].VaultUID = "33333333-3333-4333-8333-333333333333"
		}},
		{name: "invalid as_of date", mutate: func(report *api.DocumentSearchReport) {
			report.AsOf = "2025-02-30"
		}},
		{name: "unexpected rerank relevance without applied reranking", mutate: func(report *api.DocumentSearchReport) {
			report.Results[0].RerankRelevance = new(0.8)
		}},
		{name: "invalid validity state", mutate: func(report *api.DocumentSearchReport) {
			report.Results[0].Validity = &api.DocumentResultValidity{State: "unknown", SupersededBy: []api.DocumentValiditySuccessor{}}
		}},
		{name: "invalid validity successor path", mutate: func(report *api.DocumentSearchReport) {
			report.Results[0].Validity = &api.DocumentResultValidity{State: "superseded", SupersededBy: []api.DocumentValiditySuccessor{{NodeID: 2, Path: "relative.pdf"}}}
		}},
		{name: "outside version", mutate: func(report *api.DocumentSearchReport) {
			report.Results[0].ContentVersionID = "44444444-4444-4444-8444-444444444444"
		}},
		{name: "duplicate result", mutate: func(report *api.DocumentSearchReport) {
			duplicate := report.Results[0]
			duplicate.Rank = 2
			duplicate.SemanticRank = 2
			report.Results = append(report.Results, duplicate)
		}},
		{name: "noncanonical rank", mutate: func(report *api.DocumentSearchReport) {
			report.Results[0].Rank = 2
		}},
		{name: "unbounded lane rank", mutate: func(report *api.DocumentSearchReport) {
			report.Results[0].SemanticRank = 1001
		}},
		{name: "duplicate lane rank", mutate: func(report *api.DocumentSearchReport) {
			duplicate := report.Results[0]
			duplicate.NodeID, duplicate.ContentVersionID, duplicate.Rank = 8, otherVersionID, 2
			duplicate.Evidence = append([]api.DocumentEvidenceReference(nil), duplicate.Evidence...)
			duplicate.Evidence[0].EmbeddingSetID = strings.Repeat("e", 64)
			report.Results = append(report.Results, duplicate)
		}},
		{name: "duplicate evidence", mutate: func(report *api.DocumentSearchReport) {
			report.Results[0].Evidence = append(report.Results[0].Evidence, report.Results[0].Evidence[0])
		}},
		{name: "unbounded evidence identity", mutate: func(report *api.DocumentSearchReport) {
			report.RequestedMode, report.ActualMode = "lexical", "lexical"
			report.Results[0].SemanticRank, report.Results[0].LexicalRank = 0, 1
			report.Results[0].Evidence = []api.DocumentEvidenceReference{{
				Kind: "rendition_segment", BuildID: strings.Repeat("e", 64), SegmentID: strings.Repeat("x", 1025),
			}}
		}},
		{name: "inconsistent evidence identity", mutate: func(report *api.DocumentSearchReport) {
			report.Results[0].Evidence[0].EmbeddingSetID = ""
		}},
		{name: "image build", mutate: func(report *api.DocumentSearchReport) {
			imageEvidence(report).BuildID = strings.Repeat("f", 64)
		}},
		{name: "image time", mutate: func(report *api.DocumentSearchReport) {
			imageEvidence(report).TimeSpan = &api.MediaTimeSpan{StartMS: 0, EndMS: 1000}
		}},
		{name: "relative path", mutate: func(report *api.DocumentSearchReport) {
			report.Results[0].Path = "visible.pdf"
		}},
		{name: "oversized excerpt", mutate: func(report *api.DocumentSearchReport) {
			report.Results[0].Excerpt = strings.Repeat("e", 513)
		}},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			report := validReport()
			testCase.mutate(&report)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				assert.NoError(t, json.MarshalWrite(w, report))
			}))
			t.Cleanup(server.Close)
			result, err := daemonconn.New(server.URL, serverKey).SearchDocuments(t.Context(), request)
			require.ErrorContains(t, err, "search response")
			assert.Empty(t, result.Results)
		})
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		valid := validReport()
		valid.Results[0].Path = "/" + strings.Repeat("p", 17000)
		assert.NoError(t, json.MarshalWrite(w, valid))
	}))
	t.Cleanup(server.Close)
	report, err := daemonconn.New(server.URL, serverKey).SearchDocuments(t.Context(), request)
	require.NoError(t, err)
	require.Len(t, report.Results, 1)
	assert.Equal(t, versionID, report.Results[0].ContentVersionID)

	image := validReport()
	imageEvidence(&image)
	imageServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.MarshalWrite(w, image))
	}))
	t.Cleanup(imageServer.Close)
	report, err = daemonconn.New(imageServer.URL, serverKey).SearchDocuments(t.Context(), request)
	require.NoError(t, err)
	assert.Equal(t, "image", report.Results[0].Evidence[0].InputKind)

	hybridRequest := request
	hybridRequest.Mode = "hybrid"
	fallback := validReport()
	fallback.RequestedMode, fallback.ActualMode = "hybrid", "lexical"
	fallback.Results[0].SemanticRank, fallback.Results[0].LexicalRank = 0, 1
	fallback.Results[0].Evidence = []api.DocumentEvidenceReference{{Kind: "node_name"}}
	fallbackServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.MarshalWrite(w, fallback))
	}))
	t.Cleanup(fallbackServer.Close)
	report, err = daemonconn.New(fallbackServer.URL, serverKey).SearchDocuments(t.Context(), hybridRequest)
	require.NoError(t, err)
	assert.Equal(t, "hybrid", report.RequestedMode)
	assert.Equal(t, "lexical", report.ActualMode)
	assert.Equal(t, 1, report.Results[0].LexicalRank)
}

func TestProcessingClientAcceptsOneSelectedResultPerBuild(t *testing.T) {
	const (
		vaultID   = "11111111-1111-4111-8111-111111111111"
		versionID = "22222222-2222-4222-8222-222222222222"
	)
	request := api.DocumentSearchRequest{Query: "visible", Mode: "lexical", Limit: 20,
		Profile: "private", Fence: api.DocumentSourceFence{VaultUID: vaultID,
			ContentVersionIDs: []string{versionID}},
		MediaSources: api.MediaSearchSources{{SourceID: "source", SourceVersionID: "version",
			ContentVersionID: versionID}}}
	result := func(rank int, buildID string) api.DocumentSearchResult {
		return api.DocumentSearchResult{VaultUID: vaultID, NodeID: 7, ContentVersionID: versionID,
			Rank: rank, LexicalRank: rank, Score: 0.5, Path: "/recording.wav",
			Evidence: []api.DocumentEvidenceReference{{Kind: "rendition_segment", BuildID: buildID,
				SegmentID: "segment-1", MediaSources: []api.DocumentMediaSource{{SourceID: "source",
					SourceVersionID: "version", ContentVersionID: versionID}}}}}
	}
	for _, testCase := range []struct {
		name          string
		secondBuildID string
		selection     bool
		wantErr       bool
	}{
		{name: "distinct builds", secondBuildID: strings.Repeat("b", 64), selection: true},
		{name: "repeated build", secondBuildID: strings.Repeat("a", 64), selection: true, wantErr: true},
		{name: "distinct builds without selection", secondBuildID: strings.Repeat("b", 64), wantErr: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			report := api.DocumentSearchReport{RequestedMode: "lexical", ActualMode: "lexical",
				MediaSourceSelection: true, MediaSelections: []api.DocumentMediaSelection{},
				Coverage:     api.DocumentSearchCoverage{ScopedDocuments: 1, CompleteDocuments: 1, State: "complete"},
				Degradations: []string{}, Trace: []api.DocumentSearchTrace{},
				Results: []api.DocumentSearchResult{result(1, strings.Repeat("a", 64)),
					result(2, testCase.secondBuildID)}}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				assert.NoError(t, json.MarshalWrite(w, report))
			}))
			t.Cleanup(server.Close)
			requestValue := request
			if !testCase.selection {
				requestValue.MediaSources = nil
			}
			got, err := daemonconn.New(server.URL, serverKey).SearchDocuments(t.Context(), requestValue)
			if testCase.wantErr {
				require.ErrorContains(t, err, "duplicates a document identity")
				return
			}
			require.NoError(t, err)
			require.Len(t, got.Results, 2)
		})
	}
}

func TestProcessingClientValidatesRerankingReceiptAgainstRequest(t *testing.T) {
	const vaultID = "11111111-1111-4111-8111-111111111111"
	const versionID = "22222222-2222-4222-8222-222222222222"
	request := api.DocumentSearchRequest{Query: "needle", Mode: "lexical", Limit: 1, Profile: "private",
		Rerank: true, Fence: api.DocumentSourceFence{VaultUID: vaultID, ContentVersionIDs: []string{versionID}}}
	base := api.DocumentSearchReport{RequestedMode: "lexical", ActualMode: "lexical",
		Coverage:     api.DocumentSearchCoverage{ScopedDocuments: 1, CompleteDocuments: 1, State: "complete"},
		Degradations: []string{}, Results: []api.DocumentSearchResult{{VaultUID: vaultID, NodeID: 1,
			ContentVersionID: versionID, Rank: 1, LexicalRank: 1, Score: 1, Path: "/needle.txt",
			Evidence: []api.DocumentEvidenceReference{{Kind: "node_name"}}}}}
	tests := []struct {
		name   string
		mutate func(*api.DocumentSearchReport)
	}{
		{name: "missing", mutate: func(report *api.DocumentSearchReport) {}},
		{name: "negative candidate count", mutate: func(report *api.DocumentSearchReport) {
			report.Reranking = &api.DocumentSearchRerankingReceipt{Outcome: "applied", CandidateCount: -1}
		}},
		{name: "candidate count exceeds retrieval maximum", mutate: func(report *api.DocumentSearchReport) {
			report.Reranking = &api.DocumentSearchRerankingReceipt{Outcome: "applied", CandidateCount: 1001}
		}},
		{name: "bad outcome", mutate: func(report *api.DocumentSearchReport) {
			report.Reranking = &api.DocumentSearchRerankingReceipt{Outcome: "unknown", CandidateCount: 1}
		}},
		{name: "bad degraded cause", mutate: func(report *api.DocumentSearchReport) {
			report.Reranking = &api.DocumentSearchRerankingReceipt{Outcome: "degraded", Cause: "provider-error", CandidateCount: 1}
			report.Degradations = []string{"reranking_degraded"}
		}},
		{name: "unrequested", mutate: func(report *api.DocumentSearchReport) {
			report.Reranking = &api.DocumentSearchRerankingReceipt{Outcome: "applied", CandidateCount: 1}
		}},
		{name: "applied with degradation", mutate: func(report *api.DocumentSearchReport) {
			report.Reranking = &api.DocumentSearchRerankingReceipt{Outcome: "applied", CandidateCount: 1}
			report.Degradations = []string{"reranking_degraded"}
		}},
		{name: "skipped with results", mutate: func(report *api.DocumentSearchReport) {
			report.Reranking = &api.DocumentSearchRerankingReceipt{Outcome: "skipped", CandidateCount: 0}
		}},
		{name: "applied oversized profile_id", mutate: func(report *api.DocumentSearchReport) {
			report.Reranking = &api.DocumentSearchRerankingReceipt{Outcome: "applied", CandidateCount: 1, ProfileID: strings.Repeat("r", 1025)}
		}},
		{name: "skipped with profile_id", mutate: func(report *api.DocumentSearchReport) {
			report.Results = nil
			report.Reranking = &api.DocumentSearchRerankingReceipt{Outcome: "skipped", ProfileID: "synthetic-reranker"}
		}},
		{name: "degraded with profile_id", mutate: func(report *api.DocumentSearchReport) {
			report.Reranking = &api.DocumentSearchRerankingReceipt{Outcome: "degraded", Cause: "unavailable", CandidateCount: 1, ProfileID: "synthetic-reranker"}
			report.Degradations = []string{"reranking_degraded"}
		}},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			report := base
			testCase.mutate(&report)
			requestValue := request
			if testCase.name == "unrequested" {
				requestValue.Rerank = false
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				assert.NoError(t, json.MarshalWrite(w, report))
			}))
			t.Cleanup(server.Close)
			_, err := daemonconn.New(server.URL, serverKey).SearchDocuments(t.Context(), requestValue)
			require.ErrorContains(t, err, "search response")
		})
	}

	valid := base
	valid.Reranking = &api.DocumentSearchRerankingReceipt{Outcome: "applied", CandidateCount: 1}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.MarshalWrite(w, valid))
	}))
	t.Cleanup(server.Close)
	_, err := daemonconn.New(server.URL, serverKey).SearchDocuments(t.Context(), request)
	require.NoError(t, err)

	for _, receipt := range []*api.DocumentSearchRerankingReceipt{
		{Outcome: "applied", CandidateCount: 2, ProfileID: "synthetic-reranker/v2"},
		{Outcome: "applied", CandidateCount: 1000},
		{Outcome: "degraded", Cause: "unavailable", CandidateCount: 1},
		{Outcome: "skipped", CandidateCount: 0},
	} {
		report := base
		switch receipt.Outcome {
		case "skipped":
			report.Results = nil
		case "degraded":
			report.Degradations = []string{"reranking_degraded"}
		}
		report.Reranking = receipt
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			assert.NoError(t, json.MarshalWrite(w, report))
		}))
		result, err := daemonconn.New(server.URL, serverKey).SearchDocuments(t.Context(), request)
		server.Close()
		require.NoError(t, err)
		assert.Equal(t, receipt.Outcome, result.Reranking.Outcome)
		assert.Equal(t, receipt.CandidateCount, result.Reranking.CandidateCount)
		assert.Equal(t, receipt.ProfileID, result.Reranking.ProfileID)
	}
}

func TestProcessingClientValidatesSourceFenceRequestBeforeSending(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(server.Close)
	c := daemonconn.New(server.URL, serverKey)
	empty := &api.DocumentSourceFenceFilters{}
	ids := make([]string, 4097)
	for index := range ids {
		ids[index] = fmt.Sprintf("00000000-0000-4000-8000-%012d", index)
	}
	for _, request := range []api.DocumentSourceFenceResolveRequest{
		{},
		{ContentVersionIDs: []string{"11111111-1111-4111-8111-111111111111"}, Filters: empty},
		{ContentVersionIDs: []string{"bad"}},
		{ContentVersionIDs: []string{
			"11111111-1111-4111-8111-111111111111", "11111111-1111-4111-8111-111111111111",
		}},
		{ContentVersionIDs: ids},
	} {
		_, err := c.ResolveDocumentSourceFence(t.Context(), request)
		require.ErrorContains(t, err, "source fence request")
	}
	assert.Zero(t, requests, "invalid typed requests must not reach the daemon")
}

func TestProcessingClientValidatesSourceFenceResponseAuthority(t *testing.T) {
	const (
		vaultID  = "11111111-1111-4111-8111-111111111111"
		firstID  = "22222222-2222-4222-8222-222222222222"
		secondID = "33333333-3333-4333-8333-333333333333"
	)
	valid := api.DocumentSourceFenceResolution{
		Fence:              api.ResolvedDocumentSourceFence{VaultUID: vaultID, ContentVersionIDs: []string{firstID, secondID}},
		FenceFingerprint:   "sha256:3c2a6756783fd03230bb89fe15de79ba10b3a6c1511d56be4042994e66d707cc",
		ObservedScopeCount: 2,
	}
	tests := []struct {
		name   string
		mutate func(*api.DocumentSourceFenceResolution)
	}{
		{name: "invalid vault", mutate: func(result *api.DocumentSourceFenceResolution) {
			result.Fence.VaultUID = "bad"
		}},
		{name: "unsorted IDs", mutate: func(result *api.DocumentSourceFenceResolution) {
			result.Fence.ContentVersionIDs[0], result.Fence.ContentVersionIDs[1] =
				result.Fence.ContentVersionIDs[1], result.Fence.ContentVersionIDs[0]
		}},
		{name: "duplicate ID", mutate: func(result *api.DocumentSourceFenceResolution) {
			result.Fence.ContentVersionIDs[1] = result.Fence.ContentVersionIDs[0]
		}},
		{name: "wrong fingerprint", mutate: func(result *api.DocumentSourceFenceResolution) {
			result.FenceFingerprint = "sha256:" + strings.Repeat("f", 64)
		}},
		{name: "wrong observed count", mutate: func(result *api.DocumentSourceFenceResolution) {
			result.ObservedScopeCount = 3
		}},
		{name: "oversized fence", mutate: func(result *api.DocumentSourceFenceResolution) {
			result.Fence.ContentVersionIDs = make([]string, 4097)
			for index := range result.Fence.ContentVersionIDs {
				result.Fence.ContentVersionIDs[index] = fmt.Sprintf(
					"00000000-0000-4000-8000-%012d", index)
			}
			result.ObservedScopeCount = len(result.Fence.ContentVersionIDs)
		}},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			response := valid
			response.Fence.ContentVersionIDs = append([]string(nil), valid.Fence.ContentVersionIDs...)
			testCase.mutate(&response)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				assert.NoError(t, json.MarshalWrite(w, response))
			}))
			t.Cleanup(server.Close)
			result, err := daemonconn.New(server.URL, serverKey).ResolveDocumentSourceFence(t.Context(),
				api.DocumentSourceFenceResolveRequest{Filters: &api.DocumentSourceFenceFilters{}})
			require.ErrorContains(t, err, "source fence response")
			assert.Empty(t, result.Fence.ContentVersionIDs)
		})
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.MarshalWrite(w, valid))
	}))
	t.Cleanup(server.Close)
	result, err := daemonconn.New(server.URL, serverKey).ResolveDocumentSourceFence(t.Context(),
		api.DocumentSourceFenceResolveRequest{Filters: &api.DocumentSourceFenceFilters{}})
	require.NoError(t, err)
	assert.Equal(t, valid, result)
}

func TestProcessingClientBindsExplicitFenceResponseToRequestedIDs(t *testing.T) {
	const (
		vaultID  = "11111111-1111-4111-8111-111111111111"
		firstID  = "22222222-2222-4222-8222-222222222222"
		secondID = "33333333-3333-4333-8333-333333333333"
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.MarshalWrite(w, api.DocumentSourceFenceResolution{
			Fence:              api.ResolvedDocumentSourceFence{VaultUID: vaultID, ContentVersionIDs: []string{firstID}},
			FenceFingerprint:   "sha256:e0fab7ab0d999b45c0686583a338626c6cb791a4bc3261b3148a72630baaa1f6",
			ObservedScopeCount: 1,
		}))
	}))
	t.Cleanup(server.Close)
	_, err := daemonconn.New(server.URL, serverKey).ResolveDocumentSourceFence(t.Context(),
		api.DocumentSourceFenceResolveRequest{ContentVersionIDs: []string{secondID, firstID}})
	require.ErrorContains(t, err, "explicit source authority changed")
}

func TestProcessingClientSortsClonedExplicitFenceIDsBeforeTransmission(t *testing.T) {
	const (
		vaultID  = "11111111-1111-4111-8111-111111111111"
		firstID  = "22222222-2222-4222-8222-222222222222"
		secondID = "33333333-3333-4333-8333-333333333333"
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		var received api.DocumentSourceFenceResolveRequest
		if !assert.NoError(t, json.UnmarshalRead(request.Body, &received, json.RejectUnknownMembers(true))) {
			http.Error(w, "invalid synthetic request", http.StatusBadRequest)
			return
		}
		assert.Equal(t, []string{firstID, secondID}, received.ContentVersionIDs)
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.MarshalWrite(w, api.DocumentSourceFenceResolution{
			Fence: api.ResolvedDocumentSourceFence{VaultUID: vaultID,
				ContentVersionIDs: []string{firstID, secondID}},
			FenceFingerprint:   "sha256:3c2a6756783fd03230bb89fe15de79ba10b3a6c1511d56be4042994e66d707cc",
			ObservedScopeCount: 2,
		}))
	}))
	t.Cleanup(server.Close)
	ids := []string{secondID, firstID}
	_, err := daemonconn.New(server.URL, serverKey).ResolveDocumentSourceFence(t.Context(),
		api.DocumentSourceFenceResolveRequest{ContentVersionIDs: ids})
	require.NoError(t, err)
	assert.Equal(t, []string{secondID, firstID}, ids, "client must not mutate caller-owned request slices")
}

func TestProcessingClientAcceptsEmptyFenceAndRejectsNullIDs(t *testing.T) {
	const vaultID = "11111111-1111-4111-8111-111111111111"
	for _, testCase := range []struct {
		name    string
		idsJSON string
		wantErr string
	}{
		{name: "empty array", idsJSON: `[]`},
		{name: "null array", idsJSON: `null`, wantErr: "non-null"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"fence":{"vault_uid":"`+vaultID+`","content_version_ids":`+
					testCase.idsJSON+`},"fence_fingerprint":"sha256:460b958d02d96944be00a74a720c0b8af0248239d91c4351141b65d4b9551700","observed_scope_count":0}`)
			}))
			t.Cleanup(server.Close)
			resolved, err := daemonconn.New(server.URL, serverKey).ResolveDocumentSourceFence(t.Context(),
				api.DocumentSourceFenceResolveRequest{Filters: &api.DocumentSourceFenceFilters{}})
			if testCase.wantErr != "" {
				require.ErrorContains(t, err, testCase.wantErr)
				return
			}
			require.NoError(t, err)
			assert.NotNil(t, resolved.Fence.ContentVersionIDs)
			assert.Empty(t, resolved.Fence.ContentVersionIDs)
		})
	}
}

func TestProcessingClientPreservesTypedFilteredScopeOverflow(t *testing.T) {
	for _, observed := range []int{4097, 4096, 0} {
		t.Run(strconv.Itoa(observed), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(http.StatusUnprocessableEntity)
				assert.NoError(t, json.MarshalWrite(w, api.Error{Title: "Unprocessable Entity",
					Status: http.StatusUnprocessableEntity, Code: "scope_too_large",
					Detail:             "source scope exceeds 4096 current live content versions; narrow the source scope",
					ObservedScopeCount: observed}))
			}))
			t.Cleanup(server.Close)
			_, err := daemonconn.New(server.URL, serverKey).ResolveDocumentSourceFence(t.Context(),
				api.DocumentSourceFenceResolveRequest{Filters: &api.DocumentSourceFenceFilters{}})
			require.Error(t, err)
			code, ok := daemonconn.ProblemCode(err)
			assert.True(t, ok)
			assert.Equal(t, "scope_too_large", code)
			var overflow *daemonconn.SourceFenceScopeTooLargeError
			if observed > 4096 {
				require.ErrorAs(t, err, &overflow)
				assert.Equal(t, observed, overflow.ObservedScopeCount)
			} else {
				assert.NotErrorAs(t, err, &overflow, "non-overflow counts must not become typed overflow")
			}
		})
	}
}

func TestProcessingClientNormalizesSourceFenceFiltersOnTheWire(t *testing.T) {
	const (
		vaultID   = "11111111-1111-4111-8111-111111111111"
		versionID = "22222222-2222-4222-8222-222222222222"
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		var received api.DocumentSourceFenceResolveRequest
		if !assert.NoError(t, json.UnmarshalRead(request.Body, &received, json.RejectUnknownMembers(true))) ||
			!assert.NotNil(t, received.Filters) {
			http.Error(w, "invalid synthetic request", http.StatusBadRequest)
			return
		}
		assert.Equal(t, "text/plain", received.Filters.MIMEType)
		assert.Equal(t, "2026-08-28T10:00:00.000000000Z", received.Filters.ModifiedSince)
		assert.Equal(t, "2026-08-28T11:00:00.000000000Z", received.Filters.ModifiedBefore)
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.MarshalWrite(w, api.DocumentSourceFenceResolution{
			Fence:              api.ResolvedDocumentSourceFence{VaultUID: vaultID, ContentVersionIDs: []string{versionID}},
			FenceFingerprint:   "sha256:e0fab7ab0d999b45c0686583a338626c6cb791a4bc3261b3148a72630baaa1f6",
			ObservedScopeCount: 1,
		}))
	}))
	t.Cleanup(server.Close)
	_, err := daemonconn.New(server.URL, serverKey).ResolveDocumentSourceFence(t.Context(),
		api.DocumentSourceFenceResolveRequest{Filters: &api.DocumentSourceFenceFilters{
			MIMEType: "TEXT/PLAIN", ModifiedSince: "2026-08-28T12:00:00+02:00",
			ModifiedBefore: "2026-08-28T13:00:00+02:00",
		}})
	require.NoError(t, err)
}

func TestProcessingClientRejectsResultRevokedFromConsumerFence(t *testing.T) {
	const vaultID = "11111111-1111-4111-8111-111111111111"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.MarshalWrite(w, api.DocumentSearchReport{
			RequestedMode: "lexical", ActualMode: "lexical", Degradations: []string{}, Trace: []api.DocumentSearchTrace{},
			Coverage: api.DocumentSearchCoverage{State: "unknown"}, Results: []api.DocumentSearchResult{{
				VaultUID: vaultID, NodeID: 7, ContentVersionID: "33333333-3333-4333-8333-333333333333",
				Rank: 1, LexicalRank: 1, Score: 1, Path: "/revoked.pdf",
				Evidence: []api.DocumentEvidenceReference{{Kind: "node_name"}},
			}},
		}))
	}))
	t.Cleanup(server.Close)
	report, err := daemonconn.New(server.URL, serverKey).SearchDocuments(t.Context(), api.DocumentSearchRequest{
		Query: "revoked", Mode: "lexical", Limit: 20, Profile: "private",
		Fence: api.DocumentSourceFence{VaultUID: vaultID,
			ContentVersionIDs: []string{"22222222-2222-4222-8222-222222222222"}},
	})
	require.ErrorContains(t, err, "search response")
	assert.Empty(t, report.Results)
}

func TestProcessingClientValidatesStreamJobIdentities(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*api.ProcessingJob)
	}{
		{"matching", nil},
		{"foreign version", func(job *api.ProcessingJob) { job.ContentVersionID = "22222222-2222-4222-8222-222222222222" }},
		{"foreign profile", func(job *api.ProcessingJob) { job.ProfileFingerprint = strings.Repeat("f", 64) }},
		{"malformed job", func(job *api.ProcessingJob) { job.ID = "invalid" }},
		{"malformed rendition", func(job *api.ProcessingJob) { job.RenditionJobID = "invalid" }},
		{"malformed attachment", func(job *api.ProcessingJob) { job.AttachmentID = "invalid" }},
		{"malformed embedding", func(job *api.ProcessingJob) { job.EmbeddingJobIDs = []string{"invalid"} }},
		{"duplicate embedding", func(job *api.ProcessingJob) {
			job.EmbeddingJobIDs = []string{strings.Repeat("d", 64), strings.Repeat("d", 64)}
		}},
	} {
		for _, terminal := range []bool{false, true} {
			t.Run(test.name+"/terminal="+strconv.FormatBool(terminal), func(t *testing.T) {
				firstJob := api.ProcessingJob{ID: strings.Repeat("a", 64), RenditionJobID: strings.Repeat("b", 64),
					AttachmentID: strings.Repeat("c", 64), EmbeddingJobIDs: []string{strings.Repeat("d", 64)},
					ContentVersionID: processingStreamVersionID, ProfileFingerprint: processingStreamProfile}
				lastJob := firstJob
				if test.mutate != nil {
					if terminal {
						test.mutate(&lastJob)
					} else {
						test.mutate(&firstJob)
					}
				}
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/x-ndjson")
					assert.NoError(t, json.MarshalWrite(w, api.ProcessingJobEvent{Sequence: 1, Type: "job", Job: &firstJob}))
					assert.NoError(t, json.MarshalWrite(w, api.ProcessingJobEvent{Sequence: 2, Type: "error", Terminal: true,
						Job: &lastJob, Error: api.NewError(503, "processing_status_unavailable", "Check the job status.")}))
				}))
				t.Cleanup(server.Close)
				stream, err := daemonconn.New(server.URL, serverKey).StartProcessingStream(t.Context(), api.StartProcessingRequest{
					Selector:        api.ProcessingSelector{NodeID: 7, ContentVersionID: processingStreamVersionID, Profile: "private"},
					PlanFingerprint: strings.Repeat("c", 64), Consent: true}, processingStreamProfile)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, stream.Close()) })
				event, err := stream.Next()
				if terminal || test.mutate == nil {
					require.NoError(t, err)
					require.Equal(t, firstJob, *event.Job)
					event, err = stream.Next()
				}
				require.Error(t, err)
				if test.mutate == nil {
					code, ok := daemonconn.ProblemCode(err)
					require.True(t, ok)
					assert.Equal(t, "processing_status_unavailable", code)
					assert.Equal(t, lastJob, *event.Job)
				} else {
					assert.Empty(t, event, "invalid identities must never reach progress consumers")
					_, problem := daemonconn.ProblemCode(err)
					assert.False(t, problem, "invalid terminal jobs must not surface as valid API errors")
				}
			})
		}
	}
}

func TestProcessingClientValidatesStatusEmbeddingIdentities(t *testing.T) {
	for _, ids := range [][]string{{"invalid"}, {strings.Repeat("a", 64), strings.Repeat("a", 64)}} {
		t.Run(strings.Join(ids, ","), func(t *testing.T) {
			job := api.ProcessingJob{ID: strings.Repeat("b", 64), ContentVersionID: processingStreamVersionID, ProfileFingerprint: processingStreamProfile}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/x-ndjson")
				assert.NoError(t, json.MarshalWrite(w, api.ProcessingJobEvent{Sequence: 1, Type: "job", Job: &job}))
				assert.NoError(t, json.MarshalWrite(w, api.ProcessingJobEvent{Sequence: 2, Type: "status", Terminal: true,
					Status: &api.ProcessingStatus{JobID: job.ID, State: "completed", Phase: "published", EmbeddingJobIDs: ids}}))
			}))
			t.Cleanup(server.Close)
			got, err := daemonconn.New(server.URL, serverKey).StartProcessing(t.Context(), api.StartProcessingRequest{
				Selector: api.ProcessingSelector{ContentVersionID: processingStreamVersionID}}, processingStreamProfile)
			require.Error(t, err)
			assert.Equal(t, job.ID, got.ID, "retain the already validated durable receipt")
			assert.Empty(t, got.EmbeddingJobIDs, "reject unvalidated terminal identities")
		})
	}
}

func TestProcessingClientValidatesScopedSearchResponse(t *testing.T) {
	const (
		vaultA = "11111111-1111-4111-8111-111111111111"
		vaultB = "44444444-4444-4444-8444-444444444444"
	)
	for _, test := range []struct {
		name         string
		secondVault  string
		wantErrorMsg string
	}{
		{name: "one vault", secondVault: vaultA},
		{name: "results from two vaults", secondVault: vaultB, wantErrorMsg: "result 1 escaped the vault fence"},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := api.DocumentSearchRequest{Query: "visible", Mode: "hybrid", Profile: "private", Scope: &api.DocumentSearchScope{Kind: "all_live"}}
			report := api.DocumentSearchReport{RequestedMode: "hybrid", ActualMode: "hybrid",
				Coverage: api.DocumentSearchCoverage{ScopedDocuments: 4099, CompleteDocuments: 2, State: "incomplete"},
				Results: []api.DocumentSearchResult{
					{VaultUID: vaultA, NodeID: 7, ContentVersionID: "22222222-2222-4222-8222-222222222222", Rank: 1, LexicalRank: 1, Score: 1, Path: "/visible.txt", Evidence: []api.DocumentEvidenceReference{{Kind: "node_name"}}},
					{VaultUID: test.secondVault, NodeID: 8, ContentVersionID: "33333333-3333-4333-8333-333333333333", Rank: 2, LexicalRank: 2, Score: .5, Path: "/visible-2.txt", Evidence: []api.DocumentEvidenceReference{{Kind: "node_name"}}},
				}}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				assert.NoError(t, json.MarshalWrite(w, report))
			}))
			t.Cleanup(server.Close)
			result, err := daemonconn.New(server.URL, serverKey).SearchDocuments(t.Context(), request)
			if test.wantErrorMsg != "" {
				require.ErrorContains(t, err, test.wantErrorMsg)
				return
			}
			require.NoError(t, err)
			assert.Len(t, result.Results, 2)
		})
	}
}
