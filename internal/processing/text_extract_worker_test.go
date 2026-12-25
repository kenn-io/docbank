package processing

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/packstore"

	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/recordtime"
	"go.kenn.io/docbank/internal/store"
	docsqlite "go.kenn.io/docbank/sqlite"
)

type transientBlobReader struct {
	delegate verifiedBlobReader
	failures int
	calls    int
}

func (r *transientBlobReader) OpenStreamContext(
	ctx context.Context, hash string,
) (packstore.VerifiedReadCloser, int64, error) {
	r.calls++
	if r.calls <= r.failures {
		return nil, 0, errors.New("temporary read failure")
	}
	return r.delegate.OpenStreamContext(ctx, hash)
}

type workerCatalogStub struct {
	seed    func(context.Context, string, int64) error
	pending func(context.Context, int) ([]store.ExtractionCandidate, error)
}

func (c *workerCatalogStub) SeedTextExtractionQueue(
	ctx context.Context, extractor string, version int64,
) error {
	if c.seed != nil {
		return c.seed(ctx, extractor, version)
	}
	return nil
}

func (c *workerCatalogStub) PendingTextExtractions(
	ctx context.Context, limit int,
) ([]store.ExtractionCandidate, error) {
	if c.pending != nil {
		return c.pending(ctx, limit)
	}
	return nil, nil
}

func (c *workerCatalogStub) DeferTextExtraction(
	context.Context, string, time.Time,
) error {
	return nil
}

func (c *workerCatalogStub) RecordExtraction(context.Context, store.ExtractionResult) error {
	return nil
}

func (c *workerCatalogStub) TextAdded() <-chan struct{} {
	return nil
}

type workerBlobReaderStub struct {
	calls atomic.Int32
}

func (r *workerBlobReaderStub) OpenStreamContext(
	context.Context, string,
) (packstore.VerifiedReadCloser, int64, error) {
	r.calls.Add(1)
	return nil, 0, errors.New("unexpected blob read")
}

type failingTextCatalog struct {
	*store.Store

	seedAttempts atomic.Int32
	failScan     atomic.Bool
}

func (c *failingTextCatalog) SeedTextExtractionQueueBatched(ctx context.Context, name string, version int64, batchSize int, mutate func(context.Context, func() error) error) error {
	if c.seedAttempts.Add(1) == 1 {
		return errors.New("disk full")
	}
	return c.Store.SeedTextExtractionQueueBatched(ctx, name, version, batchSize, mutate)
}

func (c *failingTextCatalog) PendingTextExtractions(ctx context.Context, limit int) ([]store.ExtractionCandidate, error) {
	if c.failScan.Swap(false) {
		return nil, errors.New("disk full")
	}
	return c.Store.PendingTextExtractions(ctx, limit)
}

func TestWorkerRecoversFromCatalogErrors(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		s, err := store.Open(t.Context(), filepath.Join(dir, "docbank.db"))
		require.NoError(t, err)
		defer func() { require.NoError(t, s.Close()) }()
		blobs, err := blob.New(store.NewPackCatalog(s), filepath.Join(dir, "blobs"))
		require.NoError(t, err)
		defer func() { require.NoError(t, blobs.Close()) }()
		catalog := &failingTextCatalog{Store: s}
		worker, err := NewTextExtractWorker(catalog, blobs, nil)
		require.NoError(t, err)
		worker.interval = time.Second
		supervisor := jobs.New(t.Context(), nil)
		require.NoError(t, supervisor.StartWorker("text", worker.Run))
		defer func() { require.NoError(t, supervisor.Shutdown(t.Context())) }()
		synctest.Wait()
		assert.Contains(t, supervisor.Snapshot()[0].Error, "disk full")
		assert.Equal(t, jobs.StatusRunning, supervisor.Snapshot()[0].Status)
		time.Sleep(worker.interval)
		synctest.Wait()
		catalog.failScan.Store(true)
		time.Sleep(worker.interval)
		synctest.Wait()
		assert.Contains(t, supervisor.Snapshot()[0].Error, "disk full")
		assert.Equal(t, jobs.StatusRunning, supervisor.Snapshot()[0].Status)
		hash, size, err := blobs.WriteContext(t.Context(), strings.NewReader("recoverable nebula"))
		require.NoError(t, err)
		_, err = s.CreateFile(t.Context(), s.RootID(), "notes.txt", hash, size, "text/plain")
		require.NoError(t, err)
		time.Sleep(worker.interval)
		synctest.Wait()
		hits, _, err := s.SearchPage(t.Context(), "nebula", 10)
		require.NoError(t, err)
		require.Len(t, hits, 1)
		require.Equal(t, int32(2), catalog.seedAttempts.Load())
		assert.Empty(t, supervisor.Snapshot()[0].Error)
	})
}

