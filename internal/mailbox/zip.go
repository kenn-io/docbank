package mailbox

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"go.kenn.io/docbank/internal/productionstore"
	"io"
	"os"
	"path"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"
)

type invalidInputError string

func (e invalidInputError) Error() string { return string(e) }
func (invalidInputError) Unwrap() error   { return productionstore.ErrMailboxInvalid }

type ArchiveLimits struct {
	EntryBytes, ExpandedBytes int64
	Entries                   int
}

func DefaultArchiveLimits() ArchiveLimits {
	return ArchiveLimits{EntryBytes: 50 << 30, ExpandedBytes: 200 << 30, Entries: 1000}
}

type Entry struct {
	Index  int       `json:"index"`
	Name   string    `json:"name"`
	SHA256 string    `json:"sha256"`
	Size   int64     `json:"size"`
	File   *zip.File `json:"-"`

	// metadata marks a file that macOS added when it packed a folder. It is
	// listed, because a job stores one hash per listed entry, but never read.
	metadata bool
}

// mailboxes returns the entries that hold messages.
func mailboxes(entries []Entry) []Entry {
	return slices.DeleteFunc(slices.Clone(entries), func(entry Entry) bool { return entry.metadata })
}

const maxDirectoryBytes = 8 << 20

// archiveCommentReader hides end-record signatures inside the ZIP comment.
type archiveCommentReader struct {
	io.ReaderAt

	masked []int64
}

func (r archiveCommentReader) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.ReaderAt.ReadAt(p, off)
	for i := sort.Search(len(r.masked), func(i int) bool { return r.masked[i] >= off }); i < len(r.masked) && r.masked[i]-off < int64(n); i++ {
		p[r.masked[i]-off] = 0
	}
	return n, err
}

