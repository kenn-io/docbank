package audithistory

import (
	"context"
	"database/sql"

	"go.kenn.io/docbank/internal/store/pgschema"
)

type metadataQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

const timestampLayout = pgschema.TimestampLayout
