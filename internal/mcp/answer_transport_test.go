package mcp

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/retrieval"
	"go.kenn.io/docbank/internal/store"
)

type questionOutageProvider struct {
	descriptor document.EmbeddingDescriptor
	failQuery  bool
}

func (p questionOutageProvider) Descriptor() document.EmbeddingDescriptor { return p.descriptor }

func (p questionOutageProvider) Embed(_ context.Context, inputs []document.EmbeddingInput, _ document.EmbeddingAuthorization) (document.EmbeddingResult, error) {
	if p.failQuery && inputs[0].Role == document.EmbeddingRoleQuery {
		return document.EmbeddingResult{}, errors.New("query provider returned 503")
	}
	vectors := make([]document.EmbeddingVector, len(inputs))
	for i, input := range inputs {
		vectors[i] = document.EmbeddingVector{Key: input.Key, Values: []float32{1, 0}}
	}
	return document.EmbeddingResult{Vectors: vectors}, nil
}

func TestAnswerQuestionQueryProviderOutageKeepsLexicalEvidence(t *testing.T) {
	f := newNativeExportFixture(t)
	written, err := f.blobs.WriteDetailedContext(t.Context(), strings.NewReader("The observatory opens at noon."))
	require.NoError(t, err)
	encoding, err := written.EncodingName()
	require.NoError(t, err)
	node, err := f.catalog.CreateFile(t.Context(), f.catalog.RootID(), "notes.txt", written.Hash, written.Size, "text/plain",
		store.BlobPhysical{Encoding: encoding, StoredBytes: written.StoredSize, PackEligible: written.PackEligible, MD5: written.MD5, Created: written.Created})
	require.NoError(t, err)
	require.NoError(t, f.catalog.RecordExtraction(t.Context(), store.ExtractionResult{
		BlobHash: written.Hash, Extractor: "plain-text", ExtractorVersion: 1,
		Status: store.ExtractionOK, Text: "The observatory opens at noon.",
	}))
	profile := newSearchTestEmbeddingProfile(t, f, document.EmbeddingInputOriginalFile, true)
	name := "local-text"
	pdfName, pdfProfile, err := processing.NewPDFTextProfile()
	require.NoError(t, err)
	service, err := processing.NewService(t.Context(), processing.ServiceConfig{Catalog: f.catalog, Blobs: f.blobs, Gate: api.NewOperationGate(),
		SpoolDirectory: t.TempDir(), Profiles: map[string]processing.ProfileConfig{name: profile, pdfName: pdfProfile}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, service.Shutdown(context.Background())) })
	selector := processing.Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: name}
	plan, err := service.Plan(t.Context(), selector)
	require.NoError(t, err)
	_, err = service.Start(t.Context(), processing.StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
	require.NoError(t, err)
	cfg := config.Default()
	cfg.Server.APIKey = "synthetic-export-key"
	apiServer := api.NewServer(api.Deps{Store: f.catalog, Blobs: f.blobs, Processing: service, Cfg: cfg, VaultRoot: os.Getenv("DOCBANK_HOME")})
	t.Cleanup(apiServer.Close)
	httpServer := httptest.NewServer(apiServer.Handler())
	t.Cleanup(httpServer.Close)
	server := newServerWithOptionsAndDaemon(testImplementation(), ServerOptions{}, exportTestLease(t, httpServer.URL))
	output := exportCall(t, server, "answer_question", map[string]any{"question": "observatory"})
	require.Equal(t, "ANSWERED", output["status"])
	passages, ok := output["passages"].([]any)
	require.True(t, ok)
	require.Len(t, passages, 1)
	require.Equal(t, node.CurrentVersionID, schemaMap(t, passages[0])["content_version_id"])
	require.Contains(t, schemaMap(t, passages[0])["text"], "observatory")
	require.Contains(t, output["coverage_reasons"], "semantic_unavailable")
	require.Equal(t, "processing_failed", output["semantic_failure"])
	require.Equal(t, "lexical", schemaMap(t, output["receipt"])["actual_mode"])
}

type consentDeniedReranker struct{ t *testing.T }

func (p consentDeniedReranker) Rerank(context.Context, retrieval.RerankingRequest) ([]retrieval.RerankScore, error) {
	p.t.Error("revoked consent reached the reranking provider")
	return nil, nil
}

