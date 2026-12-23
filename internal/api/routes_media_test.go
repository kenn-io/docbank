package api_test

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
)

func TestMediaRoutesAreAuthenticatedAndCoverTheTwelveContracts(t *testing.T) {
	t.Parallel()
	var worker renditionTestWorker
	ts, catalog := newTestServer(t, configureMediaTestServiceWith(t, mediaTestOptions{Worker: &worker}))
	unauthorized, body := get(t, ts, "/api/v1/media/sources?limit=10",
		map[string]string{"X-Api-Key": ""})
	require.Equal(t, 401, unauthorized.StatusCode, body)
	browserToken := issueWebSession(t, ts)
	browserDenied, browserBody := get(t, ts,
		"/api/v1/media/sources/missing/versions/missing/transcript?content_version_id=00000000-0000-4000-8000-000000000001",
		map[string]string{"X-Api-Key": "", api.WebSessionHeader: browserToken})
	require.Equal(t, http.StatusForbidden, browserDenied.StatusCode, browserBody)
	require.Contains(t, browserBody, `"code":"web_session_read_only"`)
	invalidTranscript, invalidBody := get(t, ts,
		"/api/v1/media/sources/missing/versions/missing/transcript?content_version_id=bad",
		nil)
	require.Equal(t, http.StatusUnprocessableEntity, invalidTranscript.StatusCode, invalidBody)
	missingTranscript, missingBody := get(t, ts,
		"/api/v1/media/sources/missing/versions/missing/transcript?content_version_id=00000000-0000-4000-8000-000000000001",
		nil)
	require.Equal(t, http.StatusNotFound, missingTranscript.StatusCode, missingBody)
	c := daemonconn.New(ts.URL, testAPIKey)
	spoofed, spoofedBody := do(t, ts, http.MethodPost, "/api/v1/media/sources", nil,
		map[string]any{"operation_id": "00000000-0000-4000-8000-000000000300",
			"reference_url": "https://recordings.invalid/private", "caller_principal": "other"})
	require.Equal(t, http.StatusUnprocessableEntity, spoofed.StatusCode, spoofedBody)

	empty, err := c.MediaSources(t.Context(), "", 10)
	require.NoError(t, err)
	require.Empty(t, empty.Items)
	require.NotNil(t, empty.Items)

	wav := mediatest.WAV()
	digest := processingTestHash(string(wav))
	receipt, err := c.SubmitSuppliedMedia(t.Context(), api.MediaSuppliedMetadata{
		OperationID: "00000000-0000-4000-8000-000000000301", Filename: "call.wav",
		MediaType: "audio/wav", SHA256: digest, ByteLength: int64(len(wav)),
		Occurrence: api.MediaOccurrenceBody{Ref: "message-1", Revision: "1", Filename: "call.wav"},
	}, bytes.NewReader(wav))
	require.NoError(t, err)
	require.Equal(t, "succeeded", receipt.OperationState)

	status, err := c.MediaStatus(t.Context(), receipt.SourceID)
	require.NoError(t, err)
	require.Equal(t, receipt.ContentVersionID, status.ContentVersionID)
	require.Equal(t, receipt.OperationID, status.OperationID)
	page, err := c.MediaSources(t.Context(), "", 10)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	occurrences, err := c.MediaOccurrences(t.Context(), daemonconn.MediaOccurrenceOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, occurrences.Items, 1)

	declared, err := c.DeclareMediaOccurrence(t.Context(), api.MediaOccurrenceMutationBody{
		OperationID: "00000000-0000-4000-8000-000000000302", SourceID: receipt.SourceID,
		Occurrence: api.MediaOccurrenceBody{Ref: "message-2", Revision: "1", Filename: "copy.wav"},
	})
	require.NoError(t, err)
	require.NotEmpty(t, declared.OccurrenceID)
	revoked, err := c.RevokeMediaOccurrence(t.Context(), declared.OccurrenceID,
		api.MediaOccurrenceRevokeBody{OperationID: "00000000-0000-4000-8000-000000000303", Revision: "1"})
	require.NoError(t, err)
	require.Equal(t, declared.OccurrenceID, revoked.OccurrenceID)

	transcript := []byte("synthetic exact phrase\n")
	artifact, err := c.ImportMediaArtifact(t.Context(), receipt.SourceID, api.MediaArtifactMetadata{
		OperationID: "00000000-0000-4000-8000-000000000304", OccurrenceID: receipt.OccurrenceID,
		Kind: "transcript", Filename: "call.txt", MediaType: "text/plain",
		SHA256: processingTestHash(string(transcript)), ByteLength: int64(len(transcript)),
	}, bytes.NewReader(transcript))
	require.NoError(t, err)
	require.NotEmpty(t, artifact.ContentVersionID)
	require.NotEmpty(t, artifact.SuppliedInputID)
	var metadataExport bytes.Buffer
	require.NoError(t, catalog.ExportMetadata(t.Context(), &metadataExport))
	require.Contains(t, metadataExport.String(), `"origin":"supplied"`)
	_, err = c.ImportMediaArtifact(t.Context(), receipt.SourceID, api.MediaArtifactMetadata{
		OperationID: "00000000-0000-4000-8000-000000000399", OccurrenceID: receipt.OccurrenceID,
		Kind: "transcript", Provider: strings.Repeat("p", 129), Filename: "invalid.txt", MediaType: "text/plain",
		SHA256: processingTestHash(string(transcript)), ByteLength: int64(len(transcript)),
	}, bytes.NewReader(transcript))
	require.Error(t, err)

	missingProcessing, missingBody := do(t, ts, http.MethodPost,
		"/api/v1/media/sources/"+receipt.SourceID+"/retry", nil,
		map[string]any{"operation_id": "00000000-0000-4000-8000-000000000309"})
	require.Equal(t, http.StatusUnprocessableEntity, missingProcessing.StatusCode, missingBody)

	version, err := catalog.ContentVersionByID(t.Context(), receipt.ContentVersionID)
	require.NoError(t, err)
	selector := api.ProcessingSelector{NodeID: version.NodeID,
		ContentVersionID: version.ID, Profile: processing.SuppliedMediaProfileName}
	processingPlan, err := c.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})

	require.NoError(t, err)
	_, err = c.API().GrantDocumentProcessingConsent(t.Context(), &apiclient.GrantDocumentProcessingConsentRequestOptions{Body: &api.ProcessingConsentGrantRequest{Selector: selector, PlanFingerprint: processingPlan.Fingerprint}})

	require.NoError(t, err)
	retry := api.MediaRetryBody{
		OperationID: "00000000-0000-4000-8000-000000000305",
		Processing: &api.MediaProcessingBody{Profile: processing.SuppliedMediaProfileName,
			SuppliedInputID: artifact.SuppliedInputID},
	}
	queued, err := c.RetryMedia(t.Context(), receipt.SourceID, retry)
	require.NoError(t, err)
	require.NotEmpty(t, queued.JobID)
	require.Equal(t, "queued", queued.OperationState)
	worker.runQueued(t)
	processed, err := c.MediaStatus(t.Context(), receipt.SourceID)
	require.NoError(t, err)
	require.Equal(t, queued.OperationID, processed.OperationID)
	require.Equal(t, []string{"succeeded", "transcribed"}, []string{processed.OperationState, processed.CoverageState})
	// msgvault replays the same request to read its receipt; the state comes from the job.
	replayed, err := c.RetryMedia(t.Context(), receipt.SourceID, retry)
	require.NoError(t, err)
	require.Equal(t, []string{"succeeded", "transcribed"}, []string{replayed.OperationState, replayed.CoverageState})
	replayed.OperationState, replayed.CoverageState = queued.OperationState, queued.CoverageState
	require.Equal(t, queued, replayed, "job, operation, version, occurrence and input IDs are unchanged")
	jobStatus, err := c.ProcessingStatus(t.Context(), queued.JobID)
	require.NoError(t, err)
	require.Equal(t, "completed", jobStatus.State)
	waiter, err := catalog.RenditionJobWaiterByID(t.Context(), queued.JobID)
	require.NoError(t, err)
	rendition, err := c.Rendition(t.Context(), waiter.AttachmentID, 1<<20)
	require.NoError(t, err)
	var renditionBytes bytes.Buffer
	_, err = rendition.CopyVerified(&renditionBytes)
	require.NoError(t, err)
	require.NoError(t, rendition.Close())
	require.Contains(t, renditionBytes.String(), "synthetic exact phrase")
	requireRecordingText(t, ts, catalog, version.ID, waiter.AttachmentID)

	search, err := c.SearchDocuments(t.Context(), api.DocumentSearchRequest{Query: "synthetic exact phrase",
		Mode: "lexical", Profile: processing.SuppliedMediaProfileName, Limit: 10,
		Fence: api.DocumentSourceFence{VaultUID: catalog.VaultID(), ContentVersionIDs: []string{version.ID}}})
	require.NoError(t, err)
	require.NotEmpty(t, search.Results)
	selectedRequest := api.DocumentSearchRequest{Query: "synthetic exact phrase",
		Mode: "auto", Profile: processing.SuppliedMediaProfileName, Limit: 10,
		Fence: api.DocumentSourceFence{VaultUID: catalog.VaultID(), ContentVersionIDs: []string{version.ID}},
		MediaSources: []api.DocumentMediaSourceSelector{{SourceID: receipt.SourceID,
			SourceVersionID: receipt.SourceVersionID, ContentVersionID: version.ID}}}
	selectedSearch, err := c.SearchDocuments(t.Context(), selectedRequest)
	require.NoError(t, err)
	require.True(t, selectedSearch.MediaSourceSelection)
	require.Equal(t, "auto", selectedSearch.RequestedMode)
	require.Equal(t, "lexical", selectedSearch.ActualMode)
	require.Len(t, selectedSearch.Results, 1)
	require.Equal(t, receipt.SourceID, selectedSearch.Results[0].Evidence[0].MediaSources[0].SourceID)
	require.Len(t, selectedSearch.MediaSelections, 1)
	require.Equal(t, artifact.SuppliedInputID, selectedSearch.MediaSelections[0].SuppliedInputID)

	emptyRequest := selectedRequest
	emptyRequest.MediaSources[0].SuppliedInputIDs = []string{}
	response, body := do(t, ts, http.MethodPost, "/api/v1/search", nil, emptyRequest)
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	var emptyReport api.DocumentSearchReport
	require.NoError(t, json.Unmarshal([]byte(body), &emptyReport))
	require.Empty(t, emptyReport.Results)
	require.Equal(t, "auto", emptyReport.RequestedMode)
	require.Equal(t, "lexical", emptyReport.ActualMode)
	transcriptResult, err := c.MediaTranscript(t.Context(), receipt.SourceID, receipt.SourceVersionID, receipt.ContentVersionID)
	require.NoError(t, err)
	require.Equal(t, "ready", transcriptResult.EvidenceState)
	require.NotNil(t, transcriptResult.Transcript)
	active, err := catalog.ActiveRenditionByAttachment(t.Context(), waiter.AttachmentID)
	require.NoError(t, err)
	require.Equal(t, "media-transcript-read/v1", transcriptResult.ContractVersion)
	require.Equal(t, version.NodeID, transcriptResult.NodeID)
	require.Equal(t, digest, transcriptResult.SourceSHA256)
	require.Equal(t, active.Attachment.Profile.Fingerprint, transcriptResult.Transcript.ProfileFingerprint)
	require.Equal(t, active.Build.EvidenceChecksum, transcriptResult.Transcript.EvidenceChecksum)
	var transcriptHash string
	for _, saved := range active.Build.Artifacts {
		if saved.Role == string(document.EvidenceArtifactTranscript) {
			transcriptHash = saved.Checksum
		}
	}
	require.NotEmpty(t, transcriptHash)
	require.Equal(t, transcriptHash, transcriptResult.Transcript.ArtifactSHA256)
	require.Equal(t, "partial", transcriptResult.Transcript.SpeechState)
	require.Empty(t, transcriptResult.Transcript.Language)
	require.Equal(t, "supplied", transcriptResult.Transcript.Origin)
	require.Equal(t, search.Results[0].Evidence[0].BuildID, transcriptResult.Transcript.BuildID)
	require.Equal(t, artifact.SuppliedInputID, transcriptResult.Transcript.SuppliedInputID)
	require.Len(t, transcriptResult.Transcript.Units, 1)
	require.Equal(t, "synthetic exact phrase\n", transcriptResult.Transcript.Units[0].Text)
	staleTranscript, err := c.MediaTranscript(t.Context(), receipt.SourceID, receipt.SourceVersionID,
		"00000000-0000-4000-8000-000000000001")
	require.NoError(t, err)
	require.Equal(t, "stale", staleTranscript.EvidenceState)
	require.Nil(t, staleTranscript.Transcript)

	origins, err := c.MediaOrigins(t.Context())
	require.NoError(t, err)
	require.Len(t, origins.Items, 1)
	privateReference := "https://recordings.invalid/private-id?token=SECRET"
	plan, err := c.PlanMediaAcquisition(t.Context(), api.MediaReferenceBody{ReferenceURL: privateReference})
	require.NoError(t, err)
	require.NotContains(t, plan.PlanToken, "SECRET")
	grant, err := c.GrantMediaAcquisition(t.Context(), api.MediaAcquisitionGrantBody{
		OperationID: "00000000-0000-4000-8000-000000000306", PlanToken: plan.PlanToken})
	require.NoError(t, err)
	require.NotEmpty(t, grant.GrantID)
	revoke, err := c.RevokeMediaAcquisition(t.Context(), api.MediaAcquisitionRevokeBody{
		OperationID: "00000000-0000-4000-8000-000000000307", OriginID: "synthetic"})
	require.NoError(t, err)
	require.Equal(t, int64(1), revoke.Fence)

	remote, err := c.SubmitRemoteRecording(t.Context(), api.MediaReferenceBody{
		OperationID: "00000000-0000-4000-8000-000000000308", ReferenceURL: privateReference,
		Occurrence: api.MediaOccurrenceBody{Ref: "remote-1", Revision: "1", Filename: "remote.wav"},
	})
	require.NoError(t, err)
	require.Equal(t, "access_required", remote.Outcome)
	remoteStatus, err := c.MediaStatus(t.Context(), remote.SourceID)
	require.NoError(t, err)
	require.Equal(t, remote.OperationID, remoteStatus.OperationID)
	require.Equal(t, "access_required", remoteStatus.Outcome)
	listed, err := c.MediaSources(t.Context(), "", 10)
	require.NoError(t, err)
	require.Contains(t, listed.Items, api.MediaSourceRow{
		SourceID: remote.SourceID, Filename: "remote.wav", Outcome: "access_required",
		CoverageState: "unprocessed",
	})
	require.NotContains(t, remote.SourceID, "private-id")
	require.NotContains(t, body, catalog.BlobsDir)
}

