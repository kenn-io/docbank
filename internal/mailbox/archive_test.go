package mailbox

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/store"
)

func browseZIP(t *testing.T, method uint16, names ...string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for _, name := range names {
		entry, err := w.CreateHeader(&zip.FileHeader{Name: name, Method: method, Modified: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)})
		require.NoError(t, err)
		if !strings.HasSuffix(name, "/") {
			_, err = io.WriteString(entry, "sample")
			require.NoError(t, err)
		}
	}
	require.NoError(t, w.Close())
	return b.Bytes()
}

func TestArchiveDirectoryBounds(t *testing.T) {
	t.Parallel()
	empty := browseZIP(t, zip.Store)
	entries, err := ListArchive(t.Context(), bytes.NewReader(empty), int64(len(empty)))
	require.NoError(t, err)
	require.Empty(t, entries)
	binary.LittleEndian.PutUint32(empty[12:], maxDirectoryBytes+1)
	_, err = ListArchive(t.Context(), bytes.NewReader(empty), int64(len(empty)))
	require.ErrorIs(t, err, store.ErrMailboxLimit)

	names := make([]string, 1001)
	for i := range names {
		names[i] = fmt.Sprintf("mail/%04d.mbox", i)
	}
	raw := browseZIP(t, zip.Store, names...)
	entries, err = ListArchive(t.Context(), bytes.NewReader(raw), int64(len(raw)))
	require.NoError(t, err)
	require.Len(t, entries, len(names))
	_, err = PreflightZIP(t.Context(), bytes.NewReader(raw), int64(len(raw)), DefaultArchiveLimits())
	require.ErrorIs(t, err, store.ErrMailboxLimit)
	limits := DefaultArchiveLimits()
	limits.Entries++
	_, err = PreflightZIP(t.Context(), bytes.NewReader(raw), int64(len(raw)), limits)
	require.ErrorIs(t, err, store.ErrMailboxInvalid)

	// A short directory claim must not cause archive/zip to read at a
	// different base offset from the validated records.
	clear(raw[len(raw)-14 : len(raw)-6])
	_, err = ListArchive(t.Context(), bytes.NewReader(raw), int64(len(raw)))
	require.ErrorIs(t, err, store.ErrMailboxInvalid)
}

func TestArchiveSafePathsAndFlags(t *testing.T) {
	t.Parallel()
	raw := browseZIP(t, zip.Store, "../x", "/x", "a\\b", "x\u202e.txt", "bad\xffname", "a\x00b", "dir/", "secret", "other")
	last := bytes.LastIndex(raw, []byte("PK\x01\x02"))
	prev := bytes.LastIndex(raw[:last], []byte("PK\x01\x02"))
	raw[prev+8] |= 1
	binary.LittleEndian.PutUint16(raw[last+10:], 99)
	entries, err := ListArchive(t.Context(), bytes.NewReader(raw), int64(len(raw)))
	require.NoError(t, err)
	require.Len(t, entries, 9)
	for i, path := range []string{"x", "x", "a/b", "x_.txt", "bad\ufffdname", "a_b", "dir", "secret", "other"} {
		require.Equal(t, path, entries[i].Path)
		require.Equal(t, i < 2, entries[i].Ambiguous)
		require.Equal(t, i == 6, entries[i].Directory)
		require.Equal(t, i == 7, entries[i].Encrypted)
		require.Equal(t, i >= 6, entries[i].Unsupported)
		require.Equal(t, "2026-01-02T03:04:05Z", entries[i].Modified.Format(time.RFC3339))
	}
}

func TestArchiveEntryVerification(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		method uint16
		size   uint32
		want   string
		err    error
	}{
		{"stored", zip.Store, 6, "sample", nil},
		{"deflated", zip.Deflate, 6, "sample", nil},
		{"empty claim", zip.Deflate, 0, "", zip.ErrFormat},
		{"overrun", zip.Deflate, 3, "sam", zip.ErrFormat},
		{"short", zip.Store, 7, "sample", zip.ErrFormat},
		{"crc", zip.Deflate, 6, "sample", zip.ErrChecksum},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := browseZIP(t, tc.method, "file")
			central := bytes.Index(raw, []byte("PK\x01\x02"))
			binary.LittleEndian.PutUint32(raw[central+24:], tc.size)
			if errors.Is(tc.err, zip.ErrChecksum) {
				clear(raw[central+16 : central+20])
			}
			entries, err := ListArchive(t.Context(), bytes.NewReader(raw), int64(len(raw)))
			require.NoError(t, err)
			var out bytes.Buffer
			err = CopyArchiveEntry(t.Context(), &out, bytes.NewReader(raw), entries[0])
			require.ErrorIs(t, err, tc.err)
			require.Equal(t, tc.want, out.String())
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			require.ErrorIs(t, CopyArchiveEntry(ctx, io.Discard, bytes.NewReader(raw), entries[0]), context.Canceled)
		})
	}
}
