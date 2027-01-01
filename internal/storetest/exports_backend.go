package storetest

import (
	"testing"
	"uuid"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/store"
)

func ExportPlanFixture(t *testing.T, s *store.Store, owner string) bundle.Plan {
	t.Helper()
	node := MustFile(t, s, s.RootID(), owner+".txt", FakeHash("e1"), 12, "text/plain")
	source, err := s.CreateExportSource(t.Context(), owner, bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "nodes", NodeIDs: []int64{node.ID}}, nil)
	require.NoError(t, err)
	plan, err := s.CreateExportPlan(t.Context(), owner, bundle.PlanRequest{OperationID: uuid.New().String(), SourceID: source.ID, MemberHash: source.MemberHash,
		Roles: []bundle.RolePolicy{{Role: "original"}, {Role: "text", AllowUnavailable: true}}})
	require.NoError(t, err)
	return plan
}