func TestDocumentSearchContentFirstTranscript(t *testing.T) {
	t.Parallel()
	var worker renditionTestWorker
	ts, catalog := newTestServer(t, configureMediaTestServiceWith(t, mediaTestOptions{LexicalLimit: 1, Worker: &worker}))
	c := daemonconn.New(ts.URL, testAPIKey)
	receipt := submitTestRecording(t, c, "mercury.wav", "synthetic-mercury")
	transcript := "mercury retained transcript evidence\n"
	version, err := catalog.ContentVersionByID(t.Context(), receipt.ContentVersionID)
	require.NoError(t, err)
	recording, err := catalog.NodeByID(t.Context(), version.NodeID)
	require.NoError(t, err)
	_, _, err = catalog.Move(t.Context(), recording.ID, *recording.ParentID, "mercury-recording.wav", recording.Revision)
	require.NoError(t, err)
	queued := processRecordingText(t, c, &worker, receipt, version, recordingText{
		"transcript", "captions.txt", "text/plain", processing.SuppliedMediaProfileName, transcript})
	processed, err := c.MediaStatus(t.Context(), receipt.SourceID)
	require.NoError(t, err)
	require.Equal(t, queued.OperationID, processed.OperationID)
	require.Equal(t, "succeeded", processed.OperationState)
	fence := []string{version.ID}
	for _, name := range []string{"mercury-a.txt", "mercury-b.txt"} {
		node := createFileWithContent(t, ts, catalog, "/"+name, "unrelated synthetic text "+name)
		fence = append(fence, node.CurrentVersionID)
	}
	request := api.DocumentSearchRequest{
		Query: "mercury", Mode: "lexical", Profile: processing.SuppliedMediaProfileName, Limit: 1,
		Fence: api.DocumentSourceFence{VaultUID: catalog.VaultID(), ContentVersionIDs: fence},
	}
	control, controlBody := do(t, ts, http.MethodPost, "/api/v1/search", nil, request)
	require.Equal(t, http.StatusOK, control.StatusCode, controlBody)
	var controlReport api.DocumentSearchReport
	require.NoError(t, json.Unmarshal([]byte(controlBody), &controlReport))
	require.Len(t, controlReport.Results, 1)
	require.Equal(t, "node_name", controlReport.Results[0].Evidence[0].Kind)
	require.Nil(t, controlReport.MediaSelections)
	require.NotContains(t, controlBody, "media_selections")
	require.True(t, controlReport.Truncated)
	falseResponse, falseBody := do(t, ts, http.MethodPost, "/api/v1/search", nil, map[string]any{
		"query": request.Query, "mode": request.Mode, "profile": request.Profile,
		"limit": request.Limit, "fence": request.Fence, "content_first": false,
	})
	request.ContentFirst = true
	response, body := do(t, ts, http.MethodPost, "/api/v1/search", nil, request)
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	require.Equal(t, http.StatusOK, falseResponse.StatusCode, falseBody)
	var falseReport api.DocumentSearchReport
	require.NoError(t, json.Unmarshal([]byte(falseBody), &falseReport))
	require.Equal(t, controlReport.Results, falseReport.Results)
	require.Equal(t, controlReport.Truncated, falseReport.Truncated)
	var report api.DocumentSearchReport
	require.NoError(t, json.Unmarshal([]byte(body), &report))
	require.Len(t, report.Results, 1)
	require.Equal(t, version.ID, report.Results[0].ContentVersionID)
	require.Equal(t, "rendition_segment", report.Results[0].Evidence[0].Kind)
	require.NotEmpty(t, report.Results[0].Evidence[0].BuildID)
	require.Contains(t, report.Results[0].Excerpt, "mercury retained transcript evidence")
	typedReport, err := c.SearchDocuments(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, report.Results, typedReport.Results)
}