func TestWorkerRunsStartupSeedThroughMutationGate(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	var inGate atomic.Bool
	var seededInGate atomic.Bool
	var gateCalls atomic.Int32
	catalog := &workerCatalogStub{
		seed: func(context.Context, string, int64) error {
			seededInGate.Store(inGate.Load())
			cancel()
			return nil
		},
		pending: func(ctx context.Context, _ int) ([]store.ExtractionCandidate, error) {
			return nil, ctx.Err()
		},
	}
	w, err := NewTextExtractWorker(catalog, &workerBlobReaderStub{}, func(ctx context.Context, fn func() error) error {
		gateCalls.Add(1)
		inGate.Store(true)
		defer inGate.Store(false)
		return fn()
	})
	require.NoError(t, err)

	require.ErrorIs(t, w.Run(ctx), context.Canceled)
	assert.True(t, seededInGate.Load())
	assert.Equal(t, int32(1), gateCalls.Load())
}

func TestWorkerStopsBeforeMutationBodyWhenAdmissionIsCanceled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	admissionEntered := make(chan struct{})
	var gateCalls atomic.Int32
	catalog := &workerCatalogStub{
		pending: func(context.Context, int) ([]store.ExtractionCandidate, error) {
			return []store.ExtractionCandidate{{BlobHash: strings.Repeat("a", 64)}}, nil
		},
	}
	reader := &workerBlobReaderStub{}
	w, err := NewTextExtractWorker(catalog, reader, func(ctx context.Context, fn func() error) error {
		if gateCalls.Add(1) == 1 {
			return fn()
		}
		close(admissionEntered)
		<-ctx.Done()
		return ctx.Err()
	})
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	<-admissionEntered
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	assert.Equal(t, int32(2), gateCalls.Load())
	assert.Zero(t, reader.calls.Load())
}

func TestWorkerIndexesVerifiedUTF8AndUsesMutationGate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s, err := store.Open(t.Context(), filepath.Join(dir, "docbank.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	blobs, err := blob.New(store.NewPackCatalog(s), filepath.Join(dir, "blobs"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, blobs.Close()) })

	content := "The lighthouse keeps a verified archive.\n"
	hash, size, err := blobs.WriteContext(t.Context(), strings.NewReader(content))
	require.NoError(t, err)
	node, err := s.CreateFile(
		t.Context(), s.RootID(), "notes.md", hash, size, "text/markdown; charset=utf-8",
	)
	require.NoError(t, err)
	packed, err := blobs.Maintainer().Pack(t.Context(), packstore.PackOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, packed.BlobsPacked, "extraction must read through packed storage")

	gateCalls := 0
	w, err := NewTextExtractWorker(s, blobs, func(_ context.Context, fn func() error) error {
		gateCalls++
		return fn()
	})
	require.NoError(t, err)
	processed, err := w.ScanOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, processed)
	assert.Equal(t, 1, gateCalls)

	hits, truncated, err := s.SearchPage(t.Context(), "lighthouse", 10)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.False(t, truncated)
	assert.Equal(t, node.ID, hits[0].Node.ID)
	assert.Equal(t, store.SearchMatchContent, hits[0].Match)

	processed, err = w.ScanOnce(t.Context())
	require.NoError(t, err)
	assert.Zero(t, processed)
	assert.Equal(t, 1, gateCalls)
}

