package vision

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"image/color"
	"image/jpeg"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/pdfproduction"
)

func textOnlyPDF(pages []string) []byte {
	objects := []string{"<< /Type /Catalog /Pages 2 0 R >>", ""}
	var kids []string
	for _, text := range pages {
		id := len(objects) + 1
		kids = append(kids, fmt.Sprintf("%d 0 R", id))
		content := "BT /F1 12 Tf 72 720 Td (" + text + ") Tj ET"
		objects = append(objects, fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 << /Type /Font /Subtype /Type1 /BaseFont /Helvetica >> >> >> /Contents %d 0 R >>", id+1), fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content))
	}
	objects[1] = fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), len(pages))
	return mediatest.PDFObjects("text only", objects)
}

func TestPDFPagesGLMOCR(t *testing.T) {
	scan := func(height int) []byte {
		photo := mediatest.JPEG(510, height, color.White)
		points := height * 72 / 60
		content := fmt.Sprintf("q 612 0 0 %d 0 0 cm /Photo Do Q", points)
		return mediatest.PDFObjects("60 dpi scan", []string{
			"<< /Type /Catalog /Pages 2 0 R >>",
			"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
			fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 %d] /Resources << /XObject << /Photo 4 0 R >> >> /Contents 5 0 R >>", points),
			fmt.Sprintf("<< /Type /XObject /Subtype /Image /Width 510 /Height %d /ColorSpace /DeviceRGB /BitsPerComponent 8 /Filter /DCTDecode /Length %d >>\nstream\n%s\nendstream", height, len(photo), photo),
			fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content),
		})
	}
	for _, tc := range []struct {
		name, model, reply, want string
		height                   int
	}{
		{"plain", "ggml-org/GLM-OCR-GGUF:Q8_0", "  Invoice 48213\n", "Invoice 48213", 660},
		{"JSON on the page", "zai-org/GLM-OCR", `{"text":"literal"}`, `{"text":"literal"}`, 840},
		{"blank", "ggml-org/GLM-OCR-GGUF:Q8_0", "", "", 660},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body request
				if !assert.NoError(t, json.UnmarshalRead(r.Body, &body)) {
					return
				}
				assert.Equal(t, 4096, body.MaxCompletionTokens)
				parts := body.Messages[0].Content
				assert.Equal(t, "Text Recognition:", parts[0].Text)
				encoded := strings.TrimPrefix(parts[1].ImageURL.URL, "data:image/jpeg;base64,")
				size, err := jpeg.DecodeConfig(base64.NewDecoder(base64.StdEncoding, strings.NewReader(encoded)))
				assert.NoError(t, err)
				assert.GreaterOrEqual(t, size.Width, 1020)
				assert.GreaterOrEqual(t, size.Height, 2*tc.height)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(mediatest.VisionCompletion(tc.reply))
			}))
			defer server.Close()
			p, err := New(Profile{DescriptorID: document.PDFPagesProviderID, Origin: server.URL, Model: tc.model, TrustBoundary: document.RenditionTrustOperatorNetwork, RequestTimeout: time.Minute, MaxResponseBytes: 1 << 20}, nil, server.Client())
			require.NoError(t, err)
			upload := mediatest.NewUpload(scan(tc.height), document.AuthorizedUploadMetadata{Filename: "test.pdf", MediaFamily: "pdf", MediaType: "application/pdf"})
			result, err := document.RenderRendition(t.Context(), p, upload, mediatest.Authorization(p.Descriptor(), upload.Metadata()))
			require.NoError(t, err)
			if tc.want == "" {
				require.Empty(t, result.Evidence.Units)
				require.Len(t, result.Evidence.Omissions, 1)
				require.Equal(t, "no_readable_text", result.Evidence.Omissions[0].Reason)
				return
			}
			require.Len(t, result.Evidence.Units, 1)
			require.Equal(t, document.EscapeRenditionText(tc.want), result.Evidence.Units[0].Text)
		})
	}
}

