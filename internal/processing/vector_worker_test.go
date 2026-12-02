package processing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/vectorindex"
)

func TestIndexWorkerRebuildPublishesValidatedSearchableGeneration(t *testing.T) {
	t.Parallel()
	catalog, space := newIndexCatalogFixture(t)
	worker := newIndexWorkerForTest(t, catalog)

	record, err := worker.Rebuild(t.Context(), space)
	require.NoError(t, err)
	assert.Equal(t, space, record.VectorSpaceID)
	assert.Equal(t, catalog.source.ManifestChecksum, record.SourceManifestChecksum)
	assert.Equal(t, record.ID, catalog.active.ID)
	assert.Equal(t, 1, catalog.stageCalls)
	assert.Equal(t, 1, catalog.publishCalls)

	lease, err := worker.Acquire(t.Context(), space, "test-reader")
	require.NoError(t, err)
	neighbors, err := lease.Search([]float32{1, 0}, 1)
	require.NoError(t, err)
	require.Len(t, neighbors, 1)
	assert.Equal(t, catalog.source.Members[0].VectorSetID, neighbors[0].SetID)
	require.NoError(t, lease.Release(t.Context()))
}

func TestIndexWorkerCorruptCandidateAndDriftLeavePriorGenerationActive(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name    string
		arrange func(*fakeIndexCatalog)
		want    error
	}{
		{"corrupt candidate", func(c *fakeIndexCatalog) { c.corruptLoadedCandidate = true }, ErrVectorIndexCandidateInvalid},
		{"membership drift", func(c *fakeIndexCatalog) { c.publishErr = store.ErrVectorIndexSourceStale }, store.ErrVectorIndexSourceStale},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			catalog, space := newIndexCatalogFixture(t)
			prior := store.VectorIndexGenerationRecord{ID: indexWorkerHash("prior"),
				VectorSpaceID: space, SourceManifestChecksum: indexWorkerHash("prior-source"),
				IndexManifestChecksum: indexWorkerHash("prior-index"), Bytes: []byte("prior"),
				RowCount: 1, BuiltAt: indexWorkerTime(indexWorkerNow)}
			catalog.active = prior
			testCase.arrange(catalog)
			_, err := newIndexWorkerForTest(t, catalog).Rebuild(t.Context(), space)
			require.ErrorIs(t, err, testCase.want)
			assert.Equal(t, prior, catalog.active)
		})
	}
}

func TestIndexWorkerConcurrentRebuildSharesOneBuild(t *testing.T) {
	t.Parallel()
	catalog, space := newIndexCatalogFixture(t)
	catalog.readStarted = make(chan struct{})
	catalog.allowRead = make(chan struct{})
	worker := newIndexWorkerForTest(t, catalog)

	results := make(chan error, 2)
	go func() { _, err := worker.Rebuild(t.Context(), space); results <- err }()
	<-catalog.readStarted
	go func() { _, err := worker.Rebuild(t.Context(), space); results <- err }()
	close(catalog.allowRead)
	require.NoError(t, <-results)
	require.NoError(t, <-results)
	assert.Equal(t, 1, catalog.readCalls)
	assert.Equal(t, 1, catalog.stageCalls)
	assert.Equal(t, 1, catalog.publishCalls)
}

