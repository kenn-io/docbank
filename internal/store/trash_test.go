package store_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestTrashDeleteUsesParentIndexSQLite(t *testing.T) {
	t.Parallel()
	for _, existing := range []bool{false, true} {
		name := "new"
		if existing {
			name = "existing"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "docbank.db")
			if existing {
				s, err := store.Open(t.Context(), path)
				require.NoError(t, err)
				// Simulate a vault created before the trash-parent index existed.
				_, err = s.DB.ExecContext(t.Context(), "DROP INDEX IF EXISTS nodes_trash_parent")
				require.NoError(t, err)
				require.NoError(t, s.Close())
			}
			s, err := store.Open(t.Context(), path)
			require.NoError(t, err)
			defer func() { require.NoError(t, s.Close()) }()

			// Deleting a node must find trash-parent references through an index.
			plan := storetest.ExplainQueryPlan(t, s, "DELETE FROM nodes WHERE id = ?", s.RootID())
			require.Contains(t, plan, "SEARCH nodes USING COVERING INDEX nodes_trash_parent (trash_parent=?)")
		})
	}
}

func TestRestoreFindsFilesByIDSQLite(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	plan := storetest.ExplainQueryPlan(t, s, s.RestoreDescendantsSQL(), "2026-01-01T00:00:01Z", "[1,2,3]", s.RootID())
	require.Contains(t, plan, "INTEGER PRIMARY KEY")
	require.NotContains(t, plan, "nodes_trashed")
}

func TestTrashAndRestoreRoundTrip(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	docs, err := s.Mkdir(ctx, s.RootID(), "docs")
	require.NoError(t, err)
	f, err := s.CreateFile(ctx, docs.ID, "a.txt", storetest.FakeHash("a1"), 1, "text/plain")
	require.NoError(t, err)

	_, origPath, err := s.Trash(ctx, docs.ID, -1)
	require.NoError(t, err)
	assert.Equal(t, "/docs", origPath)

	// Subtree is gone from live views.
	_, err = s.NodeByPath(ctx, "/docs")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	trashedChild, err := s.NodeByID(ctx, f.ID)
	require.NoError(t, err)
	assert.NotNil(t, trashedChild.TrashedAt)

	// Name is reusable while trashed.
	_, err = s.Mkdir(ctx, s.RootID(), "docs")
	require.NoError(t, err)

	// Restore re-suffixes because /docs is taken again.
	restored, restoredPath, err := s.Restore(ctx, docs.ID, -1)
	require.NoError(t, err)
	assert.Equal(t, "/docs (2)", restoredPath)
	assert.Equal(t, "docs (2)", restored.Name)
	assert.Nil(t, restored.TrashedAt)

	back, err := s.NodeByPath(ctx, "/docs (2)/a.txt")
	require.NoError(t, err)
	assert.Equal(t, f.ID, back.ID)
}

