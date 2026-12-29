package blob

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // F9 requires auxiliary MD5 interoperability metadata.
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/pack"
	"go.kenn.io/kit/packstore"
)

func TestWriteReceiptIncludesAuxiliaryMD5WithoutChangingSHA256Identity(t *testing.T) {
	bs := newTestBlobStoreWithOptions(t, ManagedOptions())
	for name, content := range map[string][]byte{
		"content":  []byte("synthetic auxiliary checksum bytes"),
		"empty":    {},
		"buffered": bytes.Repeat([]byte("synthetic buffered checksum bytes"), 256),
		"streamed": bytes.Repeat([]byte("synthetic streamed checksum bytes"), 4096),
	} {
		t.Run(name, func(t *testing.T) {
			first, err := bs.WriteDetailedContext(t.Context(), bytes.NewReader(content))
			require.NoError(t, err)
			wantSHA256 := sha256.Sum256(content)
			wantMD5 := md5.Sum(content) //nolint:gosec // Explicit auxiliary-checksum expectation.
			assert.Equal(t, hex.EncodeToString(wantSHA256[:]), first.Hash)
			assert.Equal(t, hex.EncodeToString(wantMD5[:]), first.MD5)

			second, err := bs.WriteDetailedContext(t.Context(), bytes.NewReader(content))
			require.NoError(t, err)
			assert.Equal(t, first.Hash, second.Hash)
			assert.Equal(t, first.MD5, second.MD5)
			assert.False(t, second.Created)
		})
	}
}

func newTestBlobStore(t *testing.T) *Store {
	t.Helper()
	return newTestBlobStoreWithOptions(t, Options{})
}

func newTestBlobStoreWithOptions(t *testing.T, opts Options) *Store {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "blobs")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "tmp"), 0o700))
	store, err := newReaderStoreWithOptions(alwaysMemberResolver{}, dir, opts)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return store
}

func testLooseCompression() LooseCompressionOptions {
	return LooseCompressionOptions{
		Enabled:           true,
		MinBytes:          1024,
		MinSavingsPercent: 10,
	}
}

func TestCompressedWriteReceiptAndVerifiedRoundTrip(t *testing.T) {
	bs := newTestBlobStoreWithOptions(t, Options{LooseCompression: testLooseCompression()})
	content := []byte(strings.Repeat("{\"message\":\"compress me\"}\n", 512))
	wantHash := sha256.Sum256(content)
	wantHex := hex.EncodeToString(wantHash[:])

	receipt, err := bs.WriteDetailedContext(t.Context(), bytes.NewReader(content))
	require.NoError(t, err)
	assert.Equal(t, wantHex, receipt.Hash)
	assert.Equal(t, int64(len(content)), receipt.Size)
	assert.Equal(t, packstore.LooseEncodingZstd, receipt.Encoding)
	assert.Less(t, receipt.StoredSize, receipt.Size)
	assert.True(t, receipt.Created)
	assert.True(t, receipt.PackEligible)

	_, err = os.Stat(bs.path(receipt.Hash))
	require.ErrorIs(t, err, fs.ErrNotExist)
	info, err := os.Stat(bs.compressedPath(receipt.Hash))
	require.NoError(t, err)
	assert.Equal(t, receipt.StoredSize, info.Size())

	assertVerifiedBlob(t, bs, receipt.Hash, content)

	listed, err := bs.List(t.Context())
	require.NoError(t, err)
	assert.Equal(t, map[string]int64{receipt.Hash: receipt.StoredSize}, listed)
}

func TestCompressedWriteKeepsSmallObjectRaw(t *testing.T) {
	bs := newTestBlobStoreWithOptions(t, Options{LooseCompression: testLooseCompression()})
	content := []byte("small but repetitive")

	receipt, err := bs.WriteDetailedContext(t.Context(), bytes.NewReader(content))
	require.NoError(t, err)
	wantHash := sha256.Sum256(content)
	assert.Equal(t, hex.EncodeToString(wantHash[:]), receipt.Hash)
	assert.Equal(t, int64(len(content)), receipt.Size)
	assert.Equal(t, packstore.LooseEncodingRaw, receipt.Encoding)
	assert.Equal(t, receipt.Size, receipt.StoredSize)
	require.FileExists(t, bs.path(receipt.Hash))
	require.NoFileExists(t, bs.compressedPath(receipt.Hash))
	assertVerifiedBlob(t, bs, receipt.Hash, content)
}

