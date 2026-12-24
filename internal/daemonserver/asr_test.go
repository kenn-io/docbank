package daemonserver_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/docling"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/daemonservertest"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/modelruntime"
	"go.kenn.io/docbank/internal/modelruntimetest"
	"go.kenn.io/docbank/internal/store"
)

func TestDaemonDoclingASRMedia(t *testing.T) {
	for _, test := range []struct {
		name, filename, mediaType, extension string
		content                              []byte
	}{
		{name: "WAV", filename: "recording.wav", mediaType: "audio/wav", extension: ".wav", content: mediatest.WAV()},
		{name: "MP3", filename: "recording.mp3", mediaType: "audio/mpeg", extension: ".mp3", content: mediatest.MP3()},
		{name: "M4A AAC", filename: "recording.m4a", mediaType: "audio/mp4", extension: ".m4a", content: mediatest.AACM4A()},
	} {
		t.Run(test.name, func(t *testing.T) {
			provider := daemonservertest.NewDoclingServer(t)
			provider.AllowM4A = test.mediaType == "audio/mp4"
			provider.ResultGate = make(chan struct{})
			_, daemon, _ := daemonservertest.StartDoclingASR(t, provider, "synthetic-provider-secret", false)

			digest := sha256.Sum256(test.content)
			sha := hex.EncodeToString(digest[:])
			receipt, err := daemon.SubmitSuppliedMedia(t.Context(), api.MediaSuppliedMetadata{
				OperationID: "00000000-0000-4000-8000-000000000601", Filename: test.filename,
				MediaType: test.mediaType, SHA256: sha, ByteLength: int64(len(test.content)),
				Occurrence: api.MediaOccurrenceBody{Ref: "call-" + test.name, Revision: "1", Filename: test.filename},
			}, bytes.NewReader(test.content))
			require.NoError(t, err)
			require.NotEmpty(t, receipt.SourceID)
			require.NotEmpty(t, receipt.ContentVersionID)

			node, err := daemon.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/media/" + sha[:2] + "/" + sha + test.extension}})
			require.NoError(t, err)
			selector := api.ProcessingSelector{NodeID: node.ID, ContentVersionID: receipt.ContentVersionID, Profile: "asr"}
			plan, err := daemon.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
			require.NoError(t, err)
			require.Len(t, plan.Flow, 1)
			assert.Equal(t, provider.URL(), plan.Flow[0].RuntimeDisclosure.Endpoint)
			wantAdapter := docling.ASRAdapterContract
			if provider.AllowM4A {
				wantAdapter = docling.ASRM4AAdapterContract
			}
			assert.Equal(t, wantAdapter, plan.Flow[0].RuntimeDisclosure.ImmediateProcessor)
			assert.Equal(t, "docling.serve-v1", plan.Flow[0].RuntimeDisclosure.UltimateProcessor)
			_, err = daemon.API().GrantDocumentProcessingConsent(t.Context(), &apiclient.GrantDocumentProcessingConsentRequestOptions{Body: &api.ProcessingConsentGrantRequest{
				Selector: selector, PlanFingerprint: plan.Fingerprint,
			}})
			require.NoError(t, err)

			queued, err := daemon.RetryMedia(t.Context(), receipt.SourceID, api.MediaRetryBody{
				OperationID: "00000000-0000-4000-8000-000000000602",
				Processing:  &api.MediaProcessingBody{Profile: "asr"},
			})
			require.NoError(t, err)
			require.Equal(t, "queued", queued.OperationState)
			// The worker picks up the queued work now instead of at its interval.
			daemonservertest.Wake(t)
			select {
			case <-provider.ResultStarted:
			case <-time.After(10 * time.Second):
				t.Fatal("Docling result request did not start")
			}
			pending, err := daemon.MediaStatus(t.Context(), receipt.SourceID)
			require.NoError(t, err)
			assert.NotEqual(t, "succeeded", pending.OperationState)
			close(provider.ResultGate)

			completed := daemonservertest.SettledMediaStatus(t, daemon, receipt.SourceID)
			require.Equal(t, "succeeded", completed.OperationState, "%+v", completed)
			require.Equal(t, "transcribed", completed.CoverageState)
			require.Equal(t, receipt.ContentVersionID, completed.ContentVersionID)
			if provider.AllowM4A {
				transcript, err := daemon.MediaTranscript(t.Context(), receipt.SourceID, receipt.SourceVersionID, receipt.ContentVersionID)
				require.NoError(t, err)
				require.Equal(t, "ready", transcript.EvidenceState)
				require.Equal(t, "complete", transcript.Transcript.SpeechState)
			}

			require.Equal(t, int64(1), provider.Submissions.Load())
			require.Equal(t, test.content, provider.SubmissionSource())
			assert.Zero(t, provider.AuthFailures.Load())

			stream, err := daemon.RenditionForSelector(t.Context(), selector, 1<<20)
			require.NoError(t, err)
			var rendition bytes.Buffer
			_, err = stream.CopyVerified(&rendition)
			require.NoError(t, err)
			require.NoError(t, stream.Close())
			require.Contains(t, rendition.String(), "Telescope delivery arrives Friday at 3")

			search, err := daemon.SearchDocuments(t.Context(), api.DocumentSearchRequest{
				Query: "Telescope delivery", Mode: "lexical", Profile: "asr", Limit: 10,
				Fence: api.DocumentSourceFence{VaultUID: plan.VaultUID, ContentVersionIDs: []string{receipt.ContentVersionID}},
			})
			require.NoError(t, err)
			require.Len(t, search.Results, 1)
			require.Equal(t, receipt.ContentVersionID, search.Results[0].ContentVersionID)
			require.NotEmpty(t, search.Results[0].Evidence)
			require.NotNil(t, search.Results[0].Evidence[0].TimeSpan)
		})
	}
}

