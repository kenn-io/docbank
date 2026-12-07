// Command docbank-conversion-worker serves a bounded private conversion spool.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// workerStopTimeout is the one deadline of a shutdown: ending the requests,
// joining the worker, and releasing the spool all finish within it.
var workerStopTimeout = 10 * time.Second

// workerDrainTimeout is the share of workerStopTimeout that requests in flight
// get to finish. Their connections are closed after it, and what is left of
// the deadline is for their handlers to return and the spool to be released.
var workerDrainTimeout = 8 * time.Second

// runWorker is the worker's polling loop. Tests replace it with one that
// ignores cancellation.
var runWorker = (*Worker).Run

// releaseSpool starts releasing the spool and returns where the result
// arrives. Close waits for the requests that still use the spool and takes no
// context, so the caller applies the deadline. A test replaces it.
var releaseSpool = func(worker *Worker) <-chan error {
	released := make(chan error, 1)
	go func() { released <- worker.Close() }()
	return released
}

// errStillRunning reports a shutdown that ran out of time. The spool stays
// owned, because what is still running may be using it.
var errStillRunning = errors.New("conversion worker did not stop")

// stillRunningError is the errStillRunning an operator reads. Its text is
// one line. A failure of the worker's own comes first when there is one,
// because it is what the operator can act on and it is not why the spool
// stayed owned. Without one, the text says what to do next: the operating
// system releases the spool when the process exits, so a restart is safe.
type stillRunningError struct {
	timeout time.Duration
	// failure is what the server or the conversion runner failed with.
	failure error
}

func (e *stillRunningError) Error() string {
	if e.failure != nil {
		return fmt.Sprintf("conversion worker failed: %v; it did not stop within %s and is exiting", e.failure, e.timeout)
	}
	return fmt.Sprintf("%v within %s and is exiting; start it again on the same spool", errStillRunning, e.timeout)
}

func (e *stillRunningError) Unwrap() []error { return []error{errStillRunning, e.failure} }

func main() {
	// This standalone service owns the root lifetime; requests derive from it.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	if err := run(ctx, os.Args[1:], os.Getenv, os.Stderr); err != nil && (errors.Is(err, errStillRunning) || !errors.Is(err, context.Canceled)) {
		_, _ = fmt.Fprintln(os.Stderr, err)
		stop()
		os.Exit(1)
	}
	stop()
}

func run(ctx context.Context, args []string, environment func(string) string, output io.Writer) error {
	flags := flag.NewFlagSet("docbank-conversion-worker", flag.ContinueOnError)
	flags.SetOutput(output)
	var options Options
	var listen string
	flags.StringVar(&options.Directory, "directory", "", "private worker spool (required)")
	flags.StringVar(&options.BackendURL, "backend", "", "exclusive numeric loopback Docling origin (required)")
	flags.StringVar(&listen, "listen", "127.0.0.1:5002", "explicit loopback, private, or shared-network IP and port")
	flags.Int64Var(&options.MaxSourceBytes, "max-source-bytes", 64<<20, "source byte limit, at most 100 MiB")
	flags.Int64Var(&options.MaxResultBytes, "max-result-bytes", 64<<20, "result byte limit, at most 128 MiB")
	flags.IntVar(&options.MaxJobs, "max-jobs", 128, "retained job limit, at most 128")
	flags.Int64Var(&options.MaxSpoolBytes, "max-spool-bytes", 40<<30, "reserved gateway storage, at most 40 GiB")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("configure conversion worker: %w", err)
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected worker arguments")
	}
	address, err := netip.ParseAddrPort(listen)
	shared := netip.MustParsePrefix("100.64.0.0/10")
	if err != nil || address.Port() == 0 || address.Addr().IsUnspecified() || (!address.Addr().IsLoopback() && !address.Addr().IsPrivate() && !shared.Contains(address.Addr())) {
		return errors.New("worker listener must be an explicit loopback, private, or shared-network IP and port")
	}
	if backendMatchesListener(options.BackendURL, address) {
		return errors.New("backend must differ from worker listener")
	}
	if options.Directory == "" {
		return errors.New("worker directory is required")
	}
	options.Directory, err = filepath.Abs(options.Directory)
	if err != nil {
		return fmt.Errorf("configure conversion worker: %w", err)
	}
	options.APIKey = environment("DOCBANK_WORKER_API_KEY")
	options.BackendKey = environment("DOCBANK_WORKER_BACKEND_KEY")
	worker, err := Open(ctx, options)
	if err != nil {
		return fmt.Errorf("configure conversion worker: %w", err)
	}
	lifetime, cancel := context.WithCancel(ctx)
	defer cancel()
	listener, err := (&net.ListenConfig{}).Listen(lifetime, "tcp", listen)
	if err != nil {
		return errors.Join(fmt.Errorf("configure conversion worker: %w", err), worker.Close())
	}
	server := &http.Server{Handler: worker, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 2 * time.Minute, WriteTimeout: 2 * time.Minute, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10, BaseContext: func(net.Listener) context.Context { return lifetime }}
	serving := make(chan error, 1)
	running := make(chan error, 1)
	go func() { serving <- server.Serve(listener) }()
	go func() { running <- runWorker(worker, lifetime) }()
	// failure is what the server or the conversion runner failed with.
	// stopped is the context that ended. A stop in time returns both.
	var failure, stopped error
	select {
	case <-ctx.Done():
		stopped = ctx.Err()
	case err := <-serving:
		if !errors.Is(err, http.ErrServerClosed) {
			failure = err
		}
		serving = nil
	case err := <-running:
		if !errors.Is(err, context.Canceled) {
			failure = err
		}
		running = nil
	}
	cancel()
	cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), workerStopTimeout)
	defer stop()
	// Past the deadline nothing more is released: Close waits for whatever
	// still uses the spool, so it would never return. The process exits with
	// the spool owned, and the operating system releases it.
	stillRunning := func() error {
		return &stillRunningError{timeout: workerStopTimeout, failure: failure}
	}
	drain, stopDrain := context.WithTimeout(cleanup, workerDrainTimeout)
	err = server.Shutdown(drain)
	stopDrain()
	if err != nil {
		if !errors.Is(err, context.DeadlineExceeded) {
			failure = errors.Join(failure, err)
		}
		// A request that outlasted the drain loses its connection, so that its
		// handler returns while there is still time to release the spool.
		failure = errors.Join(failure, server.Close())
	}
	if serving != nil {
		err := <-serving
		if !errors.Is(err, http.ErrServerClosed) {
			failure = errors.Join(failure, err)
		}
	}
	if running != nil {
		select {
		case err := <-running:
			if !errors.Is(err, context.Canceled) {
				failure = errors.Join(failure, err)
			}
		case <-cleanup.Done():
		}
	}
	// The deadline is final. A select picks at random between a runner that
	// has returned and a deadline that has passed, so the deadline is checked
	// on its own before anything is released.
	if cleanup.Err() != nil {
		return stillRunning()
	}
	select {
	case err := <-releaseSpool(worker):
		return errors.Join(stopped, failure, err)
	case <-cleanup.Done():
		return stillRunning()
	}
}

func backendMatchesListener(origin string, listener netip.AddrPort) bool {
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Scheme != "http" {
		return false
	}
	address, err := netip.ParseAddr(parsed.Hostname())
	if err != nil {
		return false
	}
	port := uint64(80)
	if parsed.Port() != "" {
		port, err = strconv.ParseUint(parsed.Port(), 10, 16)
		if err != nil {
			return false
		}
	}
	return address.Unmap().WithZone("") == listener.Addr().Unmap().WithZone("") && uint16(port) == listener.Port()
}