func TestRestoreChoosesFirstAvailableExactName(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, original, want string
		occupied             []string
	}{
		{"original free", "report.pdf", "report.pdf", []string{"report (2).pdf"}},
		{"noncanonical suffixes", "report.pdf", "report (2).pdf",
			[]string{"report.pdf", "report (02).pdf", "report (+2).pdf", "Report (2).pdf", "report (3).pdf"}},
		{"gap", "report.pdf", "report (3).pdf",
			[]string{"report.pdf", "report (2).pdf", "report (4).pdf"}},
		{"later gap", "report.pdf", "report (4).pdf",
			[]string{"report.pdf", "report (2).pdf", "report (3).pdf", "report (5).pdf"}},
		{"dotfile", ".hidden", ".hidden (3)", []string{".hidden", ".hidden (2)"}},
		{"literal characters", "résumé_%[x].tar.gz", "résumé_%[x].tar (3).gz",
			[]string{"résumé_%[x].tar.gz", "résumé_%[x].tar (2).gz"}},
		{"already suffixed", "report (2).pdf", "report (2) (3).pdf",
			[]string{"report (2).pdf", "report (2) (2).pdf"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := storetest.New(t)
			ctx := t.Context()
			node, err := s.CreateFile(ctx, s.RootID(), tc.original, storetest.FakeHash("a1"), 1, "text/plain")
			require.NoError(t, err)
			_, _, err = s.Trash(ctx, node.ID, corestore.UnconditionalRev)
			require.NoError(t, err)
			for i, name := range tc.occupied {
				if i%2 == 0 {
					_, err = s.Mkdir(ctx, s.RootID(), name)
				} else {
					_, err = s.CreateFile(ctx, s.RootID(), name, storetest.FakeHash("a2"), 1, "text/plain")
				}
				require.NoError(t, err)
			}
			// A trashed sibling and a node in another directory do not reserve
			// the chosen name in the restore destination.
			old, err := s.Mkdir(ctx, s.RootID(), tc.want)
			require.NoError(t, err)
			_, _, err = s.Trash(ctx, old.ID, corestore.UnconditionalRev)
			require.NoError(t, err)
			other, err := s.Mkdir(ctx, s.RootID(), "other")
			require.NoError(t, err)
			_, err = s.Mkdir(ctx, other.ID, tc.want)
			require.NoError(t, err)

			restored, path, err := s.Restore(ctx, node.ID, corestore.UnconditionalRev)
			require.NoError(t, err)
			assert.Equal(t, tc.want, restored.Name)
			assert.Equal(t, "/"+tc.want, path)
			found, err := s.NodeByPath(ctx, path)
			require.NoError(t, err)
			assert.Equal(t, node.ID, found.ID)
		})
	}
}

func TestRestoreNameCollisionHonorsCanceledSearch(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	_, err := s.Mkdir(t.Context(), s.RootID(), "report.pdf")
	require.NoError(t, err)
	_, err = s.Mkdir(t.Context(), s.RootID(), "report (2).pdf")
	require.NoError(t, err)
	tx, err := s.WriteDB.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, tx.Rollback()) }()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	// Keep the transaction alive: both point probes succeed, but the longer
	// suffix search must use the caller's canceled context.
	_, err = auditstore.NextFreeNameTx(ctx, tx, s.RootID(), "report.pdf")
	require.ErrorIs(t, err, context.Canceled)
}

func TestNestedTrashRestoreKeepsEarlierTrash(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	docs, err := s.Mkdir(ctx, s.RootID(), "docs")
	require.NoError(t, err)
	inner, err := s.Mkdir(ctx, docs.ID, "inner")
	require.NoError(t, err)

	// Trash inner first (separate operation), then the whole of docs.
	_, _, err = s.Trash(ctx, inner.ID, -1)
	require.NoError(t, err)
	_, _, err = s.Trash(ctx, docs.ID, -1)
	require.NoError(t, err)

	// Restoring docs must NOT resurrect inner.
	_, _, err = s.Restore(ctx, docs.ID, -1)
	require.NoError(t, err)
	_, err = s.NodeByPath(ctx, "/docs/inner")
	require.ErrorIs(t, err, corestore.ErrNotFound)

	// inner is still restorable on its own.
	_, _, err = s.Restore(ctx, inner.ID, -1)
	require.NoError(t, err)
	_, err = s.NodeByPath(ctx, "/docs/inner")
	require.NoError(t, err)
}

// deleteTrashRoot hard-deletes a node row directly — a test-only shortcut
// for "the original parent no longer exists".
func deleteTrashRoot(t *testing.T, s *store.Store, id int64) {
	t.Helper()
	_, err := s.DB.ExecContext(t.Context(), `DELETE FROM nodes WHERE id = ?`, id)
	require.NoError(t, err)
}

