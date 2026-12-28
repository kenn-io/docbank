// Package modernc adapts modernc.org/sqlite to Docbank without CGO.
//
// Driver opens connections through a private modernc.org/sqlite Driver, so
// hooks and functions registered with modernc's package-level functions, such
// as RegisterConnectionHook, do not run on Docbank's connections.
package modernc

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/kit/search/textmatch"
	modernsqlite "modernc.org/sqlite"
	// The vector index keeps sqlite-vec vec0 tables in the vault database.
	// The package registers sqlite-vec as an auto extension, so it also loads
	// on the private Driver's connections.
	_ "modernc.org/sqlite/vec"

	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/sqlitetest"
	docsqlite "go.kenn.io/docbank/sqlite"
)

const driverName = "docbank-modernc-sqlite-v1"

func init() {
	// A private Driver keeps Docbank's SQL functions off connections other
	// code opens through modernc's process-wide "sqlite" registration.
	inner := &modernsqlite.Driver{}
	mustRegister(inner.RegisterFunction("docbank_person_name_starts_with_word_v1", &modernsqlite.FunctionImpl{
		NArgs: 2, Deterministic: true,
		// Length-aware text arguments preserve NUL; this predicate retains no input.
		VolatileArgs: true,
		Scalar: func(_ *modernsqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			name, nameOK := args[0].(string)
			prefix, prefixOK := args[1].(string)
			if !nameOK || !prefixOK {
				return nil, errors.New("person word-start matching requires text name and prefix")
			}
			return query.PersonNameStartsWithWord(name, prefix), nil
		},
	}))
	mustRegister(inner.RegisterDeterministicScalarFunction("docbank_query_media_family_v1", 2,
		func(_ *modernsqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			mediaType, mimeOK := args[0].(string)
			filename, nameOK := args[1].(string)
			if !mimeOK || !nameOK {
				return nil, errors.New("media family requires text MIME type and filename")
			}
			return query.ClassifyMedia(mediaType, filename), nil
		}))
	mustRegister(inner.RegisterDeterministicScalarFunction("docbank_photo_folder_v1", 3,
		func(_ *modernsqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			kind, kindOK := args[0].(string)
			desc, descOK := args[1].(string)
			path, pathOK := args[2].(string)
			if !kindOK || !descOK || !pathOK {
				return nil, errors.New("photo folder requires text source kind, description, and path")
			}
			if key, ok := query.PhotoFolderKey(kind, desc, path); ok {
				return key, nil
			}
			return nil, nil //nolint:nilnil // SQL NULL marks a photo with no folder.
		}))
	mustRegister(inner.RegisterDeterministicScalarFunction("docbank_match_text_v1", 1,
		func(_ *modernsqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			// SQL NULL stays NULL: a suggestion without tags has none to fold.
			if text, ok := args[0].(string); ok {
				return textmatch.Fold(text), nil
			}
			return nil, nil //nolint:nilnil // SQL NULL
		}))
	mustRegister(inner.RegisterDeterministicScalarFunction("docbank_source_metadata_json_v1", 3,
		func(_ *modernsqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			var encoded []byte
			switch value := args[0].(type) {
			case []byte:
				encoded = value
			case string:
				encoded = []byte(value)
			}
			contract, _ := args[1].(string)
			checksum, _ := args[2].(string)
			return docsqlite.SourceMetadataJSON(encoded, contract, checksum), nil
		}))
	sql.Register(driverName, cachingDriver{inner: inner})
}

func mustRegister(err error) {
	if err != nil {
		panic(err)
	}
}

const (
	sqliteBusy             = 5
	sqliteConstraintUnique = 2067
)

// Driver is Docbank's pure-Go SQLite implementation.
type Driver struct{}

func (Driver) Name() string { return "modernc.org/sqlite" }

func (Driver) Open(path string, opts docsqlite.OpenOptions) (*sql.DB, error) {
	busy := opts.BusyTimeout
	switch {
	case busy == docsqlite.NoBusyWait:
		busy = 0
	case busy <= 0:
		busy = 5 * time.Second
	}
	query := url.Values{
		"_pragma": {
			fmt.Sprintf("busy_timeout(%d)", busy.Milliseconds()),
			"foreign_keys(1)",
		},
	}
	switch opts.Access {
	case docsqlite.Create:
		query.Set("mode", "rwc")
		query.Add("_pragma", "journal_mode(WAL)")
	case docsqlite.ReadWriteExisting:
		query.Set("mode", "rw")
		query.Add("_pragma", "journal_mode(WAL)")
	case docsqlite.ReadOnlyImmutable:
		query.Set("mode", "ro")
		query.Set("immutable", "1")
	default:
		return nil, fmt.Errorf("unsupported SQLite access mode %d", opts.Access)
	}
	if opts.Access != docsqlite.ReadOnlyImmutable {
		query.Set("_txlock", string(opts.TransactionMode))
		if sqlitetest.DisableSync.Load() {
			query.Add("_pragma", "synchronous(OFF)")
		}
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
	code, ok := errorCode(err)
	return ok && code&0xff == sqliteBusy
}

func (Driver) IsUniqueViolation(err error) bool {
	code, ok := errorCode(err)
	return ok && code == sqliteConstraintUnique
}

func errorCode(err error) (int, bool) {
	var sqliteErr *modernsqlite.Error
	if !errors.As(err, &sqliteErr) {
		return 0, false
	}
	return sqliteErr.Code(), true
}

var _ docsqlite.Driver = Driver{}
