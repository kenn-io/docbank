package docling

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/document/mediatranscript"
)

//go:embed testdata/asr-qualification.json
var asrQualification []byte

//go:embed testdata/asr-spoken.wav
var asrSpokenWAV []byte

//go:embed testdata/asr-spoken.mp3
var asrSpokenMP3 []byte

func ExampleASRDisclosureFingerprint() {
	descriptor := document.RenditionDescriptor{
		ID: "docling.serve-v1", Fingerprint: strings.Repeat("1", 64),
	}
	fmt.Println(ASRDisclosureFingerprint(descriptor, "https://asr.example.com", strings.Repeat("2", 64)))
	// Output: 2ea4e1d745be754b8e9ec61f625a860d265387bf7010401239c334817795e78f
}

func TestDoclingASRClampsEndToMeasuredDuration(t *testing.T) {
	for _, end := range []float64{2.007, 2.008, 2.02} {
		_, got, err := trackSpan(0, end, 2007)
		require.NoError(t, err)
		assert.Equal(t, int64(2007), got)
	}
}

func TestDoclingASRSkipsBlankCuesAndBoundsOnlyRetainedTranscript(t *testing.T) {
	for _, padding := range []int{0, mediatranscript.MaxArtifactBytes} {
		raw := []byte(`{"unused":"` + strings.Repeat("x", padding) + `","texts":[{"text":" \t"},{"text":"spoken words","source":[{"kind":"track","start_time":0,"end_time":1}]}]}`)
		segments, err := mapASRTracks(raw, 3000)
		require.NoError(t, err)
		policy, err := document.NewEvidencePolicy(100_000)
		require.NoError(t, err)
		evidence, artifact, err := mediatranscript.Build(mediatranscript.ArtifactV1{
			ContractVersion: "media-transcript/v1", Origin: "generated", Provider: providerID, Segments: segments,
		}, "audio", policy)
		require.NoError(t, err)
		require.Len(t, evidence.Units, 1)
		assert.Equal(t, "spoken words", evidence.Units[0].Text)
		assert.Less(t, len(artifact.Payload), mediatranscript.MaxArtifactBytes)
	}
}

func TestDoclingASRRejectsMissingTranscriptRetentionBeforeReading(t *testing.T) {
	fixture := newASRFixture(t, "audio/wav", "asr-spoken.wav", asrSpokenWAV)
	fixture.authorization.AllowedArtifactRoles = nil
	fixture.authorization.MaxArtifacts = 0
	fixture.authorization.MaxArtifactBytes = 0
	var reads, requests int
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		requests++
		writeJSON(t, response, doclingTask("unexpected", "success"))
	}))
	t.Cleanup(server.Close)
	client := newASRClient(t, server.URL, fixture.descriptor)
	upload := &asrTestUpload{capability: fixture.capability, AuthorizedUpload: &testUpload{
		metadata: fixture.metadata, Reader: readerFunc(func([]byte) (int, error) {
			reads++
			return 0, io.EOF
		}),
	}}
	_, err := document.RenderRendition(t.Context(), client, upload, fixture.authorization)
	require.Error(t, err)
	providerErr, ok := errors.AsType[*document.RenditionProviderError](err)
	require.True(t, ok)
	assert.Equal(t, document.RenditionErrorPolicyRejected, providerErr.Code())
	assert.Zero(t, reads)
	assert.Zero(t, requests)
}

func TestNativeASRPolicyPreservesExistingProfile(t *testing.T) {
	const existing = "4ba382a79b92197618690ece585479aba1b499cacfc4028a65c4a7b2c830f7d6"
	fingerprint, err := ASRPolicyFingerprint(100_000)
	require.NoError(t, err)
	require.Equal(t, existing, fingerprint)
}

func TestDoclingASRRejectsChangedTranscriptPolicy(t *testing.T) {
	fixture := newASRFixture(t, "audio/wav", "asr-spoken.wav", asrSpokenWAV)
	_, err := NewASR(ASRProfile{
		Origin: "http://127.0.0.1", Descriptor: fixture.descriptor, MaxTranscriptChars: 1,
	}, nil, http.DefaultClient)
	require.Error(t, err)
}

func TestDoclingASRReadsTrackSourcesAndPreservesOverlap(t *testing.T) {
	raw := []byte(`{"texts":[{"text":"telescope delivery arrives Friday at three","source":[{"kind":"track","start_time":0,"end_time":1.0001,"voice":"Speaker 1"}]},{"text":"second cue","source":[{"kind":"track","start_time":0.75,"end_time":2}]}]}`)
	got, err := mapASRTracks(raw, 3000)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, mediatranscript.Segment{Order: 0, StartMS: 0, EndMS: 1001, Speaker: "Speaker 1", Text: "telescope delivery arrives Friday at three"}, got[0])
	assert.Equal(t, mediatranscript.Segment{Order: 1, StartMS: 750, EndMS: 2000, Text: "second cue"}, got[1])

	for _, span := range [][3]float64{
		{math.NaN(), 1, 3},
		{0, math.Inf(1), 3},
		{0, 1, 0},
		{-1, 1, 3},
		{1, 1, 3},
		{2, 4, 3},
	} {
		_, _, err = trackSpan(span[0], span[1], int64(span[2]*1000))
		require.Error(t, err)
	}
}

func TestDoclingASRRejectsUnavailableOrAmbiguousTiming(t *testing.T) {
	for _, testCase := range []struct {
		name string
		raw  string
		want string
	}{
		{name: "missing source", raw: `{"texts":[{"text":"untimed"}]}`, want: "timing_unavailable"},
		{name: "empty source", raw: `{"texts":[{"text":"untimed","source":[]}]}`, want: "timing_unavailable"},
		{name: "multiple spans", raw: `{"texts":[{"text":"split","source":[{"kind":"track","start_time":0,"end_time":1},{"kind":"track","start_time":2,"end_time":3}]}]}`, want: "timing_unavailable"},
		{name: "wrong source kind", raw: `{"texts":[{"text":"page","source":[{"kind":"page","start_time":0,"end_time":1}]}]}`, want: "timing_unavailable"},
		{name: "missing end", raw: `{"texts":[{"text":"open","source":[{"kind":"track","start_time":0}]}]}`, want: "timing_unavailable"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := mapASRTracks([]byte(testCase.raw), 3000)
			require.ErrorContains(t, err, testCase.want)
		})
	}
}

