package auditstore_test

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func TestAuditedInScopeMoveRecordsDescendantPathsAndRoundTrips(t *testing.T) {
	t.Parallel()
	s := newAuditedMoveStore(t)
	work := storetest.MustNodeAt(t, s, "/Projects/Work")
	child := storetest.MustNodeAt(t, s, "/Projects/Work/child.txt")
	archive := storetest.MustNodeAt(t, s, "/Projects/Archive")
	projects := storetest.MustNodeAt(t, s, "/Projects")

	moved, movedPath, err := s.Move(
		t.Context(), work.ID, archive.ID, "Renamed", work.Revision,
	)
	require.NoError(t, err)
	assert.Equal(t, "/Projects/Archive/Renamed", movedPath)
	assert.Equal(t, archive.ID, *moved.ParentID)
	assert.Equal(t, "Renamed", moved.Name)
	assert.Equal(t, work.Revision+1, moved.Revision)
	_, err = s.NodeByPath(t.Context(), "/Projects/Work")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	resolvedChild := storetest.MustNodeAt(t, s, "/Projects/Archive/Renamed/child.txt")
	assert.Equal(t, child.ID, resolvedChild.ID)
	assert.Equal(t, child.Revision, resolvedChild.Revision)
	updatedProjects := storetest.MustNode(t, s, projects.ID)
	updatedArchive := storetest.MustNode(t, s, archive.ID)
	assert.Equal(t, projects.Revision+1, updatedProjects.Revision)
	assert.Equal(t, archive.Revision+1, updatedArchive.Revision)

	var sequence, records int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT operation_sequence_high_water FROM audit_authority),
		(SELECT COUNT(*) FROM audit_records)`).Scan(&sequence, &records))
	assert.Equal(t, int64(2), sequence)
	assert.Equal(t, int64(15), records)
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

	_, restored := assertAuditMetadataRoundTrip(t, s)
	storetest.MustNodeAt(t, restored, "/Projects/Archive/Renamed/child.txt")
}

func TestAuditedInScopeRenameRecordsOnePathEffect(t *testing.T) {
	t.Parallel()
	s := newAuditedMoveStore(t)
	file := storetest.MustNodeAt(t, s, "/Projects/report.txt")
	parent := storetest.MustNodeAt(t, s, "/Projects")

	renamed := storetest.MustMove(t, s, file.ID, parent.ID, "renamed.txt", file.Revision)
	assert.Equal(t, "renamed.txt", renamed.Name)
	require.NoError(t, s.ValidateMetadata(t.Context()))
	var effects int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT json_array_length(
		json_extract(record_json, '$.fields.effects'))
		FROM audit_records WHERE kind='path_effect_list'`).Scan(&effects))
	assert.Equal(t, int64(1), effects)
}

func TestAuditedBatchMoveRecordsOneAtomicFinalTopology(t *testing.T) {
	t.Parallel()
	s := newAuditedMoveStore(t)
	report := storetest.MustNodeAt(t, s, "/Projects/report.txt")
	child := storetest.MustNodeAt(t, s, "/Projects/Work/child.txt")

	results, err := s.BatchMove(t.Context(), []store.BatchMoveRequest{
		{NodeID: report.ID, IfRevision: report.Revision, DestinationPath: "/Projects/Work/child.txt"},
		{NodeID: child.ID, IfRevision: child.Revision, DestinationPath: "/Projects/report.txt"},
	})
	require.NoError(t, err)
	require.Len(t, results, 2)
	assert.Equal(t, "/Projects/Work/child.txt", results[0].Path)
	assert.Equal(t, "/Projects/report.txt", results[1].Path)
	require.NoError(t, s.ValidateMetadata(t.Context()))

	var sequence, moveMutations int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT operation_sequence_high_water FROM audit_authority),
		(SELECT COUNT(*) FROM audit_records WHERE kind='canonical_mutation')`,
	).Scan(&sequence, &moveMutations))
	assert.Equal(t, int64(2), sequence)
	assert.Equal(t, int64(2), moveMutations, "the complete batch must add one canonical mutation")

	exported := storetest.ExportMetadata(t, s)
	restored := storetest.New(t)
	require.NoError(t, restored.ImportMetadata(t.Context(), bytes.NewReader(exported)))
	resolvedReport := storetest.MustNodeAt(t, restored, "/Projects/Work/child.txt")
	assert.Equal(t, report.ID, resolvedReport.ID)
	resolvedChild := storetest.MustNodeAt(t, restored, "/Projects/report.txt")
	assert.Equal(t, child.ID, resolvedChild.ID)
}

func TestAuditedRootScopeRenameHandlesRootTimestampTouch(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.SeedMetadataRoundTrip(t, s)
	empty := storetest.MustNodeAt(t, s, "/Empty")
	storetest.SeedInitialAuditAuthority(t, s, s.RootID())

	renamed := storetest.MustMove(t, s, empty.ID, s.RootID(), "RenamedEmpty", empty.Revision)
	assert.Equal(t, "RenamedEmpty", renamed.Name)
	require.NoError(t, s.ValidateMetadata(t.Context()))
	storetest.MustNodeAt(t, s, "/RenamedEmpty")
}

func TestAuditedMoveRejectsRetainedTrashOriginPathChange(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	projects := storetest.MustDir(t, s, s.RootID(), "Projects")
	file := storetest.MustFile(t, s, projects.ID, "old.txt", storetest.FakeHash("a723"), 9, "text/plain")
	storetest.MustTrash(t, s, file.ID, file.Revision)
	projects = storetest.MustNode(t, s, projects.ID)
	storetest.SeedInitialAuditAuthority(t, s, s.RootID())

	_, _, err := s.Move(
		t.Context(), projects.ID, s.RootID(), "RenamedProjects", projects.Revision,
	)
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
	require.ErrorContains(t, err, "trash-origin paths")
	storetest.MustNodeAt(t, s, "/Projects")
	var sequence int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT operation_sequence_high_water FROM audit_authority`,
	).Scan(&sequence))
	assert.Equal(t, int64(1), sequence)
}

