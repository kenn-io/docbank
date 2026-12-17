package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
)

func TestPhotoSearchRevalidationCompilesAfterPublication(t *testing.T) {
	t.Parallel()
	s, _ := newRenditionCatalogFixture(t)
	node := browsePhotoNode(t, s, "photo.jpg", browseHash("photo"), "image/jpeg")
	profile := catalogProcessingProfile(t, false)
	build := lexicalSearchBuild(s, profile, catalogBuildID, "mercury harbor")
	build.SourceSHA256 = node.BlobHash
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	first, err := s.StageLexicalGeneration(t.Context(), fakeHash("91"))
	require.NoError(t, err)
	attachment := RenditionAttachmentRecord{ID: catalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: node.CurrentVersionID, BuildID: build.ID, Profile: profile, AttachedAt: "2026-08-22T10:00:00.000000000Z"}
	head := RenditionHeadRecord{ContentVersionID: node.CurrentVersionID, ProcessingProfileFingerprint: profile.Fingerprint, AttachmentID: attachment.ID, PublishedAt: "2026-08-22T10:01:00.000000000Z"}
	require.NoError(t, s.PublishRenditionAndLexicalHeads(t.Context(), attachment, head, first.ID))
	second, err := s.StageLexicalGeneration(t.Context(), fakeHash("92"))
	require.NoError(t, err)
	publisher, err := Open(t.Context(), s.path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, publisher.Close()) })

	// Gate only BEGIN. Ordinary reads must remain available so compilation
	// outside the transaction would select the generation publication collects.
	started, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	readDB := s.db
	s.db = sql.OpenDB(photoSearchBeginConnector{
		db: readDB, start: sync.OnceFunc(func() { close(started) }), release: release,
	})
	t.Cleanup(func() {
		require.NoError(t, s.db.Close())
		require.NoError(t, readDB.Close())
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	scope := PhotoBrowseRequest{Query: snapshotTestQuery(t, `{}`)}
	lexical := snapshotTestQuery(t, `{"text":"mercury"}`)
	candidates := []SearchCandidateIdentity{{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Evidence: []SearchEvidenceIdentity{{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Kind: "node_name", NodeName: node.Name}}}}
	done := make(chan struct {
		result SearchCandidateRevalidation
		err    error
	}, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		result, err := s.RevalidateSearchCandidates(ctx, candidates, SearchOptions{PhotoScope: &scope, PhotoLexicalQuery: &lexical}, "", "")
		done <- struct {
			result SearchCandidateRevalidation
			err    error
		}{result, err}
	}()
	defer func() {
		cancel()
		resume()
		<-finished
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("revalidation did not reach BEGIN:", ctx.Err())
	}
	require.NoError(t, publisher.PublishRenditionAndLexicalHeads(t.Context(), attachment, head, second.ID))
	var remaining int
	require.NoError(t, publisher.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_lexical_generations WHERE generation_id=?`, first.ID).Scan(&remaining))
	require.Zero(t, remaining)
	resume()
	got := <-done
	require.NoError(t, got.err)
	require.Len(t, got.result.Candidates, 1)
	require.Equal(t, node.ID, got.result.Candidates[0].NodeID)
}

type photoSearchBeginConnector struct {
	db      *sql.DB
	start   func()
	release chan struct{}
	query   func(string)
}

func (c photoSearchBeginConnector) Driver() driver.Driver { return c.db.Driver() }

func (c photoSearchBeginConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	ready := make(chan photoSearchDriverConn)
	rawErr := make(chan error, 1)
	released, finished := make(chan struct{}), make(chan struct{})
	// Keep Raw active until the wrapping pool returns the connection. The
	// underlying connection is valid only for the duration of this callback.
	go func() {
		defer close(finished)
		rawErr <- conn.Raw(func(raw any) error {
			conn, ok := raw.(photoSearchDriverConn)
			if !ok {
				return errors.New("photo search connection lacks required driver interfaces")
			}
			ready <- conn
			<-released
			return nil
		})
	}()
	var raw photoSearchDriverConn
	select {
	case raw = <-ready:
	case err := <-rawErr:
		<-finished
		return nil, errors.Join(err, conn.Close())
	}
	return photoSearchBeginConn{
		photoSearchDriverConn: raw, start: c.start, release: c.release, query: c.query,
		close: func() error {
			close(released)
			<-finished
			return errors.Join(<-rawErr, conn.Close())
		},
	}, nil
}

type photoSearchDriverConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.Pinger
}

type photoSearchBeginConn struct {
	photoSearchDriverConn

	start   func()
	release chan struct{}
	close   func() error
	query   func(string)
}

func (c photoSearchBeginConn) Close() error { return c.close() }

func (c photoSearchBeginConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.query != nil {
		c.query(query)
	}
	return c.photoSearchDriverConn.QueryContext(ctx, query, args)
}

func (c photoSearchBeginConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	c.start()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.release:
		return c.photoSearchDriverConn.BeginTx(ctx, opts)
	}
}

func TestPhotoSemanticCoverageExcludesVideo(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	browsePhotoNode(t, s, "clip.mp4", browseHash("clip"), "video/mp4")
	request := PhotoBrowseRequest{Query: snapshotTestQuery(t, `{}`)}
	check := func(want int) {
		t.Helper()
		err := s.withSearchOptionsTx(t.Context(), SearchOptions{PhotoScope: &request}, func(tx *sql.Tx, opts SearchOptions) error {
			required, complete, err := s.semanticSearchCoverageTx(t.Context(), tx, "profile", "binding", document.EmbeddingInputImage, "space", opts)
			require.NoError(t, err)
			require.Equal(t, want, required)
			require.Zero(t, complete)
			return nil
		})
		require.NoError(t, err)
	}
	check(0)
	browsePhotoNode(t, s, "photo.jpg", browseHash("photo"), "image/jpeg")
	check(1)
}

func TestPhotoSemanticCoverageUsesGridPreview(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		gridFailed bool
		unrelated  document.VisualPreviewState
		want       int
	}{
		{"unrelated failed", false, document.VisualPreviewFailed, 1},
		{"unrelated unsupported", false, document.VisualPreviewUnsupported, 1},
		{"grid failed unrelated ready", true, document.VisualPreviewReady, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			photo := browsePhotoNode(t, s, "photo.jpg", browseHash(tc.name), "image/jpeg")
			grid, err := document.BuiltInVisualPreviewRecipe("grid")
			require.NoError(t, err)
			if tc.gridFailed {
				_, err = s.PublishVisualPreviewGeneration(t.Context(), photo.CurrentVersionID, terminalVisualPreviewWithRecipe(t, photo.BlobHash, grid, document.VisualPreviewFailed, "decode_failed"), nil)
				require.NoError(t, err)
			}
			other := visualPreviewRecipe()
			if tc.unrelated == document.VisualPreviewReady {
				_, err = s.PublishVisualPreviewGeneration(t.Context(), photo.CurrentVersionID, readyVisualPreviewWithRecipe(t, photo.BlobHash, browseHash("ready-output"), 9, other), &BlobPhysical{Encoding: looseEncodingRaw, StoredBytes: 9})
			} else {
				_, err = s.PublishVisualPreviewGeneration(t.Context(), photo.CurrentVersionID, terminalVisualPreviewWithRecipe(t, photo.BlobHash, other, tc.unrelated, "decode_failed"), nil)
			}
			require.NoError(t, err)
			request := PhotoBrowseRequest{Query: snapshotTestQuery(t, `{}`)}
			count, err := s.PhotoSearchScopeCount(t.Context(), SearchOptions{PhotoScope: &request})
			require.NoError(t, err)
			require.Equal(t, tc.want, count)
		})
	}
}

func TestPhotoSemanticCoverageExcludesTerminalPreviews(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	request := PhotoBrowseRequest{Query: snapshotTestQuery(t, `{}`)}
	check := func(want int) {
		t.Helper()
		count, err := s.PhotoSearchScopeCount(t.Context(), SearchOptions{PhotoScope: &request})
		require.NoError(t, err)
		require.Equal(t, want, count)
		err = s.withSearchOptionsTx(t.Context(), SearchOptions{PhotoScope: &request}, func(tx *sql.Tx, opts SearchOptions) error {
			required, complete, err := s.semanticSearchCoverageTx(t.Context(), tx, "profile", "binding", document.EmbeddingInputImage, "space", opts)
			require.NoError(t, err)
			require.Equal(t, want, required)
			require.Zero(t, complete)
			return nil
		})
		require.NoError(t, err)
	}
	grid, err := document.BuiltInVisualPreviewRecipe("grid")
	require.NoError(t, err)
	heic := browsePhotoNode(t, s, "photo.heic", browseHash("heic"), "image/heic")
	check(1)
	_, err = s.PublishVisualPreviewGeneration(t.Context(), heic.CurrentVersionID, terminalVisualPreviewWithRecipe(t, heic.BlobHash, grid, document.VisualPreviewUnsupported, "unsupported_media_type"), nil)
	require.NoError(t, err)
	check(0)
	photo := browsePhotoNode(t, s, "photo.jpg", browseHash("supported"), "image/jpeg")
	check(1)
	_, err = s.PublishVisualPreviewGeneration(t.Context(), photo.CurrentVersionID, terminalVisualPreviewWithRecipe(t, photo.BlobHash, grid, document.VisualPreviewFailed, "decode_failed"), nil)
	require.NoError(t, err)
	check(0)
	recipe := visualPreviewRecipe()
	recipe.MaxEdgePixels++
	_, err = s.PublishVisualPreviewGeneration(t.Context(), photo.CurrentVersionID, readyVisualPreviewWithRecipe(t, photo.BlobHash, browseHash("ready-output"), 9, recipe), &BlobPhysical{Encoding: looseEncodingRaw, StoredBytes: 9})
	require.NoError(t, err)
	check(0)
}