func TestRestoreFallsBackToRootWhenParentGone(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	docs, err := s.Mkdir(ctx, s.RootID(), "docs")
	require.NoError(t, err)
	f, err := s.CreateFile(ctx, docs.ID, "a.txt", storetest.FakeHash("a1"), 1, "text/plain")
	require.NoError(t, err)

	// f becomes its own trash root, then its original home disappears.
	_, _, err = s.Trash(ctx, f.ID, -1)
	require.NoError(t, err)
	_, _, err = s.Trash(ctx, docs.ID, -1)
	require.NoError(t, err)
	deleteTrashRoot(t, s, docs.ID)

	restored, _, err := s.Restore(ctx, f.ID, -1)
	require.NoError(t, err)
	p, err := s.Path(ctx, restored.ID)
	require.NoError(t, err)
	assert.Equal(t, "/a.txt", p)
}

func TestTrashGuards(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	_, _, err := s.Trash(ctx, s.RootID(), -1)
	require.ErrorIs(t, err, corestore.ErrIsRoot)

	docs, err := s.Mkdir(ctx, s.RootID(), "docs")
	require.NoError(t, err)
	_, _, err = s.Trash(ctx, docs.ID, -1)
	require.NoError(t, err)
	_, _, err = s.Trash(ctx, docs.ID, -1)
	require.ErrorIs(t, err, corestore.ErrNotFound)

	// Restore of a non-trash-root child is refused.
	inner, err := s.Mkdir(ctx, s.RootID(), "x")
	require.NoError(t, err)
	leaf, err := s.CreateFile(ctx, inner.ID, "y.txt", storetest.FakeHash("b2"), 1, "text/plain")
	require.NoError(t, err)
	_, _, err = s.Trash(ctx, inner.ID, -1)
	require.NoError(t, err)
	_, _, err = s.Restore(ctx, leaf.ID, -1)
	assert.ErrorIs(t, err, corestore.ErrNotTrashed)
}

