package store

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func TestAuditedRestoreRecordsSubtreeAndRoundTrips(t *testing.T) {
	t.Parallel()
	s := newAuditedMoveStore(t)
	work := mustNodeAt(t, s, "/Projects/Work")
	child := mustNodeAt(t, s, "/Projects/Work/child.txt")
	projects := mustNodeAt(t, s, "/Projects")
	trashed := mustTrash(t, s, work.ID, work.Revision)

	restored, restoredPath, err := s.Restore(t.Context(), trashed.ID, trashed.Revision)
	require.NoError(t, err)
	assert.Equal(t, "/Projects/Work", restoredPath)
	assert.Nil(t, restored.TrashedAt)
	assert.Equal(t, work.Revision+2, restored.Revision)
	restoredChild := mustNodeAt(t, s, "/Projects/Work/child.txt")
	assert.Equal(t, child.ID, restoredChild.ID)
	assert.Nil(t, restoredChild.TrashedAt)
	assert.Equal(t, child.Revision+2, restoredChild.Revision)
	updatedProjects := mustNode(t, s, projects.ID)
	assert.Equal(t, projects.Revision+2, updatedProjects.Revision)
	require.NoError(t, s.ValidateMetadata(t.Context()))

	effects := auditPathEffectsForSequence(t, s, 3)
	require.Len(t, effects, 2)
	assertAuditPathState(t, effects[0], "old", "@trash/known/Projects/Work", "trash")
	assertAuditPathState(t, effects[0], "new", "/Projects/Work", "live")
	assertAuditPathState(
		t, effects[1], "old", "@trash/known/Projects/Work/child.txt", "trash",
	)
	assertAuditPathState(t, effects[1], "new", "/Projects/Work/child.txt", "live")

	exported := exportMetadata(t, s)
	roundTrip := newTestStore(t)
	require.NoError(t, roundTrip.ImportMetadata(t.Context(), bytes.NewReader(exported)))
	restoredExport := exportMetadata(t, roundTrip)
	assert.Equal(t, exported, restoredExport)
	mustNodeAt(t, roundTrip, "/Projects/Work/child.txt")
}

func TestAuditedRestoreUsesCanonicalConflictSuffix(t *testing.T) {
	t.Parallel()
	s := newAuditedMoveStore(t)
	report := mustNodeAt(t, s, "/Projects/report.txt")
	projects := mustNodeAt(t, s, "/Projects")
	trashed := mustTrash(t, s, report.ID, report.Revision)
	replacement := mustFile(t, s, projects.ID, "report.txt", fakeHash("cafe"), 18, "text/plain")

	restored, _, err := s.Restore(t.Context(), trashed.ID, trashed.Revision)
	require.NoError(t, err)
	assert.Equal(t, "report (2).txt", restored.Name)
	stillReplacement := mustNodeAt(t, s, "/Projects/report.txt")
	assert.Equal(t, replacement.ID, stillReplacement.ID)
	resolved := mustNodeAt(t, s, "/Projects/report (2).txt")
	assert.Equal(t, report.ID, resolved.ID)
	require.NoError(t, s.ValidateMetadata(t.Context()))
}

func TestAuditedRestoreAllowsUnchangedRetainedTrashOriginPath(t *testing.T) {
	t.Parallel()
	s := newAuditedMoveStore(t)
	child := mustNodeAt(t, s, "/Projects/Work/child.txt")
	mustTrash(t, s, child.ID, child.Revision)
	work := mustNodeAt(t, s, "/Projects/Work")
	trashedWork := mustTrash(t, s, work.ID, work.Revision)

	restored, _, err := s.Restore(t.Context(), trashedWork.ID, trashedWork.Revision)
	require.NoError(t, err)
	assert.Equal(t, "/Projects/Work", mustNodePath(t, s, restored.ID))
	stillTrashed := mustNode(t, s, child.ID)
	assert.NotNil(t, stillTrashed.TrashedAt)
	require.NoError(t, s.ValidateMetadata(t.Context()))
}

