package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/gofrs/flock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/store"
	doctui "go.kenn.io/docbank/internal/tui"
)

// The session report is sent after the session ended, which is often what
// canceled the context. It must still be sent, and it must not hold the quit
// for longer than a keypress takes to feel late.
func TestTUISessionReportBudgetOutlastsACanceledSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ended, end := context.WithCancel(t.Context())
		end()
		budget, cancel := tuiSessionReportBudget(ended)
		defer cancel()
		require.NoError(t, budget.Err(), "a session that ended by cancellation must still report")
		deadline, bounded := budget.Deadline()
		require.True(t, bounded)
		assert.Equal(t, 50*time.Millisecond, time.Until(deadline))
	})
}

func TestTUIQuitFinishesAStalledSessionReport(t *testing.T) {
	release := make(chan struct{})
	// The report's budget ends when the test says so, once the daemon has the
	// report and is sitting on it.
	budget, endBudget := context.WithCancel(context.Background())
	previousBudget := tuiSessionReportBudget
	tuiSessionReportBudget = func(context.Context) (context.Context, context.CancelFunc) { return budget, endBudget }
	t.Cleanup(func() { tuiSessionReportBudget = previousBudget })
	var reported atomic.Bool
	setupFakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/daemon/telemetry/events" {
			var event api.TelemetryEventRequest
			assert.NoError(t, json.UnmarshalRead(r.Body, &event))
			if event.Event == "session_ended" {
				reported.Store(true)
				endBudget()
				// The daemon never answers the exit report while the TUI quits.
				<-release
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"status":"queued"}`))
			return
		}
		if r.URL.Path == "/api/v1/path" {
			_, _ = w.Write([]byte(`{"id":1,"kind":"dir","path":"/","revision":1}`))
			return
		}
		if strings.Contains(r.URL.Path, "/children") {
			_, _ = w.Write([]byte(`{"directory":{"id":1,"kind":"dir","path":"/","revision":1},"items":[],"total":0}`))
			return
		}
		_, _ = w.Write([]byte(`[]`))
	})
	t.Cleanup(func() { close(release) })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	resetFlags(rootCmd)
	previousOptions := tuiProgramOptions
	tuiProgramOptions = []tea.ProgramOption{tea.WithInput(strings.NewReader("q"))}
	tuiCmd.SetContext(ctx)
	t.Cleanup(func() {
		tuiProgramOptions = previousOptions
		tuiCmd.SetContext(context.Background())
	})
	var stderr bytes.Buffer
	returned := make(chan int, 1)
	go func() { returned <- runProcess([]string{"tui"}, io.Discard, &stderr) }()
	select {
	case code := <-returned:
		require.Equal(t, exitSuccess, code, stderr.String())
	case <-ctx.Done():
		t.Fatal("TUI quit waited for the stalled session report")
	}
	require.True(t, reported.Load(), "the TUI quit without sending its session report")
	// The report holds this lock for as long as it runs.
	lock := flock.New(filepath.Join(os.Getenv("DOCBANK_HOME"), "telemetry-tui-state.json.lock"))
	free, err := lock.TryLock()
	require.NoError(t, err)
	require.True(t, free, "the session report was still running after the TUI returned")
	require.NoError(t, lock.Close())
}

// tuiSession runs the TUI against a daemon the test controls, reads the
// frames it draws, and types into it.
type tuiSession struct {
	t      *testing.T
	ctx    context.Context
	frames *io.PipeReader
	screen bytes.Buffer
	keys   *io.PipeWriter
	done   chan error
}

func startTUISession(ctx context.Context, t *testing.T, ensure tuiClientFactory) *tuiSession {
	t.Helper()
	// Telemetry receipts and daemon lookups stay inside the test.
	t.Setenv("DOCBANK_HOME", t.TempDir())
	// A stalled session fails instead of hanging the suite.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	t.Cleanup(cancel)
	frames, out := io.Pipe()
	keysIn, keys := io.Pipe()
	stop := context.AfterFunc(ctx, func() { _ = frames.CloseWithError(context.Cause(ctx)) })
	t.Cleanup(func() { stop() })
	previousOptions := tuiProgramOptions
	tuiProgramOptions = []tea.ProgramOption{tea.WithInput(keysIn), tea.WithWindowSize(80, 24)}
	t.Cleanup(func() { tuiProgramOptions = previousOptions })
	session := &tuiSession{t: t, ctx: ctx, frames: frames, keys: keys, done: make(chan error, 1)}
	go func() {
		session.done <- runTUI(ctx, out, ensure)
		_ = out.Close()
	}()
	return session
}

// await reads frames until the screen has shown text.
func (s *tuiSession) await(text string) {
	s.t.Helper()
	chunk := make([]byte, 4096)
	for !strings.Contains(ansi.Strip(s.screen.String()), text) {
		n, err := s.frames.Read(chunk)
		s.screen.Write(chunk[:n])
		require.NoError(s.t, err, "the TUI never showed %q; it drew %q", text, ansi.Strip(s.screen.String()))
	}
}

func (s *tuiSession) press(keys string) {
	s.t.Helper()
	_, err := io.WriteString(s.keys, keys)
	require.NoError(s.t, err)
}

// wait returns what the command returned once it has stopped drawing.
func (s *tuiSession) wait() error {
	s.t.Helper()
	_, _ = io.Copy(io.Discard, s.frames)
	return <-s.done
}

// newTUIRootDaemon serves a vault root holding one synthetic file.
func newTUIRootDaemon(t *testing.T) tuiClientFactory {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		root := api.Node{ID: 1, Kind: "dir", Path: "/", Revision: 1}
		switch {
		case r.URL.Path == "/api/v1/path":
			assert.NoError(t, json.MarshalWrite(w, root))
		case strings.Contains(r.URL.Path, "/children"):
			file := api.Node{ID: 2, ParentID: new(int64(1)), Kind: "file", Name: "synthetic-report.txt", Revision: 1}
			assert.NoError(t, json.MarshalWrite(w, api.NodePage{Directory: root, Items: []api.Node{file}, Total: 1, Limit: 1000}))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	t.Cleanup(server.Close)
	return func(context.Context) (*daemonconn.Connection, error) {
		return daemonconn.New(server.URL, ""), nil
	}
}

func TestTUIDrawsBeforeTheDaemonAnswers(t *testing.T) {
	daemon := newTUIRootDaemon(t)
	answer := make(chan struct{})
	session := startTUISession(t.Context(), t, func(ctx context.Context) (*daemonconn.Connection, error) {
		select {
		case <-answer:
			return daemon(ctx)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	// The daemon is still held back here, so this frame did not wait for it.
	session.await("Connecting to the daemon")
	close(answer)
	session.await("synthetic-report.txt")
	session.press("q")
	require.NoError(t, session.wait())
}

func TestTUIRetriesAFailedConnection(t *testing.T) {
	daemon := newTUIRootDaemon(t)
	var attempts atomic.Int32
	session := startTUISession(t.Context(), t, func(ctx context.Context) (*daemonconn.Connection, error) {
		if attempts.Add(1) == 1 {
			return nil, errors.New("synthetic daemon start failure")
		}
		return daemon(ctx)
	})
	session.await("Daemon unavailable")
	session.await("synthetic daemon start failure")
	session.press("r")
	session.await("synthetic-report.txt")
	session.press("q")
	require.NoError(t, session.wait(), "a connection that recovered is not an error")
}

func TestTUIReturnsTheConnectionFailureAfterQuit(t *testing.T) {
	failure := errors.New("synthetic daemon start failure")
	session := startTUISession(t.Context(), t, func(context.Context) (*daemonconn.Connection, error) {
		return nil, failure
	})
	session.await("Daemon unavailable")
	session.press("q")
	require.ErrorIs(t, session.wait(), failure)
}

func TestTUIQuitDuringARetryIsNotTheEarlierFailure(t *testing.T) {
	retrying := make(chan struct{})
	var attempts atomic.Int32
	session := startTUISession(t.Context(), t, func(ctx context.Context) (*daemonconn.Connection, error) {
		if attempts.Add(1) == 1 {
			return nil, errors.New("synthetic daemon start failure")
		}
		close(retrying)
		// The retry never answers: only the quit can end it.
		<-ctx.Done()
		return nil, ctx.Err()
	})
	session.await("Daemon unavailable")
	session.press("r")
	select {
	case <-retrying:
	case <-session.ctx.Done():
		t.Fatal("the TUI never retried")
	}
	session.press("q")
	require.NoError(t, session.wait(), "the user retried, so the earlier failure is no longer what they were left with")
}

func TestTUICanceledContextQuitsLikeAKeyPress(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	session := startTUISession(ctx, t, newTUIRootDaemon(t))
	session.await("synthetic-report.txt")
	cancel()
	require.NoError(t, session.wait(), "a canceled TUI must end as a quit, not as a killed program")
}

func TestTUIQuitWaitsForTheConnectInFlight(t *testing.T) {
	entered := make(chan struct{})
	var left atomic.Bool
	session := startTUISession(t.Context(), t, func(ctx context.Context) (*daemonconn.Connection, error) {
		close(entered)
		// A daemon that never answers: only the quit can end this connect.
		<-ctx.Done()
		left.Store(true)
		return nil, ctx.Err()
	})
	session.await("Connecting to the daemon")
	select {
	case <-entered:
	case <-session.ctx.Done():
		t.Fatal("the TUI never started connecting")
	}
	session.press("q")
	require.NoError(t, session.wait(), "quitting before the daemon answered is not a failed connection")
	assert.True(t, left.Load(), "the connect was still running after the TUI returned")
}

func TestTUIBackendCloseEndsAnAbandonedProcessingStream(t *testing.T) {
	job := api.ProcessingJob{ID: strings.Repeat("a", 64), ContentVersionID: processingTestVersionID, ProfileFingerprint: strings.Repeat("b", 64)}
	ended := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		assert.NoError(t, json.MarshalWrite(w, api.ProcessingJobEvent{Sequence: 1, Type: "job", Job: &job}))
		assert.NoError(t, http.NewResponseController(w).Flush())
		// The job runs until the client goes away.
		<-r.Context().Done()
		close(ended)
	}))
	t.Cleanup(server.Close)
	backend := &tuiDaemonBackend{ensure: func(context.Context) (*daemonconn.Connection, error) {
		return daemonconn.New(server.URL, ""), nil
	}}
	stream, err := backend.StartProcessingStream(t.Context(), api.StartProcessingRequest{Selector: api.ProcessingSelector{ContentVersionID: job.ContentVersionID}}, job.ProfileFingerprint)
	require.NoError(t, err)
	_, err = stream.Next()
	require.NoError(t, err)

	// The program ended before the model closed its stream.
	require.NoError(t, backend.Close())
	select {
	case <-ended:
	case <-time.After(30 * time.Second):
		// A safety net for a stream that stays open.
		require.FailNow(t, "the processing stream outlived the backend")
	}
	_, err = stream.Next()
	require.ErrorIs(t, err, errTUIClosed)
	_, err = backend.Stat(t.Context(), "/")
	require.ErrorIs(t, err, errTUIClosed)
}

func TestTUIProgramRan(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"normal exit", nil, true},
		{"interrupted", tea.ErrInterrupted, true},
		{"killed", tea.ErrProgramKilled, true},
		{"other error", errors.New("synthetic startup failure"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tuiProgramRan(tc.err))
		})
	}
}

func TestTUIBackendForwardsPackagePageCursors(t *testing.T) {
	const packageID = "11111111-1111-4111-8111-111111111111"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		query := r.URL.Query()
		switch r.URL.Path {
		case "/api/v1/packages":
			assert.Equal(t, "received", query.Get("direction"))
			assert.Equal(t, "next-package", query.Get("after"))
			assert.Equal(t, "250", query.Get("limit"))
			assert.NoError(t, json.MarshalWrite(w, api.PackagePage{NextAfter: "later-package"}))
		case "/api/v1/packages/by-id/" + packageID + "/members":
			assert.Equal(t, "250", query.Get("after_ordinal"))
			assert.Equal(t, "250", query.Get("limit"))
			assert.NoError(t, json.MarshalWrite(w, api.PackageMemberPage{NextAfterOrdinal: 500}))
		case "/api/v1/packages/label-candidates":
			assert.Equal(t, "EXT000001", query.Get("label"))
			assert.Equal(t, packageID, query.Get("package_id"))
			assert.Equal(t, "next-label", query.Get("cursor"))
			assert.Equal(t, "100", query.Get("limit"))
			assert.NoError(t, json.MarshalWrite(w, api.PackageLabelCandidatePage{NextCursor: "later-label"}))
		default:
			t.Errorf("unexpected request path: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	backend := &tuiDaemonBackend{ensure: func(context.Context) (*daemonconn.Connection, error) {
		return daemonconn.New(server.URL, ""), nil
	}}
	packages, err := backend.Packages(t.Context(), "received", "next-package", 250)
	require.NoError(t, err)
	assert.Equal(t, "later-package", packages.NextAfter)
	members, err := backend.PackageMembers(t.Context(), packageID, 250, 250)
	require.NoError(t, err)
	assert.Equal(t, 500, members.NextAfterOrdinal)
	labels, err := backend.LookupLabel(t.Context(), "EXT000001", packageID, "next-label", 100)
	require.NoError(t, err)
	assert.Equal(t, "later-label", labels.NextCursor)
}

func TestTUIProcessingRetainsJobAfterInterruptedResponse(t *testing.T) {
	job := api.ProcessingJob{ID: strings.Repeat("a", 64), ContentVersionID: processingTestVersionID, ProfileFingerprint: strings.Repeat("b", 64)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		assert.NoError(t, json.MarshalWrite(w, api.ProcessingJobEvent{Sequence: 1, Type: "job", Job: &job}))
	}))
	t.Cleanup(server.Close)
	backend := &tuiDaemonBackend{ensure: func(context.Context) (*daemonconn.Connection, error) {
		return daemonconn.New(server.URL, ""), nil
	}}
	stream, err := backend.StartProcessingStream(t.Context(), api.StartProcessingRequest{Selector: api.ProcessingSelector{ContentVersionID: job.ContentVersionID}}, job.ProfileFingerprint)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, stream.Close()) })
	accepted, err := stream.Next()
	require.NoError(t, err)
	require.NotNil(t, accepted.Job)
	_, err = stream.Next()
	require.Error(t, err)
	assert.Equal(t, job.ID, accepted.Job.ID)
}

func TestTUIBackendReacquiresAfterPinnedDaemonConnectionCloses(t *testing.T) {
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.MarshalWrite(w, api.Node{
			ID: 1, Kind: "dir", Path: "/", Revision: 1,
		}))
	}))
	t.Cleanup(live.Close)

	var reacquires atomic.Int32
	backend := &tuiDaemonBackend{
		initial: daemonconn.New("http://127.0.0.1:1", ""),
		ensure: func(context.Context) (*daemonconn.Connection, error) {
			reacquires.Add(1)
			return daemonconn.New(live.URL, ""), nil
		},
	}
	node, err := backend.Stat(t.Context(), "/")
	require.NoError(t, err)
	assert.Equal(t, int64(1), node.ID)
	assert.Equal(t, int32(1), reacquires.Load())
}

func TestTUIBackendDoesNotRetryDaemonProblemResponses(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusNotFound)
		assert.NoError(t, json.MarshalWrite(w, api.NewError(
			http.StatusNotFound, "not_found", "synthetic node is absent",
		)))
	}))
	t.Cleanup(server.Close)

	var acquires atomic.Int32
	backend := &tuiDaemonBackend{ensure: func(context.Context) (*daemonconn.Connection, error) {
		acquires.Add(1)
		return daemonconn.New(server.URL, ""), nil
	}}
	_, err := backend.Node(t.Context(), 42)
	require.ErrorIs(t, err, store.ErrNotFound)
	assert.Equal(t, int32(1), acquires.Load())
}

func TestTUIBackendDoesNotRetryMalformedDaemonResponses(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte("{"))
		assert.NoError(t, err)
	}))
	t.Cleanup(server.Close)

	var acquires atomic.Int32
	backend := &tuiDaemonBackend{ensure: func(context.Context) (*daemonconn.Connection, error) {
		acquires.Add(1)
		return daemonconn.New(server.URL, ""), nil
	}}
	_, err := backend.Node(t.Context(), 42)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "error decoding response")
	assert.NotContains(t, err.Error(), "reconnecting")
	assert.Equal(t, int32(1), acquires.Load())
}

func TestTUIBackendRetriesInterruptedDaemonAcquisition(t *testing.T) {
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.MarshalWrite(w, api.Node{
			ID: 1, Kind: "dir", Path: "/", Revision: 1,
		}))
	}))
	t.Cleanup(live.Close)

	var acquires atomic.Int32
	backend := &tuiDaemonBackend{ensure: func(context.Context) (*daemonconn.Connection, error) {
		if acquires.Add(1) == 1 {
			return nil, fmt.Errorf(
				"ownership proof raced daemon exit: %w",
				daemonconn.ErrTransientDaemonAcquisition,
			)
		}
		return daemonconn.New(live.URL, ""), nil
	}}
	node, err := backend.Stat(t.Context(), "/")
	require.NoError(t, err)
	assert.Equal(t, int64(1), node.ID)
	assert.Equal(t, int32(2), acquires.Load())
}

func TestTUIBackendDoesNotRetryDeterministicAcquisitionFailure(t *testing.T) {
	deterministic := errors.New("config.toml has an unknown key")
	var acquires atomic.Int32
	backend := &tuiDaemonBackend{ensure: func(context.Context) (*daemonconn.Connection, error) {
		acquires.Add(1)
		return nil, deterministic
	}}
	_, err := backend.Stat(t.Context(), "/")
	require.ErrorIs(t, err, deterministic)
	assert.Equal(t, int32(1), acquires.Load())
}

func TestTUIBackendDoesNotRetryCanceledAcquisition(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var acquires atomic.Int32
	backend := &tuiDaemonBackend{ensure: func(context.Context) (*daemonconn.Connection, error) {
		acquires.Add(1)
		return nil, fmt.Errorf(
			"%w: %w", daemonconn.ErrTransientDaemonAcquisition, context.Canceled,
		)
	}}
	_, err := backend.Stat(ctx, "/")
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, int32(1), acquires.Load())
}

func TestTUIBackendDoesNotReplayMutationAfterResponseIsLost(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			t.Error("test server does not support connection hijacking")
			return
		}
		connection, _, err := hijacker.Hijack()
		if err != nil {
			t.Errorf("hijacking test connection: %v", err)
			return
		}
		if err := connection.Close(); err != nil {
			t.Errorf("closing test connection: %v", err)
		}
	}))
	t.Cleanup(server.Close)

	var acquires atomic.Int32
	backend := &tuiDaemonBackend{ensure: func(context.Context) (*daemonconn.Connection, error) {
		acquires.Add(1)
		return daemonconn.New(server.URL, ""), nil
	}}
	_, err := backend.Trash(t.Context(), 42, 3)
	require.ErrorContains(t, err, "trash outcome is unconfirmed")
	assert.Equal(t, int32(1), requests.Load())
	assert.Equal(t, int32(1), acquires.Load())
}

func TestTUIBackendDoesNotReplayActionAfterResponseIsLost(t *testing.T) {
	var accepted atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		accepted.Add(1)
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			t.Error("test server does not support connection hijacking")
			return
		}
		connection, _, err := hijacker.Hijack()
		if err != nil {
			t.Errorf("hijacking test connection: %v", err)
			return
		}
		if err := connection.Close(); err != nil {
			t.Errorf("closing test connection: %v", err)
		}
	}))
	t.Cleanup(server.Close)

	backend := &tuiDaemonBackend{ensure: func(context.Context) (*daemonconn.Connection, error) {
		return daemonconn.New(server.URL, ""), nil
	}}
	t.Setenv("CLAUDECODE", "")
	t.Setenv("CODEX_THREAD_ID", "")
	err := backend.ReportAction(t.Context(), "search_run", "lexical", "")
	require.Error(t, err)
	assert.True(t, daemonconn.IsTransportError(err))
	require.Equal(t, int32(1), accepted.Load())
}

func TestTUIBackendReportsTruncatedMutationReceiptAsUnconfirmed(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, err := w.Write([]byte("{"))
		assert.NoError(t, err)
	}))
	t.Cleanup(server.Close)

	backend := &tuiDaemonBackend{ensure: func(context.Context) (*daemonconn.Connection, error) {
		return daemonconn.New(server.URL, ""), nil
	}}
	_, err := backend.Trash(t.Context(), 42, 3)
	require.ErrorContains(t, err, "trash outcome is unconfirmed")
	require.ErrorIs(t, err, doctui.ErrMutationUnconfirmed)
	assert.Equal(t, int32(1), requests.Load())
}