func TestBufferedDuplicateDoesNotStageContent(t *testing.T) {
	for _, tc := range []struct {
		name     string
		content  []byte
		opts     Options
		encoding packstore.LooseEncoding
	}{
		{"small", []byte("synthetic duplicate content"), ManagedOptions(), packstore.LooseEncodingRaw},
		{"compressed", bytes.Repeat([]byte("a"), 4096), ManagedOptions(), packstore.LooseEncodingZstd},
		{"incompressible", deterministicIncompressibleBytes(16 << 10), ManagedOptions(), packstore.LooseEncodingRaw},
		{"compression-disabled", bytes.Repeat([]byte("a"), 16<<10), Options{}, packstore.LooseEncodingRaw},
		{"buffer-limit", bytes.Repeat([]byte("a"), (64<<10)-1), ManagedOptions(), packstore.LooseEncodingZstd},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bs := newTestBlobStoreWithOptions(t, tc.opts)
			first, err := bs.WriteDetailedContext(t.Context(), bytes.NewReader(tc.content))
			require.NoError(t, err)
			require.Equal(t, tc.encoding, first.Encoding)

			// A duplicate whose bytes are already buffered needs no temporary file.
			// Make staging unavailable to detect an unnecessary second publication.
			require.NoError(t, os.Remove(bs.tmpDir()))
			require.NoError(t, os.WriteFile(bs.tmpDir(), []byte("not a directory"), 0o600))
			second, err := bs.WriteDetailedContext(t.Context(), bytes.NewReader(tc.content))
			require.NoError(t, err)
			assert.Equal(t, first.Hash, second.Hash)
			assert.Equal(t, first.MD5, second.MD5)
			assert.Equal(t, first.Size, second.Size)
			assert.Equal(t, first.Encoding, second.Encoding)
			assert.False(t, second.Created)
			assertVerifiedBlob(t, bs, second.Hash, tc.content)
		})
	}
}

func TestCompressedWriteMinimumAcrossShortReads(t *testing.T) {
	for _, size := range []int{0, 1023, 1024, 1025, 4097, 64 << 10, (64 << 10) + 1} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			bs := newTestBlobStoreWithOptions(t, Options{LooseCompression: testLooseCompression()})
			content := bytes.Repeat([]byte("a"), size)
			receipt, err := bs.WriteDetailedContext(t.Context(),
				iotest.OneByteReader(bytes.NewReader(content)))
			require.NoError(t, err)
			wantEncoding := packstore.LooseEncodingRaw
			if size >= 1024 {
				wantEncoding = packstore.LooseEncodingZstd
			}
			require.Equal(t, wantEncoding, receipt.Encoding)
			assertVerifiedBlob(t, bs, receipt.Hash, content)
		})
	}
}

func TestCompressedWritePreservesReadAheadFailure(t *testing.T) {
	wantErr := errors.New("source read failed")
	wrappedEOF := fmt.Errorf("source failure: %w", io.EOF)
	for _, tc := range []struct {
		name   string
		reader io.Reader
		err    error
	}{
		{"persistent", io.MultiReader(strings.NewReader("short prefix"), iotest.ErrReader(wantErr)), wantErr},
		{"once", iotest.TimeoutReader(strings.NewReader("short prefix")), iotest.ErrTimeout},
		{"wrapped EOF", iotest.ErrReader(wrappedEOF), wrappedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bs := newTestBlobStoreWithOptions(t, Options{LooseCompression: testLooseCompression()})
			_, err := bs.WriteDetailedContext(t.Context(), tc.reader)
			require.ErrorIs(t, err, tc.err)
			blobs, err := bs.List(t.Context())
			require.NoError(t, err)
			require.Empty(t, blobs)
		})
	}
}

