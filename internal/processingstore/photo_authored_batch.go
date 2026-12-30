package processingstore

import (
	"context"
	"database/sql"
	"slices"

	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
)

// QueryInChunks runs prefix followed by an IN list of at most
// PhotoSelectionChunkSize IDs and a closing parenthesis, once per chunk.
func QueryInChunks[T any](ctx context.Context, q corestore.MetadataQuerier, prefix string, ids []T, scan func(*sql.Rows) error, args ...any) error {
	for chunk := range slices.Chunk(ids, PhotoSelectionChunkSize) {
		if err := corestore.QueryRows(ctx, q, prefix+corestore.NumberedPlaceholders(len(chunk), len(args))+`)`, append(slices.Clone(args), auditstore.AnyArgs(chunk)...), scan); err != nil {
			return err
		}
	}
	return nil
}