func TestDaemonDoclingASRFailures(t *testing.T) {
	t.Run("boundary value 0.0 for poll interval is rejected", func(t *testing.T) {
		provider := daemonservertest.NewDoclingServer(t)
		cfg, _ := modelruntimetest.DoclingASRProcessingConfig(t, provider.URL())
		profile := cfg.RenditionProfiles["asr"]
		profile.Runtime = modelruntimetest.CloneRenditionRuntime(profile.Runtime)
		profile.Runtime.PollInterval = 0
		cfg.RenditionProfiles["asr"] = profile
		require.ErrorContains(t, cfg.Validate(), "request and poll bounds")
	})

	t.Run("missing credential retains source and makes no request", func(t *testing.T) {
		provider := daemonservertest.NewDoclingServer(t)
		_, daemon, _ := daemonservertest.StartDoclingASR(t, provider, "", false)
		content := mediatest.WAV()
		digest := sha256.Sum256(content)
		sha := hex.EncodeToString(digest[:])
		receipt, err := daemon.SubmitSuppliedMedia(t.Context(), api.MediaSuppliedMetadata{
			OperationID: "00000000-0000-4000-8000-000000000611", Filename: "missing.wav",
			MediaType: "audio/wav", SHA256: sha, ByteLength: int64(len(content)),
			Occurrence: api.MediaOccurrenceBody{Ref: "missing-key", Revision: "1", Filename: "missing.wav"},
		}, bytes.NewReader(content))
		require.NoError(t, err)
		_, err = daemon.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/media/" + sha[:2] + "/" + sha + ".wav"}})
		require.NoError(t, err)

		node, err := daemon.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/media/" + sha[:2] + "/" + sha + ".wav"}})
		require.NoError(t, err)
		selector := api.ProcessingSelector{NodeID: node.ID, ContentVersionID: receipt.ContentVersionID, Profile: "asr"}
		plan, err := daemon.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
		require.NoError(t, err)
		_, err = daemon.API().GrantDocumentProcessingConsent(t.Context(), &apiclient.GrantDocumentProcessingConsentRequestOptions{Body: &api.ProcessingConsentGrantRequest{
			Selector: selector, PlanFingerprint: plan.Fingerprint,
		}})
		require.NoError(t, err)
		queued, err := daemon.RetryMedia(t.Context(), receipt.SourceID, api.MediaRetryBody{
			OperationID: "00000000-0000-4000-8000-000000000612", Processing: &api.MediaProcessingBody{Profile: "asr"},
		})
		require.NoError(t, err)
		status := daemonservertest.SettledMediaStatus(t, daemon, receipt.SourceID)
		require.Equal(t, queued.OperationID, status.OperationID)
		require.Equal(t, "failed", status.OperationState)
		assert.Zero(t, provider.Requests.Load())
	})

	t.Run("malformed provider schema fails the attempt", func(t *testing.T) {
		provider := daemonservertest.NewDoclingServer(t)
		provider.ResultSchemaVersion = "1.11.0"
		_, daemon, _ := daemonservertest.StartDoclingASR(t, provider, "synthetic-provider-secret", false)
		receipt, selector, plan := daemonASRSourceAndPlan(t, daemon, "malformed.wav", mediatest.WAV())
		_, err := daemon.API().GrantDocumentProcessingConsent(t.Context(), &apiclient.GrantDocumentProcessingConsentRequestOptions{Body: &api.ProcessingConsentGrantRequest{
			Selector: selector, PlanFingerprint: plan.Fingerprint,
		}})
		require.NoError(t, err)
		queued, err := daemon.RetryMedia(t.Context(), receipt.SourceID, api.MediaRetryBody{
			OperationID: "00000000-0000-4000-8000-000000000622", Processing: &api.MediaProcessingBody{Profile: "asr"},
		})
		require.NoError(t, err)
		status := daemonservertest.SettledMediaStatus(t, daemon, receipt.SourceID)
		require.Equal(t, queued.OperationID, status.OperationID)
		require.Equal(t, "failed", status.OperationState)
	})

	t.Run("retry is durable after a transient poll error", func(t *testing.T) {
		provider := daemonservertest.NewDoclingServer(t)
		provider.TransientPolls.Store(1)
		_, daemon, _ := daemonservertest.StartDoclingASR(t, provider, "synthetic-provider-secret", false)
		receipt, selector, plan := daemonASRSourceAndPlan(t, daemon, "retry.wav", mediatest.WAV())
		_, err := daemon.API().GrantDocumentProcessingConsent(t.Context(), &apiclient.GrantDocumentProcessingConsentRequestOptions{Body: &api.ProcessingConsentGrantRequest{
			Selector: selector, PlanFingerprint: plan.Fingerprint,
		}})
		require.NoError(t, err)
		queued, err := daemon.RetryMedia(t.Context(), receipt.SourceID, api.MediaRetryBody{
			OperationID: "00000000-0000-4000-8000-000000000632", Processing: &api.MediaProcessingBody{Profile: "asr"},
		})
		require.NoError(t, err)
		status := daemonservertest.SettledMediaStatus(t, daemon, receipt.SourceID)
		require.Equal(t, queued.OperationID, status.OperationID)
		require.Equal(t, "succeeded", status.OperationState)
		require.Equal(t, "transcribed", status.CoverageState)
		require.GreaterOrEqual(t, provider.Polls.Load(), int64(2))
	})

	t.Run("rejected consent and endpoint changes stop before provider work", func(t *testing.T) {
		provider := daemonservertest.NewDoclingServer(t)
		cfg, _ := modelruntimetest.DoclingASRProcessingConfig(t, provider.URL())
		endpointProfile := cfg.RenditionProfiles["asr"]
		endpointProfile.Runtime = modelruntimetest.CloneRenditionRuntime(endpointProfile.Runtime)
		endpointProfile.Runtime.Endpoint = provider.URL() + "/v1"
		cfg.RenditionProfiles["asr"] = endpointProfile
		require.ErrorContains(t, cfg.Validate(), "absolute root origin")

		_, daemon, _ := daemonservertest.StartDoclingASR(t, provider, "synthetic-provider-secret", false)
		receipt, selector, _ := daemonASRSourceAndPlan(t, daemon, "consent.wav", mediatest.WAV())
		_, err := daemon.RetryMedia(t.Context(), receipt.SourceID, api.MediaRetryBody{
			OperationID: "00000000-0000-4000-8000-000000000642", Processing: &api.MediaProcessingBody{Profile: selector.Profile},
		})
		require.Error(t, err)
		assert.Zero(t, provider.Requests.Load())
	})
}