func TestCompressedWriteStopsAtFirstEOF(t *testing.T) {
	bs := newTestBlobStoreWithOptions(t, Options{LooseCompression: testLooseCompression()})
	reads := 0
	reader := blobReadFunc(func(p []byte) (int, error) {
		reads++
		if reads == 1 {
			return copy(p, "prefix"), io.EOF
		}
		return copy(p, "later bytes"), io.EOF
	})
	receipt, err := bs.WriteDetailedContext(t.Context(), reader)
	require.NoError(t, err)
	require.Equal(t, 1, reads)
	assertVerifiedBlob(t, bs, receipt.Hash, []byte("prefix"))
}

type blobReadFunc func([]byte) (int, error)

func (read blobReadFunc) Read(p []byte) (int, error) { return read(p) }

func TestCompressedWriteHonorsCancelledReadAhead(t *testing.T) {
	bs := newTestBlobStoreWithOptions(t, Options{LooseCompression: testLooseCompression()})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reads := 0
	reader := blobReadFunc(func(p []byte) (int, error) {
		reads++
		cancel()
		return copy(p, "prefix"), nil
	})
	_, err := bs.WriteDetailedContext(ctx, reader)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, reads)
	blobs, err := bs.List(t.Context())
	require.NoError(t, err)
	require.Empty(t, blobs)
}

func TestCompressedWriteKeepsIncompressibleObjectRaw(t *testing.T) {
	bs := newTestBlobStoreWithOptions(t, Options{LooseCompression: testLooseCompression()})
	content := deterministicIncompressibleBytes(8 << 10)

	receipt, err := bs.WriteDetailedContext(t.Context(), bytes.NewReader(content))
	require.NoError(t, err)
	wantHash := sha256.Sum256(content)
	assert.Equal(t, hex.EncodeToString(wantHash[:]), receipt.Hash)
	assert.Equal(t, int64(len(content)), receipt.Size)
	assert.Equal(t, packstore.LooseEncodingRaw, receipt.Encoding)
	assert.Equal(t, receipt.Size, receipt.StoredSize)
	require.FileExists(t, bs.path(receipt.Hash))
	require.NoFileExists(t, bs.compressedPath(receipt.Hash))
	assertVerifiedBlob(t, bs, receipt.Hash, content)
}

func TestCompressedWriteSkipsVideosAndArchives(t *testing.T) {
	// Make the bytes compressible so the encoding reveals whether we tried zstd.
	tail := bytes.Repeat([]byte("a"), 128<<10)
	var office bytes.Buffer
	zw := zip.NewWriter(&office)
	for _, entry := range []struct {
		name string
		data []byte
	}{
		{"[Content_Types].xml", []byte("<Types/>")},
		{"docProps/thumbnail.jpeg", tail[:8<<10]},
		{"word/document.xml", tail},
	} {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: entry.name, Method: zip.Store})
		require.NoError(t, err)
		_, err = w.Write(entry.data)
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())

	for _, tc := range []struct {
		name    string
		content []byte
		want    packstore.LooseEncoding
	}{
		{"mp4", append([]byte("\x00\x00\x00\x18ftypisom"), tail...), packstore.LooseEncodingRaw},
		{"mov", append([]byte("\x00\x00\x00\x18ftypqt  "), tail...), packstore.LooseEncodingRaw},
		{"zip", append([]byte("PK\x03\x04"), tail...), packstore.LooseEncodingRaw},
		{"office", office.Bytes(), packstore.LooseEncodingZstd},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bs := newTestBlobStoreWithOptions(t, Options{LooseCompression: testLooseCompression()})
			receipt, err := bs.WriteDetailedContext(t.Context(), bytes.NewReader(tc.content))
			require.NoError(t, err)
			assert.Equal(t, tc.want, receipt.Encoding)
			assertVerifiedBlob(t, bs, receipt.Hash, tc.content)
		})
	}
}

func TestLegacyRawLooseObjectRemainsVerifiedReadable(t *testing.T) {
	bs := newTestBlobStoreWithOptions(t, Options{LooseCompression: testLooseCompression()})
	content := []byte(strings.Repeat("legacy raw content\n", 256))
	sum := sha256.Sum256(content)
	hash := hex.EncodeToString(sum[:])
	rawPath := bs.path(hash)
	require.NoError(t, os.MkdirAll(filepath.Dir(rawPath), 0o700))
	require.NoError(t, os.WriteFile(rawPath, content, 0o600))

	assertVerifiedBlob(t, bs, hash, content)

	listed, err := bs.List(t.Context())
	require.NoError(t, err)
	assert.Equal(t, map[string]int64{hash: int64(len(content))}, listed)
}

