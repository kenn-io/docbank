package store_test

import (
	"bytes"
	"database/sql"
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func TestRebindWatchedSourcePreservesHistoryAndAdoptsAtCurrentRef(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	node := storetest.SeedWatchRebind(t, s, "draft.md", "draft.md")
	edited, _ := storetest.MustReplace(t, s, node.ID, node.Revision, storetest.FakeHash("b2"), 6, "text/plain")
	rebound, err := s.RebindWatchedSource(ctx, "notes", "draft.md", "notes/final.md", node.ID)
	require.NoError(t, err)
	assert.Equal(t, edited, rebound)
	retry, err := s.RebindWatchedSource(ctx, "notes", "draft.md", "notes/final.md", node.ID)
	require.NoError(t, err)
	assert.Equal(t, edited, retry)
	cursors, err := s.PushCursors(ctx, "notes", "", 10)
	require.NoError(t, err)
	require.Len(t, cursors, 1)
	assert.Equal(t, "notes/final.md", cursors[0].Ref)
	assert.Equal(t, node.ID, cursors[0].NodeID)
	assert.Equal(t, storetest.FakeHash("a1"), cursors[0].Hash)
	var original string
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT original_path FROM provenance WHERE node_id=?`, node.ID).Scan(&original))
	assert.Equal(t, "draft.md", original)
	snapshot := storetest.ExportMetadata(t, s)
	restored := storetest.RestoreMetadata(t, snapshot)
	require.NoError(t, restored.ValidateMetadata(ctx))
	restoredCursors, err := restored.PushCursors(ctx, "notes", "", 10)
	require.NoError(t, err)
	require.Equal(t, cursors, restoredCursors)
	after := storetest.RequireNodeByID(t, restored, node.ID)
	assert.Equal(t, edited.CurrentVersionID, after.CurrentVersionID)
	_, total, err := restored.ContentVersions(ctx, node.ID, 10, 0)
	require.NoError(t, err)
	assert.Equal(t, 2, total)
	_, outcome, err := restored.AcceptPush(ctx, photostore.PushSource{Name: "notes", Ref: "notes/final.md"},
		store.PushContent{RunID: storetest.TestRunID(t), ParentPath: "/", Name: "final.md", Hash: storetest.FakeHash("a1"), Size: 5, MIMEType: "text/plain"})
	require.NoError(t, err)
	assert.Equal(t, "skipped", outcome)
	adopted := requirePushCursor(t, restored, photostore.PushSource{Name: "notes", Ref: "notes/final.md"})
	assert.Equal(t, node.ID, adopted.NodeID)
}

func TestRebindWatchedSourceRejectsOwnersAndDestinationConflicts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *store.Store, corestore.Node)
		retry bool
	}{
		{"watch destination", func(t *testing.T, s *store.Store, _ corestore.Node) {
			t.Helper()
			storetest.SeedWatchRebind(t, s, "notes/final.md", "other.md")
		}, false},
		{"push owns node", func(t *testing.T, s *store.Store, node corestore.Node) {
			t.Helper()
			_, _, err := s.AcceptPush(t.Context(), photostore.PushSource{Name: "notes", Ref: "draft.md"},
				store.PushContent{RunID: storetest.TestRunID(t), ParentPath: "/", Name: "draft.md", Hash: storetest.FakeHash("b2"), Size: 6, MIMEType: "text/plain"})
			require.NoError(t, err)
		}, false},
		{"push destination key", func(t *testing.T, s *store.Store, _ corestore.Node) {
			t.Helper()
			_, _, err := s.AcceptPush(t.Context(), photostore.PushSource{Name: "notes", Ref: "notes/final.md"},
				store.PushContent{RunID: storetest.TestRunID(t), ParentPath: "/", Name: "pushed.md", Hash: storetest.FakeHash("c3"), Size: 7, MIMEType: "text/plain"})
			require.NoError(t, err)
		}, false},
		{"push destination key on retry", func(t *testing.T, s *store.Store, node corestore.Node) {
			t.Helper()
			_, err := s.RebindWatchedSource(t.Context(), "notes", "draft.md", "notes/final.md", node.ID)
			require.NoError(t, err)
			_, _, err = s.AcceptPush(t.Context(), photostore.PushSource{Name: "notes", Ref: "other.md"},
				store.PushContent{RunID: storetest.TestRunID(t), ParentPath: "/", Name: "pushed.md", Hash: storetest.FakeHash("c3"), Size: 7, MIMEType: "text/plain"})
			require.NoError(t, err)
			storetest.MustExec(t, s.DB, `UPDATE push_sources SET source_ref='notes/final.md' WHERE push_name='notes' AND source_ref='other.md'`)
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := storetest.New(t)
			node := storetest.SeedWatchRebind(t, s, "draft.md", "draft.md")
			tc.setup(t, s, node)
			_, err := s.RebindWatchedSource(t.Context(), "notes", "draft.md", "notes/final.md", node.ID)
			require.Error(t, err)
			cursors, err := s.PushCursors(t.Context(), "notes", "", 10)
			require.NoError(t, err)
			if !tc.retry {
				assert.Equal(t, "draft.md", cursors[0].Ref)
			}
			if tc.name == "push destination key" || tc.name == "push destination key on retry" {
				var pushedID int64
				for _, cursor := range cursors {
					if cursor.Ref == "notes/final.md" {
						pushedID = cursor.NodeID
					}
				}
				require.NotZero(t, pushedID)
				assert.NotEqual(t, node.ID, pushedID)
				selected, outcome, err := s.AcceptPush(t.Context(), photostore.PushSource{Name: "notes", Ref: "notes/final.md"},
					store.PushContent{RunID: storetest.TestRunID(t), ParentPath: "/", Name: "pushed.md",
						Hash: storetest.FakeHash("c3"), Size: 7, MIMEType: "text/plain"})
				require.NoError(t, err)
				assert.Equal(t, "skipped", outcome)
				assert.Equal(t, pushedID, selected.ID)
			}
			assert.Equal(t, node.ID, storetest.RequireNodeByID(t, s, node.ID).ID)
		})
	}
}

func TestReboundWatchPathReuseAndBackupRemainValid(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	storetest.SeedInitialAuditAuthority(t, s, s.RootID())
	original := storetest.SeedWatchRebind(t, s, "draft.md", "draft.md")
	manual, _ := storetest.MustReplace(t, s, original.ID, original.Revision, storetest.FakeHash("b2"), 6, "text/plain")
	_, err := s.RebindWatchedSource(ctx, "notes", "draft.md", "notes/final.md", original.ID)
	require.NoError(t, err)
	parent, err := s.MkdirAll(ctx, "/organized")
	require.NoError(t, err)
	storetest.MustMove(t, s, original.ID, parent.ID, "moved.md", corestore.UnconditionalRev)
	reused := storetest.SeedWatchRebind(t, s, "draft.md", "draft.md")
	assert.NotEqual(t, original.ID, reused.ID)
	updated, _, _, err := s.SyncWatchedContent(ctx, "notes", "draft.md", storetest.FakeHash("c3"), 7, "text/plain", true)
	require.NoError(t, err)
	require.NoError(t, s.ValidateMetadata(ctx))
	exported := storetest.ExportMetadata(t, s)
	snapshot, err := s.BeginMetadataSnapshot(ctx)
	require.NoError(t, err)
	defer func() { require.NoError(t, snapshot.Close()) }()
	var backup bytes.Buffer
	require.NoError(t, snapshot.ExportBackup(ctx, &backup))
	for _, data := range [][]byte{exported, backup.Bytes()} {
		restored := storetest.RestoreMetadata(t, data)
		require.NoError(t, restored.ValidateMetadata(ctx))
		pending, err := restored.PendingWatchImports(ctx, "notes")
		require.NoError(t, err)
		require.Len(t, pending, 1)
		assert.Equal(t, updated.CurrentVersionID, pending[0].CurrentVersionID)
		cursors, err := restored.PushCursors(ctx, "notes", "", 10)
		require.NoError(t, err)
		require.Len(t, cursors, 2)
		assert.Equal(t, "draft.md", cursors[0].Ref)
		assert.Equal(t, reused.ID, cursors[0].NodeID)
		assert.Equal(t, "notes/final.md", cursors[1].Ref)
		assert.Equal(t, original.ID, cursors[1].NodeID)
		after := storetest.RequireNodeByID(t, restored, original.ID)
		assert.Equal(t, manual.CurrentVersionID, after.CurrentVersionID)
		_, total, err := restored.ContentVersions(ctx, original.ID, 10, 0)
		require.NoError(t, err)
		assert.Equal(t, 2, total)
	}
}

func TestWatchProvenanceOneOwnerCannotHaveConflictingOriginalPaths(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	node := storetest.SeedWatchRebind(t, s, "draft.md", "draft.md")
	run := storetest.MustIngestRun(t, s, "watch", "notes")
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if _, err := s.EnsureIngestRunTx(ctx, tx, run); err != nil {
			return err
		}
		fact := corestore.MetadataProvenance{Type: vaultrecord.MetadataProvenanceType, NodeID: node.ID,
			IngestID: run.ID(), OriginalPath: "different.md"}
		var err error
		fact.Identity, err = corestore.ProvenanceIdentity(fact)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO provenance(identity,node_id,ingest_id,original_path) VALUES(?,?,?,?)`,
			fact.Identity, fact.NodeID, fact.IngestID, fact.OriginalPath)
		return err
	}))
	err := store.ValidateWatchSourceRelations(ctx, s.DB)
	require.ErrorContains(t, err, "conflicting original paths")
}

