package processing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/jobs"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/kit/packstore"
)

func TestIndexWorkerRebuildPublishesSourceMembership(t *testing.T) {
	t.Parallel()
	catalog, space := newIndexCatalogFixture(t)
	worker := newIndexWorkerForTest(t, catalog)

	record := mustRebuild(t, worker, space)
	assert.Equal(t, space, record.VectorSpaceID)
	assert.Equal(t, catalog.source.ManifestChecksum, record.SourceManifestChecksum)
	assert.Equal(t, record, catalog.active[space])
	assert.Equal(t, 2, record.RowCount)
	assert.Equal(t, []string{catalog.source.Members[0].VectorSetID}, catalog.saved)
	assert.Equal(t, 1, catalog.publishCalls)
}

func TestIndexWorkerFailedUpdateLeavesPriorGenerationActive(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name    string
		arrange func(*fakeIndexCatalog)
		want    error
	}{
		{"non-canonical payload", func(c *fakeIndexCatalog) {
			c.payloads[c.source.Members[0].PayloadBlobHash] = []byte("not a vector set")
		}, ErrVectorIndexCandidateInvalid},
		{"membership drift", func(c *fakeIndexCatalog) { c.publishErr = processingstore.ErrVectorIndexSourceStale }, processingstore.ErrVectorIndexSourceStale},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			catalog, space := newIndexCatalogFixture(t)
			prior := processingstore.VectorIndexGenerationRecord{ID: indexWorkerHash("prior"), VectorSpaceID: space,
				SourceManifestChecksum: indexWorkerHash("prior-source"), RowCount: 1, CreatedAt: indexWorkerTime(indexWorkerNow)}
			catalog.active[space] = prior
			catalog.generations[prior.ID] = map[string]bool{}
			testCase.arrange(catalog)
			_, err := newIndexWorkerForTest(t, catalog).Rebuild(t.Context(), space)
			require.ErrorIs(t, err, testCase.want)
			assert.Equal(t, prior, catalog.active[space])
			assert.Equal(t, []bool{false}, catalog.prepared, "a source failure must not start a replacement generation")
		})
	}
}

