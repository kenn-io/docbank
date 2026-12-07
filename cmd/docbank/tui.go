package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os/signal"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"
	"uuid"

	tea "charm.land/bubbletea/v2"
	"github.com/spf13/cobra"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/telemetry"
	doctui "go.kenn.io/docbank/internal/tui"
)

var tuiProgramOptions []tea.ProgramOption

var tuiCmd = &cobra.Command{
	Example: `  docbank tui`,
	GroupID: groupInterfaces,
	Use:     "tui",
	Short:   "Browse and search the vault interactively",
	Long: `Open a terminal browser backed by the authenticated daemon API.

Navigation:
  Up/Down or j/k       Move between documents
  Enter or Right       Open a directory
  Enter on a file or i Inspect complete document authority
  x                    Move the selected node to recoverable trash
  T                    Browse and restore recoverable trash
  a                    Browse permanent audited history
  O                    Inspect storage and backup state
  Left or Backspace    Return to the parent directory
  /                    Search names and extracted text
  s                    Cycle the sort column
  v                    Reverse the sort direction
  r                    Refresh the current view
  ?                    Show keyboard help
  q                    Quit

Trash and restore require an explicit revision-bound confirmation. Permanent
deletion, storage maintenance, backup creation/restore, and permanent-audit
enrollment remain outside the TUI.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runTUI(cmd.Context(), cmd.OutOrStdout(), daemonconn.Ensure)
	},
}

// runTUI draws before it reaches the daemon: the model connects through ensure
// after its first frame, so a daemon that has to start never holds the screen.
// Nothing it starts outlives it.
func runTUI(ctx context.Context, out io.Writer, ensure tuiClientFactory) error {
	// Closing the terminal sends SIGHUP, which would otherwise end the process
	// with the terminal unrestored and the session unreported.
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGHUP)
	defer stop()
	// Requests end with the program, whichever way it ends.
	requests, cancel := context.WithCancel(ctx)
	defer cancel()
	backend := &tuiDaemonBackend{ensure: ensure}
	model, err := doctui.New(requests, backend)
	if err != nil {
		return err
	}
	started := time.Now()
	opts := []tea.ProgramOption{tea.WithOutput(out)}
	opts = append(opts, tuiProgramOptions...)
	program := tea.NewProgram(model, opts...)
	// Bubble Tea kills a program whose own context ends: it skips the final
	// frame and Run fails. A quit message ends it the way a key press does.
	quit := make(chan struct{})
	stopQuit := context.AfterFunc(ctx, func() {
		defer close(quit)
		program.Quit()
	})
	_, err = program.Run()
	if !stopQuit() {
		<-quit
	}
	cancel()
	// A close error here comes from a stream or connection the quit already ended.
	_ = backend.Close()
	failure := backend.connectFailure()
	if tuiProgramRan(err) && failure == nil {
		reportTUISessionEnded(ctx, &backend.telemetry, time.Since(started))
	}
	if err != nil {
		return fmt.Errorf("running docbank TUI: %w", err)
	}
	// The screen that showed the failure is gone; the error and its hint stay
	// in the terminal after the quit.
	return failure
}

func tuiProgramRan(err error) bool {
	return err == nil || errors.Is(err, tea.ErrInterrupted) || errors.Is(err, tea.ErrProgramKilled)
}

// tuiSessionReportBudget bounds the exit report. Tests replace it to end the
// budget themselves, without waiting on the clock.
var tuiSessionReportBudget = func(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 50*time.Millisecond)
}

// reportTUISessionEnded uses only a running daemon and gives up after 50 ms,
// so a quit stays prompt and no report outlives the command. ctx may already
// be canceled: that is what ended the session being reported.
func reportTUISessionEnded(ctx context.Context, gate *tuiTelemetry, elapsed time.Duration) {
	ctx, cancel := tuiSessionReportBudget(ctx)
	defer cancel()
	// Usage reporting is best effort.
	_ = sendTUISessionEnded(ctx, gate, elapsed)
}

func sendTUISessionEnded(ctx context.Context, gate *tuiTelemetry, elapsed time.Duration) error {
	properties := &apiclient.TelemetryEventProperties{Surface: "tui", DurationBucket: telemetry.DurationBucket(elapsed)}
	return gate.report(ctx, &apiclient.ReportTelemetryEventBody{Event: telemetry.EventSessionEnded, Properties: properties})
}

// errTUIClosed refuses a request that arrives after the TUI has ended.
var errTUIClosed = errors.New("docbank TUI is closing")

// begin admits one request and returns the call that ends it.
func (b *tuiDaemonBackend) begin() (func(), error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, errTUIClosed
	}
	b.requests.Add(1)
	return b.requests.Done, nil
}

// Close refuses new requests, waits for the running ones, and closes the
// processing streams and the connection they left open. It does not interrupt
// a request: cancel the context the requests run under first.
func (b *tuiDaemonBackend) Close() error {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	b.requests.Wait()
	b.mu.Lock()
	c, streams := b.initial, slices.Collect(maps.Keys(b.streams))
	b.initial = nil
	b.mu.Unlock()
	var errs []error
	for _, stream := range streams {
		errs = append(errs, stream.Close())
	}
	if c != nil {
		errs = append(errs, c.Close())
	}
	return errors.Join(errs...)
}

// tuiProcessingStream is a processing stream the backend can still close when
// the program ends before the model reads or closes it.
type tuiProcessingStream struct {
	doctui.ProcessingEventStream

	backend  *tuiDaemonBackend
	once     sync.Once
	closeErr error
}

func (s *tuiProcessingStream) Next() (api.ProcessingJobEvent, error) {
	done, err := s.backend.begin()
	if err != nil {
		return api.ProcessingJobEvent{}, err
	}
	defer done()
	return s.ProcessingEventStream.Next()
}

func (s *tuiProcessingStream) Close() error {
	s.once.Do(func() {
		s.backend.mu.Lock()
		delete(s.backend.streams, s)
		s.backend.mu.Unlock()
		s.closeErr = s.ProcessingEventStream.Close()
	})
	return s.closeErr
}

type tuiClientFactory func(context.Context) (*daemonconn.Connection, error)

// tuiDaemonBackend reacquires the daemon around each bounded interaction. A
// TUI can remain open longer than the configured daemon idle timeout, and a
// proven client intentionally refuses to reconnect its pinned socket to a
// replacement process.
type tuiDaemonBackend struct {
	mu      sync.Mutex
	ensure  tuiClientFactory
	initial *daemonconn.Connection
	// connectErr is the failure the last finished Connect showed. A new Connect clears it.
	connectErr error
	// requests counts the calls Close waits for; closed admits no more.
	requests sync.WaitGroup
	closed   bool
	streams  map[*tuiProcessingStream]struct{}

	telemetry tuiTelemetry
}

// Connect proves a daemon, starting one when none is running, and keeps the
// connection for the first request.
func (b *tuiDaemonBackend) Connect(ctx context.Context) error {
	done, err := b.begin()
	if err != nil {
		return err
	}
	defer done()
	// A retry replaces the failure it retries: quitting while it runs leaves
	// the user with no failure on screen.
	b.mu.Lock()
	b.connectErr = nil
	b.mu.Unlock()
	c, err := b.ensure(ctx)
	if retryAcquisition(err) {
		c, err = b.ensure(ctx)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case err == nil:
		b.initial = c
	case ctx.Err() == nil:
		// A connect the quit interrupted is not a failure the user saw.
		b.connectErr = err
	}
	return err
}

// connectFailure is the failure the user was left with when the daemon never answered.
func (b *tuiDaemonBackend) connectFailure() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.connectErr
}

// retryAcquisition reports whether a failed daemon acquisition earns one more attempt.
func retryAcquisition(err error) bool {
	return errors.Is(err, daemonconn.ErrTransientDaemonAcquisition) &&
		!errors.Is(err, context.Canceled) &&
		!errors.Is(err, context.DeadlineExceeded)
}

func (b *tuiDaemonBackend) acquire(ctx context.Context) (*daemonconn.Connection, error) {
	b.mu.Lock()
	if b.initial != nil {
		c := b.initial
		b.initial = nil
		b.mu.Unlock()
		return c, nil
	}
	b.mu.Unlock()
	return b.ensure(ctx)
}

func withTUIClient[T any](
	ctx context.Context, backend *tuiDaemonBackend,
	request func(*daemonconn.Connection) (T, error),
) (T, error) {
	var zero T
	done, err := backend.begin()
	if err != nil {
		return zero, err
	}
	defer done()
	for attempt := range 2 {
		c, err := backend.acquire(ctx)
		if err != nil {
			if attempt == 0 && retryAcquisition(err) {
				continue
			}
			return zero, err
		}
		result, requestErr := request(c)
		_ = c.Close()
		if requestErr == nil {
			return result, nil
		}
		if !daemonconn.IsTransportError(requestErr) ||
			errors.Is(requestErr, context.Canceled) ||
			errors.Is(requestErr, context.DeadlineExceeded) {
			return zero, requestErr
		}
		if attempt == 1 {
			return zero, fmt.Errorf("reconnecting to docbank daemon: %w", requestErr)
		}
	}
	return zero, errors.New("reconnecting to docbank daemon failed")
}

// withTUIMutationClient retries only daemon acquisition. Once a mutation is
// sent, a lost response is an unconfirmed outcome rather than permission to
// send the revision-bound operation again.
func withTUIMutationClient[T any](
	ctx context.Context, backend *tuiDaemonBackend,
	request func(*daemonconn.Connection) (T, error),
) (T, error) {
	var zero T
	done, err := backend.begin()
	if err != nil {
		return zero, err
	}
	defer done()
	for attempt := range 2 {
		c, err := backend.acquire(ctx)
		if err != nil {
			if attempt == 0 && retryAcquisition(err) {
				continue
			}
			return zero, err
		}
		result, requestErr := request(c)
		_ = c.Close()
		return result, requestErr
	}
	return zero, errors.New("acquiring docbank daemon failed")
}

func (b *tuiDaemonBackend) Stat(ctx context.Context, path string) (api.Node, error) {
	return withTUIClient(ctx, b, func(c *daemonconn.Connection) (api.Node, error) {
		result, err := c.API().ResolvePath(ctx, &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: path}})
		if err != nil {
			var zero api.Node
			return zero, err
		}
		return *result, nil
	})
}

func (b *tuiDaemonBackend) Node(ctx context.Context, nodeID int64) (api.Node, error) {
	return withTUIClient(ctx, b, func(c *daemonconn.Connection) (api.Node, error) {
		result, err := c.API().GetNode(ctx, &apiclient.GetNodeRequestOptions{PathParams: &apiclient.GetNodePath{ID: nodeID}})
		if err != nil {
			var zero api.Node
			return zero, err
		}
		return *result, nil
	})
}

func (b *tuiDaemonBackend) ChildrenPage(
	ctx context.Context, nodeID int64, limit, offset int,
) (api.NodePage, error) {
	return withTUIClient(ctx, b, func(c *daemonconn.Connection) (api.NodePage, error) {
		return c.ChildrenPage(ctx, nodeID, limit, offset)
	})
}

func (b *tuiDaemonBackend) Search(
	ctx context.Context, query string, limit int,
) (api.SearchReport, error) {
	return withTUIClient(ctx, b, func(c *daemonconn.Connection) (api.SearchReport, error) {
		return c.Search(ctx, query, limit)
	})
}

func (b *tuiDaemonBackend) NodeTags(
	ctx context.Context, nodeID int64, limit, offset int,
) (api.TagPage, error) {
	return withTUIClient(ctx, b, func(c *daemonconn.Connection) (api.TagPage, error) {
		return c.NodeTags(ctx, nodeID, limit, offset)
	})
}

func (b *tuiDaemonBackend) Jobs(ctx context.Context) ([]api.Job, error) {
	return withTUIClient(ctx, b, func(c *daemonconn.Connection) ([]api.Job, error) {
		response, err := c.API().ListJobs(ctx)
		if err != nil {
			return nil, err
		}
		return response.Items, nil
	})
}

func (b *tuiDaemonBackend) Packages(ctx context.Context, direction, after string, limit int) (api.PackagePage, error) {
	return withTUIClient(ctx, b, func(c *daemonconn.Connection) (api.PackagePage, error) {
		query := &apiclient.ListPackagesQuery{Limit: new(int64(limit))}
		if direction != "" {
			value := apiclient.ListPackagesQueryDirection(direction)
			query.Direction = &value
		}
		if after != "" {
			query.After = &after
		}
		result, err := c.API().ListPackages(ctx, &apiclient.ListPackagesRequestOptions{Query: query})
		if err != nil {
			return api.PackagePage{}, err
		}
		return *result, nil
	})
}

func (b *tuiDaemonBackend) PackageMembers(ctx context.Context, packageID string, afterOrdinal, limit int) (api.PackageMemberPage, error) {
	return withTUIClient(ctx, b, func(c *daemonconn.Connection) (api.PackageMemberPage, error) {
		result, err := c.API().ListPackageMembers(ctx, &apiclient.ListPackageMembersRequestOptions{
			PathParams: &apiclient.ListPackageMembersPath{PackageID: packageID},
			Query:      &apiclient.ListPackageMembersQuery{AfterOrdinal: new(int64(afterOrdinal)), Limit: new(int64(limit))},
		})
		if err != nil {
			return api.PackageMemberPage{}, err
		}
		return *result, nil
	})
}

func (b *tuiDaemonBackend) LookupLabel(ctx context.Context, label, packageID, cursor string, limit int) (api.PackageLabelCandidatePage, error) {
	return withTUIClient(ctx, b, func(c *daemonconn.Connection) (api.PackageLabelCandidatePage, error) {
		query := &apiclient.ListPackageLabelCandidatesQuery{Label: label, Limit: new(int64(limit))}
		if cursor != "" {
			query.Cursor = &cursor
		}
		if packageID != "" {
			query.PackageID = &packageID
		}
		result, err := c.API().ListPackageLabelCandidates(ctx, &apiclient.ListPackageLabelCandidatesRequestOptions{Query: query})
		if err != nil {
			return api.PackageLabelCandidatePage{}, err
		}
		return *result, nil
	})
}

func (b *tuiDaemonBackend) Info(ctx context.Context) (api.VaultInfo, error) {
	return withTUIClient(ctx, b, func(c *daemonconn.Connection) (api.VaultInfo, error) {
		result, err := c.API().VaultInfo(ctx)
		if err != nil {
			var zero api.VaultInfo
			return zero, err
		}
		return *result, nil
	})
}

func (b *tuiDaemonBackend) BackupList(
	ctx context.Context,
) ([]api.BackupSnapshot, error) {
	return withTUIClient(ctx, b, func(c *daemonconn.Connection) ([]api.BackupSnapshot, error) {
		response, err := c.API().ListBackupSnapshots(ctx, &apiclient.ListBackupSnapshotsRequestOptions{Query: &apiclient.ListBackupSnapshotsQuery{Repo: new("")}})
		if err != nil {
			return nil, err
		}
		return response.Items, nil
	})
}

func (b *tuiDaemonBackend) ProcessingProfiles(
	ctx context.Context,
) ([]api.ProcessingProfileSummary, error) {
	return withTUIClient(ctx, b, func(c *daemonconn.Connection) ([]api.ProcessingProfileSummary, error) {
		result, err := c.API().ListDocumentProcessingProfiles(ctx, &apiclient.ListDocumentProcessingProfilesRequestOptions{})
		if err != nil {
			var zero []api.ProcessingProfileSummary
			return zero, err
		}
		return *result, nil
	})
}

func (b *tuiDaemonBackend) PlanProcessing(
	ctx context.Context, request api.ProcessingPlanRequest,
) (api.ProcessingPlan, error) {
	return withTUIClient(ctx, b, func(c *daemonconn.Connection) (api.ProcessingPlan, error) {
		result, err := c.API().PlanDocumentProcessing(ctx, &apiclient.PlanDocumentProcessingRequestOptions{Body: new(request)})
		if err != nil {
			var zero api.ProcessingPlan
			return zero, err
		}
		return *result, nil
	})
}

func (b *tuiDaemonBackend) DocumentCoverage(
	ctx context.Context, profile string, fence api.DocumentSourceFence,
) (api.CoverageReport, error) {
	return withTUIClient(ctx, b, func(c *daemonconn.Connection) (api.CoverageReport, error) {
		vaultID, err := uuid.Parse(fence.VaultUID)
		if err != nil {
			return api.CoverageReport{}, fmt.Errorf("parsing coverage vault ID: %w", err)
		}
		report, err := c.API().GetDocumentProcessingCoverage(ctx, &apiclient.GetDocumentProcessingCoverageRequestOptions{Query: &apiclient.GetDocumentProcessingCoverageQuery{Profile: profile, VaultUID: vaultID, ContentVersionID: fence.ContentVersionIDs}})
		if err != nil {
			return api.CoverageReport{}, err
		}
		return *report, nil
	})
}

func (b *tuiDaemonBackend) SearchDocuments(
	ctx context.Context, request api.DocumentSearchRequest,
) (api.DocumentSearchReport, error) {
	return withTUIClient(ctx, b, func(c *daemonconn.Connection) (api.DocumentSearchReport, error) {
		return c.SearchDocuments(ctx, request)
	})
}

func (b *tuiDaemonBackend) SimilarDocuments(ctx context.Context, request api.DocumentSimilarRequest) (api.DocumentSimilarReport, error) {
	return withTUIClient(ctx, b, func(c *daemonconn.Connection) (api.DocumentSimilarReport, error) {
		return c.SimilarDocuments(ctx, request)
	})
}

func (b *tuiDaemonBackend) StartProcessingStream(
	ctx context.Context, request api.StartProcessingRequest, profileFingerprint string,
) (doctui.ProcessingEventStream, error) {
	return withTUIMutationClient(ctx, b, func(c *daemonconn.Connection) (doctui.ProcessingEventStream, error) {
		stream, err := c.StartProcessingStream(ctx, request, profileFingerprint)
		if err != nil {
			return nil, err
		}
		tracked := &tuiProcessingStream{ProcessingEventStream: stream, backend: b}
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.streams == nil {
			b.streams = map[*tuiProcessingStream]struct{}{}
		}
		b.streams[tracked] = struct{}{}
		return tracked, nil
	})
}

func (b *tuiDaemonBackend) ProcessingStatus(
	ctx context.Context, jobID string,
) (api.ProcessingStatus, error) {
	return withTUIClient(ctx, b, func(c *daemonconn.Connection) (api.ProcessingStatus, error) {
		return c.ProcessingStatus(ctx, jobID)
	})
}

func (b *tuiDaemonBackend) RenditionForSelector(
	ctx context.Context, selector api.ProcessingSelector, maxBytes int64,
) (doctui.Rendition, error) {
	return withTUIClient(ctx, b, func(c *daemonconn.Connection) (doctui.Rendition, error) {
		stream, err := c.RenditionForSelector(ctx, selector, maxBytes)
		if err != nil {
			return doctui.Rendition{}, err
		}
		var markdown bytes.Buffer
		_, copyErr := stream.CopyVerified(&markdown)
		if err := errors.Join(copyErr, stream.Close()); err != nil {
			return doctui.Rendition{}, err
		}
		return doctui.Rendition{
			Markdown: markdown.String(), AttachmentID: stream.AttachmentID,
			BuildID: stream.BuildID, ArtifactID: stream.ArtifactID,
			SHA256: stream.BlobHash, Size: stream.Size,
			Completeness: stream.Completeness, Warnings: stream.Warnings,
		}, nil
	})
}

func (b *tuiDaemonBackend) TrashPage(
	ctx context.Context, limit, offset int,
) (api.TrashPage, error) {
	return withTUIClient(ctx, b, func(c *daemonconn.Connection) (api.TrashPage, error) {
		result, err := c.API().ListTrash(ctx, &apiclient.ListTrashRequestOptions{Query: &apiclient.ListTrashQuery{Limit: new(int64(limit)), Offset: new(int64(offset))}})
		if err != nil {
			var zero api.TrashPage
			return zero, err
		}
		return *result, nil
	})
}

func (b *tuiDaemonBackend) Trash(
	ctx context.Context, nodeID, revision int64,
) (api.Node, error) {
	node, err := withTUIMutationClient(ctx, b, func(c *daemonconn.Connection) (api.Node, error) {
		result, err := c.API().TrashNode(ctx, &apiclient.TrashNodeRequestOptions{PathParams: &apiclient.TrashNodePath{ID: nodeID}, Header: &apiclient.TrashNodeHeaders{IfMatch: strconv.Quote(strconv.FormatInt(revision, 10))}})
		if err != nil {
			var zero api.Node
			return zero, err
		}
		return *result, nil
	})
	if daemonconn.IsTransportError(err) || daemonconn.IsResponseDecodeError(err) {
		return api.Node{}, doctui.NewMutationUnconfirmedError("trash", err)
	}
	return node, err
}

func (b *tuiDaemonBackend) Restore(
	ctx context.Context, nodeID, revision int64,
) (api.Node, error) {
	node, err := withTUIMutationClient(ctx, b, func(c *daemonconn.Connection) (api.Node, error) {
		result, err := c.API().RestoreNode(ctx, &apiclient.RestoreNodeRequestOptions{PathParams: &apiclient.RestoreNodePath{ID: nodeID}, Header: &apiclient.RestoreNodeHeaders{IfMatch: strconv.Quote(strconv.FormatInt(revision, 10))}})
		if err != nil {
			var zero api.Node
			return zero, err
		}
		return *result, nil
	})
	if daemonconn.IsTransportError(err) || daemonconn.IsResponseDecodeError(err) {
		return api.Node{}, doctui.NewMutationUnconfirmedError("restore", err)
	}
	return node, err
}

func (b *tuiDaemonBackend) AuditHistory(
	ctx context.Context, path string, nodeID int64, limit int, cursor string,
) (api.AuditEventPage, error) {
	return withTUIClient(ctx, b, func(c *daemonconn.Connection) (api.AuditEventPage, error) {
		return c.AuditHistory(ctx, path, nodeID, limit, cursor)
	})
}

func (b *tuiDaemonBackend) ReportScreen(ctx context.Context, screen string) error {
	done, err := b.begin()
	if err != nil {
		return err
	}
	defer done()
	return b.telemetry.report(ctx, &apiclient.ReportTelemetryEventBody{
		Event:      telemetry.EventScreenViewed,
		Properties: &apiclient.TelemetryEventProperties{Screen: screen, Surface: "tui"},
	})
}

func (b *tuiDaemonBackend) ReportAction(ctx context.Context, event, searchType, kind string) error {
	if !actionReportingAllowed(true, false) {
		return nil
	}
	_, err := withTUIMutationClient(ctx, b, func(c *daemonconn.Connection) (struct{}, error) {
		return struct{}{}, postAction(ctx, c, event, "tui", searchType, kind)
	})
	return err
}

func init() {
	rootCmd.AddCommand(tuiCmd)
}
