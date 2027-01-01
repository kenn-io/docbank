package store_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

// Exercise publication through the runtime role, including audit replay after
// a repeated observation and replacement; syntax-only tests miss these effects.
func checkIngestOperationsPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	for _, audited := range []bool{false, true} {
		name := "ordinary"
		if audited {
			name = "audited"
		}
		t.Run(name, func(t *testing.T) {
			s := storetest.NewPostgresQueryStore(t)
			ctx := t.Context()
			if audited {
				plan, err := s.PreviewInitialAudit(ctx, s.RootID(), "cli", nil)
				require.NoError(t, err)
				_, err = s.EnableInitialAudit(ctx, plan)
				require.NoError(t, err)
			}
			run := storetest.MustIngestRun(t, s, "cli", "Synthetic import")
			node, added, err := s.IngestFileWithMembership(ctx, run, s.RootID(), "note.txt", storetest.FakeHash("a1"), 4, "text/plain", "/source/note.txt", "")
			require.NoError(t, err)
			require.True(t, added)
			again, added, err := s.IngestFileWithMembership(ctx, run, s.RootID(), "note.txt", storetest.FakeHash("a1"), 4, "text/plain", "/source/note.txt", "")
			require.NoError(t, err)
			require.False(t, added)
			require.Equal(t, node, again)
			second := storetest.MustIngestRun(t, s, "cli", "Second import")
			observed, added, err := s.IngestFileWithMembership(ctx, second, s.RootID(), "note.txt", storetest.FakeHash("a1"), 4, "text/plain", "/other/note.txt", "")
			require.NoError(t, err)
			require.False(t, added)
			require.Equal(t, node.ID, observed.ID)
			require.Equal(t, node.Revision+1, observed.Revision)
			require.Equal(t, node.CurrentVersionID, observed.CurrentVersionID)
			third := storetest.MustIngestRun(t, s, "cli", "Replacement")
			receipt, changed, err := s.ReplaceContentForIngest(ctx, third, node.ID, observed.Revision, storetest.FakeHash("a2"), 8, "text/plain", "/source/note.txt", "")
			require.NoError(t, err)
			require.True(t, changed)
			require.Equal(t, node.ID, receipt.Node.ID)
			require.NotEqual(t, node.CurrentVersionID, receipt.Node.CurrentVersionID)
			page, err := s.NodeProvenance(ctx, node.ID, 10, 0)
			require.NoError(t, err)
			require.Equal(t, 3, page.Total)
			require.Len(t, page.Items, 3)
			collections, total, err := s.Collections(ctx, 10, 0)
			require.NoError(t, err)
			require.Equal(t, 3, total)
			require.Len(t, collections, 3)
			members, err := s.CollectionMembers(ctx, run.ID(), 10, 0)
			require.NoError(t, err)
			require.Equal(t, 1, members.Total)
			require.Len(t, members.Items, 1)
			require.Equal(t, receipt.Node, members.Items[0].Node)
			require.Equal(t, int64(8), members.Collection.TotalBytes)
			bindings, err := s.ProvenanceVersionBindings(ctx, node.CurrentVersionID)
			require.NoError(t, err)
			require.Len(t, bindings, 2)
			bindings, err = s.ProvenanceVersionBindings(ctx, receipt.Node.CurrentVersionID)
			require.NoError(t, err)
			require.Len(t, bindings, 1)
			suffixed, added, err := s.IngestFile(ctx, run, s.RootID(), "note.txt", storetest.FakeHash("a3"), 12, "text/plain", "/source/note.txt", "")
			require.NoError(t, err)
			require.True(t, added)
			require.Equal(t, "note (2).txt", suffixed.Name)
			embedded, err := s.BeginCallerSuppliedIngest(ctx, "agent", "Source evidence")
			require.NoError(t, err)
			created, err := s.IngestFileExact(ctx, embedded, s.RootID(), "evidence.txt", storetest.FakeHash("a4"), 4, "text/plain", "opaque-reference", "")
			require.NoError(t, err)
			confirmed, err := s.ConfirmIngestedContentWithReceipt(ctx, created.ID, created.Revision, created.BlobHash, created.Size, created.MimeType, "agent", "Source evidence", "opaque-reference", "")
			require.NoError(t, err)
			require.Equal(t, created, confirmed.Node)
			facts, err := s.ProvenanceVersionBindings(ctx, created.CurrentVersionID)
			require.NoError(t, err)
			require.Len(t, facts, 1)
			corrected, err := s.AppendNodeProvenance(ctx, corestore.ProvenanceAppendInput{NodeID: created.ID, IfRevision: created.Revision, SourceKind: "agent", SourceDescription: "Correction", OriginalPath: "corrected-reference", Supersedes: &facts[0].ProvenanceIdentity})
			require.NoError(t, err)
			require.Equal(t, created.Revision+1, corrected.Node.Revision)
			require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
				high, err := s.AuditNodeSequence(ctx, tx)
				if err != nil {
					return err
				}
				return s.ValidateMetadataState(ctx, tx, high)
			}))
		})
	}
}

func checkPlannedIngestPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	s := storetest.NewPostgresQueryStore(t)
	ctx := t.Context()
	run, err := s.BeginIngestWithLabel(ctx, "cli", "Synthetic folder", new("Inbox"))
	require.NoError(t, err)
	plan, err := s.PrepareIngestDirectory(ctx, "/Import")
	require.NoError(t, err)
	nested, err := s.ExtendIngestDirectory(ctx, plan, "Notes")
	require.NoError(t, err)
	node, added, resolution, err := s.IngestFileWithMembershipPlanned(ctx, run, nested, "note.txt", storetest.FakeHash("b1"), 4, "text/plain", "/source/note.txt", "")
	require.NoError(t, err)
	require.True(t, added)
	resolved, ok := resolution.Rebase(nested).ResolvedID()
	require.True(t, ok)
	require.Equal(t, *node.ParentID, resolved)
	label, err := s.CollectionLabel(ctx, run.ID())
	require.NoError(t, err)
	require.Equal(t, new("Inbox"), label.Label)
	label, err = s.SetCollectionLabel(ctx, run.ID(), label.Revision, new("Reviewed"))
	require.NoError(t, err)
	require.Equal(t, int64(2), label.Revision)
	retry, err := s.BeginIngestWithLabel(ctx, "cli", "Conflicting label", new("Reviewed"))
	require.NoError(t, err)
	missing, err := s.PrepareIngestDirectory(ctx, "/MustNotExist/Child")
	require.NoError(t, err)
	_, _, resolution, err = s.IngestFileWithMembershipPlanned(ctx, retry, missing, "bad.txt", storetest.FakeHash("b2"), 8, "text/plain", "/source/bad.txt", "")
	require.ErrorIs(t, err, corestore.ErrExists)
	require.True(t, store.IsInitialIngestAdmissionError(err))
	require.Zero(t, resolution)
	_, err = s.NodeByPath(ctx, "/MustNotExist")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	var retained int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT count(*) FROM ingests WHERE id=$1`, retry.ID()).Scan(&retained))
	require.Zero(t, retained)
	empty, err := s.BeginIngestWithLabel(ctx, "cli", "Empty folders", new("Empty"))
	require.NoError(t, err)
	require.NoError(t, s.FinalizeIngestDirectories(ctx, empty, []photostore.IngestDirectoryPlan{missing}))
	storetest.MustNodeAt(t, s, "/MustNotExist/Child")
	_, err = s.CollectionLabel(ctx, empty.ID())
	require.ErrorIs(t, err, corestore.ErrNotFound)
	// A late receipt failure must discard directories, label and run as well.
	late, err := s.BeginIngestWithLabel(ctx, "cli", "Bad receipt", new("Rejected"))
	require.NoError(t, err)
	latePlan, err := s.PrepareIngestDirectory(ctx, "/LateFailure/Child")
	require.NoError(t, err)
	_, _, resolution, err = s.IngestFileWithMembershipPlanned(ctx, late, latePlan, "bad.txt", node.BlobHash, node.Size+1, "text/plain", "/bad/note.txt", "")
	require.Error(t, err)
	require.Zero(t, resolution)
	_, err = s.NodeByPath(ctx, "/LateFailure")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT count(*) FROM ingests WHERE id=$1`, late.ID()).Scan(&retained))
	require.Zero(t, retained)
}

func checkWatchAndPushPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	s := storetest.NewPostgresQueryStore(t)
	ctx := t.Context()
	plan, err := s.PreviewInitialAudit(ctx, s.RootID(), "cli", nil)
	require.NoError(t, err)
	_, err = s.EnableInitialAudit(ctx, plan)
	require.NoError(t, err)
	run := storetest.MustIngestRun(t, s, "watch", "archive")
	node, err := s.IngestFileExact(ctx, run, s.RootID(), "note.txt", storetest.FakeHash("c1"), 4, "text/plain", "note.txt", "")
	require.NoError(t, err)
	absent := store.WatchPresenceScan{ListedDirs: []string{""}}
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	require.NoError(t, s.ReconcileWatchSourcePresence(ctx, "archive", absent, now))
	var absentSince string
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT absent_since FROM watch_source_absences WHERE watch_name='archive' AND source_ref='note.txt'`).Scan(&absentSince))
	require.Equal(t, "2026-01-02T03:04:05Z", absentSince)
	rebound, err := s.RebindWatchedSource(ctx, "archive", "note.txt", "renamed.txt", node.ID)
	require.NoError(t, err)
	require.Equal(t, node, rebound)
	var marks int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT count(*) FROM watch_source_absences`).Scan(&marks))
	require.Zero(t, marks, "rebinding clears the mark carried by the source foreign key")
	// An exact retry must clear a mark recorded after the original rebind too.
	require.NoError(t, s.ReconcileWatchSourcePresence(ctx, "archive", absent, now))
	_, err = s.RebindWatchedSource(ctx, "archive", "note.txt", "renamed.txt", node.ID)
	require.NoError(t, err)
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT count(*) FROM watch_source_absences`).Scan(&marks))
	require.Zero(t, marks)
	present := store.WatchPresenceScan{RegularFiles: []string{"renamed.txt"}}
	require.NoError(t, s.ReconcileWatchSourcePresence(ctx, "archive", absent, now))
	presenceChanged, err := s.WatchSourcePresenceChanged(ctx, "archive", present)
	require.NoError(t, err)
	require.True(t, presenceChanged)
	require.NoError(t, s.ReconcileWatchSourcePresence(ctx, "archive", present, now))
	presenceChanged, err = s.WatchSourcePresenceChanged(ctx, "archive", present)
	require.NoError(t, err)
	require.False(t, presenceChanged)
	require.NoError(t, s.ReconcileWatchSourcePresence(ctx, "archive", absent, now))
	require.NoError(t, s.DeleteWatchSourceAbsencesExcept(ctx, nil))
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT count(*) FROM watch_source_absences`).Scan(&marks))
	require.Zero(t, marks, "removing a watch clears its presence observations")
	moved := storetest.MustMove(t, s, node.ID, s.RootID(), "local.txt", node.Revision)
	edited, _ := storetest.MustReplace(t, s, node.ID, moved.Revision, storetest.FakeHash("c2"), 8, "text/plain")
	unchanged, _, changed, err := s.SyncWatchedContent(ctx, "archive", "renamed.txt", storetest.FakeHash("c1"), 4, "text/plain", false)
	require.NoError(t, err)
	require.False(t, changed)
	require.Equal(t, edited, unchanged, "an unchanged source must preserve an independent edit")
	observed, _, changed, err := s.SyncWatchedContent(ctx, "archive", "renamed.txt", storetest.FakeHash("c3"), 12, "text/plain", false)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, "local.txt", observed.Name)
	content := store.PushContent{RunID: "00000000-0000-4000-8000-000000000001", ParentPath: "/Unused", Name: "note.txt", Hash: storetest.FakeHash("c3"), Size: 12, MIMEType: "text/plain"}
	source := photostore.PushSource{Name: "archive", Ref: "renamed.txt"}
	skipped, outcome, err := s.AcceptPush(ctx, source, content)
	require.NoError(t, err)
	require.Equal(t, "skipped", outcome)
	require.Equal(t, observed, skipped)
	content.Hash, content.Size = storetest.FakeHash("c4"), 16
	updated, outcome, err := s.AcceptPush(ctx, source, content)
	require.NoError(t, err)
	require.Equal(t, "updated", outcome)
	require.Equal(t, node.ID, updated.ID)
	require.Equal(t, "local.txt", updated.Name)
	repeated, outcome, err := s.AcceptPush(ctx, source, content)
	require.NoError(t, err)
	require.Equal(t, "skipped", outcome)
	require.Equal(t, updated, repeated)
	_, err = s.NodeByPath(ctx, "/Unused")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	// Reuse the scan for two distinct sources. Cursor pages must use byte order.
	content.ParentPath, content.Name = "/Pushed/Notes", "B.txt"
	first, outcome, err := s.AcceptPush(ctx, photostore.PushSource{Name: "archive", Ref: "B.txt"}, content)
	require.NoError(t, err)
	require.Equal(t, "added", outcome)
	content.Name = "_x.txt"
	second, _, err := s.AcceptPush(ctx, photostore.PushSource{Name: "archive", Ref: "_x.txt"}, content)
	require.NoError(t, err)
	var cursors []store.PushCursor
	after := ""
	for {
		page, err := s.PushCursors(ctx, "archive", after, 1)
		require.NoError(t, err)
		if len(page) == 0 {
			break
		}
		cursors = append(cursors, page...)
		after = page[0].Ref
	}
	for i := range cursors {
		require.NotEmpty(t, cursors[i].Token)
		cursors[i].Token = ""
	}
	require.Equal(t, []store.PushCursor{
		{Ref: "B.txt", NodeID: first.ID, Hash: content.Hash, Size: 16},
		{Ref: "_x.txt", NodeID: second.ID, Hash: content.Hash, Size: 16},
		{Ref: "renamed.txt", NodeID: node.ID, Hash: content.Hash, Size: 16},
	}, cursors)
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		high, err := s.AuditNodeSequence(ctx, tx)
		if err != nil {
			return err
		}
		return s.ValidateMetadataState(ctx, tx, high)
	}))
}