func TestLostVectorBuildRaceWithFailedAbandon(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		cause error
		retry bool
	}{
		{processingstore.ErrVectorIndexBuildInProgress, true},
		{processingstore.ErrVectorIndexBuildFenced, true},
		{processingstore.ErrVectorIndexSourceStale, true},
		{ErrVectorIndexCandidateInvalid, false},
	} {
		t.Run(tc.cause.Error(), func(t *testing.T) {
			catalog, space := newIndexCatalogFixture(t)
			catalog.publishErr = fmt.Errorf("publishing: %w", tc.cause)
			catalog.abandonErr = errors.New("synthetic cleanup failure")
			_, err := newIndexWorkerForTest(t, catalog).Rebuild(t.Context(), space)
			require.ErrorIs(t, err, catalog.abandonErr)
			require.NotErrorIs(t, err, tc.cause)
			require.Equal(t, tc.retry, lostBuildRace(fmt.Errorf("rebuilding: %w", err)))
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
	assert.Equal(t, 1, catalog.publishCalls)
}

func TestIndexWorkerRestoreRebuildsIncludedAndReportsOmittedWithoutProvider(t *testing.T) {
	t.Parallel()
	included, includedSpace := newIndexCatalogFixture(t)
	missingPayload := included.source.Members[0]
	missingPayload.PayloadBlobHash = indexWorkerHash("missing-payload")
	omittedSpace := indexWorkerHash("omitted-space")
	included.sources = map[string]processingstore.VectorIndexSource{
		includedSpace: included.source,
		omittedSpace: {
			VectorSpaceID: omittedSpace, ManifestChecksum: indexWorkerHash("omitted-source"),
			Members: []processingstore.VectorIndexMember{missingPayload},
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
	_, published := included.active[omittedSpace]
	assert.False(t, published, "a space with a missing payload must not publish a partial generation")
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

func TestIndexWorkerUpdatesPublishedGenerationInPlace(t *testing.T) {
	t.Parallel()
	catalog, space := newIndexCatalogFixture(t)
	worker := newIndexWorkerForTest(t, catalog)
	first := mustRebuild(t, worker, space)
	firstSet := catalog.source.Members[0].VectorSetID

	// A new document brings a new vector set, and a second profile reuses the
	// first set under another embedding set.
	added := catalog.addMember(t, space, "added", [][]float64{{1, 1}})
	shared := catalog.source.Members[0]
	shared.EmbeddingSetID = indexWorkerHash("second-profile-set")
	catalog.setMembers(space, "with-added", append(slices.Clone(catalog.source.Members), added, shared))
	reads := catalog.readCalls

	second := mustRebuild(t, worker, space)
	assert.Equal(t, first.ID, second.ID, "new members update the published generation in place")
	assert.Equal(t, catalog.source.ManifestChecksum, second.SourceManifestChecksum)
	assert.Equal(t, 3, second.RowCount)
	assert.Equal(t, 1, catalog.readCalls-reads, "only the new vector set is read")
	assert.Equal(t, []string{firstSet, added.VectorSetID}, catalog.saved)

	catalog.setMembers(space, "without-added", []processingstore.VectorIndexMember{catalog.source.Members[0], shared})
	reads = catalog.readCalls
	third := mustRebuild(t, worker, space)
	assert.Equal(t, first.ID, third.ID)
	assert.Equal(t, []string{added.VectorSetID}, catalog.removed)
	assert.Equal(t, reads, catalog.readCalls, "removing a member reads no payload")
	assert.Equal(t, 2, third.RowCount)
	assert.Equal(t, []bool{false, false, false}, catalog.prepared)
}

func TestIndexWorkerRebuildsUnusableGenerationOnce(t *testing.T) {
	t.Parallel()
	unusable := errors.New("synthetic vector table is missing")
	for _, testCase := range []struct {
		name    string
		saveErr error
		missing bool
		rebuild bool
		want    error
	}{
		{name: "unusable generation", saveErr: unusable, rebuild: true},
		{name: "fenced claim", saveErr: processingstore.ErrVectorIndexBuildFenced, want: processingstore.ErrVectorIndexBuildFenced},
		{name: "stale source", saveErr: processingstore.ErrVectorIndexSourceStale, want: processingstore.ErrVectorIndexSourceStale},
		{name: "missing payload", missing: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			catalog, space := newIndexCatalogFixture(t)
			worker := newIndexWorkerForTest(t, catalog)
			retryEverything(worker)
			first := mustRebuild(t, worker, space)
			added := catalog.addMember(t, space, "added", [][]float64{{1, 1}})
			catalog.setMembers(space, "with-added", append(slices.Clone(catalog.source.Members), added))
			catalog.failGeneration, catalog.saveErr = first.ID, testCase.saveErr
			if testCase.missing {
				catalog.unavailable[added.PayloadBlobHash] = true
			}

			record, err := worker.Rebuild(t.Context(), space)
			if !testCase.rebuild {
				if testCase.missing {
					_, ok := errors.AsType[*unavailableVectorSourceError](err)
					require.True(t, ok, "missing payload reports unavailable coverage: %v", err)
				} else {
					require.ErrorIs(t, err, testCase.want)
				}
				assert.Equal(t, []bool{false, false}, catalog.prepared, "no replacement generation")
				assert.Equal(t, first, catalog.active[space])
				return
			}
			require.NoError(t, err)
			assert.Equal(t, []bool{false, false, true}, catalog.prepared)
			assert.NotEqual(t, first.ID, record.ID, "the replacement is a new generation")
			assert.Equal(t, record, catalog.active[space])
			assert.Equal(t, map[string]bool{catalog.source.Members[0].VectorSetID: true, added.VectorSetID: true},
				catalog.generations[record.ID], "the replacement holds every member")
		})
	}
}

func TestIndexWorkerRenewsBuildClaimDuringLongUpdate(t *testing.T) {
	t.Parallel()
	catalog, space := newIndexCatalogFixture(t)
	// Three sets of one full save batch each.
	var members []processingstore.VectorIndexMember
	for set := range 3 {
		rows := make([][]float64, vectorIndexSaveBatchRows)
		for row := range rows {
			rows[row] = []float64{float64(set*vectorIndexSaveBatchRows + row + 1)}
		}
		members = append(members, catalog.addMemberDimension(t, space, fmt.Sprintf("batch-%d", set), 1, rows))
	}
	catalog.setMembers(space, "long", members)
	// Each clock reading advances five seconds, so a 30-second claim expires
	// before the last batch unless the worker renews it.
	at := indexWorkerNow
	worker := newIndexWorkerForTest(t, catalog)
	worker.buildLease = 30 * time.Second
	worker.clock = func() time.Time { at = at.Add(5 * time.Second); return at }

	record := mustRebuild(t, worker, space)
	assert.Equal(t, 3*vectorIndexSaveBatchRows, record.RowCount)
	assert.GreaterOrEqual(t, len(catalog.renewals), 2)
	assert.Len(t, catalog.saveBatches, 3, "each full batch is saved on its own")
}

func TestIndexWorkerScanSkipsBrokenSpace(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name, reported string
		arrange        func(*fakeIndexCatalog, processingstore.VectorIndexMember)
	}{
		{"non-canonical payload", "candidate is invalid", func(c *fakeIndexCatalog, broken processingstore.VectorIndexMember) {
			c.payloads[broken.PayloadBlobHash] = []byte("not a vector set")
		}},
		{"cleanup failure", "synthetic abandonment failure", func(c *fakeIndexCatalog, broken processingstore.VectorIndexMember) {
			c.publishErrs = map[string]error{broken.VectorSetID: processingstore.ErrVectorIndexSourceStale}
			c.abandonErr = errors.New("synthetic abandonment failure")
		}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				catalog, healthy, broken, brokenMember := newTwoSpaceCatalog(t)
				testCase.arrange(catalog, brokenMember)
				supervisor := jobs.New(t.Context(), nil)
				worker := newIndexWorkerForTest(t, catalog)
				retryEverything(worker)
				require.NoError(t, supervisor.StartWorker("vector-index", worker.Run))
				synctest.Wait()

				snapshot := supervisor.Snapshot()
				require.Len(t, snapshot, 1)
				assert.Equal(t, jobs.StatusRunning, snapshot[0].Status, "one broken space must not stop the worker")
				assert.Contains(t, snapshot[0].Error, broken)
				assert.Contains(t, snapshot[0].Error, testCase.reported)
				assert.Contains(t, catalog.active, healthy, "the other space still publishes")
				assert.NotContains(t, catalog.active, broken)
				require.NoError(t, supervisor.Shutdown(t.Context()))
			})
		})
	}
	t.Run("transient error aborts the scan", func(t *testing.T) {
		catalog, healthy, broken, brokenMember := newTwoSpaceCatalog(t)
		transient := errors.New("synthetic busy database")
		catalog.readErrs = map[string]error{brokenMember.PayloadBlobHash: transient}
		worker := newIndexWorkerForTest(t, catalog)
		worker.transient = func(err error) bool { return errors.Is(err, transient) }
		err := worker.scan(t.Context())
		require.ErrorIs(t, err, transient)
		assert.Contains(t, err.Error(), broken)
		assert.NotContains(t, catalog.active, healthy, "the scan stops at the transient failure")
	})
}