func TestPDFPagesGLMOCRAbsentContent(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		pages         int
	}{
		{"null", `{"content":null}`, 1},
		{"missing", `{}`, 1},
		{"mixed", `{"content":null}`, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			transport := mediatest.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				w := httptest.NewRecorder()
				w.Header().Set("Content-Type", "application/json")
				if calls == 1 {
					_, _ = fmt.Fprintf(w, `{"choices":[{"message":%s,"finish_reason":"stop"}]}`, tc.message)
				} else {
					_, _ = w.Write(mediatest.VisionCompletion("Invoice 48213"))
				}
				return w.Result(), nil
			})
			p, err := New(Profile{DescriptorID: document.PDFPagesProviderID, Origin: "http://synthetic.invalid", Model: "zai-org/GLM-OCR", TrustBoundary: document.RenditionTrustOperatorNetwork, RequestTimeout: time.Minute, MaxResponseBytes: 1 << 20}, nil, &http.Client{Transport: transport})
			require.NoError(t, err)
			upload := mediatest.NewUpload(mediatest.PDFScanPages(tc.pages), document.AuthorizedUploadMetadata{Filename: "scan.pdf", MediaFamily: "pdf", MediaType: "application/pdf"})
			result, err := document.RenderRendition(t.Context(), p, upload, mediatest.Authorization(p.Descriptor(), upload.Metadata()))
			require.Equal(t, tc.pages, calls)
			if tc.pages == 1 {
				var failure *document.RenditionProviderError
				require.ErrorAs(t, err, &failure)
				require.Equal(t, document.RenditionErrorMalformedEvidence, failure.Code())
				return
			}
			require.NoError(t, err)
			require.Len(t, result.Evidence.Omissions, 1)
			require.Equal(t, "page_unreadable", result.Evidence.Omissions[0].Reason)
			require.Len(t, result.Evidence.Units, 1)
			require.Equal(t, "Invoice 48213", result.Evidence.Units[0].Text)
			require.Equal(t, int64(2), result.Evidence.Units[0].Locator.Start)
		})
	}
}

func TestPDFPagesMixed(t *testing.T) {
	for _, tc := range []struct {
		name             string
		pages            []string
		units, omissions int
	}{
		{"mixed", []string{"printed paragraph with a small logo", "   "}, 1, 1},
		{"all text", []string{"first born digital paragraph", "second born digital paragraph"}, 0, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(mediatest.VisionCompletion(`{"text":"scanned words"}`))
			}))
			defer server.Close()
			p, err := New(Profile{DescriptorID: document.PDFPagesProviderID, Origin: server.URL, Model: "glm-ocr-lab/Qwen3-VL", TrustBoundary: document.RenditionTrustOperatorNetwork, RequestTimeout: time.Second, MaxResponseBytes: 1 << 20}, nil, server.Client())
			require.NoError(t, err)
			data := textOnlyPDF(tc.pages)
			upload := mediatest.NewUpload(data, document.AuthorizedUploadMetadata{Filename: "test.pdf", MediaFamily: "pdf", MediaType: "application/pdf"})
			auth := mediatest.Authorization(p.Descriptor(), upload.Metadata())
			result, err := document.RenderRendition(t.Context(), p, upload, auth)
			require.NoError(t, err)
			require.Equal(t, tc.units, calls)
			require.Len(t, result.Evidence.Units, tc.units)
			if tc.units > 0 {
				require.Equal(t, int64(2), result.Evidence.Units[0].Locator.Start)
				require.Equal(t, "scanned words", result.Evidence.Units[0].Text)
			}
			require.Len(t, result.Evidence.Omissions, tc.omissions)
			require.Equal(t, "not_scanned", result.Evidence.Omissions[0].Reason)
		})
	}
}

func TestPDFPagesLimits(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(mediatest.VisionCompletion(`{"text":"page words"}`))
	}))
	defer server.Close()
	p, err := New(Profile{DescriptorID: document.PDFPagesProviderID, Origin: server.URL, Model: "synthetic", TrustBoundary: document.RenditionTrustOperatorNetwork, RequestTimeout: time.Second, MaxResponseBytes: 1 << 20}, nil, server.Client())
	require.NoError(t, err)
	data := mediatest.PDFScanPages(21)
	newUpload := func() *mediatest.Upload {
		return mediatest.NewUpload(data, document.AuthorizedUploadMetadata{Filename: "test.pdf", MediaFamily: "pdf", MediaType: "application/pdf"})
	}
	upload := newUpload()
	result, err := document.RenderRendition(t.Context(), p, upload, mediatest.Authorization(p.Descriptor(), upload.Metadata()))
	require.NoError(t, err)
	require.Equal(t, 20, calls)
	require.Len(t, result.Evidence.Units, 20)
	require.Len(t, result.Evidence.Omissions, 1)
	require.Equal(t, "page_limit", result.Evidence.Omissions[0].Reason)
	require.Equal(t, int64(21), result.Evidence.Omissions[0].Locator.Start)
}

