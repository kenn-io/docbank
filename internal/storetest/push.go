package storetest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store"
)

func TestRunID(t *testing.T) string {
	t.Helper()
	id, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	return id
}

func RequireNodeByID(t *testing.T, s *store.Store, id int64) corestore.Node {
	t.Helper()
	node := MustNode(t, s, id)
	return node
}
