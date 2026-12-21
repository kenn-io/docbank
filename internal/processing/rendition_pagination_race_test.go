package processing

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/pgstoretest"
	"go.kenn.io/docbank/internal/store"
)

type renditionPaginationTrace struct {
	beforeQuery func()
}

func (tr *renditionPaginationTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if tr.beforeQuery != nil && strings.Contains(data.SQL, "FROM content_versions cv JOIN nodes n ON n.id=cv.node_id") && strings.Contains(data.SQL, "rendition_heads") {
		f := tr.beforeQuery
		tr.beforeQuery = nil
		f()
	}
	return ctx
}

func (*renditionPaginationTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestResolveRenditionsPageWhenSelectedFileIsTrashed(t *testing.T) {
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
	first, err := catalog.CreateFile(ctx, catalog.RootID(), "first.pdf", blob.Hash, blob.Size, "application/pdf", processingBlobPhysical(t, blob))
	require.NoError(t, err)
	_, err = catalog.CreateFile(ctx, catalog.RootID(), "second.pdf", blob.Hash, blob.Size, "application/pdf", processingBlobPhysical(t, blob))
	require.NoError(t, err)
	var trashErr error
	triggered := false
	trace.beforeQuery = func() {
		triggered = true
		_, _, trashErr = writer.Trash(ctx, first.ID, first.Revision)
	}
	page, err := s.ResolveRenditions(ctx, ResolveRenditionsRequest{Profile: "pdf", SHA256: blob.Hash, Size: &blob.Size, Limit: 1})
	require.NoError(t, err)
	require.True(t, triggered)
	require.NoError(t, trashErr)
	if page.NextOffset != nil {
		require.Greater(t, *page.NextOffset, page.Offset, "continuation must advance after the selected file is trashed")
	}
}
