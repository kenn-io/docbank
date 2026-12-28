package auditstore_test

import (
	"bytes"
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func TestAuditEnrollmentPreviewEnablesExactReviewedAuthority(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.SeedMetadataRoundTrip(t, s)
	before := storetest.ExportMetadata(t, s)
	target := storetest.MustNodeAt(t, s, "/Projects")

	plan, err := s.PreviewInitialAudit(t.Context(), target.ID, "api", nil)
	require.NoError(t, err)
	preview := plan.Preview()
	assert.Equal(t, s.VaultID(), preview.VaultID)
	assert.Equal(t, target.ID, preview.TargetNodeID)
	assert.Equal(t, "/Projects", preview.TargetPath)
	assert.Equal(t, 3, preview.MemberCount)
	assert.Equal(t, 1, preview.DirectoryCount)
	assert.Equal(t, 2, preview.FileCount)
	assert.Positive(t, preview.VersionCount)
	assert.Positive(t, preview.LogicalVersionBytes)
	assert.Positive(t, preview.UniqueBlobs)
	assert.Positive(t, preview.UniqueBlobBytes)
	assert.Positive(t, preview.VaultTopologyNodes)
	assert.Positive(t, preview.AuthorityJSONBytes)
	require.NoError(t, corestore.ValidateUUIDv4(preview.ScopeID))
	require.NoError(t, corestore.ValidateUUIDv4(preview.OperationID))
	assert.Len(t, preview.BaselineDigest, 64)
	counts, err := audithistory.AuditAuthorityCounts(t.Context(), s.DB)
	require.NoError(t, err)
	assert.Equal(t, [5]int64{}, counts, "preview must not install authority")

	status, err := s.EnableInitialAudit(t.Context(), plan)
	require.NoError(t, err)
	assert.True(t, status.Enabled)
	assert.Equal(t, s.VaultID(), status.VaultID)
	assert.Equal(t, int64(1), status.OperationSequenceHighWater)
	assert.Equal(t, int64(1), status.AllocationEntryCount)
	require.Len(t, status.Scopes, 1)
	assert.Equal(t, preview.ScopeID, status.Scopes[0].ID)
	assert.Equal(t, preview.OperationID, status.Scopes[0].EnableOperationID)
	assert.Equal(t, preview.BaselineDigest, status.Scopes[0].BaselineDigest)
	assert.Equal(t, preview.MemberCount, status.Scopes[0].MemberCount)
	assert.Equal(t, preview.TargetPath, status.Scopes[0].TargetPath)
	require.NoError(t, s.ValidateMetadata(t.Context()))
	after := storetest.ExportMetadata(t, s)
	require.Greater(t, len(after), len(before))
	assert.Equal(t, int64(len(after)-len(before)), preview.AuthorityJSONBytes,
		"preview must count the exact metadata-v1 audit JSONL growth")
	assertAuditMetadataRoundTrip(t, s)
}

func TestAdditionalAuditScopeCapacityMatchesEvidenceBound(t *testing.T) {
	t.Parallel()
	require.NoError(t, auditstore.RequireAdditionalAuditScopeCapacity(audithistory.MaxAuditEvidenceScopes-1))
	for _, count := range []int64{audithistory.MaxAuditEvidenceScopes, audithistory.MaxAuditEvidenceScopes + 1} {
		err := auditstore.RequireAdditionalAuditScopeCapacity(count)
		require.ErrorIs(t, err, vaultrecord.ErrAuditScopeLimit)
	}
}

func TestAuditEnrollmentPreviewRejectsChangedVaultState(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.SeedMetadataRoundTrip(t, s)
	target := storetest.MustNodeAt(t, s, "/Projects")
	plan, err := s.PreviewInitialAudit(t.Context(), target.ID, "api", nil)
	require.NoError(t, err)

	storetest.MustDir(t, s, s.RootID(), "Changed after preview")
	_, err = s.EnableInitialAudit(t.Context(), plan)
	require.ErrorIs(t, err, corestore.ErrAuditPreviewStale)
	counts, err := audithistory.AuditAuthorityCounts(t.Context(), s.DB)
	require.NoError(t, err)
	assert.Equal(t, [5]int64{}, counts)
}

func TestAuditEnrollmentPreviewRejectsTrashedOrDeletedTargetAsStale(t *testing.T) {
	t.Parallel()
	for _, hardDelete := range []bool{false, true} {
		name := "trashed"
		if hardDelete {
			name = "deleted"
		}
		t.Run(name, func(t *testing.T) {
			s := storetest.New(t)
			storetest.SeedMetadataRoundTrip(t, s)
			target := storetest.MustNodeAt(t, s, "/Projects")
			plan, err := s.PreviewInitialAudit(t.Context(), target.ID, "api", nil)
			require.NoError(t, err)

			storetest.MustTrash(t, s, target.ID, target.Revision)
			if hardDelete {
				_, err = s.TrashEmpty(t.Context(), 0, true)
				require.NoError(t, err)
			}
			_, err = s.EnableInitialAudit(t.Context(), plan)
			require.ErrorIs(t, err, corestore.ErrAuditPreviewStale)
			counts, err := audithistory.AuditAuthorityCounts(t.Context(), s.DB)
			require.NoError(t, err)
			assert.Equal(t, [5]int64{}, counts)
		})
	}
}

func TestAuditEnrollmentPreviewIsVaultBoundAndRejectsOverlap(t *testing.T) {
	t.Parallel()
	first := storetest.New(t)
	storetest.SeedMetadataRoundTrip(t, first)
	target := storetest.MustNodeAt(t, first, "/Projects")
	plan, err := first.PreviewInitialAudit(t.Context(), target.ID, "api", nil)
	require.NoError(t, err)

	second := storetest.New(t)
	_, err = second.EnableInitialAudit(t.Context(), plan)
	require.ErrorIs(t, err, corestore.ErrAuditPreviewStale)

	_, err = first.EnableInitialAudit(t.Context(), plan)
	require.NoError(t, err)
	_, err = first.PreviewInitialAudit(t.Context(), target.ID, "api", nil)
	require.ErrorIs(t, err, corestore.ErrAuditScopeOverlap)
	_, err = first.EnableInitialAudit(t.Context(), plan)
	require.ErrorIs(t, err, corestore.ErrAuditAlreadyEnabled)
}

func TestAuditEnrollmentAddsDisjointScopeAndRoundTrips(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.SeedMetadataRoundTrip(t, s)

	projects := storetest.MustNodeAt(t, s, "/Projects")
	first, err := s.PreviewInitialAudit(t.Context(), projects.ID, "api", nil)
	require.NoError(t, err)
	_, err = s.EnableInitialAudit(t.Context(), first)
	require.NoError(t, err)

	empty := storetest.MustNodeAt(t, s, "/Empty")
	before := storetest.ExportMetadata(t, s)
	second, err := s.PreviewInitialAudit(t.Context(), empty.ID, "api", nil)
	require.NoError(t, err)
	preview := second.Preview()
	assert.False(t, preview.InitialAuthority)
	assert.Zero(t, preview.VaultTopologyNodes)
	assert.Zero(t, preview.VaultAttachmentRecords)
	assert.Equal(t, 1, preview.MemberCount)

	status, err := s.EnableInitialAudit(t.Context(), second)
	require.NoError(t, err)
	assert.Equal(t, preview.ScopeID, status.EnabledScopeID)
	assert.Equal(t, int64(2), status.OperationSequenceHighWater)
	require.Len(t, status.Scopes, 2)
	after := storetest.ExportMetadata(t, s)
	assert.Equal(t, int64(len(after)-len(before)), preview.AuthorityJSONBytes)

	storetest.MustDir(t, s, projects.ID, "first-scope-child")
	storetest.MustDir(t, s, empty.ID, "second-scope-child")
	require.NoError(t, s.ValidateMetadata(t.Context()))
	assertAuditMetadataRoundTrip(t, s)

	incomplete := removeAuditScopeByID(t, after, preview.ScopeID)
	restored := storetest.New(t)
	err = restored.ImportMetadata(t.Context(), bytes.NewReader(incomplete))
	require.Error(t, err)
	var auditRecords int
	require.NoError(t, restored.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM audit_records`).Scan(&auditRecords))
	assert.Zero(t, auditRecords, "invalid multi-scope import must roll back")
}

func removeAuditScopeByID(t *testing.T, input []byte, scopeID string) []byte {
	t.Helper()
	lines := bytes.Split(bytes.TrimSpace(input), []byte{'\n'})
	for index, line := range lines {
		var scope auditstore.MetadataAuditScope
		require.NoError(t, json.Unmarshal(line, &scope))
		if scope.Type == auditstore.MetadataAuditScopeType && scope.ScopeID == scopeID {
			lines = append(lines[:index], lines[index+1:]...)
			return append(bytes.Join(lines, []byte{'\n'}), '\n')
		}
	}
	require.FailNow(t, "audit scope not found", scopeID)
	return nil
}

func TestAuditStatusExplainsDormantAndProtectedNodes(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.SeedMetadataRoundTrip(t, s)
	report := storetest.MustNodeAt(t, s, "/Projects/report.txt")

	status, err := s.AuditStatus(t.Context(), &report.ID)
	require.NoError(t, err)
	assert.False(t, status.Enabled)
	require.NotNil(t, status.Membership)
	assert.False(t, status.Membership.Protected)
	assert.Equal(t, "/Projects/report.txt", status.Membership.Path)

	projects := storetest.MustNodeAt(t, s, "/Projects")
	plan, err := s.PreviewInitialAudit(t.Context(), projects.ID, "api", nil)
	require.NoError(t, err)
	_, err = s.EnableInitialAudit(t.Context(), plan)
	require.NoError(t, err)
	status, err = s.AuditStatus(t.Context(), &report.ID)
	require.NoError(t, err)
	require.NotNil(t, status.Membership)
	assert.True(t, status.Membership.Protected)
	assert.Equal(t, []string{plan.Preview().ScopeID}, status.Membership.ScopeIDs)
	assert.Equal(t, []string{plan.Preview().BaselineDigest}, status.Membership.BaselineDigests)

	missing := int64(99999)
	_, err = s.AuditStatus(t.Context(), &missing)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}
