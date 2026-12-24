package daemonserver

import (
	"bytes"
	"context"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/packagetest"
)

func TestNonBlockingWriterBuffersDropsAndBoundsClose(t *testing.T) {
	t.Run("flushes writes in order on close", func(t *testing.T) {
		var dst bytes.Buffer
		w := newNonBlockingWriter(&dst, 1024)
		for _, line := range []string{"first\n", "second\n", "third\n"} {
			n, err := w.Write([]byte(line))
			require.NoError(t, err)
			require.Equal(t, len(line), n)
		}
		w.Close(t.Context())
		assert.Equal(t, "first\nsecond\nthird\n", dst.String())
	})

	t.Run("drops whole writes past budget and respects canceled close", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			bw := packagetest.NewBlockingWriter()
			w := newNonBlockingWriter(bw, 16)

			// First write enters dst and blocks; subsequent writes buffer up to 16 bytes
			// and drop whole records beyond the budget without blocking Write.
			_, err := w.Write([]byte("line-1\n"))
			require.NoError(t, err)
			<-bw.Entered
			_, err = w.Write([]byte("line-2\n"))
			require.NoError(t, err)
			_, err = w.Write([]byte("line-3-too-big-for-budget\n"))
			require.NoError(t, err)

			canceled, cancel := context.WithCancel(t.Context())
			cancel()
			w.Close(canceled)

			bw.Release()
			synctest.Wait()
			assert.Equal(t, "line-1\nline-2\n", bw.String())
		})
	})
}
