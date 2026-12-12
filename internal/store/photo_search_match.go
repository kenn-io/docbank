package store

import (
	"container/list"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"

	"go.kenn.io/docbank/internal/query"
	docsqlite "go.kenn.io/docbank/sqlite"
)

const (
	photoSearchMemoBytes = 16 << 20
	// Charge map and list entries too, including for empty search results.
	photoSearchEntryOverhead = 256
)

type photoSearchMemoEntry struct {
	key              [32]byte
	revision         uint64
	externalRevision uint64
	value            string
}

type photoSearchMemo struct {
	mu               sync.Mutex
	entries          map[[32]byte]*list.Element
	lru              list.List
	bytes            int
	revision         uint64
	externalRevision uint64
}

type photoSearchObserver struct {
	mu      sync.Mutex
	db      *sql.DB
	conn    *sql.Conn
	path    string
	version int64
	epoch   atomic.Uint64
}

// syncPhotoSearchVersion invalidates this Store's cache after another
// connection commits. SQLite data_version is comparable on one connection.
func (s *Store) syncPhotoSearchVersion(ctx context.Context) (uint64, bool) {
	if s.driver == nil || s.path == "" || s.postgresSchema != "" {
		return 0, false
	}
	observer := &s.photoSearchObserver
	observer.mu.Lock()
	defer observer.mu.Unlock()
	if observer.conn == nil {
		path := observer.path
		if path == "" && filepath.IsAbs(s.path) {
			path = s.path
		}
		if path == "" {
			return 0, false
		}
		db, err := s.driver.Open(path, docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Deferred})
		if err != nil {
			return 0, false
		}
		conn, err := db.Conn(ctx)
		if err != nil {
			_ = db.Close()
			return 0, false
		}
		observer.db, observer.conn = db, conn
		// A new observer has no version in common with the previous one.
		observer.epoch.Add(1)
	}
	var version int64
	if err := observer.conn.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&version); err != nil {
		_ = observer.conn.Close()
		_ = observer.db.Close()
		observer.conn, observer.db, observer.version = nil, nil, 0
		observer.epoch.Add(1)
		return 0, false
	}
	if observer.version != 0 && observer.version != version {
		observer.epoch.Add(1)
	}
	observer.version = version
	return observer.epoch.Load(), true
}

func (s *Store) closePhotoSearchObserver() error {
	observer := &s.photoSearchObserver
	observer.mu.Lock()
	defer observer.mu.Unlock()
	if observer.conn == nil {
		return nil
	}
	err := errors.Join(observer.conn.Close(), observer.db.Close())
	observer.conn, observer.db = nil, nil
	return err
}

type photoSearchTestHooks struct {
	budget                                                      *int
	beforeLexicalReadHook, afterLexicalPinHook, afterCommitHook func()
}

