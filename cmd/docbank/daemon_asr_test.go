package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document/docling"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/daemonservertest"
	"go.kenn.io/docbank/internal/modelruntime"
	"go.kenn.io/docbank/internal/modelruntimetest"
)

// An MP4 is not supplied media, which accepts audio only. It is imported as an
// ordinary file and transcribed through the v3 profile's plan and consent.
func TestDaemonDoclingASRMP4Import(t *testing.T) {
	provider := daemonservertest.NewDoclingServer(t)
	provider.AllowVideo = true
	_, daemon, _ := daemonservertest.StartDoclingASR(t, provider, daemonservertest.DoclingProviderKey, false)

	content := mediatest.H264AACMP4()
	source := filepath.Join(t.TempDir(), "recording.mp4")
	require.NoError(t, os.WriteFile(source, content, 0o600))
	_, err := runCLI(t, "add", source, "--dest", "/video")
	require.NoError(t, err)
	node, err := daemon.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/video/recording.mp4"}})
	require.NoError(t, err)
	selector := api.ProcessingSelector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: "asr"}
	plan, err := daemon.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
	require.NoError(t, err)
	require.Len(t, plan.Flow, 1)
	assert.Equal(t, provider.URL(), plan.Flow[0].RuntimeDisclosure.Endpoint)
	assert.Equal(t, docling.ASRVideoAdapterContract, plan.Flow[0].RuntimeDisclosure.ImmediateProcessor)

	job, err := daemon.StartProcessing(t.Context(), api.StartProcessingRequest{
		Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true,
	}, plan.ProfileFingerprint)
	require.NoError(t, err)
	status := daemonservertest.SettledProcessingStatus(t, daemon, job.ID)
	require.Equal(t, "completed", status.State, "%+v", status)
	require.Equal(t, int64(1), provider.Submissions.Load())
	require.Equal(t, content, provider.SubmissionSource())
	assert.Zero(t, provider.AuthFailures.Load())

	stream, err := daemon.RenditionForSelector(t.Context(), selector, 1<<20)
	require.NoError(t, err)
	var rendition bytes.Buffer
	_, err = stream.CopyVerified(&rendition)
	require.NoError(t, err)
	require.NoError(t, stream.Close())
	require.Contains(t, rendition.String(), "Telescope delivery arrives Friday at 3")
	require.Contains(t, rendition.String(), "media_type: \"video/mp4\"")
	require.Contains(t, rendition.String(), "format: \"mp4\"")

	search, err := daemon.SearchDocuments(t.Context(), api.DocumentSearchRequest{
		Query: "Telescope delivery", Mode: "lexical", Profile: "asr", Limit: 10,
		Fence: api.DocumentSourceFence{VaultUID: plan.VaultUID, ContentVersionIDs: []string{node.CurrentVersionID}},
	})
	require.NoError(t, err)
	require.Len(t, search.Results, 1)
	require.NotEmpty(t, search.Results[0].Evidence)
	require.NotNil(t, search.Results[0].Evidence[0].TimeSpan)
}