func TestListCountsBothLooseRepresentations(t *testing.T) {
	bs := newTestBlobStoreWithOptions(t, Options{LooseCompression: testLooseCompression()})
	content := []byte(strings.Repeat("dual representation\n", 256))
	receipt, err := bs.WriteDetailedContext(t.Context(), bytes.NewReader(content))
	require.NoError(t, err)
	require.Equal(t, packstore.LooseEncodingZstd, receipt.Encoding)
	require.NoError(t, os.WriteFile(bs.path(receipt.Hash), content, 0o600))

	listed, err := bs.List(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(len(content))+receipt.StoredSize, listed[receipt.Hash])
}

func TestRepairContextReplacesCorruptLooseContent(t *testing.T) {
	tests := []struct {
		name       string
		options    Options
		content    []byte
		wantEncode packstore.LooseEncoding
	}{
		{
			name:       "raw",
			content:    []byte("trusted raw content\n"),
			wantEncode: packstore.LooseEncodingRaw,
		},
		{
			name:       "zstd",
			options:    Options{LooseCompression: testLooseCompression()},
			content:    []byte(strings.Repeat("trusted compressed content\n", 256)),
			wantEncode: packstore.LooseEncodingZstd,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			bs := newTestBlobStoreWithOptions(t, test.options)
			written, err := bs.WriteDetailedContext(t.Context(), bytes.NewReader(test.content))
			require.NoError(t, err)
			require.Equal(t, test.wantEncode, written.Encoding)

			canonical := bs.path(written.Hash)
			if written.Encoding == packstore.LooseEncodingZstd {
				canonical = bs.compressedPath(written.Hash)
			}
			require.NoError(t, os.WriteFile(canonical, []byte("corrupt"), 0o600))

			repaired, err := bs.RepairContext(t.Context(), written.Hash, written.Size,
				bytes.NewReader(test.content))
			require.NoError(t, err)
			assert.Equal(t, written.Hash, repaired.Hash)
			assert.Equal(t, written.Size, repaired.Size)
			assert.Equal(t, test.wantEncode, repaired.Encoding)
			assert.True(t, repaired.Created)
			assertVerifiedBlob(t, bs, written.Hash, test.content)
		})
	}
}

func TestRepairContextRejectsUntrustedContentWithoutChangingCanonicalBytes(t *testing.T) {
	bs := newTestBlobStore(t)
	trusted := []byte("trusted content\n")
	written, err := bs.WriteDetailedContext(t.Context(), bytes.NewReader(trusted))
	require.NoError(t, err)
	corrupt := []byte("corrupt content\n")
	require.Len(t, corrupt, len(trusted))
	require.NoError(t, os.WriteFile(bs.path(written.Hash), corrupt, 0o600))

	_, err = bs.RepairContext(t.Context(), written.Hash, written.Size,
		bytes.NewReader([]byte("different bytes\n")))
	require.ErrorIs(t, err, packstore.ErrContentMismatch)
	got, err := os.ReadFile(bs.path(written.Hash))
	require.NoError(t, err)
	assert.Equal(t, corrupt, got)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = bs.RepairContext(ctx, written.Hash, written.Size, bytes.NewReader(trusted))
	require.ErrorIs(t, err, context.Canceled)
	got, err = os.ReadFile(bs.path(written.Hash))
	require.NoError(t, err)
	assert.Equal(t, corrupt, got)
}

func TestWriteDoesNotMasqueradeAsRepair(t *testing.T) {
	bs := newTestBlobStore(t)
	trusted := []byte("trusted content\n")
	written, err := bs.WriteDetailedContext(t.Context(), bytes.NewReader(trusted))
	require.NoError(t, err)
	corrupt := []byte("corrupt content\n")
	require.Len(t, corrupt, len(trusted))
	require.NoError(t, os.WriteFile(bs.path(written.Hash), corrupt, 0o600))

	deduplicated, err := bs.WriteDetailedContext(t.Context(), bytes.NewReader(trusted))
	require.NoError(t, err)
	assert.False(t, deduplicated.Created)
	got, err := os.ReadFile(bs.path(written.Hash))
	require.NoError(t, err)
	assert.Equal(t, corrupt, got)
}

