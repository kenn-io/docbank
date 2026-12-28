package store

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/corestore"
)

func TestInitializeAuditAuthorityCreatesValidatedClosedSet(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	seedMetadataRoundTrip(t, s)
	target := mustNodeAt(t, s, "/Projects")
	agentLabel := "archive-agent"

	result, err := s.initializeAuditAuthority(t.Context(), target.ID, "api", &agentLabel)
	require.NoError(t, err)
	require.NoError(t, corestore.ValidateUUIDv4(result.ScopeID))
	require.NoError(t, corestore.ValidateUUIDv4(result.OperationID))
	assert.Len(t, result.BaselineDigest, 64)
	assert.Equal(t, 3, result.MemberCount,
		"the project scope adopts its live descendants and retained origin trash")

	counts, err := audithistory.AuditAuthorityCounts(t.Context(), s.DB)
	require.NoError(t, err)
	assert.Equal(t, [5]int64{1, 1, 1, 3, 8}, counts)

	var raw string
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT record_json FROM audit_records WHERE kind='canonical_mutation'`,
	).Scan(&raw))
	mutation, err := audit.UnmarshalJSONRecord([]byte(raw))
	require.NoError(t, err)
	origin, err := audithistory.AuditTextField(mutation, audithistory.AuditOriginField)
	require.NoError(t, err)
	assert.Equal(t, "api", origin)
	label, err := audithistory.AuditField(mutation, "agent_label")
	require.NoError(t, err)
	labelText, ok := label.TextValue()
	require.True(t, ok)
	assert.Equal(t, agentLabel, labelText)

	_, err = s.initializeAuditAuthority(t.Context(), target.ID, "api", nil)
	require.ErrorContains(t, err, "already initialized")
}

func TestInitializeAuditAuthorityRollsBackPartialWrite(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	seedMetadataRoundTrip(t, s)
	target := mustNodeAt(t, s, "/Projects")
	mustExec(t, s.DB, `CREATE TRIGGER reject_audit_membership
		BEFORE INSERT ON audit_memberships BEGIN
		SELECT RAISE(ABORT, 'forced enrollment failure'); END`)

	_, err := s.initializeAuditAuthority(t.Context(), target.ID, "cli", nil)
	require.ErrorContains(t, err, "forced enrollment failure")
	counts, err := audithistory.AuditAuthorityCounts(t.Context(), s.DB)
	require.NoError(t, err)
	assert.Equal(t, [5]int64{}, counts)
}

func TestInitializeAuditAuthorityRejectsInvalidTargetsWithoutAuthority(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	seedMetadataRoundTrip(t, s)

	for _, targetNodeID := range []int64{10, 11, 999} {
		_, err := s.initializeAuditAuthority(t.Context(), targetNodeID, "cli", nil)
		require.ErrorContains(t, err, "must be a live directory")
	}
	counts, err := audithistory.AuditAuthorityCounts(t.Context(), s.DB)
	require.NoError(t, err)
	assert.Equal(t, [5]int64{}, counts)
}

func TestInitializeAuditAuthorityRejectsInvalidMetadataAndRollsBack(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	seedMetadataRoundTrip(t, s)
	target := mustNodeAt(t, s, "/Projects")
	mustExec(t, s.DB, `UPDATE sqlite_sequence SET seq=5 WHERE name='nodes'`)

	_, err := s.initializeAuditAuthority(t.Context(), target.ID, "cli", nil)
	require.ErrorContains(t, err, "node ID high-water mark 5 is below maximum node ID 12")
	counts, err := audithistory.AuditAuthorityCounts(t.Context(), s.DB)
	require.NoError(t, err)
	assert.Equal(t, [5]int64{}, counts)
}
