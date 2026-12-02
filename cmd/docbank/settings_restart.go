package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
	docweb "go.kenn.io/docbank/internal/web"
	kitdaemon "go.kenn.io/kit/daemon"
)

type settingsRestarter struct {
	mu    sync.Mutex
	url   string
	done  <-chan struct{}
	start func(context.Context) (string, <-chan struct{}, error)
}

func (r *settingsRestarter) launch(ctx context.Context) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done != nil {
		select {
		case <-r.done:
		default:
			return r.url, nil
		}
	}
	url, done, err := r.start(ctx)
	if err == nil {
		r.url, r.done = url, done
	}
	return url, err
}

func startSettingsRestart(ctx context.Context, root string) (string, <-chan struct{}, error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return "", nil, err
	}

	defer func() { _ = writer.Close() }()
	var child *os.Process
	if err := kitdaemon.StartDetached(ctx, kitdaemon.StartDetachedOptions{
		Args: []string{"internal-settings-restart"}, Env: append(os.Environ(), "DOCBANK_HOME="+root), Stdout: writer,
		AfterStart: func(cmd *exec.Cmd) { child = cmd.Process },
	}); err != nil {
		_ = reader.Close()
		return "", nil, fmt.Errorf("starting restart helper: %w", err)
	}
	_ = writer.Close()
	lines := make(chan string, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = reader.Close() }()
		s := bufio.NewScanner(reader)
		if s.Scan() {
			lines <- s.Text()
		} else {
			lines <- ""
		}
		_, _ = io.Copy(io.Discard, reader)
	}()
	select {
	case line := <-lines:
		if url, ok := strings.CutPrefix(line, "ready "); ok {
			acceptCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(acceptCtx, http.MethodPost, url+"accept", nil)
			if err == nil {
				req.Host = req.URL.Host
				req.URL.Host = net.JoinHostPort("127.0.0.1", req.URL.Port())
				var resp *http.Response
				resp, err = http.DefaultClient.Do(req)
				if err == nil {
					_ = resp.Body.Close()
					if resp.StatusCode != http.StatusNoContent {
						err = fmt.Errorf("accepting restart: HTTP %d", resp.StatusCode)
					}
				}
			}
			if err != nil {
				return "", nil, err
			}
			return url, done, nil
		}
		if message, ok := strings.CutPrefix(line, "error "); ok {
			return "", nil, errors.New(message)
		}
		return "", nil, errors.New("The restart window could not open.") //nolint:revive,staticcheck // Shown directly to the user.
	case <-time.After(45 * time.Second):
		_ = child.Kill()
		return "", nil, errors.New("The restart window could not open.") //nolint:revive,staticcheck // Shown directly to the user.
	case <-ctx.Done():
		_ = child.Kill()
		return "", nil, ctx.Err()
	}
}

type restartWindow struct {
	mu             sync.Mutex
	state, failure string
	url            string
	running        bool
	seen           chan struct{}
	seenOnce       sync.Once
	accepted       chan struct{}
	acceptOnce     sync.Once
	last           time.Time
	restart        func(context.Context) error
	signin         func(context.Context) (string, error)
}

func (w *restartWindow) attempt(restart bool) {
	w.mu.Lock()
	if w.running {
		w.mu.Unlock()
		return
	}
	w.running = true
	w.state, w.failure = "restarting", ""
	w.mu.Unlock()
	go func() {
		// The helper owns this attempt independently of any browser request.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		var err error
		if restart {
			err = w.restart(ctx)
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		w.running = false
		if err != nil {
			w.state, w.failure = "restart_failed", err.Error()
		} else {
			w.state = "ready"
		}
	}()
}

func (w *restartWindow) serve(prefix, host string) http.Handler {
	return http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		out.Header().Set("Referrer-Policy", "no-referrer")
		out.Header().Set("Cache-Control", "no-store")
		if r.Host != host || !strings.HasPrefix(r.URL.Path, prefix) || r.URL.RawQuery != "" {
			http.NotFound(out, r)
			return
		}
		w.mu.Lock()
		w.last = time.Now()
		w.mu.Unlock()
		switch {
		case r.URL.Path == prefix && r.Method == http.MethodGet:
			out.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = out.Write(docweb.RestartPage)
			w.seenOnce.Do(func() { close(w.seen) })
		case r.URL.Path == prefix+"state" && r.Method == http.MethodGet:
			w.mu.Lock()
			state, failure := w.state, w.failure
			w.mu.Unlock()
			out.Header().Set("Content-Type", "application/json")
			_ = json.MarshalWrite(out, map[string]string{"state": state, "error": failure})
		case r.URL.Path == prefix+"accept" && r.Method == http.MethodPost:
			w.acceptOnce.Do(func() { close(w.accepted) })
			out.WriteHeader(http.StatusNoContent)
		case r.URL.Path == prefix+"retry" && r.Method == http.MethodPost:
			w.mu.Lock()
			state := w.state
			w.mu.Unlock()
			switch state {
			case "restart_failed":
				w.attempt(true)
			case "signin_failed":
				w.attempt(false)
			}
			out.WriteHeader(http.StatusNoContent)
		case r.URL.Path == prefix+"handoff" && r.Method == http.MethodPost:
			w.mu.Lock()
			ready := w.state == "ready" && !w.running
			url := w.url
			if ready {
				w.running = true
			}
			w.mu.Unlock()
			if !ready {
				http.Error(out, "Not ready", http.StatusConflict)
				return
			}
			var err error
			if url == "" {
				url, err = w.signin(r.Context())
			}
			if err != nil {
				w.mu.Lock()
				w.running = false
				w.state, w.failure = "signin_failed", err.Error()
				w.mu.Unlock()
				http.Error(out, "Sign-in failed", http.StatusBadGateway)
				return
			}
			w.mu.Lock()
			w.url, w.running = url, false
			w.mu.Unlock()
			out.Header().Set("Content-Type", "application/json")
			_ = json.MarshalWrite(out, map[string]string{"url": url})
		default:
			http.NotFound(out, r)
		}
	})
}

