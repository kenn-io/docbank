package blob_test

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/blob"
)

func TestExplainDriveFormat(t *testing.T) {
	link := func(op string, err error) error { return &os.LinkError{Op: op, Old: "stage", New: "final", Err: err} }
	for name, tc := range map[string]struct {
		err       error
		explained bool
	}{
		"ownership marker": {fmt.Errorf("publish: %w", link("linkat", syscall.ENOTSUP)), true},
		"backup file": {errors.Join(fmt.Errorf("hard link: %w", link("link", syscall.ENOTSUP)),
			fmt.Errorf("no-replace rename: %w", link("renamex_np", syscall.EOPNOTSUPP))), true},
		"name exists":     {link("link", syscall.EEXIST), false},
		"not about links": {fmt.Errorf("stream: %w", errors.ErrUnsupported), false},
	} {
		t.Run(name, func(t *testing.T) {
			got := blob.ExplainDriveFormat(tc.err)
			require.ErrorIs(t, got, tc.err)
			assert.Equal(t, tc.explained, errors.Is(got, blob.ErrDriveFormat))
		})
	}
}
