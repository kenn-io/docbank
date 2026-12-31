package ingest

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDetectMIMEWebArchive(t *testing.T) {
	t.Parallel()
	data := []byte("Subject: " + strings.Repeat("saved page ", 60) + "\r\nMIME-Version: 1.0\r\nContent-Type: multipart/related;\r\n boundary=web\r\n\r\n--web\r\nContent-Type: text/html\r\n\r\n<p>page</p>\r\n--web--\r\n")
	for _, name := range []string{"page.MHTML", "page.mht"} {
		require.Equal(t, "text/plain", DetectMIME(name, data[:min(len(data), MIMESniffBytes(name))]))
	}
	require.Equal(t, "multipart/related", DetectMIME("page.doc", data[:min(len(data), MIMESniffBytes("page.doc"))]))
	require.Equal(t, "multipart/related", DetectMIME("binary.mht", append(data, 0)))
	require.Equal(t, "message/rfc822", DetectMIME("message.eml", data))
	require.NotEqual(t, "multipart/related", DetectMIME("message.doc", append([]byte("To: reader@example.test\r\n"), data...)))
	require.NotEqual(t, "multipart/related", DetectMIME("word.doc", []byte("\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1")))
}