func TestDoclingASRRejectsInvalidTranscriptSegments(t *testing.T) {
	for _, raw := range []string{
		`{"texts":[{"text":"later","source":[{"kind":"track","start_time":1,"end_time":2}]},{"text":"earlier","source":[{"kind":"track","start_time":0,"end_time":1}]}]}`,
		`{"texts":[{"text":" \t"}]}`,
		`{"texts":[{"text":"words","source":[{"kind":"track","start_time":0,"end_time":1,"voice":"` + strings.Repeat("x", 129) + `"}]}]}`,
	} {
		segments, err := mapASRTracks([]byte(raw), 3000)
		require.NoError(t, err)
		policy, err := document.NewEvidencePolicy(100_000)
		require.NoError(t, err)
		_, _, err = mediatranscript.Build(mediatranscript.ArtifactV1{
			ContractVersion: "media-transcript/v1", Origin: "generated", Provider: providerID, Segments: segments,
		}, "audio", policy)
		require.Error(t, err)
	}
}

func TestDoclingASRRejectsUnboundCapabilityBeforeReading(t *testing.T) {
	for _, change := range []string{"absent", "other source", "other descriptor", "other checksum"} {
		t.Run(change, func(t *testing.T) {
			fixture := newASRFixture(t, "audio/wav", "asr-spoken.wav", asrSpokenWAV)
			descriptor := fixture.descriptor
			proof := fixture.capability
			switch change {
			case "absent":
				proof = document.UploadCapability{}
			case "other source":
				proof = newASRFixture(t, "audio/mpeg", "asr-spoken.mp3", asrSpokenMP3).capability
			case "other descriptor":
				fixture.descriptor.PolicyFingerprint, _ = ASRPolicyFingerprint(1)
				fixture.descriptor.Fingerprint = ""
				var err error
				fixture.descriptor, err = document.NewRenditionDescriptor(fixture.descriptor)
				require.NoError(t, err)
			case "other checksum":
				fixture.metadata.CapabilityRecordChecksum = strings.Repeat("a", 64)
				fixture.authorization.CapabilityRecordChecksum = fixture.metadata.CapabilityRecordChecksum
			}
			// Direct Render also rejects stale authorization without relying on the outer wrapper.
			client := newASRClient(t, "http://127.0.0.1", descriptor)
			if change == "other descriptor" {
				fixture.authorization.DescriptorFingerprint = fixture.descriptor.Fingerprint
				fixture.authorization.PolicyFingerprint = fixture.descriptor.PolicyFingerprint
			}
			var reads int
			upload := &asrTestUpload{capability: proof, AuthorizedUpload: &testUpload{
				metadata: fixture.metadata, Reader: readerFunc(func([]byte) (int, error) {
					reads++
					return 0, io.EOF
				}),
			}}
			_, err := client.Render(t.Context(), upload, fixture.authorization)
			require.Error(t, err)
			providerErr, ok := errors.AsType[*document.RenditionProviderError](err)
			require.True(t, ok)
			assert.Equal(t, document.RenditionErrorPolicyRejected, providerErr.Code())
			assert.Zero(t, reads)
		})
	}
}

func TestDoclingASRQualificationPinsSyntheticSpeech(t *testing.T) {
	var qualification struct {
		Service struct {
			DoclingServe     string `json:"docling_serve"`
			Docling          string `json:"docling"`
			DoclingCore      string `json:"docling_core"`
			DoclingIBMModels string `json:"docling_ibm_models"`
		} `json:"service"`
		Schema struct {
			OpenAPISHA256         string `json:"openapi_sha256"`
			DocumentSchemaVersion string `json:"document_schema_version"`
		} `json:"schema"`
		Request struct {
			FromFormats       []string `json:"from_formats"`
			ToFormats         []string `json:"to_formats"`
			PipelineSelection string   `json:"pipeline_selection"`
			ASRModelField     string   `json:"asr_model_field"`
		} `json:"request"`
		Fixtures []struct {
			File           string `json:"file"`
			SHA256         string `json:"sha256"`
			ExpectedPhrase string `json:"expected_phrase"`
		} `json:"fixtures"`
	}
	require.NoError(t, json.Unmarshal(asrQualification, &qualification))
	assert.Equal(t, "1.32.0", qualification.Service.DoclingServe)
	assert.Equal(t, "2.124.0", qualification.Service.Docling)
	assert.Equal(t, "2.93.0", qualification.Service.DoclingCore)
	assert.Equal(t, "4.0.1", qualification.Service.DoclingIBMModels)
	assert.Equal(t, "24274f3c2e6a3981c447e64356c3efc196394961ae02523d69fd88f67c1733db", qualification.Schema.OpenAPISHA256)
	assert.Equal(t, "1.10.0", qualification.Schema.DocumentSchemaVersion)
	assert.Equal(t, []string{"audio"}, qualification.Request.FromFormats)
	assert.Equal(t, []string{"json"}, qualification.Request.ToFormats)
	assert.Equal(t, "service_auto_from_audio", qualification.Request.PipelineSelection)
	assert.Equal(t, "absent_from_schema", qualification.Request.ASRModelField)

	byName := map[string][]byte{"asr-spoken.wav": asrSpokenWAV, "asr-spoken.mp3": asrSpokenMP3}
	require.Len(t, qualification.Fixtures, 2)
	for _, fixture := range qualification.Fixtures {
		digest := sha256.Sum256(byName[fixture.File])
		assert.Equal(t, fixture.SHA256, hex.EncodeToString(digest[:]))
		assert.Equal(t, "Telescope delivery arrives Friday at 3.", fixture.ExpectedPhrase)
	}
}

