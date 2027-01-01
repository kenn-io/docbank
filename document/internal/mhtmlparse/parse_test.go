package mhtmlparse

import (
	"testing"

	"github.com/stretchr/testify/require"
)

const envelopeHeader = "MIME-Version: 1.0\r\nContent-Type: multipart/related; boundary=outer"

func archive(params, parts string) []byte {
	return []byte(envelopeHeader + params + "\r\n\r\n--outer\r\n" + parts + "\r\n--outer--\r\n")
}

func TestRootSelectionAndCharset(t *testing.T) {
	t.Parallel()
	limits := Limits{MaxDepth: 2, MaxPageBytes: 100}
	const parts = "Content-Type: text/html\r\nContent-ID: <first>\r\nContent-Transfer-Encoding: 7bit\r\n\r\nfirst page\r\n" +
		"--outer\r\nContent-Type: multipart/alternative; boundary=inner\r\nContent-ID: <second>\r\n\r\n" +
		"--inner\r\nContent-Type: text/plain\r\n\r\nalternative\r\n" +
		"--inner\r\nContent-Type: application/xhtml+xml; charset=windows-1252\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n<p>caf=E9 =80</p>\r\n--inner--"
	for _, tc := range []struct {
		params, want string
		parts, depth int64
	}{
		{"", "first page", 2, 1}, {`; start="<second>"`, "<p>café €</p>", 4, 2},
	} {
		got, err := Parse(t.Context(), archive(tc.params, parts), limits)
		require.NoError(t, err)
		require.Equal(t, tc.want, string(got.HTML))
		require.Equal(t, tc.parts, got.Parts)
		require.Equal(t, tc.depth, got.Depth)
	}
	_, err := Parse(t.Context(), archive(`; start="<missing>"`, parts), limits)
	require.ErrorIs(t, err, ErrMalformed)
}

func TestMHTMLRejectsAmbiguousNestedRoot(t *testing.T) {
	t.Parallel()
	const headers = "Content-Type: multipart/alternative; boundary=inner\r\nContent-ID: <root>\r\nContent-Transfer-Encoding: 7bit\r\n"
	const body = "\r\n\r\n--inner\r\nContent-Type: text/html\r\n\r\npage\r\n--inner--"
	for _, extra := range []string{"Content-Type: text/plain", "Content-ID: <other>", "Content-Transfer-Encoding: base64"} {
		data := archive("; start=\"<root>\"", headers+extra+body)
		_, err := Parse(t.Context(), data, Limits{MaxDepth: 2, MaxPageBytes: 100})
		require.ErrorIs(t, err, ErrMalformed, extra)
	}
}

func TestMHTMLRejectsInvalidParts(t *testing.T) {
	t.Parallel()
	const html = "Content-Type: text/html\r\n\r\npage"
	for name, data := range map[string][]byte{
		"no HTML":             archive("", "Content-Type: text/plain\r\n\r\nplain"),
		"missing close":       []byte(envelopeHeader + "\r\n\r\n--outer\r\n" + html),
		"malformed header":    archive("", "not a header\r\n\r\npage"),
		"unlabeled XHTML":     archive("", "Content-Type: application/xhtml+xml\r\n\r\n<html><body>caf\xe9</body></html>"),
		"invalid XHTML UTF-8": archive("", "Content-Type: application/xhtml+xml; charset=utf-8\r\n\r\n<html>\xff</html>"),
		"XHTML NUL":           archive("", "Content-Type: application/xhtml+xml\r\n\r\n<html>a\x00b</html>"),
		"unknown charset":     archive("", "Content-Type: text/html; charset=bogus\r\n\r\npage"),
		"truncated shift jis": archive("", "Content-Type: application/xhtml+xml; charset=shift_jis\r\n\r\n\x82"),
		"bad base64":          archive("", "Content-Transfer-Encoding: base64\r\n"+html+"!"),
		"bad transfer":        archive("", "Content-Transfer-Encoding: rot13\r\n"+html),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse(t.Context(), data, Limits{MaxDepth: 2, MaxPageBytes: 100})
			require.ErrorIs(t, err, ErrMalformed)
		})
	}
}

func TestMHTMLIgnoresDamagedResources(t *testing.T) {
	t.Parallel()
	const root = "Content-Type: text/html\r\nContent-ID: <page>\r\n\r\nroot"
	for name, asset := range map[string]string{
		"missing type":     "Content-ID: <image>\r\n\r\nasset",
		"malformed type":   "Content-Type: image/png; broken\r\n\r\nasset",
		"truncated base64": "Content-Type: image/png\r\nContent-Transfer-Encoding: base64\r\n\r\nYWJjZ",
		"duplicate ID":     "Content-Type: text/html\r\nContent-ID: <page>\r\n\r\nother",
		"invalid frame":    "Content-Type: text/html; charset=utf-8\r\n\r\npage\xff",
		"unknown transfer": "Content-Type: image/png\r\nContent-Transfer-Encoding: invalid\r\n\r\nasset",
	} {
		t.Run(name, func(t *testing.T) {
			data := archive(`; start="<page>"`, root+"\r\n--outer\r\n"+asset)
			limits := Limits{MaxDepth: 1, MaxPageBytes: 5}
			got, err := Parse(t.Context(), data, limits)
			require.NoError(t, err)
			require.Equal(t, "root", string(got.HTML))
		})
	}
}

func TestMHTMLIgnoresFrameBeforeSelectedRoot(t *testing.T) {
	t.Parallel()
	data := archive(`; start="<page>"`, "Content-Type: text/html; charset=utf-8\r\n\r\n\xff\r\n--outer\r\nContent-Type: text/html\r\nContent-ID: <page>\r\n\r\nroot")
	got, err := Parse(t.Context(), data, Limits{MaxDepth: 1, MaxPageBytes: 4})
	require.NoError(t, err)
	require.Equal(t, "root", string(got.HTML))
}

func TestMHTMLDeclaredEncoding(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ typ, prefix, want string }{
		{"text/html", "", "é"},
		{"text/html", "<meta charset=\"windows-1252\">", "Ã©"},
		{"application/xhtml+xml", "<?xml version=\"1.0\" encoding=\"windows-1252\"?>", "Ã©"},
	} {
		page := archive("", "Content-Type: "+tc.typ+"\r\n\r\n"+tc.prefix+"<html>\xc3\xa9</html>")
		got, err := Parse(t.Context(), page, Limits{MaxDepth: 1, MaxPageBytes: 100})
		require.NoError(t, err)
		require.Equal(t, tc.prefix+"<html>"+tc.want+"</html>", string(got.HTML))
	}
}

func TestMHTMLRecoversDamagedHTML(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ charset, body, want string }{
		{"utf-8", "apple \xff orchard", "apple \ufffd orchard"},
		{"utf-8", "ap\x00ple orchard", "apple orchard"},
		{"shift_jis", "orchard \x82", "orchard \ufffd"},
		{"windows-1252", "apple \x81 orchard", "apple \ufffd orchard"},
	} {
		page := archive("", "Content-Type: text/html; charset="+tc.charset+"\r\n\r\n"+tc.body)
		got, err := Parse(t.Context(), page, Limits{MaxDepth: 1, MaxPageBytes: 100})
		require.NoError(t, err)
		require.Equal(t, tc.want, string(got.HTML))
	}
}
