package corestore

import (
	"context"
	"database/sql"
)

// QueryRows runs query and calls scan once per result row.
func QueryRows(ctx context.Context, q MetadataQuerier, query string, args []any, scan func(*sql.Rows) error) error {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}