func TestIndexWorkerRestoreRebuildsIncludedAndReportsOmittedWithoutProvider(t *testing.T) {
	t.Parallel()
	included, includedSpace := newIndexCatalogFixture(t)
	missingPayload := included.source.Members[0]
	missingPayload.PayloadBlobHash = indexWorkerHash("missing-payload")
	omittedSpace := indexWorkerHash("omitted-space")
	included.sources = map[string]store.VectorIndexSource{
		includedSpace: included.source,
		omittedSpace: {
			VectorSpaceID: omittedSpace, Dimensions: 2, Metric: document.VectorMetricDotProduct, Normalization: document.VectorNormalizationNone, ManifestChecksum: indexWorkerHash("omitted-source"),
			Members: []store.VectorIndexMember{missingPayload},
		},
	}
	included.spaces = []string{omittedSpace, includedSpace}
	included.unavailable[missingPayload.PayloadBlobHash] = true

	report, err := newIndexWorkerForTest(t, included).Restore(t.Context())
	require.NoError(t, err)
	require.Len(t, report.Rebuilt, 1)
	assert.Equal(t, includedSpace, report.Rebuilt[0].VectorSpaceID)
	require.Equal(t, []UnavailableVectorCoverage{{
		VectorSpaceID: omittedSpace, SourceManifestChecksum: indexWorkerHash("omitted-source"),
		Missing: []UnavailableVectorSet{{EmbeddingSetID: missingPayload.EmbeddingSetID,
			VectorSetID: missingPayload.VectorSetID, PayloadBlobHash: missingPayload.PayloadBlobHash}},
		ExternalReembeddingRequired: true,
	}}, report.Unavailable)
	assert.Equal(t, report.Unavailable, included.recordedUnavailable)
	assert.Equal(t, 0, included.providerCalls, "the catalog exposes no provider operation to restore")
}

func TestIndexWorkerRestoreReportsOmittedOversizedSpace(t *testing.T) {
	t.Parallel()
	catalog, healthy := newIndexCatalogFixture(t)
	missing := catalog.source.Members[0]
	missing.PayloadBlobHash = indexWorkerHash("omitted-payload")
	missing.RowCount = 3
	missing.PayloadSize += 100
	space := indexWorkerHash("omitted-oversized-space")
	large := catalog.source
	large.VectorSpaceID = space
	large.Members = []store.VectorIndexMember{missing}
	catalog.sources[space] = large
	catalog.spaces = []string{space, healthy}
	catalog.unavailable[missing.PayloadBlobHash] = true
	worker := newIndexWorkerForTest(t, catalog)
	worker.buildBounds = vectorindex.Options{MaxRows: 2}
	report, err := worker.Restore(t.Context())
	require.NoError(t, err)
	require.Len(t, report.Rebuilt, 1)
	require.Equal(t, healthy, report.Rebuilt[0].VectorSpaceID)
	require.Len(t, report.Unavailable, 1)
	require.Equal(t, []UnavailableVectorSet{{EmbeddingSetID: missing.EmbeddingSetID, VectorSetID: missing.VectorSetID, PayloadBlobHash: missing.PayloadBlobHash}}, report.Unavailable[0].Missing)
	require.Equal(t, report.Unavailable, catalog.recordedUnavailable)
	delete(catalog.unavailable, missing.PayloadBlobHash)
	report, err = worker.Restore(t.Context())
	require.NoError(t, err)
	require.Empty(t, report.Unavailable)
	require.Len(t, report.Rebuilt, 1)
	require.Empty(t, catalog.recordedUnavailable)
}

func TestIndexWorkerRestoreContinuesPastOversizedSpaceWithPayload(t *testing.T) {
	t.Parallel()
	catalog, healthy := newIndexCatalogFixture(t)
	space := strings.Repeat("0", 64)
	set, err := document.NewVectorSetV1(document.VectorSetV1Input{
		VectorSpaceFingerprint: space, Metric: document.VectorMetricDotProduct,
		Normalization: document.VectorNormalizationNone, Dimension: 2,
		InputKeys: []string{"a", "b", "c"}, InputChecksums: []string{indexWorkerHash("a"), indexWorkerHash("b"), indexWorkerHash("c")},
		Values: [][]float64{{1, 0}, {0, 1}, {1, 1}},
	})
	require.NoError(t, err)
	payload, setID, err := document.EncodeVectorSetV1(set)
	require.NoError(t, err)
	payloadHash := indexWorkerHashBytes(payload)
	catalog.payloads[payloadHash] = payload
	large := catalog.source
	large.VectorSpaceID = space
	large.Members = append([]store.VectorIndexMember(nil), large.Members...)
	large.Members[0].RowCount = 3
	large.Members[0].PayloadSize = int64(len(payload))
	large.Members[0].PayloadBlobHash = payloadHash
	large.Members[0].VectorSetID = setID
	catalog.sources[space] = large
	catalog.spaces = []string{space, healthy}
	worker := newIndexWorkerForTest(t, catalog)
	worker.buildBounds = vectorindex.Options{MaxRows: 2}
	report, err := worker.Restore(t.Context())
	require.NoError(t, err)
	require.Len(t, report.Rebuilt, 1)
	require.Equal(t, healthy, report.Rebuilt[0].VectorSpaceID)
	require.Empty(t, report.Unavailable)
}