func TestAnswerQuestionRerankRevokedConsent(t *testing.T) {
	f := newNativeExportFixture(t)
	member := f.addFile(t, "notes.txt", "The observatory opens at noon.")
	require.NoError(t, f.catalog.RecordExtraction(t.Context(), store.ExtractionResult{
		BlobHash: member.SHA256, Extractor: "plain-text", ExtractorVersion: 1,
		Status: store.ExtractionOK, Text: "The observatory opens at noon.",
	}))
	name, profile, err := processing.NewSuppliedMediaProfile(f.catalog, f.blobs, "test:operator")
	require.NoError(t, err)
	profile.RerankingProvider = consentDeniedReranker{t}
	profile.RerankingProfile = retrieval.RerankingProfile{ID: "synthetic-reranker", MaxCandidates: 2, MaxExcerptBytes: 4096}
	profile.RerankingDisclosure = processing.RuntimeDisclosure{
		ImmediateProcessor: "synthetic-reranker", UltimateProcessor: "synthetic-reranker",
		Endpoint: "https://reranker.example.invalid", Deployment: strings.Repeat("a", 64),
		Model: "synthetic-reranker", ModelRevision: "v1",
		MetadataClasses: []string{"query_text", "candidate_excerpt", "candidate_identity", "evidence_reference"},
	}
	profile.RerankingDeadline = time.Second
	profile.RerankingFailurePolicy = retrieval.ProviderFailureDegrade
	pdfName, pdfProfile, err := processing.NewPDFTextProfile()
	require.NoError(t, err)
	service, err := processing.NewService(t.Context(), processing.ServiceConfig{Catalog: f.catalog, Blobs: f.blobs, Gate: api.NewOperationGate(),
		SpoolDirectory: filepath.Join(t.TempDir(), "spool"), Profiles: map[string]processing.ProfileConfig{name: profile, pdfName: pdfProfile}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, service.Shutdown(context.Background())) })
	selector := processing.Selector{NodeID: member.NodeID, ContentVersionID: member.VersionID, Profile: name}
	plan, err := service.Plan(t.Context(), selector)
	require.NoError(t, err)
	_, err = service.GrantConsent(t.Context(), processing.ConsentGrantRequest{Selector: selector, PlanFingerprint: plan.Fingerprint})
	require.NoError(t, err)
	_, err = service.RevokeConsent(t.Context())
	require.NoError(t, err)
	cfg := config.Default()
	cfg.Server.APIKey = "synthetic-export-key"
	apiServer := api.NewServer(api.Deps{Store: f.catalog, Blobs: f.blobs, Processing: service, Cfg: cfg, VaultRoot: os.Getenv("DOCBANK_HOME")})
	t.Cleanup(apiServer.Close)
	httpServer := httptest.NewServer(apiServer.Handler())
	t.Cleanup(httpServer.Close)
	server := newServerWithOptionsAndDaemon(testImplementation(), ServerOptions{}, exportTestLease(t, httpServer.URL))
	output := exportCall(t, server, "answer_question", map[string]any{"question": "observatory", "rerank": true})
	reranking := schemaMap(t, schemaMap(t, output["receipt"])["reranking"])
	require.Equal(t, "degraded", reranking["outcome"])
	require.Equal(t, "authorization_denied", reranking["cause"])
}

func TestAnswerQuestionScopeLimitTransport(t *testing.T) {
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = fmt.Fprint(w, `{"status":422,"code":"scope_too_large","observed_scope_count":4097}`)
	}))
	defer daemon.Close()
	server := newServerWithOptionsAndDaemon(testImplementation(), ServerOptions{}, exportTestLease(t, daemon.URL))
	output := exportCall(t, server, "answer_question", map[string]any{"question": "example"})
	require.Equal(t, "INCOMPLETE_COVERAGE", output["status"])
	receipt := schemaMap(t, output["receipt"])
	require.EqualValues(t, 4097, receipt["observed_scope_count"])
}

