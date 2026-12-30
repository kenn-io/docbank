package photostore

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"reflect"
	"strconv"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/query"
)

const photoSearchMemoBytes = 16 << 20

// PhotoSearchEntryOverhead: Charge map and list entries too, including for empty search results.
const PhotoSearchEntryOverhead = 256

type PhotoSearchMemoEntry struct {
	key      [32]byte
	revision uint64
	Value    string
}

// errPhotoSearchRunCancelled tells the requests waiting on a run that the
// request which started it gave up, so one of them should start it again.
var errPhotoSearchRunCancelled = errors.New("photo search run cancelled")

type PhotoSearchRead struct {
	store    *Photos
	revision uint64
}

func PhotoSearchEntry(item *list.Element) PhotoSearchMemoEntry {
	entry, ok := item.Value.(PhotoSearchMemoEntry)
	if !ok {
		panic("invalid photo search memo entry")
	}
	return entry
}

// WriteStamp lets a reader reject snapshots that overlap a commit. Read the
// in-flight count first so a commit starting during the stamp moves revision.
func (s *Photos) WriteStamp() (uint64, bool) {
	idle := s.PhotoSearchCommits.Load() == 0
	return s.PhotoSearchRevision.Load(), idle
}

func (s *Photos) PhotoSearchRead(revision uint64, idle bool) *PhotoSearchRead {
	current, stillIdle := s.WriteStamp()
	if !idle || !stillIdle || current != revision || s.PhotoSearchTest != nil && s.PhotoSearchTest.Budget != nil && *s.PhotoSearchTest.Budget <= 0 {
		return nil
	}
	return &PhotoSearchRead{store: s, revision: revision}
}

func PhotoSearchKey(value any) ([32]byte, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256(encoded), nil
}

func PhotoSearchStatementKey(statement string, args []any) ([32]byte, error) {
	return PhotoSearchKey(struct {
		Statement string
		Args      []any
	}{statement, args})
}

func (read *PhotoSearchRead) Lookup(key [32]byte) (string, bool) {
	if read == nil {
		return "", false
	}
	memo := &read.store.PhotoSearchMemo
	memo.Mu.Lock()
	defer memo.Mu.Unlock()
	if item := memo.Entries[key]; item != nil && PhotoSearchEntry(item).revision == read.revision {
		memo.Lru.MoveToFront(item)
		return PhotoSearchEntry(item).Value, true
	}
	return "", false
}

func (read *PhotoSearchRead) Remember(key [32]byte, value string) {
	if read == nil {
		return
	}
	budget := photoSearchMemoBytes
	if read.store.PhotoSearchTest != nil && read.store.PhotoSearchTest.Budget != nil {
		budget = *read.store.PhotoSearchTest.Budget
	}
	memo := &read.store.PhotoSearchMemo
	memo.Mu.Lock()
	defer memo.Mu.Unlock()
	size := len(value) + PhotoSearchEntryOverhead
	if read.store.PhotoSearchRevision.Load() != read.revision || size > budget {
		return
	}
	if memo.Revision < read.revision {
		clear(memo.Entries)
		memo.Lru.Init()
		memo.Bytes = 0
		memo.Revision = read.revision
	}
	if memo.Entries == nil {
		memo.Entries = make(map[[32]byte]*list.Element)
	}
	if old := memo.Entries[key]; old != nil {
		memo.Bytes -= len(PhotoSearchEntry(old).Value) + PhotoSearchEntryOverhead
		memo.Lru.Remove(old)
	}
	for memo.Bytes+size > budget {
		old := memo.Lru.Back()
		entry := PhotoSearchEntry(old)
		delete(memo.Entries, entry.key)
		memo.Bytes -= len(entry.Value) + PhotoSearchEntryOverhead
		memo.Lru.Remove(old)
	}
	memo.Entries[key] = memo.Lru.PushFront(PhotoSearchMemoEntry{key, read.revision, value})
	memo.Bytes += size
}

func (read *PhotoSearchRead) List(ctx context.Context, q corestore.MetadataQuerier, statement string, args []any) (string, error) {
	if read == nil {
		var value string
		err := q.QueryRowContext(ctx, statement, args...).Scan(&value)
		return value, err
	}
	key, err := PhotoSearchStatementKey(statement, args)
	if err != nil {
		return "", err
	}
	if value, ok := read.Lookup(key); ok {
		return value, nil
	}
	return read.share(ctx, q, statement, args, key)
}

// share runs a match once for every request that asks for it during one
// revision. The request that starts it uses its own connection and context.
func (read *PhotoSearchRead) share(ctx context.Context, q corestore.MetadataQuerier, statement string, args []any, key [32]byte) (string, error) {
	flightKey := strconv.FormatUint(read.revision, 10) + string(key[:])
	for {
		done := read.store.PhotoSearchMemo.Flight.DoChan(flightKey, func() (any, error) {
			var value string
			if err := q.QueryRowContext(ctx, statement, args...).Scan(&value); err != nil {
				if ctx.Err() != nil {
					return "", errPhotoSearchRunCancelled
				}
				return "", err
			}
			read.Remember(key, value)
			return value, nil
		})
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case result := <-done:
			if errors.Is(result.Err, errPhotoSearchRunCancelled) {
				if err := ctx.Err(); err != nil {
					return "", err
				}
				continue
			}
			value, _ := result.Val.(string)
			return value, result.Err
		}
	}
}

func PhotoFiltersDisplayOnly(value query.Query) bool {
	filters := value.Filters
	filters.Cameras, filters.Lenses, filters.Locations = nil, nil, nil
	filters.ISOMin, filters.ISOMax, filters.GPSBounds = nil, nil, nil
	filters.CaptureAfter, filters.CaptureBefore = "", ""
	return value.Text == "" && reflect.DeepEqual(filters, query.Filters{})
}