func assertVerifiedBlob(t *testing.T, bs *Store, hash string, want []byte) {
	t.Helper()
	stream, logicalSize, err := bs.OpenStreamContext(t.Context(), hash)
	require.NoError(t, err)
	got, err := io.ReadAll(stream)
	require.NoError(t, err)
	assert.Equal(t, int64(len(want)), logicalSize)
	assert.Equal(t, want, got)
	assert.True(t, stream.Verified())
	require.NoError(t, stream.Close())
}

func deterministicIncompressibleBytes(size int) []byte {
	content := make([]byte, 0, size)
	for counter := uint64(0); len(content) < size; counter++ {
		var input [8]byte
		binary.LittleEndian.PutUint64(input[:], counter)
		digest := sha256.Sum256(input[:])
		content = append(content, digest[:]...)
	}
	return content[:size]
}

func TestWriteAcceptsLooseBlobAbovePackingLimit(t *testing.T) {
	bs := newTestBlobStore(t)
	wantSize := MaxPackedBlobBytes + 1
	receipt, err := bs.WriteDetailedContext(t.Context(), io.LimitReader(zeroReader{}, wantSize))
	require.NoError(t, err)
	assert.Equal(t, wantSize, receipt.Size)
	assert.False(t, receipt.PackEligible)

	stream, gotSize, err := bs.OpenStreamContext(t.Context(), receipt.Hash)
	require.NoError(t, err)
	assert.Equal(t, wantSize, gotSize)
	written, err := io.Copy(io.Discard, stream)
	require.NoError(t, err)
	assert.Equal(t, wantSize, written)
	assert.True(t, stream.Verified())
	require.NoError(t, stream.Close())
}

type alwaysMemberResolver struct{}

func (alwaysMemberResolver) Resolve(_ context.Context, _ packstore.Hash) (packstore.Location, error) {
	return packstore.Location{Member: true}, nil
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestWriteAndReadBack(t *testing.T) {
	bs := newTestBlobStore(t)
	content := "hello docbank"
	wantHash := sha256.Sum256([]byte(content))
	wantHex := hex.EncodeToString(wantHash[:])

	hash, size, err := bs.WriteContext(t.Context(), strings.NewReader(content))
	require.NoError(t, err)
	assert.Equal(t, wantHex, hash)
	assert.Equal(t, int64(len(content)), size)

	// Sharded path: blobs/<aa>/<hash>.
	assert.Equal(t, filepath.Join(bs.dir, wantHex[:2], wantHex), bs.path(hash))

	f, err := bs.OpenContext(t.Context(), hash)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	got, err := io.ReadAll(f)
	require.NoError(t, err)
	assert.Equal(t, content, string(got))

	ok, err := bs.Exists(t.Context(), hash)
	require.NoError(t, err)
	assert.True(t, ok)

	// tmp dir is empty after a successful write.
	entries, err := os.ReadDir(filepath.Join(bs.dir, "tmp"))
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestOpenSeekableContextReturnsLogicalSize(t *testing.T) {
	bs := newTestBlobStore(t)
	content := []byte("seekable logical content")
	receipt, err := bs.WriteDetailedContext(t.Context(), bytes.NewReader(content))
	require.NoError(t, err)

	reader, size, err := bs.OpenSeekableContext(t.Context(), receipt.Hash)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	require.Equal(t, int64(len(content)), size)
}

func TestOpenStreamRequiresTerminalVerification(t *testing.T) {
	bs := newTestBlobStore(t)
	content := "stream me completely"
	hash, _, err := bs.WriteContext(t.Context(), strings.NewReader(content))
	require.NoError(t, err)

	partial, size, err := bs.OpenStreamContext(t.Context(), hash)
	require.NoError(t, err)
	assert.Equal(t, int64(len(content)), size)
	buf := make([]byte, 1)
	_, err = partial.Read(buf)
	require.NoError(t, err)
	assert.False(t, partial.Verified())
	require.ErrorIs(t, partial.Close(), pack.ErrVerificationIncomplete)

	complete, size, err := bs.OpenStreamContext(t.Context(), hash)
	require.NoError(t, err)
	got, err := io.ReadAll(complete)
	require.NoError(t, err)
	assert.Equal(t, int64(len(got)), size)
	assert.Equal(t, content, string(got))
	assert.True(t, complete.Verified())
	require.NoError(t, complete.Close())
}

func TestOpenStreamHonorsCancellation(t *testing.T) {
	bs := newTestBlobStore(t)
	hash, _, err := bs.WriteContext(t.Context(), strings.NewReader("cancel this stream"))
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	stream, _, err := bs.OpenStreamContext(ctx, hash)
	require.NoError(t, err)
	cancel()
	_, err = stream.Read(make([]byte, 1))
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, stream.Close(), context.Canceled)
}

func TestOpenStreamDetectsLooseCorruption(t *testing.T) {
	bs := newTestBlobStore(t)
	content := "expected bytes"
	hash, _, err := bs.WriteContext(t.Context(), strings.NewReader(content))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(bs.path(hash), []byte("corrupted data"), 0o600))

	stream, _, err := bs.OpenStreamContext(t.Context(), hash)
	require.NoError(t, err)
	_, err = io.ReadAll(stream)
	require.ErrorIs(t, err, packstore.ErrContentMismatch)
	assert.False(t, stream.Verified())
	require.ErrorIs(t, stream.Close(), packstore.ErrContentMismatch)
}

