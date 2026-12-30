package storetest

import (
	"context"
	"database/sql"

	"go.kenn.io/docbank/internal/corestore"
)

type RecordingMetadataQuerier struct {
	Next    corestore.MetadataQuerier
	Queries []string
}

func (r *RecordingMetadataQuerier) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	r.Queries = append(r.Queries, query)
	return r.Next.QueryContext(ctx, query, args...)
}

func (r *RecordingMetadataQuerier) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	r.Queries = append(r.Queries, query)
	return r.Next.QueryRowContext(ctx, query, args...)
}
