package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/processing"
)

func TestWriteLocalTextResultNamesUnconvertedFiles(t *testing.T) {
	t.Parallel()
	var output bytes.Buffer
	require.NoError(t, writeLocalTextResult(&output, "Switched to the embedding server.",
		[]processing.LocalTextSkipped{{Path: "/docs/field.markdown", Code: "unsupported_input"},
			{Path: "/docs/scan\npart.pdf", Code: "operator_required"},
			{Path: "/docs/call.mp3", Code: "provider_task_failed"},
			{Path: "/docs/slow.pdf", Code: "retry_wait"},
			{Path: "/docs/long.pdf", Code: "document_chars_exceeded", FailureCharacters: 101, FailureCharacterLimit: 100}}))
	require.Equal(t, "Switched to the embedding server.\nNot converted: /docs/field.markdown (unsupported input)\n"+
		"Not converted: /docs/scan\\npart.pdf (Docbank couldn't finish converting this file; to try again, run `docbank processing build` on it with `--profile`, `--plan-fingerprint` from `docbank processing plan`, and `--consent`; the provider may process it twice; if it still isn't converted, check the daemon log and add a re-exported copy)\n"+
		"Not converted: /docs/call.mp3 (the worker couldn't process this file; check the worker's backend key and make sure Docling is running; if you change the key, restart the worker with the same job storage directory; then run setup again)\n"+
		"Not converted: /docs/slow.pdf (Docbank hasn't finished processing this file and will keep trying; if it still isn't searchable later, check the daemon log)\n"+
		"Not converted: /docs/long.pdf (the text is 101 characters and this profile's character limit is 100; raise max_document_chars (audio and video must also fit max_transcript_chars), then run docbank daemon restart; if it prints fingerprints, copy them into the rendition profile it names and repeat until it starts; then run `docbank processing build` on this file with that profile, `--plan-fingerprint` from `docbank processing plan`, and `--consent`)\n", output.String())
}

const processingTestVersionID = "123e4567-e89b-42d3-a456-426614174000"

func TestProcessingCLIWatchEmbeddingConsent(t *testing.T) {
	watchFingerprint := strings.Repeat("a", 64)
	selector := api.ProcessingSelector{NodeID: 42, ContentVersionID: processingTestVersionID, Profile: "asr"}
	setupFakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/nodes/42":
			assert.NoError(t, json.MarshalWrite(w, api.Node{
				ID: 42, Kind: "file", CurrentVersionID: processingTestVersionID,
			}))
		case "POST /api/v1/processing/plans":
			assert.NoError(t, json.MarshalWrite(w, api.ProcessingPlan{
				Selector: selector, Fingerprint: strings.Repeat("b", 64),
				WatchEmbeddingConsent: &api.WatchEmbeddingConsentPlan{
					Fingerprint: watchFingerprint, State: "required", Scope: "Published transcripts from routed watches",
				},
			}))
		case "POST /api/v1/processing/consent/grants":
			var request api.ProcessingConsentGrantRequest
			assert.NoError(t, json.UnmarshalRead(r.Body, &request))
			assert.Equal(t, api.ProcessingConsentGrantRequest{
				Selector: selector, PlanFingerprint: watchFingerprint, WatchEmbeddings: true,
			}, request)
			assert.NoError(t, json.MarshalWrite(w, api.ProcessingConsentGrant{PlanFingerprint: watchFingerprint, WatchEmbeddings: true}))
		default:
			t.Errorf("unexpected CLI request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
	out := mustCLI(t, "processing", "plan", "id:42", "--profile", "asr")
	require.Contains(t, out, watchFingerprint)
	require.Contains(t, out, "Published transcripts from routed watches")
	args := []string{"processing", "consent-watch-embeddings", "id:42", "--profile", "asr", "--plan-fingerprint", watchFingerprint}
	_, err := runCLI(t, args...)
	require.ErrorContains(t, err, "--consent is required")
	out = mustCLI(t, append(args, "--consent")...)
	require.Contains(t, out, "Automatic watch text-chunk embedding consent granted for asr")
}

func TestProcessingCLIOfficeReferenceChoice(t *testing.T) {
	fingerprint := strings.Repeat("a", 64)
	selector := api.ProcessingSelector{NodeID: 42, ContentVersionID: processingTestVersionID, Profile: "office"}
	setupFakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/nodes/42":
			assert.NoError(t, json.MarshalWrite(w, api.Node{ID: 42, Kind: "file", CurrentVersionID: processingTestVersionID}))
		case "POST /api/v1/processing/plans":
			assert.NoError(t, json.MarshalWrite(w, api.ProcessingPlan{Selector: selector,
				Fingerprint: fingerprint, ProfileFingerprint: fingerprint, RenditionIneligibleReason: "office_external_reference"}))
		case "POST /api/v1/processing/jobs":
			var request api.StartProcessingRequest
			assert.NoError(t, json.UnmarshalRead(r.Body, &request))
			assert.True(t, request.AllowOfficeExternalReferences)
			assert.True(t, request.Consent)
			assert.True(t, request.RetryUnknownOutcome)
			w.Header().Set("Content-Type", "application/x-ndjson")
			job := api.ProcessingJob{ID: fingerprint, ProfileFingerprint: fingerprint, ContentVersionID: processingTestVersionID, EmbeddingJobIDs: []string{}}
			assert.NoError(t, json.MarshalWrite(w, api.ProcessingJobEvent{Sequence: 1, Type: "job", Job: &job}))
			status := api.ProcessingStatus{JobID: job.ID, State: "completed", Phase: "published", EmbeddingJobIDs: []string{}}
			assert.NoError(t, json.MarshalWrite(w, api.ProcessingJobEvent{Sequence: 2, Type: "status", Status: &status, Terminal: true}))
		default:
			t.Errorf("unexpected CLI request %s %s", r.Method, r.URL.Path)
		}
	})
	const flag = "--allow-office-external-references"
	require.Contains(t, mustCLI(t, "processing", "plan", "id:42", "--profile", "office"), flag)
	args := []string{"processing", "build", "id:42", "--profile", "office", "--plan-fingerprint", fingerprint, "--consent"}
	_, err := runCLI(t, args...)
	require.ErrorContains(t, err, flag)
	require.Contains(t, mustCLI(t, append(args, flag)...), "completed")
}