func TestAuditedRestoreRejectsConflictThatRetargetsTrashOrigin(t *testing.T) {
	t.Parallel()
	s := newAuditedMoveStore(t)
	child := mustNodeAt(t, s, "/Projects/Work/child.txt")
	mustTrash(t, s, child.ID, child.Revision)
	work := mustNodeAt(t, s, "/Projects/Work")
	trashedWork := mustTrash(t, s, work.ID, work.Revision)
	projects := mustNodeAt(t, s, "/Projects")
	mustDir(t, s, projects.ID, "Work")

	restored, _, err := s.Restore(t.Context(), trashedWork.ID, trashedWork.Revision)
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
	require.ErrorContains(t, err, "retained trash-origin paths")
	assert.Zero(t, restored)
	stillTrashed := mustNode(t, s, work.ID)
	assert.NotNil(t, stillTrashed.TrashedAt)
	require.NoError(t, s.ValidateMetadata(t.Context()))
}

func TestAuditedRootScopeRestoreRecordsRootParentTouch(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	seedMetadataRoundTrip(t, s)
	empty := mustNodeAt(t, s, "/Empty")
	seedInitialAuditAuthority(t, s, s.RootID())
	trashed := mustTrash(t, s, empty.ID, empty.Revision)
	rootAfterTrash := mustNode(t, s, s.RootID())

	restored, _, err := s.Restore(t.Context(), trashed.ID, trashed.Revision)
	require.NoError(t, err)
	assert.Equal(t, "/Empty", mustNodePath(t, s, restored.ID))
	rootAfterRestore := mustNode(t, s, s.RootID())
	assert.Equal(t, rootAfterTrash.Revision+1, rootAfterRestore.Revision)
	require.NoError(t, s.ValidateMetadata(t.Context()))
}

func TestAuditedRestoreRefusesFallbackFromTrashedOrigin(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	empty := mustDir(t, s, s.RootID(), "Empty")
	file := mustFile(t, s, empty.ID, "file.txt", fakeHash("fa11bac"), 8, "text/plain")
	seedInitialAuditAuthority(t, s, s.RootID())
	trashedFile := mustTrash(t, s, file.ID, file.Revision)
	empty = mustNode(t, s, empty.ID)
	mustTrash(t, s, empty.ID, empty.Revision)

	restored, _, err := s.Restore(t.Context(), trashedFile.ID, trashedFile.Revision)
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
	assert.Zero(t, restored)
	stillTrashed := mustNode(t, s, file.ID)
	assert.NotNil(t, stillTrashed.TrashedAt)
}