func TestDaemonDoclingASRRestoredWork(t *testing.T) {
	provider := daemonservertest.NewDoclingServer(t)
	provider.ResultGate = make(chan struct{})
	root, daemon, stop := daemonservertest.StartDoclingASR(t, provider, "synthetic-provider-secret", false)
	receipt, selector, plan := daemonASRSourceAndPlan(t, daemon, "restored.wav", mediatest.WAV())
	_, err := daemon.API().GrantDocumentProcessingConsent(t.Context(), &apiclient.GrantDocumentProcessingConsentRequestOptions{Body: &api.ProcessingConsentGrantRequest{
		Selector: selector, PlanFingerprint: plan.Fingerprint,
	}})
	require.NoError(t, err)
	_, err = daemon.RetryMedia(t.Context(), receipt.SourceID, api.MediaRetryBody{
		OperationID: "00000000-0000-4000-8000-000000000662", Processing: &api.MediaProcessingBody{Profile: "asr"},
	})
	require.NoError(t, err)
	// The worker picks up the queued work now instead of at its interval.
	daemonservertest.Wake(t)
	select {
	case <-provider.ResultStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("restored-work provider request did not start")
	}
	beforeRestart := provider.Requests.Load()
	stop()
	daemonservertest.WaitForStop(t, root)
	close(provider.ResultGate)

	_, restarted, _ := daemonservertest.StartDoclingASR(t, provider, "synthetic-provider-secret", false, root)
	status, err := restarted.MediaStatus(t.Context(), receipt.SourceID)
	require.NoError(t, err)
	assert.NotEqual(t, "succeeded", status.OperationState)
	assert.Equal(t, beforeRestart, provider.Requests.Load(), "an interrupted provider submission is not replayed on restart")

	newPlan, err := restarted.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
	require.NoError(t, err)
	_, err = restarted.API().GrantDocumentProcessingConsent(t.Context(), &apiclient.GrantDocumentProcessingConsentRequestOptions{Body: &api.ProcessingConsentGrantRequest{
		Selector: selector, PlanFingerprint: newPlan.Fingerprint,
	}})
	require.NoError(t, err)
	retried, err := restarted.RetryMedia(t.Context(), receipt.SourceID, api.MediaRetryBody{
		OperationID: "00000000-0000-4000-8000-000000000663", Processing: &api.MediaProcessingBody{Profile: "asr"},
	})
	require.NoError(t, err)
	assert.Equal(t, "queued", retried.OperationState)
	closeProviderResultGate(provider)
	assert.Equal(t, beforeRestart, provider.Requests.Load(), "a restart must not replay a held claim")
}

