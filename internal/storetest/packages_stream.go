package storetest

import (
	"bytes"
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/querystore"
)

type MembershipCountingQuerier struct {
	corestore.MetadataQuerier

	Queries int
}

func (q *MembershipCountingQuerier) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	q.Queries++
	return q.MetadataQuerier.QueryContext(ctx, query, args...)
}

func (q *MembershipCountingQuerier) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	q.Queries++
	return q.MetadataQuerier.QueryRowContext(ctx, query, args...)
}

func StreamSnapshotMembers(tb testing.TB, members ...querystore.CollectionSnapshotMember) *bytes.Reader {
	tb.Helper()
	var lines bytes.Buffer
	for _, member := range members {
		encoded, err := canonical.Marshal(member)
		require.NoError(tb, err)
		lines.Write(encoded)
		lines.WriteByte('\n')
	}
	return bytes.NewReader(lines.Bytes())
}
