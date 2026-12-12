package store

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"reflect"
	"sync"

	"go.kenn.io/docbank/internal/query"
)

const (
	photoSearchMemoBytes = 16 << 20
	// Charge map and list entries too, including for empty search results.
	photoSearchEntryOverhead = 256
)

type photoSearchMemoEntry struct {
	key      [32]byte
	revision uint64
	value    string
}

type photoSearchMemo struct {
	mu      sync.Mutex
	entries map[[32]byte]*list.Element
	lru     list.List
	bytes   int
}

type photoSearchRead struct {
	store    *Store
	revision uint64
}

func photoSearchEntry(item *list.Element) photoSearchMemoEntry {
	entry, ok := item.Value.(photoSearchMemoEntry)
	if !ok {
		panic("invalid photo search memo entry")
	}
	return entry
}

// writeStamp lets a reader reject snapshots that overlap a commit. Read the
// in-flight count first so a commit starting during the stamp moves revision.
func (s *Store) writeStamp() (uint64, bool) {
	idle := s.commitsInFlight.Load() == 0
	return s.writeRevision.Load(), idle
}

func (s *Store) photoSearchRead(revision uint64, idle bool) *photoSearchRead {
	current, stillIdle := s.writeStamp()
	if !idle || !stillIdle || current != revision || s.photoSearchMemoBudget != nil && *s.photoSearchMemoBudget <= 0 {
		return nil
	}
	return &photoSearchRead{store: s, revision: revision}
}

func (read *photoSearchRead) list(ctx context.Context, q metadataQuerier, statement string, args []any) (string, error) {
	if read == nil {
		var value string
		err := q.QueryRowContext(ctx, statement, args...).Scan(&value)
		return value, err
	}
	encoded, err := json.Marshal(struct {
		Statement string
		Args      []any
	}{statement, args})
	if err != nil {
		return "", err
	}
	key := sha256.Sum256(encoded)
	memo := &read.store.photoSearchMemo
	memo.mu.Lock()
	if item := memo.entries[key]; item != nil && photoSearchEntry(item).revision == read.revision {
		memo.lru.MoveToFront(item)
		value := photoSearchEntry(item).value
		memo.mu.Unlock()
		return value, nil
	}
	memo.mu.Unlock()
	var value string
	if err := q.QueryRowContext(ctx, statement, args...).Scan(&value); err != nil {
		return "", err
	}
	budget := photoSearchMemoBytes
	if read.store.photoSearchMemoBudget != nil {
		budget = *read.store.photoSearchMemoBudget
	}
	memo.mu.Lock()
	defer memo.mu.Unlock()
	size := len(value) + photoSearchEntryOverhead
	if read.store.WriteRevision() != read.revision || size > budget || budget <= 0 {
		return value, nil
	}
	if memo.entries == nil {
		memo.entries = make(map[[32]byte]*list.Element)
	}
	if old := memo.entries[key]; old != nil {
		memo.bytes -= len(photoSearchEntry(old).value) + photoSearchEntryOverhead
		memo.lru.Remove(old)
	}
	for memo.bytes+size > budget {
		old := memo.lru.Back()
		entry := photoSearchEntry(old)
		delete(memo.entries, entry.key)
		memo.bytes -= len(entry.value) + photoSearchEntryOverhead
		memo.lru.Remove(old)
	}
	memo.entries[key] = memo.lru.PushFront(photoSearchMemoEntry{key, read.revision, value})
	memo.bytes += size
	return value, nil
}

func photoSearchUnpicked(value query.Query) query.Query {
	for _, dimension := range photoFacetDimensions {
		value = queryWithoutSnapshotFacet(value, dimension)
	}
	return value
}

func photoSearchRemainder(ctx context.Context, q metadataQuerier, value query.Query, applied query.Filters, hidden bool, generation string, coverage CoverageSelection) (compiledQueryFragment, error) {
	value.Text = ""
	value.Filters = filtersNotIn(value.Filters, applied)
	displayOnly := photoFiltersDisplayOnly(value)
	compiled, err := (queryCompiler{photoDisplayMetadata: true, photoMetadataSet: true, photoDisplayNode: displayOnly, photoHidden: hidden}).compile(ctx, value, queryResolver{q: q})
	if err != nil {
		return compiledQueryFragment{}, err
	}
	if displayOnly {
		match := compiled.predicate
		if match.sql == "" {
			match = trueCompiledFragment()
		}
		return withPhotoCaptureSeek(match, compiled), nil
	}
	return photoBrowseMatch(compiled, generation, coverage)
}

func photoFiltersDisplayOnly(value query.Query) bool {
	filters := value.Filters
	filters.Cameras, filters.Lenses, filters.Locations = nil, nil, nil
	filters.ISOMin, filters.ISOMax, filters.GPSBounds = nil, nil, nil
	filters.CaptureAfter, filters.CaptureBefore = "", ""
	return value.Text == "" && reflect.DeepEqual(filters, query.Filters{})
}

func combinePhotoSearch(listed, remaining compiledQueryFragment) compiledQueryFragment {
	return joinCompiledFragments([]compiledQueryFragment{listed, remaining}, ` AND `)
}

func photoSearchRankPopulation(ctx context.Context, q metadataQuerier, compiled CompiledQuery, generation string, coverage CoverageSelection, read *photoSearchRead) (compiledQueryFragment, error) {
	unpicked := photoSearchUnpicked(compiled.Query)
	base, err := (queryCompiler{photoDisplayMetadata: true, photoHidden: compiled.photoHidden}).compile(ctx, unpicked, queryResolver{q: q})
	if err != nil {
		return compiledQueryFragment{}, err
	}
	var profile *string
	if coverage.Configuration == photoBrowseConfiguredCoverage {
		profile = &coverage.ProfileFingerprint
	}
	population, err := matchedPopulation(base, generation, profile)
	if err != nil {
		return compiledQueryFragment{}, err
	}
	population.sql = `SELECT json_group_array(node_id) FROM (` + population.sql + `)`
	statement, args, err := bindQueryPopulation(population, coverage, generation)
	if err != nil {
		return compiledQueryFragment{}, err
	}
	listed, err := read.list(ctx, q, statement, args)
	if err != nil {
		return compiledQueryFragment{}, err
	}
	value := compiled.Query
	value.Text = ""
	value.Filters = filtersNotIn(value.Filters, unpicked.Filters)
	remaining, err := (queryCompiler{photoDisplayMetadata: true, photoHidden: compiled.photoHidden}).compile(ctx, value, queryResolver{q: q})
	if err != nil {
		return compiledQueryFragment{}, err
	}
	predicate, err := remaining.bind(generation, profile)
	if err != nil {
		return compiledQueryFragment{}, err
	}
	predicate = combinePhotoSearch(compiledQueryFragment{sql: `n.id IN (SELECT value FROM json_each(?))`, args: []any{listed}}, predicate)
	return selectCompiledPopulation(predicate, false), nil
}
