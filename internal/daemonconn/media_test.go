package daemonconn

import (
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"uuid"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/api"
)

func TestMediaClientEscapesMultipartFilenames(t *testing.T) {
	for _, test := range []struct{ filename, want string }{
		{`call"quoted.txt`, `call"quoted.txt`},
		{`call\"quoted.txt`, `call\"quoted.txt`},
		{"call\r\nline.txt", "call%0D%0Aline.txt"},
	} {
		t.Run(test.filename, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reader, err := r.MultipartReader()
				if err != nil {
					http.Error(w, err.Error(), http.StatusUnprocessableEntity)
					return
				}
				if _, err := reader.NextPart(); err != nil { // Metadata precedes the file.
					http.Error(w, err.Error(), http.StatusUnprocessableEntity)
					return
				}
				file, err := reader.NextPart()
				if err != nil {
					http.Error(w, err.Error(), http.StatusUnprocessableEntity)
					return
				}
				_, params, err := mime.ParseMediaType(file.Header.Get("Content-Disposition"))
				if err != nil || params["name"] != "file" || params["filename"] != test.want {
					t.Errorf("file disposition = %v, %v; want filename %q", params, err, test.want)
				}
				_, _ = w.Write([]byte(`{"vault_uid":"vault","source_id":"source","operation_id":"operation","operation_state":"succeeded"}`))
			}))
			t.Cleanup(server.Close)
			c := New(server.URL, "key")
			_, err := c.SubmitSuppliedMedia(t.Context(), api.MediaSuppliedMetadata{
				OperationID: "operation", Filename: test.filename, MediaType: "text/plain",
			}, strings.NewReader("synthetic"))
			require.NoError(t, err)
			_, err = c.ImportMediaArtifact(t.Context(), "source", api.MediaArtifactMetadata{
				OperationID: "operation", Filename: test.filename, MediaType: "text/plain",
			}, strings.NewReader("synthetic"))
			require.NoError(t, err)
		})
	}
}

func TestMediaClientRejectsDuplicateOrMismatchedIdentity(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/media/sources":
			_, _ = w.Write([]byte(`{"items":[{"source_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},{"source_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}],"total":2}`))
		default:
			_, _ = w.Write([]byte(`{"vault_uid":"00000000-0000-4000-8000-000000000001","source_id":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","operation_id":"00000000-0000-4000-8000-000000000001","operation_state":"succeeded","coverage_state":"unprocessed"}`))
		}
	}))
	t.Cleanup(server.Close)
	c := New(server.URL, "key")
	_, err := c.MediaSources(t.Context(), "", 10)
	require.ErrorContains(t, err, "duplicate")
	_, err = c.MediaStatus(t.Context(), "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	require.ErrorContains(t, err, "different source")
	_, err = c.MediaOperationReceipt(t.Context(), uuid.MustParse("00000000-0000-4000-8000-000000000002"))
	require.ErrorContains(t, err, "invalid media receipt identity")
}

func TestMediaClientAcceptsEarlyReplayResponse(t *testing.T) {
	var result api.MediaReceipt
	err := readMediaMultipartReceipt(api.MediaArtifactMetadata{
		OperationID: "operation", Filename: "file.txt", MediaType: "text/plain",
	}, "file.txt", "text/plain", strings.NewReader("synthetic"), &result,
		func(edit runtime.RequestEditorFn) (*http.Response, error) {
			req := &http.Request{Header: make(http.Header)}
			require.NoError(t, edit(t.Context(), req))
			require.NoError(t, req.Body.Close())
			return &http.Response{StatusCode: http.StatusOK,
				Body: io.NopCloser(strings.NewReader(
					`{"vault_uid":"vault","source_id":"source","operation_id":"operation","operation_state":"succeeded"}`,
				))}, nil
		})
	require.NoError(t, err)
	require.Equal(t, "source", result.SourceID)
}

