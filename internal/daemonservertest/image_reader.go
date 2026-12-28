package daemonservertest

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/v2"
	"image"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/glmocr"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/modelruntimetest"
)

const ImageReaderKey = "synthetic-app-access"

// ReaderServer is a fake chat endpoint that answers every photo with word.
type ReaderServer struct {
	*httptest.Server

	FailPages   atomic.Int64
	Photos      atomic.Int64
	Token       atomic.Value
	Down        atomic.Bool
	OnProbe     func()
	OnPage      func()
	OnPhoto     func()
	OnDown      func()
	Mu          sync.Mutex
	Pages       [][]byte
	PageReplies map[[32]byte]string
}

func NewReaderServer(t *testing.T, token, word string) *ReaderServer {
	t.Helper()
	reader := &ReaderServer{}
	reader.Token.Store(token)
	reader.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if reader.Down.Load() {
			if reader.OnDown != nil {
				reader.OnDown()
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		token, ok := reader.Token.Load().(string)
		if !assert.True(t, ok) {
			return
		}
		assert.Equal(t, "Bearer "+token, r.Header.Get("Authorization"))
		body, err := io.ReadAll(r.Body)
		if !assert.NoError(t, err) {
			return
		}
		answer := `{"caption":"A page.","tags":["page"],"visible_text":"` + word + `"}`
		if mediatest.IsVisionProbe(body) {
			if reader.OnProbe != nil {
				reader.OnProbe()
			}
			answer = "red,blue"
		} else {
			reader.Photos.Add(1)
			plain := bytes.Contains(body, []byte(glmocr.LlamaPrompt))
			if plain || bytes.Contains(body, []byte("Transcribe the visible text")) {
				if reader.OnPage != nil {
					reader.OnPage()
				}
				if reader.FailPages.Add(-1) >= 0 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				var request struct {
					Messages []struct {
						Content []struct {
							ImageURL *struct {
								URL string `json:"url"`
							} `json:"image_url"`
						} `json:"content"`
					} `json:"messages"`
				}
				if !assert.NoError(t, json.Unmarshal(body, &request)) {
					return
				}
				for _, part := range request.Messages[0].Content {
					if part.ImageURL == nil {
						continue
					}
					data, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(part.ImageURL.URL, "data:image/jpeg;base64,"))
					if !assert.NoError(t, err) {
						return
					}
					_, format, err := image.DecodeConfig(bytes.NewReader(data))
					assert.NoError(t, err)
					assert.Equal(t, "jpeg", format)
					reader.Mu.Lock()
					reader.Pages = append(reader.Pages, data)
					pageCount := len(reader.Pages)
					pageReply, known := reader.PageReplies[sha256.Sum256(data)]
					if reader.PageReplies != nil {
						assert.True(t, known, "unexpected page image")
					}
					reader.Mu.Unlock()
					if known {
						answer = pageReply
					} else if plain {
						answer = word
						if pageCount == 1 {
							answer = "first page"
						}
					} else if pageCount == 1 {
						answer = `{"text":"first page"}`
					} else {
						answer = `{"text":"` + word + `"}`
					}
				}
			} else {
				assertSmallImage(t, body)
				if reader.OnPhoto != nil {
					reader.OnPhoto()
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(mediatest.VisionCompletion(answer))
	}))
	t.Cleanup(reader.Close)
	return reader
}

// assertSmallImage checks that the request carries one JPEG no longer than 512 pixels on a side.
func assertSmallImage(t *testing.T, body []byte) {
	t.Helper()
	var request struct {
		Messages []struct {
			Content []struct {
				ImageURL *struct {
					URL string `json:"url"`
				} `json:"image_url"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &request); !assert.NoError(t, err) {
		return
	}
	if !assert.NotEmpty(t, request.Messages) {
		return
	}
	images := 0
	for _, part := range request.Messages[0].Content {
		if part.ImageURL == nil {
			continue
		}
		images++
		data, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(part.ImageURL.URL, "data:image/jpeg;base64,"))
		if assert.NoError(t, err) {
			size, format, err := image.DecodeConfig(bytes.NewReader(data))
			if assert.NoError(t, err) {
				assert.Equal(t, "jpeg", format)
				assert.LessOrEqual(t, max(size.Width, size.Height), 512)
			}
		}
	}
	assert.Equal(t, 1, images)
}

func ManagedReaderTable(endpoint, model string) config.ImageReaderConfig {
	return config.ImageReaderConfig{Manager: "Example", Provider: "Synthetic", Model: model,
		Endpoint: endpoint, CredentialEnv: "DOCBANK_TEST_IMAGE_READER_KEY"}
}

// StartImageReader serves a daemon whose config.toml holds cfg and the managed reader table.
func StartImageReader(t *testing.T, cfg config.Config, reader config.ImageReaderConfig) (stop func(), daemon *daemonconn.Connection) {
	t.Helper()
	return StartImageReaderAt(t, t.TempDir(), cfg, reader)
}

func StartImageReaderAt(t *testing.T, root string, cfg config.Config, reader config.ImageReaderConfig) (stop func(), daemon *daemonconn.Connection) {
	t.Helper()
	cfg.Server.APIKey = "synthetic-reader-daemon-key"
	require.NoError(t, modelruntimetest.WriteDaemonASRConfig(root, cfg))
	file, err := os.OpenFile(filepath.Join(root, "config.toml"), os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = file.WriteString("\n[image_reader]\nmanager = \"" + reader.Manager + "\"\nprovider = \"" + reader.Provider +
		"\"\nmodel = \"" + reader.Model + "\"\nendpoint = \"" + reader.Endpoint + "\"\ncredential_env = \"" + reader.CredentialEnv + "\"\ncredential_file = " + strconv.Quote(reader.CredentialFile) + "\n")
	require.NoError(t, err)
	if cfg.Media.PDFPasswordsFile != "" {
		_, err = file.WriteString("\n[media]\npdf_passwords_file = " + strconv.Quote(cfg.Media.PDFPasswordsFile) + "\n")
		require.NoError(t, err)
	}
	require.NoError(t, file.Close())
	t.Setenv("DOCBANK_HOME", root)
	stop = Start(t)
	runtime := WaitFor(t, root)
	daemon = daemonconn.New("http://"+runtime.Address, cfg.Server.APIKey)
	t.Cleanup(func() { require.NoError(t, daemon.Close()) })
	return stop, daemon
}

func PlanImageReader(t *testing.T, daemon *daemonconn.Connection) *apiclient.PlanImageReaderResponse {
	t.Helper()
	plan, err := daemon.API().PlanImageReader(t.Context())
	require.NoError(t, err)
	return plan
}