func TestIndexWorkerWithoutBackendDoesNothing(t *testing.T) {
	t.Parallel()
	catalog, _ := newIndexCatalogFixture(t)
	catalog.noBackend = true
	worker := newIndexWorkerForTest(t, catalog)
	require.NoError(t, worker.scan(t.Context()))
	report, err := worker.Restore(t.Context())
	require.NoError(t, err)
	assert.Empty(t, report.Rebuilt)
	assert.Empty(t, report.Unavailable)
	assert.Empty(t, catalog.listTimes, "spaces are not listed")
	assert.Zero(t, catalog.readCalls)
	assert.Nil(t, catalog.recordedUnavailable)
}

var indexWorkerNow = time.Date(2026, 8, 26, 14, 0, 0, 0, time.UTC)

// fakeIndexCatalog records the worker's index calls. Each generation holds a
// set of vector set IDs, and publication checks that it holds exactly the
// claimed membership, as the store does.
type fakeIndexCatalog struct {
	activeLoads             int
	listErr                 error
	listFailures            int
	listTimes               []time.Time
	abandonErr              error
	reclaimErr              error
	mu                      sync.Mutex
	noBackend               bool
	source                  processingstore.VectorIndexSource
	sources                 map[string]processingstore.VectorIndexSource
	spaces                  []string
	payloads                map[string][]byte
	rows                    map[string]int
	unavailable             map[string]bool
	readErrs                map[string]error
	generations             map[string]map[string]bool
	generationCount         int
	active                  map[string]processingstore.VectorIndexGenerationRecord
	claim                   processingstore.VectorIndexBuildClaim
	publishErr              error
	publishErrs             map[string]error
	prepareErrBySpace       map[string]error
	failGeneration          string
	saveErr                 error
	prepared                []bool
	saved, removed          []string
	saveBatches             [][]string
	renewals                []time.Time
	readStarted, allowRead  chan struct{}
	readCalls, publishCalls int
	recordedUnavailable     []UnavailableVectorCoverage
	recordedUnsupported     map[string]string
	damaged                 map[string]bool
	intactChecks            int
}

func newIndexCatalogFixture(t *testing.T) (*fakeIndexCatalog, string) {
	t.Helper()
	space := indexWorkerHash("space")
	catalog := &fakeIndexCatalog{sources: map[string]processingstore.VectorIndexSource{}, spaces: []string{space},
		payloads: map[string][]byte{}, rows: map[string]int{}, unavailable: make(map[string]bool),
		generations: map[string]map[string]bool{}, active: map[string]processingstore.VectorIndexGenerationRecord{}}
	member := catalog.addMember(t, space, "embedding-set", [][]float64{{1, 0}, {0, 1}})
	catalog.setMembers(space, "source-manifest", []processingstore.VectorIndexMember{member})
	return catalog, space
}

// newTwoSpaceCatalog has a broken space listed before a healthy one.
func newTwoSpaceCatalog(t *testing.T) (*fakeIndexCatalog, string, string, processingstore.VectorIndexMember) {
	t.Helper()
	catalog, healthy := newIndexCatalogFixture(t)
	broken := indexWorkerHash("broken-space")
	member := catalog.addMember(t, broken, "broken-set", [][]float64{{0, 1}})
	catalog.setMembers(broken, "broken-source", []processingstore.VectorIndexMember{member})
	catalog.spaces = []string{broken, healthy}
	return catalog, healthy, broken, member
}

// addMember stores a canonical two-dimensional vector set in space and
// returns a member naming it.
func (c *fakeIndexCatalog) addMember(t *testing.T, space, label string, values [][]float64) processingstore.VectorIndexMember {
	t.Helper()
	return c.addMemberDimension(t, space, label, 2, values)
}

func (c *fakeIndexCatalog) addMemberDimension(t *testing.T, space, label string, dimension int, values [][]float64) processingstore.VectorIndexMember {
	t.Helper()
	keys := make([]string, len(values))
	checksums := make([]string, len(values))
	for row := range values {
		keys[row] = fmt.Sprintf("%s-row-%d", label, row)
		checksums[row] = indexWorkerHash(keys[row])
	}
	set, err := document.NewVectorSetV1(document.VectorSetV1Input{
		VectorSpaceFingerprint: space, Metric: document.VectorMetricDotProduct,
		Normalization: document.VectorNormalizationNone, Dimension: dimension,
		InputKeys: keys, InputChecksums: checksums, Values: values,
	})
	require.NoError(t, err)
	payload, setID, err := document.EncodeVectorSetV1(set)
	require.NoError(t, err)
	payloadHash := indexWorkerHashBytes(payload)
	c.payloads[payloadHash] = payload
	c.rows[setID] = len(values)
	return processingstore.VectorIndexMember{EmbeddingSetID: indexWorkerHash(label), VectorSetID: setID,
		PayloadBlobHash: payloadHash, PayloadSize: int64(len(payload))}
}

