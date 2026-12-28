package corestore

import (
	"database/sql"
	"sync"
)

type LexicalReaderState struct {
	Readers    map[string]int // Active reader leases (AcquireLexicalGeneration, in-flight reads).
	Snapshots  map[string]int // Cached query snapshot leases; yield to explicit PurgeDerivatives.
	Collectors map[*sql.Tx]struct{}
}

// LexicalGenerationReaders tracks live reader leases, cached snapshot leases,
// and in-flight collection transactions per store. The mutex guards only these
// maps and is held briefly, never while waiting on SQLite. Ordering against
// collection comes from three paths: a standalone lease is pinned inside a
// storage write transaction, a request-scoped read-bound lease is pinned inside
// the read snapshot it serves, and a retained snapshot lease tracks whether any
// collector overlapped its read-to-pin window and confirms retention under a
// serialized read transaction when one did. Cached snapshot leases block
// routine supersession and GC but yield to explicit derivative purges.
var LexicalGenerationReaders = struct {
	sync.Mutex

	Stores map[*Core]*LexicalReaderState
}{Stores: make(map[*Core]*LexicalReaderState)}

func PruneLexicalReaderStateLocked(s *Core, state *LexicalReaderState) {
	if state != nil && len(state.Readers) == 0 && len(state.Snapshots) == 0 && len(state.Collectors) == 0 {
		delete(LexicalGenerationReaders.Stores, s)
	}
}

func (s *Core) finishLexicalCollection(tx *sql.Tx) {
	if s.ActiveLexicalCollectors.Load() == 0 {
		return
	}
	LexicalGenerationReaders.Lock()
	defer LexicalGenerationReaders.Unlock()
	state := LexicalGenerationReaders.Stores[s]
	if state == nil {
		return
	}
	if _, active := state.Collectors[tx]; !active {
		return
	}
	delete(state.Collectors, tx)
	s.ActiveLexicalCollectors.Add(-1)
	s.LexicalCollectSeq++
	PruneLexicalReaderStateLocked(s, state)
}
