package mailbox

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/productionstore"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const separator = "From sender@example.test Sat Sep 12 10:00:00 2026\n"

func TestMailboxDialectOccurrencesAndOversizeRecovery(t *testing.T) {
	source := separator + "Subject: duplicate\nMessage-ID: <same@example.test>\n\n>From first\n>>From second\n" + separator + "Subject: duplicate\nMessage-ID: <same@example.test>\n\n>From first\n>>From second\n"
	for _, dialect := range []string{"mboxrd", "mboxo"} {
		t.Run(dialect, func(t *testing.T) {
			spool, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			r, err := NewScanner(strings.NewReader(source), dialect, spool, 128<<20)
			require.NoError(t, err)
			var hashes []string
			for i := range 2 {
				m, err := r.Next(t.Context())
				require.NoError(t, err)
				require.Equal(t, int64(i+1), m.Sequence)
				require.Equal(t, int64(i*len(source)/2), m.Start)
				require.Equal(t, hashBytes([]byte(source[i*len(source)/2:(i+1)*len(source)/2])), m.RawSHA256)
				content, err := io.ReadAll(m.EML)
				require.NoError(t, err)
				require.Contains(t, string(content), "\nFrom first\n")
				if dialect == "mboxrd" {
					require.Contains(t, string(content), "\n>From second\n")
				} else {
					require.Contains(t, string(content), "\n>>From second\n")
				}
				require.Equal(t, hashBytes(content), m.EMLSHA256)
				hashes = append(hashes, m.EMLSHA256)
				require.NoError(t, m.Close())
			}
			require.Equal(t, hashes[0], hashes[1])
			_, err = r.Next(t.Context())
			require.ErrorIs(t, err, io.EOF)
			files, err := os.ReadDir(spool)
			require.NoError(t, err)
			require.Empty(t, files)
		})
	}
	spool, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	r, err := NewScanner(strings.NewReader(separator+"Subject: huge\n\n"+strings.Repeat("x", 200000)+"\n"+separator+"Subject: good\n\nhello\n"), "mboxrd", spool, 100)
	require.NoError(t, err)
	first, err := r.Next(t.Context())
	require.NoError(t, err)
	require.Equal(t, "message_too_large", first.Rejection)
	require.Nil(t, first.EML)
	require.Equal(t, int64(len("Subject: huge\n\n")+200001), first.EMLSize)
	require.Equal(t, hashBytes([]byte("Subject: huge\n\n"+strings.Repeat("x", 200000)+"\n")), first.EMLSHA256)
	next, err := r.Next(t.Context())
	require.NoError(t, err)
	require.Empty(t, next.Rejection)
	require.NoError(t, next.Close())
	invalid, err := NewScanner(strings.NewReader("not a mailbox\n"), "mboxrd", spool, 100)
	require.NoError(t, err)
	_, err = invalid.Next(t.Context())
	require.Error(t, err)
}