func TestAnswerQuestionProcessingErrorTransport(t *testing.T) {
	for _, tc := range []struct {
		name, code, profile, binding string
		local                        bool
	}{
		{name: "daemon unavailable", code: "processing_unavailable"},
		{name: "lexical retry processing failed", code: "processing_failed"},
		{name: "lexical retry reranking failed", code: "reranking_failed"},
		{name: "reranking execution failed", code: "reranking_failed"},
		{name: "no profiles", code: "processing_unavailable", local: true},
		{name: "missing profile", code: "processing_profile_unavailable", profile: "missing"},
		{name: "missing binding", code: "processing_profile_unavailable", profile: "chosen", binding: "missing"},
		{name: "no reranking support", code: "reranking_unavailable", local: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fence := api.ResolvedDocumentSourceFence{VaultUID: testVaultID, ContentVersionIDs: []string{testVersionID}}
			fingerprint, err := processing.SourceFenceFingerprint(processing.SourceFence{VaultUID: fence.VaultUID, ContentVersionIDs: fence.ContentVersionIDs})
			require.NoError(t, err)
			searchCalls := 0
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/processing/source-fences/resolve":
					writeDaemonJSON(t, w, api.DocumentSourceFenceResolution{Fence: fence, FenceFingerprint: fingerprint, ObservedScopeCount: len(fence.ContentVersionIDs)})
				case "/api/v1/coverage":
					assert.Equal(t, http.MethodGet, r.Method)
					writeDaemonJSON(t, w, api.CoverageReport{VaultUID: testVaultID})
				case "/api/v1/processing/profiles":
					profiles := []api.ProcessingProfileSummary{{Name: "chosen", Fingerprint: strings.Repeat("a", 64), QueryEmbeddingBindings: []string{"query"}, RerankingAvailable: tc.name != "no reranking support"}}
					if tc.local && tc.code == "processing_unavailable" {
						profiles = []api.ProcessingProfileSummary{}
					}
					writeDaemonJSON(t, w, profiles)
				case "/api/v1/search", "/api/v1/search/validate":
					searchCalls++
					var request api.DocumentSearchRequest
					if err := json.UnmarshalRead(r.Body, &request); err != nil {
						t.Error(err)
						return
					}
					lexicalRetry := strings.HasPrefix(tc.name, "lexical retry")
					if lexicalRetry && searchCalls == 2 {
						assert.Equal(t, "lexical", request.Mode)
					}
					if tc.profile != "" {
						assert.Equal(t, tc.profile, request.Profile)
					}
					if tc.binding != "" {
						assert.Equal(t, tc.binding, request.BindingID)
					}
					code := tc.code
					if lexicalRetry && searchCalls == 1 {
						code = "processing_failed"
					}
					w.Header().Set("Content-Type", "application/problem+json")
					status := http.StatusServiceUnavailable
					if code == "processing_failed" {
						status = http.StatusInternalServerError
					}
					if code == "reranking_failed" {
						status = http.StatusBadGateway
					}
					w.WriteHeader(status)
					_, _ = fmt.Fprintf(w, `{"status":%d,"code":%q,"detail":"private provider details"}`, status, code)
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer daemon.Close()
			server := newServerWithOptionsAndDaemon(testImplementation(), ServerOptions{}, exportTestLease(t, daemon.URL))
			args := map[string]any{"question": "example", "rerank": true}
			if tc.profile != "" {
				args["profile"] = tc.profile
			}
			if tc.binding != "" {
				args["binding_id"] = tc.binding
			}
			raw := exchangeRaw(t, server, requestFor("tools/call", map[string]any{"name": "answer_question", "arguments": args}))
			require.NotContains(t, string(raw), "private provider details")
			if tc.code == "processing_failed" {
				require.EqualValues(t, jsonrpc.CodeInternalError, decodeWireError(t, raw).Code)
			} else {
				result := decodeResult(t, raw)
				require.Equal(t, true, result["isError"])
				require.Equal(t, tc.code, objectField(t, result, "structuredContent")["code"])
			}
			wantCalls := 1
			if tc.local || tc.profile == "missing" {
				wantCalls = 0
			}
			if strings.HasPrefix(tc.name, "lexical retry") {
				wantCalls = 2
			}
			require.Equal(t, wantCalls, searchCalls)
		})
	}
}