type photoSearchRead struct {
	store            *Store
	revision         uint64
	externalRevision uint64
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

func photoSearchEligible(compiled CompiledQuery) bool {
	return !compiled.postgres && compiled.Query.Text != "" && !photoXMPQueueRestricted(compiled.Query)
}

func (s *Store) photoSearchRead(revision uint64, idle bool) *photoSearchRead {
	current, stillIdle := s.writeStamp()
	if !idle || !stillIdle || current != revision || s.photoSearchTest != nil && s.photoSearchTest.budget != nil && *s.photoSearchTest.budget <= 0 {
		return nil
	}
	return &photoSearchRead{store: s, revision: revision, externalRevision: s.photoSearchObserver.epoch.Load()}
}

// Compare the observer around snapshot pinning before using a cached match.
func (s *Store) photoSearchReadAfterSync(ctx context.Context, revision uint64, idle bool, version uint64, observed bool) *photoSearchRead {
	if !idle || !observed {
		return nil
	}
	current, ok := s.syncPhotoSearchVersion(ctx)
	if !ok || current != version {
		return nil
	}
	read := s.photoSearchRead(revision, idle)
	if read != nil && read.externalRevision != version {
		return nil
	}
	return read
}

func photoSearchKey(value any) ([32]byte, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256(encoded), nil
}

func photoSearchStatementKey(statement string, args []any) ([32]byte, error) {
	return photoSearchKey(struct {
		Statement string
		Args      []any
	}{statement, args})
}

func (read *photoSearchRead) lookup(key [32]byte) (string, bool) {
	if read == nil {
		return "", false
	}
	memo := &read.store.photoSearchMemo
	memo.mu.Lock()
	defer memo.mu.Unlock()
	if item := memo.entries[key]; item != nil && photoSearchEntry(item).revision == read.revision && photoSearchEntry(item).externalRevision == read.externalRevision {
		memo.lru.MoveToFront(item)
		return photoSearchEntry(item).value, true
	}
	return "", false
}

func (read *photoSearchRead) remember(key [32]byte, value string) {
	if read == nil {
		return
	}
	budget := photoSearchMemoBytes
	if read.store.photoSearchTest != nil && read.store.photoSearchTest.budget != nil {
		budget = *read.store.photoSearchTest.budget
	}
	memo := &read.store.photoSearchMemo
	memo.mu.Lock()
	defer memo.mu.Unlock()
	size := len(value) + photoSearchEntryOverhead
	if read.store.WriteRevision() != read.revision || read.store.photoSearchObserver.epoch.Load() != read.externalRevision || size > budget || budget <= 0 {
		return
	}
	if memo.revision < read.revision || memo.externalRevision != read.externalRevision {
		clear(memo.entries)
		memo.lru.Init()
		memo.bytes = 0
		memo.revision = read.revision
		memo.externalRevision = read.externalRevision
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
	memo.entries[key] = memo.lru.PushFront(photoSearchMemoEntry{key: key, revision: read.revision, externalRevision: read.externalRevision, value: value})
	memo.bytes += size
}

func (read *photoSearchRead) list(ctx context.Context, q metadataQuerier, statement string, args []any) (string, error) {
	if read == nil {
		var value string
		err := q.QueryRowContext(ctx, statement, args...).Scan(&value)
		return value, err
	}
	key, err := photoSearchStatementKey(statement, args)
	if err != nil {
		return "", err
	}
	if value, ok := read.lookup(key); ok {
		return value, nil
	}
	var value string
	if err := q.QueryRowContext(ctx, statement, args...).Scan(&value); err != nil {
		return "", err
	}
	read.remember(key, value)
	return value, nil
}

func photoSearchUnpicked(value query.Query) query.Query {
	if value.Filters.CollapseDuplicates {
		return value
	}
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

func photoSearchRankKey(compiled CompiledQuery, generation string, coverage CoverageSelection, suggestions bool) ([32]byte, error) {
	return photoSearchKey(struct {
		Kind                string
		Query               query.Query
		Generation          string
		Coverage            CoverageSelection
		Hidden, Suggestions bool
	}{"rank", photoSearchUnpicked(compiled.Query), generation, coverage, compiled.photoHidden, suggestions})
}

func photoSearchRankPopulation(ctx context.Context, q metadataQuerier, compiled CompiledQuery, generation string, coverage CoverageSelection, read *photoSearchRead, suggestions bool) (compiledQueryFragment, error) {
	unpicked := photoSearchUnpicked(compiled.Query)
	base, err := (queryCompiler{photoDisplayMetadata: true, photoHidden: compiled.photoHidden}).compile(ctx, unpicked, queryResolver{q: q})
	if err != nil {
		return compiledQueryFragment{}, err
	}
	var profile *string
	if coverage.Configuration == photoBrowseConfiguredCoverage {
		profile = &coverage.ProfileFingerprint
	}
	var population compiledQueryFragment
	if base.Query.Filters.CollapseDuplicates {
		population, err = photoBrowsePopulation(base, generation, coverage)
	} else {
		population, err = matchedPopulation(base, generation, profile)
	}
	if err != nil {
		return compiledQueryFragment{}, err
	}
	matched, args, err := bindQueryPopulation(population, coverage, generation)
	if err != nil {
		return compiledQueryFragment{}, err
	}
	names, content := photoTextOperands(base)
	plainCTE, plainJoin, plainValue := "", "", "1"
	if suggestions && content != "" {
		withoutSuggestion := base
		withoutSuggestion.withoutSuggestion = true
		plain, err := photoBrowsePopulation(withoutSuggestion, generation, coverage)
		if err != nil {
			return compiledQueryFragment{}, err
		}
		plainSQL, plainArgs, err := bindQueryPopulation(plain, coverage, generation)
		if err != nil {
			return compiledQueryFragment{}, err
		}
		plainCTE = `, plain AS MATERIALIZED (SELECT DISTINCT pf.asset_id FROM (` + plainSQL + `) p JOIN photo_files pf ON pf.node_id=p.node_id)`
		plainJoin = ` LEFT JOIN photo_files pm ON pm.node_id=matched.node_id LEFT JOIN plain ON plain.asset_id=pm.asset_id`
		plainValue = `plain.asset_id IS NOT NULL`
		args = append(args, plainArgs...)
	}
	candidates := "SELECT 0 node_id,0 tier,0.0 score WHERE 0"
	if names != "" {
		candidate := photoSearchCandidates(names, content, generation, profile)
		candidates = candidate.SQL
		args = append(args, candidate.Args...)
	}
	statement := `WITH matched AS MATERIALIZED (` + matched + `)` + plainCTE + `, candidates AS MATERIALIZED (` + candidates + `) SELECT json_group_array(json_array(matched.node_id,candidates.tier,CASE WHEN candidates.score IS NULL THEN NULL ELSE json(printf('%!.17g',candidates.score)) END,` + plainValue + `)) FROM matched LEFT JOIN candidates ON candidates.node_id=matched.node_id` + plainJoin
	key, err := photoSearchRankKey(compiled, generation, coverage, suggestions)
	if err != nil {
		return compiledQueryFragment{}, err
	}
	listed, hit := read.lookup(key)
	if !hit {
		if err := q.QueryRowContext(ctx, statement, args...).Scan(&listed); err != nil {
			return compiledQueryFragment{}, err
		}
		read.remember(key, listed)
	}
	_, assetKey, hit, err := lookupPhotoSearchMatch(ctx, q, unpicked, compiled.photoHidden, generation, coverage, read)
	if err != nil {
		return compiledQueryFragment{}, err
	}
	if !hit {
		var assets string
		statement := `SELECT json_group_array(a.rowid) FROM ` + photoJoins(photoBrowseScopeFrom, false) + ` WHERE ` + photoBrowseLiveDisplay + ` AND ` + photoVisibilityPredicate(compiled.photoHidden) + ` AND a.asset_id IN (SELECT pf.asset_id FROM json_each(?) j JOIN photo_files pf ON pf.node_id=json_extract(j.value,'$[0]'))`
		if err := q.QueryRowContext(ctx, statement, listed).Scan(&assets); err != nil {
			return compiledQueryFragment{}, err
		}
		read.remember(assetKey, assets)
	}
	value := compiled.Query
	value.Text = ""
	value.Filters = filtersNotIn(value.Filters, unpicked.Filters)
	remaining, err := (queryCompiler{photoDisplayMetadata: true, photoMetadataSet: true, photoHidden: compiled.photoHidden}).compile(ctx, value, queryResolver{q: q})
	if err != nil {
		return compiledQueryFragment{}, err
	}
	predicate, err := remaining.bind(generation, profile)
	if err != nil {
		return compiledQueryFragment{}, err
	}
	if seek, seekArgs := photoCaptureSeekRange(compiled); seek != "" {
		seek = `n.id IN (SELECT member.node_id FROM photo_timeline pl JOIN photo_assets pa ON pa.display_file_id=pl.file_id JOIN photo_files member ON member.asset_id=pa.asset_id WHERE ` + seek + `)`
		predicate = joinCompiledFragments([]compiledQueryFragment{{sql: seek, args: seekArgs}, predicate}, ` AND `)
	}
	predicate = joinCompiledFragments([]compiledQueryFragment{compiledLiveCurrentPredicate(), predicate}, ` AND `)
	return compiledQueryFragment{
		sql:  `SELECT n.id node_id,cv.version_id content_version_id,json_extract(j.value,'$[1]') tier,json_extract(j.value,'$[2]') score,json_extract(j.value,'$[3]') plain FROM json_each(?) j CROSS JOIN nodes n ON n.id=json_extract(j.value,'$[0]') JOIN content_versions cv ON cv.node_id=n.id WHERE ` + predicate.sql,
		args: append([]any{listed}, predicate.args...), relations: predicate.relations,
	}, nil
}
