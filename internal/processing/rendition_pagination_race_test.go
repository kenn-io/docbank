package processing

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/pgstoretest"
	"go.kenn.io/docbank/internal/store"
)

// renditionPaginationTrace runs one hook before each version lookup, so a
// test can change the catalog between selecting a page and reading it.
type renditionPaginationTrace struct {
	beforeQuery []func()
}

func (tr *renditionPaginationTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if len(tr.beforeQuery) > 0 && strings.Contains(data.SQL, "FROM content_versions cv JOIN nodes n ON n.id=cv.node_id") && strings.Contains(data.SQL, "rendition_heads") {
		f := tr.beforeQuery[0]
		tr.beforeQuery = tr.beforeQuery[1:]
		f()
	}
	return ctx
}

func (*renditionPaginationTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

type paginationRace struct {
	service *Service
	writer  *store.Store
	trace   *renditionPaginationTrace
	nodes   []store.Node
	blob    blob.WriteReceipt
}

func newPaginationRace(t *testing.T, files int) *paginationRace {
	t.Helper()
	ctx := t.Context()
	_, cfg, connection := pgstoretest.NewDatabase(t)
	writer, err := store.OpenPostgres(ctx, connection, cfg, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = writer.Close() })
	trace := &renditionPaginationTrace{}
	connection.Tracer = trace
	catalog, err := store.OpenPostgres(ctx, connection, cfg, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = catalog.Close() })
	f := publicationFixtureWithStore(t, t.TempDir(), catalog)
	provider := newWorkerProvider(t)
	stored := workerProcessingProfile(t, provider.Descriptor())
	var profile document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(stored.CanonicalProfile, &profile))
	profile.Rendition.TrustBoundary = string(provider.Descriptor().TrustBoundary)
	s, err := NewService(ctx, ServiceConfig{Catalog: catalog, Blobs: f.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{"pdf": {Profile: profile, RenditionProvider: provider}}})
	require.NoError(t, err)
	blob, err := f.blobs.WriteDetailedContext(ctx, bytes.NewReader(mediatest.PDF()))
	require.NoError(t, err)
	race := &paginationRace{service: s, writer: writer, trace: trace, blob: blob}
	for i := range files {
		node, err := catalog.CreateFile(ctx, catalog.RootID(), fmt.Sprintf("file-%d.pdf", i), blob.Hash, blob.Size, "application/pdf", processingBlobPhysical(t, blob))
		require.NoError(t, err)
		race.nodes = append(race.nodes, node)
	}
	return race
}

func (r *paginationRace) trash(t *testing.T, i int) func() {
	t.Helper()
	return func() {
		_, _, err := r.writer.Trash(t.Context(), r.nodes[i].ID, r.nodes[i].Revision)
		require.NoError(t, err)
	}
}

func (r *paginationRace) resolve(t *testing.T, limit, offset int) (RenditionResolutionPage, error) {
	t.Helper()
	return r.service.ResolveRenditions(t.Context(), ResolveRenditionsRequest{Profile: "pdf", SHA256: r.blob.Hash, Size: &r.blob.Size, Limit: limit, Offset: offset})
}

func nodeIDs(page RenditionResolutionPage) []int64 {
	ids := make([]int64, 0, len(page.Items))
	for _, item := range page.Items {
		ids = append(ids, item.NodeID)
	}
	return ids
}

// A file trashed after its page was selected makes the offsets after it
// shift. The service reselects, so the continuation never skips a file and
// always moves forward.
func TestResolveRenditionsReselectsWhenSelectedFileIsTrashed(t *testing.T) {
	t.Parallel()
	r := newPaginationRace(t, 5)
	r.trace.beforeQuery = []func(){r.trash(t, 1)}
	var got []int64
	offset := 0
	for range 10 {
		page, err := r.resolve(t, 2, offset)
		require.NoError(t, err)
		require.NotEmpty(t, page.Items)
		got = append(got, nodeIDs(page)...)
		if page.NextOffset == nil {
			break
		}
		require.Equal(t, offset+len(page.Items), *page.NextOffset)
		offset = *page.NextOffset
	}
	require.Equal(t, []int64{r.nodes[0].ID, r.nodes[2].ID, r.nodes[3].ID, r.nodes[4].ID}, got)
}

// A one-file page whose only file is trashed returns the next file, not an
// empty page that points back at the same offset.
func TestResolveRenditionsPageAdvancesWhenOnlySelectedFileIsTrashed(t *testing.T) {
	t.Parallel()
	r := newPaginationRace(t, 2)
	r.trace.beforeQuery = []func(){r.trash(t, 0)}
	page, err := r.resolve(t, 1, 0)
	require.NoError(t, err)
	require.Equal(t, []int64{r.nodes[1].ID}, nodeIDs(page))
	require.Nil(t, page.NextOffset)
}

