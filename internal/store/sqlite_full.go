package store

import (
	"errors"

	modernsqlite "modernc.org/sqlite"
)

func sqliteFull(err error) bool {
	const sqliteFullCode = 13
	var sqliteErr *modernsqlite.Error
	return errors.As(err, &sqliteErr) && sqliteErr.Code()&0xff == sqliteFullCode || mattnSQLiteFull(err)
}