func TestIndexWorkerRestoreSkipsSpacesWithoutEligibleMembership(t *testing.T) {
	t.Parallel()
	catalog, includedSpace := newIndexCatalogFixture(t)
	staleSpace := indexWorkerHash("stale-space")
	catalog.spaces = []string{staleSpace, includedSpace}

	report, err := newIndexWorkerForTest(t, catalog).Restore(t.Context())
	require.NoError(t, err)
	require.Len(t, report.Rebuilt, 1)
	assert.Equal(t, includedSpace, report.Rebuilt[0].VectorSpaceID)
	assert.Empty(t, report.Unavailable)
}

var indexWorkerNow = time.Date(2026, 8, 26, 14, 0, 0, 0, time.UTC)

type fakeIndexCatalog struct {
	activeLoads                                        int
	listErr                                            error
	listFailures                                       int
	listTimes                                          []time.Time
	abandonErr                                         error
	reclaimErr                                         error
	mu                                                 sync.Mutex
	source                                             store.VectorIndexSource
	sources                                            map[string]store.VectorIndexSource
	spaces                                             []string
	payloads                                           map[string][]byte
	unavailable                                        map[string]bool
	staged                                             map[string]store.VectorIndexGenerationRecord
	active                                             store.VectorIndexGenerationRecord
	claim                                              store.VectorIndexBuildClaim
	lease                                              store.VectorIndexReaderLease
	publishErr                                         error
	corruptLoadedCandidate                             bool
	readStarted, allowRead                             chan struct{}
	readCalls, stageCalls, publishCalls, providerCalls int
	recordedUnavailable                                []UnavailableVectorCoverage
	skippedCoverage                                    []string
}

func newIndexCatalogFixture(t *testing.T) (*fakeIndexCatalog, string) {
	t.Helper()
	space := indexWorkerHash("space")
	set, err := document.NewVectorSetV1(document.VectorSetV1Input{
		VectorSpaceFingerprint: space, Metric: document.VectorMetricDotProduct,
		Normalization: document.VectorNormalizationNone, Dimension: 2,
		InputKeys:      []string{"row-a", "row-b"},
		InputChecksums: []string{indexWorkerHash("row-a"), indexWorkerHash("row-b")},
		Values:         [][]float64{{1, 0}, {0, 1}},
	})
	require.NoError(t, err)
	payload, setID, err := document.EncodeVectorSetV1(set)
	require.NoError(t, err)
	payloadHash := indexWorkerHashBytes(payload)
	source := store.VectorIndexSource{VectorSpaceID: space, Dimensions: 2, Metric: document.VectorMetricDotProduct, Normalization: document.VectorNormalizationNone,
		ManifestChecksum: indexWorkerHash("source-manifest"), Members: []store.VectorIndexMember{{
			EmbeddingSetID: indexWorkerHash("embedding-set"), VectorSetID: setID,
			PayloadBlobHash: payloadHash, PayloadSize: int64(len(payload)), RowCount: 2, Dimensions: 2,
		}}}
	return &fakeIndexCatalog{source: source, sources: map[string]store.VectorIndexSource{space: source},
		spaces: []string{space}, payloads: map[string][]byte{payloadHash: payload},
		unavailable: make(map[string]bool), staged: make(map[string]store.VectorIndexGenerationRecord)}, space
}

func newIndexWorkerForTest(t *testing.T, catalog *fakeIndexCatalog) *IndexWorker {
	t.Helper()
	worker, err := NewIndexWorker(IndexWorkerConfig{Mutate: func(_ context.Context, fn func() error) error { return fn() }, Catalog: catalog, ReadVectorSet: catalog.ReadVectorIndexVectorSet, Owner: "test-index-worker",
		Clock: func() time.Time { return indexWorkerNow }, BuildLease: time.Minute,
		ReaderLease: time.Minute, IdleDelay: time.Millisecond})
	require.NoError(t, err)
	return worker
}