// Files that keep leaving the selection end the request with a retryable
// error, and the same request then succeeds.
func TestResolveRenditionsReportsRepeatedSelectionChange(t *testing.T) {
	t.Parallel()
	r := newPaginationRace(t, 4)
	r.trace.beforeQuery = []func(){r.trash(t, 0), r.trash(t, 1), r.trash(t, 2)}
	_, err := r.resolve(t, 1, 0)
	require.ErrorIs(t, err, ErrResolutionChanged)
	page, err := r.resolve(t, 1, 0)
	require.NoError(t, err)
	require.Equal(t, []int64{r.nodes[3].ID}, nodeIDs(page))
}

func (r *paginationRace) replace(t *testing.T, i int, data []byte) func() {
	t.Helper()
	return func() {
		written, err := r.service.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(data))
		require.NoError(t, err)
		_, _, err = r.writer.ReplaceContent(t.Context(), r.nodes[i].ID, r.nodes[i].Revision, written.Hash, written.Size, "application/pdf", processingBlobPhysical(t, written))
		require.NoError(t, err)
	}
}

// A version replaced after its page was selected is left out, so the page
// never carries a stale item for bytes the caller asked about.
func TestResolveRenditionsDropsVersionReplacedAfterSelection(t *testing.T) {
	t.Parallel()
	r := newPaginationRace(t, 4)
	r.trace.beforeQuery = []func(){r.replace(t, 1, append(mediatest.PDF(), '\n'))}
	page, err := r.resolve(t, 2, 0)
	require.NoError(t, err)
	for _, item := range page.Items {
		require.NotEqual(t, "stale", item.State)
	}
	fresh, err := r.resolve(t, 2, 0)
	require.NoError(t, err)
	require.Equal(t, fresh, page)
	require.Equal(t, []int64{r.nodes[0].ID, r.nodes[2].ID}, nodeIDs(page))
}

// A file removed before the page's offset moves every later match. The
// page is selected again, so the total and the items agree with the catalog.
func TestResolveRenditionsReselectsWhenFileBeforeOffsetIsTrashed(t *testing.T) {
	t.Parallel()
	r := newPaginationRace(t, 5)
	r.trace.beforeQuery = []func(){r.trash(t, 0)}
	page, err := r.resolve(t, 2, 2)
	require.NoError(t, err)
	require.Equal(t, []int64{r.nodes[3].ID, r.nodes[4].ID}, nodeIDs(page))
	require.Equal(t, 4, page.Total)
	require.Nil(t, page.NextOffset)
}

// sqlHook runs fire once, before the first query whose SQL contains match
// and not except.
type sqlHook struct {
	match, except string
	fire          func()
}

func (h *sqlHook) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if h.fire != nil && strings.Contains(data.SQL, h.match) && !strings.Contains(data.SQL, h.except) {
		f := h.fire
		h.fire = nil
		f()
	}
	return ctx
}

func (*sqlHook) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// A media version whose occurrence is revoked after its rendition was read
// is not visible to the caller any more. The request returns what a file the
// caller can't see returns, an empty page, instead of a "missing" item that
// would reveal the file exists.
func TestResolveRenditionsTreatsRevokedVersionAsAbsent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	_, cfg, connection := pgstoretest.NewDatabase(t)
	hook := &sqlHook{match: "FROM media_occurrences o WHERE o.source_version_id IN", except: "rendition_heads"}
	connection.Tracer = hook
	catalog, err := store.OpenPostgres(ctx, connection, cfg, t.TempDir())
	require.NoError(t, err)
	f := mediaStateFixtureWithPublication(t, publicationFixtureWithStore(t, t.TempDir(), catalog))
	receipt, err := f.service.SubmitSuppliedMedia(ctx, f.suppliedRequest(uuid.New().String(), nil))
	require.NoError(t, err)
	require.NoError(t, f.run(t, f.enqueue(t, f.selector).ID))
	q := ResolveRenditionsRequest{Profile: "speech", NodeID: f.selector.NodeID, ContentVersionID: f.version.ID}
	page, err := f.service.ResolveRenditions(ctx, q)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, "ready", page.Items[0].State)

	hook.fire = func() {
		_, err := f.service.RevokeMediaOccurrence(ctx, uuid.New().String(), receipt.OccurrenceID, "1")
		require.NoError(t, err)
	}
	page, err = f.service.ResolveRenditions(ctx, q)
	require.NoError(t, err)
	require.Empty(t, page.Items)
	require.Zero(t, page.Total)
}