// setMembers makes members the space's current source membership.
func (c *fakeIndexCatalog) setMembers(space, manifest string, members []processingstore.VectorIndexMember) {
	source := processingstore.VectorIndexSource{VectorSpaceID: space, ManifestChecksum: indexWorkerHash(manifest), Members: members}
	c.sources[space] = source
	if c.source.VectorSpaceID == "" || c.source.VectorSpaceID == space {
		c.source = source
	}
}

func newIndexWorkerForTest(t *testing.T, catalog *fakeIndexCatalog) *IndexWorker {
	t.Helper()
	worker := mustIndexWorker(t, IndexWorkerConfig{Mutate: func(_ context.Context, fn func() error) error { return fn() }, Catalog: catalog, ReadVectorSet: catalog.ReadVectorIndexVectorSet, Owner: "test-index-worker",
		Clock: func() time.Time { return indexWorkerNow }, BuildLease: time.Minute,
		ReaderLease: time.Minute, IdleDelay: time.Millisecond})
	return worker
}

// retryEverything gives worker the daemon's retry policy, under which Run
// retries every error. Generation replacement and per-space isolation must
// still work, because they follow the narrower Transient classification.
func retryEverything(worker *IndexWorker) {
	worker.retryable = func(error) bool { return true }
}

func (c *fakeIndexCatalog) VectorIndexAvailable(context.Context) (bool, error) {
	return !c.noBackend, nil
}

func (c *fakeIndexCatalog) CaptureVectorIndexSource(_ context.Context, space string) (processingstore.VectorIndexSource, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	source, ok := c.sources[space]
	if !ok {
		return processingstore.VectorIndexSource{}, corestore.ErrNotFound
	}
	return source, nil
}

func (c *fakeIndexCatalog) CaptureVectorIndexSourceChecksum(ctx context.Context, space string) (string, error) {
	source, err := c.CaptureVectorIndexSource(ctx, space)
	return source.ManifestChecksum, err
}

func (c *fakeIndexCatalog) ListVectorIndexSpaces(context.Context) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.listTimes = append(c.listTimes, time.Now())
	if c.listFailures != 0 {
		c.listFailures--
		return nil, c.listErr
	}
	return append([]string(nil), c.spaces...), nil
}

func (c *fakeIndexCatalog) ReadVectorIndexVectorSet(_ context.Context, member processingstore.VectorIndexMember) ([]byte, error) {
	c.mu.Lock()
	c.readCalls++
	started, allow := c.readStarted, c.allowRead
	unavailable := c.unavailable[member.PayloadBlobHash]
	readErr := c.readErrs[member.PayloadBlobHash]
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
		return nil, processingstore.ErrVectorSetUnavailable
	}
	return payload, readErr
}

func (c *fakeIndexCatalog) ClaimVectorIndexBuild(_ context.Context, space, source, owner string, at time.Time, lease time.Duration) (processingstore.VectorIndexBuildClaim, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.claim = processingstore.VectorIndexBuildClaim{VectorSpaceID: space, SourceManifestChecksum: source, Owner: owner, FencingToken: c.claim.FencingToken + 1, ExpiresAt: at.Add(lease)}
	return c.claim, true, nil
}

// requireClaim fences a call the way the store does: the claim must be the
// latest and unexpired.
func (c *fakeIndexCatalog) requireClaim(claim processingstore.VectorIndexBuildClaim, at time.Time) error {
	if claim != c.claim || !at.Before(c.claim.ExpiresAt) {
		return processingstore.ErrVectorIndexBuildFenced
	}
	return nil
}

func (c *fakeIndexCatalog) RenewVectorIndexBuild(_ context.Context, claim processingstore.VectorIndexBuildClaim, at time.Time, lease time.Duration) (processingstore.VectorIndexBuildClaim, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.requireClaim(claim, at); err != nil {
		return claim, err
	}
	c.renewals = append(c.renewals, at)
	c.claim.ExpiresAt = at.Add(lease)
	return c.claim, nil
}

func (c *fakeIndexCatalog) PrepareVectorIndexUpdate(_ context.Context, claim processingstore.VectorIndexBuildClaim, source processingstore.VectorIndexSource, rebuild bool, at time.Time) (processingstore.VectorIndexUpdate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.requireClaim(claim, at); err != nil {
		return processingstore.VectorIndexUpdate{}, err
	}
	if err := c.prepareErrBySpace[source.VectorSpaceID]; err != nil {
		return processingstore.VectorIndexUpdate{}, err
	}
	c.prepared = append(c.prepared, rebuild)
	update := processingstore.VectorIndexUpdate{GenerationID: c.active[source.VectorSpaceID].ID}
	if update.GenerationID == "" || rebuild {
		c.generationCount++
		update.GenerationID, update.Created = indexWorkerHash(fmt.Sprintf("generation-%d", c.generationCount)), true
		c.generations[update.GenerationID] = map[string]bool{}
	}
	desired := map[string]bool{}
	for _, member := range source.Members {
		if !desired[member.VectorSetID] {
			desired[member.VectorSetID] = true
			if !c.generations[update.GenerationID][member.VectorSetID] {
				update.Add = append(update.Add, member)
			}
		}
	}
	for setID := range c.generations[update.GenerationID] {
		if !desired[setID] {
			update.Remove = append(update.Remove, setID)
		}
	}
	slices.Sort(update.Remove)
	return update, nil
}

