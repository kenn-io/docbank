package daemonservertest

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/modelruntimetest"
)

const (
	DoclingAPIKey      = "synthetic-daemon-asr-key"
	DoclingProviderKey = "synthetic-provider-secret"
)

type daemonDoclingTask struct {
	filename string
	source   []byte
	fields   map[string][]string
}

type DoclingServer struct {
	server     *httptest.Server
	AllowM4A   bool
	AllowVideo bool

	mu                  sync.Mutex
	tasks               map[string]daemonDoclingTask
	ResultGate          chan struct{}
	ResultStarted       chan struct{}
	resultStartOnce     sync.Once
	ResultSchemaVersion string
	apiKey              string

	Requests       atomic.Int64
	AuthFailures   atomic.Int64
	Submissions    atomic.Int64
	Polls          atomic.Int64
	TransientPolls atomic.Int32
}

func NewDoclingServer(t *testing.T) *DoclingServer {
	t.Helper()
	provider := &DoclingServer{tasks: make(map[string]daemonDoclingTask), ResultStarted: make(chan struct{}),
		ResultSchemaVersion: "1.10.0", apiKey: DoclingProviderKey}
	provider.server = httptest.NewServer(provider)
	t.Cleanup(provider.server.Close)
	return provider
}

func (provider *DoclingServer) URL() string { return provider.server.URL }

func (provider *DoclingServer) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	provider.Requests.Add(1)
	if request.Header.Get("X-Api-Key") != provider.apiKey {
		provider.AuthFailures.Add(1)
		http.Error(response, "unauthorized", http.StatusUnauthorized)
		return
	}
	switch {
	case request.Method == http.MethodPost && request.URL.Path == "/v1/convert/file/async":
		provider.handleSubmit(response, request)
	case request.Method == http.MethodGet && strings.HasPrefix(request.URL.Path, "/v1/status/poll/"):
		provider.handlePoll(response, request)
	case request.Method == http.MethodGet && strings.HasPrefix(request.URL.Path, "/v1/result/"):
		provider.handleResult(response, request)
	default:
		http.NotFound(response, request)
	}
}

func (provider *DoclingServer) handleSubmit(response http.ResponseWriter, request *http.Request) {
	mediaType, params, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" {
		http.Error(response, "invalid content type", http.StatusBadRequest)
		return
	}
	reader := multipart.NewReader(request.Body, params["boundary"])
	file, err := reader.NextPart()
	if err != nil || file.FormName() != "files" {
		http.Error(response, "invalid file part", http.StatusBadRequest)
		return
	}
	source, err := io.ReadAll(file)
	if err != nil {
		http.Error(response, "invalid file", http.StatusBadRequest)
		return
	}
	fields := make(map[string][]string)
	for {
		part, partErr := reader.NextPart()
		if errors.Is(partErr, io.EOF) {
			break
		}
		if partErr != nil {
			http.Error(response, "invalid fields", http.StatusBadRequest)
			return
		}
		value, readErr := io.ReadAll(part)
		if readErr != nil {
			http.Error(response, "invalid field", http.StatusBadRequest)
			return
		}
		fields[part.FormName()] = append(fields[part.FormName()], string(value))
	}
	fromFormat := "audio"
	if provider.AllowVideo {
		fromFormat = "video"
	}
	if !equalDaemonASRFields(fields, fromFormat) {
		http.Error(response, "unexpected fields", http.StatusBadRequest)
		return
	}
	sequence := provider.Submissions.Add(1)
	taskID := fmt.Sprintf("task-%d", sequence)
	provider.mu.Lock()
	provider.tasks[taskID] = daemonDoclingTask{filename: file.FileName(), source: source, fields: fields}
	provider.mu.Unlock()
	status := "success"
	if provider.TransientPolls.Load() > 0 {
		status = "pending"
	}
	writeDaemonJSON(response, map[string]string{"task_id": taskID, "task_type": "convert", "task_status": status})
}