func TestDaemonDoclingASRQuickTimeWatch(t *testing.T) {
	provider := daemonservertest.NewDoclingServer(t)
	provider.AllowVideo = true
	cfg, _ := modelruntimetest.DoclingASRProcessingConfig(t, provider.URL())
	profile := cfg.RenditionProfiles["asr"]
	profile.AdapterContract = config.DoclingASRQuickTimeAdapterContract
	profile.DiscloseFilename = false
	resolved, err := modelruntime.ConfiguredDoclingASRProfile(profile)
	require.NoError(t, err)
	profile.DescriptorFingerprint = resolved.Descriptor.Fingerprint
	profile.DisclosureFingerprint = docling.ASRQuickTimeDisclosureFingerprint(resolved.Descriptor, profile.Runtime.Endpoint, profile.DeploymentFingerprint)
	cfg.RenditionProfiles["asr"] = profile

	inbox, root := t.TempDir(), t.TempDir()
	cfg.Watches = []config.WatchConfig{{Name: "movies", Source: inbox, Destination: "/movies",
		Profile: "asr", CaptureOnChange: true, SettleTime: config.Duration(time.Second), ScanInterval: config.Duration(time.Hour)}}
	cfg.Server.APIKey = daemonservertest.DoclingAPIKey
	require.NoError(t, cfg.Validate())
	require.NoError(t, modelruntimetest.WriteDaemonASRConfig(root, cfg))
	t.Setenv("DOCBANK_TEST_DOCLING_KEY", daemonservertest.DoclingProviderKey)
	t.Setenv("DOCBANK_HOME", root)
	daemonservertest.Start(t)
	runtime := daemonservertest.WaitFor(t, root)
	daemon := daemonconn.New("http://"+runtime.Address, cfg.Server.APIKey)
	t.Cleanup(func() { require.NoError(t, daemon.Close()) })

	content := mediatest.H264AACMOV()
	source := filepath.Join(t.TempDir(), "consent.mov")
	require.NoError(t, os.WriteFile(source, content, 0o600))
	_, err = runCLI(t, "add", source, "--dest", "/consent")
	require.NoError(t, err)
	node, err := daemon.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/consent/consent.mov"}})
	require.NoError(t, err)
	selector := api.ProcessingSelector{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Profile: "asr"}
	plan, err := daemon.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
	require.NoError(t, err)
	require.Empty(t, plan.RenditionIneligibleReason)
	require.Len(t, plan.Flow, 1)
	require.Equal(t, docling.ASRQuickTimeAdapterContract, plan.Flow[0].RuntimeDisclosure.ImmediateProcessor)
	_, err = daemon.API().GrantDocumentProcessingConsent(t.Context(), &apiclient.GrantDocumentProcessingConsentRequestOptions{Body: &api.ProcessingConsentGrantRequest{Selector: selector, PlanFingerprint: plan.Fingerprint}})
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(filepath.Join(inbox, "watched.mov"), content, 0o600))
	daemonservertest.Settle(t)
	watched, err := daemon.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/movies/watched.mov"}})
	require.NoError(t, err)
	require.Equal(t, int64(1), provider.Submissions.Load())
	require.Equal(t, content, provider.SubmissionSource())
	search, err := daemon.SearchDocuments(t.Context(), api.DocumentSearchRequest{
		Query: "Telescope delivery", Mode: "lexical", Profile: "asr", Limit: 10,
		Fence: api.DocumentSourceFence{VaultUID: plan.VaultUID, ContentVersionIDs: []string{watched.CurrentVersionID}},
	})
	require.NoError(t, err)
	require.Len(t, search.Results, 1)
	require.Equal(t, watched.CurrentVersionID, search.Results[0].ContentVersionID)
	require.NotEmpty(t, search.Results[0].Evidence)
	require.NotNil(t, search.Results[0].Evidence[0].TimeSpan)
}

