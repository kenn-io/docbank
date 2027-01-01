package auditstore_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/storetest"
)

func TestVerifyAuditReturnsReplayedEvidenceAndProtectedBlobs(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.SeedMetadataRoundTrip(t, s)

	dormant, err := s.VerifyAudit(t.Context(), nil)
	require.NoError(t, err)
	assert.False(t, dormant.Evidence.Enabled)
	assert.Empty(t, dormant.ProtectedBlobs)
	assert.Zero(t, dormant.ProtectedBytes)

	projects := storetest.MustNodeAt(t, s, "/Projects")
	plan, err := s.PreviewInitialAudit(t.Context(), projects.ID, "api", nil)
	require.NoError(t, err)
	enabled, err := s.EnableInitialAudit(t.Context(), plan)
	require.NoError(t, err)

	verified, err := s.VerifyAudit(t.Context(), nil)
	require.NoError(t, err)
	assert.True(t, verified.Evidence.Enabled)
	assert.Equal(t, enabled.VaultID, verified.Evidence.VaultID)
	assert.Equal(t, enabled.LineageID, verified.Evidence.LineageID)
	assert.Equal(t, enabled.OperationSequenceHighWater,
		verified.Evidence.OperationSequenceHighWater)
	assert.Equal(t, enabled.AllocationEntryCount, verified.Evidence.AllocationEntryCount)
	assert.Equal(t, enabled.AllocationHead, verified.Evidence.AllocationHead)
	require.Len(t, verified.Evidence.Scopes, 1)
	assert.Equal(t, enabled.Scopes[0].ID, verified.Evidence.Scopes[0].ID)
	assert.Equal(t, enabled.Scopes[0].EntryCount, verified.Evidence.Scopes[0].EntryCount)
	assert.Equal(t, enabled.Scopes[0].ChainHead, verified.Evidence.Scopes[0].ChainHead)
	assert.Equal(t, []auditstore.BlobInfo{
		{Hash: storetest.MetadataHashCurrent, Size: 12},
		{Hash: storetest.MetadataHashTrashed, Size: 5},
		{Hash: storetest.MetadataHashVersion, Size: 9},
	}, verified.ProtectedBlobs)
	assert.Equal(t, int64(26), verified.ProtectedBytes)
}

func TestVerifyAuditRejectsAuthorityThatDoesNotMatchReplay(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.AuditProjects(t, s)

	storetest.MustExec(t, s.DB, `UPDATE audit_scopes SET chain_head=(
		SELECT digest FROM audit_records WHERE kind='enrollment_baseline' LIMIT 1
	)`)
	_, err := s.VerifyAudit(t.Context(), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "audit scope authority does not match replayed history")
}

func TestVerifyAuditProvesRecordedEvidenceIsAnExactPrefix(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	projects := storetest.AuditProjects(t, s)

	recorded, err := s.VerifyAudit(t.Context(), nil)
	require.NoError(t, err)
	storetest.MustDir(t, s, projects.ID, "Later")

	current, err := s.VerifyAudit(t.Context(), &recorded.Evidence)
	require.NoError(t, err)
	require.NotNil(t, current.EvidenceCheck)
	assert.True(t, current.EvidenceCheck.Extends)
	assert.Empty(t, current.EvidenceCheck.Problems)
	assert.Greater(t, current.Evidence.AllocationEntryCount,
		recorded.Evidence.AllocationEntryCount)
	assert.Greater(t, current.Evidence.Scopes[0].EntryCount,
		recorded.Evidence.Scopes[0].EntryCount)
}

func TestVerifyAuditReportsExpectedEvidenceDivergence(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.AuditProjects(t, s)

	recorded, err := s.VerifyAudit(t.Context(), nil)
	require.NoError(t, err)
	recorded.Evidence.AllocationHead = storetest.FakeHash("deadbeef")
	recorded.Evidence.Scopes[0].ChainHead = storetest.FakeHash("cafebabe")
	verification, err := s.VerifyAudit(t.Context(), &recorded.Evidence)
	require.NoError(t, err)
	require.NotNil(t, verification.EvidenceCheck)
	assert.False(t, verification.EvidenceCheck.Extends)
	require.Len(t, verification.EvidenceCheck.Problems, 2)
	assert.Equal(t, "allocation_diverged", verification.EvidenceCheck.Problems[0].Code)
	assert.Equal(t, "scope_diverged", verification.EvidenceCheck.Problems[1].Code)
	assert.Equal(t, recorded.Evidence.Scopes[0].ID,
		verification.EvidenceCheck.Problems[1].ScopeID)
}

func TestVerifyAuditRejectsMalformedExpectedEvidence(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)

	_, err := s.VerifyAudit(t.Context(), &auditstore.AuditEvidence{})
	require.ErrorContains(t, err, "invalid expected audit evidence")
}