func checkPendingWatchImports(t *testing.T, s *store.Store) {
	t.Helper()
	ctx := t.Context()
	run, err := s.BeginIngest(ctx, "watch", "archive")
	require.NoError(t, err)
	node, err := s.IngestFileExactTagged(ctx, run, s.RootID(), "note.txt", storetest.FakeHash("c1"), 4, "text/plain", "note.txt", "", nil, true)
	require.NoError(t, err)
	check := func(want ...corestore.Node) {
		t.Helper()
		got, err := s.PendingWatchImports(ctx, "archive")
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	check(node)
	_, err = s.RebindWatchedSource(ctx, "archive", "note.txt", "renamed.txt", node.ID)
	require.NoError(t, err)
	_, _, changed, err := s.SyncWatchedContent(ctx, "archive", "renamed.txt", storetest.FakeHash("c1"), 4, "text/plain", false)
	require.NoError(t, err)
	require.False(t, changed)
	check(node)
	reused, err := s.IngestFileExactTagged(ctx, run, s.RootID(), "note.txt", storetest.FakeHash("c1"), 4, "text/plain", "note.txt", "", nil, false)
	require.NoError(t, err)
	require.Equal(t, "note (2).txt", reused.Name)
	updated, _, changed, err := s.SyncWatchedContent(ctx, "archive", "renamed.txt", storetest.FakeHash("c2"), 8, "text/plain", true)
	require.NoError(t, err)
	require.True(t, changed)
	require.NoError(t, s.ClearPendingWatchImports(ctx, []corestore.Node{node}))
	check(updated)
	require.NoError(t, s.ClearPendingWatchImports(ctx, []corestore.Node{updated}))
	check()

	edited, err := s.IngestFileExactTagged(ctx, run, s.RootID(), "edited.txt", storetest.FakeHash("c1"), 4, "text/plain", "edited.txt", "", nil, true)
	require.NoError(t, err)
	check(edited)
	_, _, err = s.ReplaceContent(ctx, edited.ID, edited.Revision, storetest.FakeHash("c2"), 8, "text/plain")
	require.NoError(t, err)
	check()

	trashed, err := s.IngestFileExactTagged(ctx, run, s.RootID(), "trashed.txt", storetest.FakeHash("c1"), 4, "text/plain", "trashed.txt", "", nil, true)
	require.NoError(t, err)
	check(trashed)
	_, _, err = s.Trash(ctx, trashed.ID, trashed.Revision)
	require.NoError(t, err)
	check()
}
