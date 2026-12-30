package store_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestPushPreviousCursor(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, previous, upload, outcome string
		stale                           bool
	}{
		{"absent", store.PushSourceAbsent, storetest.FakeHash("c3"), "", true},
		{"current", "current", storetest.FakeHash("a1"), "updated", false},
		{"same bytes", store.PushSourceAbsent, storetest.FakeHash("b2"), "skipped", false},
		{"old client", "", storetest.FakeHash("a1"), "updated", false},
		{"purged", "initial", storetest.FakeHash("c3"), "", true},
		{"bytes returned", "initial", storetest.FakeHash("c3"), "", true},
		{"watch token", "initial", storetest.FakeHash("c3"), "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := storetest.New(t)
			source := photostore.PushSource{Name: "laptop", Ref: "file.txt"}
			content := store.PushContent{RunID: storetest.TestRunID(t), ParentPath: "/", Name: "file.txt", Hash: storetest.FakeHash("b2"), Size: 3, MIMEType: "text/plain"}
			var original corestore.Node
			var err error
			if tc.name == "watch token" {
				run := storetest.MustIngestRun(t, s, "watch", source.Name)
				original, err = s.IngestFileExact(t.Context(), run, s.RootID(), content.Name, content.Hash, content.Size, content.MIMEType, source.Ref, "")
				require.NoError(t, err)
			} else {
				original, _, err = s.AcceptPush(t.Context(), source, content)
			}
			require.NoError(t, err)
			initial := requirePushCursor(t, s, source)
			if tc.previous == "initial" || tc.previous == "current" {
				tc.previous = initial.Token
			}
			switch tc.name {
			case "purged":
				storetest.MustTrash(t, s, original.ID, original.Revision)
				_, err = s.TrashEmpty(t.Context(), 0, true)
				require.NoError(t, err)
			case "bytes returned", "watch token":
				for _, hash := range []string{storetest.FakeHash("a1"), storetest.FakeHash("b2")} {
					content.RunID, content.Hash, content.PreviousCursor = storetest.TestRunID(t), hash, requirePushCursor(t, s, source).Token
					original, _, err = s.AcceptPush(t.Context(), source, content)
					require.NoError(t, err)
				}
			}
			content.RunID, content.Hash, content.PreviousCursor = storetest.TestRunID(t), tc.upload, tc.previous
			node, outcome, err := s.AcceptPush(t.Context(), source, content)
			if tc.stale {
				require.Error(t, err)
				require.ErrorIs(t, err, corestore.ErrStaleRevision)
				if tc.name == "purged" {
					_, err = s.NodeByID(t.Context(), original.ID)
					require.ErrorIs(t, err, corestore.ErrNotFound)
					_, found := findPushCursor(t, s, source)
					assert.False(t, found)
				} else {
					assert.Equal(t, original.CurrentVersionID, storetest.RequireNodeByID(t, s, original.ID).CurrentVersionID)
					assert.Equal(t, storetest.FakeHash("b2"), requirePushCursor(t, s, source).Hash)
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.outcome, outcome)
			assert.Equal(t, tc.upload, node.BlobHash)
		})
	}
}

func TestPushPreservesIndependentEditAndPortableCursor(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	source := photostore.PushSource{Name: "laptop", Ref: "notes.txt"}
	first, outcome, err := s.AcceptPush(ctx, source, store.PushContent{RunID: storetest.TestRunID(t), ParentPath: "/", Name: "notes.txt", Hash: storetest.FakeHash("a1"), Size: 3, MIMEType: "text/plain"})
	require.NoError(t, err)
	require.Equal(t, "added", outcome)
	edited, _ := storetest.MustReplace(t, s, first.ID, first.Revision, storetest.FakeHash("b2"), 4, "text/plain")
	same, outcome, err := s.AcceptPush(ctx, source, store.PushContent{RunID: storetest.TestRunID(t), ParentPath: "/", Name: "notes.txt", Hash: storetest.FakeHash("a1"), Size: 3, MIMEType: "text/plain"})
	require.NoError(t, err)
	assert.Equal(t, "skipped", outcome)
	assert.Equal(t, edited.CurrentVersionID, same.CurrentVersionID)
	assert.Equal(t, edited.Revision, same.Revision)
	snapshot := storetest.ExportMetadata(t, s)
	restored := storetest.RestoreMetadata(t, snapshot)
	require.NoError(t, restored.ValidateMetadata(ctx))
	state := requirePushCursor(t, restored, source)
	assert.Equal(t, storetest.FakeHash("a1"), state.Hash)
	assert.Equal(t, edited.CurrentVersionID, storetest.RequireNodeByID(t, restored, state.NodeID).CurrentVersionID)
	changed, outcome, err := restored.AcceptPush(ctx, source, store.PushContent{RunID: storetest.TestRunID(t), ParentPath: "/", Name: "notes.txt", Hash: storetest.FakeHash("c3"), Size: 5, MIMEType: "text/plain"})
	require.NoError(t, err)
	assert.Equal(t, "updated", outcome)
	assert.Equal(t, first.ID, changed.ID)
	assert.NotEqual(t, edited.CurrentVersionID, changed.CurrentVersionID)
}