func TestDaemonDoclingASRQueuedWorkAfterProfileChange(t *testing.T) {
	for _, change := range []string{"request limits", "transcript policy"} {
		t.Run(change, func(t *testing.T) {
			provider := daemonservertest.NewDoclingServer(t)
			provider.ResultGate = make(chan struct{})
			root, daemon, stop := daemonservertest.StartDoclingASR(t, provider, daemonservertest.DoclingProviderKey, false)
			var queued api.MediaReceipt
			for index, source := range []struct {
				filename, mediaType string
				content             []byte
			}{
				{"running.wav", "audio/wav", mediatest.WAV()},
				{"queued.mp3", "audio/mpeg", mediatest.MP3()},
			} {
				receipt, selector, plan := daemonASRSourceAndPlanWith(t, daemon,
					fmt.Sprintf("00000000-0000-4000-8000-%012d", 801+index*2),
					source.filename, source.mediaType, source.content)
				_, err := daemon.API().GrantDocumentProcessingConsent(t.Context(), &apiclient.GrantDocumentProcessingConsentRequestOptions{Body: &api.ProcessingConsentGrantRequest{
					Selector: selector, PlanFingerprint: plan.Fingerprint,
				}})
				require.NoError(t, err)
				queued, err = daemon.RetryMedia(t.Context(), receipt.SourceID, api.MediaRetryBody{
					OperationID: fmt.Sprintf("00000000-0000-4000-8000-%012d", 802+index*2),
					Processing:  &api.MediaProcessingBody{Profile: "asr"},
				})
				require.NoError(t, err)
				if index == 0 {
					// The worker picks up the queued work now instead of at its interval.
					daemonservertest.Wake(t)
					select {
					case <-provider.ResultStarted:
					case <-time.After(10 * time.Second):
						t.Fatal("first provider request did not start")
					}
				}
			}
			status, err := daemon.ProcessingStatus(t.Context(), queued.JobID)
			require.NoError(t, err)
			require.Equal(t, "queued", status.State)
			stop()
			daemonservertest.WaitForStop(t, root)
			closeProviderResultGate(provider)
			beforeRestart := provider.Requests.Load()

			cfg := config.Default()
			_, err = toml.DecodeFile(filepath.Join(root, "config.toml"), &cfg)
			require.NoError(t, err)
			profile := cfg.RenditionProfiles["asr"]
			wantFailure := "terminal"
			if change == "transcript policy" {
				configured, err := modelruntime.ConfiguredDoclingASRProfile(profile)
				require.NoError(t, err)
				profile.MaxTranscriptChars++
				descriptor := configured.Descriptor
				descriptor.PolicyFingerprint, err = docling.ASRPolicyFingerprint(profile.MaxTranscriptChars)
				require.NoError(t, err)
				descriptor.Fingerprint = ""
				descriptor, err = document.NewRenditionDescriptor(descriptor)
				require.NoError(t, err)
				profile.DescriptorFingerprint = descriptor.Fingerprint
				profile.DisclosureFingerprint = docling.ASRDisclosureFingerprint(
					descriptor, profile.Runtime.Endpoint, profile.DeploymentFingerprint)
				wantFailure = "stale_authority"
			} else {
				profile.MaxUnits++
			}
			cfg.RenditionProfiles["asr"] = profile
			require.NoError(t, cfg.Validate())
			require.NoError(t, modelruntimetest.WriteDaemonASRConfig(root, cfg))
			daemonservertest.Start(t)
			record := daemonservertest.WaitFor(t, root)
			restarted := daemonconn.New("http://"+record.Address, cfg.Server.APIKey)
			t.Cleanup(func() { require.NoError(t, restarted.Close()) })
			status = daemonservertest.SettledProcessingStatus(t, restarted, queued.JobID)
			require.Equal(t, "failed", status.State)
			require.Equal(t, wantFailure, status.FailureCode)
			require.Equal(t, beforeRestart, provider.Requests.Load())
		})
	}
}