func (c *fakeIndexCatalog) RemoveVectorIndexSets(_ context.Context, claim processingstore.VectorIndexBuildClaim, generationID string, setIDs []string, at time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.requireClaim(claim, at); err != nil {
		return err
	}
	for _, setID := range setIDs {
		c.removed = append(c.removed, setID)
		delete(c.generations[generationID], setID)
	}
	return nil
}

func (c *fakeIndexCatalog) SaveVectorIndexSets(_ context.Context, claim processingstore.VectorIndexBuildClaim, generationID string, sets []processingstore.IndexedVectorSet, at time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.requireClaim(claim, at); err != nil {
		return err
	}
	if generationID == c.failGeneration && c.saveErr != nil {
		return c.saveErr
	}
	var batch []string
	for _, item := range sets {
		if item.Set.VectorSpaceFingerprint != claim.VectorSpaceID {
			return errors.New("vector index set belongs to another vector space")
		}
		c.generations[generationID][item.VectorSetID] = true
		c.saved = append(c.saved, item.VectorSetID)
		batch = append(batch, item.VectorSetID)
	}
	c.saveBatches = append(c.saveBatches, batch)
	return nil
}

func (c *fakeIndexCatalog) PublishVectorIndexGeneration(_ context.Context, claim processingstore.VectorIndexBuildClaim, generationID string, at time.Time) (processingstore.VectorIndexGenerationRecord, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.publishCalls++
	if c.publishErr != nil {
		return processingstore.VectorIndexGenerationRecord{}, c.publishErr
	}
	if err := c.requireClaim(claim, at); err != nil {
		return processingstore.VectorIndexGenerationRecord{}, err
	}
	source := c.sources[claim.VectorSpaceID]
	desired := map[string]bool{}
	rows := 0
	for _, member := range source.Members {
		if err := c.publishErrs[member.VectorSetID]; err != nil {
			return processingstore.VectorIndexGenerationRecord{}, err
		}
		if !desired[member.VectorSetID] {
			desired[member.VectorSetID] = true
			rows += c.rows[member.VectorSetID]
		}
	}
	if source.ManifestChecksum != claim.SourceManifestChecksum {
		return processingstore.VectorIndexGenerationRecord{}, processingstore.ErrVectorIndexSourceStale
	}
	if !maps.Equal(desired, c.generations[generationID]) {
		return processingstore.VectorIndexGenerationRecord{}, processingstore.ErrVectorIndexCandidateIncomplete
	}
	record := processingstore.VectorIndexGenerationRecord{ID: generationID, VectorSpaceID: claim.VectorSpaceID,
		SourceManifestChecksum: claim.SourceManifestChecksum, RowCount: rows, CreatedAt: indexWorkerTime(at)}
	c.active[claim.VectorSpaceID] = record
	return record, nil
}

func (c *fakeIndexCatalog) ActiveVectorIndexGeneration(_ context.Context, space string) (processingstore.VectorIndexGenerationRecord, error) {
	c.mu.Lock()
	c.activeLoads++
	defer c.mu.Unlock()
	record, ok := c.active[space]
	if !ok {
		return processingstore.VectorIndexGenerationRecord{}, corestore.ErrNotFound
	}
	return record, nil
}

func (c *fakeIndexCatalog) VectorIndexGenerationIntact(_ context.Context, generationID string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.intactChecks++
	return !c.damaged[generationID], nil
}

func (c *fakeIndexCatalog) ActiveVectorIndexHead(_ context.Context, space string) (processingstore.VectorIndexHead, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	record, ok := c.active[space]
	if !ok {
		return processingstore.VectorIndexHead{}, corestore.ErrNotFound
	}
	return processingstore.VectorIndexHead{GenerationID: record.ID, SourceManifestChecksum: record.SourceManifestChecksum, RowCount: record.RowCount}, nil
}

func (c *fakeIndexCatalog) AcquireVectorIndexGeneration(_ context.Context, space string, _ string, at time.Time, duration time.Duration) (processingstore.VectorIndexReaderLease, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	record, ok := c.active[space]
	if !ok {
		return processingstore.VectorIndexReaderLease{}, corestore.ErrNotFound
	}
	return processingstore.VectorIndexReaderLease{ID: "lease", FencingToken: 1, ExpiresAt: at.Add(duration), Generation: record}, nil
}

// OpenVectorIndexView fails: the fake keeps no vectors. Tests that search use
// a real store.
func (c *fakeIndexCatalog) OpenVectorIndexView(context.Context, processingstore.VectorIndexGenerationRecord) (*processingstore.VectorIndexView, error) {
	return nil, errors.New("the fake index catalog stores no vectors")
}

func (c *fakeIndexCatalog) ReleaseVectorIndexGeneration(context.Context, string, int64, time.Time) error {
	return nil
}

func (c *fakeIndexCatalog) ReclaimVectorIndexGenerations(context.Context, time.Time) (int, error) {
	return 0, c.reclaimErr
}

func (c *fakeIndexCatalog) ReplaceVectorIndexUnavailableCoverage(_ context.Context, coverage []UnavailableVectorCoverage) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.recordedUnavailable = append([]UnavailableVectorCoverage(nil), coverage...)
	return nil
}