func TestWorkerRecordsDeterministicFailuresWithoutOpeningOversizeBlob(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s, err := store.Open(t.Context(), filepath.Join(dir, "docbank.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	blobs, err := blob.New(store.NewPackCatalog(s), filepath.Join(dir, "blobs"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, blobs.Close()) })

	// Metadata authority is enough for this branch: the size policy rejects it
	// before opening physical content.
	_, err = s.CreateFile(t.Context(), s.RootID(), "huge.txt",
		strings.Repeat("a", 64), MaxExtractTextBytes+1, "text/plain")
	require.NoError(t, err)
	w, err := NewTextExtractWorker(s, blobs, nil)
	require.NoError(t, err)
	processed, err := w.ScanOnce(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, processed)

	pending, err := s.PendingTextExtractions(t.Context(), 10)
	require.NoError(t, err)
	assert.Empty(t, pending)
}

func TestWorkerRetriesTransientOpenFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Retry eligibility and the worker must agree even off the runtime clock.
		t.Setenv(recordtime.FixedEpochEnv, time.Now().Add(-90*24*time.Hour).Format(time.RFC3339))
		t.Setenv("DOCBANK_SCREENSHOT_START", "")
		_, err := recordtime.StartFixedEpochFromEnv()
		require.NoError(t, err)
		defer recordtime.Start(time.Time{})
		dir := t.TempDir()
		s, err := store.Open(t.Context(), filepath.Join(dir, "docbank.db"))
		require.NoError(t, err)
		defer func() { require.NoError(t, s.Close()) }()
		blobs, err := blob.New(store.NewPackCatalog(s), filepath.Join(dir, "blobs"))
		require.NoError(t, err)
		defer func() { require.NoError(t, blobs.Close()) }()

		content := "A recoverable nebula record.\n"
		hash, size, err := blobs.WriteContext(t.Context(), strings.NewReader(content))
		require.NoError(t, err)
		_, err = s.CreateFile(t.Context(), s.RootID(), "notes.txt", hash, size, "text/plain")
		require.NoError(t, err)
		reader := &transientBlobReader{delegate: blobs, failures: 1}
		w, err := NewTextExtractWorker(s, reader, nil)
		require.NoError(t, err)
		w.interval = 5 * time.Millisecond
		w.retry = 10 * time.Millisecond

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- w.Run(ctx) }()
		defer func() {
			cancel()
			require.NoError(t, <-done)
		}()
		search := func() int {
			hits, _, err := s.SearchPage(t.Context(), "nebula", 10)
			require.NoError(t, err)
			return len(hits)
		}

		// The first scan fails to open the blob and defers it; the worker idles.
		synctest.Wait()
		require.Equal(t, 1, reader.calls)
		require.Zero(t, search())

		// Idle scans before the retry delay leave the deferred blob alone.
		time.Sleep(w.retry - time.Millisecond)
		synctest.Wait()
		require.Equal(t, 1, reader.calls)
		require.Zero(t, search())

		// A scan after the retry delay opens the blob again and indexes it.
		time.Sleep(w.interval)
		synctest.Wait()
		require.Equal(t, 2, reader.calls)
		require.Equal(t, 1, search())
	})
}

func TestWorkerUsesBatchedStartupSeedingOutsideMutationGate(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "docbank.db")
		s, err := store.Open(t.Context(), dbPath)
		require.NoError(t, err)
		defer func() { require.NoError(t, s.Close()) }()
		blobs, err := blob.New(store.NewPackCatalog(s), filepath.Join(dir, "blobs"))
		require.NoError(t, err)
		defer func() { require.NoError(t, blobs.Close()) }()

		for i := range 3 {
			content := fmt.Sprintf("batched startup aurora token-%d\n", i)
			hash, size, writeErr := blobs.WriteContext(t.Context(), strings.NewReader(content))
			require.NoError(t, writeErr)
			_, createErr := s.CreateFile(t.Context(), s.RootID(), fmt.Sprintf("doc-%d.txt", i), hash, size, "text/plain")
			require.NoError(t, createErr)
		}

		// Clear the extraction queue so Run must rediscover all three files during startup seeding.
		rawDB, err := store.DefaultSQLiteDriver().Open(dbPath, docsqlite.OpenOptions{
			Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Immediate,
		})
		require.NoError(t, err)
		_, err = rawDB.ExecContext(t.Context(), `DELETE FROM text_extraction_queue`)
		require.NoError(t, err)
		require.NoError(t, rawDB.Close())

		var seedMutateCalls atomic.Int32
		var totalMutateCalls atomic.Int32
		w, err := NewTextExtractWorker(s, blobs, func(_ context.Context, fn func() error) error {
			call := totalMutateCalls.Add(1)
			if call <= 2 {
				seedMutateCalls.Add(1)
			}
			return fn()
		})
		require.NoError(t, err)
		w.seedBatchSize = 2
		w.interval = 5 * time.Millisecond

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- w.Run(ctx) }()

		synctest.Wait()
		cancel()
		require.NoError(t, <-done)

		// 3 missing files with seedBatchSize=2 take 2 seed gate calls + 3 extraction writes.
		assert.Equal(t, int32(2), seedMutateCalls.Load())
		assert.Equal(t, int32(5), totalMutateCalls.Load())

		hits, _, err := s.SearchPage(t.Context(), "aurora", 10)
		require.NoError(t, err)
		assert.Len(t, hits, 3)

		// Re-running once all files are extracted performs discovery outside the mutation gate
		// and never enters mutate when there is nothing left to seed or extract.
		var noopMutateCalls atomic.Int32
		w2, err := NewTextExtractWorker(s, blobs, func(_ context.Context, fn func() error) error {
			noopMutateCalls.Add(1)
			return fn()
		})
		require.NoError(t, err)
		w2.seedBatchSize = 2
		w2.interval = 5 * time.Millisecond

		ctx2, cancel2 := context.WithCancel(t.Context())
		done2 := make(chan error, 1)
		go func() { done2 <- w2.Run(ctx2) }()

		synctest.Wait()
		cancel2()
		require.NoError(t, <-done2)
		assert.Zero(t, noopMutateCalls.Load(), "discovery scan with no missing work must not acquire the mutation gate")
	})
}

