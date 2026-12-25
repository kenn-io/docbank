//go:build cgo && !windows

// Package mattn adapts github.com/mattn/go-sqlite3 to Docbank.
package mattn

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	vecext "github.com/asg017/sqlite-vec-go-bindings/cgo"
	sqlite3 "github.com/mattn/go-sqlite3"
	"go.kenn.io/kit/search/textmatch"

	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/sqlitetest"
	docsqlite "go.kenn.io/docbank/sqlite"
)

const driverName = "docbank-sqlite3-query-v1"

func init() {
	sql.Register(driverName, &sqlite3.SQLiteDriver{ConnectHook: func(conn *sqlite3.SQLiteConn) error {
		if err := conn.RegisterFunc("docbank_query_media_family_v1", query.ClassifyMedia, true); err != nil {
			return fmt.Errorf("register query media function: %w", err)
		}
		if err := conn.RegisterFunc("docbank_person_name_starts_with_word_v1", query.PersonNameStartsWithWord, true); err != nil {
			return fmt.Errorf("register person word-start function: %w", err)
		}
		if err := conn.RegisterFunc("docbank_photo_folder_v1", func(kind, desc, path string) any {
			if key, ok := query.PhotoFolderKey(kind, desc, path); ok {
				return key
			}
			return nil
		}, true); err != nil {
			return fmt.Errorf("register photo folder function: %w", err)
		}
		if err := conn.RegisterFunc("docbank_match_text_v1", func(value any) any {
			// SQL NULL stays NULL: a suggestion without tags has none to fold.
			if text, ok := value.(string); ok {
				return textmatch.Fold(text)
			}
			return nil
		}, true); err != nil {
			return fmt.Errorf("register text matching function: %w", err)
		}
		if err := conn.RegisterFunc("docbank_source_metadata_json_v1", docsqlite.SourceMetadataJSON, true); err != nil {
			return fmt.Errorf("register source metadata function: %w", err)
		}
		return nil
	}})
}

// prepareSQLiteOnce runs on the first Open through Driver.
var prepareSQLiteOnce = sync.OnceValue(func() error {
	// Registering an auto extension initializes SQLite, after which memory
	// statistics can no longer be turned off. So it comes second.
	if err := disableMemoryStatus(); err != nil {
		return err
	}
	// The vector index keeps sqlite-vec vec0 tables in the vault database, so
	// every vault connection needs the extension. Auto extensions are
	// process-wide: connections the application opens later also load it.
	vecext.Auto()
	return nil
})

// Driver is Docbank's CGO-backed SQLite implementation.
type Driver struct{}

func (Driver) Name() string { return "mattn/go-sqlite3" }

func (Driver) Open(path string, opts docsqlite.OpenOptions) (*sql.DB, error) {
	busy := opts.BusyTimeout
	switch {
	case busy == docsqlite.NoBusyWait:
		busy = 0
	case busy <= 0:
		busy = 5 * time.Second
	}
	query := url.Values{
		"_foreign_keys": {"on"},
		"_busy_timeout": {strconv.FormatInt(busy.Milliseconds(), 10)},
		// Reuse recurring ingest and API statements within each connection.
		"_stmt_cache_size": {"128"},
	}
	switch opts.Access {
	case docsqlite.Create:
		query.Set("mode", "rwc")
		query.Set("_journal_mode", "WAL")
	case docsqlite.ReadWriteExisting:
		query.Set("mode", "rw")
		query.Set("_journal_mode", "WAL")
	case docsqlite.ReadOnlyImmutable:
		query.Set("mode", "ro")
		query.Set("immutable", "1")
	default:
		return nil, fmt.Errorf("unsupported SQLite access mode %d", opts.Access)
	}
	if opts.Access != docsqlite.ReadOnlyImmutable {
		query.Set("_txlock", string(opts.TransactionMode))
		if sqlitetest.DisableSync.Load() {
			query.Set("_synchronous", "OFF")
		}
	}
	if err := prepareSQLiteOnce(); err != nil {
		return nil, err
	}
	return sql.Open(driverName, sqliteURI(path, query))
}

func sqliteURI(path string, query url.Values) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return (&url.URL{Scheme: "file", Path: p, RawQuery: query.Encode()}).String()
}

func (Driver) IsBusy(err error) bool {
	var sqliteErr sqlite3.Error
	return errors.As(err, &sqliteErr) && sqliteErr.Code == sqlite3.ErrBusy
}

func (Driver) IsUniqueViolation(err error) bool {
	var sqliteErr sqlite3.Error
	return errors.As(err, &sqliteErr) && sqliteErr.ExtendedCode == sqlite3.ErrConstraintUnique
}

var _ docsqlite.Driver = Driver{}