func TestMediaSearchAdmitsCompleteSelectorBody(t *testing.T) {
	t.Parallel()
	ts, catalog := newTestServer(t, configureMediaTestService(t))
	request := api.DocumentSearchRequest{Query: "cue", Mode: "lexical", Profile: processing.SuppliedMediaProfileName, Fence: api.DocumentSourceFence{VaultUID: catalog.VaultID()}}
	for i := range 4096 {
		id := fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
		request.Fence.ContentVersionIDs = append(request.Fence.ContentVersionIDs, id)
		request.MediaSources = append(request.MediaSources, api.DocumentMediaSourceSelector{SourceID: strings.Repeat("\x01", 256), SourceVersionID: strings.Repeat("\x02", 256), ContentVersionID: id})
	}
	encoded, err := json.Marshal(request)
	require.NoError(t, err)
	require.Greater(t, len(encoded), 1<<20)
	require.Less(t, len(encoded), 16<<20)
	tooMany := request
	tooMany.MediaSources = append(tooMany.MediaSources, request.MediaSources[0])
	emptySelection := request
	emptySelection.MediaSources = api.MediaSearchSources{}
	id := request.Fence.ContentVersionIDs[0]
	invalid := api.DocumentSearchRequest{Query: "cue", Mode: "lexical", Profile: processing.SuppliedMediaProfileName, Fence: api.DocumentSourceFence{VaultUID: catalog.VaultID(), ContentVersionIDs: []string{id}}, MediaSources: []api.DocumentMediaSourceSelector{{SourceID: strings.Repeat("é", 129), SourceVersionID: "version", ContentVersionID: id}}}
	unsupported := invalid
	unsupported.MediaSources = api.MediaSearchSources{{SourceID: "source", SourceVersionID: "version", ContentVersionID: id}}
	reranked := unsupported
	reranked.Rerank = true
	semantic := unsupported
	semantic.Mode = "semantic"
	hybrid := unsupported
	hybrid.Mode = "hybrid"
	rawInput := func(input any) any {
		return map[string]any{"query": "cue", "mode": "lexical", "profile": processing.SuppliedMediaProfileName, "fence": invalid.Fence, "media_sources": []map[string]any{{"source_id": "source", "source_version_id": "version", "content_version_id": id, "supplied_input_ids": input}}}
	}
	for _, tc := range []struct {
		name      string
		body      any
		status    int
		errorText string
	}{
		{"complete_body", request, http.StatusOK, ""},
		{"empty_selection", emptySelection, http.StatusUnprocessableEntity, "expected array length >= 1"},
		{"null_selection", map[string]any{"query": "cue", "mode": "lexical", "profile": processing.SuppliedMediaProfileName, "fence": invalid.Fence, "media_sources": nil}, http.StatusUnprocessableEntity, ""},
		{"selector_count", tooMany, http.StatusUnprocessableEntity, "expected array length <= 4096"},
		{"UTF8_byte_bound", invalid, http.StatusUnprocessableEntity, `"code":"invalid_media_search"`},
		{"reranking", reranked, http.StatusUnprocessableEntity, `"code":"invalid_media_search"`},
		{"semantic", semantic, http.StatusOK, ""},
		{"hybrid", hybrid, http.StatusOK, ""},
		{"null_inputs", rawInput(nil), http.StatusUnprocessableEntity, ""},
		{"invalid_input_identity", rawInput([]string{"invalid-input"}), http.StatusUnprocessableEntity, ""},
		{"input_count", rawInput(slices.Repeat([]string{strings.Repeat("a", 64)}, 65)), http.StatusUnprocessableEntity, "expected array length <= 64"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			encoded, err := json.Marshal(tc.body)
			require.NoError(t, err)
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/api/v1/search", bytes.NewReader(encoded))
			request.Header.Set("X-Api-Key", testAPIKey)
			request.Header.Set("Content-Type", "application/json")
			// Test body admission and validation independently of socket read deadlines.
			response := httptest.NewRecorder()
			catalog.Server.Handler().ServeHTTP(response, request)
			body := response.Body.String()
			require.Equal(t, tc.status, response.Code, body)
			if tc.status == http.StatusOK {
				var report api.DocumentSearchReport
				require.NoError(t, json.Unmarshal([]byte(body), &report))
				require.True(t, report.MediaSourceSelection)
				require.NotNil(t, report.MediaSelections)
				require.Empty(t, report.MediaSelections)
				require.Contains(t, body, `"media_selections":[]`)
			} else if tc.errorText != "" {
				require.Contains(t, body, tc.errorText)
			}
		})
	}
}