// preflightDirectory bounds central-directory work before archive/zip allocates
// its File slice. ZIP64 is supported within the same explicit resource bounds.
func preflightDirectory(r io.ReaderAt, size int64, maxEntries int) (io.ReaderAt, error) {
	if size < 22 || size > productionstore.MailboxContainerBytes || maxEntries < 1 {
		return nil, productionstore.ErrMailboxInvalid
	}
	tail := make([]byte, min(size, int64(65557)))
	if _, err := r.ReadAt(tail, size-int64(len(tail))); err != nil {
		return nil, err
	}
	at := -1
	for i := 0; i+22 <= len(tail); i++ {
		if binary.LittleEndian.Uint32(tail[i:]) == 0x06054b50 {
			if i+22+int(binary.LittleEndian.Uint16(tail[i+20:])) != len(tail) {
				continue
			}
			at = i
			break
		}
	}
	if at < 0 {
		return nil, productionstore.ErrMailboxInvalid
	}
	end := tail[at:]
	if binary.LittleEndian.Uint16(end[4:]) != 0 || binary.LittleEndian.Uint16(end[6:]) != 0 {
		return nil, productionstore.ErrMailboxInvalid
	}
	count := uint64(binary.LittleEndian.Uint16(end[10:]))
	length := uint64(binary.LittleEndian.Uint32(end[12:]))
	offset := uint64(binary.LittleEndian.Uint32(end[16:]))
	endOffset := size - int64(len(tail)) + int64(at)
	directoryEnd := uint64(endOffset) //nolint:gosec // The end record lies within the nonnegative file size.
	if count == 65535 || length == 0xffffffff || offset == 0xffffffff {
		var locator [20]byte
		if endOffset < 20 {
			return nil, productionstore.ErrMailboxInvalid
		}
		if _, err := r.ReadAt(locator[:], endOffset-20); err != nil {
			return nil, err
		}
		if binary.LittleEndian.Uint32(locator[:]) != 0x07064b50 || binary.LittleEndian.Uint32(locator[4:]) != 0 || binary.LittleEndian.Uint32(locator[16:]) != 1 {
			return nil, productionstore.ErrMailboxInvalid
		}
		pos := binary.LittleEndian.Uint64(locator[8:])
		directoryEnd = pos
		if endOffset < 76 || pos > uint64(endOffset-76) {
			return nil, productionstore.ErrMailboxInvalid
		}
		var record [56]byte
		if _, err := r.ReadAt(record[:], int64(pos)); err != nil { //nolint:gosec // pos <= size-56 <= 256 GiB above.
			return nil, err
		}
		if binary.LittleEndian.Uint32(record[:]) != 0x06064b50 || binary.LittleEndian.Uint32(record[16:]) != 0 || binary.LittleEndian.Uint32(record[20:]) != 0 {
			return nil, productionstore.ErrMailboxInvalid
		}
		count = binary.LittleEndian.Uint64(record[32:])
		length = binary.LittleEndian.Uint64(record[40:])
		offset = binary.LittleEndian.Uint64(record[48:])
	}
	if count > uint64(maxEntries) || length > maxDirectoryBytes || offset > uint64(size) || length > uint64(size)-offset {
		return nil, productionstore.ErrMailboxLimit
	}
	// archive/zip first tries the declared offset when it contains a valid
	// header; otherwise it infers the directory start from the end record.
	// Our full record validation below proves the former header is valid.
	if length > directoryEnd {
		return nil, productionstore.ErrMailboxInvalid
	}
	inferred := directoryEnd - length
	if offset > inferred {
		offset = inferred
	} else if offset < inferred {
		var sig [4]byte
		if offset+4 > uint64(size) {
			return nil, productionstore.ErrMailboxInvalid
		}
		if _, err := r.ReadAt(sig[:], int64(offset)); err != nil { //nolint:gosec // offset is bounded by the 256 GiB file size.
			return nil, err
		}
		if binary.LittleEndian.Uint32(sig[:]) != 0x02014b50 {
			offset = inferred
		}
	}
	if offset > uint64(size) || length > uint64(size)-offset {
		return nil, productionstore.ErrMailboxInvalid
	}
	// Validate the declared count against actual bounded records as well.
	var consumed uint64
	var found uint64
	for consumed < length {
		if length-consumed < 46 || found >= uint64(maxEntries) {
			return nil, productionstore.ErrMailboxLimit
		}
		var head [46]byte
		if _, err := r.ReadAt(head[:], int64(offset+consumed)); err != nil { //nolint:gosec // consumed < length <= size-offset; size <= 256 GiB.
			return nil, err
		}
		if binary.LittleEndian.Uint32(head[:]) != 0x02014b50 {
			return nil, productionstore.ErrMailboxInvalid
		}
		record := uint64(46) + uint64(binary.LittleEndian.Uint16(head[28:])) + uint64(binary.LittleEndian.Uint16(head[30:])) + uint64(binary.LittleEndian.Uint16(head[32:]))
		if record > length-consumed {
			return nil, productionstore.ErrMailboxInvalid
		}
		consumed += record
		found++
	}
	if found != count {
		return nil, productionstore.ErrMailboxInvalid
	}
	// archive/zip reads headers until the first non-directory signature,
	// regardless of the count or declared length.
	if offset+length+4 <= uint64(size) {
		var next [4]byte
		if _, err := r.ReadAt(next[:], int64(offset+length)); err != nil { //nolint:gosec // The sum is bounded by the 256 GiB file size.
			return nil, err
		}
		if binary.LittleEndian.Uint32(next[:]) == 0x02014b50 {
			return nil, productionstore.ErrMailboxInvalid
		}
	}
	// A signature overlapping the end record cannot be hidden without
	// changing its fields, so reject that ambiguous case.
	for i := at + 1; i < at+22 && i+22 <= len(tail); i++ {
		if binary.LittleEndian.Uint32(tail[i:]) == 0x06054b50 {
			return nil, productionstore.ErrMailboxInvalid
		}
	}
	// A signature inside the comment may look like another end record to
	// archive/zip. Hide it so it parses the end record validated above.
	masked := []int64{}
	for i := at + 22; i+4 <= len(tail); i++ {
		if binary.LittleEndian.Uint32(tail[i:]) == 0x06054b50 {
			masked = append(masked, size-int64(len(tail))+int64(i))
		}
	}
	return archiveCommentReader{ReaderAt: r, masked: masked}, nil
}
func zipDirectory(r io.ReaderAt, size int64, limits ArchiveLimits) (*zip.Reader, []Entry, error) {
	if limits.Entries > 1000 || limits.EntryBytes <= 0 || limits.EntryBytes > 50<<30 || limits.ExpandedBytes <= 0 || limits.ExpandedBytes > 200<<30 {
		return nil, nil, productionstore.ErrMailboxInvalid
	}
	r, err := preflightDirectory(r, size, limits.Entries)
	if err != nil {
		return nil, nil, err
	}
	archive, err := zip.NewReader(r, size)
	if err != nil {
		return nil, nil, fmt.Errorf("open preflighted ZIP directory: %w", err)
	}
	names := map[string]bool{}
	entries := []Entry{}
	var total int64
	var hasEML, hasZIP, hasOther bool
	// Preview inspects only bounded directory metadata and sampled messages.
	for i, f := range archive.File {
		name := strings.ReplaceAll(f.Name, "\\", "/")
		clean := path.Clean(name)
		if !utf8.ValidString(name) || len(name) > 4096 || strings.ContainsAny(name, "\x00:") ||
			strings.HasPrefix(name, "/") || clean == ".." || strings.HasPrefix(clean, "../") ||
			strings.TrimSuffix(name, "/") != clean || names[clean] ||
			f.Mode()&os.ModeSymlink != 0 || (!f.FileInfo().IsDir() && !f.Mode().IsRegular()) {
			return nil, nil, productionstore.ErrMailboxInvalid
		}
		names[clean] = true
		if f.UncompressedSize64 > uint64(limits.EntryBytes) || f.UncompressedSize64 > uint64(limits.ExpandedBytes-total) {
			return nil, nil, productionstore.ErrMailboxLimit
		}
		size := int64(f.UncompressedSize64) //nolint:gosec // Bounded by EntryBytes above.
		total += size
		if !f.FileInfo().IsDir() {
			metadata := strings.HasPrefix(path.Base(clean), "._") || slices.Contains(strings.Split(clean, "/"), "__MACOSX")
			ext := strings.ToLower(path.Ext(f.Name))
			switch {
			case ext == ".mbox":
				entries = append(entries, Entry{Index: i, Name: name, Size: size, File: f, metadata: metadata})
			case metadata:
			case ext == ".eml":
				hasEML = true
			case ext == ".zip":
				hasZIP = true
			default:
				hasOther = true
			}
		}
	}
	if len(mailboxes(entries)) == 0 {
		switch {
		case hasEML:
			return nil, nil, invalidInputError("ZIP archive has no .mbox files (found .eml files; extract them and import with docbank document add or upload them as files)")
		case hasZIP:
			return nil, nil, invalidInputError("ZIP archive has no .mbox files (nested .zip archives are not unpacked; extract the inner archive first)")
		case hasOther:
			return nil, nil, invalidInputError("ZIP archive has no .mbox files (rename mailbox files inside the archive to end in .mbox, or import an .mbox file directly)")
		default:
			return nil, nil, invalidInputError("ZIP archive has no .mbox files")
		}
	}
	return archive, entries, nil
}

func PreflightZIP(ctx context.Context, r io.ReaderAt, size int64, limits ArchiveLimits) ([]Entry, error) {
	archive, entries, err := zipDirectory(r, size, limits)
	if err != nil {
		return nil, err
	}
	var total int64
	entry := 0
	for i, f := range archive.File {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		stream, err := f.Open()
		if err != nil {
			return nil, fmt.Errorf("open ZIP entry for verification: %w", err)
		}
		h := sha256.New()
		allowed := min(limits.EntryBytes, limits.ExpandedBytes-total)
		n, copyErr := io.Copy(h, io.LimitReader(contextReader{ctx, stream}, allowed+1))
		if err = errors.Join(copyErr, stream.Close()); err != nil {
			return nil, err
		}
		if n > allowed || n != int64(f.UncompressedSize64) { //nolint:gosec // Declared size was bounded by the <=50 GiB entry limit above.
			return nil, productionstore.ErrMailboxLimit
		}
		total += n
		if entry < len(entries) && entries[entry].Index == i {
			entries[entry].SHA256 = hex.EncodeToString(h.Sum(nil))
			entry++
		}
	}
	return entries, nil
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}
