package emailpdf

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/html"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/emailmime"
)

func decodedHTML(t *testing.T, source, paper string) (HTML, error) {
	t.Helper()
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(source)))
	spool, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	d, err := emailmime.Decode(t.Context(), digest, int64(len(source)), strings.NewReader(source), spool)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	return BuildHTML(t.Context(), d.Evidence, paper, func(ctx context.Context, path string, ref document.EmailArtifactRefV1) (io.ReadCloser, error) {
		return d.OpenArtifact(ctx, path, string(ref.Role))
	})
}

func TestHTMLPreservesHeadersQuotesWhitespaceAndInventory(t *testing.T) {
	source := "Subject: =?UTF-8?Q?R=C3=A9sum=C3=A9?=\r\nFrom: Author <author@example.test>\r\nTo: Reader <reader@example.test>\r\nBcc: Private <private@example.test>\r\nDate: Mon, 01 Jan 2024 12:34:56 +0530\r\nMessage-ID: <one@example.test>\r\nContent-Type: multipart/mixed; boundary=m\r\n\r\n--m\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nHello 世界\r\n  indented\r\n> Full original quote\r\n--m\r\nContent-Type: text/plain\r\nContent-Disposition: attachment; filename=appendix.txt\r\n\r\nsecret attachment bytes\r\n--m--\r\n"
	got, err := decodedHTML(t, source, "A4")
	require.NoError(t, err)
	for _, want := range []string{"Résumé", "author@example.test", "reader@example.test", "private@example.test", "+0530", "one@example.test", "Hello 世界", "  indented", "Full original quote", "appendix.txt", "decoded", "23 bytes", "size:A4 portrait", "margin:12mm", "white-space:pre-wrap", `ul{list-style-type:"• "}ul ul{list-style-type:"– "}`} {
		require.Contains(t, string(got.Bytes), want)
	}
	require.NotContains(t, string(got.Bytes), "secret attachment bytes")
	require.Equal(t, "1.1", got.BodyPath)
}

func TestHTMLSanitizerShowsUnsafeResourcesAndExpandedHiddenQuotes(t *testing.T) {
	source := "Subject: unsafe\r\nDate: nonsense date\r\nContent-Type: text/html; charset=utf-8\r\n\r\n" +
		"<p onclick='alert(1)'>body</p><blockquote hidden style='display:none'>full quote</blockquote>" +
		"<img src='https://example.test/track'><img src='cid:absent'>" +
		"<img src='CID:absent' alt='uppercase CID'><img src='DATA:image/png;base64,AA==' alt='embedded'>" +
		"<script>danger()</script><iframe src='file:///etc/passwd'></iframe><a href='https://example.test/long'>link</a>" +
		"<title>stale draft title</title><a href='HTTPS://example.test/shout'>web</a><a href='MailTo:desk@example.test'>desk</a>" +
		"<ol start=' 7 ' reversed='x\"onload'><li value='-2'>clause</li></ol><ol start='7\" onload=\"x'><li value='99999999999'>junk</li></ol>"
	got, err := decodedHTML(t, source, "Letter")
	require.NoError(t, err)
	s := string(got.Bytes)
	for _, want := range []string{
		"full quote", "nonsense date", "date_invalid", "remote resource", "missing inline image",
		"[missing inline image: uppercase CID]", "[unsupported embedded image: embedded]",
		"active content", "size:Letter portrait", "https://example.test/long",
		"(HTTPS://example.test/shout)", "(MailTo:desk@example.test)",
		`<ol start="7" reversed><li value="-2">clause</li></ol><ol><li>junk</li></ol>`,
	} {
		require.Contains(t, s, want)
	}
	for _, forbidden := range []string{"onclick", "display:none", "<script", "<iframe", "src=\"https:", "src=\"data:", "src=\"DATA:", "file:///etc/passwd", "stale draft title", "onload"} {
		require.NotContains(t, s, forbidden)
	}
}