func (c *fakeIndexCatalog) CaptureVectorIndexSource(_ context.Context, space string) (store.VectorIndexSource, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	source, ok := c.sources[space]
	if !ok {
		return store.VectorIndexSource{}, store.ErrNotFound
	}
	return source, nil
}
func (c *fakeIndexCatalog) ListVectorIndexSpaces(context.Context) ([]string, error) {
	c.listTimes = append(c.listTimes, time.Now())
	if c.listFailures != 0 {
		c.listFailures--
		return nil, c.listErr
	}
	return append([]string(nil), c.spaces...), nil
}
func (c *fakeIndexCatalog) ReadVectorIndexVectorSet(_ context.Context, member store.VectorIndexMember) ([]byte, error) {
	c.mu.Lock()
	c.readCalls++
	started, allow := c.readStarted, c.allowRead
	unavailable := c.unavailable[member.PayloadBlobHash]
	payload := bytes.Clone(c.payloads[member.PayloadBlobHash])
	c.mu.Unlock()
	if started != nil {
		select {
		case <-started:
		default:
			close(started)
		}
		<-allow
	}
	if unavailable {
		return nil, store.ErrVectorSetUnavailable
	}
	return payload, nil
}
func (c *fakeIndexCatalog) ClaimVectorIndexBuild(_ context.Context, space, source, owner string, at time.Time, lease time.Duration) (store.VectorIndexBuildClaim, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.claim = store.VectorIndexBuildClaim{VectorSpaceID: space, SourceManifestChecksum: source, Owner: owner, FencingToken: 1, ExpiresAt: at.Add(lease)}
	return c.claim, true, nil
}
func (c *fakeIndexCatalog) StageVectorIndexGeneration(_ context.Context, _ store.VectorIndexBuildClaim, record store.VectorIndexGenerationRecord, _ time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stageCalls++
	c.staged[record.ID] = record
	return nil
}
func (c *fakeIndexCatalog) LoadVectorIndexGeneration(_ context.Context, id string) (store.VectorIndexGenerationRecord, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	record := c.staged[id]
	record.Bytes = bytes.Clone(record.Bytes)
	if c.corruptLoadedCandidate {
		record.Bytes[len(record.Bytes)/2] ^= 1
	}
	return record, nil
}
func (c *fakeIndexCatalog) PublishVectorIndexGeneration(_ context.Context, _ store.VectorIndexBuildClaim, id string, _ time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.publishCalls++
	if c.publishErr != nil {
		return c.publishErr
	}
	c.active = c.staged[id]
	return nil
}
func (c *fakeIndexCatalog) ActiveVectorIndexGeneration(context.Context, string) (store.VectorIndexGenerationRecord, error) {
	c.mu.Lock()
	c.activeLoads++
	defer c.mu.Unlock()
	if c.active.ID == "" {
		return store.VectorIndexGenerationRecord{}, store.ErrNotFound
	}
	return c.active, nil
}
func (c *fakeIndexCatalog) AcquireVectorIndexGeneration(_ context.Context, _ string, _ string, at time.Time, duration time.Duration) (store.VectorIndexReaderLease, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active.ID == "" {
		return store.VectorIndexReaderLease{}, store.ErrNotFound
	}
	c.lease = store.VectorIndexReaderLease{ID: "lease", FencingToken: 1, ExpiresAt: at.Add(duration), Generation: c.active}
	return c.lease, nil
}
func (c *fakeIndexCatalog) ReleaseVectorIndexGeneration(context.Context, string, int64, time.Time) error {
	return nil
}
func (c *fakeIndexCatalog) ReclaimVectorIndexGenerations(context.Context, time.Time) (int, error) {
	return 0, c.reclaimErr
}
func (c *fakeIndexCatalog) ReplaceVectorIndexUnavailableCoverage(_ context.Context, coverage []UnavailableVectorCoverage, skipped ...string) error {
	c.recordedUnavailable = append([]UnavailableVectorCoverage(nil), coverage...)
	c.skippedCoverage = append([]string(nil), skipped...)
	return nil
}