func TestReplayedAuditTopologyRejectsImpossibleIntermediateState(t *testing.T) {
	t.Parallel()
	s := newAuditedMoveStore(t)
	topology, err := audithistory.CurrentAuditTopology(t.Context(), s.DB)
	require.NoError(t, err)
	report := storetest.MustNodeAt(t, s, "/Projects/report.txt")

	tests := map[string]struct {
		name    string
		message string
	}{
		"invalid canonical name": {name: "..", message: "invalid canonical name"},
		"live sibling collision": {name: "Archive", message: "same parent and name"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			candidate := append([]audit.Record(nil), topology...)
			for index, record := range candidate {
				if mustAuditUnsignedField(t, record, vaultrecord.MetadataNodeIDField) != uint64(report.ID) {
					continue
				}
				candidate[index] = mustReplaceAuditRecordField(
					t, record, "name", audit.Bytes([]byte(test.name)),
				)
			}
			err := audithistory.ValidateReplayedAuditTopology(candidate)
			require.ErrorContains(t, err, test.message)
		})
	}
}

func TestAuditedMoveRefusesMembershipAndWitnessBoundaryCrossings(t *testing.T) {
	t.Parallel()
	s := newAuditedMoveStore(t)
	report := storetest.MustNodeAt(t, s, "/Projects/report.txt")
	empty := storetest.MustNodeAt(t, s, "/Empty")

	_, _, err := s.Move(t.Context(), report.ID, empty.ID, report.Name, report.Revision)
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
	unchanged := storetest.MustNode(t, s, report.ID)
	assert.Equal(t, report, unchanged)

	outside := storetest.MustNodeAt(t, s, "/Empty/outside.txt")
	projects := storetest.MustNodeAt(t, s, "/Projects")
	movedOutside, _, err := s.Move(
		t.Context(), outside.ID, projects.ID, outside.Name, outside.Revision,
	)
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
	assert.Zero(t, movedOutside)
}