// A saved task is collected without the upload, so the handle carries the
// duration that bounds the transcript, for video and for hours of audio.
func TestDoclingASRResumesSavedTask(t *testing.T) {
	// Two hours of 8-bit mono audio at 100 samples a second.
	long := binary.LittleEndian.AppendUint32([]byte("RIFF"), 36+720_000)
	long = append(long, "WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00d\x00\x00\x00d\x00\x00\x00\x01\x00\x08\x00data"...)
	long = append(binary.LittleEndian.AppendUint32(long, 720_000), bytes.Repeat([]byte{128}, 720_000)...)
	for _, testCase := range []struct {
		name, mediaType, filename string
		short, source             []byte
		end                       float64
	}{
		{name: "two hours of audio", mediaType: "audio/wav", filename: "long.wav", short: asrSpokenWAV, source: long, end: 7000},
		{name: "video", mediaType: "video/mp4", filename: "synthetic.mp4", short: mediatest.H264AACMP4(), source: mediatest.H264AACMP4(), end: 2.42},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			// Passing a descriptor lifts the fixture's ten-second audio limit.
			descriptor := newASRFixture(t, testCase.mediaType, testCase.filename, testCase.short).descriptor
			fixture := newASRFixture(t, testCase.mediaType, testCase.filename, testCase.source, descriptor)
			var uploads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				switch request.URL.Path {
				case convertPath:
					uploads.Add(1)
					_, err := io.Copy(io.Discard, request.Body)
					assert.NoError(t, err)
					writeJSON(t, response, doclingTask("task-1", "pending"))
				case pollPath + "task-1":
					writeJSON(t, response, doclingTask("task-1", "success"))
				case resultPath + "task-1":
					writeJSON(t, response, asrResultResponse(t, testCase.filename, fixture.metadata.SHA256, "1.10.0", testCase.end))
				default:
					http.NotFound(response, request)
				}
			}))
			t.Cleanup(server.Close)
			client := newASRClient(t, server.URL, fixture.descriptor)

			var handle document.RenditionResumeHandle
			stopped := errors.New("interrupted")
			_, err := client.RenderResumable(t.Context(), fixture.upload(), fixture.authorization, nil,
				func(saved document.RenditionResumeHandle) error { handle = saved; return stopped })
			require.ErrorIs(t, err, stopped)
			result, err := client.RenderResumable(t.Context(), nil, fixture.authorization, &handle, nil)

			require.NoError(t, err)
			require.Len(t, result.Evidence.Units, 1)
			assert.Equal(t, int64(testCase.end*1000), result.Evidence.Units[0].Locator.End)
			assert.EqualValues(t, 1, uploads.Load())
		})
	}
}

func TestDoclingASRClientRequestsAudioAndBuildsTranscriptArtifact(t *testing.T) {
	for _, testCase := range []struct {
		name, mediaType, filename, taskID    string
		withholdFilename, allowM4A, allowMP4 bool
		source                               []byte
		providerEnd                          float64
		wantEnd                              int64
	}{
		{name: "WAV", mediaType: "audio/wav", filename: "asr-spoken.wav", taskID: "asr-wav", source: asrSpokenWAV, providerEnd: 3.06, wantEnd: 3060},
		{name: "WAV v2", allowM4A: true, mediaType: "audio/wav", filename: "asr-spoken.wav", taskID: "asr-wav-v2", source: asrSpokenWAV, providerEnd: 3.06, wantEnd: 3060},
		{name: "WAV v3", allowMP4: true, mediaType: "audio/wav", filename: "asr-spoken.wav", taskID: "asr-wav-v3", source: asrSpokenWAV, providerEnd: 3.06, wantEnd: 3060},
		{name: "WAV end on next timestamp step", mediaType: "audio/wav", filename: "asr-spoken.wav", taskID: "asr-wav", source: asrSpokenWAV, providerEnd: 3.28, wantEnd: 3261},
		{name: "WAV withheld filename", withholdFilename: true, mediaType: "audio/wav", filename: "asr-spoken.wav", taskID: "asr-wav", source: asrSpokenWAV, providerEnd: 3.06, wantEnd: 3060},
		{name: "MP3 withheld filename", withholdFilename: true, mediaType: "audio/mpeg", filename: "asr-spoken.mp3", taskID: "asr-mp3", source: asrSpokenMP3, providerEnd: 3.08, wantEnd: 3080},
		{name: "MP3", mediaType: "audio/mpeg", filename: "asr-spoken.mp3", taskID: "asr-mp3", source: asrSpokenMP3, providerEnd: 3.08, wantEnd: 3080},
		{name: "MP4 video", allowMP4: true, mediaType: "video/mp4", filename: "synthetic.mp4", taskID: "asr-video", source: mediatest.H264AACMP4(), providerEnd: 2.42, wantEnd: 2420},
		{name: "MP4 withheld filename", allowMP4: true, mediaType: "video/mp4", filename: "synthetic.mp4", taskID: "asr-video", source: mediatest.H264AACMP4(), providerEnd: 2.42, wantEnd: 2420, withholdFilename: true},
		{name: "M4A AAC", allowM4A: true, mediaType: "audio/mp4", filename: "synthetic.m4a", taskID: "asr-m4a", source: mediatest.AACM4A(), providerEnd: 0.03, wantEnd: 30},
		{name: "M4A withheld filename", allowM4A: true, mediaType: "audio/mp4", filename: "synthetic.m4a", taskID: "asr-m4a", source: mediatest.AACM4A(), providerEnd: 0.03, wantEnd: 30, withholdFilename: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newASRFixtureWithOptions(t, testCase.mediaType, testCase.filename, testCase.source, testCase.allowM4A, testCase.allowMP4, false)
			fixture.authorization.DiscloseFilename = !testCase.withholdFilename
			submittedMetadata := fixture.metadata
			if testCase.withholdFilename {
				submittedMetadata.Filename = map[string]string{"audio/wav": "document.wav", "audio/mpeg": "document.mp3", "audio/mp4": "document.m4a", "video/mp4": "document.mp4"}[testCase.mediaType]
			}
			server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				switch request.URL.Path {
				case convertPath:
					assertDoclingASRSubmission(t, request, submittedMetadata, fixture.source)
					writeJSON(t, response, doclingTask(testCase.taskID, "success"))
				case resultPath + testCase.taskID:
					writeJSON(t, response, asrResultResponse(t, submittedMetadata.Filename, fixture.metadata.SHA256, "1.10.0", testCase.providerEnd))
				default:
					http.NotFound(response, request)
				}
			}))
			t.Cleanup(server.Close)

			client := newASRClient(t, server.URL, fixture.descriptor)
			result, err := document.RenderRendition(t.Context(), client, fixture.upload(), fixture.authorization)
			require.NoError(t, err)
			require.Len(t, result.Evidence.Units, 1)
			assert.Equal(t, submittedMetadata.MediaFamily, result.Evidence.Family)
			assert.Equal(t, document.EvidenceUnitSegment, result.Evidence.UnitKind)
			assert.Equal(t, int64(0), result.Evidence.Units[0].Locator.Start)
			assert.Equal(t, testCase.wantEnd, result.Evidence.Units[0].Locator.End)
			assert.Equal(t, "Telescope delivery arrives Friday at 3.", result.Evidence.Units[0].Text)
			require.Len(t, result.Artifacts, 1)
			assert.Equal(t, document.EvidenceArtifactTranscript, result.Artifacts[0].Role)
			artifact, err := mediatranscript.Unmarshal(result.Artifacts[0].Payload)
			require.NoError(t, err)
			assert.Equal(t, "generated", artifact.Origin)
			assert.Equal(t, "docling.serve-v1", artifact.Provider)
			if testCase.allowM4A || testCase.allowMP4 {
				assert.Empty(t, artifact.ProviderVersion)
			} else {
				assert.Equal(t, "1.32.0", artifact.ProviderVersion)
			}
			assert.Empty(t, artifact.Model)
		})
	}
}

