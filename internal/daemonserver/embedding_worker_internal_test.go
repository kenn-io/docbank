package daemonserver

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStartEmbeddingWorkerIfReadySkipsMissingBindings(t *testing.T) {
	starter := &fakeEmbeddingJobStarter{}
	built := false
	err := startEmbeddingWorkerIfReady(starter, embeddingReady(false), func() (embeddingJobRunner, error) {
		built = true
		return embeddingRunnerFunc(func(context.Context) error { return nil }), nil
	})
	require.NoError(t, err)
	assert.False(t, built)
	assert.Empty(t, starter.name)
}

func TestStartEmbeddingWorkerIfReadyUsesSupervisorCancellation(t *testing.T) {
	starter := &fakeEmbeddingJobStarter{}
	err := startEmbeddingWorkerIfReady(starter, embeddingReady(true), func() (embeddingJobRunner, error) {
		return embeddingRunnerFunc(func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}), nil
	})
	require.NoError(t, err)
	assert.Equal(t, "process:embeddings", starter.name)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, starter.run(ctx), context.Canceled)

	want := errors.New("synthetic configuration failure")
	err = startEmbeddingWorkerIfReady(&fakeEmbeddingJobStarter{}, embeddingReady(true), func() (embeddingJobRunner, error) {
		return nil, want
	})
	require.ErrorIs(t, err, want)
}

type embeddingReady bool

func (ready embeddingReady) Ready() bool { return bool(ready) }

type fakeEmbeddingJobStarter struct {
	name string
	run  func(context.Context) error
}

func (starter *fakeEmbeddingJobStarter) StartWorker(name string, run func(context.Context) error) error {
	starter.name, starter.run = name, run
	return nil
}

type embeddingRunnerFunc func(context.Context) error

func (run embeddingRunnerFunc) Run(ctx context.Context) error { return run(ctx) }
