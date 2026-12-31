package blob

import (
	"context"
	"encoding/binary"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/packstore"
	"golang.org/x/sys/unix"
)

type readAheadCatalog struct {
	primaryLocationCatalog

	encoding packstore.LooseEncoding
}

func (readAheadCatalog) PrimaryStoreID() packstore.StoreID { return "primary" }

func (c readAheadCatalog) ResolveLocations(context.Context, packstore.Hash) (packstore.Resolution, error) {
	return packstore.Resolution{Member: true, Candidates: []packstore.ReadLocation{
		{StoreID: "secondary", Loose: &packstore.LooseLocation{Encoding: packstore.LooseEncodingRaw}},
		{StoreID: c.PrimaryStoreID(), Loose: &packstore.LooseLocation{Encoding: c.encoding}},
	}}, nil
}

func TestReadAheadReadsLocalRepresentations(t *testing.T) {
	t.Parallel()
	bs := newTestBlobStoreWithOptions(t, Options{LooseCompression: testLooseCompression()})
	data := strings.Repeat("scan", 1024)
	hash, size, err := bs.WriteContext(t.Context(), strings.NewReader(data))
	require.NoError(t, err)
	raw, compressed := bs.path(hash), bs.compressedPath(hash)
	require.NoError(t, os.WriteFile(raw, []byte(data), 0o600))
	for _, tc := range []struct {
		encoding            packstore.LooseEncoding
		selected, alternate string
	}{
		{packstore.LooseEncodingRaw, raw, compressed},
		{packstore.LooseEncodingZstd, compressed, raw},
	} {
		bs.catalog = readAheadCatalog{encoding: tc.encoding}
		// Observe a read, not just an open, without timing the filesystem cache.
		fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, unix.Close(fd)) })
		selected, err := unix.InotifyAddWatch(fd, tc.selected, unix.IN_ACCESS)
		require.NoError(t, err)
		_, err = unix.InotifyAddWatch(fd, tc.alternate, unix.IN_ACCESS)
		require.NoError(t, err)

		bs.ReadAhead(t.Context(), hash, size)

		var event [unix.SizeofInotifyEvent]byte
		_, err = unix.Read(fd, event[:])
		require.NoError(t, err)
		require.Equal(t, selected, int(binary.NativeEndian.Uint32(event[:4])))
		_, err = unix.Read(fd, event[:])
		require.ErrorIs(t, err, unix.EAGAIN)
	}
}
