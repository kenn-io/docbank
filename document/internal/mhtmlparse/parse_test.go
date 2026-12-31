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
		require.Equal(t, int64(23), got.Characters)
		require.Equal(t, int64(2), got.Lines)
	}
	_, err := Parse(t.Context(), archive(`; start="<missing>"`, parts), limits)
	require.ErrorIs(t, err, ErrMalformed)
}

func TestMHTMLRejectsInvalidParts(t *testing.T) {
	t.Parallel()
	const html = "Content-Type: text/html\r\n\r\npage"
	for name, data := range map[string][]byte{
		"no HTML":                archive("", "Content-Type: text/plain\r\n\r\nplain"),
		"missing close":          []byte(envelopeHeader + "\r\n\r\n--outer\r\n" + html),
		"malformed header":       archive("", "not a header\r\n\r\npage"),
		"unknown charset":        archive("", "Content-Type: text/html; charset=bogus\r\n\r\npage"),
		"bad UTF-8 outside root": archive("", html+"\r\n--outer\r\nContent-Type: text/html; charset=utf-8\r\n\r\n\xff"),
		"truncated shift jis":    archive("", "Content-Type: text/html; charset=shift_jis\r\n\r\n\x82"),
		"bad base64":             archive("", "Content-Transfer-Encoding: base64\r\n"+html+"!"),
		"bad transfer":           archive("", "Content-Transfer-Encoding: rot13\r\n"+html),
		"duplicate ID":           archive("", "Content-ID: <p>\r\n"+html+"\r\n--outer\r\nContent-ID: <p>\r\n"+html),
		"addressed mail":         append([]byte("To: reader@example.test\r\n"), archive("", html)...),
		"mail sender":            append([]byte("From: sender@example.test\r\n"), archive("", html)...),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse(t.Context(), data, Limits{MaxParts: 5, MaxDepth: 2, MaxPartBytes: 100, MaxExpandedBytes: 200})
			require.ErrorIs(t, err, ErrMalformed)
		})
	}
}

func TestMHTMLResourceInventory(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body, css string
		external        bool
	}{
		{"local", `<img src="CID:logo%40test"><img src="img/x.png"><a href="#part">text</a><style>b{background:url(img/x.png)}</style>`, `b{background:url(../img/x.png)}`, false},
		{"missing ID", `<img src="cid:missing">`, "", true},
		{"unresolved", `<img src="missing.png">`, "", true},
		{"absolute", `<iframe src="https://example.invalid/remote"></iframe>`, "", true},
		{"inline CSS", `<p style="background:url(//example.invalid/a)">`, "", true},
		{"import", "", `@import "remote.css";`, true},
		{"escaped CSS", "", `a{background:u\72l(https://example.invalid/x)}`, true},
		{"broken CSS", "", `a{background:url('missing)`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parts := "Content-Type: text/html\r\nContent-Location: https://example.test/site/index.html\r\n\r\n<body>" + tc.body + "</body>\r\n" +
				"--outer\r\nContent-Type: image/png\r\nContent-ID: <logo@test>\r\nContent-Location: img/x.png\r\nContent-Transfer-Encoding: binary\r\n\r\n\x00\xff\r\n" +
				"--outer\r\nContent-Type: text/css\r\nContent-Location: styles/site.css\r\n\r\n" + tc.css
			got, err := Parse(t.Context(), archive("", parts), Limits{MaxParts: 3, MaxDepth: 1, MaxPartBytes: 512, MaxExpandedBytes: 1024})
			require.NoError(t, err)
			require.Equal(t, tc.external, got.External)
		})
	}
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