func TestAnswerQuestionSearchSelectionTransport(t *testing.T) {
	for _, tc := range []struct {
		name, profile, binding                string
		rerank, exhaust, noBindings           bool
		failures                              map[string]string
		wantAttempts                          []string
		wantProfile, wantBinding, wantFailure string
	}{
		{name: "retry bindings in name order", failures: map[string]string{"a": "index_unavailable", "c": "stale_index"},
			wantAttempts: []string{"a:a:hybrid", "a:c:hybrid", "z:b:hybrid"}, wantProfile: "z", wantBinding: "b"},
		{name: "provider outage tries healthy next binding", failures: map[string]string{"a": "processing_failed"},
			wantAttempts: []string{"a:a:hybrid", "a:c:hybrid"}, wantProfile: "a", wantBinding: "c"},
		{name: "exhaustion falls back lexically", exhaust: true, failures: map[string]string{"a": "index_unavailable", "c": "stale_index", "b": "stale_index"},
			wantAttempts: []string{"a:a:hybrid", "a:c:hybrid", "z:b:hybrid", "a::lexical"}, wantProfile: "a", wantFailure: "index_unavailable"},
		{name: "reranking fallback uses compatible profile", rerank: true, exhaust: true, failures: map[string]string{"b": "index_unavailable"},
			wantAttempts: []string{"z:b:hybrid", "z::lexical"}, wantProfile: "z", wantFailure: "index_unavailable"},
		{name: "reranking without bindings searches lexically", rerank: true, noBindings: true,
			wantAttempts: []string{"z::lexical"}, wantProfile: "z"},
		{name: "explicit profile uses first binding", profile: "a",
			wantAttempts: []string{"a:a:hybrid"}, wantProfile: "a", wantBinding: "a"},
		{name: "explicit binding", profile: "a", binding: "c", failures: map[string]string{"a": "stale_index"},
			wantAttempts: []string{"a:c:hybrid"}, wantProfile: "a", wantBinding: "c"},
		{name: "explicit profile failure stops", profile: "a", failures: map[string]string{"a": "stale_index"},
			wantAttempts: []string{"a:a:hybrid"}, wantFailure: "stale_index"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profiles := []api.ProcessingProfileSummary{
				{Name: "a", Fingerprint: strings.Repeat("a", 64), QueryEmbeddingBindings: []string{"c", "a"}},
				{Name: "z", Fingerprint: strings.Repeat("b", 64), QueryEmbeddingBindings: []string{"b"}, RerankingAvailable: true},
			}
			if tc.noBindings {
				profiles[1].QueryEmbeddingBindings = nil
			}
			fence := api.ResolvedDocumentSourceFence{VaultUID: testVaultID, ContentVersionIDs: []string{testVersionID}}
			fingerprint, err := processing.SourceFenceFingerprint(processing.SourceFence{VaultUID: fence.VaultUID, ContentVersionIDs: fence.ContentVersionIDs})
			require.NoError(t, err)
			var attempts []string
			var misses []map[string]any
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/processing/source-fences/resolve":
					writeDaemonJSON(t, w, api.DocumentSourceFenceResolution{Fence: fence, FenceFingerprint: fingerprint, ObservedScopeCount: 1})
				case "/api/v1/coverage":
					writeDaemonJSON(t, w, api.CoverageReport{VaultUID: testVaultID})
				case "/api/v1/processing/profiles":
					writeDaemonJSON(t, w, profiles)
				case "/api/v1/search":
					var request api.DocumentSearchRequest
					if err := json.UnmarshalRead(r.Body, &request); err != nil {
						t.Error(err)
						return
					}
					attempts = append(attempts, request.Profile+":"+request.BindingID+":"+request.Mode)
					if request.Rerank != tc.rerank {
						t.Errorf("rerank = %t, want %t", request.Rerank, tc.rerank)
					}
					if code := tc.failures[request.BindingID]; code != "" {
						status := http.StatusConflict
						if code == "processing_failed" {
							status = http.StatusInternalServerError
						}
						w.Header().Set("Content-Type", "application/problem+json")
						w.WriteHeader(status)
						_, _ = fmt.Fprintf(w, `{"status":%d,"code":%q}`, status, code)
						return
					}
					report := api.DocumentSearchReport{RequestedMode: request.Mode, ActualMode: request.Mode,
						Coverage: api.DocumentSearchCoverage{State: "complete", ScopedDocuments: 1, CompleteDocuments: 1}}
					if request.Rerank {
						report.Reranking = &api.DocumentSearchRerankingReceipt{Outcome: "skipped"}
					}
					writeDaemonJSON(t, w, report)
				case "/api/v1/miss-log":
					var miss map[string]any
					if err := json.UnmarshalRead(r.Body, &miss); err != nil {
						t.Error(err)
						return
					}
					misses = append(misses, miss)
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer daemon.Close()
			server := newServerWithOptionsAndDaemon(testImplementation(), ServerOptions{}, exportTestLease(t, daemon.URL))
			args := map[string]any{"question": "example", "rerank": tc.rerank}
			if tc.profile != "" {
				args["profile"] = tc.profile
			}
			if tc.binding != "" {
				args["binding_id"] = tc.binding
			}
			output := exportCall(t, server, "answer_question", args)
			server.DrainReceipts()
			require.Equal(t, tc.wantAttempts, attempts)
			if tc.wantProfile == "" {
				require.Equal(t, tc.wantFailure, output["code"])
				require.Empty(t, misses)
				return
			}
			require.Len(t, misses, 1)
			require.Equal(t, tc.wantProfile, misses[0]["profile"])
			if tc.wantBinding == "" {
				require.Empty(t, misses[0]["binding_id"])
			} else {
				require.Equal(t, tc.wantBinding, misses[0]["binding_id"])
			}
			receipt := schemaMap(t, output["receipt"])
			profile := schemaMap(t, receipt["profile"])
			require.Equal(t, tc.wantProfile, profile["name"])
			if tc.profile != "" {
				require.Equal(t, strings.Repeat("a", 64), profile["fingerprint"])
			}
			if tc.exhaust {
				require.Equal(t, "INCOMPLETE_COVERAGE", output["status"])
			} else if !tc.noBindings {
				require.Equal(t, "NO_MATCH", output["status"])
			}
			if tc.exhaust || tc.noBindings {
				require.Equal(t, "lexical", receipt["actual_mode"])
			} else {
				require.Equal(t, tc.wantBinding, receipt["binding_id"])
			}
			if tc.wantFailure != "" {
				require.Equal(t, tc.wantFailure, output["semantic_failure"])
				require.Equal(t, "hybrid", misses[0]["requested_mode"])
				require.Equal(t, "lexical", misses[0]["actual_mode"])
				require.Contains(t, misses[0]["degradations"], tc.wantFailure)
			}
		})
	}
}