func TestDaemonDoclingASRMetadataRestoreRequiresFreshConsent(t *testing.T) {
	provider := daemonservertest.NewDoclingServer(t)
	provider.ResultGate = make(chan struct{})
	sourceRoot, daemon, stop := daemonservertest.StartDoclingASR(t, provider, daemonservertest.DoclingProviderKey, false)
	thirdWAV := bytes.Clone(mediatest.WAV())
	thirdWAV[len(thirdWAV)-1] ^= 1
	cases := []daemonASRRestoreCase{
		{
			name: "running", state: "running", filename: "restored-running.wav",
			mediaType: "audio/wav", content: mediatest.WAV(),
			submitOperationID:    "00000000-0000-4000-8000-000000000701",
			retryOperationID:     "00000000-0000-4000-8000-000000000702",
			noConsentOperationID: "00000000-0000-4000-8000-000000000703",
			freshOperationID:     "00000000-0000-4000-8000-000000000704",
		},
		{
			name: "queued", state: "queued", filename: "restored-queued.mp3",
			mediaType: "audio/mpeg", content: mediatest.MP3(),
			submitOperationID:    "00000000-0000-4000-8000-000000000711",
			retryOperationID:     "00000000-0000-4000-8000-000000000712",
			noConsentOperationID: "00000000-0000-4000-8000-000000000713",
			freshOperationID:     "00000000-0000-4000-8000-000000000714",
		},
		{
			name: "retry_wait", state: "retry_wait", filename: "restored-retry.wav",
			mediaType: "audio/wav", content: thirdWAV,
			submitOperationID:    "00000000-0000-4000-8000-000000000721",
			retryOperationID:     "00000000-0000-4000-8000-000000000722",
			noConsentOperationID: "00000000-0000-4000-8000-000000000723",
			freshOperationID:     "00000000-0000-4000-8000-000000000724",
		},
	}
	for index := range cases {
		testCase := &cases[index]
		receipt, selector, plan := daemonASRSourceAndPlanWith(
			t, daemon, testCase.submitOperationID, testCase.filename,
			testCase.mediaType, testCase.content)
		testCase.receipt, testCase.selector = receipt, selector
		_, err := daemon.API().GrantDocumentProcessingConsent(t.Context(), &apiclient.GrantDocumentProcessingConsentRequestOptions{Body: &api.ProcessingConsentGrantRequest{
			Selector: selector, PlanFingerprint: plan.Fingerprint,
		}})
		require.NoError(t, err)
		queued, err := daemon.RetryMedia(t.Context(), receipt.SourceID, api.MediaRetryBody{
			OperationID: testCase.retryOperationID,
			Processing:  &api.MediaProcessingBody{Profile: "asr"},
		})
		require.NoError(t, err)
		require.Equal(t, "queued", queued.OperationState)
		testCase.receipt = queued
		if index == 0 {
			// The worker picks up the queued work now instead of at its interval.
			daemonservertest.Wake(t)
			select {
			case <-provider.ResultStarted:
			case <-time.After(10 * time.Second):
				t.Fatal("metadata-restore provider request did not start")
			}
		}
	}
	// Stop while the provider still holds the first result, so the running
	// job cannot finish and publish a rendition before the metadata export.
	// Releasing the gate first let the worker publish during shutdown, and the
	// rewritten "running" job then contradicted its own published generation.
	stop()
	daemonservertest.WaitForStop(t, sourceRoot)
	closeProviderResultGate(provider)
	beforeRestore := provider.Requests.Load()

	var sourceMetadata bytes.Buffer
	sourceCatalog, err := store.Open(t.Context(), (home.Layout{Root: sourceRoot}).DBPath())
	require.NoError(t, err)
	require.NoError(t, sourceCatalog.ExportMetadata(t.Context(), &sourceMetadata))
	require.NoError(t, sourceCatalog.Close())
	mutatedMetadata, jobByWaiter := rewriteDaemonASRRestoreMetadata(t, sourceMetadata.Bytes(), cases)
	for index := range cases {
		cases[index].jobID = jobByWaiter[cases[index].receipt.JobID]
	}
	restoredRoot := restoreDaemonASRMetadata(t, mutatedMetadata, cases)

	_, restored, _ := daemonservertest.StartDoclingASR(t, provider, daemonservertest.DoclingProviderKey, false, restoredRoot)
	for index := range cases {
		testCase := &cases[index]
		status := daemonservertest.SettledProcessingStatus(t, restored, testCase.receipt.JobID)
		require.Equal(t, "failed", status.State)
		require.Equal(t, "consent", status.FailureCode)
		_, err := restored.RetryMedia(t.Context(), testCase.receipt.SourceID, api.MediaRetryBody{
			OperationID: testCase.noConsentOperationID,
			Processing:  &api.MediaProcessingBody{Profile: "asr"},
		})
		require.Error(t, err)
	}
	require.Equal(t, beforeRestore, provider.Requests.Load(),
		"restored queued, running, and retry_wait jobs must not reach the provider without fresh consent")

	for index := range cases {
		testCase := &cases[index]
		freshPlan, err := restored.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{
			Selector: testCase.selector,
		}})
		require.NoError(t, err)
		_, err = restored.API().GrantDocumentProcessingConsent(t.Context(), &apiclient.GrantDocumentProcessingConsentRequestOptions{Body: &api.ProcessingConsentGrantRequest{
			Selector: testCase.selector, PlanFingerprint: freshPlan.Fingerprint,
		}})
		require.NoError(t, err)
		retried, err := restored.RetryMedia(t.Context(), testCase.receipt.SourceID, api.MediaRetryBody{
			OperationID: testCase.freshOperationID,
			Processing:  &api.MediaProcessingBody{Profile: "asr"},
		})
		require.NoError(t, err)
		require.Equal(t, "queued", retried.OperationState)
	}
	for index := range cases {
		testCase := &cases[index]
		status := daemonservertest.SettledMediaStatus(t, restored, testCase.receipt.SourceID)
		require.Equal(t, "succeeded", status.OperationState)
		require.Equal(t, "transcribed", status.CoverageState)
	}
	require.Greater(t, provider.Requests.Load(), beforeRestore)
}

