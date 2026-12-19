package vision

import (
	"bytes"
	"context"
	"io"

	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
)

func TestPDFPagesMixed(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(mediatest.VisionCompletion(`{"text":"scanned words"}`))
	}))
	defer server.Close()
	p, err := New(Profile{DescriptorID: document.PDFPagesProviderID, Origin: server.URL, Model: "synthetic", TrustBoundary: document.RenditionTrustOperatorNetwork, RequestTimeout: time.Second, MaxResponseBytes: 1 << 20}, nil, server.Client())
	require.NoError(t, err)
	data := mediatest.PDFTextPages([]string{"printed paragraph with a small logo", "   "}, false)
	upload := mediatest.NewUpload(data, document.AuthorizedUploadMetadata{Filename: "test.pdf", MediaFamily: "pdf", MediaType: "application/pdf"})
	auth := mediatest.Authorization(p.Descriptor(), upload.Metadata())
	result, err := document.RenderRendition(t.Context(), p, upload, auth)
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	require.Len(t, result.Evidence.Units, 1)
	require.Equal(t, int64(2), result.Evidence.Units[0].Locator.Start)
	require.Equal(t, "scanned words", result.Evidence.Units[0].Text)
	require.Len(t, result.Evidence.Omissions, 1)
	require.Equal(t, "not_scanned", result.Evidence.Omissions[0].Reason)
}

func TestPDFPagesLimits(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(mediatest.VisionCompletion(`{"text":"` + strings.Repeat("x", 16<<10) + `"}`))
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

func TestPDFPagesAuthorizationShorterThanRequestTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(mediatest.VisionCompletion(`{"text":"scanned words"}`))
	}))
	defer server.Close()
	p, err := New(Profile{DescriptorID: document.PDFPagesProviderID, Origin: server.URL, Model: "synthetic", TrustBoundary: document.RenditionTrustOperatorNetwork, RequestTimeout: 25 * time.Second, MaxResponseBytes: 1 << 20}, nil, server.Client())
	require.NoError(t, err)
	upload := mediatest.NewUpload(mediatest.PDFScanPages(2), document.AuthorizedUploadMetadata{Filename: "test.pdf", MediaFamily: "pdf", MediaType: "application/pdf"})
	auth := mediatest.Authorization(p.Descriptor(), upload.Metadata())
	auth.ExpiresAt = time.Now().Add(20 * time.Second).UTC().Format(time.RFC3339Nano)
	result, err := document.RenderRendition(t.Context(), p, upload, auth)
	require.NoError(t, err)
	require.Len(t, result.Evidence.Units, 2)
}

func TestPDFPagesRejectsBadReplies(t *testing.T) {
	for _, tc := range []struct{ name, reply, finish string }{
		{"oversized", `{"text":"` + strings.Repeat("x", (16<<10)+1) + `"}`, ""},
		{"malformed", `not JSON`, ""},
		{"missing text", `{"other":"value"}`, ""},
		{"filtered", `{"text":"words"}`, "content_filter"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				body := mediatest.VisionCompletion(tc.reply)
				if tc.finish != "" {
					body = bytes.Replace(body, []byte(`"finish_reason":"stop"`), []byte(`"finish_reason":"`+tc.finish+`"`), 1)
				}
				_, _ = w.Write(body)
			}))
			defer server.Close()
			p, err := New(Profile{DescriptorID: document.PDFPagesProviderID, Origin: server.URL, Model: "synthetic", TrustBoundary: document.RenditionTrustOperatorNetwork, RequestTimeout: time.Second, MaxResponseBytes: 1 << 20}, nil, server.Client())
			require.NoError(t, err)
			upload := mediatest.NewUpload(mediatest.PDFScanPages(1), document.AuthorizedUploadMetadata{Filename: "test.pdf", MediaFamily: "pdf", MediaType: "application/pdf"})
			result, err := document.RenderRendition(t.Context(), p, upload, mediatest.Authorization(p.Descriptor(), upload.Metadata()))
			require.Error(t, err)
			require.Empty(t, result.Evidence.Units)
		})
	}
}