func TestTakeoutPreflightCRCAndForgedDirectoryCounts(t *testing.T) {
	original := syntheticZIP(t, "Takeout/Mail/All.mbox", 0600, separator+"Subject: Synthetic\n\nBody\n")
	central := bytes.Index(original, []byte{'P', 'K', 1, 2})
	require.Positive(t, central)
	badCRC := bytes.Clone(original)
	binary.LittleEndian.PutUint32(badCRC[central+16:], 0)
	_, err := PreflightZIP(t.Context(), bytes.NewReader(badCRC), int64(len(badCRC)), DefaultArchiveLimits())
	require.ErrorIs(t, err, zip.ErrChecksum)
	for _, count := range []uint16{0, 2, 1001} {
		bad := bytes.Clone(original)
		binary.LittleEndian.PutUint16(bad[len(bad)-12:], count)
		_, err = PreflightZIP(t.Context(), bytes.NewReader(bad), int64(len(bad)), DefaultArchiveLimits())
		require.Error(t, err)
	}
	limits := DefaultArchiveLimits()
	limits.Entries++
	_, err = PreflightZIP(t.Context(), bytes.NewReader(original), int64(len(original)), limits)
	require.ErrorIs(t, err, productionstore.ErrMailboxInvalid)
	// A valid small ZIP64 archive exercises the same path as large offsets,
	// without claiming this fixture measures multi-gigabyte throughput.
	end := original[len(original)-22:]
	z64 := bytes.Clone(original[:len(original)-22])
	position := len(z64)
	record := make([]byte, 56)
	binary.LittleEndian.PutUint32(record, 0x06064b50)
	binary.LittleEndian.PutUint64(record[4:], 44)
	binary.LittleEndian.PutUint64(record[24:], 1)
	binary.LittleEndian.PutUint64(record[32:], 1)
	binary.LittleEndian.PutUint64(record[40:], uint64(binary.LittleEndian.Uint32(end[12:])))
	binary.LittleEndian.PutUint64(record[48:], uint64(binary.LittleEndian.Uint32(end[16:])))
	z64 = append(z64, record...)
	locator := make([]byte, 20)
	binary.LittleEndian.PutUint32(locator, 0x07064b50)
	binary.LittleEndian.PutUint64(locator[8:], uint64(position))
	binary.LittleEndian.PutUint32(locator[16:], 1)
	z64 = append(z64, locator...)
	end = bytes.Clone(end)
	binary.LittleEndian.PutUint16(end[8:], 65535)
	binary.LittleEndian.PutUint16(end[10:], 65535)
	binary.LittleEndian.PutUint32(end[12:], 0xffffffff)
	binary.LittleEndian.PutUint32(end[16:], 0xffffffff)
	z64 = append(z64, end...)
	entries, err := PreflightZIP(t.Context(), bytes.NewReader(z64), int64(len(z64)), DefaultArchiveLimits())
	require.NoError(t, err)
	require.Len(t, entries, 1)
	listing, err := ListArchive(t.Context(), bytes.NewReader(z64), int64(len(z64)))
	require.NoError(t, err)
	require.Len(t, listing, 1)
	require.Equal(t, entries[0].Name, listing[0].Path)
}
func syntheticZIP(t *testing.T, name string, mode os.FileMode, content string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	h := &zip.FileHeader{Name: name, Method: zip.Deflate}
	h.SetMode(mode)
	entry, err := w.CreateHeader(h)
	require.NoError(t, err)
	_, err = io.WriteString(entry, content)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return b.Bytes()
}
func TestTakeoutPreflightRejectsUnsafeAndActualExpansion(t *testing.T) {
	for _, name := range []string{"../escape.mbox", "/absolute.mbox", "C:/drive.mbox", "a/../../escape.mbox"} {
		b := syntheticZIP(t, name, 0600, separator+"Subject: A\n\nBody\n")
		_, err := PreflightZIP(t.Context(), bytes.NewReader(b), int64(len(b)), DefaultArchiveLimits())
		require.Error(t, err)
	}
	b := syntheticZIP(t, "Takeout/Mail/All mail.mbox", os.ModeSymlink|0600, "target")
	_, err := PreflightZIP(t.Context(), bytes.NewReader(b), int64(len(b)), DefaultArchiveLimits())
	require.Error(t, err)
	b = syntheticZIP(t, "Takeout/Mail/All mail.mbox", 0600, separator+"Subject: A\n\nBody\n")
	entries, err := PreflightZIP(t.Context(), bytes.NewReader(b), int64(len(b)), DefaultArchiveLimits())
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, hashBytes([]byte(separator+"Subject: A\n\nBody\n")), entries[0].SHA256)
	limits := DefaultArchiveLimits()
	limits.ExpandedBytes = 10
	_, err = PreflightZIP(t.Context(), bytes.NewReader(b), int64(len(b)), limits)
	require.Error(t, err)
	b = syntheticZIP(t, "readme.txt", 0600, "no messages")
	_, err = PreflightZIP(t.Context(), bytes.NewReader(b), int64(len(b)), DefaultArchiveLimits())
	require.Error(t, err)
}

func TestTakeoutPreflightDirectoryVariants(t *testing.T) {
	t.Parallel()
	original := syntheticZIP(t, "Takeout/Mail/All.mbox", 0600, separator+"Subject: Synthetic\n\nBody\n")
	comment := bytes.Repeat([]byte{'x'}, 40)
	copy(comment[2:], "PK\x05\x06")
	binary.LittleEndian.PutUint16(comment[22:], 1000) // false signature with truncated comment
	withComment := bytes.Clone(original)
	binary.LittleEndian.PutUint16(withComment[len(withComment)-2:], uint16(len(comment)))
	withComment = append(withComment, comment...)
	aligned := bytes.Clone(original)
	binary.LittleEndian.PutUint16(aligned[len(aligned)-2:], 22)
	aligned = append(aligned, []byte("PK\x05\x06"+strings.Repeat("\x00", 18))...)
	prefixed := append([]byte("synthetic prefix"), original...)
	end := len(original) - 22
	signed := append(bytes.Clone(original[:end]), []byte{'P', 'K', 5, 5, 0, 0}...)
	signed = append(signed, original[end:]...)
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"comment", withComment}, {"aligned comment", aligned}, {"prefix", prefixed}, {"signature", signed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entries, err := PreflightZIP(t.Context(), bytes.NewReader(tc.data), int64(len(tc.data)), DefaultArchiveLimits())
			require.NoError(t, err)
			require.Len(t, entries, 1)
			listing, err := ListArchive(t.Context(), bytes.NewReader(tc.data), int64(len(tc.data)))
			require.NoError(t, err)
			require.Len(t, listing, 1)
		})
	}
	// A later self-consistent end record must not let the preflight check
	// different records from those archive/zip parses.
	forged := bytes.Clone(withComment)
	fake := len(original) + 2
	clear(forged[fake+4 : fake+22])
	binary.LittleEndian.PutUint16(forged[fake+10:], 1)
	binary.LittleEndian.PutUint16(forged[fake+20:], uint16(len(forged)-fake-22))
	listing, err := ListArchive(t.Context(), bytes.NewReader(forged), int64(len(forged)))
	require.NoError(t, err)
	require.Len(t, listing, 1)
	require.Equal(t, "Takeout/Mail/All.mbox", listing[0].Path)
}