func TestDoclingASRProfileRejectsUnqualifiedFormats(t *testing.T) {
	fixture := newASRFixture(t, "audio/wav", "asr-spoken.wav", asrSpokenWAV)
	for _, testCase := range []struct {
		name    string
		formats []document.RenditionFormatCapability
	}{
		{name: "missing MP3", formats: fixture.descriptor.SupportedFormats[:1]},
		{name: "unqualified OGG", formats: append(fixture.descriptor.SupportedFormats,
			document.RenditionFormatCapability{MediaFamily: "audio", MediaType: "audio/ogg", InputKind: document.RenditionInputOriginalFile})},
		{name: "non-audio", formats: []document.RenditionFormatCapability{
			{MediaFamily: "pdf", MediaType: "application/pdf", InputKind: document.RenditionInputOriginalFile},
		}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			descriptor := fixture.descriptor
			descriptor.SupportedFormats = testCase.formats
			descriptor.Fingerprint = ""
			descriptor, err := document.NewRenditionDescriptor(descriptor)
			require.NoError(t, err)
			_, err = NewASR(ASRProfile{
				Origin: "http://127.0.0.1", Descriptor: descriptor,
				MaxTranscriptChars: 100_000,
			}, nil, http.DefaultClient)
			require.ErrorContains(t, err, "qualified deployment")
		})
	}
}

func TestDoclingASRClientResponseSchemaVersions(t *testing.T) {
	for _, testCase := range []struct {
		name, version string
		untimed       bool
		wantErr       []string
	}{
		{name: "1.11.0", version: "1.11.0"},
		{name: "1.12.0", version: "1.12.0"},
		{name: "1.13.0", version: "1.13.0"},
		{name: "1.13.0 untimed cue", version: "1.13.0", untimed: true, wantErr: []string{"timing_unavailable"}},
		{name: "unknown", version: "1.14.0", wantErr: []string{`"1.14.0"`, "1.10.0, 1.11.0, 1.12.0, 1.13.0"}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newASRFixture(t, "audio/mpeg", "asr-spoken.mp3", asrSpokenMP3)
			server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				switch request.URL.Path {
				case convertPath:
					writeJSON(t, response, doclingTask("asr-mp3", "success"))
				case resultPath + "asr-mp3":
					result := asrResultResponse(t, fixture.metadata.Filename, fixture.metadata.SHA256, testCase.version, 3.08)
					if testCase.untimed {
						asrJSONContent(t, result)["texts"] = []any{map[string]any{"text": "untimed", "source": []any{
							map[string]any{"kind": "track", "start_time": nil, "end_time": nil}}}}
					}
					writeJSON(t, response, result)
				default:
					http.NotFound(response, request)
				}
			}))
			t.Cleanup(server.Close)

			client := newASRClient(t, server.URL, fixture.descriptor)
			result, err := document.RenderRendition(t.Context(), client, fixture.upload(), fixture.authorization)
			if testCase.wantErr != nil {
				providerErr, ok := errors.AsType[*document.RenditionProviderError](err)
				require.True(t, ok, "got %v", err)
				assert.Equal(t, document.RenditionErrorMalformedEvidence, providerErr.Code())
				for _, want := range testCase.wantErr {
					require.ErrorContains(t, providerErr.Unwrap(), want)
				}
				return
			}
			require.NoError(t, err)
			artifact, err := mediatranscript.Unmarshal(result.Artifacts[0].Payload)
			require.NoError(t, err)
			assert.Empty(t, artifact.ProviderVersion, "a newer schema is not the qualified 1.32.0 release")
		})
	}
}

func TestDoclingASRRejectsUnqualifiedAudioBeforeSubmission(t *testing.T) {
	for _, testCase := range []struct {
		name, mediaType, filename string
		source                    []byte
	}{
		{name: "malformed WAV", mediaType: "audio/wav", filename: "broken.wav", source: []byte("not a wave file")},
		{name: "container mismatch", mediaType: "audio/mpeg", filename: "mislabeled.mp3", source: asrSpokenWAV},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := newASRFixture(t, testCase.mediaType, testCase.filename, testCase.source)
			var requests int
			server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				requests++
				switch request.URL.Path {
				case convertPath:
					writeJSON(t, response, doclingTask("unqualified", "success"))
				case resultPath + "unqualified":
					writeJSON(t, response, asrResultResponse(t, fixture.metadata.Filename, fixture.metadata.SHA256, "1.10.0", 1))
				default:
					http.NotFound(response, request)
				}
			}))
			t.Cleanup(server.Close)

			client := newASRClient(t, server.URL, fixture.descriptor)
			_, err := document.RenderRendition(t.Context(), client, fixture.upload(), fixture.authorization)
			require.Error(t, err)
			assert.Zero(t, requests)
		})
	}
}

type asrFixture struct {
	fixture

	capability document.UploadCapability
}

type asrTestUpload struct {
	document.AuthorizedUpload

	capability document.UploadCapability
}

func (upload *asrTestUpload) CapabilityProof() document.UploadCapability { return upload.capability }

func (fixture asrFixture) upload() document.AuthorizedUpload {
	return &asrTestUpload{AuthorizedUpload: fixture.fixture.upload(), capability: fixture.capability}
}

func newASRFixture(t *testing.T, mediaType, filename string, source []byte, overrides ...document.RenditionDescriptor) asrFixture {
	t.Helper()
	return newASRFixtureWithOptions(t, mediaType, filename, source,
		mediaType == "audio/mp4", mediaType == "video/mp4", mediaType == "video/quicktime", overrides...)
}

