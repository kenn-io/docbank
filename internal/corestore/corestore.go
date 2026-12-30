// Package corestore holds the database handles, transactions, and the document tree that every
// other part of the store builds on.
package corestore

import (
	"database/sql"
	"sync"
	"sync/atomic"

	docsqlite "go.kenn.io/docbank/sqlite"
)

// Core is the part of the store that this package owns, on top of the areas it uses.
type Core struct {
	pdfAdded                WorkSignal
	scannedPDFAdded         WorkSignal
	textAdded               WorkSignal
	RenditionQueue          WorkSignal
	DB                      *sql.DB
	WriteDB                 *sql.DB
	writeRevision           atomic.Uint64
	PhotoSearchRevision     atomic.Uint64
	PhotoSearchCommits      atomic.Int32 // Commits in flight that can change a photo search.
	PhotoSearchMemo         PhotoSearchMemo
	PhotoSearchTest         *PhotoSearchTestHooks
	PostgresSchema          string // Empty for SQLite; PostgreSQL pools use this schema as their search path.
	PrimaryBound            bool
	Root                    int64
	Vault                   string
	PrimaryStoreID          string
	Driver                  docsqlite.Driver
	PhotoEvents             photoEventFeed
	TagTrashMemoMu          sync.Mutex
	TagTrashMemos           map[string]tagTrashMemo
	ActiveWriteTxs          sync.Map // *sql.Tx -> *WriteTxFlags, whether the active write installed PDF or text content.
	ActiveLexicalCollectors atomic.Int32
	LexicalCollectSeq       uint64 // Guarded by LexicalGenerationReaders.Mutex.
}
