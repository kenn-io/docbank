package querystore

import (
	"context"
	"errors"
	"fmt"

	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/query"
)

// CompileQuery previews one query against a consistent definition snapshot.
// It does not execute a search or select a lexical generation. Snapshot
// execution uses the package compiler with its own transaction-bound resolver.
func (s *Query) CompileQuery(ctx context.Context, value query.Query) (compiled photostore.CompiledQuery, retErr error) {
	conn, err := s.DB.Conn(ctx)
	if err != nil {
		return photostore.CompiledQuery{}, fmt.Errorf("acquiring query preview connection: %w", err)
	}
	active := false
	defer func() {
		if active {
			// Roll back even when ctx is canceled so the pooled connection is clean.
			_, err := conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
			retErr = errors.Join(retErr, err)
		}
		retErr = errors.Join(retErr, conn.Close())
	}()
	begin := "BEGIN DEFERRED"
	postgres := s.PostgresSchema != ""
	if postgres {
		begin = "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY"
	}
	if _, err := conn.ExecContext(ctx, begin); err != nil {
		return photostore.CompiledQuery{}, fmt.Errorf("starting query preview: %w", err)
	}
	active = true
	compiled, err = CompileQuery(ctx, value, QueryResolver{Q: conn, Postgres: postgres})
	if err != nil {
		return photostore.CompiledQuery{}, err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return photostore.CompiledQuery{}, fmt.Errorf("committing query preview: %w", err)
	}
	active = false
	return compiled, nil
}