func TestPushPreservesAcceptedCursorAfterPruningBoundVersion(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	source := photostore.PushSource{Name: "laptop", Ref: "notes.txt"}
	firstHash := storetest.FakeHash("f001")
	acceptedHash := storetest.FakeHash("f002")
	manualHash := storetest.FakeHash("f003")

	_, _, err := s.AcceptPush(ctx, source, store.PushContent{RunID: storetest.TestRunID(t), ParentPath: "/", Name: "notes.txt", Hash: firstHash, Size: 5, MIMEType: "text/plain"})
	require.NoError(t, err)
	node, _, err := s.AcceptPush(ctx, source, store.PushContent{RunID: storetest.TestRunID(t), ParentPath: "/", Name: "notes.txt", Hash: acceptedHash, Size: 6, MIMEType: "text/plain"})
	require.NoError(t, err)
	acceptedVersion := node.CurrentVersionID
	node, _ = storetest.MustReplace(t, s, node.ID, node.Revision, manualHash, 7, "text/plain")

	_, err = s.PruneContentVersions(ctx, node.ID, node.Revision,
		store.VersionPruneSelector{VersionIDs: []string{acceptedVersion}}, true)
	require.NoError(t, err)
	_, err = s.ContentVersionByID(ctx, acceptedVersion)
	require.ErrorIs(t, err, corestore.ErrNotFound)

	state := requirePushCursor(t, s, source)
	assert.Equal(t, acceptedHash, state.Hash, "source cursor survives pruning its bound content version")
	assert.Equal(t, manualHash, storetest.RequireNodeByID(t, s, state.NodeID).BlobHash)

	unchanged, outcome, err := s.AcceptPush(ctx, source, store.PushContent{RunID: storetest.TestRunID(t), ParentPath: "/", Name: "notes.txt", Hash: acceptedHash, Size: 6, MIMEType: "text/plain"})
	require.NoError(t, err)
	assert.Equal(t, "skipped", outcome)
	assert.Equal(t, manualHash, unchanged.BlobHash, "unchanged source bytes must preserve a later manual edit")
	assert.NoError(t, s.ValidateMetadata(ctx), "pruned push provenance remains valid backup metadata")
}