type daemonASRRestoreCase struct {
	name, state, filename, mediaType string
	content                          []byte
	submitOperationID                string
	retryOperationID                 string
	noConsentOperationID             string
	freshOperationID                 string
	receipt                          api.MediaReceipt
	selector                         api.ProcessingSelector
	jobID                            string
}

type daemonASRMetadataWaiter struct {
	id, jobID string
	record    map[string]jsontext.Value
}

func rewriteDaemonASRRestoreMetadata(
	t *testing.T, exported []byte, cases []daemonASRRestoreCase,
) ([]byte, map[string]string) {
	t.Helper()
	lines := bytes.Split(bytes.TrimSpace(exported), []byte{'\n'})
	waiters := make(map[string]daemonASRMetadataWaiter)
	for _, line := range lines {
		var identity struct {
			Type     string `json:"type"`
			JobID    string `json:"job_id"`
			WaiterID string `json:"waiter_id"`
		}
		require.NoError(t, json.Unmarshal(line, &identity))
		if identity.Type != "rendition_job_waiter" {
			continue
		}
		var record map[string]jsontext.Value
		require.NoError(t, json.Unmarshal(line, &record))
		waiters[identity.WaiterID] = daemonASRMetadataWaiter{
			id: identity.WaiterID, jobID: identity.JobID, record: record,
		}
	}

	type restoreJob struct {
		state  string
		waiter daemonASRMetadataWaiter
	}
	desired := make(map[string]restoreJob, len(cases))
	jobByWaiter := make(map[string]string, len(cases))
	for _, testCase := range cases {
		waiter, ok := waiters[testCase.receipt.JobID]
		require.True(t, ok, "metadata waiter %s is missing", testCase.receipt.JobID)
		_, duplicate := desired[waiter.jobID]
		require.False(t, duplicate, "metadata job %s is shared by restore cases", waiter.jobID)
		desired[waiter.jobID] = restoreJob{state: testCase.state, waiter: waiter}
		jobByWaiter[testCase.receipt.JobID] = waiter.jobID
	}

	var mutated bytes.Buffer
	jobCount := 0
	for _, line := range lines {
		var identity struct {
			Type  string `json:"type"`
			JobID string `json:"job_id"`
		}
		require.NoError(t, json.Unmarshal(line, &identity))
		if identity.Type == "rendition_job" {
			wanted, ok := desired[identity.JobID]
			require.True(t, ok, "unexpected rendition job %s in restore metadata", identity.JobID)
			var record map[string]jsontext.Value
			require.NoError(t, json.Unmarshal(line, &record))
			setDaemonASRMetadataValue(t, record, "state", wanted.state)
			setDaemonASRMetadataValue(t, record, "phase", "queued")
			setDaemonASRMetadataValue(t, record, "available_at", daemonASRRestorePast)
			setDaemonASRMetadataValue(t, record, "provider_started", false)
			setDaemonASRMetadataValue(t, record, "provider_attempts", 0)
			setDaemonASRMetadataValue(t, record, "provider_resume_handle", nil)
			setDaemonASRMetadataValue(t, record, "execution_snapshot", nil)
			setDaemonASRMetadataValue(t, record, "lexical_generation_id", nil)
			setDaemonASRMetadataValue(t, record, "selected_waiter_id", wanted.waiter.id)
			for _, field := range []string{
				"authorization_grant_id", "authorization_incarnation_id",
				"authorization_revocation_fence",
			} {
				restored, exists := wanted.waiter.record[field]
				require.True(t, exists, "waiter metadata field %s is missing", field)
				record[field] = restored
			}
			if wanted.state == "running" {
				setDaemonASRMetadataValue(t, record, "claim_owner", "worker:restored-running")
				setDaemonASRMetadataValue(t, record, "claim_epoch", 1)
				setDaemonASRMetadataValue(t, record, "lease_expires_at", daemonASRRestorePast)
			} else {
				setDaemonASRMetadataValue(t, record, "claim_owner", nil)
				setDaemonASRMetadataValue(t, record, "claim_epoch", 0)
				setDaemonASRMetadataValue(t, record, "lease_expires_at", nil)
			}
			var failure any
			if wanted.state == "retry_wait" {
				failure = "transient"
			}
			setDaemonASRMetadataValue(t, record, "failure_code", failure)
			encoded, err := json.Marshal(record, json.Deterministic(true))
			require.NoError(t, err)
			line = encoded
			jobCount++
		}
		mutated.Write(line)
		mutated.WriteByte('\n')
	}
	require.Equal(t, len(cases), jobCount)
	return mutated.Bytes(), jobByWaiter
}