func TestProcessingCLIProfilesPlanBuildAndStatus(t *testing.T) {
	jobID := strings.Repeat("a", 64)
	profileFingerprint := strings.Repeat("b", 64)
	planFingerprint := strings.Repeat("c", 64)
	embeddingJobID := strings.Repeat("d", 64)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		assert.Equal(t, "test-key", request.Header.Get("X-Api-Key"))
		w.Header().Set("Content-Type", "application/json")
		switch request.Method + " " + request.URL.Path {
		case "GET /api/v1/processing/profiles":
			assert.NoError(t, json.MarshalWrite(w, []api.ProcessingProfileSummary{{
				Name: "private", Fingerprint: profileFingerprint, Rendition: true,
				EmbeddingBindings: []string{"semantic"},
			}}))
		case "GET /api/v1/nodes/42":
			assert.NoError(t, json.MarshalWrite(w, api.Node{
				ID: 42, Kind: "file", Path: "/docs/report.pdf", CurrentVersionID: processingTestVersionID,
			}))
		case "POST /api/v1/processing/plans":
			assert.NoError(t, json.MarshalWrite(w, api.ProcessingPlan{
				Fingerprint: planFingerprint, VaultUID: "123e4567-e89b-42d3-a456-426614174001",
				Selector: api.ProcessingSelector{NodeID: 42, ContentVersionID: processingTestVersionID,
					Profile: "private"},
				ProfileFingerprint: profileFingerprint,
				Flow: []api.ProcessingFlowHop{{Capability: "rendition", ProviderID: "docling-local",
					TrustBoundary: "private-network", InputClasses: []string{"document_bytes"},
					DiscloseFilename: true, Filename: "report.pdf",
					RuntimeDisclosure: api.ProcessingRuntimeDisclosure{
						ImmediateProcessor: "docbank rendition adapter", UltimateProcessor: "Docling Serve",
						Endpoint: "http://docling.internal:5001", Deployment: strings.Repeat("e", 64),
						Model: "layout", ModelRevision: "2026.08", MetadataClasses: []string{"synthetic_filename"},
						RetainedArtifactRoles: []string{"sanitized_markdown"}}}},
				DisclosedClasses: []string{"document_bytes"}, RetainedClasses: []string{"sanitized_markdown"},
				Estimate:        api.ProcessingEstimate{SourceBytes: 1024, ProviderCalls: 1, VectorSpaces: 1},
				ConsentRequired: true, BackupConsequence: "retained derivatives enter future snapshots",
			}))
		case "POST /api/v1/processing/jobs":
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, err := w.Write([]byte(`{"sequence":1,"type":"job","job":{"id":"` + jobID +
				`","embedding_job_ids":["` + embeddingJobID + `"],"profile_fingerprint":"` +
				profileFingerprint + `","content_version_id":"` + processingTestVersionID + `"}}` + "\n" +
				`{"sequence":2,"type":"status","status":{"job_id":"` + jobID +
				`","state":"partial","phase":"embedding","failure_code":"provider_unavailable",` +
				`"embedding_job_ids":["` + embeddingJobID + `"],"completed_bindings":0},"terminal":true}` + "\n"))
			assert.NoError(t, err)
		case "GET /api/v1/processing/jobs/" + jobID:
			assert.NoError(t, json.MarshalWrite(w, api.ProcessingStatus{
				JobID: jobID, State: "partial", Phase: "embedding", FailureCode: "provider_unavailable",
				EmbeddingJobIDs: []string{embeddingJobID}, CompletedBindings: 0,
			}))
		default:
			http.Error(w, request.Method+" "+request.URL.Path, http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	c := daemonconn.New(server.URL, "test-key")

	profilesCommand, profilesOutput := processingTestCommand()
	require.NoError(t, runProcessingProfiles(profilesCommand, c, false))
	assert.Contains(t, profilesOutput.String(), "private")
	assert.Contains(t, profilesOutput.String(), "rendition")
	assert.Contains(t, profilesOutput.String(), "semantic")

	planCommand, planOutput := processingTestCommand()
	require.NoError(t, runProcessingPlan(planCommand, c, "id:42", "private", false))
	assert.Contains(t, planOutput.String(), "docling-local")
	assert.Contains(t, planOutput.String(), "private-network")
	assert.Contains(t, planOutput.String(), "Docling Serve")
	assert.Contains(t, planOutput.String(), "http://docling.internal:5001")
	assert.Contains(t, planOutput.String(), "layout@2026.08")
	assert.Contains(t, planOutput.String(), "synthetic_filename")
	assert.Contains(t, planOutput.String(), "sanitized_markdown")
	assert.Contains(t, planOutput.String(), "report.pdf")
	assert.Contains(t, planOutput.String(), planFingerprint)

	buildCommand, buildOutput := processingTestCommand()
	require.NoError(t, runProcessingBuild(buildCommand, c, "id:42", "private", planFingerprint, true, false, false))
	assert.Contains(t, buildOutput.String(), jobID)
	assert.Contains(t, buildOutput.String(), "partial")
	assert.Contains(t, buildOutput.String(), "provider_unavailable")

	ndjsonCommand, ndjsonOutput := processingTestCommand()
	require.NoError(t, runProcessingBuild(ndjsonCommand, c, "id:42", "private", planFingerprint, true, false, true))
	lines := strings.Split(strings.TrimSpace(ndjsonOutput.String()), "\n")
	require.Len(t, lines, 2)
	var first, second api.ProcessingJobEvent
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &first))
	require.NoError(t, json.Unmarshal([]byte(lines[1]), &second))
	assert.Equal(t, "job", first.Type)
	assert.Equal(t, jobID, first.Job.ID)
	assert.Equal(t, "status", second.Type)
	assert.True(t, second.Terminal)
	assert.Equal(t, "partial", second.Status.State)

	statusCommand, statusOutput := processingTestCommand()
	require.NoError(t, runProcessingStatus(statusCommand, c, jobID, true))
	var status api.ProcessingStatus
	require.NoError(t, json.Unmarshal(statusOutput.Bytes(), &status))
	assert.Equal(t, "partial", status.State)
}