type pdfTimeoutTransport struct{ calls int }

func (transport *pdfTimeoutTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	transport.calls++
	if transport.calls == 1 {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewReader(mediatest.VisionCompletion(`{"text":"first page"}`)))}, nil
	}
	return nil, context.DeadlineExceeded
}

func TestPDFPagesRetryUnsentPage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("dial failed") }}
		p, err := New(Profile{DescriptorID: document.PDFPagesProviderID, Origin: "http://synthetic.invalid", Model: "synthetic", TrustBoundary: document.RenditionTrustOperatorNetwork, RequestTimeout: time.Second, MaxResponseBytes: 1 << 20}, nil, &http.Client{Transport: transport})
		require.NoError(t, err)
		upload := mediatest.NewUpload(mediatest.PDFScanPages(1), document.AuthorizedUploadMetadata{Filename: "scan.pdf", MediaFamily: "pdf", MediaType: "application/pdf"})
		_, err = document.RenderRendition(t.Context(), p, upload, mediatest.Authorization(p.Descriptor(), upload.Metadata()))
		var failure *document.RenditionProviderError
		require.ErrorAs(t, err, &failure)
		require.Equal(t, document.RenditionErrorCapacity, failure.Code())
	})
}

func TestPDFPagesSentPageThenDialFailure(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pages int
		reply http.HandlerFunc
	}{
		{"lost reply", 1, func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }},
		{"earlier page read", 2, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Connection", "close")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(mediatest.VisionCompletion(`{"text":"page one"}`))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewUnstartedServer(nil)
			server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = server.Listener.Close()
				tc.reply(w, r)
			})
			server.Start()
			defer server.Close()
			p, err := New(Profile{DescriptorID: document.PDFPagesProviderID, Origin: server.URL, Model: "synthetic", TrustBoundary: document.RenditionTrustOperatorNetwork, RequestTimeout: time.Second, MaxResponseBytes: 1 << 20}, nil, server.Client())
			require.NoError(t, err)
			upload := mediatest.NewUpload(mediatest.PDFScanPages(tc.pages), document.AuthorizedUploadMetadata{Filename: "scan.pdf", MediaFamily: "pdf", MediaType: "application/pdf"})
			_, err = document.RenderRendition(t.Context(), p, upload, mediatest.Authorization(p.Descriptor(), upload.Metadata()))
			var failure *document.RenditionProviderError
			require.ErrorAs(t, err, &failure)
			require.Equal(t, document.RenditionErrorTransient, failure.Code())
		})
	}
}

func TestPDFPagesTimeoutIsRetryable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &pdfTimeoutTransport{}
		p, err := New(Profile{DescriptorID: document.PDFPagesProviderID, Origin: "http://synthetic.invalid", Model: "synthetic", TrustBoundary: document.RenditionTrustOperatorNetwork, RequestTimeout: time.Second, MaxResponseBytes: 1 << 20}, nil, &http.Client{Transport: transport})
		require.NoError(t, err)
		upload := mediatest.NewUpload(mediatest.PDFScanPages(2), document.AuthorizedUploadMetadata{Filename: "scan.pdf", MediaFamily: "pdf", MediaType: "application/pdf"})
		_, err = document.RenderRendition(t.Context(), p, upload, mediatest.Authorization(p.Descriptor(), upload.Metadata()))
		require.Error(t, err)
		var failure *document.RenditionProviderError
		require.ErrorAs(t, err, &failure)
		require.Equal(t, document.RenditionErrorTransient, failure.Code())
		require.Equal(t, 4, transport.calls)
	})
}

type pdfRetryTransport struct {
	calls  int
	cancel context.CancelFunc
}

func (transport *pdfRetryTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	transport.calls++
	if transport.calls == 2 {
		if transport.cancel != nil {
			transport.cancel()
		}
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{"Retry-After": []string{"1"}}, Body: io.NopCloser(strings.NewReader("unavailable"))}, nil
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewReader(mediatest.VisionCompletion(fmt.Sprintf(`{"text":"page %d"}`, transport.calls))))}, nil
}

