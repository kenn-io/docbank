package vision

import (
	"net/http"
	"net/http/httptest"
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
	data := mediatest.PDFTextPages([]string{"printed", ""}, false)
	upload := mediatest.NewUpload(data, document.AuthorizedUploadMetadata{Filename: "test.pdf", MediaFamily: "pdf", MediaType: "application/pdf"})
	auth := mediatest.Authorization(p.Descriptor(), upload.Metadata())
	result, err := document.RenderRendition(t.Context(), p, upload, auth)
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	require.Len(t, result.Evidence.Units, 1)
	require.Equal(t, int64(2), result.Evidence.Units[0].Locator.Start)
	require.Equal(t, "scanned words", result.Evidence.Units[0].Text)
	require.Len(t, result.Evidence.Omissions, 1)
	require.Equal(t, "text_layer_present", result.Evidence.Omissions[0].Reason)
}
