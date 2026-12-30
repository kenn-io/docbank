package auditstore_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func TestAuditedTrashRecordsSubtreeAndRoundTrips(t *testing.T) {
	t.Parallel()
	s := newAuditedMoveStore(t)
	work := storetest.MustNodeAt(t, s, "/Projects/Work")
	child := storetest.MustNodeAt(t, s, "/Projects/Work/child.txt")
	projects := storetest.MustNodeAt(t, s, "/Projects")

	trashed, priorPath, err := s.Trash(t.Context(), work.ID, work.Revision)
	require.NoError(t, err)
	assert.Equal(t, "/Projects/Work", priorPath)
	assert.NotNil(t, trashed.TrashedAt)
	assert.Equal(t, work.Revision+1, trashed.Revision)
	trashedChild := storetest.MustNode(t, s, child.ID)
	assert.NotNil(t, trashedChild.TrashedAt)
	assert.Equal(t, child.Revision+1, trashedChild.Revision)
	updatedProjects := storetest.MustNode(t, s, projects.ID)
	assert.Equal(t, projects.Revision+1, updatedProjects.Revision)
	require.NoError(t, s.ValidateMetadata(t.Context()))

	var raw []byte
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT record_json FROM audit_records WHERE kind='path_effect_list'`,
	).Scan(&raw))
	effectList, err := audit.UnmarshalJSONRecord(raw)
	require.NoError(t, err)
	effects, err := audithistory.AuditRecordListField(effectList, "effects")
	require.NoError(t, err)
	require.Len(t, effects, 2)
	assert.Equal(t, uint64(work.ID), mustAuditUnsignedField(t, effects[0], "member_node_id"))
	assert.Equal(t, uint64(child.ID), mustAuditUnsignedField(t, effects[1], "member_node_id"))
	assertAuditPathState(t, effects[0], "old", "/Projects/Work", "live")
	assertAuditPathState(t, effects[0], "new", "@trash/known/Projects/Work", "trash")
	assertAuditPathState(t, effects[1], "old", "/Projects/Work/child.txt", "live")
	assertAuditPathState(
		t, effects[1], "new", "@trash/known/Projects/Work/child.txt", "trash",
	)

	_, restored := assertAuditMetadataRoundTrip(t, s)
	restoredTrash, err := restored.TrashedRoots(t.Context())
	require.NoError(t, err)
	var found bool
	for _, node := range restoredTrash {
		found = found || node.ID == work.ID
	}
	assert.True(t, found, "restored metadata should retain the audited trash root")
}

func TestAuditedTrashPathUsesSameTransaction(t *testing.T) {
	t.Parallel()
	s := newAuditedMoveStore(t)
	report := storetest.MustNodeAt(t, s, "/Projects/report.txt")

	trashed, priorPath, err := s.TrashPath(t.Context(), "/Projects/report.txt")
	require.NoError(t, err)
	assert.Equal(t, report.ID, trashed.ID)
	assert.Equal(t, "/Projects/report.txt", priorPath)
	assert.NotNil(t, trashed.TrashedAt)
	require.NoError(t, s.ValidateMetadata(t.Context()))
}

func TestAuditedRootScopeTrashRecordsRootParentTouch(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.SeedMetadataRoundTrip(t, s)
	empty := storetest.MustNodeAt(t, s, "/Empty")
	root := storetest.MustNode(t, s, s.RootID())
	storetest.SeedInitialAuditAuthority(t, s, s.RootID())

	trashed, priorPath, err := s.Trash(t.Context(), empty.ID, empty.Revision)
	require.NoError(t, err)
	assert.Equal(t, "/Empty", priorPath)
	assert.NotNil(t, trashed.TrashedAt)
	updatedRoot := storetest.MustNode(t, s, s.RootID())
	assert.Equal(t, root.Revision+1, updatedRoot.Revision)
	require.NoError(t, s.ValidateMetadata(t.Context()))
}

func TestAuditedTrashRefusesScopeBoundaryWitnessChange(t *testing.T) {
	t.Parallel()
	s := newAuditedMoveStore(t)
	projects := storetest.MustNodeAt(t, s, "/Projects")

	trashed, _, err := s.Trash(t.Context(), projects.ID, projects.Revision)
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
	assert.Zero(t, trashed)
	unchanged := storetest.MustNodeAt(t, s, "/Projects")
	assert.Equal(t, projects, unchanged)
}

func TestAuditedTrashRollsBackTreeAndHistory(t *testing.T) {
	t.Parallel()
	s := newAuditedMoveStore(t)
	work := storetest.MustNodeAt(t, s, "/Projects/Work")
	storetest.MustExec(t, s.DB, `CREATE TRIGGER reject_audit_trash_scope_advance
		BEFORE UPDATE ON audit_scopes BEGIN
		SELECT RAISE(ABORT, 'forced audit trash failure'); END`)

	trashed, _, err := s.Trash(t.Context(), work.ID, work.Revision)
	require.ErrorContains(t, err, "forced audit trash failure")
	assert.Zero(t, trashed)
	unchanged := storetest.MustNodeAt(t, s, "/Projects/Work/child.txt")
	assert.Equal(t, work.ID, *unchanged.ParentID)
	var sequence, records int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT operation_sequence_high_water FROM audit_authority),
		(SELECT COUNT(*) FROM audit_records)`).Scan(&sequence, &records))
	assert.Equal(t, int64(1), sequence)
	assert.Equal(t, int64(8), records)
	require.NoError(t, s.ValidateMetadata(t.Context()))
}

