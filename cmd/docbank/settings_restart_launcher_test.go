package main

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"
)

func TestSettingsRestartStartsOnlyOneChild(t *testing.T) {
	calls := 0
	launch := settingsRestartLauncher("synthetic-root", func(_ context.Context, opts kitdaemon.StartDetachedOptions) error {
		calls++
		assert.Equal(t, []string{"daemon", "restart", "--open-web"}, opts.Args)
		assert.Contains(t, opts.Env, "DOCBANK_HOME=synthetic-root")
		return nil
	})
	_, err := launch(t.Context())
	require.NoError(t, err)
	_, err = launch(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, calls)

	calls = 0
	launch = settingsRestartLauncher("synthetic-root", func(_ context.Context, _ kitdaemon.StartDetachedOptions) error {
		calls++
		if calls == 1 {
			return errors.New("start failed")
		}
		return nil
	})
	_, err = launch(t.Context())
	require.Error(t, err)
	_, err = launch(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, calls)

	calls = 0
	launch = settingsRestartLauncher("synthetic-root", func(_ context.Context, opts kitdaemon.StartDetachedOptions) error {
		calls++
		opts.Exited(nil)
		return nil
	})
	_, err = launch(t.Context())
	require.NoError(t, err)
	_, err = launch(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, calls)
}
