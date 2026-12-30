package productionstore_test

import (
	"testing"

	"uuid"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkExportPreviewUsesFrozenReceiptsAndOwner(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	n := storetest.MustFile(t, s, s.RootID(), "synthetic.txt", storetest.FakeHash("ab"), 12, "text/plain")
	source, err := s.CreateExportSource(t.Context(), "owner", bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "explicit", Members: []bundle.Member{{NodeID: n.ID, VersionID: n.CurrentVersionID, SHA256: n.BlobHash, Size: n.Size}}}, nil)
	require.NoError(t, err)
	p, err := s.CreateExportPlan(t.Context(), "owner", bundle.PlanRequest{OperationID: uuid.New().String(), SourceID: source.ID, MemberHash: source.MemberHash, Roles: []bundle.RolePolicy{{Role: "original"}, {Role: "text", AllowUnavailable: true}, {Role: "pages", AllowUnavailable: true}}})
	require.NoError(t, err)
	storetest.MustReplace(t, s, n.ID, n.Revision, storetest.FakeHash("ac"), 99, "text/plain")
	preview, err := s.ExportPlanPreview(t.Context(), "owner", p.ID)
	require.NoError(t, err)
	require.Equal(t, p.Fingerprint, preview.Fingerprint)
	require.Equal(t, source.MemberHash, preview.MemberHash)
	require.Equal(t, 1, preview.Total)
	require.Equal(t, []bundle.RoleSummary{
		{Role: "original", AvailableMembers: 1, Files: 1, Bytes: 12},
		{Role: "text", UnavailableMembers: 1, UnavailableReason: "No eligible retained text in the frozen plan."},
		{Role: "pages", UnavailableMembers: 1, UnavailableReason: "No complete retained page recipe in the frozen plan."},
	}, preview.Roles)
	_, err = s.ExportPlanPreview(t.Context(), "other", p.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, err = s.ExportPlanPreview(t.Context(), "owner", "invalid")
	require.ErrorIs(t, err, bundle.ErrConflict)
	storetest.MustExec(t, s.DB, `UPDATE export_plans SET expires_at=$1 WHERE id=$2`, "2000-01-01T00:00:00Z", p.ID)
	_, err = s.ExportPlanPreview(t.Context(), "owner", p.ID)
	require.ErrorIs(t, err, bundle.ErrExpired)
}