func TestPDFPagesAllText(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("unexpected reader request") }))
	defer server.Close()
	p, err := New(Profile{DescriptorID: document.PDFPagesProviderID, Origin: server.URL, Model: "synthetic", TrustBoundary: document.RenditionTrustOperatorNetwork, RequestTimeout: time.Second, MaxResponseBytes: 1 << 20}, nil, server.Client())
	require.NoError(t, err)
	upload := mediatest.NewUpload(mediatest.PDFTextPages([]string{"first born digital paragraph", "second born digital paragraph"}, false), document.AuthorizedUploadMetadata{Filename: "test.pdf", MediaFamily: "pdf", MediaType: "application/pdf"})
	result, err := document.RenderRendition(t.Context(), p, upload, mediatest.Authorization(p.Descriptor(), upload.Metadata()))
	require.NoError(t, err)
	require.Empty(t, result.Evidence.Units)
	require.Len(t, result.Evidence.Omissions, 2)
}

func TestPDFPagesScannedContent(t *testing.T) {
	for _, tc := range []struct {
		name string
		data []byte
		want int
	}{
		{"page number on first scan", mediatest.PDFScanPages(2, "1"), 2},
		{"small receipt with page number", mediatest.PDFTextPages([]string{"1"}, false), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(mediatest.VisionCompletion(`{"text":"words"}`))
			}))
			defer server.Close()
			p, err := New(Profile{DescriptorID: document.PDFPagesProviderID, Origin: server.URL, Model: "synthetic", TrustBoundary: document.RenditionTrustOperatorNetwork, RequestTimeout: 25 * time.Second, MaxResponseBytes: 1 << 20}, nil, server.Client())
			require.NoError(t, err)
			upload := mediatest.NewUpload(tc.data, document.AuthorizedUploadMetadata{Filename: "scan.pdf", MediaFamily: "pdf", MediaType: "application/pdf"})
			result, err := document.RenderRendition(t.Context(), p, upload, mediatest.Authorization(p.Descriptor(), upload.Metadata()))
			require.NoError(t, err)
			require.Equal(t, tc.want, calls)
			require.Len(t, result.Evidence.Units, tc.want)
		})
	}
}

type pdfTimeoutTransport struct{ calls int }

func (transport *pdfTimeoutTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	transport.calls++
	if transport.calls == 1 {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewReader(mediatest.VisionCompletion(`{"text":"first page"}`)))}, nil
	}
	<-r.Context().Done()
	return nil, context.DeadlineExceeded
}
func TestPDFPagesTimeoutDiscardsEarlierPages(t *testing.T) {
	transport := &pdfTimeoutTransport{}
	p, err := New(Profile{DescriptorID: document.PDFPagesProviderID, Origin: "http://synthetic.invalid", Model: "synthetic", TrustBoundary: document.RenditionTrustOperatorNetwork, RequestTimeout: time.Millisecond, MaxResponseBytes: 1 << 20}, nil, &http.Client{Transport: transport})
	require.NoError(t, err)
	upload := mediatest.NewUpload(mediatest.PDFScanPages(2), document.AuthorizedUploadMetadata{Filename: "scan.pdf", MediaFamily: "pdf", MediaType: "application/pdf"})
	result, err := document.RenderRendition(t.Context(), p, upload, mediatest.Authorization(p.Descriptor(), upload.Metadata()))
	require.Error(t, err)
	var failure *document.RenditionProviderError
	require.ErrorAs(t, err, &failure)
	require.Equal(t, document.RenditionErrorTransient, failure.Code())
	require.Empty(t, result.Evidence.Units)
	require.Equal(t, 2, transport.calls)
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

func TestPDFPagesRetryKeepsCompletedPages(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls >= 20 && calls <= 21 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(mediatest.VisionCompletion(`{"text":"completed page"}`))
	}))
	defer server.Close()
	p, err := New(Profile{DescriptorID: document.PDFPagesProviderID, Origin: server.URL, Model: "synthetic", TrustBoundary: document.RenditionTrustOperatorNetwork, RequestTimeout: time.Second, MaxResponseBytes: 1 << 20}, nil, server.Client())
	require.NoError(t, err)
	data := mediatest.PDFScanPages(20)
	for attempt := 0; attempt < 3; attempt++ {
		upload := mediatest.NewUpload(data, document.AuthorizedUploadMetadata{Filename: "retry.pdf", MediaFamily: "pdf", MediaType: "application/pdf"})
		result, err := document.RenderRendition(t.Context(), p, upload, mediatest.Authorization(p.Descriptor(), upload.Metadata()))
		if attempt < 2 {
			require.Error(t, err)
			require.Empty(t, result.Evidence.Units)
		} else {
			require.NoError(t, err)
			require.Len(t, result.Evidence.Units, 20)
		}
	}
	require.Equal(t, 22, calls)
	require.Empty(t, p.pdfRetries, "a completed build releases its page text")
}