func TestTrashPath(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	docs, err := s.Mkdir(ctx, s.RootID(), "docs")
	require.NoError(t, err)
	_, err = s.CreateFile(ctx, docs.ID, "a.txt", storetest.FakeHash("a1"), 1, "text/plain")
	require.NoError(t, err)

	n, origPath, err := s.TrashPath(ctx, "/docs")
	require.NoError(t, err)
	assert.Equal(t, docs.ID, n.ID)
	// Pre-trash path from inside the trash transaction: afterwards the
	// trash root is re-parented and the path is uncomputable.
	assert.Equal(t, "/docs", origPath)

	// Gone from the live tree; restorable as a trash root.
	_, err = s.NodeByPath(ctx, "/docs")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	roots, err := s.TrashedRoots(ctx)
	require.NoError(t, err)
	require.Len(t, roots, 1)
	assert.Equal(t, docs.ID, roots[0].ID)

	// The root and no-longer-resolving paths are refused.
	_, _, err = s.TrashPath(ctx, "/")
	require.ErrorIs(t, err, corestore.ErrIsRoot)
	_, _, err = s.TrashPath(ctx, "/docs")
	assert.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestTrashedRootsPageIsBounded(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	for _, name := range []string{"first", "second", "third"} {
		node, err := s.Mkdir(ctx, s.RootID(), name)
		require.NoError(t, err)
		_, _, err = s.Trash(ctx, node.ID, node.Revision)
		require.NoError(t, err)
	}

	first, total, err := s.TrashedRootsPage(ctx, 2, 0)
	require.NoError(t, err)
	require.Len(t, first, 2)
	assert.Equal(t, 3, total)

	last, total, err := s.TrashedRootsPage(ctx, 2, 2)
	require.NoError(t, err)
	require.Len(t, last, 1)
	assert.Equal(t, 3, total)
	assert.NotEqual(t, first[0].ID, last[0].ID)
	assert.NotEqual(t, first[1].ID, last[0].ID)

	_, _, err = s.TrashedRootsPage(ctx, 0, 0)
	require.ErrorContains(t, err, "trash limit")
	_, _, err = s.TrashedRootsPage(ctx, 1, -1)
	require.ErrorContains(t, err, "trash offset")
}

func TestTrashedRootsAfterConcurrentChanges(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	for _, name := range []string{"first", "second", "third"} {
		node, err := s.Mkdir(ctx, s.RootID(), name)
		require.NoError(t, err)
		_, _, err = s.Trash(ctx, node.ID, node.Revision)
		require.NoError(t, err)
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE nodes SET trashed_at = $1 WHERE trash_name IS NOT NULL`, "2026-01-01T00:00:00.000000000Z")
	require.NoError(t, err)
	first, _, err := s.TrashedRootsPage(ctx, 2, 0)
	require.NoError(t, err)
	require.Len(t, first, 2)
	_, _, err = s.Restore(ctx, first[0].ID, first[0].Revision)
	require.NoError(t, err)
	node, err := s.Mkdir(ctx, s.RootID(), "new")
	require.NoError(t, err)
	_, _, err = s.Trash(ctx, node.ID, node.Revision)
	require.NoError(t, err)
	last, total, more, err := s.TrashedRootsAfter(ctx, 2, store.TrashCursor{TrashedAt: *first[1].TrashedAt, ID: first[1].ID})
	require.NoError(t, err)
	require.Equal(t, 3, total)
	require.False(t, more)
	require.Len(t, last, 1)
	assert.Equal(t, "first", last[0].Name)
}

func TestTrashEmpty(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	a, err := s.Mkdir(ctx, s.RootID(), "a")
	require.NoError(t, err)
	child, err := s.CreateFile(ctx, a.ID, "f.txt", storetest.FakeHash("a1"), 1, "text/plain")
	require.NoError(t, err)
	_, _, err = s.Trash(ctx, a.ID, -1)
	require.NoError(t, err)

	roots, err := s.TrashedRoots(ctx)
	require.NoError(t, err)
	require.Len(t, roots, 1)

	_, before, err := s.VaultChanges(ctx, "", 500)
	require.NoError(t, err)
	// Nothing older than an hour.
	rep, err := s.TrashEmpty(ctx, time.Hour, false)
	require.NoError(t, err)
	assert.Equal(t, int64(0), rep.Candidates)
	assert.False(t, rep.Run)

	// A dry run reports everything without deleting it.
	rep, err = s.TrashEmpty(ctx, 0, false)
	require.NoError(t, err)
	assert.Equal(t, int64(1), rep.Candidates)
	assert.Zero(t, rep.Deleted)
	roots, err = s.TrashedRoots(ctx)
	require.NoError(t, err)
	require.Len(t, roots, 1)

	// --run semantics delete exactly the reported roots.
	rep, err = s.TrashEmpty(ctx, 0, true)
	require.NoError(t, err)
	assert.Equal(t, int64(1), rep.Candidates)
	assert.Equal(t, int64(1), rep.Deleted)
	assert.True(t, rep.Run)

	changes, _, err := s.VaultChanges(ctx, before, 500)
	require.NoError(t, err)
	require.Len(t, changes, 2)
	require.Equal(t, []string{"removed", "removed"}, []string{changes[0].Kind, changes[1].Kind})
	require.ElementsMatch(t, []int64{a.ID, child.ID}, []int64{changes[0].NodeID, changes[1].NodeID})
	// Subtree rows are gone (cascade), blob row remains (GC's job).
	var nodeCount, blobCount int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM nodes`).Scan(&nodeCount))
	assert.Equal(t, 1, nodeCount) // just the root
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM blobs`).Scan(&blobCount))
	assert.Equal(t, 1, blobCount)
}

// Each hold keeps its own trash root without failing the run for the others.
func checkTrashEmptyRetainsHeldVersions(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for name, hold := range map[string]func(*testing.T, *store.Store, corestore.Node){
		"recording": func(t *testing.T, s *store.Store, n corestore.Node) {
			t.Helper()
			version, err := s.ContentVersionByID(t.Context(), n.CurrentVersionID)
			require.NoError(t, err)
			source := storetest.TestSHA256([]byte("held-recording"))
			request := processingstore.MediaPublicationRequest{Operation: storetest.TestMediaOperation("submit_supplied_media", "operator"),
				SourceID: source, ContentVersion: version, CaptureJSON: "{}",
				Occurrence: processingstore.MediaOccurrenceInput{SourceID: source, Principal: "operator", Ref: "ref", Revision: "1", MessageJSON: "{}"}}
			request.Operation.SourceID = source
			_, err = s.RetainSuppliedMedia(t.Context(), request)
			require.NoError(t, err)
		},
		"package": func(t *testing.T, s *store.Store, n corestore.Node) {
			t.Helper()
			const occurrence = "11111111-1111-4111-8111-111111111111"
			_, err := s.SealCollectionSnapshot(t.Context(), productionstore.SnapshotSealRequest{SnapshotID: uuid.New().String(),
				Members: []querystore.CollectionSnapshotMember{{Ordinal: 1, OccurrenceID: occurrence, NodeID: n.ID,
					ContentVersionID: n.CurrentVersionID, BlobSHA256: n.BlobHash, Size: n.Size, FamilyID: occurrence,
					FamilyOrder: 1, DisplayName: n.Name, FrozenFieldsJSON: "{}", DocumentKind: "other"}}})
			require.NoError(t, err)
		},
		"export": func(t *testing.T, s *store.Store, n corestore.Node) {
			t.Helper()
			_, err := s.CreateExportSource(t.Context(), "owner", bundle.SourceRequest{OperationID: uuid.New().String(),
				Kind: "explicit", Members: []bundle.Member{{NodeID: n.ID, VersionID: n.CurrentVersionID, SHA256: n.BlobHash, Size: n.Size}}}, nil)
			require.NoError(t, err)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := open(t)
			ctx := t.Context()
			folder, err := s.Mkdir(ctx, s.RootID(), "folder")
			require.NoError(t, err)
			protected, err := s.CreateFile(ctx, folder.ID, "protected.bin", storetest.FakeHash("a1"), 10, "application/octet-stream")
			require.NoError(t, err)
			unrelated, err := s.CreateFile(ctx, s.RootID(), "unrelated.bin", storetest.FakeHash("b2"), 20, "application/octet-stream")
			require.NoError(t, err)
			hold(t, s, protected)
			for _, id := range []int64{folder.ID, unrelated.ID} {
				_, _, err = s.Trash(ctx, id, corestore.UnconditionalRev)
				require.NoError(t, err)
			}

			preview, err := s.TrashEmpty(ctx, 0, false)
			require.NoError(t, err)
			require.Equal(t, int64(1), preview.Candidates)
			require.Equal(t, int64(1), preview.Retained)
			run, err := s.TrashEmpty(ctx, 0, true)
			require.NoError(t, err)
			require.Equal(t, int64(1), run.Retained)
			require.Equal(t, int64(1), run.Deleted)
			_, err = s.NodeByID(ctx, protected.ID)
			require.NoError(t, err)
			_, err = s.NodeByID(ctx, unrelated.ID)
			require.ErrorIs(t, err, corestore.ErrNotFound)
		})
	}
}

func TestTrashEmptyRemovesProcessedDocumentRenditionAttachment(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(ctx, build))
	attachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(),
		ContentVersionID: versions[0], BuildID: build.ID, Profile: profile,
		AttachedAt: "2026-08-24T15:10:00.000000000Z",
	}
	require.NoError(t, storetest.PublishAttachmentForTest(t, s, attachment))

	node, err := s.NodeByPath(ctx, "/synthetic-source-a.pdf")
	require.NoError(t, err)
	_, _, err = s.Trash(ctx, node.ID, node.Revision)
	require.NoError(t, err)
	report, err := s.TrashEmpty(ctx, 0, true)
	require.NoError(t, err)
	assert.Equal(t, int64(1), report.Deleted)

	var attachments, heads, builds int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_attachments`).Scan(&attachments))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_heads`).Scan(&heads))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_builds`).Scan(&builds))
	assert.Equal(t, []int{0, 0, 1}, []int{attachments, heads, builds},
		"permanent document deletion revokes version authority while immutable builds remain for GC")
}