func TestMediaTranscriptHTTPReturnsUnavailableWithoutProcessing(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, nil)
	response, body := get(t, ts,
		"/api/v1/media/sources/missing/versions/missing/transcript?content_version_id=00000000-0000-4000-8000-000000000001",
		nil)
	require.Equal(t, http.StatusServiceUnavailable, response.StatusCode, body)
	require.Contains(t, body, `"code":"capability_unavailable"`)
}

func TestMediaUploadsOutliveRequestTimeout(t *testing.T) {
	t.Parallel()
	for _, artifact := range []bool{false, true} {
		t.Run(fmt.Sprintf("artifact=%t", artifact), func(t *testing.T) {
			ts, catalog := newTestServer(t, configureMediaTestService(t))
			wav := mediatest.WAV()
			supplied := api.MediaSuppliedMetadata{
				OperationID: "00000000-0000-4000-8000-000000000601", Filename: "slow.wav",
				MediaType: "audio/wav", SHA256: processingTestHash(string(wav)), ByteLength: int64(len(wav)),
				Occurrence: api.MediaOccurrenceBody{Ref: "slow-upload", Revision: "1"},
			}
			endpoint := "/api/v1/media/sources"
			var metadata any = supplied
			if artifact {
				retained, err := daemonconn.New(ts.URL, testAPIKey).SubmitSuppliedMedia(t.Context(), supplied, bytes.NewReader(wav))
				require.NoError(t, err)
				endpoint += "/" + retained.SourceID + "/artifacts"
				metadata = api.MediaArtifactMetadata{
					OperationID: "00000000-0000-4000-8000-000000000602", OccurrenceID: retained.OccurrenceID,
					Kind: "media", Filename: supplied.Filename, MediaType: supplied.MediaType,
					SHA256: supplied.SHA256, ByteLength: supplied.ByteLength,
				}
			}
			var body bytes.Buffer
			writer := multipart.NewWriter(&body)
			part, err := writer.CreateFormField("metadata")
			require.NoError(t, err)
			require.NoError(t, json.MarshalWrite(part, metadata))
			part, err = writer.CreateFormFile("file", supplied.Filename)
			require.NoError(t, err)
			_, err = part.Write(wav)
			require.NoError(t, err)
			require.NoError(t, writer.Close())
			synctest.Test(t, func(t *testing.T) {
				reader, stream := io.Pipe()
				defer func() { _ = reader.Close() }()
				go func() {
					time.Sleep(61 * time.Second)
					_, writeErr := stream.Write(body.Bytes())
					_ = stream.CloseWithError(writeErr)
				}()
				request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://localhost"+endpoint, reader)
				request.Header.Set("X-Api-Key", testAPIKey)
				request.Header.Set("Content-Type", writer.FormDataContentType())
				response := httptest.NewRecorder()
				catalog.Server.Handler().ServeHTTP(response, request)
				require.Equal(t, http.StatusOK, response.Code, response.Body.String())
				var receipt api.MediaReceipt
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &receipt))
				require.Equal(t, "succeeded", receipt.OperationState)
				require.NotEmpty(t, receipt.ContentVersionID)
			})
		})
	}
}