func TestWorkerIndexesWindowsText(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, blobs := packageImportStorage(t, sqlitePackageImportCatalog)
	w, err := NewTextExtractWorker(s, blobs, nil)
	require.NoError(t, err)

	for _, tc := range []struct {
		name, mime, content, query string
		want                       int
	}{
		{"bank.csv", "text/csv", "Betrag;M\xf6belhaus", "Möbelhaus", 1},
		{"marked.txt", "text/plain", "\ufeffcafé \xff marked", "café marked", 1},
		{"oversize.txt", "text/plain", "expanded " + strings.Repeat("\x80", int(MaxExtractTextBytes/3)+1), "expanded", 0},
		{"little.txt", "text/plain", "\xff\xfez\x00e\x00b\x00r\x00a\x00c\x00o\x00r\x00n\x00", "zebracorn", 1},
		{"big.txt", "text/plain", "\xfe\xff\x00o\x00t\x00t\x00e\x00r", "otter", 1},
		{"unmarked.txt", "text/plain", "fox\x00", "fox", 0},
	} {
		hash, size, err := blobs.WriteContext(ctx, strings.NewReader(tc.content))
		require.NoError(t, err)
		_, err = s.CreateFile(ctx, s.RootID(), tc.name, hash, size, tc.mime)
		require.NoError(t, err)
		count, err := w.ScanOnce(ctx)
		require.NoError(t, err)
		require.Equal(t, 1, count)
		hits, _, err := s.SearchPage(ctx, tc.query, 10)
		require.NoError(t, err)
		assert.Len(t, hits, tc.want, tc.name)
	}
	pending, err := s.PendingTextExtractions(ctx, 10)
	require.NoError(t, err)
	assert.Empty(t, pending)
}

func TestWorkerWakesOnTextAdd(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		s, err := store.Open(t.Context(), filepath.Join(dir, "docbank.db"))
		require.NoError(t, err)
		defer func() { require.NoError(t, s.Close()) }()
		blobs, err := blob.New(store.NewPackCatalog(s), filepath.Join(dir, "blobs"))
		require.NoError(t, err)
		defer func() { require.NoError(t, blobs.Close()) }()

		worker, err := NewTextExtractWorker(s, blobs, nil)
		require.NoError(t, err)
		supervisor := jobs.New(t.Context(), nil)
		require.NoError(t, supervisor.StartWorker("text", worker.Run))
		defer func() { require.NoError(t, supervisor.Shutdown(t.Context())) }()
		synctest.Wait()

		add := func(name, content string) {
			t.Helper()
			hash, size, writeErr := blobs.WriteContext(t.Context(), strings.NewReader(content))
			require.NoError(t, writeErr)
			_, createErr := s.CreateFile(t.Context(), s.RootID(), name, hash, size, "text/markdown")
			require.NoError(t, createErr)
		}
		found := func(word string) int {
			t.Helper()
			hits, _, searchErr := s.SearchPage(t.Context(), word, 10)
			require.NoError(t, searchErr)
			return len(hits)
		}

		add("first.md", "first aurora note")
		synctest.Wait()
		require.Equal(t, 1, found("aurora"))

		add("second.md", "second solstice note")
		synctest.Wait()
		require.Zero(t, found("solstice"))

		time.Sleep(worker.interval)
		synctest.Wait()
		require.Equal(t, 1, found("solstice"))

		add("third.md", "third equinox note")
		synctest.Wait()
		require.Equal(t, 1, found("equinox"))
	})
}