func TestPushRollsBackCollisionAndKeepsMonotonicObservation(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	source := photostore.PushSource{Name: "laptop", Ref: "file.txt"}
	_, _, err := s.AcceptPush(ctx, source, store.PushContent{RunID: storetest.TestRunID(t), ParentPath: "/", Name: "file.txt", Hash: storetest.FakeHash("a1"), Size: 3, MIMEType: "text/plain"})
	require.NoError(t, err)
	other := source
	other.Name = "other"
	_, _, err = s.AcceptPush(ctx, other, store.PushContent{RunID: storetest.TestRunID(t), ParentPath: "/", Name: "file.txt", Hash: storetest.FakeHash("b2"), Size: 4, MIMEType: "text/plain"})
	require.ErrorIs(t, err, corestore.ErrExists)
	_, found := findPushCursor(t, s, other)
	assert.False(t, found, "a refused source has no cursor")
	future := time.Now().Add(time.Hour).UTC().Format(corestore.TimestampLayout)
	source.Ref = "future.txt"
	run := storetest.MustIngestRun(t, s, "push", source.Name)
	run.Record.StartedAt = future
	first, err := s.IngestFileExact(ctx, run, s.RootID(), "future.txt", storetest.FakeHash("a1"), 3, "text/plain", source.Ref, "")
	require.NoError(t, err)
	changed, _, err := s.AcceptPush(ctx, source, store.PushContent{RunID: storetest.TestRunID(t), ParentPath: "/", Name: "file.txt", Hash: storetest.FakeHash("c3"), Size: 5, MIMEType: "text/plain"})
	require.NoError(t, err)
	require.Equal(t, first.ID, changed.ID)
	state := requirePushCursor(t, s, source)
	var acceptedAt string
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT accepted_at FROM push_sources WHERE push_name=? AND source_ref=?`,
		source.Name, source.Ref).Scan(&acceptedAt))
	assert.Greater(t, acceptedAt, future)
	assert.Equal(t, storetest.FakeHash("c3"), state.Hash)
}

func TestPushTakesOverRestoredWatchCursorAndPreservesIndependentEdit(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.SeedInitialAuditAuthority(t, s, s.RootID())
	ctx := t.Context()
	run := storetest.MustIngestRun(t, s, "watch", "laptop")
	node, err := s.IngestFileExact(ctx, run, s.RootID(), "notes.txt", storetest.FakeHash("a1"), 3, "text/plain", "nested/notes.txt", "")
	require.NoError(t, err)
	watched, _, _, err := s.SyncWatchedContent(ctx, "laptop", "nested/notes.txt", storetest.FakeHash("b2"), 4, "text/plain", false)
	require.NoError(t, err)
	edited, _ := storetest.MustReplace(t, s, watched.ID, watched.Revision, storetest.FakeHash("c3"), 5, "text/plain")
	var snapshot bytes.Buffer
	require.NoError(t, s.ExportMetadata(ctx, &snapshot))
	restored := storetest.RestoreMetadata(t, snapshot.Bytes())
	source := photostore.PushSource{Name: "laptop", Ref: "nested/notes.txt"}
	state := requirePushCursor(t, restored, source)
	assert.Equal(t, storetest.FakeHash("b2"), state.Hash, "take over the watch's last accepted bytes, not the current head")
	assert.Equal(t, edited.CurrentVersionID, storetest.RequireNodeByID(t, restored, state.NodeID).CurrentVersionID)
	same, outcome, err := restored.AcceptPush(ctx, source, store.PushContent{RunID: storetest.TestRunID(t), ParentPath: "/", Name: "notes.txt", Hash: storetest.FakeHash("b2"), Size: 4, MIMEType: "text/plain"})
	require.NoError(t, err)
	assert.Equal(t, "skipped", outcome)
	assert.Equal(t, edited.Revision, same.Revision)
	changed, outcome, err := restored.AcceptPush(ctx, source, store.PushContent{RunID: storetest.TestRunID(t), ParentPath: "/", Name: "notes.txt", Hash: storetest.FakeHash("d4"), Size: 6, MIMEType: "text/plain"})
	require.NoError(t, err)
	assert.Equal(t, "updated", outcome)
	assert.Equal(t, node.ID, changed.ID)
	snapshot.Reset()
	require.NoError(t, restored.ExportMetadata(ctx, &snapshot))
	after := storetest.RestoreMetadata(t, snapshot.Bytes())
	require.NoError(t, after.ValidateMetadata(ctx))
	state = requirePushCursor(t, after, source)
	assert.Equal(t, storetest.FakeHash("d4"), state.Hash, "push observations take precedence over the old watch cursor")
	assert.Equal(t, node.ID, state.NodeID)
}

func TestPushWatchTakeoverRefusesTrash(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	run := storetest.MustIngestRun(t, s, "watch", "laptop")
	node, err := s.IngestFileExact(t.Context(), run, s.RootID(), "file.txt", storetest.FakeHash("a1"), 3, "text/plain", "file.txt", "")
	require.NoError(t, err)
	storetest.MustTrash(t, s, node.ID, node.Revision)
	source := photostore.PushSource{Name: "laptop", Ref: "file.txt"}
	assert.True(t, requirePushCursor(t, s, source).Trashed)
	_, _, err = s.AcceptPush(t.Context(), source, store.PushContent{RunID: storetest.TestRunID(t), ParentPath: "/", Name: "file.txt", Hash: storetest.FakeHash("b2"), Size: 4, MIMEType: "text/plain"})
	require.ErrorIs(t, err, corestore.ErrPushSourceTrashed)
}

func TestPushMappedTrashIsAnErrorAndNotAnUnknownSource(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	source := photostore.PushSource{Name: "laptop", Ref: "file.txt"}
	node, _, err := s.AcceptPush(t.Context(), source, store.PushContent{RunID: storetest.TestRunID(t), ParentPath: "/", Name: "file.txt", Hash: storetest.FakeHash("a1"), Size: 3, MIMEType: "text/plain"})
	require.NoError(t, err)
	storetest.MustTrash(t, s, node.ID, node.Revision)
	assert.True(t, requirePushCursor(t, s, source).Trashed)
	_, _, err = s.AcceptPush(t.Context(), source, store.PushContent{RunID: storetest.TestRunID(t), ParentPath: "/", Name: "file.txt", Hash: storetest.FakeHash("b2"), Size: 4, MIMEType: "text/plain"})
	require.ErrorIs(t, err, corestore.ErrPushSourceTrashed)
}

func TestPushConcurrentRetriesResolveOneNode(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	source := photostore.PushSource{Name: "laptop", Ref: "file.txt"}
	type result struct {
		node corestore.Node
		err  error
	}
	outcomes := make(chan result, 8)
	runID := storetest.TestRunID(t)
	for range 8 {
		go func() {
			node, _, err := s.AcceptPush(t.Context(), source, store.PushContent{RunID: runID, ParentPath: "/", Name: "file.txt", Hash: storetest.FakeHash("a1"), Size: 3, MIMEType: "text/plain"})
			outcomes <- result{node: node, err: err}
		}()
	}
	var nodeID int64
	for range 8 {
		outcome := <-outcomes
		require.NoError(t, outcome.err)
		if nodeID == 0 {
			nodeID = outcome.node.ID
		}
		assert.Equal(t, nodeID, outcome.node.ID)
	}
	state := requirePushCursor(t, s, source)
	assert.Equal(t, nodeID, state.NodeID)
}

func TestPushCreatesDestinationWithNewNodeOnly(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	source := photostore.PushSource{Name: "laptop", Ref: "a/b/notes.txt"}
	node, outcome, err := s.AcceptPush(ctx, source, store.PushContent{RunID: storetest.TestRunID(t), ParentPath: "/archive/a/b", Name: "notes.txt", Hash: storetest.FakeHash("a1"), Size: 3, MIMEType: "text/plain"})
	require.NoError(t, err)
	assert.Equal(t, "added", outcome)
	resolved := storetest.MustNodeAt(t, s, "/archive/a/b/notes.txt")
	assert.Equal(t, node.ID, resolved.ID)

	moved := storetest.MustDir(t, s, s.RootID(), "moved")
	node = storetest.MustMove(t, s, node.ID, moved.ID, "renamed.txt", node.Revision)
	oldParent := storetest.MustNodeAt(t, s, "/archive/a/b")
	storetest.MustTrash(t, s, oldParent.ID, oldParent.Revision)
	changed, outcome, err := s.AcceptPush(ctx, source, store.PushContent{RunID: storetest.TestRunID(t), ParentPath: "/archive/a/b", Name: "notes.txt", Hash: storetest.FakeHash("b2"), Size: 4, MIMEType: "text/plain"})
	require.NoError(t, err, "an existing source ignores its stale destination")
	assert.Equal(t, "updated", outcome)
	assert.Equal(t, node.ID, changed.ID)
	require.NotNil(t, changed.ParentID)
	assert.Equal(t, moved.ID, *changed.ParentID)

	_, _, err = s.AcceptPush(ctx, source, store.PushContent{RunID: storetest.TestRunID(t), ParentPath: "relative", Name: "notes.txt", Hash: storetest.FakeHash("b2"), Size: 4, MIMEType: "text/plain"})
	require.ErrorContains(t, err, "absolute virtual path")
}

func findPushCursor(t *testing.T, s *store.Store, source photostore.PushSource) (store.PushCursor, bool) {
	t.Helper()
	cursors, err := s.PushCursors(t.Context(), source.Name, "", store.MaxPushCursorPage)
	require.NoError(t, err)
	for _, cursor := range cursors {
		if cursor.Ref == source.Ref {
			return cursor, true
		}
	}
	return store.PushCursor{}, false
}

func requirePushCursor(t *testing.T, s *store.Store, source photostore.PushSource) store.PushCursor {
	t.Helper()
	cursor, found := findPushCursor(t, s, source)
	require.True(t, found, "no cursor for %s/%s", source.Name, source.Ref)
	return cursor
}

func TestPushIdenticalSourcesGetSeparateDocuments(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	run := storetest.MustIngestRun(t, s, "cli", "unrelated import")
	template, err := s.IngestFileExact(ctx, run, s.RootID(), "template.txt", storetest.FakeHash("a1"), 3, "text/plain", "template.txt", "")
	require.NoError(t, err)
	runID := storetest.TestRunID(t)
	first := photostore.PushSource{Name: "laptop", Ref: "a/contract.txt"}
	firstNode, outcome, err := s.AcceptPush(ctx, first, store.PushContent{RunID: runID, ParentPath: "/laptop/a", Name: "contract.txt", Hash: storetest.FakeHash("a1"), Size: 3, MIMEType: "text/plain"})
	require.NoError(t, err)
	assert.Equal(t, "added", outcome)
	second := photostore.PushSource{Name: "laptop", Ref: "b/contract.txt"}
	secondNode, outcome, err := s.AcceptPush(ctx, second, store.PushContent{RunID: runID, ParentPath: "/laptop/b", Name: "contract.txt", Hash: storetest.FakeHash("a1"), Size: 3, MIMEType: "text/plain"})
	require.NoError(t, err)
	assert.Equal(t, "added", outcome)
	assert.NotEqual(t, firstNode.ID, secondNode.ID)
	assert.NotEqual(t, template.ID, firstNode.ID)

	_, _, err = s.AcceptPush(ctx, first, store.PushContent{RunID: storetest.TestRunID(t), ParentPath: "/laptop/a", Name: "contract.txt", Hash: storetest.FakeHash("b2"), Size: 4, MIMEType: "text/plain"})
	require.NoError(t, err)
	assert.Equal(t, storetest.FakeHash("a1"), storetest.RequireNodeByID(t, s, secondNode.ID).BlobHash, "an edit to one source never versions another")
	assert.Equal(t, template.CurrentVersionID, storetest.RequireNodeByID(t, s, template.ID).CurrentVersionID)
	require.NoError(t, s.ValidateMetadata(ctx))
}

func TestPushRunGroupsOneScanIntoOneCollection(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	runID := storetest.TestRunID(t)
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		source := photostore.PushSource{Name: "laptop", Ref: name}
		_, _, err := s.AcceptPush(ctx, source, store.PushContent{RunID: runID, ParentPath: "/archive", Name: name, Hash: storetest.FakeHash(name[:1] + "1"), Size: 3, MIMEType: "text/plain"})
		require.NoError(t, err)
	}
	_, total, err := s.Collections(ctx, 100, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, total, "one scan is one collection")

	source := photostore.PushSource{Name: "laptop", Ref: "a.txt"}
	_, outcome, err := s.AcceptPush(ctx, source, store.PushContent{RunID: runID, ParentPath: "/archive", Name: "a.txt", Hash: storetest.FakeHash("a2"), Size: 4, MIMEType: "text/plain"})
	require.NoError(t, err, "a second observation in one run gets its own ordered run")
	assert.Equal(t, "updated", outcome)
	require.NoError(t, s.ValidateMetadata(ctx))
	snapshot := storetest.ExportMetadata(t, s)
	restored := storetest.RestoreMetadata(t, snapshot)
	require.NoError(t, restored.ValidateMetadata(ctx))

	other := photostore.PushSource{Name: "desktop", Ref: "d.txt"}
	_, _, err = s.AcceptPush(ctx, other, store.PushContent{RunID: runID, ParentPath: "/desktop", Name: "d.txt", Hash: storetest.FakeHash("d1"), Size: 3, MIMEType: "text/plain"})
	require.ErrorIs(t, err, corestore.ErrExists, "a run belongs to one push name")
	_, _, err = s.AcceptPush(ctx, other, store.PushContent{RunID: "not-a-uuid", ParentPath: "/desktop", Name: "d.txt", Hash: storetest.FakeHash("d1"), Size: 3, MIMEType: "text/plain"})
	require.ErrorContains(t, err, "push run ID")
}

func TestPushCursorsPageInReferenceOrderAndIncludeAdoptedWatchCursors(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	run := storetest.MustIngestRun(t, s, "watch", "laptop")
	watched, err := s.IngestFileExact(ctx, run, s.RootID(), "b.txt", storetest.FakeHash("b1"), 3, "text/plain", "b.txt", "")
	require.NoError(t, err)
	_, err = s.IngestFileExact(ctx, run, s.RootID(), "c.txt", storetest.FakeHash("c1"), 3, "text/plain", "c.txt", "")
	require.NoError(t, err)
	runID := storetest.TestRunID(t)
	for _, name := range []string{"a.txt", "d.txt"} {
		_, _, err := s.AcceptPush(ctx, photostore.PushSource{Name: "laptop", Ref: name}, store.PushContent{RunID: runID, ParentPath: "/archive", Name: name, Hash: storetest.FakeHash(name[:1] + "1"), Size: 3, MIMEType: "text/plain"})
		require.NoError(t, err)
	}
	_, _, err = s.AcceptPush(ctx, photostore.PushSource{Name: "laptop", Ref: "c.txt"}, store.PushContent{RunID: storetest.TestRunID(t), ParentPath: "/", Name: "c.txt", Hash: storetest.FakeHash("c2"), Size: 4, MIMEType: "text/plain"})
	require.NoError(t, err)
	storetest.MustTrash(t, s, watched.ID, watched.Revision)

	var refs, hashes []string
	var trashed []bool
	after := ""
	for {
		page, err := s.PushCursors(ctx, "laptop", after, 2)
		require.NoError(t, err)
		if len(page) == 0 {
			break
		}
		for _, cursor := range page {
			refs, hashes, trashed = append(refs, cursor.Ref), append(hashes, cursor.Hash), append(trashed, cursor.Trashed)
		}
		after = page[len(page)-1].Ref
	}
	assert.Equal(t, []string{"a.txt", "b.txt", "c.txt", "d.txt"}, refs)
	assert.Equal(t, []string{storetest.FakeHash("a1"), storetest.FakeHash("b1"), storetest.FakeHash("c2"), storetest.FakeHash("d1")}, hashes,
		"a push observation takes precedence over the watch cursor it adopted")
	assert.Equal(t, []bool{false, true, false, false}, trashed)
	_, err = s.PushCursors(ctx, "laptop", "", store.MaxPushCursorPage+1)
	require.Error(t, err)
	empty, err := s.PushCursors(ctx, "nobody", "", 10)
	require.NoError(t, err)
	assert.Empty(t, empty)
}

func TestPushAuditReplaysASharedRunAndAnUpdate(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.SeedInitialAuditAuthority(t, s, s.RootID())
	ctx := t.Context()
	runID := storetest.TestRunID(t)
	for name, seed := range map[string]string{"first.txt": "a1", "second.txt": "b1"} {
		_, _, err := s.AcceptPush(ctx, photostore.PushSource{Name: "laptop", Ref: name}, store.PushContent{RunID: runID, ParentPath: "/archive", Name: name, Hash: storetest.FakeHash(seed), Size: 3, MIMEType: "text/plain"})
		require.NoError(t, err)
	}
	source := photostore.PushSource{Name: "laptop", Ref: "second.txt"}
	_, outcome, err := s.AcceptPush(ctx, source, store.PushContent{RunID: storetest.TestRunID(t), ParentPath: "/archive", Name: "second.txt", Hash: storetest.FakeHash("b2"), Size: 4, MIMEType: "text/plain"})
	require.NoError(t, err)
	assert.Equal(t, "updated", outcome)
	require.NoError(t, s.ValidateMetadata(ctx))
	snapshot := storetest.ExportMetadata(t, s)
	restored := storetest.RestoreMetadata(t, snapshot)
	require.NoError(t, restored.ValidateMetadata(ctx))
	assert.Equal(t, storetest.FakeHash("b2"), requirePushCursor(t, restored, source).Hash)
}