func (c *fakeIndexCatalog) RecordVectorIndexUnsupportedSpace(_ context.Context, claim processingstore.VectorIndexBuildClaim, _ string, at time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.requireClaim(claim, at); err != nil {
		return err
	}
	if c.recordedUnsupported == nil {
		c.recordedUnsupported = map[string]string{}
	}
	c.recordedUnsupported[claim.VectorSpaceID] = claim.SourceManifestChecksum
	return nil
}

func (c *fakeIndexCatalog) AbandonVectorIndexBuild(context.Context, processingstore.VectorIndexBuildClaim, time.Time) error {
	return c.abandonErr
}

func (c *fakeIndexCatalog) RetireEmptyVectorIndexHead(context.Context, string, time.Time) error {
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

func TestIndexWorkerRunReturnsDiscoveryFailure(t *testing.T) {
	t.Parallel()
	metadata := mustOpenStore(t, filepath.Join(t.TempDir(), "index.db"))
	require.NoError(t, metadata.Close())
	catalog, _ := newIndexCatalogFixture(t)
	worker := newIndexWorkerForTest(t, catalog)
	worker.catalog = metadata
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err := worker.Run(ctx)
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
		catalog.mu.Lock()
		catalog.spaces = []string{space}
		catalog.mu.Unlock()
		time.Sleep(32767*time.Millisecond + 30*time.Second)
		synctest.Wait()
		catalog.mu.Lock()
		listTimes := append([]time.Time(nil), catalog.listTimes...)
		_, hasSpace := catalog.active[space]
		catalog.mu.Unlock()
		require.GreaterOrEqual(t, len(listTimes), 17)
		for i := range 16 {
			require.Equal(t, time.Duration((1<<i)-1)*time.Millisecond, listTimes[i].Sub(started))
		}
		require.Equal(t, 30*time.Second, listTimes[16].Sub(listTimes[15]))
		snapshot = supervisor.Snapshot()[0]
		assert.Equal(t, jobs.StatusRunning, snapshot.Status)
		assert.Empty(t, snapshot.Error)
		assert.Empty(t, snapshot.ErrorSummary)
		assert.True(t, hasSpace)
	})
}

func TestIndexWorkerScanDoesNotReloadUnchangedGeneration(t *testing.T) {
	t.Parallel()
	catalog, space := newIndexCatalogFixture(t)
	worker := newIndexWorkerForTest(t, catalog)
	mustRebuild(t, worker, space)
	catalog.activeLoads = 0
	require.NoError(t, worker.scan(t.Context()))
	require.NoError(t, worker.scan(t.Context()))
	require.Zero(t, catalog.activeLoads, "idle scans compare the head without loading the generation")
	require.Equal(t, 1, catalog.publishCalls)
}

func TestIndexWorkerScanRecoversWhenMissingPayloadReturns(t *testing.T) {
	t.Parallel()
	catalog, space := newIndexCatalogFixture(t)
	member := catalog.source.Members[0]
	catalog.unavailable[member.PayloadBlobHash] = true
	worker := newIndexWorkerForTest(t, catalog)
	require.NoError(t, worker.scan(t.Context()), "missing coverage must leave the worker running")
	require.Len(t, catalog.recordedUnavailable, 1)
	require.NotContains(t, catalog.active, space)
	delete(catalog.unavailable, member.PayloadBlobHash)
	require.NoError(t, worker.scan(t.Context()))
	require.Contains(t, catalog.active, space)
	require.Empty(t, catalog.recordedUnavailable, "recovered coverage must clear the unavailable report")
}

func TestIndexWorkerUnavailablePayloadAllowsIdle(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		catalog, space := newIndexCatalogFixture(t)
		payloadHash := catalog.sources[space].Members[0].PayloadBlobHash
		catalog.unavailable[payloadHash] = true
		worker := newIndexWorkerForTest(t, catalog)
		worker.idleDelay = time.Minute
		supervisor := jobs.New(t.Context(), nil)
		defer func() { require.NoError(t, supervisor.Shutdown(context.WithoutCancel(t.Context()))) }()
		require.NoError(t, supervisor.StartWorker("process:vector-indexes", worker.Run))
		time.Sleep(30 * time.Minute)
		synctest.Wait()
		catalog.mu.Lock()
		reads := catalog.readCalls
		unavailableCount := len(catalog.recordedUnavailable)
		catalog.mu.Unlock()
		require.Greater(t, reads, 1)
		require.Equal(t, 1, unavailableCount)
		require.GreaterOrEqual(t, supervisor.WorkIdleFor(), 30*time.Minute, "unavailable payload polls must allow the idle timeout")
		catalog.mu.Lock()
		delete(catalog.unavailable, payloadHash)
		catalog.mu.Unlock()
		time.Sleep(time.Minute)
		synctest.Wait()
		catalog.mu.Lock()
		activeGen, hasActive := catalog.active[space]
		catalog.mu.Unlock()
		require.True(t, hasActive)
		require.NotEmpty(t, activeGen.ID)
		require.Zero(t, supervisor.WorkIdleFor(), "a successful rebuild resets the idle window")
	})
}

type retryAbandonIndexCatalog struct {
	*fakeIndexCatalog

	reserved  bool
	abandoned int
}