func TestHTMLEmbedsPercentEncodedInlineImagesAndListsOnlyAttachments(t *testing.T) {
	var picture bytes.Buffer
	require.NoError(t, png.Encode(&picture, image.NewGray(image.Rect(0, 0, 2, 2))))
	encoded := base64.StdEncoding.EncodeToString(picture.Bytes())
	source := "Content-Type: multipart/mixed; boundary=m\r\n\r\n" +
		"--m\r\nContent-Type: multipart/related; boundary=r\r\n\r\n" +
		"--r\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>Report</p><img src=' cid:logo%40example.test ' alt='logo'>\r\n" +
		"--r\r\nContent-Type: image/png\r\nContent-ID: <logo@example.test>\r\nContent-Disposition: inline; filename=logo.png\r\nContent-Transfer-Encoding: base64\r\n\r\n" + encoded + "\r\n" +
		"--r--\r\n" +
		"--m\r\nContent-Type: text/plain\r\nContent-Disposition: attachment; filename=appendix.txt\r\n\r\nappendix\r\n" +
		"--m--\r\n"
	got, err := decodedHTML(t, source, "A4")
	require.NoError(t, err)
	s := string(got.Bytes)
	require.Contains(t, s, `<img alt="logo" src="data:image/png;base64,`+encoded+`">`)
	require.NotContains(t, s, "missing inline image")
	_, inventory, found := strings.Cut(s, "Attachment inventory")
	require.True(t, found)
	require.Contains(t, inventory, "appendix.txt")
	require.NotContains(t, inventory, "logo.png")
}

func TestHTMLListsReferencedPicturesItCannotDraw(t *testing.T) {
	source := "Content-Type: multipart/related; boundary=r\r\n\r\n" +
		"--r\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>Report</p><img src='cid:broken' alt='chart'>\r\n" +
		"--r\r\nContent-Type: image/gif\r\nContent-ID: <broken>\r\nContent-Disposition: inline; filename=chart.gif\r\n\r\nGIF89a not a picture\r\n" +
		"--r--\r\n"
	got, err := decodedHTML(t, source, "A4")
	require.NoError(t, err)
	body, inventory, found := strings.Cut(string(got.Bytes), "Attachment inventory")
	require.True(t, found)
	require.Contains(t, body, "[unsupported inline image: chart]")
	require.Contains(t, inventory, "chart.gif", "a picture the PDF shows only as a placeholder stays in its inventory")
}

func TestHTMLListsPicturesWithCorruptPixelData(t *testing.T) {
	var picture bytes.Buffer
	require.NoError(t, png.Encode(&picture, image.NewGray(image.Rect(0, 0, 2, 2))))
	header := picture.Bytes()[:33] // Signature and IHDR: the size is readable, the pixels are missing.
	source := "Content-Type: multipart/related; boundary=r\r\n\r\n" +
		"--r\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<img src='cid:chart' alt='chart'>\r\n" +
		"--r\r\nContent-Type: image/png\r\nContent-ID: <chart>\r\nContent-Disposition: inline; filename=chart.png\r\nContent-Transfer-Encoding: base64\r\n\r\n" +
		base64.StdEncoding.EncodeToString(header) + "\r\n--r--\r\n"
	got, err := decodedHTML(t, source, "A4")
	require.NoError(t, err)
	body, inventory, found := strings.Cut(string(got.Bytes), "Attachment inventory")
	require.True(t, found)
	require.Contains(t, body, "[unsupported inline image: chart]")
	require.NotContains(t, body, "data:image/png")
	require.Contains(t, inventory, "chart.png")
}

func TestHTMLRejectsIncompleteAndInvalidPageSize(t *testing.T) {
	_, err := decodedHTML(t, "Content-Type: multipart/mixed; boundary=missing\r\n\r\ntruncated", "A4")
	require.Error(t, err)
	_, err = decodedHTML(t, "Content-Type: text/plain\r\n\r\nbody", "A3")
	require.Error(t, err)
}