func TestPDFPagesRetryLaterPage(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		t.Run(strconv.FormatBool(cancel), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, stop := context.WithCancel(t.Context())
				defer stop()
				transport := &pdfRetryTransport{}
				if cancel {
					transport.cancel = stop
				}
				p, err := New(Profile{DescriptorID: document.PDFPagesProviderID, Origin: "http://synthetic.invalid", Model: "synthetic", TrustBoundary: document.RenditionTrustOperatorNetwork, RequestTimeout: time.Second, MaxResponseBytes: 1 << 20}, nil, &http.Client{Transport: transport})
				require.NoError(t, err)
				upload := mediatest.NewUpload(mediatest.PDFScanPages(2), document.AuthorizedUploadMetadata{Filename: "scan.pdf", MediaFamily: "pdf", MediaType: "application/pdf"})
				result, err := document.RenderRendition(ctx, p, upload, mediatest.Authorization(p.Descriptor(), upload.Metadata()))
				if cancel {
					require.Error(t, err)
					require.Equal(t, 2, transport.calls)
					return
				}
				require.NoError(t, err)
				require.Equal(t, 3, transport.calls)
				require.Equal(t, int64(3), result.Receipt.Usage.Requests)
				require.Equal(t, int64(1), result.Receipt.Usage.Retries)
				require.Len(t, result.Evidence.Units, 2)
				require.Equal(t, "page 1", result.Evidence.Units[0].Text)
				require.Equal(t, "page 3", result.Evidence.Units[1].Text)
			})
		})
	}
}

func TestPDFPagesMalformedInputIsTerminal(t *testing.T) {
	p, err := New(Profile{DescriptorID: document.PDFPagesProviderID, Origin: "http://synthetic.invalid", Model: "synthetic", TrustBoundary: document.RenditionTrustOperatorNetwork, RequestTimeout: time.Second, MaxResponseBytes: 1 << 20}, nil, http.DefaultClient)
	require.NoError(t, err)
	upload := mediatest.NewUpload([]byte("%PDF-1.7\ncorrupt"), document.AuthorizedUploadMetadata{Filename: "bad.pdf", MediaFamily: "pdf", MediaType: "application/pdf"})
	_, err = document.RenderRendition(t.Context(), p, upload, mediatest.Authorization(p.Descriptor(), upload.Metadata()))
	var classified *document.RenditionProviderError
	require.ErrorAs(t, err, &classified)
	require.Equal(t, document.RenditionErrorUnsupportedInput, classified.Code())
}

func TestPDFPagesEmptyTranscriptions(t *testing.T) {
	for _, replies := range [][]string{{"", ""}, {" ", "words"}} {
		t.Run(fmt.Sprint(replies), func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(mediatest.VisionCompletion(fmt.Sprintf(`{"text":%q}`, replies[calls])))
				calls++
			}))
			defer server.Close()
			p, err := New(Profile{DescriptorID: document.PDFPagesProviderID, Origin: server.URL, Model: "synthetic", TrustBoundary: document.RenditionTrustOperatorNetwork, RequestTimeout: time.Second, MaxResponseBytes: 1 << 20}, nil, server.Client())
			require.NoError(t, err)
			upload := mediatest.NewUpload(mediatest.PDFScanPages(2), document.AuthorizedUploadMetadata{Filename: "scan.pdf", MediaFamily: "pdf", MediaType: "application/pdf"})
			result, err := document.RenderRendition(t.Context(), p, upload, mediatest.Authorization(p.Descriptor(), upload.Metadata()))
			require.NoError(t, err)
			require.Equal(t, document.EvidencePartial, result.Evidence.Completeness)
			if replies[1] == "" {
				require.Empty(t, result.Evidence.Units)
				require.Len(t, result.Evidence.Omissions, 2)
			} else {
				require.Len(t, result.Evidence.Units, 1)
				require.Equal(t, "words", result.Evidence.Units[0].Text)
				require.Len(t, result.Evidence.Omissions, 1)
			}
			require.Equal(t, "no_readable_text", result.Evidence.Omissions[0].Reason)
			require.Equal(t, int64(1), result.Evidence.Omissions[0].Locator.Start)
		})
	}
}

