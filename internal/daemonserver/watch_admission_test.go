package daemonserver

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
)

func TestWatchImportAdmissionRoutes(t *testing.T) {
	var got []string
	sentinel := errors.New("admission failed")
	ctx := t.Context()
	admission := watchImportAdmission(config.WatchConfig{Profiles: map[string]string{"audio_video": "asr"}}, func(callCtx context.Context, node corestore.Node, profile string) error {
		require.Equal(t, ctx, callCtx)
		got = append(got, profile+":"+node.Name)
		if node.Name == "failed.wav" {
			return sentinel
		}
		return nil
	})
	for _, node := range []corestore.Node{{Name: "memo.wav", MimeType: "audio/wav"}, {Name: "notes.txt", MimeType: "text/plain"}} {
		require.NoError(t, admission(ctx, node))
	}
	require.Equal(t, []string{"asr:memo.wav"}, got)
	require.ErrorIs(t, admission(ctx, corestore.Node{Name: "failed.wav", MimeType: "audio/wav"}), sentinel)
}

func TestWatchImportQueueRequiresRoutedConsent(t *testing.T) {
	watch := config.WatchConfig{Profiles: map[string]string{"document": "reader"}}
	state := "missing"
	var readErr error
	queue := watchImportQueue(watch, func(_ context.Context, name string) (string, error) {
		require.Equal(t, "reader", name)
		return state, readErr
	}, slog.New(slog.DiscardHandler))
	require.False(t, queue(t.Context(), "application/pdf", "report.pdf"))
	state = "active"
	require.False(t, queue(t.Context(), "audio/wav", "memo.wav"))
	require.True(t, queue(t.Context(), "application/pdf", "report.pdf"))
	state = ""
	readErr = errors.New("unavailable")
	require.True(t, queue(t.Context(), "application/pdf", "report.pdf"))
}