func indexWorkerHash(value string) string { return indexWorkerHashBytes([]byte(value)) }
func indexWorkerHashBytes(value []byte) string {
	sum := sha256.Sum256(value)
	return hex.EncodeToString(sum[:])
}
func indexWorkerTime(value time.Time) string {
	return value.UTC().Format("2006-01-02T15:04:05.000000000Z")
}

func TestIndexWorkerSharedVectorsKeepDistinctMembershipGenerations(t *testing.T) {
	t.Parallel()
	catalog, space := newIndexCatalogFixture(t)
	worker := newIndexWorkerForTest(t, catalog)
	first, err := worker.Rebuild(t.Context(), space)
	require.NoError(t, err)
	source := catalog.source
	secondProfile := source.Members[0]
	secondProfile.EmbeddingSetID = indexWorkerHash("second-profile-set")
	source.Members = append(source.Members, secondProfile)
	source.ManifestChecksum = indexWorkerHash("second-profile-membership")
	catalog.sources[space] = source
	catalog.source = source
	second, err := worker.Rebuild(t.Context(), space)
	require.NoError(t, err)
	require.Equal(t, first.Bytes, second.Bytes, "shared vectors are indexed once")
	require.NotEqual(t, first.ID, second.ID, "distinct logical membership must not collide in the catalog")
	require.Equal(t, source.ManifestChecksum, second.SourceManifestChecksum)
}

func (c *fakeIndexCatalog) AbandonVectorIndexBuild(context.Context, store.VectorIndexBuildClaim, time.Time) error {
	return c.abandonErr
}

func TestIndexWorkerRunReturnsDiscoveryFailure(t *testing.T) {
	t.Parallel()
	metadata, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "index.db"))
	require.NoError(t, err)
	require.NoError(t, metadata.Close())
	catalog, _ := newIndexCatalogFixture(t)
	worker := newIndexWorkerForTest(t, catalog)
	worker.catalog = metadata
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err = worker.Run(ctx)
	require.Error(t, err, "a broken catalog must not leave the supervised worker appearing healthy")
	require.NotErrorIs(t, err, context.DeadlineExceeded)
}

func TestIndexWorkerRebuildReturnsReclaimFailure(t *testing.T) {
	t.Parallel()
	catalog, space := newIndexCatalogFixture(t)
	catalog.reclaimErr = errors.New("synthetic cleanup failure")
	_, err := newIndexWorkerForTest(t, catalog).Rebuild(t.Context(), space)
	require.ErrorIs(t, err, catalog.reclaimErr)
}

func (c *fakeIndexCatalog) RetireEmptyVectorIndexHead(context.Context, string, time.Time) error {
	return nil
}

func TestIndexWorkerRunRetriesTransientErrorsWithCappedBackoff(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		catalog, space := newIndexCatalogFixture(t)
		catalog.spaces = nil
		catalog.listFailures = 16
		catalog.listErr = errors.New("synthetic transient discovery failure")
		worker := newIndexWorkerForTest(t, catalog)
		worker.retryable = func(err error) bool { return errors.Is(err, catalog.listErr) }
		ctx := t.Context()
		supervisor := jobs.New(ctx, nil)
		defer func() { require.NoError(t, supervisor.Shutdown(context.WithoutCancel(ctx))) }()
		started := time.Now()
		require.NoError(t, supervisor.StartWorker("process:vector-indexes", worker.Run))
		synctest.Wait()
		snapshot := supervisor.Snapshot()[0]
		assert.Equal(t, jobs.StatusRunning, snapshot.Status)
		assert.Contains(t, snapshot.Error, catalog.listErr.Error())
		assert.Equal(t, "Last attempt failed; retrying automatically.", snapshot.ErrorSummary)
		catalog.spaces = []string{space}
		time.Sleep(32767*time.Millisecond + 30*time.Second)
		synctest.Wait()
		require.GreaterOrEqual(t, len(catalog.listTimes), 17)
		for i := range 16 {
			require.Equal(t, time.Duration((1<<i)-1)*time.Millisecond, catalog.listTimes[i].Sub(started))
		}
		require.Equal(t, 30*time.Second, catalog.listTimes[16].Sub(catalog.listTimes[15]))
		snapshot = supervisor.Snapshot()[0]
		assert.Equal(t, jobs.StatusRunning, snapshot.Status)
		assert.Empty(t, snapshot.Error)
		assert.Empty(t, snapshot.ErrorSummary)
		assert.Equal(t, space, catalog.active.VectorSpaceID)
	})
}

