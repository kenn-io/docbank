package mailbox

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/productionstore"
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

func TestArchiveDOSTime(t *testing.T) {
	t.Parallel()
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	_, err := w.CreateHeader(&zip.FileHeader{Name: "dos.txt", ModifiedDate: 46<<9 | 7<<5 | 1, ModifiedTime: 9 << 11}) //nolint:staticcheck // DOS-only time needs the deprecated fields; Modified would add an extended timestamp.
	require.NoError(t, err)
	// Extended timestamp field (0x5455) with a Unix modification time and no DOS date.
	extra := binary.LittleEndian.AppendUint32([]byte{0x55, 0x54, 5, 0, 1}, 1800000000)
	_, err = w.CreateHeader(&zip.FileHeader{Name: "extended.txt", Extra: extra})
	require.NoError(t, err)
	require.NoError(t, w.Close())

	entries, err := ListArchive(t.Context(), bytes.NewReader(b.Bytes()), int64(b.Len()))
	require.NoError(t, err)
	require.Len(t, entries, 2)
	require.True(t, entries[0].ModifiedIsLocal)
	require.Equal(t, "2026-07-01 09:00:00", entries[0].Modified.Format(time.DateTime))
	require.False(t, entries[1].ModifiedIsLocal)
	require.Equal(t, int64(1800000000), entries[1].Modified.Unix())
}

func TestArchiveDirectoryBounds(t *testing.T) {
	t.Parallel()
	empty := browseZIP(t, zip.Store)
	entries, err := ListArchive(t.Context(), bytes.NewReader(empty), int64(len(empty)))
	require.NoError(t, err)
	require.Empty(t, entries)
	binary.LittleEndian.PutUint32(empty[12:], maxDirectoryBytes+1)
	_, err = ListArchive(t.Context(), bytes.NewReader(empty), int64(len(empty)))
	require.ErrorIs(t, err, productionstore.ErrMailboxLimit)

	names := make([]string, 1001)
	for i := range names {
		names[i] = fmt.Sprintf("mail/%04d.mbox", i)
	}
	raw := browseZIP(t, zip.Store, names...)
	entries, err = ListArchive(t.Context(), bytes.NewReader(raw), int64(len(raw)))
	require.NoError(t, err)
	require.Len(t, entries, len(names))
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
	for i, path := range []string{"x", "x", "a/b", "x_.txt", "bad%FFname", "a_b", "dir", "secret", "other"} {
		require.Equal(t, path, entries[i].Path)
		require.Equal(t, i < 2, entries[i].Ambiguous)
		require.Equal(t, i == 6, entries[i].Directory)
		require.Equal(t, i == 7, entries[i].Encrypted)
		require.Equal(t, i >= 6, entries[i].Unsupported)
		require.False(t, entries[i].ModifiedIsLocal)
		require.Equal(t, "2026-01-02T03:04:05Z", entries[i].Modified.Format(time.RFC3339))
	}
	raw = browseZIP(t, zip.Store, "\x8e\xe2\xe7\xa5\xe2.docx", "\x80\xaa\xe2.docx", "%8E%E2%E7%A5%E2.docx")
	entries, err = ListArchive(t.Context(), bytes.NewReader(raw), int64(len(raw)))
	require.NoError(t, err)
	require.Len(t, entries, 3)
	for i, want := range []string{"%8E%E2%E7%A5%E2.docx", "%80%AA%E2.docx", "%258E%25E2%25E7%25A5%25E2.docx"} {
		require.Equal(t, want, entries[i].Path)
		require.False(t, entries[i].Ambiguous)
	}

	// Out-of-range NTFS timestamps (year > 9999) must be cleared so JSON marshaling never fails.
	var ntfsBuf bytes.Buffer
	ntfsWriter := zip.NewWriter(&ntfsBuf)
	ntfsExtra := make([]byte, 36)
	binary.LittleEndian.PutUint16(ntfsExtra[0:2], 0x000a)
	binary.LittleEndian.PutUint16(ntfsExtra[2:4], 32)
	binary.LittleEndian.PutUint16(ntfsExtra[8:10], 0x0001)
	binary.LittleEndian.PutUint16(ntfsExtra[10:12], 24)
	binary.LittleEndian.PutUint64(ntfsExtra[12:20], uint64(1)<<62)
	w, err := ntfsWriter.CreateHeader(&zip.FileHeader{Name: "future.txt", Method: zip.Store, Extra: ntfsExtra})
	require.NoError(t, err)
	_, err = io.WriteString(w, "sample")
	require.NoError(t, err)
	require.NoError(t, ntfsWriter.Close())
	ntfsRaw := ntfsBuf.Bytes()
	zr, err := zip.NewReader(bytes.NewReader(ntfsRaw), int64(len(ntfsRaw)))
	require.NoError(t, err)
	require.Greater(t, zr.File[0].Modified.UTC().Year(), 9999)
	entries, err = ListArchive(t.Context(), bytes.NewReader(ntfsRaw), int64(len(ntfsRaw)))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.True(t, entries[0].Modified.IsZero())
	_, err = json.Marshal(entries[0])
	require.NoError(t, err)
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
			if tc.name == "stored" {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				require.ErrorIs(t, CopyArchiveEntry(ctx, io.Discard, bytes.NewReader(raw), entries[0]), context.Canceled)
			}
		})
	}
}