func newASRFixtureWithOptions(t *testing.T, mediaType, filename string, source []byte, allowM4A, allowMP4, allowMOV bool, overrides ...document.RenditionDescriptor) asrFixture {
	t.Helper()
	policyFingerprint, err := ASRPolicyFingerprint(100_000)
	if allowMOV {
		policyFingerprint, err = ASRQuickTimePolicyFingerprint(100_000)
	} else if allowMP4 {
		policyFingerprint, err = ASRVideoPolicyFingerprint(100_000)
	} else if allowM4A {
		policyFingerprint, err = ASRM4APolicyFingerprint(100_000)
	}
	require.NoError(t, err)
	formats := []document.RenditionFormatCapability{
		{MediaFamily: "audio", MediaType: "audio/mpeg", InputKind: document.RenditionInputOriginalFile},
		{MediaFamily: "audio", MediaType: "audio/wav", InputKind: document.RenditionInputOriginalFile},
	}
	if allowM4A || allowMP4 || allowMOV {
		formats = append(formats, document.RenditionFormatCapability{MediaFamily: "audio", MediaType: "audio/mp4", InputKind: document.RenditionInputOriginalFile})
	}
	if allowMP4 || allowMOV {
		formats = append(formats, document.RenditionFormatCapability{MediaFamily: "video", MediaType: "video/mp4", InputKind: document.RenditionInputOriginalFile})
	}
	if allowMOV {
		formats = append(formats, document.RenditionFormatCapability{MediaFamily: "video", MediaType: "video/quicktime", InputKind: document.RenditionInputOriginalFile})
	}
	family := "audio"
	if strings.HasPrefix(mediaType, "video/") {
		family = "video"
	}
	descriptor, err := document.NewRenditionDescriptor(document.RenditionDescriptor{
		ID: "docling.serve-v1", ContractVersion: document.RenditionProviderContractVersion,
		PolicyFingerprint: policyFingerprint,
		TrustBoundary:     document.RenditionTrustOperatorNetwork,
		SupportedFormats:  formats,
		ReturnsStructured: true,
		ArtifactRoles:     []document.EvidenceArtifactRole{document.EvidenceArtifactTranscript},
	})
	require.NoError(t, err)
	maxSourceBytes, maxDurationMS := int64(1<<20), int64(10_000)
	if strings.HasPrefix(mediaType, "video/") {
		maxSourceBytes = max(maxSourceBytes, int64(len(source)))
		maxDurationMS = (24 * time.Hour).Milliseconds()
	}
	if len(overrides) > 0 {
		descriptor = overrides[0]
		maxSourceBytes = max(maxSourceBytes, int64(len(source)))
		maxDurationMS = (24 * time.Hour).Milliseconds()
	}
	digest := sha256.Sum256(source)
	metadata := document.AuthorizedUploadMetadata{
		Filename: filename, MediaFamily: family, MediaType: mediaType,
		ByteLength: int64(len(source)), SHA256: hex.EncodeToString(digest[:]),
		CapabilityRecordChecksum: "2222222222222222222222222222222222222222222222222222222222222222",
		ProviderMetadataChecksum: "3333333333333333333333333333333333333333333333333333333333333333",
		InputKind:                document.RenditionInputOriginalFile,
	}
	record, err := media.InspectCapability(t.Context(), bytes.NewReader(source), media.InspectionPolicy{
		Filename: filename, DeclaredMediaType: mediaType,
		ExpectedBytes: metadata.ByteLength, ExpectedSHA256: metadata.SHA256,
		DescriptorFingerprint: descriptor.Fingerprint,
		ProfileFingerprint:    strings.Repeat("5", 64), DisclosureFingerprint: strings.Repeat("6", 64),
		InputKind:           document.RenditionInputOriginalFile,
		VideoAudioTrack:     mediaType == "video/mp4",
		QuickTimeAudioTrack: mediaType == "video/quicktime",
		MaxSourceBytes:      maxSourceBytes, MaxExpandedBytes: 1, MaxEntryBytes: 1 << 20, MaxEntries: 100_000,
		MaxNestingDepth: 1, MaxTextLines: 1, MaxCharacters: 1, MaxRecords: 1, MaxPages: 1,
		MaxSlides: 1, MaxSheets: 1, MaxCells: 1, MaxSpineItems: 1, MaxResources: 1,
		MaxDurationMS: maxDurationMS,
	})
	require.NoError(t, err)
	metadata.CapabilityRecordChecksum = record.Checksum
	started := time.Now().UTC().Add(-time.Minute)
	return asrFixture{capability: record.UploadCapability(), descriptor: descriptor, metadata: metadata, source: source, authorization: document.RenditionAuthorization{
		ProviderID: descriptor.ID, DescriptorFingerprint: descriptor.Fingerprint,
		PolicyFingerprint:           descriptor.PolicyFingerprint,
		RenditionRequestFingerprint: "4444444444444444444444444444444444444444444444444444444444444444",
		SourceSHA256:                metadata.SHA256, SourceBytes: metadata.ByteLength,
		CapabilityRecordChecksum: metadata.CapabilityRecordChecksum,
		ProviderMetadataChecksum: metadata.ProviderMetadataChecksum,
		MediaFamily:              family, MediaType: mediaType, InputKind: document.RenditionInputOriginalFile,
		DiscloseFilename:     true,
		AllowedArtifactRoles: []document.EvidenceArtifactRole{document.EvidenceArtifactTranscript},
		MaxArtifactBytes:     mediatranscript.MaxArtifactBytes, MaxArtifacts: 1,
		MaxTotalResultBytes: mediatranscript.MaxArtifactBytes * 2,
		AuthorizedAt:        started.Format("2006-01-02T15:04:05.000000000Z"),
		ExpiresAt:           started.Add(10 * time.Minute).Format("2006-01-02T15:04:05.000000000Z"),
	}}
}

func newASRClient(t *testing.T, origin string, descriptor document.RenditionDescriptor) *ASRClient {
	t.Helper()
	client, err := NewASR(ASRProfile{
		Origin: origin, Descriptor: descriptor,
		RequestTimeout: time.Second, TotalTimeout: 2 * time.Second,
		MaxPollAttempts:  4,
		MaxResponseBytes: 1 << 20, MaxDocumentBytes: 1 << 20,
		MaxTranscriptChars: 100_000, AllowM4A: len(descriptor.SupportedFormats) == 3, AllowMP4: len(descriptor.SupportedFormats) == 4, AllowMOV: len(descriptor.SupportedFormats) == 5,
	}, nil, http.DefaultClient)
	require.NoError(t, err)
	return client
}

