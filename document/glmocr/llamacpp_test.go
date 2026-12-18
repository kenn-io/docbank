package glmocr_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/glmocr"
	"go.kenn.io/docbank/document/ocr"
)

func llamaClient(t *testing.T, endpoint string) *glmocr.LlamaClient {
	t.Helper()
	n, err := document.NewNormalizePolicy(1000000)
	require.NoError(t, err)
	p, err := glmocr.NewLlamaPolicy(glmocr.LlamaPolicyConfig{Endpoint: endpoint, MaxDocumentBytes: 1 << 20, MaxResponseBytes: 1 << 20, NormalizePolicy: n})
	require.NoError(t, err)
	c, err := glmocr.NewLlamaClient(p, glmocr.ClientConfig{MaxRetryDelay: time.Millisecond})
	require.NoError(t, err)
	return c
}
func TestLlamaProcess(t *testing.T) {
	requests := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		assert.Equal(t, "/v1/chat/completions", r.URL.Path)
		b, _ := io.ReadAll(r.Body)
		assert.Contains(t, string(b), "data:image/png;base64,")
		assert.Contains(t, string(b), "Text Recognition:")
		assert.Contains(t, string(b), `"temperature":0`)
		assert.Contains(t, string(b), `"max_tokens":4096`)
		w.Header().Set("Content-Type", "application/json")
		if requests == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprint(w, `{"choices":[{"finish_reason":"stop","message":{"content":"# Hello world"}}]}`)
	}))
	defer s.Close()
	c := llamaClient(t, s.URL)
	result, err := c.Process(t.Context(), syntheticPNGSource(t))
	require.NoError(t, err)
	assert.Equal(t, glmocr.LlamaProvider, result.Identity.Provider)
	assert.Contains(t, result.Document.Units[0].Text, "Hello world")
	assert.Equal(t, 1, result.Metrics.Retries)
}
func TestLlamaMalformed(t *testing.T) {
	for _, body := range []string{`{"choices":[]}`, `{"choices":[{},{}]}`, `{"choices":[{"finish_reason":"length","message":{"content":"partial"}}]}`, `{"choices":[{"finish_reason":"stop","message":{"content":" "}}]}`, `{"choices":[{"finish_reason":"stop","message":{"content":"<!-- hidden -->"}}]}`, `{"choices":[{"finish_reason":"stop","message":{"content":"<script>hidden</script>"}}]}`, `not json`, string([]byte{255})} {
		t.Run(fmt.Sprintf("%q", body), func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, body)
			}))
			defer s.Close()
			_, err := llamaClient(t, s.URL).Process(t.Context(), syntheticPNGSource(t))
			require.Error(t, err)
			assert.Equal(t, ocr.ErrorMalformedOutput, ocr.ErrorKindOf(err))
		})
	}
}
func TestLlamaHealthShape(t *testing.T) {
	for _, tc := range []struct{ name, models, want string }{
		{"matching", `{"data":[{"id":"ggml-org/GLM-OCR-GGUF","meta":{"ftype":"Q8_0","n_params":891138048,"size":947159040},"architecture":{"input_modalities":["image"]}}]}`, ""},
		{"wrong type", `{"data":[{"id":"ggml-org/GLM-OCR-GGUF","meta":{"ftype":"Q4"}}]}`, "ftype"},
		{"wrong params", `{"data":[{"id":"ggml-org/GLM-OCR-GGUF","meta":{"ftype":"Q8_0"}}]}`, "n_params"},
		{"wrong size", `{"data":[{"id":"ggml-org/GLM-OCR-GGUF","meta":{"ftype":"Q8_0","n_params":891138048}}]}`, "size"},
		{"no projector", `{"data":[{"id":"ggml-org/GLM-OCR-GGUF","meta":{"ftype":"Q8_0","n_params":891138048,"size":947159040}}]}`, "projector"},
		{"no models", `{"data":[]}`, "models"},
		{"wrong model", `{"data":[{"id":"other","meta":{"ftype":"Q8_0","n_params":891138048,"size":947159040},"architecture":{"input_modalities":["image"]}}]}`, "model id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/health" {
					_, _ = fmt.Fprint(w, `{"status":"ok"}`)
				} else {
					_, _ = fmt.Fprint(w, tc.models)
				}
			}))
			defer s.Close()
			err := llamaClient(t, s.URL).Health(t.Context())
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
			}
		})
	}
}
func TestLlamaPolicyEndpoint(t *testing.T) {
	n, err := document.NewNormalizePolicy(1000000)
	require.NoError(t, err)
	for _, endpoint := range []string{"http://example.com:80", "http://127.0.0.1:80/path", "http://127.0.0.1:80?x=1", "http://127.0.0.1"} {
		_, err := glmocr.NewLlamaPolicy(glmocr.LlamaPolicyConfig{Endpoint: endpoint, MaxDocumentBytes: 1, MaxResponseBytes: 1, NormalizePolicy: n})
		require.Error(t, err, endpoint)
	}
}