func TestArchiveDamagedMemberIsolation(t *testing.T) {
	t.Parallel()
	for _, damage := range []string{"header", "size", "offset", "short header"} {
		t.Run(damage, func(t *testing.T) {
			raw := browseZIP(t, zip.Store, "damaged", "intact")
			switch damage {
			case "header":
				raw[0] = 0
			case "size":
				central := bytes.Index(raw, []byte("PK\x01\x02"))
				binary.LittleEndian.PutUint32(raw[central+20:], uint32(len(raw)))
			default:
				central := bytes.Index(raw, []byte("PK\x01\x02"))
				offset := len(raw) + 1
				if damage == "short header" {
					offset = len(raw) - 1
				}
				binary.LittleEndian.PutUint32(raw[central+42:], uint32(offset))
			}
			entries, err := ListArchive(t.Context(), bytes.NewReader(raw), int64(len(raw)))
			require.NoError(t, err)
			require.Len(t, entries, 2)
			require.Equal(t, "damaged", entries[0].Path)
			require.EqualValues(t, 6, entries[0].Size)
			require.True(t, entries[0].Unsupported)
			require.Zero(t, entries[0].offset)
			require.Zero(t, entries[0].compressed)
			require.Equal(t, "intact", entries[1].Path)
			require.False(t, entries[1].Unsupported)
			var out bytes.Buffer
			require.NoError(t, CopyArchiveEntry(t.Context(), &out, bytes.NewReader(raw), entries[1]))
			require.Equal(t, "sample", out.String())
		})
	}
}

type archiveHeaderReader struct {
	io.ReaderAt

	offset int64
	err    error
	cancel context.CancelFunc
}

func (r archiveHeaderReader) ReadAt(p []byte, off int64) (int, error) {
	if off == r.offset && len(p) == 30 {
		if r.cancel != nil {
			r.cancel()
		}
		if r.err != nil {
			return 0, r.err
		}
	}
	return r.ReaderAt.ReadAt(p, off)
}

func TestArchiveMemberReadFailureAndCancellation(t *testing.T) {
	t.Parallel()
	raw := browseZIP(t, zip.Store, "first", "last")
	second := bytes.Index(raw[4:], []byte("PK\x03\x04")) + 4
	require.Greater(t, second, 4)
	readErr := errors.New("local header read failed")
	_, err := ListArchive(t.Context(), archiveHeaderReader{ReaderAt: bytes.NewReader(raw), offset: int64(second), err: readErr}, int64(len(raw)))
	require.ErrorIs(t, err, readErr)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err = ListArchive(ctx, archiveHeaderReader{ReaderAt: bytes.NewReader(raw), offset: int64(second), cancel: cancel}, int64(len(raw)))
	require.ErrorIs(t, err, context.Canceled)
}

func TestArchiveDirectoryRejectsUncountedRecords(t *testing.T) {
	t.Parallel()
	original := browseZIP(t, zip.Store, "first", "second")
	first := bytes.Index(original, []byte("PK\x01\x02"))
	second := bytes.Index(original[first+4:], []byte("PK\x01\x02")) + first + 4
	require.Greater(t, second, first)
	for _, tc := range []struct {
		name   string
		count  uint16
		length uint32
	}{
		{"one hidden", 1, uint32(second - first)},
		{"all hidden", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := bytes.Clone(original)
			end := raw[len(raw)-22:]
			binary.LittleEndian.PutUint16(end[10:], tc.count)
			binary.LittleEndian.PutUint32(end[12:], tc.length)
			_, err := ListArchive(t.Context(), bytes.NewReader(raw), int64(len(raw)))
			require.ErrorIs(t, err, productionstore.ErrMailboxInvalid)
		})
	}
}