func TestHTMLRejectsExcessiveParserComplexity(t *testing.T) {
	limits := htmlComplexityLimits{maxTokens: 16, maxAttributes: 16, maxDepth: 8}
	var attributes strings.Builder
	for i := range limits.maxAttributes + 1 {
		fmt.Fprintf(&attributes, "x%d='y' ", i)
	}
	for name, body := range map[string]string{
		"tokens":     strings.Repeat("<br>", limits.maxTokens+1),
		"attributes": "<p " + attributes.String() + ">body</p>",
	} {
		t.Run(name, func(t *testing.T) {
			var out htmlOutput
			err := sanitizeWithLimits(t.Context(), &out, []byte(body), document.EmailMessageV1{}, nil, nil, limits)
			require.ErrorContains(t, err, "complexity limit")
		})
	}
	var out htmlOutput
	require.NoError(t, sanitizeWithLimits(t.Context(), &out, []byte(strings.Repeat("<br>", limits.maxTokens-1)), document.EmailMessageV1{}, nil, nil, limits))

	// The token budget must admit the nested fixture so only the depth guard
	// can reject it. html.Parse adds html and body above the divs.
	depthLimits := htmlComplexityLimits{maxTokens: 64, maxAttributes: 16, maxDepth: 8}
	nested := func(divs int) []byte {
		return []byte(strings.Repeat("<div>", divs) + "body" + strings.Repeat("</div>", divs))
	}
	var deep htmlOutput
	require.ErrorContains(t, sanitizeWithLimits(t.Context(), &deep, nested(depthLimits.maxDepth+1), document.EmailMessageV1{}, nil, nil, depthLimits), "complexity limit")
	var shallow htmlOutput
	require.NoError(t, sanitizeWithLimits(t.Context(), &shallow, nested(4), document.EmailMessageV1{}, nil, nil, depthLimits))
}

func TestHTMLBoundsEscapingAndCIDBeforeAllocation(t *testing.T) {
	var out htmlOutput
	out.WriteString(strings.Repeat("x", maxHTMLBytes-100))
	before := out.Len()
	message := document.EmailMessageV1{SelectedBodyPath: new("1.1"), RelatedGroups: []document.EmailRelatedGroupV1{{BodyPath: new("1.1"), Resources: []document.EmailResourceV1{{CID: new("Image"), State: document.EmailResourceUnique, Candidates: []string{"1.2"}}}}}}
	parts := map[string]document.EmailPartV1{"1.2": {Path: "1.2", DecodeState: document.EmailDecodeDecoded, Payload: &document.EmailArtifactRefV1{Size: 1024}}}
	err := inlineImage(t.Context(), &out, &html.Node{Attr: []html.Attribute{{Key: "src", Val: "CID:Image"}}}, message, parts, func(context.Context, string, document.EmailArtifactRefV1) (io.ReadCloser, error) {
		t.Fatal("oversized CID must be refused before opening or encoding its payload")
		return nil, errors.New("unexpected payload open")
	})
	require.ErrorContains(t, err, "exceeds limit")
	require.Equal(t, before, out.Len())
	out.err = nil
	require.Empty(t, out.escape(strings.Repeat("&", 21)))
	require.ErrorContains(t, out.err, "exceeds limit")
	out.WriteString("must not append after refusal")
	require.Equal(t, before, out.Len())
}

func TestHTMLRendersRecoveredBodies(t *testing.T) {
	for _, source := range []string{
		"Content-Type: text/plain; charset=utf-8\r\n\r\ncafé\x94",
		"Content-Type: multipart/mixed; boundary=m\r\n\r\n--m\r\nContent-Type: text/html; charset=us-ascii\r\n\r\n<p>café\x94</p>\r\n--m--\r\n",
	} {
		got, err := decodedHTML(t, source, "A4")
		require.NoError(t, err)
		require.Contains(t, string(got.Bytes), "café”")
		require.Contains(t, string(got.Bytes), "Warning: The text encoding was guessed")
	}
}