func assertDoclingASRSubmission(
	t *testing.T, request *http.Request, metadata document.AuthorizedUploadMetadata, source []byte,
) {
	t.Helper()
	mediaType, params, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	require.NoError(t, err)
	require.Equal(t, "multipart/form-data", mediaType)
	reader := multipart.NewReader(request.Body, params["boundary"])
	file, err := reader.NextPart()
	require.NoError(t, err)
	assert.Equal(t, "files", file.FormName())
	assert.Equal(t, metadata.Filename, file.FileName())
	assert.Equal(t, metadata.MediaType, file.Header.Get("Content-Type"))
	gotSource, err := io.ReadAll(file)
	require.NoError(t, err)
	assert.Equal(t, source, gotSource)
	fields := make(map[string][]string)
	for {
		part, partErr := reader.NextPart()
		if errors.Is(partErr, io.EOF) {
			break
		}
		require.NoError(t, partErr)
		value, readErr := io.ReadAll(part)
		require.NoError(t, readErr)
		fields[part.FormName()] = append(fields[part.FormName()], string(value))
	}
	fromFormat := "audio"
	if metadata.MediaFamily == "video" {
		fromFormat = "video"
	}
	assert.Equal(t, map[string][]string{
		"from_formats": {fromFormat}, "to_formats": {"json"}, "target_type": {"inbody"},
	}, fields)
	assert.NotContains(t, fields, "pipeline")
	assert.NotContains(t, fields, "asr_model")
}

// asrResultResponse records the upload's origin hash as Docling's VideoPipeline does.
func asrResultResponse(tb testing.TB, filename, sourceSHA256, schemaVersion string, end float64) map[string]any {
	tb.Helper()
	binaryHash, err := strconv.ParseUint(sourceSHA256[48:], 16, 64)
	require.NoError(tb, err)
	return map[string]any{
		"status": "success", "errors": []string{},
		"document": map[string]any{
			"filename": filename, "md_content": nil,
			"json_content": map[string]any{
				"schema_name": "DoclingDocument", "version": schemaVersion,
				"origin": map[string]any{"filename": filename, "binary_hash": binaryHash},
				"pages":  map[string]any{},
				"texts": []any{map[string]any{
					"text": "Telescope delivery arrives Friday at 3.",
					"source": []any{map[string]any{
						"kind": "track", "start_time": 0.0, "end_time": end,
						"identifier": nil, "voice": nil,
					}},
				}},
			},
		},
	}
}

func TestDoclingASRM4APolicyIsSeparate(t *testing.T) {
	old, err := ASRPolicyFingerprint(100_000)
	require.NoError(t, err)
	current, err := ASRM4APolicyFingerprint(100_000)
	require.NoError(t, err)
	require.NotEqual(t, old, current, "M4A authority must not reuse WAV/MP3 consent")
	fixture := newASRFixture(t, "audio/mp4", "synthetic.m4a", mediatest.AACM4A())
	descriptor := fixture.descriptor
	descriptor.PolicyFingerprint = old
	descriptor.Fingerprint = ""
	descriptor, err = document.NewRenditionDescriptor(descriptor)
	require.NoError(t, err)
	_, err = NewASR(ASRProfile{Origin: "http://127.0.0.1", Descriptor: descriptor, MaxTranscriptChars: 100_000, AllowM4A: true}, nil, http.DefaultClient)
	require.Error(t, err, "v1 policy must not authorize M4A")
	_, err = NewASR(ASRProfile{Origin: "http://127.0.0.1", Descriptor: fixture.descriptor, MaxTranscriptChars: 100_000, AllowM4A: false}, nil, http.DefaultClient)
	require.Error(t, err, "v1 client must not accept an M4A-capable descriptor")
}

// asrAssertType is a checked type assertion for synthetic provider responses.
func asrAssertType[T any](tb testing.TB, value any) T {
	tb.Helper()
	typed, ok := value.(T)
	require.True(tb, ok)
	return typed
}

// asrJSONContent returns the mutable Docling document body of a synthetic result.
func asrJSONContent(tb testing.TB, result map[string]any) map[string]any {
	tb.Helper()
	return asrAssertType[map[string]any](tb, asrAssertType[map[string]any](tb, result["document"])["json_content"])
}

func TestDoclingASRVideoPolicyAndResponseBounds(t *testing.T) {
	v1, err := ASRPolicyFingerprint(100_000)
	require.NoError(t, err)
	v2, err := ASRM4APolicyFingerprint(100_000)
	require.NoError(t, err)
	v3, err := ASRVideoPolicyFingerprint(100_000)
	require.NoError(t, err)
	require.NotEqual(t, v1, v3)
	require.NotEqual(t, v2, v3)
	fixture := newASRFixture(t, "video/mp4", "synthetic.mp4", mediatest.H264AACMP4())
	require.NotEqual(t, ASRDisclosureFingerprint(fixture.descriptor, "http://127.0.0.1", strings.Repeat("2", 64)),
		ASRVideoDisclosureFingerprint(fixture.descriptor, "http://127.0.0.1", strings.Repeat("2", 64)))
	require.NotEqual(t, ASRM4ADisclosureFingerprint(fixture.descriptor, "http://127.0.0.1", strings.Repeat("2", 64)),
		ASRVideoDisclosureFingerprint(fixture.descriptor, "http://127.0.0.1", strings.Repeat("2", 64)))
	_, err = NewASR(ASRProfile{Origin: "http://127.0.0.1", Descriptor: fixture.descriptor,
		MaxTranscriptChars: 100_000, AllowM4A: true}, nil, http.DefaultClient)
	require.Error(t, err, "v2 must not authorize video")
	workerDescriptor, err := WorkerASRDescriptor(100_000)
	require.NoError(t, err)
	validWorker := ASRProfile{Profile: workerProfile("http://127.0.0.1", workerDescriptor), MaxTranscriptChars: 100_000}
	_, err = NewWorkerASR(validWorker, testSecrets{"worker": "synthetic-worker-key"}, http.DefaultClient)
	require.NoError(t, err)
	validWorker.AllowMP4 = true
	_, err = NewWorkerASR(validWorker, testSecrets{"worker": "synthetic-worker-key"}, http.DefaultClient)
	require.ErrorContains(t, err, "qualified deployment", "worker ASR must not authorize video")
	for _, frameBytes := range []int{128 << 10, 2 << 20} {
		t.Run(strconv.Itoa(frameBytes), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == convertPath {
					writeJSON(t, w, doclingTask("video", "success"))
					return
				}
				result := asrResultResponse(t, fixture.metadata.Filename, fixture.metadata.SHA256, "1.10.0", 2.42)
				body := asrJSONContent(t, result)
				body["pictures"] = []any{map[string]any{"image": strings.Repeat("A", frameBytes)}}
				w.Header().Set("Content-Type", "application/json")
				// The client abandons an oversized body, so the write may fail.
				_ = json.NewEncoder(w).Encode(result)
			}))
			t.Cleanup(server.Close)
			client := newASRClient(t, server.URL, fixture.descriptor)
			result, err := document.RenderRendition(t.Context(), client, fixture.upload(), fixture.authorization)
			if frameBytes > 1<<20 {
				require.Error(t, err)
				require.Empty(t, result.Artifacts)
			} else {
				require.NoError(t, err)
				require.Len(t, result.Evidence.Units, 1, "only texts become transcript segments")
			}
		})
	}
}

