package mhtmlparse

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const envelopeHeader = "MIME-Version: 1.0\r\nContent-Type: multipart/related; boundary=outer"

func archive(params, parts string) []byte {
	return []byte(envelopeHeader + params + "\r\n\r\n--outer\r\n" + parts + "\r\n--outer--\r\n")
}

func TestRootSelectionAndCharset(t *testing.T) {
	t.Parallel()
	limits := Limits{MaxParts: 4, MaxDepth: 2, MaxPartBytes: 100, MaxExpandedBytes: 200}
	const parts = "Content-Type: text/html\r\nContent-ID: <first>\r\nContent-Transfer-Encoding: 7bit\r\n\r\nfirst page\r\n" +
		"--outer\r\nContent-Type: multipart/alternative; boundary=inner\r\nContent-ID: <second>\r\n\r\n" +
		"--inner\r\nContent-Type: text/plain\r\n\r\nalternative\r\n" +
		"--inner\r\nContent-Type: application/xhtml+xml; charset=windows-1252\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n<p>caf=E9 =80</p>\r\n--inner--"
	for _, tc := range []struct{ params, want string }{
		{"", "first page"}, {`; start="<second>"`, "<p>café €</p>"},
	} {
		got, err := Parse(t.Context(), archive(tc.params, parts), limits)
		require.NoError(t, err)
		require.Equal(t, tc.want, string(got.HTML))
		require.Equal(t, int64(4), got.Parts)
		require.Equal(t, int64(2), got.Depth)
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
		_, err := Parse(t.Context(), data, Limits{MaxParts: 2, MaxDepth: 2, MaxPartBytes: 100, MaxExpandedBytes: 200})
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
		"invalid root UTF-8":  archive("", "Content-Type: text/html; charset=utf-8\r\n\r\n\xff"),
		"unknown charset":     archive("", "Content-Type: text/html; charset=bogus\r\n\r\npage"),
		"truncated shift jis": archive("", "Content-Type: text/html; charset=shift_jis\r\n\r\n\x82"),
		"bad base64":          archive("", "Content-Transfer-Encoding: base64\r\n"+html+"!"),
		"bad transfer":        archive("", "Content-Transfer-Encoding: rot13\r\n"+html),
		"addressed mail":      append([]byte("To: reader@example.test\r\n"), archive("", html)...),
		"mail sender":         append([]byte("From: sender@example.test\r\n"), archive("", html)...),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse(t.Context(), data, Limits{MaxParts: 5, MaxDepth: 2, MaxPartBytes: 100, MaxExpandedBytes: 200})
			if name == "addressed mail" || name == "mail sender" {
				require.ErrorIs(t, err, ErrNotArchive)
			} else {
				require.ErrorIs(t, err, ErrMalformed)
			}
		})
	}
}

func TestMHTMLIgnoresDamagedResourcesWithinBounds(t *testing.T) {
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
			limits := Limits{MaxParts: 2, MaxDepth: 1, MaxPartBytes: 5, MaxExpandedBytes: 9}
			got, err := Parse(t.Context(), data, limits)
			require.NoError(t, err)
			require.Equal(t, "root", string(got.HTML))
			require.Equal(t, int64(9), got.ExpandedBytes)
			limits.MaxExpandedBytes--
			_, err = Parse(t.Context(), data, limits)
			require.ErrorIs(t, err, ErrExpandedBytes)
			limits.MaxPartBytes--
			_, err = Parse(t.Context(), data, limits)
			require.ErrorIs(t, err, ErrPartBytes)
		})
	}
}

func TestMHTMLIgnoresFrameBeforeSelectedRoot(t *testing.T) {
	t.Parallel()
	data := archive(`; start="<page>"`, "Content-Type: text/html; charset=utf-8\r\n\r\n\xff\r\n--outer\r\nContent-Type: text/html\r\nContent-ID: <page>\r\n\r\nroot")
	got, err := Parse(t.Context(), data, Limits{MaxParts: 2, MaxDepth: 1, MaxPartBytes: 4, MaxExpandedBytes: 5})
	require.NoError(t, err)
	require.Equal(t, "root", string(got.HTML))
}

func TestLooksLikeRequiresArchiveEnvelope(t *testing.T) {
	t.Parallel()
	page := archive("", "Content-Type: text/html\r\n\r\npage")
	require.True(t, LooksLike(append([]byte("From: <Saved by Blink>\r\n"), page...)))
	for _, data := range [][]byte{
		[]byte("From: sender@example.test\r\nSubject: Hello\r\n\r\n" + string(page)),
		[]byte(strings.Replace(string(page), "boundary=outer", "boundary=other", 1)),
		[]byte(strings.Replace(string(page), "multipart/related", "multipart/mixed", 1)),
		[]byte("Subject: " + strings.Repeat("x", MaxHeaderBytes) + "\r\n" + string(page)),
	} {
		require.False(t, LooksLike(data))
	}
}

func TestMHTMLDeclaredEncoding(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ typ, prefix, want string }{
		{"text/html", "", "é"},
		{"text/html", "<meta charset=\"windows-1252\">", "Ã©"},
		{"application/xhtml+xml", "<?xml version=\"1.0\" encoding=\"windows-1252\"?>", "Ã©"},
	} {
		page := archive("", "Content-Type: "+tc.typ+"\r\n\r\n"+tc.prefix+"<html>\xc3\xa9</html>")
		got, err := Parse(t.Context(), page, Limits{MaxParts: 1, MaxDepth: 1, MaxPartBytes: 100, MaxExpandedBytes: 100})
		require.NoError(t, err)
		require.Equal(t, tc.prefix+"<html>"+tc.want+"</html>", string(got.HTML))
	}
}
