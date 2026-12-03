package main

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"
)

func TestSettingsRestartRetriesAfterChildExit(t *testing.T) {
	if os.Getenv("DOCBANK_RESTART_TEST_CHILD") == "1" {
		os.Exit(1)
	}
	exited := make(chan struct{}, 2)
	calls := 0
	launch := settingsRestartLauncher("synthetic-root", func(ctx context.Context, opts kitdaemon.StartDetachedOptions) error {
		calls++
		opts.Args = []string{"-test.run=^TestSettingsRestartRetriesAfterChildExit$"}
		opts.Env = append(os.Environ(), "DOCBANK_RESTART_TEST_CHILD=1")
		callback := opts.Exited
		opts.Exited = func(err error) {
			if callback != nil {
				callback(err)
			}
			exited <- struct{}{}
		}
		return kitdaemon.StartDetached(ctx, opts)
	})
	_, err := launch(t.Context())
	require.NoError(t, err)
	<-exited
	_, err = launch(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, calls)
	if calls == 2 {
		<-exited
	}
}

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
}