func TestIndexWorkerScanDoesNotReloadUnchangedGeneration(t *testing.T) {
	t.Parallel()
	catalog, space := newIndexCatalogFixture(t)
	worker := newIndexWorkerForTest(t, catalog)
	_, err := worker.Rebuild(t.Context(), space)
	require.NoError(t, err)
	catalog.activeLoads = 0
	require.NoError(t, worker.scan(t.Context()))
	require.NoError(t, worker.scan(t.Context()))
	require.Zero(t, catalog.activeLoads, "idle scans must not load and decode the active generation")
	require.Equal(t, 1, catalog.publishCalls)
}

func TestIndexWorkerScanRecoversWhenMissingPayloadReturns(t *testing.T) {
	t.Parallel()
	catalog, _ := newIndexCatalogFixture(t)
	member := catalog.source.Members[0]
	catalog.unavailable[member.PayloadBlobHash] = true
	worker := newIndexWorkerForTest(t, catalog)
	require.NoError(t, worker.scan(t.Context()), "missing coverage must leave the worker running")
	require.Len(t, catalog.recordedUnavailable, 1)
	require.Empty(t, catalog.active.ID)
	delete(catalog.unavailable, member.PayloadBlobHash)
	require.NoError(t, worker.scan(t.Context()))
	require.NotEmpty(t, catalog.active.ID)
	require.Empty(t, catalog.recordedUnavailable, "recovered coverage must clear the unavailable report")
}

func (c *fakeIndexCatalog) ActiveVectorIndexHead(_ context.Context, space string) (store.VectorIndexHead, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active.ID == "" || c.active.VectorSpaceID != space {
		return store.VectorIndexHead{}, store.ErrNotFound
	}
	return store.VectorIndexHead{GenerationID: c.active.ID, SourceManifestChecksum: c.active.SourceManifestChecksum}, nil
}

func TestIndexWorkerRestoresAndSearchesLargeDimensionVectors(t *testing.T) {
	t.Parallel()
	catalog, space := newIndexCatalogFixture(t)
	// Exercise the canonical format's largest supported dimension. The catalog
	// accepts this vector, so rebuilding its disposable projection must also work.
	const dimension = 1_000_000
	values := make([]float64, dimension)
	values[dimension-1] = 1
	set, err := document.NewVectorSetV1(document.VectorSetV1Input{
		VectorSpaceFingerprint: space, Metric: document.VectorMetricDotProduct,
		Normalization: document.VectorNormalizationNone, Dimension: dimension,
		InputKeys: []string{"large-dimension-row"}, InputChecksums: []string{indexWorkerHash("large-dimension-input")},
		Values: [][]float64{values},
	})
	require.NoError(t, err)
	payload, setID, err := document.EncodeVectorSetV1(set)
	require.NoError(t, err)
	payloadHash := indexWorkerHashBytes(payload)
	catalog.payloads = map[string][]byte{payloadHash: payload}
	catalog.source.Dimensions = dimension
	catalog.source.Members = []store.VectorIndexMember{{
		EmbeddingSetID: indexWorkerHash("large-dimension-embedding"), VectorSetID: setID,
		PayloadBlobHash: payloadHash, PayloadSize: int64(len(payload)), RowCount: 1, Dimensions: dimension,
	}}
	catalog.sources[space] = catalog.source
	worker := newIndexWorkerForTest(t, catalog)
	report, err := worker.Restore(t.Context())
	require.NoError(t, err)
	require.Len(t, report.Rebuilt, 1)
	require.Empty(t, report.Unavailable)
	lease, err := worker.Acquire(t.Context(), space, "reader")
	require.NoError(t, err)
	query := make([]float32, dimension)
	query[dimension-1] = 1
	neighbors, err := lease.Search(query, 1)
	require.NoError(t, err)
	require.Len(t, neighbors, 1)
	require.Equal(t, setID, neighbors[0].SetID)
	require.InDelta(t, float64(1), neighbors[0].Score, 1e-12)
	require.NoError(t, lease.Release(t.Context()))
}

