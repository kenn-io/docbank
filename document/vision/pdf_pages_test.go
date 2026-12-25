package vision

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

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
			p, err := New(Profile{DescriptorID: document.PDFPagesProviderID, Origin: server.URL, Model: "synthetic", TrustBoundary: document.RenditionTrustOperatorNetwork, RequestTimeout: time.Second, MaxResponseBytes: 1 << 20}, nil, server.Client())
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

func TestPDFPagesRejectsBadReplies(t *testing.T) {
	for _, tc := range []struct{ name, reply, finish string }{
		{"oversized", `{"text":"` + strings.Repeat("x", (16<<10)+1) + `"}`, ""},
		{"malformed", `not JSON`, ""},
		{"missing text", `{"other":"value"}`, ""},
		{"filtered", `{"text":"words"}`, "content_filter"},
		{"cut off", `{"text":"wor`, "length"},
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
			_, err = document.RenderRendition(t.Context(), p, upload, mediatest.Authorization(p.Descriptor(), upload.Metadata()))
			var failure *document.RenditionProviderError
			require.ErrorAs(t, err, &failure)
			want := document.RenditionErrorMalformedEvidence
			if tc.finish == "content_filter" {
				want = document.RenditionErrorPolicyRejected
			}
			require.Equal(t, want, failure.Code())
		})
	}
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
func badPageProvider(t *testing.T, pages, badPage int, bad func(w http.ResponseWriter, try int) bool) (*Provider, *mediatest.Upload, document.RenditionAuthorization) {
	t.Helper()
	data := mediatest.PDFScanPages(pages)
	image, err := pdfproduction.RenderPDFPage(t.Context(), data, badPage-1, 5000, 1600)
	require.NoError(t, err)
	tries := 0
	transport := roundTripper(func(r *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		recorder := httptest.NewRecorder()
		recorder.Header().Set("Content-Type", "application/json")
		if bytes.Contains(body, []byte(base64.StdEncoding.EncodeToString(image))) {
			tries++
			if bad(recorder, tries) {
				return recorder.Result(), nil
			}
		}
		_, _ = recorder.Write(mediatest.VisionCompletion(`{"text":"page words"}`))
		return recorder.Result(), nil
	})
	p, err := New(Profile{DescriptorID: document.PDFPagesProviderID, Origin: "http://synthetic.invalid", Model: "synthetic", TrustBoundary: document.RenditionTrustOperatorNetwork, RequestTimeout: time.Second, MaxResponseBytes: 1 << 20}, nil, &http.Client{Transport: transport})
	require.NoError(t, err)
	upload := mediatest.NewUpload(data, document.AuthorizedUploadMetadata{Filename: "scan.pdf", MediaFamily: "pdf", MediaType: "application/pdf"})
	return p, upload, mediatest.Authorization(p.Descriptor(), upload.Metadata())
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func finishedReply(reply, finish string) func(http.ResponseWriter, int) bool {
	return func(w http.ResponseWriter, _ int) bool {
		_, _ = w.Write(bytes.Replace(mediatest.VisionCompletion(reply), []byte(`"finish_reason":"stop"`), []byte(`"finish_reason":"`+finish+`"`), 1))
		return true
	}
}

func TestPDFPagesSkipsAnUnreadablePage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply func(http.ResponseWriter, int) bool
	}{
		{"plain words", finishedReply("not JSON", "stop")},
		{"filtered", finishedReply(`{"text":"words"}`, "content_filter")},
		{"oversized", finishedReply(`{"text":"`+strings.Repeat("x", (16<<10)+1)+`"}`, "stop")},
		{"cut off", finishedReply(`{"text":"wor`, "length")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p, upload, auth := badPageProvider(t, 3, 2, tc.reply)
				result, err := document.RenderRendition(t.Context(), p, upload, auth)
				require.NoError(t, err)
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

// A refused connection costs nothing, but the cut-off replies after it were charged.
func TestPDFPagesRefusedThenCutOff(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		finishedReply(`{"text":"wor`, "length")(w, calls)
	}))
	defer server.Close()
	dials := 0
	transport := &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		dials++
		if dials == 1 {
			return nil, errors.New("dial failed")
		}
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}}
	p, err := New(Profile{DescriptorID: document.PDFPagesProviderID, Origin: server.URL, Model: "synthetic", TrustBoundary: document.RenditionTrustOperatorNetwork, RequestTimeout: time.Second, MaxResponseBytes: 1 << 20}, nil, &http.Client{Transport: transport})
	require.NoError(t, err)
	upload := mediatest.NewUpload(mediatest.PDFScanPages(1), document.AuthorizedUploadMetadata{Filename: "scan.pdf", MediaFamily: "pdf", MediaType: "application/pdf"})
	_, err = document.RenderRendition(t.Context(), p, upload, mediatest.Authorization(p.Descriptor(), upload.Metadata()))
	var failure *document.RenditionProviderError
	require.ErrorAs(t, err, &failure)
	require.Equal(t, document.RenditionErrorTransient, failure.Code())
	require.Equal(t, 2, calls)
}

func TestPDFPagesReaderFailure(t *testing.T) {
	status := func(code, failures int, retryAfter string) func(http.ResponseWriter, int) bool {
		return func(w http.ResponseWriter, try int) bool {
			if try > failures {
				return false
			}
			if retryAfter != "" {
				w.Header().Set("Retry-After", retryAfter)
			}
			w.WriteHeader(code)
			return true
		}
	}
	unavailableThenCutOff := func(w http.ResponseWriter, try int) bool {
		if try == 1 {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		return finishedReply(`{"text":"wor`, "length")(w, try)
	}
	for _, tc := range []struct {
		name       string
		badPage    int
		reply      func(http.ResponseWriter, int) bool
		want       document.RenditionErrorCode
		wait       time.Duration
		retryAfter time.Duration
	}{
		{"refused request", 2, status(http.StatusBadRequest, 1, ""), document.RenditionErrorPolicyRejected, 0, 0},
		{"brief rate limit", 2, status(http.StatusTooManyRequests, 1, ""), "", 30 * time.Second, 0},
		{"rate limit before any reply", 1, status(http.StatusTooManyRequests, 3, ""), document.RenditionErrorRateLimited, time.Minute, 0},
		{"rate limit after a reply", 2, status(http.StatusTooManyRequests, 3, ""), document.RenditionErrorTransient, time.Minute, 0},
		{"rate limit past the authorization", 1, status(http.StatusTooManyRequests, 1, "3600"), document.RenditionErrorRateLimited, 0, time.Hour},
		{"unavailable then cut off", 2, unavailableThenCutOff, document.RenditionErrorTransient, time.Minute + 100*time.Millisecond, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p, upload, auth := badPageProvider(t, 2, tc.badPage, tc.reply)
				start := time.Now()
				result, err := document.RenderRendition(t.Context(), p, upload, auth)
				require.Equal(t, tc.wait, time.Since(start))
				if tc.want == "" {
					require.NoError(t, err)
					require.Len(t, result.Evidence.Units, 2)
					return
				}
				var failure *document.RenditionProviderError
				require.ErrorAs(t, err, &failure)
				require.Equal(t, tc.want, failure.Code())
				require.Equal(t, tc.retryAfter, failure.RetryAfter())
			})
		})
	}
}