func TestProcessingCLINDJSONFlushesDurableJobBeforeTerminalStatus(t *testing.T) {
	jobID := strings.Repeat("a", 64)
	profileFingerprint := strings.Repeat("b", 64)
	terminalRelease := make(chan struct{})
	jobFlushed := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(terminalRelease) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		switch request.Method + " " + request.URL.Path {
		case "GET /api/v1/nodes/42":
			w.Header().Set("Content-Type", "application/json")
			if !assert.NoError(t, json.MarshalWrite(w, api.Node{ID: 42, Kind: "file",
				CurrentVersionID: processingTestVersionID})) {
				return
			}
		case "POST /api/v1/processing/plans":
			assert.NoError(t, json.MarshalWrite(w, api.ProcessingPlan{Fingerprint: strings.Repeat("c", 64),
				Selector:           api.ProcessingSelector{NodeID: 42, ContentVersionID: processingTestVersionID, Profile: "private"},
				ProfileFingerprint: profileFingerprint}))
		case "POST /api/v1/processing/jobs":
			w.Header().Set("Content-Type", "application/x-ndjson")
			job := api.ProcessingJob{ID: jobID, EmbeddingJobIDs: []string{},
				ProfileFingerprint: profileFingerprint, ContentVersionID: processingTestVersionID}
			if !assert.NoError(t, json.MarshalWrite(w, api.ProcessingJobEvent{Sequence: 1, Type: "job", Job: &job})) {
				return
			}
			flusher, ok := w.(http.Flusher)
			if !assert.True(t, ok) {
				return
			}
			flusher.Flush()
			close(jobFlushed)
			<-terminalRelease
			status := api.ProcessingStatus{JobID: jobID, State: "completed", Phase: "published",
				EmbeddingJobIDs: []string{}}
			assert.NoError(t, json.MarshalWrite(w, api.ProcessingJobEvent{Sequence: 2, Type: "status",
				Status: &status, Terminal: true}))
		default:
			http.NotFound(w, request)
		}
	}))
	t.Cleanup(server.Close)
	c := daemonconn.New(server.URL, "test-key")
	command := &cobra.Command{}
	command.SetContext(t.Context())
	output := &synchronizedBuffer{written: make(chan struct{}, 1)}
	command.SetOut(output)
	command.SetErr(output)
	done := make(chan error, 1)
	go func() {
		done <- runProcessingBuild(command, c, "id:42", "private", strings.Repeat("c", 64), true, false, true)
	}()

	<-jobFlushed
	// The command is still waiting for the blocked terminal event, so the job
	// event must reach the output before the command returns.
	for !strings.Contains(output.String(), `"type":"job"`) {
		select {
		case <-output.written:
		case err := <-done:
			require.Failf(t, "the durable job event must be observable while terminal delivery is blocked", "command returned first: %v", err)
		case <-time.After(10 * time.Second):
			// A safety net: the event is written as soon as the command reads it.
			require.FailNow(t, "the durable job event must be observable while terminal delivery is blocked")
		}
	}
	releaseOnce.Do(func() { close(terminalRelease) })
	require.NoError(t, <-done)
	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	require.Len(t, lines, 2)
}