func TestDoclingASRExistingPolicyIdentity(t *testing.T) {
	v1, err := ASRPolicyFingerprint(100_000)
	require.NoError(t, err)
	require.Equal(t, "4ba382a79b92197618690ece585479aba1b499cacfc4028a65c4a7b2c830f7d6", v1)
	v2, err := ASRM4APolicyFingerprint(100_000)
	require.NoError(t, err)
	require.Equal(t, "c83aebb1a1fb7617db0aca97216df3234d8ce3e9676dcb6f46179456b283adde", v2)
}

func TestDoclingASRVideoPreservesTrackSegments(t *testing.T) {
	fixture := newASRFixture(t, "video/mp4", "synthetic.mp4", mediatest.H264AACMP4())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == convertPath {
			writeJSON(t, w, doclingTask("video", "success"))
			return
		}
		result := asrResultResponse(t, fixture.metadata.Filename, fixture.metadata.SHA256, "1.10.0", 1.0001)
		body := asrJSONContent(t, result)
		body["texts"] = append(asrAssertType[[]any](t, body["texts"]), map[string]any{
			"text": "second cue", "source": []any{map[string]any{"kind": "track", "start_time": 0.75, "end_time": 2.0}}})
		writeJSON(t, w, result)
	}))
	t.Cleanup(server.Close)
	client := newASRClient(t, server.URL, fixture.descriptor)
	result, err := document.RenderRendition(t.Context(), client, fixture.upload(), fixture.authorization)
	require.NoError(t, err)
	require.Equal(t, "video", result.Evidence.Family)
	artifact, err := mediatranscript.Unmarshal(result.Artifacts[0].Payload)
	require.NoError(t, err)
	require.Len(t, artifact.Segments, 2)
	require.EqualValues(t, 1001, artifact.Segments[0].EndMS)
	require.EqualValues(t, 750, artifact.Segments[1].StartMS)
	require.EqualValues(t, 2000, artifact.Segments[1].EndMS)
}

func TestDoclingASRVideoRejectsVisualOnlyCapability(t *testing.T) {
	fixture := newASRFixture(t, "video/mp4", "synthetic.mp4", mediatest.H264AACMP4())
	record, err := media.InspectCapability(t.Context(), bytes.NewReader(fixture.source), media.InspectionPolicy{
		Filename: fixture.metadata.Filename, DeclaredMediaType: fixture.metadata.MediaType,
		ExpectedBytes: fixture.metadata.ByteLength, ExpectedSHA256: fixture.metadata.SHA256,
		DescriptorFingerprint: fixture.descriptor.Fingerprint, ProfileFingerprint: strings.Repeat("5", 64), DisclosureFingerprint: strings.Repeat("6", 64),
		InputKind: document.RenditionInputOriginalFile, MaxSourceBytes: 1 << 20, MaxExpandedBytes: 1, MaxEntryBytes: 1 << 20,
		MaxEntries: 100000, MaxNestingDepth: 1, MaxTextLines: 1, MaxCharacters: 1, MaxRecords: 1, MaxPages: 1,
		MaxSlides: 1, MaxSheets: 1, MaxCells: 1, MaxSpineItems: 1, MaxResources: 1,
		MaxPixels: 1 << 20, MaxFrames: 1000, MaxDurationMS: 10000,
	})
	require.NoError(t, err)
	require.True(t, record.Eligible, record.Reason)
	fixture.capability = record.UploadCapability()
	fixture.metadata.CapabilityRecordChecksum, fixture.authorization.CapabilityRecordChecksum = record.Checksum, record.Checksum
	var submissions int
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { submissions++ }))
	t.Cleanup(server.Close)
	client := newASRClient(t, server.URL, fixture.descriptor)
	_, err = document.RenderRendition(t.Context(), client, fixture.upload(), fixture.authorization)
	require.Error(t, err)
	require.Zero(t, submissions, "a video capability without sound proof must never be uploaded")
	providerErr, ok := errors.AsType[*document.RenditionProviderError](err)
	require.True(t, ok)
	require.ErrorContains(t, providerErr.Unwrap(), "Docling ASR video sound-track capability does not match the upload")
}

func TestDoclingASRQuickTimeUploadAndTiming(t *testing.T) {
	fixture := newASRFixture(t, "video/quicktime", "synthetic.mov", mediatest.H264AACMOV())
	v3 := newASRFixture(t, "video/mp4", "synthetic.mp4", mediatest.H264AACMP4())
	require.NotEqual(t, v3.descriptor.PolicyFingerprint, fixture.descriptor.PolicyFingerprint)
	_, err := NewASR(ASRProfile{Origin: "http://127.0.0.1", Descriptor: fixture.descriptor,
		MaxTranscriptChars: 100_000, AllowMP4: true}, nil, http.DefaultClient)
	require.ErrorContains(t, err, "does not match the qualified deployment")

	fixture.authorization.DiscloseFilename = false
	sent := fixture.metadata
	sent.Filename = "document.mov"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == convertPath {
			assertDoclingASRSubmission(t, r, sent, fixture.source)
			writeJSON(t, w, doclingTask("quicktime", "success"))
			return
		}
		result := asrResultResponse(t, sent.Filename, fixture.metadata.SHA256, "1.10.0", 0.625)
		asrAssertType[map[string]any](t, asrJSONContent(t, result)["origin"])["mimetype"] = sent.MediaType
		writeJSON(t, w, result)
	}))
	t.Cleanup(server.Close)
	client := newASRClient(t, server.URL, fixture.descriptor)
	result, err := document.RenderRendition(t.Context(), client, fixture.upload(), fixture.authorization)
	require.NoError(t, err)
	require.Equal(t, "video", result.Evidence.Family)
	require.Len(t, result.Artifacts, 1)
	artifact, err := mediatranscript.Unmarshal(result.Artifacts[0].Payload)
	require.NoError(t, err)
	require.Empty(t, artifact.ProviderVersion)
	require.Len(t, artifact.Segments, 1)
	require.EqualValues(t, 625, artifact.Segments[0].EndMS)
}

