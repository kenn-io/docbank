//go:build cgo && !windows

package corestore

import (
	docsqlite "go.kenn.io/docbank/sqlite"
	"go.kenn.io/docbank/sqlite/mattn"
)

func defaultSQLiteDriver() docsqlite.Driver { return mattn.Driver{} }