func TestProcessingCLIBuildRequiresReviewedFingerprintAndConsent(t *testing.T) {
	command, _ := processingTestCommand()
	err := runProcessingBuild(command, daemonconn.New("http://127.0.0.1:1", "test-key"),
		"id:42", "private", "", true, false, false)
	require.ErrorContains(t, err, "plan fingerprint")

	err = runProcessingBuild(command, daemonconn.New("http://127.0.0.1:1", "test-key"),
		"id:42", "private", strings.Repeat("a", 64), false, false, false)
	require.ErrorContains(t, err, "--consent")
}

func TestProcessingCLIBuildFailureIncludesDurableJobID(t *testing.T) {
	jobID := strings.Repeat("a", 64)
	for _, truncated := range []bool{false, true} {
		t.Run(strconv.FormatBool(truncated), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch request.URL.Path {
				case "/api/v1/nodes/42":
					assert.NoError(t, json.MarshalWrite(w, api.Node{
						ID: 42, Kind: "file", CurrentVersionID: processingTestVersionID}))
				case "/api/v1/processing/plans":
					assert.NoError(t, json.MarshalWrite(w, api.ProcessingPlan{Fingerprint: strings.Repeat("b", 64),
						Selector:           api.ProcessingSelector{NodeID: 42, ContentVersionID: processingTestVersionID, Profile: "private"},
						ProfileFingerprint: strings.Repeat("c", 64)}))
				case "/api/v1/processing/jobs":
					w.Header().Set("Content-Type", "application/x-ndjson")
					assert.NoError(t, json.MarshalWrite(w, api.ProcessingJobEvent{
						Sequence: 1, Type: "job", Job: &api.ProcessingJob{ID: jobID, ContentVersionID: processingTestVersionID, ProfileFingerprint: strings.Repeat("c", 64)}}))
					if !truncated {
						assert.NoError(t, json.MarshalWrite(w, api.ProcessingJobEvent{
							Sequence: 2, Type: "status", Terminal: true, Status: &api.ProcessingStatus{
								JobID: jobID, State: "failed", FailureCode: "provider_unavailable"}}))
					}
				case "/api/v1/processing/jobs/" + jobID:
					assert.NoError(t, json.MarshalWrite(w, api.ProcessingStatus{
						JobID: jobID, State: "failed", FailureCode: "provider_unavailable"}))
				default:
					http.NotFound(w, request)
				}
			}))
			t.Cleanup(server.Close)
			command, _ := processingTestCommand()
			err := runProcessingBuild(command, daemonconn.New(server.URL, "test-key"),
				"id:42", "private", strings.Repeat("b", 64), true, false, false)
			require.ErrorContains(t, err, jobID)
			assert.Equal(t, exitGeneral, commandExitCode(err, true))
		})
	}
}

