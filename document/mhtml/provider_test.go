package mhtml_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/document/mhtml"
	"go.kenn.io/docbank/internal/canonical"
)

func pageUpload(data []byte) *mediatest.Upload {
	return mediatest.NewUpload(data, document.AuthorizedUploadMetadata{
		Filename: "page.mhtml", MediaFamily: "text", MediaType: "multipart/related",
	})
}

func TestMHTMLRootPage(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	data := []byte("From: <Saved by Blink>\r\nContent-Type: multipart/related; type=\"text/html\"; boundary=web; start=\"<root>\"\r\n\r\n" +
		"--web\r\nContent-Type: text/html\r\nContent-ID: <frame>\r\n\r\n<p>frame</p>\r\n" +
		"--web\r\nContent-Type: text/html; charset=utf-8\r\nContent-ID: <root>\r\n\r\n" +
		`<html><head><title>private</title><link rel="stylesheet" href="` + server.URL + `/sheet"></head>
        <body onload="run()"><h1>Archive</h1><script src="` + server.URL + `/script">danger()</script>
        <style>@import "` + server.URL + `/theme";</style><noscript>fallback</noscript>
        <iframe src="` + server.URL + `/child">subpage</iframe><template><p>hidden</p></template>
        <script/>hidden()</script><svg><text>graphic</text></svg><div hidden>invisible</div>
        <p>café <a href="` + server.URL + `" onclick="run()">notes</a></p>
        <img src="` + server.URL + `/img" onerror="run()"></body></html>` + "\r\n--web--\r\n")
	p, err := mhtml.New(mhtml.Profile{MaxDocumentBytes: 16 << 20})
	require.NoError(t, err)
	upload := pageUpload(data)
	result, err := document.RenderRendition(t.Context(), p, upload, mediatest.Authorization(p.Descriptor(), upload.Metadata()))
	require.NoError(t, err)
	require.Zero(t, requests.Load())
	require.Len(t, result.Evidence.Units, 1)
	require.Equal(t, document.EvidenceComplete, result.Evidence.Completeness)
	require.Equal(t, document.EvidenceLocatorSection, result.Evidence.Units[0].Locator.Kind)
	const want = "# Archive\ncafé notes"
	require.Equal(t, want, result.Evidence.Units[0].Text)
	require.Equal(t, document.RenditionUsage{Requests: 1, InputBytes: int64(len(data)), OutputBytes: int64(len(want)), Units: 1}, result.Receipt.Usage)
	require.Empty(t, result.Receipt.Warnings)
	_, ok := canonical.LookupFormatQualification(canonical.FormatQualificationQuery{
		CatalogID: "mhtml", Capability: canonical.FormatCapabilityText, Evidence: "TestMHTMLRootPage",
		DescriptorFingerprint: p.Descriptor().Fingerprint, InputKind: canonical.FormatInputOriginalFile,
	})
	require.True(t, ok)
}

func TestMHTMLAuthorizationAndOutputBounds(t *testing.T) {
	t.Parallel()
	data := []byte("Content-Type: multipart/related; boundary=x\r\n\r\n--x\r\nContent-Type: application/xhtml+xml\r\n\r\n<html><body><script/><p>visible</p></body></html>\r\n--x--\r\n")
	provider, err := mhtml.New(mhtml.Profile{MaxDocumentBytes: int64(len(data))})
	require.NoError(t, err)
	upload := pageUpload(data)
	auth := mediatest.Authorization(provider.Descriptor(), upload.Metadata())
	result, err := document.RenderRendition(t.Context(), provider, upload, auth)
	require.NoError(t, err)
	require.Equal(t, "visible", result.Evidence.Units[0].Text)
	require.Empty(t, result.Receipt.Warnings)

	other, err := mhtml.New(mhtml.Profile{MaxDocumentBytes: int64(len(data) - 1)})
	require.NoError(t, err)
	upload = pageUpload(data)
	_, err = document.RenderRendition(t.Context(), other, upload, auth)
	require.ErrorIs(t, err, document.ErrRenditionAuthorizationInvalid)
	require.Zero(t, upload.Reads)
	for _, tc := range []struct {
		name string
		code document.RenditionErrorCode
	}{
		{"input limit", document.RenditionErrorPolicyRejected},
		{"output limit", document.RenditionErrorPolicyRejected},
		{"modified bytes", document.RenditionErrorPolicyRejected},
		{"plain text", document.RenditionErrorUnsupportedInput},
		{"missing close", document.RenditionErrorUnsupportedInput},
		{"script only", document.RenditionErrorUnsupportedInput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := provider
			source := pageUpload(data)
			switch tc.name {
			case "input limit":
				p = other
			case "modified bytes":
				source.MetadataValue.SHA256 = strings.Repeat("1", 64)
			case "plain text":
				source = pageUpload([]byte("plain text"))
			case "script only":
				source = pageUpload([]byte(strings.Replace(string(data), "<p>visible</p>", "", 1)))
			case "missing close":
				source = pageUpload(data[:len(data)-8])
			}
			a := mediatest.Authorization(p.Descriptor(), source.Metadata())
			if tc.name == "output limit" {
				a.MaxTotalResultBytes = 5
			}
			got, err := document.RenderRendition(t.Context(), p, source, a)
			classified, ok := errors.AsType[*document.RenditionProviderError](err)
			require.True(t, ok, "%v", err)
			require.Equal(t, tc.code, classified.Code())
			require.Empty(t, got.Evidence.Units)
			if tc.name == "input limit" {
				require.Zero(t, source.Reads)
			}
		})
	}
}

