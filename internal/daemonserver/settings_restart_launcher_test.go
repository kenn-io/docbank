package daemonserver

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"
)

func TestSettingsRestartStartsOnlyOneChild(t *testing.T) {
	for _, tc := range []struct {
		openWindow bool
		args       []string
	}{
		{true, []string{"daemon", "restart", "--open-web"}},
		{false, []string{"daemon", "restart", "--keep-lifetime"}},
	} {
		calls := 0
		launch := settingsRestartLauncher("synthetic-root", func(_ context.Context, opts kitdaemon.StartDetachedOptions) error {
			calls++
			assert.Equal(t, tc.args, opts.Args)
			assert.Contains(t, opts.Env, "DOCBANK_HOME=synthetic-root")
			return nil
		})
		_, err := launch(t.Context(), tc.openWindow)
		require.NoError(t, err)
		_, err = launch(t.Context(), tc.openWindow)
		require.NoError(t, err)
		assert.Equal(t, 1, calls)
	}

	calls := 0
	launch := settingsRestartLauncher("synthetic-root", func(_ context.Context, _ kitdaemon.StartDetachedOptions) error {
		calls++
		if calls == 1 {
			return errors.New("start failed")
		}
		return nil
	})
	_, err := launch(t.Context(), true)
	require.Error(t, err)
	_, err = launch(t.Context(), true)
	require.NoError(t, err)
	assert.Equal(t, 2, calls)

	calls = 0
	launch = settingsRestartLauncher("synthetic-root", func(_ context.Context, opts kitdaemon.StartDetachedOptions) error {
		calls++
		opts.Exited(nil)
		return nil
	})
	_, err = launch(t.Context(), true)
	require.NoError(t, err)
	_, err = launch(t.Context(), true)
	require.NoError(t, err)
	assert.Equal(t, 2, calls)
}