func TestRemove(t *testing.T) {
	bs := newTestBlobStore(t)
	hash, _, err := bs.WriteContext(t.Context(), strings.NewReader("bye"))
	require.NoError(t, err)

	require.NoError(t, bs.Remove(hash))
	ok, err := bs.Exists(t.Context(), hash)
	require.NoError(t, err)
	assert.False(t, ok)
	// Removing a missing blob is not an error (GC re-run reconciles).
	require.NoError(t, bs.Remove(hash))
}

func TestCleanTmpKeepsGoingPastUnremovableEntry(t *testing.T) {
	bs := newTestBlobStore(t)
	stray := filepath.Join(bs.dir, "tmp", "blob-1")
	stuck := filepath.Join(bs.dir, "tmp", "a-stuck")
	second := filepath.Join(bs.dir, "tmp", "b-blocked")
	require.NoError(t, os.WriteFile(stray, []byte("partial"), 0o600))
	// A non-empty directory stands in for a file held open on Windows.
	for _, path := range []string{stuck, second} {
		require.NoError(t, os.Mkdir(path, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(path, "inner"), []byte("partial"), 0o600))
	}

	retained, err := bs.CleanTmp()
	require.NoError(t, err)
	require.ErrorContains(t, retained, stuck)
	require.ErrorContains(t, retained, second)
	_, err = os.Stat(stray)
	assert.True(t, os.IsNotExist(err))

	for _, path := range []string{stuck, second} {
		require.NoError(t, os.Remove(filepath.Join(path, "inner")))
	}
	retained, err = bs.CleanTmp()
	require.NoError(t, err)
	require.NoError(t, retained)
	_, err = os.Stat(stuck)
	assert.True(t, os.IsNotExist(err))
	_, err = os.Stat(second)
	assert.True(t, os.IsNotExist(err))
}

func TestInvalidHashRejected(t *testing.T) {
	bs := newTestBlobStore(t)

	_, err := bs.OpenContext(t.Context(), "short")
	require.ErrorIs(t, err, ErrInvalidHash)

	ok, err := bs.Exists(t.Context(), "short")
	require.ErrorIs(t, err, ErrInvalidHash)
	assert.False(t, ok)

	err = bs.Remove("short")
	require.ErrorIs(t, err, ErrInvalidHash)
}