func (c *retryAbandonIndexCatalog) ClaimVectorIndexBuild(ctx context.Context, space, source, owner string, at time.Time, lease time.Duration) (processingstore.VectorIndexBuildClaim, bool, error) {
	c.mu.Lock()
	if c.reserved {
		c.mu.Unlock()
		return processingstore.VectorIndexBuildClaim{}, false, nil
	}
	c.mu.Unlock()
	claim, claimed, err := c.fakeIndexCatalog.ClaimVectorIndexBuild(ctx, space, source, owner, at, lease)
	c.mu.Lock()
	c.reserved = claimed
	c.mu.Unlock()
	return claim, claimed, err
}

func (c *retryAbandonIndexCatalog) AbandonVectorIndexBuild(_ context.Context, claim processingstore.VectorIndexBuildClaim, _ time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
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
		fixture.publishErr, fixture.abandonErr = processingstore.ErrVectorIndexSourceStale, outage
		catalog := &retryAbandonIndexCatalog{fakeIndexCatalog: fixture}
		worker := newIndexWorkerForTest(t, fixture)
		worker.catalog = catalog
		worker.retryable = func(err error) bool { return errors.Is(err, outage) }
		ctx := t.Context()
		supervisor := jobs.New(ctx, nil)
		defer func() { require.NoError(t, supervisor.Shutdown(context.WithoutCancel(ctx))) }()
		require.NoError(t, supervisor.StartWorker("process:vector-indexes", worker.Run))
		synctest.Wait()
		catalog.mu.Lock()
		reserved := catalog.reserved
		catalog.mu.Unlock()
		require.True(t, reserved)
		assert.Contains(t, supervisor.Snapshot()[0].Error, outage.Error())
		time.Sleep(time.Millisecond)
		synctest.Wait()
		assert.Contains(t, supervisor.Snapshot()[0].Error, outage.Error())
		fixture.mu.Lock()
		fixture.publishErr, fixture.abandonErr = nil, nil
		fixture.mu.Unlock()
		time.Sleep(2 * time.Millisecond)
		synctest.Wait()
		catalog.mu.Lock()
		abandoned := catalog.abandoned
		_, hasSpace := catalog.active[space]
		catalog.mu.Unlock()
		assert.Equal(t, 1, abandoned)
		assert.True(t, hasSpace)
		assert.Empty(t, supervisor.Snapshot()[0].Error)
	})
}

func TestIndexWorkerRestoreSkipsUnsupportedDimensionsAndFailsOnCorruption(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	catalog, okSpace, wideSpace, _ := newTwoSpaceCatalog(t)
	catalog.prepareErrBySpace = map[string]error{
		wideSpace: fmt.Errorf("%w: 16384 dimensions exceeds sqlite-vec limit of 8192", processingstore.ErrVectorIndexSpaceUnsupported),
	}
	worker := newIndexWorkerForTest(t, catalog)

	report, err := worker.Restore(ctx)
	require.NoError(t, err, "unsupported index dimensions must not fail backup restore")
	require.Len(t, report.Rebuilt, 1)
	assert.Equal(t, okSpace, report.Rebuilt[0].VectorSpaceID)
	require.Len(t, report.Unsupported, 1)
	assert.Equal(t, wideSpace, report.Unsupported[0].VectorSpaceID)

	// Genuine corruption in retained payloads must still fail restore fatally.
	delete(catalog.active, okSpace)
	catalog.payloads[catalog.sources[okSpace].Members[0].PayloadBlobHash] = []byte("corrupt-vector-set")
	_, err = worker.Restore(ctx)
	require.ErrorIs(t, err, ErrVectorIndexCandidateInvalid, "corrupt canonical vector payload must remain fatal during restore")
}

func TestIndexWorkerScanDoesNotChurnUnsupportedSpace(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	catalog, okSpace, wideSpace, _ := newTwoSpaceCatalog(t)
	catalog.prepareErrBySpace = map[string]error{
		wideSpace: fmt.Errorf("%w: 16384 dimensions exceeds sqlite-vec limit of 8192", processingstore.ErrVectorIndexSpaceUnsupported),
	}
	worker := newIndexWorkerForTest(t, catalog)

	require.NoError(t, worker.scan(ctx))
	assert.Contains(t, catalog.active, okSpace)
	assert.Equal(t, catalog.sources[wideSpace].ManifestChecksum, catalog.recordedUnsupported[wideSpace],
		"unsupported space must record its source manifest checksum for pending-work checks")
	assert.NotContains(t, catalog.recordedUnsupported, okSpace)
	firstClaims := catalog.claim.FencingToken
	assert.Equal(t, int64(2), firstClaims, "first scan should claim okSpace and wideSpace once each")

	// A second scan with unchanged source membership must not claim/abandon again.
	require.NoError(t, worker.scan(ctx))
	assert.Equal(t, firstClaims, catalog.claim.FencingToken, "unchanged unsupported space must not churn build claims on every scan")
}