type retryAbandonIndexCatalog struct {
	*fakeIndexCatalog

	reserved  bool
	abandoned int
}

func (c *retryAbandonIndexCatalog) ClaimVectorIndexBuild(ctx context.Context, space, source, owner string, at time.Time, lease time.Duration) (store.VectorIndexBuildClaim, bool, error) {
	if c.reserved {
		return store.VectorIndexBuildClaim{}, false, nil
	}
	claim, claimed, err := c.fakeIndexCatalog.ClaimVectorIndexBuild(ctx, space, source, owner, at, lease)
	c.reserved = claimed
	return claim, claimed, err
}

func (c *retryAbandonIndexCatalog) AbandonVectorIndexBuild(_ context.Context, claim store.VectorIndexBuildClaim, _ time.Time) error {
	if c.abandonErr != nil {
		return c.abandonErr
	}
	if claim == c.claim {
		c.reserved = false
	}
	c.abandoned++
	return nil
}

func TestIndexWorkerRetriesFailedBuildCleanup(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fixture, space := newIndexCatalogFixture(t)
		outage := errors.New("synthetic index storage outage")
		fixture.publishErr, fixture.abandonErr = store.ErrVectorIndexSourceStale, outage
		catalog := &retryAbandonIndexCatalog{fakeIndexCatalog: fixture}
		worker := newIndexWorkerForTest(t, fixture)
		worker.catalog = catalog
		worker.retryable = func(err error) bool { return errors.Is(err, outage) }
		ctx := t.Context()
		supervisor := jobs.New(ctx, nil)
		defer func() { require.NoError(t, supervisor.Shutdown(context.WithoutCancel(ctx))) }()
		require.NoError(t, supervisor.StartWorker("process:vector-indexes", worker.Run))
		synctest.Wait()
		require.True(t, catalog.reserved)
		assert.Contains(t, supervisor.Snapshot()[0].Error, outage.Error())
		time.Sleep(time.Millisecond)
		synctest.Wait()
		assert.Contains(t, supervisor.Snapshot()[0].Error, outage.Error())
		fixture.publishErr, fixture.abandonErr = nil, nil
		time.Sleep(2 * time.Millisecond)
		synctest.Wait()
		assert.Equal(t, 1, catalog.abandoned)
		assert.Equal(t, space, catalog.active.VectorSpaceID)
		assert.Empty(t, supervisor.Snapshot()[0].Error)
	})
}

func TestIndexWorkerSkipsOversizedSourceBeforeReading(t *testing.T) {
	t.Parallel()
	catalog, space := newIndexCatalogFixture(t)
	worker := newIndexWorkerForTest(t, catalog)
	worker.buildBounds = vectorindex.Options{MaxRows: 1}
	err := worker.scan(t.Context())
	require.NoError(t, err)
	require.Zero(t, catalog.readCalls)
	require.Empty(t, catalog.claim.VectorSpaceID)
	require.Equal(t, []string{space}, catalog.skippedCoverage)
	worker.buildBounds = vectorindex.Options{}
	require.NoError(t, worker.scan(t.Context()))
	require.Equal(t, 1, catalog.readCalls)
	require.Equal(t, 1, catalog.publishCalls)
	require.Empty(t, catalog.skippedCoverage)
}