func TestWriteSurfacesSyncDirFailure(t *testing.T) {
	bs := newTestBlobStore(t)

	// Pre-create the destination shard dir so MkdirAllSynced's fast path
	// (dir already exists) short-circuits without calling SyncDir itself;
	// otherwise the swapped SyncDir below would fail inside MkdirAllSynced
	// instead of at Write's own post-rename sync.
	content := "x"
	sum := sha256.Sum256([]byte(content))
	wantHash := hex.EncodeToString(sum[:])
	require.NoError(t, os.MkdirAll(filepath.Join(bs.dir, wantHash[:2]), 0o700))

	orig := pack.SyncDir
	pack.SyncDir = func(string) error { return errors.New("boom") }
	t.Cleanup(func() { pack.SyncDir = orig })

	hash, size, err := bs.WriteContext(t.Context(), strings.NewReader(content))
	require.Error(t, err)
	require.ErrorContains(t, err, "sync")

	// A durably-successful write reports (hash, size); on SyncDir failure
	// Write must return the zero values so no caller can mistake this write
	// for a durable success, even though the rename onto the final path
	// already happened before the fsync failed.
	assert.Empty(t, hash)
	assert.Zero(t, size)
}

func TestWriteDedupFastPathSurfacesSyncDirFailure(t *testing.T) {
	bs := newTestBlobStoreWithOptions(t, ManagedOptions())
	content := "dedup me"

	hash1, size1, err := bs.WriteContext(t.Context(), strings.NewReader(content))
	require.NoError(t, err)

	orig := pack.SyncDir
	pack.SyncDir = func(string) error { return errors.New("boom") }
	t.Cleanup(func() { pack.SyncDir = orig })

	// Second write hits the dedup fast path (blob already exists), which
	// must still sync the shard dir and surface a failure there instead of
	// reporting durable success.
	hash2, size2, err := bs.WriteContext(t.Context(), strings.NewReader(content))
	require.Error(t, err)
	require.ErrorContains(t, err, "sync")
	assert.Empty(t, hash2)
	assert.Zero(t, size2)

	// Sanity: the first write did succeed and produced the expected hash.
	sum := sha256.Sum256([]byte(content))
	assert.Equal(t, hex.EncodeToString(sum[:]), hash1)
	assert.NotZero(t, size1)
}

func TestCleanTmpRefusesSymlinkedTmpDir(t *testing.T) {
	bs := newTestBlobStore(t)
	outside := t.TempDir()
	victim := filepath.Join(outside, "keep.txt")
	require.NoError(t, os.WriteFile(victim, []byte("keep"), 0o600))

	tmp := filepath.Join(bs.dir, "tmp")
	require.NoError(t, os.RemoveAll(tmp))
	require.NoError(t, os.Symlink(outside, tmp))

	_, err := bs.CleanTmp()
	require.Error(t, err)
	_, err = os.Stat(victim)
	assert.NoError(t, err, "file behind the symlink must survive")
}

func TestRemoveSurfacesSyncDirFailure(t *testing.T) {
	bs := newTestBlobStore(t)
	hash, _, err := bs.WriteContext(t.Context(), strings.NewReader("gone"))
	require.NoError(t, err)

	orig := pack.SyncDir
	pack.SyncDir = func(string) error { return errors.New("boom") }
	t.Cleanup(func() { pack.SyncDir = orig })

	// A remove whose unlink is not provably durable must fail, so gc keeps
	// the metadata row for a file that could resurface after a crash.
	err = bs.Remove(hash)
	require.Error(t, err)
	require.ErrorContains(t, err, "sync loose removal")

	// The retry finds the file already gone, but the earlier unlink was
	// never durably synced: returning success without a sync would let gc
	// delete the row above a still-volatile unlink.
	err = bs.Remove(hash)
	require.Error(t, err)
	require.ErrorContains(t, err, "sync loose removal")

	// Once syncing works the retry converges, and a blob whose shard dir
	// never existed has no entry to resurface and needs no sync.
	pack.SyncDir = orig
	require.NoError(t, bs.Remove(hash))
	require.NoError(t, bs.Remove(strings.Repeat("f", 64)))
}

