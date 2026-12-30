package storetest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store"
)

func SeedWatchRebind(t *testing.T, s *store.Store, ref, name string) corestore.Node {
	t.Helper()
	run := MustIngestRun(t, s, "watch", "notes")
	node, err := s.IngestFileExact(t.Context(), run, s.RootID(), name,
		FakeHash("a1"), 5, "text/plain", ref, "")
	require.NoError(t, err)
	return node
}