func TestAnswerQuestionRejectsBlankQuestionTransport(t *testing.T) {
	fingerprint, err := processing.SourceFenceFingerprint(processing.SourceFence{VaultUID: testVaultID, ContentVersionIDs: []string{testVersionID}})
	require.NoError(t, err)
	calls := 0
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch r.URL.Path {
		case "/api/v1/processing/source-fences/resolve":
			writeDaemonJSON(t, w, api.DocumentSourceFenceResolution{Fence: api.ResolvedDocumentSourceFence{VaultUID: testVaultID, ContentVersionIDs: []string{testVersionID}}, FenceFingerprint: fingerprint, ObservedScopeCount: 1})
		case "/api/v1/processing/profiles":
			writeDaemonJSON(t, w, []api.ProcessingProfileSummary{{Name: "chosen", Fingerprint: strings.Repeat("a", 64), QueryEmbeddingBindings: []string{"query"}}})
		case "/api/v1/search":
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = fmt.Fprint(w, `{"status":422,"code":"search_query_required"}`)
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer daemon.Close()
	server := newServerWithOptionsAndDaemon(testImplementation(), ServerOptions{}, exportTestLease(t, daemon.URL))
	for _, args := range []map[string]any{
		{"question": " \t\n "},
		{"question": "q", "terms": []string{" "}},
		{"question": "q", "terms": []string{"lease", "\t\n"}},
		{"question": "q", "terms": []string{" lease", "lease"}},
		{"question": "q", "terms": []string{"lease "}},
		{"question": "q", "terms": []string{"\tlease"}},
		{"question": "q", "terms": []string{"lease\n"}},
	} {
		raw := exchangeRaw(t, server, requestFor("tools/call", map[string]any{"name": "answer_question", "arguments": args}))
		require.EqualValues(t, jsonrpc.CodeInvalidParams, decodeWireError(t, raw).Code)
		require.Zero(t, calls)
	}
}

func TestAnswerQuestionRealDaemonEvidence(t *testing.T) {
	f := newNativeExportFixture(t)
	member := f.addFile(t, "notes.txt", "The observatory opens at noon.")
	require.NoError(t, f.catalog.RecordExtraction(t.Context(), store.ExtractionResult{
		BlobHash: member.SHA256, Extractor: "plain-text", ExtractorVersion: 1,
		Status: store.ExtractionOK, Text: "The observatory opens at noon.",
	}))
	server, _, _ := newProcessingDocumentServer(t, f)
	output := exportCall(t, server, "answer_question", map[string]any{"question": "observatory"})
	require.Equal(t, "ANSWERED", output["status"])
	passages, ok := output["passages"].([]any)
	require.True(t, ok)
	require.Len(t, passages, 1)
	passage := schemaMap(t, passages[0])
	require.EqualValues(t, member.NodeID, passage["node_id"])
	require.Equal(t, member.VersionID, passage["content_version_id"])
	require.Contains(t, passage["text"], "observatory")
	require.Equal(t, true, schemaMap(t, output["receipt"])["search_executed"])

	empty := exportCall(t, server, "answer_question", map[string]any{
		"question": "observatory", "filters": map[string]any{"mime_type": "application/pdf"},
	})
	require.EqualValues(t, 0, schemaMap(t, empty["receipt"])["observed_scope_count"], "MIME filter must exclude the text document")
	require.Empty(t, empty["passages"])
	require.Empty(t, empty["leads"])
	for _, filters := range []map[string]any{{}, {"mime_type": "application/pdf"}} {
		unknown := exportCall(t, server, "answer_question", map[string]any{
			"question": "observatory", "profile": "missing", "filters": filters,
		})
		require.Equal(t, "processing_profile_unavailable", unknown["code"])
	}
}

func TestAnswerQuestionReportsMixedPDFThroughDaemon(t *testing.T) {
	f := newNativeExportFixture(t)
	pdf, err := os.ReadFile("../../document/testdata/scanassessment/mixed-below-ratio.pdf")
	require.NoError(t, err)
	hash, size, err := f.blobs.WriteContext(t.Context(), bytes.NewReader(pdf))
	require.NoError(t, err)
	node, err := f.catalog.CreateFile(t.Context(), f.catalog.RootID(), "mixed.pdf", hash, size, "application/pdf")
	require.NoError(t, err)
	server, service, _ := newProcessingDocumentServer(t, f)
	require.NoError(t, (&processing.PDFTextRunner{Service: service}).Initialize(t.Context()))
	selector := processing.Selector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: processing.PDFTextProfileName}
	plan, err := service.Plan(t.Context(), selector)
	require.NoError(t, err)
	_, err = service.Start(t.Context(), processing.StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint})
	require.NoError(t, err)
	output := exportCall(t, server, "answer_question", map[string]any{"question": "absentword", "profile": processing.PDFTextProfileName})
	require.Equal(t, false, output["coverage_complete"])
	gaps, ok := output["pages_without_text"].([]any)
	require.True(t, ok)
	require.Len(t, gaps, 1)
	gap := schemaMap(t, gaps[0])
	require.Equal(t, node.CurrentVersionID, gap["content_version_id"])
}