func TestAuditedRestoreRollsBackTreeAndHistory(t *testing.T) {
	t.Parallel()
	s := newAuditedMoveStore(t)
	work := mustNodeAt(t, s, "/Projects/Work")
	trashed := mustTrash(t, s, work.ID, work.Revision)
	mustExec(t, s.DB, `CREATE TRIGGER reject_audit_restore_scope_advance
		BEFORE UPDATE ON audit_scopes BEGIN
		SELECT RAISE(ABORT, 'forced audit restore failure'); END`)

	restored, _, err := s.Restore(t.Context(), trashed.ID, trashed.Revision)
	require.ErrorContains(t, err, "forced audit restore failure")
	assert.Zero(t, restored)
	stillTrashed := mustNode(t, s, work.ID)
	assert.NotNil(t, stillTrashed.TrashedAt)
	_, err = s.NodeByPath(t.Context(), "/Projects/Work")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	var sequence int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT operation_sequence_high_water FROM audit_authority`,
	).Scan(&sequence))
	assert.Equal(t, int64(2), sequence)
	require.NoError(t, s.ValidateMetadata(t.Context()))
}

func TestAuditedRestoreReplayRejectsOmittedDescendant(t *testing.T) {
	t.Parallel()
	s := newAuditedMoveStore(t)
	work := mustNodeAt(t, s, "/Projects/Work")
	child := mustNodeAt(t, s, "/Projects/Work/child.txt")
	trashed := mustTrash(t, s, work.ID, work.Revision)
	_, _, err := s.Restore(t.Context(), trashed.ID, trashed.Revision)
	require.NoError(t, err)

	replay, records, authority, scope := loadAuditReplayFixture(t, s)
	mutations, err := audithistory.AuditRecordsBySequence(records["canonical_mutation"], authority.Sequence)
	require.NoError(t, err)
	allocations, err := audithistory.AuditRecordsBySequence(records["allocation_entry"], authority.Sequence)
	require.NoError(t, err)
	entries, err := auditScopeRecordsByCount(records["scope_chain_entry"], scope)
	require.NoError(t, err)
	topologyRecords := audithistory.AuditRecordsByDigest(records[audithistory.AuditTopologyDeltaField])
	pathEffectRecords := audithistory.AuditRecordsByDigest(records["path_effect_list"])
	eventRecords, err := audithistory.AuditEventRecordsByID(records[audithistory.AuditEventField])
	require.NoError(t, err)
	usedTopology := map[string]bool{}
	usedPathEffects := map[string]bool{}
	usedEvents := map[string]bool{}
	require.NoError(t, replay.ApplyNodeTrash(
		s.VaultID(), mutations[2], allocations[2], entries[2],
		topologyRecords, pathEffectRecords, eventRecords,
		usedTopology, usedPathEffects, usedEvents,
	))

	mutation := mutations[3]
	digest, err := audithistory.AuditDigestField(mutation.Record, audithistory.AuditTopologyDeltaField)
	require.NoError(t, err)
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
	_, _, err = replay.ValidateNodeRestoreTopology(
		mutation.Record, mustAuditOperationID(t, mutation.Record),
		topologyRecords, usedTopology,
	)
	require.ErrorContains(t, err, "complete trash subtree")
}

func TestAuditedRestoreReplayRejectsTrashSubtreeCycle(t *testing.T) {
	t.Parallel()
	s := newAuditedMoveStore(t)
	work := mustNodeAt(t, s, "/Projects/Work")
	child := mustNodeAt(t, s, "/Projects/Work/child.txt")
	mustTrash(t, s, work.ID, work.Revision)
	topology, err := audithistory.CurrentAuditTopology(t.Context(), s.DB)
	require.NoError(t, err)
	index := make(map[uint64]int, len(topology))
	for i, node := range topology {
		nodeID := mustAuditUnsignedField(t, node, vaultrecord.MetadataNodeIDField)
		index[nodeID] = i
	}
	rootID, childID := uint64(work.ID), uint64(child.ID)
	topology[index[rootID]] = mustReplaceAuditRecordField(
		t, topology[index[rootID]], audithistory.AuditParentIDField, audit.Unsigned(childID),
	)
	replay := audithistory.AuditedHistoryReplay{Topology: topology, TopologyIndex: index}

	_, err = replay.TrashedTopologySubtree(rootID)
	require.ErrorContains(t, err, "contains a cycle")
}

func auditPathEffectsForSequence(
	t *testing.T, s *Store, sequence int64,
) []audit.Record {
	t.Helper()
	records, err := audithistory.LoadInitialAuditRecords(t.Context(), s.DB)
	require.NoError(t, err)
	mutations, err := audithistory.AuditRecordsBySequence(records["canonical_mutation"], sequence)
	require.NoError(t, err)
	digest, err := audithistory.AuditDigestField(mutations[sequence].Record, "path_effect_digest")
	require.NoError(t, err)
	lists := audithistory.AuditRecordsByDigest(records["path_effect_list"])
	effects, err := audithistory.AuditRecordListField(lists[digest].Record, "effects")
	require.NoError(t, err)
	return effects
}

func mustNodePath(t *testing.T, s *Store, nodeID int64) string {
	t.Helper()
	path, err := s.Path(t.Context(), nodeID)
	require.NoError(t, err)
	return path
}