func TestMediaMultipartRejectsIncompleteEnvelopeBeforeRetention(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		extraPart bool
		malformed bool
		oversized bool
	}{
		{name: "third part", extraPart: true},
		{name: "malformed final boundary", malformed: true},
		{name: "oversized metadata", oversized: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ts, catalog := newTestServer(t, configureMediaTestService(t))
			wav := mediatest.WAV()
			metadata := api.MediaSuppliedMetadata{OperationID: "00000000-0000-4000-8000-000000000391",
				Filename: "bounded.wav", MediaType: "audio/wav", SHA256: processingTestHash(string(wav)),
				ByteLength: int64(len(wav)), Occurrence: api.MediaOccurrenceBody{Ref: "bounded", Revision: "1"}}
			var body bytes.Buffer
			writer := multipart.NewWriter(&body)
			metadataPart, err := writer.CreateFormField("metadata")
			require.NoError(t, err)
			if test.oversized {
				_, err = metadataPart.Write(bytes.Repeat([]byte("x"), (64<<10)+1))
			} else {
				require.NoError(t, json.MarshalWrite(metadataPart, metadata))
			}
			require.NoError(t, err)
			filePart, err := writer.CreateFormFile("file", "bounded.wav")
			require.NoError(t, err)
			_, err = filePart.Write(wav)
			require.NoError(t, err)
			if test.extraPart {
				extra, createErr := writer.CreateFormField("extra")
				require.NoError(t, createErr)
				_, err = extra.Write([]byte("must not be drained or retained"))
				require.NoError(t, err)
			}
			require.NoError(t, writer.Close())
			raw := body.Bytes()
			if test.malformed {
				raw = raw[:len(raw)-10]
			}
			request, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
				ts.URL+"/api/v1/media/sources", bytes.NewReader(raw))
			require.NoError(t, err)
			request.Header.Set("Content-Type", writer.FormDataContentType())
			response, err := ts.Client().Do(request)
			require.NoError(t, err)
			responseBody, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())
			require.Equal(t, http.StatusUnprocessableEntity, response.StatusCode, string(responseBody))
			page, err := daemonconn.New(ts.URL, testAPIKey).MediaSources(t.Context(), "", 10)
			require.NoError(t, err)
			require.Empty(t, page.Items)
			staged, err := filepath.Glob(filepath.Join(catalog.BlobsDir, "tmp", ".docbank-media-*"))
			require.NoError(t, err)
			require.Empty(t, staged)
		})
	}
}

func TestMediaRetryClassifiesProcessingErrors(t *testing.T) {
	t.Parallel()
	// The processing service runs an hour behind the store. The grant route
	// checks a new expiry against the service clock, and the retry route
	// checks consent against the store clock, so an expiry between the two is
	// accepted when granted and already past when the retry is authorized.
	const serviceLag = time.Hour
	ts, catalog := newTestServer(t, configureMediaTestServiceWith(t, mediaTestOptions{
		Clock: func() time.Time { return time.Now().Add(-serviceLag) },
	}))
	c := daemonconn.New(ts.URL, testAPIKey)
	wav := mediatest.WAV()
	receipt, err := c.SubmitSuppliedMedia(t.Context(), api.MediaSuppliedMetadata{
		OperationID: "00000000-0000-4000-8000-000000000401", Filename: "call.wav",
		MediaType: "audio/wav", SHA256: processingTestHash(string(wav)), ByteLength: int64(len(wav)),
		Occurrence: api.MediaOccurrenceBody{Ref: "call", Revision: "1"},
	}, bytes.NewReader(wav))
	require.NoError(t, err)
	transcript := "synthetic transcript\n"
	metadata := api.MediaArtifactMetadata{
		OperationID: "00000000-0000-4000-8000-000000000402", OccurrenceID: receipt.OccurrenceID,
		Kind: "transcript", Filename: "call.txt", MediaType: "text/plain",
		SHA256: processingTestHash(transcript), ByteLength: int64(len(transcript)),
	}
	_, err = c.ImportMediaArtifact(t.Context(), receipt.SourceID, metadata, strings.NewReader(transcript))
	require.NoError(t, err)
	version, err := catalog.ContentVersionByID(t.Context(), receipt.ContentVersionID)
	require.NoError(t, err)
	selector := api.ProcessingSelector{NodeID: version.NodeID, ContentVersionID: version.ID,
		Profile: processing.SuppliedMediaProfileName}
	plan, err := c.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})

	require.NoError(t, err)
	for _, test := range []struct {
		name, profile, code string
		status              int
	}{
		{"unknown profile", "typo", "processing_profile_unavailable", http.StatusUnprocessableEntity},
		{"required", selector.Profile, "processing_consent_required", http.StatusPreconditionRequired},
		{"expired", selector.Profile, "processing_consent_expired", http.StatusPreconditionFailed},
		{"revoked", selector.Profile, "processing_consent_revoked", http.StatusPreconditionFailed},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.name == "expired" || test.name == "revoked" {
				grant := api.ProcessingConsentGrantRequest{Selector: selector, PlanFingerprint: plan.Fingerprint}
				if test.name == "expired" {
					grant.ExpiresAt = time.Now().Add(-serviceLag / 2).Format(time.RFC3339Nano)
				}
				_, err := c.API().GrantDocumentProcessingConsent(t.Context(), &apiclient.GrantDocumentProcessingConsentRequestOptions{Body: new(grant)})

				require.NoError(t, err)
				if test.name != "expired" {
					_, err := c.API().RevokeDocumentProcessingConsent(t.Context())

					require.NoError(t, err)
				}
			}
			response, body := do(t, ts, http.MethodPost,
				"/api/v1/media/sources/"+receipt.SourceID+"/retry", nil, api.MediaRetryBody{
					OperationID: "00000000-0000-4000-8000-000000000403",
					Processing:  &api.MediaProcessingBody{Profile: test.profile},
				})
			require.Equal(t, test.status, response.StatusCode, body)
			var problem api.Error
			require.NoError(t, json.Unmarshal([]byte(body), &problem))
			require.Equal(t, test.code, problem.Code)
		})
	}
}

func TestMediaReferenceRejectsUnsupportedProcessing(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, configureMediaTestService(t))
	response, body := do(t, ts, http.MethodPost, "/api/v1/media/sources", nil, api.MediaReferenceBody{
		OperationID: "00000000-0000-4000-8000-000000000404", ReferenceURL: "https://recordings.invalid/call",
		Occurrence: api.MediaOccurrenceBody{Ref: "call", Revision: "1"},
		Processing: &api.MediaProcessingBody{Profile: processing.SuppliedMediaProfileName},
	})
	require.Equal(t, http.StatusUnprocessableEntity, response.StatusCode, body)
	var problem api.Error
	require.NoError(t, json.Unmarshal([]byte(body), &problem))
	require.Equal(t, "media_processing_unsupported", problem.Code)
}