func newSearchTestEmbeddingProfile(t *testing.T, f *nativeExportFixture, kind document.EmbeddingInputKind, failQuery bool) processing.ProfileConfig {
	t.Helper()
	contract, err := document.NewModelInputContract(document.ModelInputContractConfig{Profile: document.ModelInputProfileNomic})
	require.NoError(t, err)
	descriptor, err := document.NewEmbeddingDescriptor(document.EmbeddingDescriptor{
		ID: fmt.Sprintf("synthetic.%s-%t-v1", kind, failQuery), ContractVersion: document.EmbeddingProviderContractVersion,
		PolicyFingerprint: strings.Repeat("a", 64), TrustBoundary: document.EmbeddingTrustLocalProcess,
		Model: "synthetic-model", ModelRevision: "v1", Dimension: 2,
		Metric: document.VectorMetricCosine, Normalization: document.VectorNormalizationNone,
		ScalarEncoding: "float32", DocumentFormatter: "synthetic/document-v1", QueryFormatter: "synthetic/query-v1",
		InputKinds:      []document.EmbeddingInputKind{kind},
		CompatibilityID: contract.CompatibilityID, SupportsTextQuery: true, ModelInput: contract,
		SupportedRequestModes: []document.ModelInputMode{contract.Document.Mode},
	})
	require.NoError(t, err)
	_, profile, err := processing.NewSuppliedMediaProfile(f.catalog, f.blobs, "test:operator")
	require.NoError(t, err)
	profile.Profile.Rendition = nil
	profile.RenditionProvider = nil
	profile.Profile.RetentionDisclosure.RetainSanitizedMarkdown = false
	profile.Profile.Embeddings = []document.EmbeddingBindingV1{{
		Name: "query", Activation: document.EmbeddingOptional, AuthorizationFingerprint: strings.Repeat("b", 64),
		CredentialBinding: "credential:synthetic", DisclosureFingerprint: strings.Repeat("c", 64),
		Descriptor: document.ProviderDescriptorV1{ID: descriptor.ID, Fingerprint: descriptor.Fingerprint},
		Dimensions: descriptor.Dimension, CompatibilityID: descriptor.CompatibilityID,
		DocumentFormatter: descriptor.DocumentFormatter, QueryFormatter: descriptor.QueryFormatter,
		InputKind: kind, Model: descriptor.Model, ModelInput: descriptor.ModelInput,
		Metric: descriptor.Metric, Normalization: descriptor.Normalization, ScalarEncoding: descriptor.ScalarEncoding,
		TrustBoundary: string(descriptor.TrustBoundary), MaxBatchItems: 8, MaxInputBytes: 1 << 20, MaxResponseBytes: 1 << 20,
	}}
	profile.EmbeddingProviders = map[string]document.EmbeddingProvider{"query": questionOutageProvider{descriptor: descriptor, failQuery: failQuery}}
	return profile
}