const daemonASRRestorePast = "2020-01-01T00:00:00.000000000Z"

func setDaemonASRMetadataValue(
	t *testing.T, record map[string]jsontext.Value, field string, value any,
) {
	t.Helper()
	encoded, err := json.Marshal(value, json.Deterministic(true))
	require.NoError(t, err)
	record[field] = jsontext.Value(encoded)
}

func restoreDaemonASRMetadata(
	t *testing.T, metadata []byte, cases []daemonASRRestoreCase,
) string {
	t.Helper()
	root := t.TempDir()
	layout := home.Layout{Root: root}
	require.NoError(t, layout.Ensure())
	catalog, err := store.Open(t.Context(), layout.DBPath())
	require.NoError(t, err)
	require.NoError(t, catalog.ImportMetadata(t.Context(), bytes.NewReader(metadata)))
	for _, testCase := range cases {
		job, err := catalog.RenditionJobByID(t.Context(), testCase.jobID)
		require.NoError(t, err)
		require.Equal(t, store.RenditionJobState(testCase.state), job.State)
		require.Equal(t, store.RenditionPhaseQueued, job.Phase)
	}
	var imported bytes.Buffer
	require.NoError(t, catalog.ExportMetadata(t.Context(), &imported))
	for _, testCase := range cases {
		for line := range bytes.SplitSeq(bytes.TrimSpace(imported.Bytes()), []byte{'\n'}) {
			var identity struct {
				Type  string `json:"type"`
				JobID string `json:"job_id"`
			}
			require.NoError(t, json.Unmarshal(line, &identity))
			if identity.Type != "rendition_job" || identity.JobID != testCase.jobID {
				continue
			}
			var record map[string]jsontext.Value
			require.NoError(t, json.Unmarshal(line, &record))
			for _, field := range []string{
				"selected_waiter_id", "authorization_grant_id",
				"authorization_incarnation_id", "authorization_revocation_fence",
			} {
				require.Contains(t, record, field)
				require.Equal(t, "null", string(record[field]),
					"restored %s job retained %s", testCase.state, field)
			}
			break
		}
	}
	restoredBlobs, err := blob.New(store.NewPackCatalog(catalog), layout.BlobsDir())
	require.NoError(t, err)
	defer func() {
		_ = restoredBlobs.Close()
		_ = catalog.Close()
	}()
	for _, testCase := range cases {
		written, err := restoredBlobs.WriteDetailedContext(
			t.Context(), bytes.NewReader(testCase.content))
		require.NoError(t, err)
		digest := sha256.Sum256(testCase.content)
		require.Equal(t, hex.EncodeToString(digest[:]), written.Hash)
		require.Equal(t, int64(len(testCase.content)), written.Size)
	}
	require.NoError(t, catalog.VerifyRenditionBlobBytes(t.Context(), restoredBlobs))
	require.NoError(t, restoredBlobs.Close())
	if err := os.Remove(filepath.Join(layout.BlobsDir(), ".packstore-owner.json")); err != nil {
		require.ErrorIs(t, err, os.ErrNotExist)
	}
	require.NoError(t, catalog.Checkpoint(t.Context()))
	require.NoError(t, catalog.Close())
	return root
}