func (provider *DoclingServer) handlePoll(response http.ResponseWriter, request *http.Request) {
	provider.Polls.Add(1)
	if provider.TransientPolls.Load() > 0 && provider.TransientPolls.Add(-1) >= 0 {
		response.Header().Set("Retry-After", "0")
		response.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	taskID := strings.TrimPrefix(request.URL.Path, "/v1/status/poll/")
	provider.mu.Lock()
	_, ok := provider.tasks[taskID]
	provider.mu.Unlock()
	if !ok {
		http.NotFound(response, request)
		return
	}
	writeDaemonJSON(response, map[string]string{"task_id": taskID, "task_type": "convert", "task_status": "success"})
}

func (provider *DoclingServer) handleResult(response http.ResponseWriter, request *http.Request) {
	provider.resultStartOnce.Do(func() { close(provider.ResultStarted) })
	if provider.ResultGate != nil {
		select {
		case <-provider.ResultGate:
		case <-request.Context().Done():
			return
		}
	}
	taskID := strings.TrimPrefix(request.URL.Path, "/v1/result/")
	provider.mu.Lock()
	task, ok := provider.tasks[taskID]
	provider.mu.Unlock()
	if !ok {
		http.NotFound(response, request)
		return
	}
	writeDaemonJSON(response, daemonASRResult(task.filename, task.source, provider.ResultSchemaVersion))
}

func (provider *DoclingServer) SubmissionSource() []byte {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	for _, task := range provider.tasks {
		return append([]byte(nil), task.source...)
	}
	return nil
}

func equalDaemonASRFields(fields map[string][]string, fromFormat string) bool {
	want := map[string][]string{"from_formats": {fromFormat}, "to_formats": {"json"}, "target_type": {"inbody"}}
	if len(fields) != len(want) {
		return false
	}
	for key, values := range want {
		if !slicesEqual(values, fields[key]) {
			return false
		}
	}
	return true
}

func slicesEqual(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

// daemonASRResult records the upload's origin hash as Docling's VideoPipeline
// does: the low 64 bits of its SHA-256.
func daemonASRResult(filename string, source []byte, schemaVersion string) map[string]any {
	digest := sha256.Sum256(source)
	return map[string]any{
		"status": "success", "errors": []string{},
		"document": map[string]any{
			"filename": filename, "md_content": nil,
			"json_content": map[string]any{
				"schema_name": "DoclingDocument", "version": schemaVersion,
				"origin": map[string]any{"filename": filename, "binary_hash": binary.BigEndian.Uint64(digest[24:])},
				"pages":  map[string]any{},
				"texts": []any{map[string]any{
					"text":   "Telescope delivery arrives Friday at 3.",
					"source": []any{map[string]any{"kind": "track", "start_time": 0.0, "end_time": 0.005}},
				}},
			},
		},
	}
}

func writeDaemonJSON(response http.ResponseWriter, value any) {
	data, err := json.Marshal(value)
	if err != nil {
		http.Error(response, err.Error(), http.StatusInternalServerError)
		return
	}
	response.Header().Set("Content-Type", "application/json")
	_, _ = response.Write(data)
}

func StartDoclingASR(t *testing.T, provider *DoclingServer, secret string, withPlaintext bool, existingRoot ...string) (string, *daemonconn.Connection, func()) {
	t.Helper()
	root := t.TempDir()
	if len(existingRoot) != 0 {
		root = existingRoot[0]
	}
	cfg, _ := modelruntimetest.DoclingASRProcessingConfig(t, provider.URL())
	if provider.AllowM4A {
		modelruntimetest.EnableDaemonASRM4A(t, &cfg)
	}
	if provider.AllowVideo {
		modelruntimetest.EnableDaemonASRVideo(t, &cfg)
	}
	cfg.Server.APIKey = DoclingAPIKey
	asrProfile := cfg.RenditionProfiles["asr"]
	asrProfile.DiscloseFilename = true
	cfg.RenditionProfiles["asr"] = asrProfile
	if withPlaintext {
		plain := modelruntimetest.PlaintextProcessingConfig(strings.Repeat("0", 64))
		plaintextFingerprint, err := modelruntimetest.PlaintextFingerprint()
		require.NoError(t, err)
		plaintextProfile := plain.RenditionProfiles["plaintext"]
		plaintextProfile.DescriptorFingerprint = plaintextFingerprint
		cfg.RenditionProfiles["plaintext"] = plaintextProfile
		cfg.ProcessingProfiles["private-text"] = plain.ProcessingProfiles["private-text"]
	}
	require.NoError(t, cfg.Validate())
	require.NoError(t, modelruntimetest.WriteDaemonASRConfig(root, cfg))
	t.Setenv("DOCBANK_TEST_DOCLING_KEY", secret)
	t.Setenv("DOCBANK_HOME", root)
	stop := Start(t)
	record := WaitFor(t, root)
	daemon := daemonconn.New("http://"+record.Address, cfg.Server.APIKey)
	t.Cleanup(func() { require.NoError(t, daemon.Close()) })
	return root, daemon, stop
}

// WaitForStop checks that a daemon stopped by Start's stop removed
// its runtime record, which it does before Serve returns.
func WaitForStop(t *testing.T, root string) {
	t.Helper()
	records, err := daemonconn.RuntimeStore(root).List()
	require.NoError(t, err)
	require.Empty(t, records)
}

// SettledMediaStatus waits until the daemon serving DOCBANK_HOME has no
// background work it can do now, then reads the media status once.
func SettledMediaStatus(t *testing.T, daemon *daemonconn.Connection, sourceID string) api.MediaReceipt {
	t.Helper()
	Settle(t)
	status, err := daemon.MediaStatus(t.Context(), sourceID)
	require.NoError(t, err)
	return status
}

// SettledProcessingStatus is SettledMediaStatus for a processing job.
func SettledProcessingStatus(t *testing.T, daemon *daemonconn.Connection, jobID string) api.ProcessingStatus {
	t.Helper()
	Settle(t)
	status, err := daemon.ProcessingStatus(t.Context(), jobID)
	require.NoError(t, err)
	return status
}