func TestProcessingCLIValidatesBeforeDaemon(t *testing.T) {
	t.Setenv("DOCBANK_HOME", t.TempDir())
	_, err := runCLI(t, "processing", "build", "id:42", "--profile", "private")
	require.ErrorContains(t, err, "plan fingerprint")
	_, err = runCLI(t, "rendition", "get", "not-a-hash")
	require.ErrorContains(t, err, "attachment ID")
	_, err = runCLI(t, "search", "query", "--mode", "auto", "--profile", "private")
	require.ErrorContains(t, err, "--source-version")
}

func processingTestCommand() (*cobra.Command, *bytes.Buffer) {
	var output bytes.Buffer
	command := &cobra.Command{}
	command.SetContext(context.Background())
	command.SetOut(&output)
	command.SetErr(&output)
	return command, &output
}

type synchronizedBuffer struct {
	mu   sync.Mutex
	data bytes.Buffer
	// written receives a signal after each write, if it is set.
	written chan struct{}
}

func (buffer *synchronizedBuffer) Write(value []byte) (int, error) {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()
	written, err := buffer.data.Write(value)
	if buffer.written != nil {
		select {
		case buffer.written <- struct{}{}:
		default:
		}
	}
	if err != nil {
		return written, fmt.Errorf("writing synchronized test output: %w", err)
	}
	return written, nil
}

func (buffer *synchronizedBuffer) String() string {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()
	return buffer.data.String()
}

func TestProcessingCLIBuildRejectsChangedPlanBeforeStarting(t *testing.T) {
	for _, changeSelector := range []bool{false, true} {
		t.Run(strconv.FormatBool(changeSelector), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch request.URL.Path {
				case "/api/v1/nodes/42":
					assert.NoError(t, json.MarshalWrite(w, api.Node{ID: 42, Kind: "file", CurrentVersionID: processingTestVersionID}))
				case "/api/v1/processing/plans":
					plan := api.ProcessingPlan{Fingerprint: strings.Repeat("b", 64), ProfileFingerprint: strings.Repeat("c", 64),
						Selector: api.ProcessingSelector{NodeID: 42, ContentVersionID: processingTestVersionID, Profile: "private"}}
					if changeSelector {
						plan.Selector.NodeID = 43
					} else {
						plan.Fingerprint = strings.Repeat("d", 64)
					}
					assert.NoError(t, json.MarshalWrite(w, plan))
				default:
					t.Error("processing must not start after the reviewed plan changes")
					http.NotFound(w, request)
				}
			}))
			t.Cleanup(server.Close)
			command, _ := processingTestCommand()
			err := runProcessingBuild(command, daemonconn.New(server.URL, "test-key"),
				"id:42", "private", strings.Repeat("b", 64), true, false, false)
			require.ErrorIs(t, err, daemonconn.ErrProcessingPlanChanged)
		})
	}
}

func TestProcessingStatusShowsEmbeddingReuse(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	require.NoError(t, writeProcessingStatus(cmd, api.ProcessingStatus{ReusedRows: 4, ProviderCalls: 2,
		FailureCode: "document_chars_exceeded", FailureCharacters: 131900, FailureCharacterLimit: 100000}))
	assert.Regexp(t, `embedding inputs reused:\s+4\b`, out.String())
	assert.Regexp(t, `provider calls:\s+2\b`, out.String())
	assert.Regexp(t, `characters:\s+131900 \(limit 100000\)`, out.String())
}