func daemonASRSourceAndPlan(t *testing.T, daemon *daemonconn.Connection, filename string, content []byte) (api.MediaReceipt, api.ProcessingSelector, api.ProcessingPlan) {
	t.Helper()
	return daemonASRSourceAndPlanWith(t, daemon,
		"00000000-0000-4000-8000-000000000671", filename, "audio/wav", content)
}

func daemonASRSourceAndPlanWith(
	t *testing.T, daemon *daemonconn.Connection, operationID, filename, mediaType string, content []byte,
) (api.MediaReceipt, api.ProcessingSelector, api.ProcessingPlan) {
	t.Helper()
	digest := sha256.Sum256(content)
	sha := hex.EncodeToString(digest[:])
	extension := filepath.Ext(filename)
	receipt, err := daemon.SubmitSuppliedMedia(t.Context(), api.MediaSuppliedMetadata{
		OperationID: operationID, Filename: filename, MediaType: mediaType,
		SHA256: sha, ByteLength: int64(len(content)),
		Occurrence: api.MediaOccurrenceBody{Ref: filename, Revision: "1", Filename: filename},
	}, bytes.NewReader(content))
	require.NoError(t, err)
	node, err := daemon.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/media/" + sha[:2] + "/" + sha + extension}})
	require.NoError(t, err)
	selector := api.ProcessingSelector{NodeID: node.ID, ContentVersionID: receipt.ContentVersionID, Profile: "asr"}
	plan, err := daemon.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
	require.NoError(t, err)
	return receipt, selector, *plan
}

func closeProviderResultGate(provider *daemonservertest.DoclingServer) {
	if provider.ResultGate != nil {
		select {
		case <-provider.ResultGate:
		default:
			close(provider.ResultGate)
		}
	}
}