func TestMediaHTTPMP3OrdinaryProcessingFreezesRevokedInput(t *testing.T) {
	t.Parallel()
	ts, catalog := newTestServer(t, configureMediaTestService(t))
	c := daemonconn.New(ts.URL, testAPIKey)
	mp3 := mediatest.MP3()
	receipt, err := c.SubmitSuppliedMedia(t.Context(), api.MediaSuppliedMetadata{
		OperationID: "00000000-0000-4000-8000-000000000351", Filename: "call.mp3",
		MediaType: "audio/mpeg", SHA256: processingTestHash(string(mp3)), ByteLength: int64(len(mp3)),
		Occurrence: api.MediaOccurrenceBody{Ref: "mp3-a", Revision: "1", Filename: "call.mp3"},
	}, bytes.NewReader(mp3))
	require.NoError(t, err)
	_, err = c.DeclareMediaOccurrence(t.Context(), api.MediaOccurrenceMutationBody{
		OperationID: "00000000-0000-4000-8000-000000000352", SourceID: receipt.SourceID,
		Occurrence: api.MediaOccurrenceBody{Ref: "mp3-b", Revision: "1", Filename: "call.mp3"},
	})
	require.NoError(t, err)
	transcript := []byte("authenticated ordinary mp3 transcript\n")
	artifact, err := c.ImportMediaArtifact(t.Context(), receipt.SourceID, api.MediaArtifactMetadata{
		OperationID: "00000000-0000-4000-8000-000000000353", OccurrenceID: receipt.OccurrenceID,
		Kind: "transcript", Origin: "supplied", Filename: "call.txt", MediaType: "text/plain",
		SHA256: processingTestHash(string(transcript)), ByteLength: int64(len(transcript)),
	}, bytes.NewReader(transcript))
	require.NoError(t, err)
	require.NotEmpty(t, artifact.SuppliedInputID)
	version, err := catalog.ContentVersionByID(t.Context(), receipt.ContentVersionID)
	require.NoError(t, err)
	selector := api.ProcessingSelector{NodeID: version.NodeID, ContentVersionID: version.ID,
		Profile: processing.SuppliedMediaProfileName}
	plan, err := c.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})

	require.NoError(t, err)
	job, err := c.StartProcessing(t.Context(), api.StartProcessingRequest{
		Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true,
	}, plan.ProfileFingerprint)
	require.NoError(t, err)
	rendered, err := c.Rendition(t.Context(), job.AttachmentID, 1<<20)
	require.NoError(t, err)
	var body bytes.Buffer
	_, err = rendered.CopyVerified(&body)
	require.NoError(t, err)
	require.NoError(t, rendered.Close())
	require.Contains(t, body.String(), "authenticated ordinary mp3 transcript")
	_, err = c.RevokeMediaOccurrence(t.Context(), receipt.OccurrenceID,
		api.MediaOccurrenceRevokeBody{OperationID: "00000000-0000-4000-8000-000000000354", Revision: "1"})
	require.NoError(t, err)
	_, err = c.Rendition(t.Context(), job.AttachmentID, 1<<20)
	require.ErrorIs(t, err, store.ErrNotFound)
}

func TestMediaRouteRejectsCursorOwnedByAnotherPrincipal(t *testing.T) {
	t.Parallel()
	ts, catalog := newTestServer(t, configureMediaTestService(t))
	c := daemonconn.New(ts.URL, testAPIKey)
	for index, operationID := range []string{
		"00000000-0000-4000-8000-000000000361",
		"00000000-0000-4000-8000-000000000362",
	} {
		_, err := c.SubmitRemoteRecording(t.Context(), api.MediaReferenceBody{
			OperationID:  operationID,
			ReferenceURL: fmt.Sprintf("https://recordings.invalid/cursor-%d", index),
			Occurrence:   api.MediaOccurrenceBody{Ref: fmt.Sprintf("cursor-%d", index), Revision: "1"},
		})
		require.NoError(t, err)
	}
	page, err := c.MediaSources(t.Context(), "", 1)
	require.NoError(t, err)
	require.NotEmpty(t, page.NextCursor)

	otherHTTP := newOtherPrincipalMediaServer(t, catalog)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
		otherHTTP.URL+"/api/v1/media/sources?limit=1&cursor="+url.QueryEscape(page.NextCursor), nil)
	require.NoError(t, err)
	response, err := otherHTTP.Client().Do(request)
	require.NoError(t, err)
	defer func() { require.NoError(t, response.Body.Close()) }()
	require.Equal(t, http.StatusUnprocessableEntity, response.StatusCode)
}

func TestMediaOperationReceiptRecoversLostRemoteSubmission(t *testing.T) {
	t.Parallel()
	ts, catalog := newTestServer(t, configureMediaTestService(t))
	c := daemonconn.New(ts.URL, testAPIKey)
	operationID := "00000000-0000-4000-8000-000000000371"
	path := "/api/v1/media/operations/" + operationID

	missing, missingBody := get(t, ts, path, nil)
	require.Equal(t, http.StatusNotFound, missing.StatusCode, missingBody)
	require.Contains(t, missingBody, `"code":"not_found"`)
	require.Equal(t, "no-store", missing.Header.Get("Cache-Control"))

	submitted, err := c.SubmitRemoteRecording(t.Context(), api.MediaReferenceBody{
		OperationID:  operationID,
		ReferenceURL: "https://recordings.invalid/private?token=SYNTHETIC-SECRET",
		Occurrence:   api.MediaOccurrenceBody{Ref: "lost-reply", Revision: "1"},
	})
	require.NoError(t, err)
	recovered, err := c.MediaOperationReceipt(t.Context(), uuid.MustParse(operationID))
	require.NoError(t, err)
	require.Equal(t, submitted, recovered)
	found, foundBody := get(t, ts, path, nil)
	require.Equal(t, http.StatusOK, found.StatusCode, foundBody)
	require.Equal(t, "no-store", found.Header.Get("Cache-Control"))
	require.NotContains(t, foundBody, "SYNTHETIC-SECRET")
	var fields map[string]any
	require.NoError(t, json.Unmarshal([]byte(foundBody), &fields))
	delete(fields, "$schema")
	projected, err := json.Marshal(fields)
	require.NoError(t, err)
	var strict api.MediaReceipt
	require.NoError(t, json.Unmarshal(projected, &strict, json.RejectUnknownMembers(true)))

	otherHTTP := newOtherPrincipalMediaServer(t, catalog)
	hidden, hiddenBody := get(t, otherHTTP, path, nil)
	require.Equal(t, http.StatusNotFound, hidden.StatusCode, hiddenBody)
	// $schema carries each test server's own address; the rest must match byte for byte.
	require.Equal(t, strings.ReplaceAll(missingBody, ts.URL, ""), strings.ReplaceAll(hiddenBody, otherHTTP.URL, ""))

	malformed, malformedBody := get(t, ts, "/api/v1/media/operations/not-a-uuid", nil)
	require.Equal(t, http.StatusUnprocessableEntity, malformed.StatusCode, malformedBody)
	require.Equal(t, "no-store", malformed.Header.Get("Cache-Control"))
	unauthorized, unauthorizedBody := get(t, ts, path, map[string]string{"X-Api-Key": ""})
	require.Equal(t, http.StatusUnauthorized, unauthorized.StatusCode, unauthorizedBody)
	browser, browserBody := get(t, ts, path,
		map[string]string{"X-Api-Key": "", api.WebSessionHeader: issueWebSession(t, ts)})
	require.Equal(t, http.StatusForbidden, browser.StatusCode, browserBody)
	require.Contains(t, browserBody, `"code":"web_session_read_only"`)
}