type prefixReranker struct{}

func (prefixReranker) Rerank(_ context.Context, request retrieval.RerankingRequest) ([]retrieval.RerankScore, error) {
	scores := make([]retrieval.RerankScore, len(request.Candidates))
	for i, candidate := range request.Candidates {
		scores[i] = retrieval.RerankScore{Document: candidate.Document, Score: 0.9 - 0.1*float64(i)}
	}
	return scores, nil
}

func TestSearchRerankRelevanceFollowsDemotedResults(t *testing.T) {
	f := newNativeExportFixture(t)
	var members []bundle.Member
	for _, name := range []string{"lease-a.txt", "lease-b.txt", "lease-c.txt"} {
		member := f.addFile(t, name, "renewal "+name)
		require.NoError(t, f.catalog.RecordExtraction(t.Context(), store.ExtractionResult{BlobHash: member.SHA256,
			Extractor: "plain-text", ExtractorVersion: 1, Status: store.ExtractionOK, Text: "renewal " + name}))
		members = append(members, member)
	}
	name, profile, err := processing.NewSuppliedMediaProfile(f.catalog, f.blobs, "test:operator")
	require.NoError(t, err)
	profile.RerankingProvider = prefixReranker{}
	profile.RerankingProfile = retrieval.RerankingProfile{ID: "synthetic-reranker", MaxCandidates: 2, MaxExcerptBytes: 4096}
	profile.RerankingDisclosure = processing.RuntimeDisclosure{
		ImmediateProcessor: "synthetic-reranker", UltimateProcessor: "synthetic-reranker",
		Endpoint: "https://reranker.example.invalid", Deployment: strings.Repeat("a", 64),
		Model: "synthetic-reranker", ModelRevision: "v1",
		MetadataClasses: []string{"query_text", "candidate_excerpt", "candidate_identity", "evidence_reference"},
	}
	profile.RerankingDeadline = time.Second
	profile.RerankingFailurePolicy = retrieval.ProviderFailureFailClosed
	service, err := processing.NewService(t.Context(), processing.ServiceConfig{Catalog: f.catalog, Blobs: f.blobs, Gate: api.NewOperationGate(),
		SpoolDirectory: filepath.Join(t.TempDir(), "spool"), Profiles: map[string]processing.ProfileConfig{name: profile}})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, service.Shutdown(context.Background())) })
	selector := processing.Selector{NodeID: members[0].NodeID, ContentVersionID: members[0].VersionID, Profile: name}
	plan, err := service.Plan(t.Context(), selector)
	require.NoError(t, err)
	_, err = service.GrantConsent(t.Context(), processing.ConsentGrantRequest{Selector: selector, PlanFingerprint: plan.Fingerprint})
	require.NoError(t, err)
	cfg := config.Default()
	cfg.Server.APIKey = "synthetic-export-key"
	apiServer := api.NewServer(api.Deps{Store: f.catalog, Blobs: f.blobs, Processing: service, Cfg: cfg, VaultRoot: os.Getenv("DOCBANK_HOME")})
	t.Cleanup(apiServer.Close)
	httpServer := httptest.NewServer(apiServer.Handler())
	t.Cleanup(httpServer.Close)
	server := newServerWithOptionsAndDaemon(testImplementation(), ServerOptions{}, exportTestLease(t, httpServer.URL))
	args := map[string]any{"query": "renewal", "mode": "lexical", "profile": name, "filters": map[string]any{}, "rerank": true}
	search := func() []any {
		hits, ok := exportCall(t, server, "search_documents", args)["results"].([]any)
		require.True(t, ok)
		require.Len(t, hits, 3)
		return hits
	}
	node := func(hit any) store.Node {
		id, ok := schemaMap(t, hit)["node_id"].(float64)
		require.True(t, ok)
		found, err := f.catalog.NodeByID(t.Context(), int64(id))
		require.NoError(t, err)
		return found
	}
	before := search()
	expectedScores := []float64{0.9, 0.8}
	for i, want := range expectedScores {
		rel, ok := schemaMap(t, before[i])["rerank_relevance"].(float64)
		require.True(t, ok, "precondition: scored hit %d must carry numeric rerank_relevance", i)
		require.InDelta(t, want, rel, 1e-9)
	}
	unscored := schemaMap(t, before[2])
	require.NotContains(t, unscored, "rerank_relevance", "precondition: the reranker scores only two candidates")
	successor := node(unscored)
	for _, hit := range before[:2] {
		old := node(hit)
		_, err = f.catalog.PutSupersession(t.Context(), successor.ID, old.ID, old.Revision, new(""))
		require.NoError(t, err)
	}
	after := search()
	require.Equal(t, unscored["node_id"], schemaMap(t, after[0])["node_id"], "the in-force match moves ahead of reranked ones")
	require.NotContains(t, schemaMap(t, after[0]), "rerank_relevance")
	for i, hit := range after[1:] {
		got := schemaMap(t, hit)
		require.Equal(t, schemaMap(t, before[i])["node_id"], got["node_id"])
		rel, ok := got["rerank_relevance"].(float64)
		require.True(t, ok, "demoted hit %d must preserve numeric rerank_relevance", i)
		require.InDelta(t, expectedScores[i], rel, 1e-9)
	}
}