func TestRenamedWatchMetadataRejectsForgedOwner(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	node := storetest.SeedWatchRebind(t, s, "draft.md", "draft.md")
	_, err := s.RebindWatchedSource(ctx, "notes", "draft.md", "final.md", node.ID)
	require.NoError(t, err)
	data := storetest.ExportMetadata(t, s)
	var forged bytes.Buffer
	for line := range bytes.SplitSeq(bytes.TrimSpace(data), []byte{'\n'}) {
		var record photostore.MetadataWatchSource
		if json.Unmarshal(line, &record) == nil && record.Type == photostore.MetadataWatchSourceType {
			record.WatchName = "forged"
			line, err = json.Marshal(record)
			require.NoError(t, err)
		}
		forged.Write(line)
		forged.WriteByte('\n')
	}
	target := storetest.New(t)
	require.Error(t, target.ImportMetadata(ctx, bytes.NewReader(forged.Bytes())))
}

func TestRebindWatchedSourceRejectsInvalidRefsAndWrongNode(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	node := storetest.SeedWatchRebind(t, s, "draft.md", "draft.md")
	for _, tc := range []struct {
		old, new string
		nodeID   int64
	}{
		{"draft.md", "../outside.md", node.ID},
		{"./draft.md", "final.md", node.ID},
		{"draft.md", "final.md", node.ID + 1},
	} {
		_, err := s.RebindWatchedSource(t.Context(), "notes", tc.old, tc.new, tc.nodeID)
		require.Error(t, err)
	}
	cursors, err := s.PushCursors(t.Context(), "notes", "", 10)
	require.NoError(t, err)
	require.Len(t, cursors, 1)
	assert.Equal(t, "draft.md", cursors[0].Ref)
}

func TestRebindWatchedSourceDoesNotRequireRevisionAdvance(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	node := storetest.SeedWatchRebind(t, s, "draft.md", "draft.md")
	storetest.MustExec(t, s.DB, `UPDATE nodes SET revision=9223372036854775807 WHERE id=?`, node.ID)
	rebound, err := s.RebindWatchedSource(t.Context(), "notes", "draft.md", "final.md", node.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(9223372036854775807), rebound.Revision)
}