func TestWriteRefusesInvalidExistingObject(t *testing.T) {
	bs := newTestBlobStore(t)
	content := "healthy bytes"
	sum := sha256.Sum256([]byte(content))
	hash := hex.EncodeToString(sum[:])
	final := filepath.Join(bs.dir, hash[:2], hash)
	require.NoError(t, os.MkdirAll(filepath.Dir(final), 0o700))

	// A wrong-size regular file is not the content this hash promises.
	// Kit fails closed rather than replacing a path whose identity raced or
	// was tampered with.
	require.NoError(t, os.WriteFile(final, []byte("truncated"), 0o600))
	h, _, err := bs.WriteContext(t.Context(), strings.NewReader(content))
	require.ErrorIs(t, err, packstore.ErrContentMismatch)
	assert.Empty(t, h)
	got, err := os.ReadFile(final)
	require.NoError(t, err)
	assert.Equal(t, "truncated", string(got))

	// A symlink (even to identical bytes) is likewise refused.
	other := filepath.Join(t.TempDir(), "elsewhere")
	require.NoError(t, os.WriteFile(other, []byte(content), 0o600))
	require.NoError(t, os.Remove(final))
	require.NoError(t, os.Symlink(other, final))
	_, _, err = bs.WriteContext(t.Context(), strings.NewReader(content))
	require.ErrorIs(t, err, packstore.ErrContentMismatch)
	fi, err := os.Lstat(final)
	require.NoError(t, err)
	assert.NotZero(t, fi.Mode()&os.ModeSymlink)

	// A directory cannot be replaced by rename: hard error, never a fake
	// dedup success.
	require.NoError(t, os.Remove(final))
	require.NoError(t, os.Mkdir(final, 0o700))
	_, _, err = bs.WriteContext(t.Context(), strings.NewReader(content))
	require.Error(t, err)
}

func (s *Store) compressedPath(hash string) string {
	parsed, err := packstore.ParseHash(hash)
	if err != nil {
		return ""
	}
	return s.layout.CompressedLoosePath(parsed)
}

// cancelAfterContext reports no error for its first live calls to Err, then
// context.Canceled. It ends the context after a walk has started, without a
// timer or a hook in the code under test.
type cancelAfterContext struct {
	context.Context

	live int
}

func (c *cancelAfterContext) Err() error {
	if c.live > 0 {
		c.live--
		return nil
	}
	return context.Canceled
}

func TestListDetailedStopsWhenContextEnds(t *testing.T) {
	t.Run("canceled before the walk reads the blob directory", func(t *testing.T) {
		bs := newTestBlobStore(t)
		// A walk that read the directory would report the missing directory
		// instead of the cancellation.
		require.NoError(t, os.RemoveAll(bs.dir))
		t.Cleanup(func() { require.NoError(t, os.MkdirAll(filepath.Join(bs.dir, "tmp"), 0o700)) })
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		inventory, err := bs.ListDetailed(ctx)
		require.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, inventory)
	})

	bs := newTestBlobStoreWithOptions(t, Options{LooseCompression: testLooseCompression()})
	compressible := []byte(strings.Repeat("dual representation\n", 256))
	dual, err := bs.WriteDetailedContext(t.Context(), bytes.NewReader(compressible))
	require.NoError(t, err)
	require.Equal(t, packstore.LooseEncodingZstd, dual.Encoding)
	require.NoError(t, os.WriteFile(bs.path(dual.Hash), compressible, 0o600))
	small := []byte("small raw blob")
	raw, err := bs.WriteDetailedContext(t.Context(), bytes.NewReader(small))
	require.NoError(t, err)
	require.NotEqual(t, dual.Hash[:2], raw.Hash[:2], "the fixture needs blobs in two shards")

	t.Run("canceled after the walk starts", func(t *testing.T) {
		ctx := &cancelAfterContext{Context: t.Context(), live: 1}
		inventory, err := bs.ListDetailed(ctx)
		require.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, inventory, "a canceled walk must not return a partial inventory")
	})

	t.Run("live context lists every shard", func(t *testing.T) {
		inventory, err := bs.ListDetailed(t.Context())
		require.NoError(t, err)
		assert.Equal(t, map[string]LooseInventory{
			dual.Hash: {StoredBytes: int64(len(compressible)) + dual.StoredSize, Files: 2},
			raw.Hash:  {StoredBytes: int64(len(small)), Files: 1},
		}, inventory)
	})
}