func TestAuditedMoveRollsBackTreeAndHistory(t *testing.T) {
	t.Parallel()
	s := newAuditedMoveStore(t)
	work := storetest.MustNodeAt(t, s, "/Projects/Work")
	archive := storetest.MustNodeAt(t, s, "/Projects/Archive")
	storetest.MustExec(t, s.DB, `CREATE TRIGGER reject_audit_move_scope_advance
		BEFORE UPDATE ON audit_scopes BEGIN
		SELECT RAISE(ABORT, 'forced audit move failure'); END`)

	moved, _, err := s.Move(t.Context(), work.ID, archive.ID, "failed", work.Revision)
	require.ErrorContains(t, err, "forced audit move failure")
	assert.Zero(t, moved)
	unchanged := storetest.MustNodeAt(t, s, "/Projects/Work/child.txt")
	assert.Equal(t, work.ID, *unchanged.ParentID)
	var sequence, records int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT operation_sequence_high_water FROM audit_authority),
		(SELECT COUNT(*) FROM audit_records)`).Scan(&sequence, &records))
	assert.Equal(t, int64(1), sequence)
	assert.Equal(t, int64(8), records)
}

func newAuditedMoveStore(t *testing.T) *store.Store {
	t.Helper()
	return newAuditedMoveStoreAt(t, "/Projects")
}

func newAuditedMoveStoreAt(t *testing.T, scopePath string) *store.Store {
	t.Helper()
	s := storetest.New(t)
	storetest.SeedMetadataRoundTrip(t, s)
	projects := storetest.MustNodeAt(t, s, "/Projects")
	archive := storetest.MustDir(t, s, projects.ID, "Archive")
	assert.NotZero(t, archive.ID)
	work := storetest.MustDir(t, s, projects.ID, "Work")
	storetest.MustFile(t, s, work.ID, "child.txt", storetest.FakeHash("a722"), 8, "text/plain")
	empty := storetest.MustNodeAt(t, s, "/Empty")
	storetest.MustFile(t, s, empty.ID, "outside.txt", storetest.FakeHash("a721"), 7, "text/plain")
	scope := storetest.MustNodeAt(t, s, scopePath)
	storetest.SeedInitialAuditAuthority(t, s, scope.ID)
	return s
}

func mustAuditUnsignedField(t *testing.T, record audit.Record, name string) uint64 {
	t.Helper()
	value, err := audithistory.AuditUnsignedField(record, name)
	require.NoError(t, err)
	return value
}

func TestAuditedBatchMoveRecordsDescendantPaths(t *testing.T) {
	t.Parallel()
	for _, moveChild := range []bool{false, true} {
		t.Run(fmt.Sprintf("moveChild=%t", moveChild), func(t *testing.T) {
			s := newAuditedMoveStore(t)
			work := storetest.MustNodeAt(t, s, "/Projects/Work")
			child := storetest.MustNodeAt(t, s, "/Projects/Work/child.txt")
			requests := []store.BatchMoveRequest{{SourcePath: "/Projects/Work", DestinationPath: "/Projects/Archive/Renamed"}}
			childPath := "/Projects/Archive/Renamed/child.txt"
			if moveChild {
				childPath = "/Projects/Archive/child.txt"
				requests = append(requests, store.BatchMoveRequest{SourcePath: "/Projects/Work/child.txt", DestinationPath: childPath})
			}
			_, err := s.BatchMove(t.Context(), requests)
			require.NoError(t, err)
			resolved := storetest.MustNodeAt(t, s, childPath)
			assert.Equal(t, child.ID, resolved.ID)
			var raw []byte
			require.NoError(t, s.DB.QueryRowContext(t.Context(),
				`SELECT record_json FROM audit_records WHERE kind='path_effect_list'`).Scan(&raw))
			effectList, err := audit.UnmarshalJSONRecord(raw)
			require.NoError(t, err)
			effects, err := audithistory.AuditRecordListField(effectList, "effects")
			require.NoError(t, err)
			require.Len(t, effects, 2)
			assert.Equal(t, uint64(work.ID), mustAuditUnsignedField(t, effects[0], "member_node_id"))
			assert.Equal(t, uint64(child.ID), mustAuditUnsignedField(t, effects[1], "member_node_id"))
			oldPath, err := audithistory.AuditNestedField(effects[1], "old")
			require.NoError(t, err)
			newPath, err := audithistory.AuditNestedField(effects[1], "new")
			require.NoError(t, err)
			oldBytes, ok := audithistory.AuditFieldBytes(oldPath, audithistory.AuditPathField)
			require.True(t, ok)
			assert.Equal(t, []byte("/Projects/Work/child.txt"), oldBytes)
			newBytes, ok := audithistory.AuditFieldBytes(newPath, audithistory.AuditPathField)
			require.True(t, ok)
			assert.Equal(t, []byte(childPath), newBytes)
			require.NoError(t, s.ValidateMetadata(t.Context()))
		})
	}
}

func TestAuditedBatchMoveRejectsLaterItemAboveTrashOrigin(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	first := storetest.MustDir(t, s, s.RootID(), "first")
	second := storetest.MustDir(t, s, s.RootID(), "second")
	file := storetest.MustFile(t, s, second.ID, "old.txt", storetest.FakeHash("a724"), 3, "text/plain")
	storetest.MustTrash(t, s, file.ID, file.Revision)
	storetest.SeedInitialAuditAuthority(t, s, s.RootID())

	_, err := s.BatchMove(ctx, []store.BatchMoveRequest{
		{SourcePath: "/first", DestinationPath: "/renamed-first"},
		{SourcePath: "/second", DestinationPath: "/renamed-second"},
	})
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
	require.ErrorContains(t, err, fmt.Sprintf("moving node %d would change retained trash-origin paths", second.ID))
	var sequence int64
	require.NoError(t, s.DB.QueryRowContext(ctx,
		`SELECT operation_sequence_high_water FROM audit_authority`).Scan(&sequence))
	assert.Equal(t, int64(1), sequence)
	unchanged := storetest.MustNodeAt(t, s, "/first")
	assert.Equal(t, first.ID, unchanged.ID)
	unchanged = storetest.MustNodeAt(t, s, "/second")
	assert.Equal(t, second.ID, unchanged.ID)
	require.NoError(t, s.ValidateMetadata(ctx))
}

func TestAuditTrashOriginTopologyMatchesFullReplay(t *testing.T) {
	t.Parallel()
	for _, rootScope := range []bool{false, true} {
		for _, state := range []string{"no trash", "known origin", "nested trash", "inherited bridge", "inherited trash", "unknown ancestor", "unknown origin", "outside scope"} {
			// Only root scopes enroll trash whose historical path ends at an unknown origin.
			if !rootScope && (state == "unknown origin" || state == "unknown ancestor") {
				continue
			}
			t.Run(fmt.Sprintf("root=%t/%s", rootScope, state), func(t *testing.T) {
				scopePath := "/Projects"
				if rootScope {
					scopePath = "/"
				}
				s := newAuditedMoveStoreAt(t, scopePath)
				ctx := t.Context()
				projects := storetest.MustNodeAt(t, s, "/Projects")
				var oldFileID int64
				require.NoError(t, s.DB.QueryRowContext(ctx,
					`SELECT id FROM nodes WHERE trash_parent=$1 AND trash_name='old.bin'`, projects.ID,
				).Scan(&oldFileID))
				_, _, err := s.Restore(ctx, oldFileID, corestore.UnconditionalRev)
				require.NoError(t, err)
				work := storetest.MustNodeAt(t, s, "/Projects/Work")
				child := storetest.MustNodeAt(t, s, "/Projects/Work/child.txt")
				empty := storetest.MustNodeAt(t, s, "/Empty")
				var innerID int64
				if state == "inherited bridge" {
					inner := storetest.MustDir(t, s, work.ID, "Inner")
					innerID = inner.ID
					storetest.MustMove(t, s, child.ID, inner.ID, child.Name, corestore.UnconditionalRev)
				}
				if state != "no trash" && state != "outside scope" && state != "inherited trash" {
					storetest.MustTrash(t, s, child.ID, corestore.UnconditionalRev)
				}
				if state == "nested trash" || state == "inherited bridge" || state == "inherited trash" || state == "unknown ancestor" {
					storetest.MustTrash(t, s, work.ID, corestore.UnconditionalRev)
				}

				tx, err := s.DB.BeginTx(ctx, nil)
				require.NoError(t, err)
				defer func() { require.NoError(t, tx.Rollback()) }()
				switch state {
				case "outside scope":
					outside, lookupErr := s.NodeByPathIn(ctx, tx, "/Empty/outside.txt")
					require.NoError(t, lookupErr)
					err = s.TrashNodeTx(ctx, tx, outside, corestore.NowRFC3339(), false)
				case "unknown origin":
					_, err = tx.ExecContext(ctx, `UPDATE nodes SET trash_parent=NULL WHERE id=$1`, child.ID)
				case "unknown ancestor":
					_, err = tx.ExecContext(ctx, `UPDATE nodes SET trash_parent=NULL WHERE id=$1`, work.ID)
				}
				require.NoError(t, err)
				full, err := audithistory.CurrentAuditTopology(ctx, tx)
				require.NoError(t, err)
				members, err := auditstore.AuditScopeMemberSetTx(ctx, tx, storetest.TestAuditScopeID)
				require.NoError(t, err)
				for _, record := range full {
					id := mustAuditUnsignedField(t, record, vaultrecord.MetadataNodeIDField)
					oldAffected, oldErr := audithistory.AuditMoveAffectsTrashOrigin(full, members, map[uint64]bool{id: true})
					answer, err := auditstore.AuditMoveAffectsTrashOriginTx(ctx, tx, storetest.TestAuditScopeID, int64(id))
					assert.Equal(t, oldAffected != 0, answer, "node %d", id)
					require.NoError(t, oldErr, "node %d", id)
					require.NoError(t, err)
					want := false
					switch state {
					case "known origin", "nested trash", "inherited bridge":
						want = id == uint64(work.ID) || id == uint64(projects.ID) || id == uint64(s.RootID()) || id == uint64(innerID)
					case "inherited trash":
						want = id == uint64(projects.ID) || id == uint64(s.RootID())
					case "unknown ancestor":
						want = id == uint64(work.ID)
					case "outside scope":
						want = rootScope && (id == uint64(empty.ID) || id == uint64(s.RootID()))
					}
					assert.Equal(t, want, answer, "node %d", id)
				}
			})
		}
	}
}

func checkAuditTrashOriginMove(t *testing.T, openStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := openStore(t)
	ctx := t.Context()
	projects := storetest.MustDir(t, s, s.RootID(), "Projects")
	work := storetest.MustDir(t, s, projects.ID, "Work")
	file := storetest.MustFile(t, s, work.ID, "child.txt", storetest.FakeHash("a1"), 8, "text/plain")
	sibling := storetest.MustFile(t, s, s.RootID(), "sibling.txt", storetest.FakeHash("b1"), 8, "text/plain")
	unrelated := storetest.MustDir(t, s, s.RootID(), "Unrelated")
	plan, err := s.PreviewInitialAudit(ctx, s.RootID(), "cli", nil)
	require.NoError(t, err)
	_, err = s.EnableInitialAudit(ctx, plan)
	require.NoError(t, err)
	storetest.MustTrash(t, s, file.ID, corestore.UnconditionalRev)
	_, _, err = s.Move(ctx, projects.ID, s.RootID(), "Renamed", corestore.UnconditionalRev)
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
	require.ErrorContains(t, err, "trash-origin paths")
	unchanged := storetest.MustNodeAt(t, s, "/Projects/Work")
	assert.Equal(t, work.ID, unchanged.ID)
	projects = storetest.MustNodeAt(t, s, "/Projects")
	var beforeNodes []corestore.Node
	for _, id := range []int64{s.RootID(), projects.ID, work.ID, file.ID, sibling.ID, unrelated.ID} {
		node := storetest.MustNode(t, s, id)
		beforeNodes = append(beforeNodes, node)
	}
	beforeStatus, err := s.AuditStatus(ctx, nil)
	require.NoError(t, err)
	beforeRecords, err := audithistory.LoadInitialAuditRecords(ctx, s.DB)
	require.NoError(t, err)
	var beforeTrashParent, afterTrashParent int64
	var beforeTrashName, afterTrashName string
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT trash_parent,trash_name FROM nodes WHERE id=$1`, file.ID).Scan(&beforeTrashParent, &beforeTrashName))
	_, err = s.BatchMove(ctx, []store.BatchMoveRequest{
		{NodeID: projects.ID, IfRevision: projects.Revision, DestinationPath: "/Renamed"},
	})
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
	require.ErrorContains(t, err, "trash-origin paths")
	for _, before := range beforeNodes {
		after := storetest.MustNode(t, s, before.ID)
		assert.Equal(t, before, after, "rejected batch move preserves node %d", before.ID)
	}
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT trash_parent,trash_name FROM nodes WHERE id=$1`, file.ID).Scan(&afterTrashParent, &afterTrashName))
	assert.Equal(t, beforeTrashParent, afterTrashParent)
	assert.Equal(t, beforeTrashName, afterTrashName)
	afterStatus, err := s.AuditStatus(ctx, nil)
	require.NoError(t, err)
	assert.Equal(t, beforeStatus, afterStatus)
	afterRecords, err := audithistory.LoadInitialAuditRecords(ctx, s.DB)
	require.NoError(t, err)
	require.Len(t, afterRecords, len(beforeRecords))
	for kind, group := range beforeRecords {
		assert.ElementsMatch(t, group, afterRecords[kind], kind)
	}
	if s.PostgresSchema == "" { // Batch-move staging uses SQLite SQL.
		results, err := s.BatchMove(ctx, []store.BatchMoveRequest{
			{NodeID: unrelated.ID, IfRevision: unrelated.Revision, DestinationPath: "/Moved"},
		})
		require.NoError(t, err)
		require.Len(t, results, 1)
		assert.Equal(t, "/Moved", results[0].Path)
	} else {
		_, path, err := s.Move(ctx, unrelated.ID, s.RootID(), "Moved", unrelated.Revision)
		require.NoError(t, err)
		assert.Equal(t, "/Moved", path)
	}
	movedFolder := storetest.MustNodeAt(t, s, "/Moved")
	assert.Equal(t, unrelated.ID, movedFolder.ID)
	moved, path, err := s.Move(ctx, sibling.ID, s.RootID(), "renamed.txt", corestore.UnconditionalRev)
	require.NoError(t, err)
	assert.Equal(t, sibling.ID, moved.ID)
	assert.Equal(t, "/renamed.txt", path)
}
