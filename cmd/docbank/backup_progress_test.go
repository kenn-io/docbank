package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/api"
)

func TestBackupRestoreInterruptWarnsBeforeRetry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("os.Process.Signal cannot deliver os.Interrupt on Windows")
	}
	binary := buildDocbank(t)
	for _, mode := range []string{"--json=false", "--json=true"} {
		t.Run(mode, func(t *testing.T) {
			started := make(chan struct{})
			setupFakeDaemon(t, func(_ http.ResponseWriter, r *http.Request) {
				// Read the request so the server can detect the disconnect.
				_, _ = io.Copy(io.Discard, r.Body)
				close(started)
				<-r.Context().Done()
			})
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			child := exec.CommandContext(ctx, binary, "backup", "restore", "--target", t.TempDir(), mode)
			var stderr bytes.Buffer
			child.Stderr = &stderr
			require.NoError(t, child.Start())
			select {
			case <-started:
				if err := child.Process.Signal(os.Interrupt); err != nil {
					t.Errorf("interrupt restore: %v", err)
				}
			case <-ctx.Done():
				t.Error("restore request never reached the daemon")
			}
			require.Error(t, child.Wait())
			require.Contains(t, stderr.String(), "check the target before retrying")
		})
	}
}

func TestBackupRestoreSecondSignalStopsBlockedOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("os.Process.Signal cannot deliver os.Interrupt on Windows")
	}
	binary := buildDocbank(t)
	disconnected := make(chan struct{})
	setupFakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		// A stage label larger than the unread stderr pipe blocks the renderer.
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = io.WriteString(w, `{"type":"progress","progress":{"stage":"`+strings.Repeat("x", 2<<20)+`"}}`+"\n")
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
		close(disconnected)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, binary, "backup", "restore", "--target", t.TempDir(), "--progress=plain")
	stderr, err := child.StderrPipe()
	require.NoError(t, err)
	require.NoError(t, child.Start())
	defer func() {
		if child.ProcessState == nil {
			cancel()
			_ = child.Wait()
		}
	}()
	_, err = io.ReadFull(stderr, make([]byte, 1))
	require.NoError(t, err)
	require.NoError(t, child.Process.Signal(os.Interrupt))
	select {
	case <-disconnected:
	case <-ctx.Done():
		t.Fatal("first interrupt did not cancel the restore request")
	}
	require.NoError(t, child.Process.Signal(syscall.SIGTERM))
	require.Error(t, child.Wait())
	status, ok := child.ProcessState.Sys().(syscall.WaitStatus)
	require.True(t, ok)
	require.Equal(t, syscall.SIGTERM, status.Signal())
}

func TestBackupProgressRendererPlain(t *testing.T) {
	var out bytes.Buffer
	renderer := newBackupProgressRenderer(&out, backupProgressPlain)
	renderer.interval = 0
	renderer.handle(api.BackupProgress{Stage: "attachments", Done: 1, Total: 2, BytesDone: 2048})
	renderer.handle(api.BackupProgress{
		Stage: "attachments", Done: 2, Total: 2,
		BytesDone: 4096, BytesTotal: 4096, Final: true,
	})
	renderer.finish()

	text := out.String()
	assert.NotContains(t, text, "\r")
	assert.Equal(t, 2, strings.Count(text, "\n"))
	assert.Contains(t, text, "attachments: 1/2")
	assert.Contains(t, text, "2.0 KiB")
	assert.Contains(t, text, "100%")
	assert.Contains(t, text, "(done)")
}

func TestBackupProgressRendererUsesReadableRestoreProofStages(t *testing.T) {
	var out bytes.Buffer
	renderer := newBackupProgressRenderer(&out, backupProgressPlain)
	renderer.interval = 0
	renderer.handle(api.BackupProgress{
		Stage: "integrity_check", Done: 1, Total: 1, Final: true,
	})
	renderer.handle(api.BackupProgress{
		Stage: "restore_stats", Done: 1, Total: 1, Final: true,
	})

	assert.Contains(t, out.String(), "integrity:")
	assert.Contains(t, out.String(), "statistics:")
	assert.NotContains(t, out.String(), "integrity_check:")
	assert.NotContains(t, out.String(), "restore_stats:")
}