func TestDoclingASRRejectsDelayedMP4SoundBeforeUpload(t *testing.T) {
	for name, edits := range map[string][]mediatest.SoundEdit{
		"empty edit":     {{Duration: 1979, MediaTime: -1}, {Duration: 1000, MediaTime: 1024}},
		"delayed media":  {{Duration: 1000, MediaTime: 94976}},
		"multiple edits": {{Duration: 500, MediaTime: 1024}, {Duration: 500, MediaTime: 24000}},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newASRFixture(t, "video/mp4", "synthetic.mp4", mediatest.M4AWithSoundEdits("mp4a", edits...))
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				http.NotFound(response, nil)
			}))
			t.Cleanup(server.Close)
			client := newASRClient(t, server.URL, fixture.descriptor)
			_, err := document.RenderRendition(t.Context(), client, fixture.upload(), fixture.authorization)
			require.Error(t, err)
			require.Zero(t, calls.Load())
			providerErr, ok := errors.AsType[*document.RenditionProviderError](err)
			require.True(t, ok)
			assert.Equal(t, document.RenditionErrorPolicyRejected, providerErr.Code())
		})
	}
	fixture := newASRFixture(t, "video/mp4", "synthetic.mp4", mediatest.M4AWithSoundEdits("mp4a", mediatest.SoundEdit{Duration: 1000, MediaTime: 2112}))
	facts, local := fixture.capability.Facts()
	require.True(t, local && facts.VideoAudioTrack, "ordinary AAC priming stays eligible")
}

func TestDoclingASRM4AClientRejectsVideoUploadBeforeSubmission(t *testing.T) {
	v2 := newASRFixture(t, "audio/mp4", "synthetic.m4a", mediatest.AACM4A())
	// Bind the video's local capability proof and authorization to the v2
	// descriptor so every identity check matches and only the format gate rejects it.
	video := newASRFixture(t, "video/mp4", "synthetic.mp4", mediatest.H264AACMP4(), v2.descriptor)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.NotFound(response, nil)
	}))
	t.Cleanup(server.Close)
	client := newASRClient(t, server.URL, v2.descriptor)
	_, err := client.Render(t.Context(), video.upload(), video.authorization)
	require.Error(t, err)
	require.Zero(t, calls.Load())
	providerErr, ok := errors.AsType[*document.RenditionProviderError](err)
	require.True(t, ok)
	assert.Equal(t, document.RenditionErrorPolicyRejected, providerErr.Code())
	require.ErrorContains(t, providerErr.Unwrap(), "Docling ASR video sound-track capability does not match the upload")
}

// A video result must name the exact upload: filenames repeat, so only
// Docling's origin hash binds the transcript to the authorized bytes.
func TestDoclingASRVideoRequiresUploadOriginHash(t *testing.T) {
	fixture := newASRFixture(t, "video/mp4", "synthetic.mp4", mediatest.H264AACMP4())
	matching, err := strconv.ParseUint(fixture.metadata.SHA256[48:], 16, 64)
	require.NoError(t, err)
	for name, testCase := range map[string]struct {
		edit   func(origin map[string]any)
		accept bool
	}{
		"matching":  {edit: func(map[string]any) {}, accept: true},
		"different": {edit: func(origin map[string]any) { origin["binary_hash"] = matching ^ 1 }},
		"absent":    {edit: func(origin map[string]any) { delete(origin, "binary_hash") }},
		"null":      {edit: func(origin map[string]any) { origin["binary_hash"] = nil }},
		"string":    {edit: func(origin map[string]any) { origin["binary_hash"] = strconv.FormatUint(matching, 10) }},
		"negative":  {edit: func(origin map[string]any) { origin["binary_hash"] = -1 }},
		"fraction":  {edit: func(origin map[string]any) { origin["binary_hash"] = 1.5 }},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == convertPath {
					writeJSON(t, w, doclingTask("video", "success"))
					return
				}
				result := asrResultResponse(t, fixture.metadata.Filename, fixture.metadata.SHA256, "1.10.0", 2.42)
				testCase.edit(asrAssertType[map[string]any](t, asrJSONContent(t, result)["origin"]))
				writeJSON(t, w, result)
			}))
			t.Cleanup(server.Close)
			client := newASRClient(t, server.URL, fixture.descriptor)
			result, err := document.RenderRendition(t.Context(), client, fixture.upload(), fixture.authorization)
			if testCase.accept {
				require.NoError(t, err)
				require.Len(t, result.Artifacts, 1)
				return
			}
			require.Error(t, err)
			require.Empty(t, result.Artifacts)
			providerErr, ok := errors.AsType[*document.RenditionProviderError](err)
			require.True(t, ok)
			assert.Equal(t, document.RenditionErrorPolicyRejected, providerErr.Code())
		})
	}
}

func TestDoclingASROriginHashUsesUnsignedLowBits(t *testing.T) {
	sha := strings.Repeat("0", 48) + "ffffffffffffff01"
	require.NoError(t, requireOriginBinaryHash([]byte(`{"origin":{"binary_hash":18446744073709551361}}`), sha))
	for _, raw := range []string{
		`{"origin":{"binary_hash":-255}}`,
		`{"origin":{"binary_hash":18446744073709551617}}`,
		`{"origin":{"binary_hash":1.8446744073709552e19}}`,
		`{"origin":null}`,
		`{}`,
	} {
		require.Error(t, requireOriginBinaryHash([]byte(raw), sha), raw)
	}
}