func TestMediaTranscriptClientSendsTheCompleteTuple(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/media/sources/source/versions/source-version/transcript" ||
			r.URL.Query().Get("content_version_id") != "content" {
			t.Errorf("unexpected transcript request: %s %s", r.Method, r.URL.String())
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"contract_version":"media-transcript-read/v1","vault_uid":"vault","source_id":"source","source_version_id":"source-version","content_version_id":"content","source_sha256":"source-hash","evidence_state":"ready","coverage_state":"transcribed","operation_state":"succeeded","transcript":{"build_id":"build","origin":"supplied","supplied_input_id":"input","profile_fingerprint":"profile","evidence_checksum":"evidence","artifact_sha256":"artifact","speech_state":"partial","language":"en","units":[{"text":"cue","time_span":{"start_ms":0,"end_ms":1000}}]}}`))
	}))
	t.Cleanup(server.Close)
	result, err := New(server.URL, "key").MediaTranscript(t.Context(), "source", "source-version", "content")
	require.NoError(t, err)
	require.Equal(t, "ready", result.EvidenceState)
	require.NotNil(t, result.Transcript)
	require.Equal(t, &api.MediaTimeSpan{StartMS: 0, EndMS: 1000}, result.Transcript.Units[0].TimeSpan)
	require.Equal(t, "build", result.Transcript.BuildID)
	require.Equal(t, "input", result.Transcript.SuppliedInputID)
	require.Equal(t, "source-hash", result.SourceSHA256)
	require.Equal(t, "profile", result.Transcript.ProfileFingerprint)
	require.Equal(t, "evidence", result.Transcript.EvidenceChecksum)
	require.Equal(t, "artifact", result.Transcript.ArtifactSHA256)
	require.Equal(t, "partial", result.Transcript.SpeechState)
	require.Equal(t, "en", result.Transcript.Language)
}

func TestMediaTranscriptClientRejectsInconsistentBuildIdentity(t *testing.T) {
	for name, evidence := range map[string]string{
		"missing build":               `{"origin":"generated","profile_fingerprint":"profile","evidence_checksum":"evidence","speech_state":"complete","units":[]}`,
		"missing profile fingerprint": `{"build_id":"build","origin":"generated","evidence_checksum":"evidence","speech_state":"complete","units":[]}`,
		"missing evidence checksum":   `{"build_id":"build","origin":"generated","profile_fingerprint":"profile","speech_state":"complete","units":[]}`,
		"invalid speech state":        `{"build_id":"build","origin":"generated","profile_fingerprint":"profile","evidence_checksum":"evidence","speech_state":"unknown","units":[]}`,
		"supplied without input":      `{"build_id":"build","origin":"supplied","profile_fingerprint":"profile","evidence_checksum":"evidence","speech_state":"partial","units":[]}`,
		"generated with an input":     `{"build_id":"build","origin":"generated","supplied_input_id":"input","profile_fingerprint":"profile","evidence_checksum":"evidence","speech_state":"complete","units":[]}`,
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"contract_version":"media-transcript-read/v1","vault_uid":"vault","source_id":"source","source_version_id":"source-version","content_version_id":"content","evidence_state":"ready","coverage_state":"transcribed","operation_state":"succeeded","transcript":` + evidence + `}`))
			}))
			t.Cleanup(server.Close)
			_, err := New(server.URL, "key").MediaTranscript(t.Context(), "source", "source-version", "content")
			require.ErrorContains(t, err, "invalid ready media transcript")
		})
	}
}

func TestMediaTranscriptClientRejectsUnsupportedContract(t *testing.T) {
	for _, version := range []string{"", "media-transcript-read/v2"} {
		t.Run(version, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"contract_version":"` + version + `","vault_uid":"vault","source_id":"source","source_version_id":"source-version","content_version_id":"content","evidence_state":"pending","coverage_state":"pending","operation_state":"queued"}`))
			}))
			t.Cleanup(server.Close)
			_, err := New(server.URL, "key").MediaTranscript(t.Context(), "source", "source-version", "content")
			require.ErrorContains(t, err, "unsupported media transcript contract")
		})
	}
}