func TestVaultEmptyTrashBoundedStore(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	for _, name := range []string{"first", "second", "third"} {
		node, err := s.Mkdir(ctx, s.RootID(), name)
		require.NoError(t, err)
		_, _, err = s.Trash(ctx, node.ID, node.Revision)
		require.NoError(t, err)
	}

	dryRun, err := s.TrashEmptyBounded(ctx, 0, 2, false)
	require.NoError(t, err)
	assert.Equal(t, store.TrashEmptyResult{Candidates: 2, More: true}, dryRun)
	roots, err := s.TrashedRoots(ctx)
	require.NoError(t, err)
	require.Len(t, roots, 3)

	deleted, err := s.TrashEmptyBounded(ctx, 0, 2, true)
	require.NoError(t, err)
	assert.Equal(t, store.TrashEmptyResult{Candidates: 2, Deleted: 2, More: true, Run: true}, deleted)
	remaining, err := s.TrashedRoots(ctx)
	require.NoError(t, err)
	require.Len(t, remaining, 1)

	_, err = s.TrashEmptyBounded(ctx, 0, 0, true)
	require.ErrorContains(t, err, "maximum trash roots must be positive")
}

func TestGCReleasesAmbiguousJobAfterLastSourceIsDeleted(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	first := storetest.MustFile(t, s, s.RootID(), "first.pdf", storetest.CatalogSourceHash, 20, "application/pdf")
	second := storetest.MustFile(t, s, s.RootID(), "second.pdf", storetest.CatalogSourceHash, 20, "application/pdf")
	request := storetest.RenditionJobTestRequest(first.CurrentVersionID, storetest.CatalogProcessingProfile(t, false))
	job, waiter := storetest.QueueRendition(t, s, request)
	claim, now := storetest.ClaimRendition(t, s, job.ID, "worker:trash")
	storetest.BeginRendition(t, s, claim, waiter.ID, request, now)
	require.NoError(t, s.MarkRenditionJobOperatorRequired(ctx, claim, now.Add(2*time.Second)))

	remove := func(id int64) {
		t.Helper()
		_, _, err := s.Trash(ctx, id, -1)
		require.NoError(t, err)
		_, err = s.TrashEmpty(ctx, 0, true)
		require.NoError(t, err)
	}
	remove(first.ID)
	request.ContentVersionID = second.CurrentVersionID
	_, _, err := s.EnqueueRenditionJob(ctx, request)
	require.ErrorIs(t, err, processingstore.ErrRenditionJobOperatorRequired)

	remove(second.ID)
	_, err = s.RenditionJobByID(ctx, job.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	unreachable, err := s.UnreachableBlobs(ctx)
	require.NoError(t, err)
	require.Len(t, unreachable, 1)
	assert.Equal(t, storetest.CatalogSourceHash, unreachable[0].Hash)

	readded := storetest.MustFile(t, s, s.RootID(), "again.pdf", storetest.CatalogSourceHash, 20, "application/pdf")
	request.ContentVersionID = readded.CurrentVersionID
	_, _, err = s.EnqueueRenditionJob(ctx, request)
	require.NoError(t, err)
}

func TestCleanupRemovesJobLeftByEarlierRelease(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	file := storetest.MustFile(t, s, s.RootID(), "source.pdf", storetest.CatalogSourceHash, 20, "application/pdf")
	request := storetest.RenditionJobTestRequest(file.CurrentVersionID, storetest.CatalogProcessingProfile(t, false))
	job, waiter := storetest.QueueRendition(t, s, request)
	claim, now := storetest.ClaimRendition(t, s, job.ID, "worker:earlier-release")
	storetest.BeginRendition(t, s, claim, waiter.ID, request, now)
	require.NoError(t, s.MarkRenditionJobOperatorRequired(ctx, claim, now.Add(2*time.Second)))

	// Earlier releases deleted the file and kept the job and its roots.
	for _, statement := range []string{
		`CREATE TRIGGER keep_job BEFORE DELETE ON rendition_jobs BEGIN SELECT RAISE(IGNORE); END`,
		`CREATE TRIGGER keep_roots BEFORE DELETE ON current_rendition_roots BEGIN SELECT RAISE(IGNORE); END`,
	} {
		_, err := s.DB.ExecContext(ctx, statement)
		require.NoError(t, err)
	}
	_, _, err := s.Trash(ctx, file.ID, -1)
	require.NoError(t, err)
	_, err = s.TrashEmpty(ctx, 0, true)
	require.NoError(t, err)
	_, err = s.DB.ExecContext(ctx, `DROP TRIGGER keep_job; DROP TRIGGER keep_roots`)
	require.NoError(t, err)
	_, err = s.RenditionJobByID(ctx, job.ID)
	require.NoError(t, err)

	_, err = s.PurgeDerivatives(ctx, processingstore.PurgeRequest{})
	require.NoError(t, err)
	_, err = s.RenditionJobByID(ctx, job.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	preview, err := s.UnreachableBlobs(ctx)
	require.NoError(t, err)
	require.Len(t, preview, 1)
	assert.Equal(t, storetest.CatalogSourceHash, preview[0].Hash)
}

func TestTrashEmptyRemovesRenditionAttachment(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	versions, profiles, _ := storetest.SeedProcessingMetadataCatalog(t, s)
	node, err := s.NodeByPath(t.Context(), "/synthetic-source-a.pdf")
	require.NoError(t, err)
	_, _, err = s.Trash(t.Context(), node.ID, node.Revision)
	require.NoError(t, err)

	receipt, err := s.TrashEmpty(t.Context(), 0, true)
	require.NoError(t, err)
	assert.Equal(t, int64(1), receipt.Deleted)
	_, err = s.ActiveRendition(t.Context(), versions[0], profiles[0].Fingerprint)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestTrashEmptyAdvancesAffectedTagRevisionsOnce(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	dir, err := s.Mkdir(ctx, s.RootID(), "tagged-trash")
	require.NoError(t, err)
	child, err := s.CreateFile(ctx, dir.ID, "child.txt", storetest.FakeHash("tagged"), 6, "text/plain")
	require.NoError(t, err)
	dir, err = s.NodeByID(ctx, dir.ID)
	require.NoError(t, err)
	affected, err := s.CreateTag(ctx, "affected")
	require.NoError(t, err)
	change, err := s.AssignTag(ctx, affected.ID, dir.ID, dir.Revision)
	require.NoError(t, err)
	dir = change.Node
	change, err = s.AssignTag(ctx, affected.ID, child.ID, child.Revision)
	require.NoError(t, err)
	affected = change.Tag

	live, err := s.Mkdir(ctx, s.RootID(), "live")
	require.NoError(t, err)
	unaffected, err := s.CreateTag(ctx, "unaffected")
	require.NoError(t, err)
	change, err = s.AssignTag(ctx, unaffected.ID, live.ID, live.Revision)
	require.NoError(t, err)
	unaffected = change.Tag

	_, _, err = s.Trash(ctx, dir.ID, dir.Revision)
	require.NoError(t, err)
	_, err = s.TrashEmpty(ctx, 0, false)
	require.NoError(t, err)
	afterDryRun, err := s.TagByID(ctx, affected.ID)
	require.NoError(t, err)
	assert.Equal(t, affected.Revision, afterDryRun.Revision)

	_, err = s.TrashEmpty(ctx, 0, true)
	require.NoError(t, err)
	afterEmpty, err := s.TagByID(ctx, affected.ID)
	require.NoError(t, err)
	assert.Equal(t, affected.Revision+1, afterEmpty.Revision)
	assert.Zero(t, afterEmpty.AssignmentCount)
	stillUnaffected, err := s.TagByID(ctx, unaffected.ID)
	require.NoError(t, err)
	assert.Equal(t, unaffected, stillUnaffected)
}

func TestTrashEmptyWholeSecondTimestamp(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	// trashed_at is compared to the cutoff as a string, so a whole-second
	// timestamp must sort before a cutoff with fractional digits in the same
	// second. Under the old variable-width RFC3339Nano format it rendered
	// without fractional digits ("...:00Z" > "...:00.5Z") and survived.
	d, err := s.Mkdir(ctx, s.RootID(), "old")
	require.NoError(t, err)
	_, _, err = s.Trash(ctx, d.ID, -1)
	require.NoError(t, err)
	stamp := time.Now().UTC().Add(-time.Hour).Truncate(time.Second).Format(corestore.TimestampLayout)
	_, err = s.DB.ExecContext(t.Context(), `UPDATE nodes SET trashed_at = ? WHERE id = ?`, stamp, d.ID)
	require.NoError(t, err)

	rep, err := s.TrashEmpty(ctx, time.Hour, true)
	require.NoError(t, err)
	assert.Equal(t, int64(1), rep.Deleted)
}

func TestRestoreAfterParentHardDeleteNeverRetargets(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	// f gets a lower id than its parent D, so hard-deleting D frees the
	// maximum rowid — exactly the id a fresh directory would reuse if node
	// ids were reusable.
	f, err := s.CreateFile(ctx, s.RootID(), "f.txt", storetest.FakeHash("a1"), 1, "text/plain")
	require.NoError(t, err)
	d, err := s.Mkdir(ctx, s.RootID(), "D")
	require.NoError(t, err)
	_, _, err = s.Move(ctx, f.ID, d.ID, "f.txt", -1)
	require.NoError(t, err)

	_, _, err = s.Trash(ctx, f.ID, -1) // records trash_parent = D
	require.NoError(t, err)
	_, _, err = s.Trash(ctx, d.ID, -1)
	require.NoError(t, err)
	deleteTrashRoot(t, s, d.ID)

	e, err := s.Mkdir(ctx, s.RootID(), "E")
	require.NoError(t, err)
	require.NotEqual(t, d.ID, e.ID, "node ids must never be reused")

	// The original parent is gone: restore must fall back to the root, not
	// land inside an unrelated directory occupying a reused id.
	restored, _, err := s.Restore(ctx, f.ID, -1)
	require.NoError(t, err)
	p, err := s.Path(ctx, restored.ID)
	require.NoError(t, err)
	assert.Equal(t, "/f.txt", p)
}

func TestTrashEmptyRetainsCheckoutAndDeletesUnrelatedRoots(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	protected, err := s.CreateFile(ctx, s.RootID(), "protected.jpg", storetest.FakeHash("a1"), 10, "image/jpeg")
	require.NoError(t, err)
	unrelated, err := s.CreateFile(
		ctx, s.RootID(), "unrelated.bin", storetest.FakeHash("b2"), 20, "application/octet-stream")
	require.NoError(t, err)
	asset, lookupErr := s.PhotoAssetForNode(ctx, protected.ID)
	require.NoError(t, lookupErr)
	checkout, operation, _, createErr := s.CreatePhotoCheckout(ctx, photostore.PhotoCheckoutSelection{AssetIDs: []string{asset.ID}}, "checkout", "", 0)
	require.NoError(t, createErr)
	err = s.FinishPhotoCheckout(ctx, checkout.ID, operation.ID, store.StorageOperationCompleted, `{}`, "", time.Time{})
	require.NoError(t, err)
	_, _, err = s.Trash(ctx, protected.ID, protected.Revision)
	require.NoError(t, err)
	_, _, err = s.Trash(ctx, unrelated.ID, unrelated.Revision)
	require.NoError(t, err)

	preview, err := s.TrashEmptyBounded(ctx, 0, 1, false)
	require.NoError(t, err)
	require.Equal(t, int64(1), preview.Candidates)
	require.False(t, preview.More)
	require.Equal(t, int64(1), preview.Retained)
	run, err := s.TrashEmptyBounded(ctx, 0, 1, true)
	require.NoError(t, err)
	require.Equal(t, preview.Candidates, run.Candidates)
	require.Equal(t, preview.Retained, run.Retained)
	require.Equal(t, int64(1), run.Deleted)
	_, err = s.NodeByID(ctx, protected.ID)
	require.NoError(t, err)
	_, err = s.NodeByID(ctx, unrelated.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}