func TestMHTMLPageText(t *testing.T) {
	t.Parallel()
	const fallback = "<html><body><canvas>omit</canvas><noembed><b>omit</b></noembed><noframes>omit</noframes><progress>omit</progress><meter>omit</meter><p>orchard</p></body></html>"
	provider, err := mhtml.New(mhtml.Profile{MaxDocumentBytes: 1 << 20})
	require.NoError(t, err)
	for _, tc := range []struct{ name, mediaType, body string }{
		{"form", "text/html", `<p>banner</p><form><p>orchard</p><input value="omit"><button>omit</button><textarea>omit</textarea><select><optgroup><option>omit</option></optgroup></select><datalist><option>omit</option></datalist></form>`},
		{"hidden formatting", "text/html", "<p><b hidden>omit<p>omit again</b> orchard"},
		{"implied head end", "text/html", `<html><head><title>omit</title><body><p>orchard</p></body>`},
		{"implied paragraph end", "text/html", `<p hidden>omit<p>orchard`},
		{"implied list item end", "text/html", `<ul><li hidden>omit<li>orchard</ul>`},
		{"implied table row end", "text/html", `<table><tr hidden><td>omit<tr><td>orchard</table>`},
		{"saved shadow root", "text/html", `<div><template shadowmode="Open"><p>orchard</p><script>omit</script></template><template>omit</template></div>`},
		{"saved XHTML shadow root", "application/xhtml+xml", `<html><body><div><template shadowmode="CLOSED">orchard</template><template shadowmode="invalid">omit</template><template shadowmode="">omit</template><template>omit</template></div></body></html>`},
		{"dialogs", "text/html", `<dialog>omit</dialog><dialog open>orchard</dialog><dialog open hidden>omit</dialog>`},
		{"XHTML dialogs", "application/xhtml+xml", `<html><body><dialog>omit</dialog><dialog open="">orchard</dialog></body></html>`},
		{"fallback", "text/html", fallback},
		{"XHTML fallback", "application/xhtml+xml", fallback},
		{"empty SVG", "text/html", `<svg/><p>orchard</p>`},
		{"CDATA", "application/xhtml+xml", `<html><body><form><p><![CDATA[orchard]]></p><script><![CDATA[omit]]></script><p hidden="hidden">omit</p></form></body></html>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte("Content-Type: multipart/related; boundary=page\r\n\r\n--page\r\nContent-Type: " + tc.mediaType + "\r\n\r\n" + tc.body + "\r\n--page--\r\n")
			upload := pageUpload(data)
			result, err := document.RenderRendition(t.Context(), provider, upload, mediatest.Authorization(provider.Descriptor(), upload.Metadata()))
			require.NoError(t, err)
			require.Len(t, result.Evidence.Units, 1)
			require.Contains(t, result.Evidence.Units[0].Text, "orchard")
			require.NotContains(t, result.Evidence.Units[0].Text, "omit")
		})
	}
}

func TestMHTMLPageLists(t *testing.T) {
	t.Parallel()
	provider, err := mhtml.New(mhtml.Profile{MaxDocumentBytes: 1 << 20})
	require.NoError(t, err)
	for _, tc := range []struct{ mediaType, list string }{
		{"text/html", `<ol start="7"><li>a<li value="12">b</ol>`},
		{"application/xhtml+xml", `<ol start="7"><li>a</li><li value="12">b</li></ol>`},
	} {
		data := []byte("Content-Type: multipart/related; boundary=x\r\n\r\n--x\r\nContent-Type: " + tc.mediaType + "\r\n\r\n<html><body>" + tc.list + "</body></html>\r\n--x--\r\n")
		upload := pageUpload(data)
		result, err := document.RenderRendition(t.Context(), provider, upload, mediatest.Authorization(provider.Descriptor(), upload.Metadata()))
		require.NoError(t, err)
		require.Equal(t, "7. a\n12) b", result.Evidence.Units[0].Text)
	}
}

func TestMHTMLRejectsMultipleXHTMLRoots(t *testing.T) {
	t.Parallel()
	_, err := document.RenditionMarkdownFromHTML(t.Context(), []byte("<html>first</html><html>second</html>"), true, 100)
	require.Error(t, err)
}

func TestMHTMLPageSections(t *testing.T) {
	t.Parallel()
	const limit = 1 << 20
	provider, err := mhtml.New(mhtml.Profile{MaxDocumentBytes: 2 << 20, SplitSections: true})
	require.NoError(t, err)
	for _, separator := range []string{" ", "</p><p>"} {
		prefix := "title" + separator + strings.Repeat("orchard ", (limit-6)/8)
		data := []byte("Content-Type: multipart/related; boundary=b\r\n\r\n--b\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>" + prefix + "watermelon last</p>\r\n--b--\r\n")
		upload := pageUpload(data)
		auth := mediatest.Authorization(provider.Descriptor(), upload.Metadata())
		auth.MaxTotalResultBytes = 4 << 20
		result, err := document.RenderRendition(t.Context(), provider, upload, auth)
		require.NoError(t, err)
		units := result.Evidence.Units
		require.Greater(t, len(units), 1)
		require.Equal(t, int64(len(units)), result.Receipt.Usage.Units)
		var sections []string
		for _, unit := range units {
			require.LessOrEqual(t, len(unit.Text), limit)
			sections = append(sections, strings.TrimSpace(unit.Text))
		}
		if separator == "</p><p>" {
			require.Equal(t, "title", sections[0])
		}
		require.Equal(t, strings.Replace(prefix, "</p><p>", " ", 1)+"watermelon last", strings.Join(sections, " "))
	}
}