// newOtherPrincipalMediaServer serves the same vault under a second media principal.
func newOtherPrincipalMediaServer(t *testing.T, catalog *testStore) *httptest.Server {
	t.Helper()
	gate := api.NewOperationGate()
	name, profile, err := processing.NewSuppliedMediaProfile(catalog.Store, catalog.Blobs, "daemon:other")
	require.NoError(t, err)
	var tokenKey [32]byte
	tokenKey[0] = 7
	service, err := processing.NewService(t.Context(), processing.ServiceConfig{
		Catalog: catalog.Store, Blobs: catalog.Blobs, Gate: gate,
		SpoolDirectory: filepath.Join(filepath.Dir(catalog.DBPath), "blobs", "tmp"),
		Principal:      "daemon:other",
		Profiles:       map[string]processing.ProfileConfig{name: profile}, MediaTokenKey: tokenKey,
	})
	require.NoError(t, err)
	cfg := config.Default()
	cfg.Server.APIKey = testAPIKey
	otherServer := api.NewServer(api.Deps{Store: catalog.Store, Blobs: catalog.Blobs,
		VaultRoot: filepath.Dir(catalog.DBPath), Cfg: cfg, Gate: gate, Processing: service,
		WebURL: testWebURL})
	t.Cleanup(otherServer.Close)
	otherHTTP := httptest.NewServer(otherServer.Handler())
	t.Cleanup(otherHTTP.Close)
	otherHTTP.Client().Transport = &apiKeyTransport{key: testAPIKey, next: otherHTTP.Client().Transport}
	return otherHTTP
}

func configureMediaTestService(tb testing.TB) func(*api.Deps) {
	tb.Helper()
	return configureMediaTestServiceWith(tb, mediaTestOptions{})
}

// mediaTestOptions adjusts the media test service. The zero value has no
// rendition worker, so a test that queues processing must ask for one.
type mediaTestOptions struct {
	LexicalLimit int
	// Worker receives the rendition worker that the test drives.
	Worker *renditionTestWorker
	// Clock replaces the processing service clock.
	Clock func() time.Time
}

func configureMediaTestServiceWith(tb testing.TB, options mediaTestOptions) func(*api.Deps) {
	tb.Helper()
	return func(deps *api.Deps) {
		gate := api.NewOperationGate()
		deps.Gate = gate
		name, profile, err := processing.NewSuppliedMediaProfile(deps.Store, deps.Blobs, "daemon:operator")
		require.NoError(tb, err)
		if options.LexicalLimit != 0 {
			profile.Profile.Retrieval.LexicalLimit = options.LexicalLimit
		}
		var key [32]byte
		key[0] = 7
		service, err := processing.NewService(tb.Context(), processing.ServiceConfig{Catalog: deps.Store,
			Blobs: deps.Blobs, Gate: gate, SpoolDirectory: filepath.Join(deps.VaultRoot, "blobs", "tmp"),
			Principal: "daemon:operator",
			Profiles:  map[string]processing.ProfileConfig{name: profile}, MediaTokenKey: key,
			MediaOrigins: map[string]processing.MediaOriginPolicy{"synthetic": {
				OriginID: "synthetic", Provider: "synthetic", ResolverFingerprint: processingTestHash("resolver"),
				IdentityFingerprint: processingTestHash("identity"), DisclosureFingerprint: processingTestHash("disclosure"),
				InputClasses: []string{"recording_reference"}, RetainedClasses: []string{"recording_bytes"},
				ReferencePrefixes: []string{"https://recordings.invalid/"}, AcquisitionAvailable: true,
			}},
			Clock: options.Clock,
		})
		require.NoError(tb, err)
		deps.Processing = service
		if options.Worker != nil {
			options.Worker.bind(tb, deps, service, gate, "media-route-worker")
		}
	}
}

func requireRecordingText(t *testing.T, ts *httptest.Server, catalog *testStore, versionID, attachmentID string) {
	t.Helper()
	version, err := catalog.ContentVersionByID(t.Context(), versionID)
	require.NoError(t, err)
	recording, err := catalog.NodeByID(t.Context(), version.NodeID)
	require.NoError(t, err)
	textResponse, textBody := do(t, ts, http.MethodPost, "/api/v1/renditions/text", nil, map[string]any{
		"node_id": version.NodeID, "revision": recording.Revision, "version_id": version.ID,
		"blob_hash": version.BlobHash, "size": version.Size,
	})
	require.Equal(t, http.StatusOK, textResponse.StatusCode, textBody)
	var text struct {
		State        string `json:"state"`
		AttachmentID string `json:"attachment_id"`
	}
	require.NoError(t, json.Unmarshal([]byte(textBody), &text))
	require.Equal(t, "ready", text.State)
	require.Equal(t, attachmentID, text.AttachmentID)
}

type recordingText struct{ kind, filename, mime, profile, body string }

func submitTestRecording(t *testing.T, c *daemonconn.Connection, filename, ref string) api.MediaReceipt {
	t.Helper()
	wav := mediatest.WAV()
	receipt, err := c.SubmitSuppliedMedia(t.Context(), api.MediaSuppliedMetadata{
		OperationID: uuid.New().String(), Filename: filename, MediaType: "audio/wav",
		SHA256: processingTestHash(string(wav)), ByteLength: int64(len(wav)),
		Occurrence: api.MediaOccurrenceBody{Ref: ref, Revision: "1", Filename: filename},
	}, bytes.NewReader(wav))
	require.NoError(t, err)
	return receipt
}

// processRecordingText imports supplied text for a recording and processes it with consent.
func processRecordingText(t *testing.T, c *daemonconn.Connection, worker *renditionTestWorker,
	receipt api.MediaReceipt, version store.ContentVersion, item recordingText,
) api.MediaReceipt {
	t.Helper()
	artifact, err := c.ImportMediaArtifact(t.Context(), receipt.SourceID, api.MediaArtifactMetadata{
		OperationID: uuid.New().String(), OccurrenceID: receipt.OccurrenceID, Provider: "loom",
		Kind: item.kind, Filename: item.filename, MediaType: item.mime,
		SHA256: processingTestHash(item.body), ByteLength: int64(len(item.body)),
	}, strings.NewReader(item.body))
	require.NoError(t, err)
	selector := api.ProcessingSelector{NodeID: version.NodeID, ContentVersionID: version.ID, Profile: item.profile}
	plan, err := c.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
	require.NoError(t, err)
	_, err = c.API().GrantDocumentProcessingConsent(t.Context(), &apiclient.GrantDocumentProcessingConsentRequestOptions{Body: &api.ProcessingConsentGrantRequest{Selector: selector, PlanFingerprint: plan.Fingerprint}})
	require.NoError(t, err)
	queued, err := c.RetryMedia(t.Context(), receipt.SourceID, api.MediaRetryBody{
		OperationID: uuid.New().String(),
		Processing:  &api.MediaProcessingBody{Profile: item.profile, SuppliedInputID: artifact.SuppliedInputID},
	})
	require.NoError(t, err)
	worker.runQueued(t)
	return queued
}