func TestMailboxScannerRecognizesUUCPAndQuotedSenderSeparators(t *testing.T) {
	t.Parallel()
	spool, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	source := strings.Join([]string{
		"From alice Sat Sep 12 10:00:00 2026 remote from mail.example.com",
		"Subject: First UUCP",
		"",
		"Body one.",
		`From "the team" we heard on Tue Mar  5 10:15:00 2024`,
		`From "unclosed@example.com Tue Mar  5 10:15:00 2024`,
		"From alice Sat Sep 12 10:00:00 2026 remote from",
		"From bob Sat Sep 12 10:01:00 EST 1995 remote from hosta!hostb",
		"Subject: Second UUCP",
		"",
		"Body two.",
		`From "john smith"@example.com Tue Mar  5 10:15:00 2024`,
		"Subject: Quoted sender",
		"",
		"Body three.",
		`From "john \"j\" smith"@example.com Tue Mar  5 10:16:00 2024 remote from relay.example.com`,
		"Subject: Escaped quoted sender and UUCP",
		"",
		"Body four.",
		`From <"jane doe"@example.com> Tue Mar  5 10:17:00 2024`,
		"Subject: Angle quoted sender",
		"",
		"Body five.",
		"",
	}, "\n")
	scanner, err := NewScanner(strings.NewReader(source), "mboxrd", spool, 128<<20)
	require.NoError(t, err)
	wantSubjects := []string{
		"Subject: First UUCP",
		"Subject: Second UUCP",
		"Subject: Quoted sender",
		"Subject: Escaped quoted sender and UUCP",
		"Subject: Angle quoted sender",
	}
	for i, want := range wantSubjects {
		m, err := scanner.Next(t.Context())
		require.NoError(t, err)
		require.Equal(t, int64(i+1), m.Sequence)
		body, err := io.ReadAll(m.EML)
		require.NoError(t, err)
		require.NoError(t, m.Close())
		require.Contains(t, string(body), want)
		if i == 0 {
			require.Contains(t, string(body), `From "the team" we heard`)
			require.Contains(t, string(body), `From "unclosed@example.com`)
			require.Contains(t, string(body), "remote from\n")
		}
	}
	_, err = scanner.Next(t.Context())
	require.ErrorIs(t, err, io.EOF)
}

func TestMailboxUnsupportedInputsExplainWhy(t *testing.T) {
	t.Parallel()
	spool, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	for _, tc := range []struct {
		name    string
		content string
		want    string
	}{
		{"single eml", "From: sender@example.test\r\nSubject: Single\r\n\r\nBody\r\n", "single .eml message"},
		{"single eml with bom", "\xef\xbb\xbfDelivered-To: a@example.test\r\nSubject: BOM\r\n\r\nBody\r\n", "docbank document add"},
		{"outlook pst", "!BDN" + strings.Repeat("\x00", 64) + "\n", "Outlook .pst"},
		{"outlook pst long line", "!BDN" + strings.Repeat("x", 70000), "Outlook .pst"},
		{"zip passed as mbox", string(syntheticZIP(t, "mail.mbox", 0600, separator+"Subject: A\n\nBody\n")), "ZIP archive"},
		{"plain text", "not a mailbox\n", `expected a "From " message separator`},
		{"empty file", "", "mailbox file is empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := NewScanner(strings.NewReader(tc.content), "mboxrd", spool, 128<<20)
			require.NoError(t, err)
			_, err = s.Next(t.Context())
			require.ErrorIs(t, err, productionstore.ErrMailboxInvalid)
			require.ErrorContains(t, err, tc.want)
		})
	}

	for _, tc := range []struct {
		name    string
		entry   string
		content string
		want    string
	}{
		{"zip of eml", "mail/one.eml", "From: a@example.test\n\nHi\n", "found .eml files"},
		{"nested zip", "inner.zip", "PK\x03\x04", "nested .zip archives"},
		{"extensionless thunderbird", "Thunderbird/Inbox", separator + "Subject: A\n\nBody\n", "end in .mbox"},
		{"macos metadata only", "__MACOSX/._All.mbox", "metadata", "ZIP archive has no .mbox files"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archive := syntheticZIP(t, tc.entry, 0600, tc.content)
			_, err := PreflightZIP(t.Context(), bytes.NewReader(archive), int64(len(archive)), DefaultArchiveLimits())
			require.ErrorIs(t, err, productionstore.ErrMailboxInvalid)
			require.ErrorContains(t, err, tc.want)
		})
	}

	var emptyZIP bytes.Buffer
	zw := zip.NewWriter(&emptyZIP)
	require.NoError(t, zw.Close())
	_, err = PreflightZIP(t.Context(), bytes.NewReader(emptyZIP.Bytes()), int64(emptyZIP.Len()), DefaultArchiveLimits())
	require.ErrorIs(t, err, productionstore.ErrMailboxInvalid)
	require.ErrorContains(t, err, "ZIP archive has no .mbox files")
}