func TestIndexWorkerTransientUnavailableReadRetriesInPlaceWithoutReplacingGeneration(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	catalog, space := newIndexCatalogFixture(t)
	firstMember := catalog.sources[space].Members[0]
	worker := newIndexWorkerForTest(t, catalog)
	worker.transient = VectorIndexTransientError(nil)
	worker.retryable = func(err error) bool {
		return !errors.Is(err, packstore.ErrPhysicalCorrupt) && !errors.Is(err, packstore.ErrStoreFenced)
	}

	// Publish the initial generation holding firstMember.
	initial := mustRebuild(t, worker, space)
	require.Equal(t, 1, catalog.readCalls)

	// Add a second member whose payload read transiently fails once.
	secondMember := catalog.addMember(t, space, "second-embedding-set", [][]float64{{0, 1}, {1, 0}})
	catalog.setMembers(space, "source-manifest-v2", []processingstore.VectorIndexMember{firstMember, secondMember})
	catalog.readErrs = map[string]error{
		secondMember.PayloadBlobHash: fmt.Errorf("temporary storage outage: %w", packstore.ErrStoreUnavailable),
	}

	err := worker.scan(ctx)
	require.ErrorIs(t, err, packstore.ErrStoreUnavailable)
	assert.Equal(t, []bool{false, false}, catalog.prepared,
		"transient unavailable read must not trigger a replacement generation rebuild")
	assert.Equal(t, initial.ID, catalog.active[space].ID,
		"live generation must remain intact across a transient read failure")
	assert.Equal(t, 2, catalog.readCalls,
		"healthy first member must not be reread on transient failure")

	// Once storage recovers, the next scan updates the existing generation in
	// place without rereading firstMember.
	delete(catalog.readErrs, secondMember.PayloadBlobHash)
	require.NoError(t, worker.scan(ctx))
	assert.Equal(t, []bool{false, false, false}, catalog.prepared,
		"recovery after transient read failure must update in place")
	assert.Equal(t, initial.ID, catalog.active[space].ID,
		"recovered scan must keep the existing generation ID")
	assert.Equal(t, 3, catalog.readCalls,
		"recovery must read only the newly added member, never rereading healthy data")
	assert.False(t, VectorIndexTransientError(nil)(packstore.ErrPhysicalCorrupt))
	assert.False(t, VectorIndexTransientError(nil)(packstore.ErrStoreFenced))
	assert.True(t, VectorIndexTransientError(nil)(fmt.Errorf("wrapped: %w", packstore.ErrStoreUnavailable)))
}

func TestIndexWorkerRebuildAndRestoreRecoverDamagedGenerationWithUnchangedMembership(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	catalog, space := newIndexCatalogFixture(t)
	catalog.damaged = map[string]bool{}
	worker := newIndexWorkerForTest(t, catalog)

	// Publish the initial healthy generation.
	initial := mustRebuild(t, worker, space)
	require.Equal(t, 1, catalog.readCalls)
	require.Zero(t, catalog.intactChecks)

	// An idle scan with matching source manifest stays inexpensive and does
	// not check stored vector coverage.
	require.NoError(t, worker.scan(ctx))
	assert.Zero(t, catalog.intactChecks, "idle scan must not run full vector integrity checks when head checksum matches")

	// Routine refreshes and synchronous updates on single-document additions
	// and removals must process only changed sets without scanning all indexed
	// vectors via VectorIndexGenerationIntact.
	firstMember := catalog.sources[space].Members[0]
	secondMember := catalog.addMember(t, space, "incremental-member", [][]float64{{0, 1}})
	catalog.setMembers(space, "source-manifest-add", []processingstore.VectorIndexMember{firstMember, secondMember})
	require.NoError(t, worker.scan(ctx))
	assert.Zero(t, catalog.intactChecks, "routine refresh adding one document must not scan all indexed vectors")
	assert.Equal(t, initial.ID, catalog.active[space].ID, "routine refresh must update in place")
	assert.Equal(t, 2, catalog.readCalls, "routine refresh must read only the added vector set")

	catalog.setMembers(space, "source-manifest-remove", []processingstore.VectorIndexMember{firstMember})
	synced, err := worker.sync(ctx, space)
	require.NoError(t, err)
	assert.Zero(t, catalog.intactChecks, "synchronous update removing one document must not scan all indexed vectors")
	assert.Equal(t, initial.ID, synced.ID, "synchronous update must update in place")
	assert.Equal(t, 2, catalog.readCalls, "removing one document must not reread healthy vector sets")

	// Mark the published generation damaged while leaving membership unchanged.
	catalog.damaged[initial.ID] = true
	recovered := mustRebuild(t, worker, space)
	assert.Equal(t, 1, catalog.intactChecks)
	assert.NotEqual(t, initial.ID, recovered.ID, "explicit Rebuild must replace a damaged generation even when membership is unchanged")
	assert.Equal(t, []bool{false, false, false, true}, catalog.prepared, "damaged generation recovery must request a fresh replacement generation")
	assert.Equal(t, 3, catalog.readCalls, "recovery must reread retained canonical vectors")

	// A healthy explicit Rebuild still short-circuits without rebuilding.
	same := mustRebuild(t, worker, space)
	assert.Equal(t, recovered.ID, same.ID)
	assert.Equal(t, 3, catalog.readCalls, "healthy explicit Rebuild must not reread retained vectors")

	// Restore also recovers a damaged generation with unchanged membership.
	catalog.damaged[recovered.ID] = true
	report, err := worker.Restore(ctx)
	require.NoError(t, err)
	require.Len(t, report.Rebuilt, 1)
	assert.NotEqual(t, recovered.ID, report.Rebuilt[0].ID, "Restore must replace a damaged generation even when membership is unchanged")
	assert.Equal(t, 4, catalog.readCalls)
}