// badPageProvider reads a scan whose reader answers page badPage with bad and every other page with its words.
func badPageProvider(t *testing.T, pages, badPage int, bad http.HandlerFunc) (*Provider, *mediatest.Upload, document.RenditionAuthorization) {
	t.Helper()
	data := mediatest.PDFScanPages(pages)
	image, err := pdfproduction.RenderPDFPage(t.Context(), data, badPage-1, 5000, 1600)
	require.NoError(t, err)
	reader := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if !assert.NoError(t, err) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if bytes.Contains(body, []byte(base64.StdEncoding.EncodeToString(image))) {
			bad(w, r)
			return
		}
		_, _ = w.Write(mediatest.VisionCompletion(`{"text":"page words"}`))
	})
	transport := mediatest.RoundTripFunc(func(request *http.Request) (*http.Response, error) {
		recorder := httptest.NewRecorder()
		reader.ServeHTTP(recorder, request)
		return recorder.Result(), nil
	})
	p, err := New(Profile{DescriptorID: document.PDFPagesProviderID, Origin: "http://synthetic.invalid", Model: "synthetic", TrustBoundary: document.RenditionTrustOperatorNetwork, RequestTimeout: time.Second, MaxResponseBytes: 1 << 20}, nil, &http.Client{Transport: transport})
	require.NoError(t, err)
	upload := mediatest.NewUpload(data, document.AuthorizedUploadMetadata{Filename: "scan.pdf", MediaFamily: "pdf", MediaType: "application/pdf"})
	return p, upload, mediatest.Authorization(p.Descriptor(), upload.Metadata())
}

func finishedReply(reply, finish string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(bytes.Replace(mediatest.VisionCompletion(reply), []byte(`"finish_reason":"stop"`), []byte(`"finish_reason":"`+finish+`"`), 1))
	}
}

func statusReply(code int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	}
}

// A bad reply costs only its page, and fails the scan if no page gets a usable one.
func TestPDFPagesBadReplies(t *testing.T) {
	for _, tc := range []struct {
		name    string
		bad     http.HandlerFunc
		alone   document.RenditionErrorCode
		skipped bool
	}{
		{"oversized", finishedReply(`{"text":"`+strings.Repeat("x", (16<<10)+1)+`"}`, "stop"), document.RenditionErrorMalformedEvidence, true},
		{"plain words", finishedReply(`not JSON`, "stop"), document.RenditionErrorMalformedEvidence, true},
		{"null content", statusReply(http.StatusOK, `{"choices":[{"message":{"content":null},"finish_reason":"stop"}]}`), document.RenditionErrorMalformedEvidence, true},
		{"missing text", finishedReply(`{"other":"value"}`, "stop"), document.RenditionErrorMalformedEvidence, false},
		{"filtered", finishedReply(`{"text":"words"}`, "content_filter"), document.RenditionErrorPolicyRejected, true},
		{"refused by filter", statusReply(http.StatusBadRequest, `{"error":{"code":"content_filter"}}`), document.RenditionErrorPolicyRejected, true},
		{"refused request", statusReply(http.StatusBadRequest, ``), document.RenditionErrorPolicyRejected, false},
		{"cut off", finishedReply(`{"text":"wor`, "length"), document.RenditionErrorMalformedEvidence, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p, upload, auth := badPageProvider(t, 1, 1, tc.bad)
				_, err := document.RenderRendition(t.Context(), p, upload, auth)
				var failure *document.RenditionProviderError
				require.ErrorAs(t, err, &failure)
				require.Equal(t, tc.alone, failure.Code())
				if !tc.skipped {
					return
				}
				p, upload, auth = badPageProvider(t, 3, 2, tc.bad)
				result, err := document.RenderRendition(t.Context(), p, upload, auth)
				require.NoError(t, err)
				if tc.name == "null content" {
					require.Equal(t, int64(3), result.Receipt.Usage.Requests)
				}
				require.Equal(t, document.EvidencePartial, result.Evidence.Completeness)
				require.Len(t, result.Evidence.Units, 2)
				require.Equal(t, int64(1), result.Evidence.Units[0].Locator.Start)
				require.Equal(t, int64(3), result.Evidence.Units[1].Locator.Start)
				require.Len(t, result.Evidence.Omissions, 1)
				require.Equal(t, "page_unreadable", result.Evidence.Omissions[0].Reason)
				require.Equal(t, int64(2), result.Evidence.Omissions[0].Locator.Start)
			})
		})
	}
}

// A page is skipped only when every try was cut off.
func TestPDFPagesCutOffAfterOutages(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tries := 0
		p, upload, auth := badPageProvider(t, 2, 2, func(w http.ResponseWriter, r *http.Request) {
			if tries++; tries < 3 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			finishedReply(`{"text":"wor`, "length")(w, r)
		})
		_, err := document.RenderRendition(t.Context(), p, upload, auth)
		require.Error(t, err)
		require.True(t, document.IsRenditionProviderErrorRetryable(err))
	})
}
