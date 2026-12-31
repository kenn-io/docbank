package blob

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/packstore"
	"golang.org/x/sys/unix"
)

type readAheadCatalog struct{ packstore.Catalog }

func (readAheadCatalog) Resolve(context.Context, packstore.Hash) (packstore.Location, error) {
	return packstore.Location{Member: true}, nil
}

func TestReadAheadReadsLocalRepresentations(t *testing.T) {
	t.Parallel()
	for _, compressed := range []bool{false, true} {
		opts := Options{}
		if compressed {
			opts.LooseCompression = testLooseCompression()
		}
		bs := newTestBlobStoreWithOptions(t, opts)
		bs.catalog = readAheadCatalog{}
		hash, size, err := bs.WriteContext(t.Context(), strings.NewReader(strings.Repeat("scan", 1024)))
		require.NoError(t, err)
		path := bs.path(hash)
		if compressed {
			path = bs.compressedPath(hash)
		}
		// Observe a read, not just an open, without timing the filesystem cache.
		fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, unix.Close(fd)) })
		_, err = unix.InotifyAddWatch(fd, path, unix.IN_ACCESS)
		require.NoError(t, err)

		bs.ReadAhead(t.Context(), hash, size)

		var event [unix.SizeofInotifyEvent]byte
		_, err = unix.Read(fd, event[:])
		require.NoError(t, err)
	}
}
