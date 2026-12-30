package storetest

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"go.kenn.io/docbank/internal/store"
)

func SeedPeopleVersion(t *testing.T, s *store.Store) (int64, string) {
	t.Helper()
	name := uuid.NewString()
	node := MustFile(t, s, s.RootID(), name+".txt", strings.Repeat("a", 64), 1, "text/plain")
	return node.ID, node.CurrentVersionID
}