func TestBackupProgressRendererBarRedrawsAndTerminates(t *testing.T) {
	var out bytes.Buffer
	renderer := newBackupProgressRenderer(&out, backupProgressBar)
	defer renderer.finish()
	renderer.interval = 0
	renderer.handle(api.BackupProgress{Stage: "metadata", Done: 0, Total: 1})
	assert.True(t, strings.HasPrefix(out.String(), "\r"))
	assert.False(t, strings.HasSuffix(out.String(), "\n"))
	assert.Contains(t, out.String(), "░")

	out.Reset()
	renderer.handle(api.BackupProgress{Stage: "metadata", Done: 1, Total: 1, Final: true})
	assert.True(t, strings.HasPrefix(out.String(), "\r"))
	assert.True(t, strings.HasSuffix(out.String(), "\n"))
	assert.Contains(t, out.String(), strings.Repeat("█", backupProgressBarWidth))
}

func TestBackupProgressRendererKeepsSilentBarAlive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		renderer := newBackupProgressRenderer(&out, backupProgressBar)
		renderer.interval = 5 * time.Millisecond
		renderer.tick = time.Millisecond
		defer renderer.finish()
		renderer.handle(api.BackupProgress{Stage: "metadata", Total: 1})
		renderer.mu.Lock()
		renderer.stageStart = time.Now().Add(-10 * time.Second)
		out.Reset()
		renderer.mu.Unlock()

		time.Sleep(renderer.interval + renderer.tick)
		synctest.Wait()
		renderer.mu.Lock()
		text := out.String()
		renderer.mu.Unlock()
		require.Contains(t, text, "10s")

		renderer.finish()
		synctest.Wait()
	})
}

func TestBackupProgressRendererFinishClosesOpenBar(t *testing.T) {
	var out bytes.Buffer
	renderer := newBackupProgressRenderer(&out, backupProgressBar)
	renderer.handle(api.BackupProgress{Stage: "freeze", Total: 1})
	out.Reset()
	renderer.finish()
	assert.Equal(t, "\n", out.String())
	renderer.finish()
	assert.Equal(t, "\n", out.String(), "finish is idempotent")
}

func TestBackupProgressModesAndClamping(t *testing.T) {
	for value, want := range map[string]backupProgressMode{
		"": backupProgressAuto, "auto": backupProgressAuto,
		"bar": backupProgressBar, "plain": backupProgressPlain,
	} {
		got, err := backupProgressModeFromFlag(value)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	_, err := backupProgressModeFromFlag("noisy")
	require.Error(t, err)
	assert.InDelta(t, 0, backupProgressPercent(-1, 10), 0)
	assert.InDelta(t, 0, backupProgressPercent(1, 0), 0)
	assert.InDelta(t, 100, backupProgressPercent(12, 10), 0)
}

func TestBackupRestoreReportCallsOutPendingRepack(t *testing.T) {
	var out bytes.Buffer
	err := writeBackupRestoreReport(&out, api.BackupRestoreReport{
		SnapshotID: "snapshot", Target: "/restore", DatabasePath: "/restore/docbank.db",
		Storage: &api.StorageStatus{
			LooseBlobs: 8, PackedBlobs: 1863, Packs: 37,
			DeadPackedBytes: 301394002,
		},
	})
	require.NoError(t, err)
	assert.Contains(t, out.String(),
		"restored storage: 8 loose file(s), 1863 live packed blob(s) in 37 pack(s)")
	assert.Contains(t, out.String(), "pending repack: 287.4 MiB still occupies immutable pack files")
	assert.Contains(t, out.String(), `set DOCBANK_HOME to "/restore"`)
	assert.Contains(t, out.String(), "docbank storage repack")
	assert.NotContains(t, out.String(), "reclaimed")
}
