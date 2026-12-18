package glmocr_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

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
	c, err := glmocr.NewLlamaClient(p, glmocr.ClientConfig{})
	require.NoError(t, err)
	return c
}

func TestLlamaProcess(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/chat/completions", r.URL.Path)
		b, _ := io.ReadAll(r.Body)
		assert.Contains(t, string(b), "Text Recognition:")
		var payload struct {
			Temperature *float64 `json:"temperature"`
		}
		if assert.NoError(t, json.Unmarshal(b, &payload)) && assert.NotNil(t, payload.Temperature) {
			assert.Zero(t, *payload.Temperature)
		}
		assert.Contains(t, string(b), `"max_tokens":4096`)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"model":"ggml-org/GLM-OCR-GGUF","choices":[{"finish_reason":"stop","message":{"content":"# Hello world"}}]}`)
	}))
	defer s.Close()
	c := llamaClient(t, s.URL)
	result, err := c.Process(t.Context(), syntheticPNGSource(t))
	require.NoError(t, err)
	assert.Equal(t, glmocr.LlamaProvider, result.Identity.Provider)
	assert.Contains(t, result.Document.Units[0].Text, "Hello world")
}

func TestLlamaProcessRejectsWrongModel(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"model":"other","choices":[{"finish_reason":"stop","message":{"content":"text"}}]}`)
	}))
	defer s.Close()
	_, err := llamaClient(t, s.URL).Process(t.Context(), syntheticPNGSource(t))
	require.Error(t, err)
	assert.Equal(t, ocr.ErrorMalformedOutput, ocr.ErrorKindOf(err))
}

func TestLlamaTextless(t *testing.T) {
	for _, content := range []string{"", " ", "<!-- hidden -->"} {
		t.Run(fmt.Sprintf("%q", content), func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"model":"ggml-org/GLM-OCR-GGUF","choices":[{"finish_reason":"stop","message":{"content":%q}}]}`, content)
			}))
			defer s.Close()
			result, err := llamaClient(t, s.URL).Process(t.Context(), syntheticPNGSource(t))
			require.NoError(t, err)
			require.Len(t, result.Document.Units, 1)
			assert.Empty(t, strings.TrimSpace(result.Document.Units[0].Text))
			assert.Equal(t, 1, result.UnitsProcessed)
			assert.Equal(t, glmocr.LlamaProvider, result.Identity.Provider)
		})
	}
}

func TestLlamaMalformed(t *testing.T) {
	for _, body := range []string{`{"model":"ggml-org/GLM-OCR-GGUF","choices":[]}`, `{"model":"ggml-org/GLM-OCR-GGUF","choices":[{},{}]}`, `{"model":"ggml-org/GLM-OCR-GGUF","choices":[{"finish_reason":"length","message":{"content":"partial"}}]}`, `{"model":"ggml-org/GLM-OCR-GGUF","choices":[{"finish_reason":"stop","message":{}}]}`, `{"model":"ggml-org/GLM-OCR-GGUF","choices":[{"finish_reason":"stop","message":{"content":null}}]}`, `not json`, string([]byte{255})} {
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
	t.Run("response limit", func(t *testing.T) {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, "12345")
		}))
		defer s.Close()
		n, err := document.NewNormalizePolicy(1000000)
		require.NoError(t, err)
		p, err := glmocr.NewLlamaPolicy(glmocr.LlamaPolicyConfig{Endpoint: s.URL, MaxDocumentBytes: 1 << 20, MaxResponseBytes: 4, NormalizePolicy: n})
		require.NoError(t, err)
		c, err := glmocr.NewLlamaClient(p, glmocr.ClientConfig{})
		require.NoError(t, err)
		_, err = c.Process(t.Context(), syntheticPNGSource(t))
		require.Error(t, err)
		assert.Equal(t, ocr.ErrorResponseTooLarge, ocr.ErrorKindOf(err))
	})
}

func TestLlamaHealth(t *testing.T) {
	for _, tc := range []struct{ name, models, want string }{
		{"matching", `{"data":[{"id":"ggml-org/GLM-OCR-GGUF","meta":{"ftype":"Q8_0","n_params":891138048,"size":947159040},"architecture":{"input_modalities":["image"]}}]}`, ""},
		{"wrong type", `{"data":[{"id":"ggml-org/GLM-OCR-GGUF","meta":{"ftype":"Q4"}}]}`, "ftype"},
		{"wrong params", `{"data":[{"id":"ggml-org/GLM-OCR-GGUF","meta":{"ftype":"Q8_0"}}]}`, "n_params"},
		{"wrong size", `{"data":[{"id":"ggml-org/GLM-OCR-GGUF","meta":{"ftype":"Q8_0","n_params":891138048}}]}`, "size"},
		{"no projector", `{"data":[{"id":"ggml-org/GLM-OCR-GGUF","meta":{"ftype":"Q8_0","n_params":891138048,"size":947159040}}]}`, "projector"},
		{"no models", `{"data":[]}`, "models"},
		{"unavailable", "", "503"}, {"loading", "", "loading"}, {"nil", "", "nil"},
		{"wrong model", `{"data":[{"id":"other","meta":{"ftype":"Q8_0","n_params":891138048,"size":947159040},"architecture":{"input_modalities":["image"]}}]}`, "model id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "nil" {
				var c *glmocr.LlamaClient
				require.ErrorContains(t, c.Health(t.Context()), tc.want)
				return
			}
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/health" {
					if tc.name == "unavailable" {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					if tc.name == "loading" {
						_, _ = fmt.Fprint(w, `{"status":"loading"}`)
						return
					}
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

func TestLlamaInputMedia(t *testing.T) {
	requests := 0
	var received string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		b, _ := io.ReadAll(r.Body)
		received = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"model":"ggml-org/GLM-OCR-GGUF","choices":[{"finish_reason":"stop","message":{"content":"text"}}]}`)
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

func TestLlamaPolicy(t *testing.T) {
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
	for _, endpoint := range []string{"http://example.com:80", "http://127.0.0.1:80/path", "http://127.0.0.1:80?x=1", "http://127.0.0.1"} {
		_, err := glmocr.NewLlamaPolicy(glmocr.LlamaPolicyConfig{Endpoint: endpoint, MaxDocumentBytes: 1, MaxResponseBytes: 1, NormalizePolicy: n})
		require.ErrorContains(t, err, "endpoint")
	}
}