func (w *restartWindow) waitForAcceptance(ctx context.Context, out io.Writer, progressURL string) error {
	if _, err := fmt.Fprintln(out, "ready "+progressURL); err != nil {
		return fmt.Errorf("reporting restart readiness: %w", err)
	}
	select {
	case <-w.accepted:
	case <-ctx.Done():
		select {
		case <-w.accepted:
		default:
			return ctx.Err()
		}
	case <-time.After(45 * time.Second):
		return errors.New("restart acceptance timed out")
	}
	w.attempt(true)
	return nil
}

func runSettingsRestart(ctx context.Context, root string) error {
	listener, origin, err := listenWebOrigin(ctx, true)
	if err != nil {
		return fmt.Errorf("listening for restart window: %w", err)
	}
	defer func() { _ = listener.Close() }()
	var capability [32]byte
	if _, err := rand.Read(capability[:]); err != nil {
		return fmt.Errorf("generating restart capability: %w", err)
	}
	prefix := "/" + hex.EncodeToString(capability[:]) + "/"
	progressURL := strings.TrimSuffix(origin, "/") + prefix
	host := strings.TrimPrefix(strings.TrimSuffix(origin, "/"), "http://")
	dir, err := os.MkdirTemp(root, "web-restart-")
	if err != nil {
		return fmt.Errorf("creating restart directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	launch, err := docweb.WriteRedirect(dir, progressURL)
	if err != nil {
		return err
	}
	w := &restartWindow{state: "restarting", seen: make(chan struct{}), accepted: make(chan struct{}), last: time.Now()}
	w.restart = func(ctx context.Context) error {
		if _, _, err := daemonconn.Restart(ctx, root, false); err != nil {
			return err
		}
		c, err := daemonconn.EnsureWeb(ctx)
		if c != nil {
			_ = c.Close()
		}
		return err
	}
	w.signin = func(ctx context.Context) (string, error) {
		c, err := daemonconn.EnsureWeb(ctx)
		if err != nil {
			return "", err
		}
		defer func() { _ = c.Close() }()
		return c.WebSessionURL(ctx)
	}
	server := &http.Server{Handler: w.serve(prefix, host), ReadHeaderTimeout: 10 * time.Second}
	defer func() { _ = server.Close() }()
	go func() { _ = server.Serve(listener) }()
	openCtx, cancelOpen := context.WithTimeout(ctx, 10*time.Second)
	err = openWebBrowser(openCtx, launch)
	cancelOpen()
	if err != nil {
		return fmt.Errorf("Docbank couldn't open a new window: %w", err) //nolint:staticcheck // Shown directly to the user.
	}
	select {
	case <-w.seen:
		if err := w.waitForAcceptance(ctx, os.Stdout, progressURL); err != nil {
			return err
		}
	case <-time.After(30 * time.Second):
		return errors.New("The new window didn't open.") //nolint:revive,staticcheck // Shown directly to the user.
	case <-ctx.Done():
		return ctx.Err()
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			w.mu.Lock()
			expired := !w.running && time.Since(w.last) >= 5*time.Minute
			w.mu.Unlock()
			if expired {
				return nil
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func init() {
	rootCmd.AddCommand(&cobra.Command{Use: "internal-settings-restart", Hidden: true, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		layout, err := home.Resolve()
		if err == nil {
			err = runSettingsRestart(cmd.Context(), layout.Root)
		}
		if err != nil {
			_, _ = fmt.Fprintln(os.Stdout, "error "+err.Error())
		}
		return err
	}})
}