func TestDaemonDoclingASRAdjacentProfiles(t *testing.T) {
	provider := daemonservertest.NewDoclingServer(t)
	_, daemon, _ := daemonservertest.StartDoclingASR(t, provider, "", true)
	profiles, err := daemon.API().ListDocumentProcessingProfiles(t.Context(), &apiclient.ListDocumentProcessingProfilesRequestOptions{})
	require.NoError(t, err)
	var names []string
	for _, profile := range *profiles {
		names = append(names, profile.Name)
	}
	assert.Contains(t, names, "asr")
	assert.Contains(t, names, "private-text")
	assert.Contains(t, names, "supplied-transcript")
	assert.Contains(t, names, "supplied-captions")

	content := mediatest.WAV()
	digest := sha256.Sum256(content)
	sha := hex.EncodeToString(digest[:])
	receipt, err := daemon.SubmitSuppliedMedia(t.Context(), api.MediaSuppliedMetadata{
		OperationID: "00000000-0000-4000-8000-000000000651", Filename: "adjacent.wav",
		MediaType: "audio/wav", SHA256: sha, ByteLength: int64(len(content)),
		Occurrence: api.MediaOccurrenceBody{Ref: "adjacent", Revision: "1", Filename: "adjacent.wav"},
	}, bytes.NewReader(content))
	require.NoError(t, err)
	transcript := []byte("supplied transcript remains exact\n")
	transcriptDigest := sha256.Sum256(transcript)
	transcriptSHA := hex.EncodeToString(transcriptDigest[:])
	artifact, err := daemon.ImportMediaArtifact(t.Context(), receipt.SourceID, api.MediaArtifactMetadata{
		OperationID: "00000000-0000-4000-8000-000000000652", OccurrenceID: receipt.OccurrenceID,
		Kind: "transcript", Origin: "supplied", Filename: "transcript.txt", MediaType: "text/plain",
		SHA256: transcriptSHA, ByteLength: int64(len(transcript)),
	}, bytes.NewReader(transcript))
	require.NoError(t, err)
	node, err := daemon.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/media/" + sha[:2] + "/" + sha + ".wav"}})
	require.NoError(t, err)
	selector := api.ProcessingSelector{NodeID: node.ID, ContentVersionID: receipt.ContentVersionID, Profile: "supplied-transcript"}
	plan, err := daemon.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
	require.NoError(t, err)
	_, err = daemon.API().GrantDocumentProcessingConsent(t.Context(), &apiclient.GrantDocumentProcessingConsentRequestOptions{Body: &api.ProcessingConsentGrantRequest{
		Selector: selector, PlanFingerprint: plan.Fingerprint,
	}})
	require.NoError(t, err)
	queued, err := daemon.RetryMedia(t.Context(), receipt.SourceID, api.MediaRetryBody{
		OperationID: "00000000-0000-4000-8000-000000000653",
		Processing:  &api.MediaProcessingBody{Profile: "supplied-transcript", SuppliedInputID: artifact.SuppliedInputID},
	})
	require.NoError(t, err)
	status := daemonservertest.SettledMediaStatus(t, daemon, receipt.SourceID)
	require.Equal(t, queued.OperationID, status.OperationID)
	require.Equal(t, "succeeded", status.OperationState)
	require.Equal(t, "transcribed", status.CoverageState)
	assert.Zero(t, provider.Requests.Load(), "supplied transcript selection must not call Docling")
	transcriptOutput, err := runCLI(t, "media", "transcript", receipt.SourceID,
		"--source-version-id", receipt.SourceVersionID, "--content-version-id", receipt.ContentVersionID)
	require.NoError(t, err)
	assert.Contains(t, transcriptOutput, `"evidence_state":"ready"`)
	assert.Contains(t, transcriptOutput, `"coverage_state":"transcribed"`)
	assert.Contains(t, transcriptOutput, `"operation_state":"succeeded"`)
	assert.Contains(t, transcriptOutput, `"origin":"supplied"`)
	assert.Contains(t, transcriptOutput, "supplied transcript remains exact")

	stream, err := daemon.RenditionForSelector(t.Context(), selector, 1<<20)
	require.NoError(t, err)
	var rendition bytes.Buffer
	_, err = stream.CopyVerified(&rendition)
	require.NoError(t, err)
	require.NoError(t, stream.Close())
	assert.Contains(t, rendition.String(), "supplied transcript remains exact")

	plainSource := writeSourceFile(t, "ordinary.txt", "plaintext remains available without the ASR secret\n")
	_, err = runCLI(t, "add", plainSource, "--dest", "/plain")
	require.NoError(t, err)
	plainNode, err := daemon.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/plain/ordinary.txt"}})
	require.NoError(t, err)
	plainSelector := api.ProcessingSelector{NodeID: plainNode.ID,
		ContentVersionID: plainNode.CurrentVersionID, Profile: "private-text"}
	plainPlan, err := daemon.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: plainSelector}})
	require.NoError(t, err)
	plainJob, err := daemon.StartProcessing(t.Context(), api.StartProcessingRequest{
		Selector: plainSelector, PlanFingerprint: plainPlan.Fingerprint, Consent: true,
	}, plainPlan.ProfileFingerprint)
	require.NoError(t, err)
	plainStatus := daemonservertest.SettledProcessingStatus(t, daemon, plainJob.ID)
	require.Equal(t, "completed", plainStatus.State)
	plainRendition, err := daemon.RenditionForSelector(t.Context(), plainSelector, 1<<20)
	require.NoError(t, err)
	var plainBody bytes.Buffer
	_, err = plainRendition.CopyVerified(&plainBody)
	require.NoError(t, err)
	require.NoError(t, plainRendition.Close())
	assert.Contains(t, plainBody.String(), "plaintext remains available")
	assert.Zero(t, provider.Requests.Load(), "missing ASR credentials must not affect plaintext processing")
}
