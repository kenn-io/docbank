package mailbox

import (
	"archive/zip"
	"bufio"
	"compress/flate"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"path"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// ArchiveEntry retains only directory metadata, never a handle to the blob.
type ArchiveEntry struct {
	Path            string    `json:"path"`
	Size            int64     `json:"size"`
	Modified        time.Time `json:"modified"`
	ModifiedIsLocal bool      `json:"modified_is_local,omitempty"`
	Directory       bool      `json:"directory"`
	Ambiguous       bool      `json:"ambiguous"`
	Encrypted       bool      `json:"encrypted"`
	Unsupported     bool      `json:"unsupported"`

	offset, compressed int64
	method             uint16
	crc                uint32
}

func archivePath(name string) string {
	var escaped strings.Builder
	const hex = "0123456789ABCDEF"
	for len(name) > 0 {
		r, n := utf8.DecodeRuneInString(name)
		if r == utf8.RuneError && n == 1 {
			escaped.WriteByte('%')
			escaped.WriteByte(hex[name[0]>>4])
			escaped.WriteByte(hex[name[0]&15])
		} else if r == '%' {
			escaped.WriteString("%25")
		} else {
			escaped.WriteString(name[:n])
		}
		name = name[n:]
	}
	name = strings.Map(func(r rune) rune {
		switch {
		case r == '\\':
			return '/'
		case unicode.IsControl(r), unicode.Is(unicode.Bidi_Control, r):
			return '_'
		}
		return r
	}, escaped.String())
	clean := strings.TrimPrefix(path.Clean("/"+name), "/")
	if clean == "" {
		return "_"
	}
	return clean
}

// ListArchive reads a bounded directory without expanding any entry.
func ListArchive(ctx context.Context, r io.ReaderAt, size int64) ([]ArchiveEntry, error) {
	r, err := preflightDirectory(r, size, maxDirectoryBytes/46, true)
	if err != nil {
		return nil, err
	}
	reader, err := zip.NewReader(r, size)
	// No raw name is ever used as a filesystem path.
	if err != nil && !errors.Is(err, zip.ErrInsecurePath) {
		return nil, fmt.Errorf("open ZIP directory: %w", err)
	}
	entries := make([]ArchiveEntry, len(reader.File))
	seen := make(map[string]int, len(entries))
	for i, f := range reader.File {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		offset, err := f.DataOffset()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if err != nil && !errors.Is(err, zip.ErrFormat) && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, fmt.Errorf("read ZIP entry offset: %w", err)
		}
		size64 := int64(min(f.UncompressedSize64, math.MaxInt64))
		modified := f.Modified.UTC()
		if y := modified.Year(); y < 0 || y > 9999 {
			modified = time.Time{}
		}
		entry := ArchiveEntry{
			Path: archivePath(f.Name), Size: size64, Modified: modified,
			// With a DOS date, archive/zip uses a distinct location for extended
			// timestamps. Without one, even extended timestamps use time.UTC.
			ModifiedIsLocal: f.ModifiedDate != 0 && f.Modified.Location() == time.UTC,
			Directory:       f.Mode().IsDir(), Encrypted: f.Flags&1 != 0,
			Unsupported: !f.Mode().IsRegular() || f.Flags&1 != 0 || (f.Method != zip.Store && f.Method != zip.Deflate),
			method:      f.Method, crc: f.CRC32,
		}
		if err != nil || offset < 0 || offset > size || f.CompressedSize64 > uint64(max(size-offset, 0)) || f.UncompressedSize64 > math.MaxInt64 {
			entry.Unsupported = true
		} else {
			entry.offset = offset
			entry.compressed = int64(f.CompressedSize64) //nolint:gosec // Bounded by size-offset (at most 256 GiB) above.
		}
		if previous, ok := seen[entry.Path]; ok {
			entries[previous].Ambiguous = true
			entry.Ambiguous = true
		}
		seen[entry.Path] = i
		entries[i] = entry
	}
	return entries, nil
}

// CopyArchiveEntry starts at the beginning of the archive. Only the caller
// can verify the enclosing blob after this returns.
func CopyArchiveEntry(ctx context.Context, dst io.Writer, src io.Reader, entry ArchiveEntry) error {
	if entry.Unsupported || entry.Ambiguous || entry.Directory {
		return zip.ErrAlgorithm
	}
	source := contextReader{ctx, src}
	if _, err := io.CopyN(io.Discard, source, entry.offset); err != nil {
		return err
	}
	compressed := &io.LimitedReader{R: source, N: entry.compressed}
	var data io.Reader = compressed
	var buffered *bufio.Reader
	if entry.method == zip.Deflate {
		buffered = bufio.NewReader(compressed)
		inflater := flate.NewReader(buffered)
		defer func() { _ = inflater.Close() }()
		data = inflater
	}
	checksum := crc32.NewIEEE()
	decoded := contextReader{ctx, data}
	n, err := io.Copy(io.MultiWriter(dst, checksum), io.LimitReader(decoded, entry.Size))
	if err != nil {
		return err
	}
	// Probe the inflater separately so a forged length can never send
	// the extra byte to a client or a staging file.
	extra, err := io.Copy(io.Discard, io.LimitReader(decoded, 1))
	if err != nil {
		return err
	}
	if n != entry.Size || extra != 0 || compressed.N != 0 || (buffered != nil && buffered.Buffered() != 0) {
		return zip.ErrFormat
	}
	if checksum.Sum32() != entry.crc {
		return zip.ErrChecksum
	}
	return nil
}