func TestAnswerQuestionRecordsOnlyFinalEmptyOutcome(t *testing.T) {
	for _, tc := range []struct {
		name         string
		cancelDuring string
		stallReceipt bool
		wantMiss     bool
	}{
		{name: "receipt keeps page coverage", wantMiss: true},
		{name: "response does not wait for a stalled receipt", stallReceipt: true, wantMiss: true},
		{name: "caller gives up during page coverage", cancelDuring: "/api/v1/coverage"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			fence := api.ResolvedDocumentSourceFence{VaultUID: testVaultID, ContentVersionIDs: []string{testVersionID}}
			fingerprint, err := processing.SourceFenceFingerprint(processing.SourceFence{VaultUID: fence.VaultUID, ContentVersionIDs: fence.ContentVersionIDs})
			require.NoError(t, err)
			var requests []string
			var miss []byte
			stalled := make(chan struct{})
			release := sync.OnceFunc(func() { close(stalled) })
			defer release()
			ctx, responses := countResponses(ctx)
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests = append(requests, r.URL.Path)
				if r.URL.Path == tc.cancelDuring {
					cancel()
				}
				switch r.URL.Path {
				case "/api/v1/processing/source-fences/resolve":
					writeDaemonJSON(t, w, api.DocumentSourceFenceResolution{Fence: fence, FenceFingerprint: fingerprint, ObservedScopeCount: 1})
				case "/api/v1/processing/profiles":
					writeDaemonJSON(t, w, []api.ProcessingProfileSummary{{Name: "z", Fingerprint: strings.Repeat("b", 64)}})
				case "/api/v1/search":
					writeDaemonJSON(t, w, api.DocumentSearchReport{RequestedMode: "lexical", ActualMode: "lexical",
						Coverage: api.DocumentSearchCoverage{State: "complete", ScopedDocuments: 1, CompleteDocuments: 1}})
				case "/api/v1/coverage":
					writeDaemonJSON(t, w, api.CoverageReport{VaultUID: testVaultID, PageCoverage: "partial",
						PagesWithoutText: []api.PageTextGap{{ContentVersionID: testVersionID, Pages: []int{2, 3}}}})
				case "/api/v1/miss-log":
					var buf bytes.Buffer
					_, _ = buf.ReadFrom(r.Body)
					miss = buf.Bytes()
					if tc.stallReceipt {
						<-stalled
					}
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer daemon.Close()

			lease := exportTestLease(t, daemon.URL)
			result, err := invokeReadTool(ctx, lease, "answer_question", map[string]any{"question": "synthetic question"})
			release()
			lease.receipts.Wait()
			if !tc.wantMiss {
				require.True(t, err != nil || result.IsError, "a failed answer must not succeed")
				require.NotContains(t, requests, "/api/v1/miss-log")
				return
			}
			require.NoError(t, err)
			require.False(t, result.IsError, result)
			require.EqualValues(t, len(requests), responses.Load())
			output := structuredMap(t, result.StructuredContent)
			require.Contains(t, output["coverage_reasons"], "pages_without_text")
			require.Equal(t, "/api/v1/miss-log", requests[len(requests)-1])
			require.Contains(t, requests, "/api/v1/coverage")
			var receipt map[string]any
			require.NoError(t, json.Unmarshal(miss, &receipt))
			coverage := schemaMap(t, receipt["coverage"])
			require.InDelta(t, 1, coverage["pdfs_without_text"], 0)
			require.InDelta(t, 2, coverage["pages_without_text"], 0)
			require.Equal(t, true, coverage["page_coverage_partial"])
			require.Equal(t, false, coverage["page_coverage_unavailable"])
			require.NotContains(t, string(miss), testVersionID)
		})
	}
}