func TestLlamaInputMedia(t *testing.T) {
	requests := 0
	var received string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		b, _ := io.ReadAll(r.Body)
		received = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"choices":[{"finish_reason":"stop","message":{"content":"text"}}]}`)
	}))
	defer s.Close()
	c := llamaClient(t, s.URL)
	for _, tc := range []struct {
		media, bytes string
		valid        bool
	}{{"image/png", "\x89PNG\r\n\x1a\n", true}, {"image/jpeg", "\xff\xd8\xff", true}, {"image/webp", "RIFF\x00\x00\x00\x00WEBP", true}, {"application/pdf", "%PDF-", false}, {"image/png", "%PDF-", false}} {
		t.Run(tc.media+strconv.FormatBool(tc.valid), func(t *testing.T) {
			content := []byte(tc.bytes + strings.Repeat("x", 512))
			digest := sha256.Sum256(content)
			source, err := ocr.NewSource(io.NopCloser(strings.NewReader(string(content))), tc.media, int64(len(content)), hex.EncodeToString(digest[:]))
			require.NoError(t, err)
			before := requests
			_, err = c.Process(t.Context(), source)
			if tc.valid {
				require.NoError(t, err)
				assert.Equal(t, before+1, requests)
				assert.Contains(t, received, "data:"+tc.media+";base64,"+base64.StdEncoding.EncodeToString(content))
			} else {
				require.Error(t, err)
				assert.Equal(t, ocr.ErrorInvalidInput, ocr.ErrorKindOf(err))
				assert.Equal(t, before, requests)
			}
		})
	}
}
func TestLlamaRejectedAndLarge(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		kind   ocr.ErrorKind
	}{{400, "", ocr.ErrorRejected}, {200, strings.Repeat("x", (1<<20)+1), ocr.ErrorResponseTooLarge}} {
		t.Run(strconv.Itoa(tc.status), func(t *testing.T) {
			requests := 0
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprint(w, tc.body)
			}))
			defer s.Close()
			_, err := llamaClient(t, s.URL).Process(t.Context(), syntheticPNGSource(t))
			require.Error(t, err)
			assert.Equal(t, tc.kind, ocr.ErrorKindOf(err))
			assert.Equal(t, 1, requests)
		})
	}
}

func TestLlamaPolicyIdentityAndBounds(t *testing.T) {
	n, err := document.NewNormalizePolicy(1000000)
	require.NoError(t, err)
	p, err := glmocr.NewLlamaPolicy(glmocr.LlamaPolicyConfig{MaxDocumentBytes: 1024, MaxResponseBytes: 1024, NormalizePolicy: n})
	require.NoError(t, err)
	v, err := glmocr.NewPolicy(glmocr.PolicyConfig{MaxDocumentBytes: 1024, MaxResponseBytes: 1024, MaxUnits: 1, NormalizePolicy: n})
	require.NoError(t, err)
	assert.NotEqual(t, p.Identity(), v.Identity())
	assert.NotEqual(t, p.Fingerprint(), v.Fingerprint())
	for _, limit := range []int64{0, -1, glmocr.MaxDocumentBytes + 1} {
		_, err = glmocr.NewLlamaPolicy(glmocr.LlamaPolicyConfig{MaxDocumentBytes: limit, MaxResponseBytes: 1024, NormalizePolicy: n})
		require.Error(t, err)
	}
}
func TestLlamaHealthLoading(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer s.Close()
	require.ErrorContains(t, llamaClient(t, s.URL).Health(t.Context()), "503")
}

func TestLlamaHealthInvalidAndNil(t *testing.T) {
	var c *glmocr.LlamaClient
	require.Error(t, c.Health(t.Context()))
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = fmt.Fprint(w, `{"status":"loading"}`) }))
	defer s.Close()
	require.ErrorContains(t, llamaClient(t, s.URL).Health(t.Context()), "loading")
}
func TestLlamaHealthDeadline(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer s.Close()
	require.Error(t, llamaClient(t, s.URL).Health(t.Context()))
}