func TestRenditionTextUsesNewestSuppliedRecordingText(t *testing.T) {
	t.Parallel()
	caption := recordingText{"caption", "call.srt", "application/x-subrip", processing.SuppliedCaptionProfileName, "1\n00:00:00,001 --> 00:00:00,004\nfirst cue\n"}
	transcript := recordingText{"transcript", "call.txt", "text/plain", processing.SuppliedMediaProfileName, "call transcript\n"}
	for _, order := range [][]recordingText{{caption, transcript}, {transcript, caption}} {
		t.Run(order[1].kind+" last", func(t *testing.T) {
			t.Parallel()
			var worker renditionTestWorker
			ts, catalog := newTestServer(t, func(d *api.Deps) {
				configureLoomManualTestService(t, &worker)(d)
				renditionTextConfig(d)
				if order[1].kind == "caption" {
					d.Cfg.ProcessingProfiles["other"] = d.Cfg.ProcessingProfiles["archive"]
				}
			})
			c := daemonconn.New(ts.URL, testAPIKey)
			receipt := submitTestRecording(t, c, "call.wav", "call")
			version, err := catalog.ContentVersionByID(t.Context(), receipt.ContentVersionID)
			require.NoError(t, err)
			for _, item := range order {
				queued := processRecordingText(t, c, &worker, receipt, version, item)
				waiter, err := catalog.RenditionJobWaiterByID(t.Context(), queued.JobID)
				require.NoError(t, err)
				requireRecordingText(t, ts, catalog, version.ID, waiter.AttachmentID)
			}
		})
	}
}

func TestRenditionTextSavedRecordingResultReadsOnlySuppliedText(t *testing.T) {
	t.Parallel()
	var worker renditionTestWorker
	var cfg config.Config
	ts, catalog := newTestServer(t, func(d *api.Deps) {
		configureLoomManualTestService(t, &worker)(d)
		renditionTextConfig(d)
		cfg = d.Cfg
	})
	c := daemonconn.New(ts.URL, testAPIKey)
	receipt := submitTestRecording(t, c, "call.wav", "call")
	version, err := catalog.ContentVersionByID(t.Context(), receipt.ContentVersionID)
	require.NoError(t, err)
	recording, err := catalog.NodeByID(t.Context(), version.NodeID)
	require.NoError(t, err)
	body := map[string]any{"node_id": recording.ID, "revision": recording.Revision,
		"version_id": version.ID, "blob_hash": version.BlobHash, "size": version.Size}
	resolve := func() (int, string, string) {
		response, encoded := do(t, ts, http.MethodPost, "/api/v1/renditions/text", nil, body)
		var text struct {
			State        string `json:"state"`
			AttachmentID string `json:"attachment_id"`
			Profile      struct {
				Fingerprint string `json:"fingerprint"`
			} `json:"profile"`
		}
		require.NoError(t, json.Unmarshal([]byte(encoded), &text))
		if body["observed"] == nil && text.State == "unprocessed" {
			body["observed"] = map[string]any{"configuration": "configured",
				"profile_fingerprint": text.Profile.Fingerprint, "coverage_state": "unprocessed"}
		}
		return response.StatusCode, text.State, text.AttachmentID
	}
	_, state, _ := resolve()
	require.Equal(t, "unprocessed", state)

	later := publishRenditionTextFixture(t, catalog, cfg, recording)
	_, state, attachment := resolve()
	require.Equal(t, "unprocessed", state, "a saved result must not show a later default transcript")
	require.Empty(t, attachment)

	queued := processRecordingText(t, c, &worker, receipt, version, recordingText{
		"transcript", "call.txt", "text/plain", processing.SuppliedMediaProfileName, "call transcript\n"})
	waiter, err := catalog.RenditionJobWaiterByID(t.Context(), queued.JobID)
	require.NoError(t, err)
	_, state, attachment = resolve()
	require.Equal(t, "ready", state)
	require.Equal(t, waiter.AttachmentID, attachment)
	require.NotEqual(t, later.attachment, attachment)

	observed, ok := body["observed"].(map[string]any)
	require.True(t, ok)
	observed["profile_fingerprint"] = testHash("replaced profile")
	status, _, _ := resolve()
	require.Equal(t, http.StatusConflict, status, "a changed default profile is still reported")
}

func TestRenditionTextSavedRecordingResultKeepsItsGeneration(t *testing.T) {
	t.Parallel()
	var worker renditionTestWorker
	ts, catalog := newTestServer(t, func(d *api.Deps) {
		configureLoomManualTestService(t, &worker)(d)
		renditionTextConfig(d)
	})
	c := daemonconn.New(ts.URL, testAPIKey)
	receipt := submitTestRecording(t, c, "call.wav", "call")
	version, err := catalog.ContentVersionByID(t.Context(), receipt.ContentVersionID)
	require.NoError(t, err)
	processRecordingText(t, c, &worker, receipt, version, recordingText{
		"transcript", "call.txt", "text/plain", processing.SuppliedMediaProfileName, "saved transcript\n"})

	response, encoded := do(t, ts, http.MethodPost, "/api/v1/workspace/queries", nil, map[string]any{
		"query":     map[string]any{"v": 1, "mode": "lexical", "syntax": "advanced", "text": "transcript"},
		"page_size": 100,
	})
	require.Equal(t, http.StatusOK, response.StatusCode, encoded)
	var page api.WorkspaceQueryResponse
	require.NoError(t, json.Unmarshal([]byte(encoded), &page))
	require.NotEmpty(t, page.Generation.GenerationID)
	require.Len(t, page.Rows, 1)
	row := page.Rows[0]
	body := map[string]any{"node_id": row.NodeID, "revision": row.Revision,
		"version_id": row.ContentVersionID, "blob_hash": row.BlobHash, "size": row.Size,
		"observed": map[string]any{
			"configuration": page.Coverage.Configuration, "profile_fingerprint": page.Coverage.ProfileFingerprint,
			"generation_id": page.Generation.GenerationID, "coverage_state": row.CoverageState,
		}}

	response, encoded = do(t, ts, http.MethodPost, "/api/v1/renditions/text", nil, body)
	require.Equal(t, http.StatusOK, response.StatusCode, encoded)
	var text struct {
		State        string `json:"state"`
		GenerationID string `json:"generation_id"`
	}
	require.NoError(t, json.Unmarshal([]byte(encoded), &text))
	require.Equal(t, "ready", text.State)
	require.Equal(t, page.Generation.GenerationID, text.GenerationID)

	processRecordingText(t, c, &worker, receipt, version, recordingText{
		"caption", "call.srt", "application/x-subrip", processing.SuppliedCaptionProfileName,
		"1\n00:00:00,001 --> 00:00:00,004\nlater cue\n"})
	response, encoded = do(t, ts, http.MethodPost, "/api/v1/renditions/text", nil, body)
	require.Equal(t, http.StatusConflict, response.StatusCode, "captions published after the search: %s", encoded)
}