func TestIndexWorkerReportsAllOversizedSpacesAndKeepsWorking(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		catalog, healthy := newIndexCatalogFixture(t)
		worker := newIndexWorkerForTest(t, catalog)
		worker.buildBounds = vectorindex.Options{MaxRows: 2}
		var spaces []string
		for i := range 2 {
			space := indexWorkerHash(fmt.Sprintf("oversized-%d", i))
			source := catalog.source
			source.VectorSpaceID = space
			source.ManifestChecksum = indexWorkerHash(fmt.Sprintf("manifest-%d", i))
			source.Members = append([]store.VectorIndexMember(nil), source.Members...)
			source.Members[0].RowCount = 3
			source.Members[0].PayloadSize += 100
			catalog.sources[space] = source
			spaces = append(spaces, space)
		}
		catalog.spaces = append(catalog.spaces[:0], spaces...)
		catalog.spaces = append(catalog.spaces, healthy)
		supervisor := jobs.New(t.Context(), slog.New(slog.DiscardHandler))
		step := make(chan struct{})
		require.NoError(t, supervisor.StartWorker("process:vector-indexes", func(ctx context.Context) error {
			for range step {
				if err := worker.scan(ctx); err != nil {
					return err
				}
			}
			return nil
		}))
		defer func() {
			close(step)
			require.NoError(t, supervisor.Shutdown(t.Context()))
		}()
		step <- struct{}{}
		synctest.Wait()
		job := supervisor.Snapshot()[0]
		for _, space := range spaces {
			require.Contains(t, job.Error, space)
		}
		require.Equal(t, 1, catalog.readCalls)
		require.Equal(t, 1, catalog.publishCalls)
		require.Equal(t, healthy, catalog.active.VectorSpaceID)
		original := catalog.source.Members[0]
		payload := catalog.payloads[original.PayloadBlobHash]
		set, _, err := document.DecodeVectorSetV1(payload, document.VectorBounds{MaxRows: 2, MaxDimension: 2, MaxBytes: len(payload)})
		require.NoError(t, err)
		set.VectorSpaceFingerprint = spaces[0]
		payload, setID, err := document.EncodeVectorSetV1(set)
		require.NoError(t, err)
		recovered := catalog.sources[spaces[0]]
		recovered.Members[0].RowCount = original.RowCount
		recovered.Members[0].PayloadSize = int64(len(payload))
		recovered.Members[0].VectorSetID = setID
		recovered.Members[0].PayloadBlobHash = indexWorkerHashBytes(payload)
		catalog.payloads[recovered.Members[0].PayloadBlobHash] = payload
		catalog.sources[spaces[0]] = recovered
		step <- struct{}{}
		synctest.Wait()
		job = supervisor.Snapshot()[0]
		require.NotContains(t, job.Error, spaces[0])
		require.Contains(t, job.Error, spaces[1])
		require.Equal(t, 3, catalog.readCalls)
		require.Equal(t, 3, catalog.publishCalls)
		var recoveredPublished bool
		for _, generation := range catalog.staged {
			if generation.VectorSpaceID == spaces[0] {
				recoveredPublished = true
			}
		}
		require.True(t, recoveredPublished)
	})
}

type changingVectorSourceCatalog struct {
	VectorIndexCatalog

	captures int
	updated  store.VectorIndexSource
}

func (c *changingVectorSourceCatalog) CaptureVectorIndexSource(ctx context.Context, space string) (store.VectorIndexSource, error) {
	c.captures++
	if c.captures == 2 {
		return c.updated, nil
	}
	return c.VectorIndexCatalog.CaptureVectorIndexSource(ctx, space)
}

func TestIndexWorkerChecksSourceAgainBeforeClaim(t *testing.T) {
	t.Parallel()
	catalog, _ := newIndexCatalogFixture(t)
	worker := newIndexWorkerForTest(t, catalog)
	worker.buildBounds = vectorindex.Options{MaxRows: 2}
	updated := catalog.source
	updated.Members = append([]store.VectorIndexMember(nil), updated.Members...)
	updated.Members[0].RowCount = 3
	updated.Members[0].PayloadSize += 100
	updated.ManifestChecksum = indexWorkerHash("changed-source")
	changing := &changingVectorSourceCatalog{VectorIndexCatalog: catalog, updated: updated}
	worker.catalog = changing
	require.NoError(t, worker.scan(t.Context()))
	require.Equal(t, 2, changing.captures)
	require.Zero(t, catalog.readCalls)
	require.Empty(t, catalog.claim.VectorSpaceID)
	require.Zero(t, catalog.publishCalls)
}