func TestAuditedTrashReplayRejectsOmittedDescendant(t *testing.T) {
	t.Parallel()
	s := newAuditedMoveStore(t)
	work := storetest.MustNodeAt(t, s, "/Projects/Work")
	child := storetest.MustNodeAt(t, s, "/Projects/Work/child.txt")
	storetest.MustTrash(t, s, work.ID, work.Revision)

	replay, records, authority, _ := loadAuditReplayFixture(t, s)
	mutations, err := audithistory.AuditRecordsBySequence(records["canonical_mutation"], authority.Sequence)
	require.NoError(t, err)
	mutation := mutations[2]
	digest, err := audithistory.AuditDigestField(mutation.Record, audithistory.AuditTopologyDeltaField)
	require.NoError(t, err)
	topologyRecords := audithistory.AuditRecordsByDigest(records[audithistory.AuditTopologyDeltaField])
	delta := topologyRecords[digest]
	changes, err := audithistory.AuditRecordListField(delta.Record, "changes")
	require.NoError(t, err)
	filtered := changes[:0]
	for _, change := range changes {
		if mustAuditUnsignedField(t, change, vaultrecord.MetadataNodeIDField) != uint64(child.ID) {
			filtered = append(filtered, change)
		}
	}
	delta.Record = mustReplaceAuditRecordField(
		t, delta.Record, "changes", audit.List(auditstore.AuditNestedValues(filtered)...),
	)
	topologyRecords[digest] = delta
	_, _, err = replay.ValidateNodeTrashTopology(
		mutation.Record, mustAuditOperationID(t, mutation.Record),
		topologyRecords, map[string]bool{},
	)
	require.ErrorContains(t, err, "complete live subtree")
}

func assertAuditPathState(
	t *testing.T, effect audit.Record, field, path, state string,
) {
	t.Helper()
	value, err := audithistory.AuditNestedField(effect, field)
	require.NoError(t, err)
	pathValue, err := audithistory.AuditField(value, "path")
	require.NoError(t, err)
	pathBytes, ok := pathValue.BytesValue()
	require.True(t, ok)
	assert.Equal(t, path, string(pathBytes))
	require.NoError(t, audithistory.RequireAuditText(value, "state", state))
}

func mustAuditOperationID(t *testing.T, record audit.Record) string {
	t.Helper()
	value, err := audithistory.AuditUUIDField(record, audithistory.AuditOperationIDField)
	require.NoError(t, err)
	return value
}
