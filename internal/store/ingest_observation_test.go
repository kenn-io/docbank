package store

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
)

func TestOperationalReimportKeepsVersionAndAddsMembership(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	firstRun, err := s.BeginIngest(ctx, "cli", "First synthetic import")
	require.NoError(t, err)
	first, _, err := s.IngestFile(ctx, firstRun, s.RootID(), "note.txt", fakeHash("a1"),
		4, "text/plain", "/synthetic/note.txt", "")
	require.NoError(t, err)
	secondRun, err := s.BeginIngest(ctx, "cli", "Second synthetic import")
	require.NoError(t, err)
	second, added, err := s.IngestFileWithMembership(ctx, secondRun, s.RootID(), "note.txt",
		fakeHash("a1"), 4, "text/plain", "/synthetic/note.txt", "2025-01-01T00:00:00Z")
	require.NoError(t, err)
	require.False(t, added)
	require.Equal(t, first.ID, second.ID)
	require.Equal(t, first.CurrentVersionID, second.CurrentVersionID)
	require.Equal(t, first.BlobHash, second.BlobHash)
	require.Equal(t, first.Revision+1, second.Revision)
	for _, id := range []string{firstRun.ID(), secondRun.ID()} {
		collection, err := s.CollectionByID(ctx, id)
		require.NoError(t, err)
		require.Equal(t, int64(1), collection.FileCount)
	}

	replayed, replayAdded, err := s.IngestFileWithMembership(ctx, secondRun, s.RootID(), "note.txt",
		fakeHash("a1"), 4, "text/plain", "/synthetic/note.txt", "2025-01-01T00:00:00Z")
	require.NoError(t, err)
	assert.False(t, replayAdded)
	assert.Equal(t, second.Revision, replayed.Revision)
	var facts int64
	require.NoError(t, s.db.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM provenance WHERE node_id=? AND ingest_id=?`, second.ID, secondRun.ID(),
	).Scan(&facts))
	assert.Equal(t, int64(1), facts)
}

func TestMembershipIngestSourceKinds(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"cli", "upload", "filesystem", "custom-source", "watch"} {
		for _, operation := range []string{"create", "reimport", "replace", "planned", "planned exact"} {
			t.Run(kind+"/"+operation, func(t *testing.T) {
				s := newTestStore(t)
				ctx := t.Context()
				seed, err := s.BeginIngest(ctx, kind, "synthetic-initial-import")
				require.NoError(t, err)
				prior, _, err := s.IngestFile(ctx, seed, s.RootID(), "note.txt", fakeHash("a1"),
					4, "text/plain", "note.txt", "")
				require.NoError(t, err)
				var label *string
				if operation == "planned" || operation == "planned exact" {
					label = new("Synthetic import")
				}
				run, err := s.BeginIngestWithLabel(ctx, kind, "synthetic-import", label)
				require.NoError(t, err)
				plan, err := s.PrepareIngestDirectory(ctx, "/new")
				require.NoError(t, err)
				before := exportStoreMetadata(t, s)
				switch operation {
				case "create":
					_, _, err = s.IngestFileWithMembership(ctx, run, s.RootID(), "new.txt",
						fakeHash("b2"), 8, "text/plain", "new.txt", "")
				case "reimport":
					_, _, err = s.IngestFileWithMembership(ctx, run, s.RootID(), "note.txt",
						fakeHash("a1"), 4, "text/plain", "note.txt", "2025-01-01T00:00:00Z")
				case "replace":
					_, _, err = s.ReplaceContentForIngest(ctx, run, prior.ID, prior.Revision,
						fakeHash("b2"), 8, "text/plain", "note.txt", "")
				case "planned":
					_, _, _, err = s.IngestFileWithMembershipPlanned(ctx, run, plan, "new.txt",
						fakeHash("b2"), 8, "text/plain", "new.txt", "")
				case "planned exact":
					_, _, err = s.IngestFileExactPlanned(ctx, run, plan, "new.txt",
						fakeHash("b2"), 8, "text/plain", "new.txt", "")
				}
				require.NoError(t, s.ValidateMetadata(ctx))
				if kind == "watch" {
					require.ErrorContains(t, err, "rejects source kind")
					assert.Equal(t, before, exportStoreMetadata(t, s))
				} else {
					require.NoError(t, err)
					collection, err := s.CollectionByID(ctx, run.ID())
					require.NoError(t, err)
					assert.Equal(t, int64(1), collection.FileCount)
				}
			})
		}
	}
}

func TestReplaceContentForIngestPublishesContentAndMembershipAtomically(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	firstRun, err := s.BeginIngest(ctx, "cli", "First synthetic import")
	require.NoError(t, err)
	first, _, err := s.IngestFile(ctx, firstRun, s.RootID(), "note.txt", fakeHash("a1"),
		4, "text/plain", "/synthetic/note.txt", "")
	require.NoError(t, err)

	secondRun, err := s.BeginIngest(ctx, "cli", "Replacement import")
	require.NoError(t, err)
	receipt, changed, err := s.ReplaceContentForIngest(
		ctx, secondRun, first.ID, first.Revision, fakeHash("b2"), 8,
		"text/markdown", "/synthetic/note.txt", "",
	)
	require.NoError(t, err)
	require.True(t, changed)
	assert.Equal(t, fakeHash("b2"), receipt.Node.BlobHash)
	assert.Equal(t, receipt.Version.ID, receipt.Node.CurrentVersionID)
	assert.Equal(t, first.Revision+2, receipt.Node.Revision)

	thirdRun, err := s.BeginIngest(ctx, "cli", "Unchanged import")
	require.NoError(t, err)
	confirmed, changed, err := s.ReplaceContentForIngest(
		ctx, thirdRun, first.ID, receipt.Node.Revision, fakeHash("b2"), 8,
		"text/markdown", "/synthetic/note.txt", "2025-01-01T00:00:00Z",
	)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, receipt.Version.ID, confirmed.Version.ID)
	assert.Equal(t, receipt.Node.Revision+1, confirmed.Node.Revision)
}

func TestReplaceContentForIngestRollsBackOnLabelConflict(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	label := "Synthetic batch"
	firstRun, err := s.BeginIngestWithLabel(ctx, "cli", "First", &label)
	require.NoError(t, err)
	first, _, err := s.IngestFileWithMembership(
		ctx, firstRun, s.RootID(), "note.txt", fakeHash("a1"), 4,
		"text/plain", "/synthetic/note.txt", "",
	)
	require.NoError(t, err)
	conflictRun, err := s.BeginIngestWithLabel(ctx, "cli", "Conflict", &label)
	require.NoError(t, err)

	_, _, err = s.ReplaceContentForIngest(
		ctx, conflictRun, first.ID, first.Revision, fakeHash("b2"), 8,
		"text/markdown", "/synthetic/note.txt", "",
	)
	require.ErrorIs(t, err, ErrExists)
	unchanged, err := s.NodeByID(ctx, first.ID)
	require.NoError(t, err)
	assert.Equal(t, first, unchanged)
	var versions, ingests int64
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM content_versions WHERE node_id=?),
		(SELECT COUNT(*) FROM ingests WHERE id=?)`, first.ID, conflictRun.ID()).Scan(&versions, &ingests))
	assert.Equal(t, int64(1), versions)
	assert.Zero(t, ingests)
}

func TestReplaceContentForIngestRejectsStaleRevisionBeforePublishingRun(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	firstRun, err := s.BeginIngest(ctx, "cli", "First")
	require.NoError(t, err)
	first, _, err := s.IngestFile(
		ctx, firstRun, s.RootID(), "note.txt", fakeHash("a1"), 4,
		"text/plain", "/synthetic/note.txt", "",
	)
	require.NoError(t, err)
	run, err := s.BeginIngest(ctx, "cli", "Stale")
	require.NoError(t, err)

	_, _, err = s.ReplaceContentForIngest(
		ctx, run, first.ID, first.Revision-1, fakeHash("b2"), 8,
		"text/markdown", "/synthetic/note.txt", "",
	)
	require.ErrorIs(t, err, ErrStaleRevision)
	unchanged, err := s.NodeByID(ctx, first.ID)
	require.NoError(t, err)
	assert.Equal(t, first, unchanged)
	var ingests, facts int64
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM ingests WHERE id=?),
		(SELECT COUNT(*) FROM provenance WHERE ingest_id=?)`, run.ID(), run.ID()).Scan(&ingests, &facts))
	assert.Zero(t, ingests)
	assert.Zero(t, facts)
}

func checkIngestObservationCurrentVersionAndLabel(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprintf("returning mtime/replace=%t", replace), func(t *testing.T) {
			s := open(t)
			ctx := t.Context()
			var node Node
			var last IngestRun
			for i, mtime := range []string{"2025-01-01T00:00:00Z", "2025-01-02T00:00:00Z", "2025-01-01T00:00:00Z"} {
				run, err := s.BeginIngest(ctx, "cli", "Synthetic import")
				require.NoError(t, err)
				run.record.StartedAt = fmt.Sprintf("202%d-01-01T00:00:00.000000000Z", i)
				if replace && i > 0 {
					var receipt ContentWriteReceipt
					receipt, _, err = s.ReplaceContentForIngest(ctx, run, node.ID, node.Revision, fakeHash("a1"), 4, "text/plain", "/source/note.txt", mtime)
					node = receipt.Node
				} else {
					node, _, err = s.IngestFileWithMembership(ctx, run, s.RootID(), "note.txt", fakeHash("a1"), 4, "text/plain", "/source/note.txt", mtime)
				}
				require.NoError(t, err)
				last = run
			}
			collection, err := s.CollectionByID(ctx, last.ID())
			require.NoError(t, err)
			assert.Equal(t, int64(1), collection.FileCount)
			canonical, _, err := document.MarshalSourceMetadataV1(document.SourceMetadataV1{ContractVersion: document.SourceMetadataContractV1})
			require.NoError(t, err)
			_, err = s.PublishSourceMetadata(ctx, node.BlobHash, fakeHash("f1"), canonical)
			require.NoError(t, err)
			view, err := s.NodeSourceMetadataViewByID(ctx, node.ID)
			require.NoError(t, err)
			require.NotNil(t, view.SourceMetadata)
			assert.Equal(t, "2025-01-01T00:00:00Z", view.SourceMetadata.Attachment.FilesystemMTime)
			last, err = s.BeginIngest(ctx, "cli", "Synthetic import")
			require.NoError(t, err)
			last.record.StartedAt = "2023-01-01T00:00:00.000000000Z"
			before := s.WriteRevision()
			if replace {
				_, _, err = s.ReplaceContentForIngest(ctx, last, node.ID, node.Revision, fakeHash("a1"), 4, "text/plain", "/source/note.txt", "2025-01-01T00:00:00Z")
			} else {
				_, _, err = s.IngestFileWithMembership(ctx, last, s.RootID(), "note.txt", fakeHash("a1"), 4, "text/plain", "/source/note.txt", "2025-01-01T00:00:00Z")
			}
			require.NoError(t, err)
			assert.Equal(t, before, s.WriteRevision())
			_, err = s.CollectionByID(ctx, last.ID())
			assert.ErrorIs(t, err, ErrNotFound)
		})
	}
	for _, operation := range []string{"membership", "replace", "labeled-membership", "labeled-replace"} {
		t.Run(operation, func(t *testing.T) {
			s := open(t)
			ctx := t.Context()
			first, err := s.BeginIngest(ctx, "cli", "Synthetic import")
			require.NoError(t, err)
			node, _, err := s.IngestFileWithMembership(ctx, first, s.RootID(), "note.txt", fakeHash("a1"), 4, "text/plain", "/source/note.txt", "")
			require.NoError(t, err)
			if operation == "membership" || operation == "replace" {
				for _, hash := range []string{fakeHash("b2"), fakeHash("a1")} {
					node, _, err = s.ReplaceContent(ctx, node.ID, node.Revision, hash, 4, "text/plain")
					require.NoError(t, err)
				}
			}
			for iteration := range 3 {
				var label *string
				if operation == "labeled-membership" || operation == "labeled-replace" {
					label = new(fmt.Sprintf("label-%d", iteration))
				}
				run, err := s.BeginIngestWithLabel(ctx, "cli", "Synthetic import", label)
				require.NoError(t, err)
				before := node.Revision
				source := "/source/note.txt"
				if iteration == 2 {
					source = "/moved/note.txt"
				}
				switch operation {
				case "membership":
					node, _, err = s.IngestFileWithMembership(ctx, run, s.RootID(), "note.txt", fakeHash("a1"), 4, "text/plain", source, "")
				case "labeled-membership":
					plan, e := s.PrepareIngestDirectory(ctx, "/")
					require.NoError(t, e)
					node, _, _, err = s.IngestFileWithMembershipPlanned(ctx, run, plan, "note.txt", fakeHash("a1"), 4, "text/plain", source, "")
				default:
					var receipt ContentWriteReceipt
					receipt, _, err = s.ReplaceContentForIngest(ctx, run, node.ID, node.Revision, fakeHash("a1"), 4, "text/plain", source, "")
					node = receipt.Node
				}
				require.NoError(t, err)
				collection, err := s.CollectionByID(ctx, run.ID())
				if iteration == 1 && label == nil {
					assert.Equal(t, before, node.Revision)
					assert.ErrorIs(t, err, ErrNotFound)
				} else {
					require.NoError(t, err)
					assert.Equal(t, int64(1), collection.FileCount)
					assert.Equal(t, before+1, node.Revision)
				}
			}
		})
	}
}

func TestIngestObservationSourceHistoryAndClockRollback(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	first, err := s.BeginIngest(ctx, "cli", "Synthetic import")
	require.NoError(t, err)
	first.record.StartedAt = "2099-01-01T00:00:00.000000000Z"
	node, _, err := s.IngestFileWithMembership(ctx, first, s.RootID(), "note.txt", fakeHash("a1"), 4, "text/plain", "/a/note.txt", "2025-01-01T00:00:00Z")
	require.NoError(t, err)
	for _, input := range []struct{ path, mtime string }{
		{"/a/note.txt", "2025-01-02T00:00:00Z"},
		{"/b/note.txt", "2025-01-01T00:00:00Z"},
		{"/a/note.txt", "2025-01-01T00:00:00Z"},
	} {
		run, err := s.BeginIngest(ctx, "cli", "Synthetic import")
		require.NoError(t, err)
		var receipt ContentWriteReceipt
		receipt, _, err = s.ReplaceContentForIngest(ctx, run, node.ID, node.Revision, fakeHash("a1"), 4, "text/plain", input.path, input.mtime)
		require.NoError(t, err)
		node = receipt.Node
		require.True(t, run.Stored())
	}
	run, err := s.BeginIngest(ctx, "cli", "Synthetic import")
	require.NoError(t, err)
	before := s.WriteRevision()
	_, _, err = s.ReplaceContentForIngest(ctx, run, node.ID, node.Revision, fakeHash("a1"), 4, "text/plain", "/a/note.txt", "2025-01-01T00:00:00Z")
	require.NoError(t, err)
	assert.Equal(t, before, s.WriteRevision())
	assert.False(t, run.Stored())
}

func checkIngestReturnsToPreviousSource(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	first, err := s.BeginIngest(ctx, "cli", "Synthetic import")
	require.NoError(t, err)
	node, _, err := s.IngestFileWithMembership(ctx, first, s.RootID(), "note.txt", fakeHash("a1"), 4, "text/plain", "/a/note.txt", "2025-01-01T00:00:00Z")
	require.NoError(t, err)
	for _, path := range []string{"/b/note.txt", "/a/note.txt"} {
		run, err := s.BeginIngest(ctx, "cli", "Synthetic import")
		require.NoError(t, err)
		receipt, _, err := s.ReplaceContentForIngest(ctx, run, node.ID, node.Revision, fakeHash("a1"), 4, "text/plain", path, "2025-01-01T00:00:00Z")
		require.NoError(t, err)
		node = receipt.Node
	}
	canonical, _, err := document.MarshalSourceMetadataV1(document.SourceMetadataV1{ContractVersion: document.SourceMetadataContractV1})
	require.NoError(t, err)
	_, err = s.PublishSourceMetadata(ctx, node.BlobHash, fakeHash("f1"), canonical)
	require.NoError(t, err)
	view, err := s.NodeSourceMetadataViewByID(ctx, node.ID)
	require.NoError(t, err)
	require.NotNil(t, view.SourceMetadata)
	assert.Equal(t, "/a/note.txt", view.SourceMetadata.Attachment.SourcePath)
}

func TestCanonicalSourceSet(t *testing.T) {
	t.Parallel()
	roots := []string{"/b, \"x\"", "/a", "/é", "/a"}
	want := canonicalSourceSet("cli", DescribeSourceSet(roots))
	require.NotEmpty(t, want)
	assert.Equal(t, want, canonicalSourceSet("cli", DescribeSourceSet([]string{"/é", "/a", "/b, \"x\""})))
	assert.NotEqual(t, want, canonicalSourceSet("cli", DescribeSourceSet([]string{"/a"})))
	for _, desc := range []string{"Synthetic import", "[]", `["/a",]`, `["/a" "/b"]`, `["/a", ]`, `[/a]`} {
		assert.Empty(t, canonicalSourceSet("cli", desc), desc)
	}
	assert.Empty(t, canonicalSourceSet("watch", DescribeSourceSet([]string{"/a"})))
}

func TestIngestRepeatedScanOfIdenticalInputsIsNoOp(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	const mtime = "2025-01-01T00:00:00Z"
	scan := func(desc string, paths ...string) (stored bool, revision uint64) {
		run, err := s.BeginIngest(ctx, "cli", desc)
		require.NoError(t, err)
		before := s.WriteRevision()
		for _, path := range paths {
			_, _, err = s.IngestFileWithMembership(ctx, run, s.RootID(), "note.txt", fakeHash("a1"), 4, "text/plain", path, mtime)
			require.NoError(t, err)
		}
		return run.Stored(), before
	}
	both := DescribeSourceSet([]string{"/a", "/b"})
	stored, _ := scan(both, "/a/note.txt", "/b/note.txt")
	require.True(t, stored)

	// Same root set in another order: no write, whichever path is visited first.
	reordered := DescribeSourceSet([]string{"/b", "/a"})
	for _, paths := range [][]string{{"/a/note.txt", "/b/note.txt"}, {"/b/note.txt", "/a/note.txt"}} {
		stored, before := scan(reordered, paths...)
		assert.False(t, stored)
		assert.Equal(t, before, s.WriteRevision())
	}

	// A narrower scan of the other source re-points the source once.
	node, err := s.ChildByName(ctx, s.RootID(), "note.txt")
	require.NoError(t, err)
	canonical, _, err := document.MarshalSourceMetadataV1(document.SourceMetadataV1{ContractVersion: document.SourceMetadataContractV1})
	require.NoError(t, err)
	_, err = s.PublishSourceMetadata(ctx, node.BlobHash, fakeHash("f1"), canonical)
	require.NoError(t, err)
	view, err := s.NodeSourceMetadataViewByID(ctx, node.ID)
	require.NoError(t, err)
	require.NotNil(t, view.SourceMetadata)
	otherRoot := "/a"
	if view.SourceMetadata.Attachment.SourcePath == "/a/note.txt" {
		otherRoot = "/b"
	}
	only := DescribeSourceSet([]string{otherRoot})
	stored, _ = scan(only, otherRoot+"/note.txt")
	assert.True(t, stored)
	stored, before := scan(only, otherRoot+"/note.txt")
	assert.False(t, stored)
	assert.Equal(t, before, s.WriteRevision())

	// Opaque descriptions use global latest: alternating identical paths keep writing.
	stored, _ = scan("Synthetic import", "/a/note.txt", "/b/note.txt")
	assert.True(t, stored)
	stored, _ = scan("Synthetic import", "/a/note.txt", "/b/note.txt")
	assert.True(t, stored)
}

func TestIngestSourceSetReturnsToEarlierMtime(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	desc := DescribeSourceSet([]string{"/a", "/b"})
	require.NotEmpty(t, canonicalSourceSet("cli", desc))
	first, err := s.BeginIngest(ctx, "cli", desc)
	require.NoError(t, err)
	node, _, err := s.IngestFileWithMembership(ctx, first, s.RootID(), "note.txt", fakeHash("a1"), 4, "text/plain", "/a/note.txt", "2025-01-01T00:00:00Z")
	require.NoError(t, err)
	for _, input := range []struct{ path, mtime string }{
		{"/a/note.txt", "2025-01-02T00:00:00Z"},
		{"/b/note.txt", "2025-01-01T00:00:00Z"},
		{"/a/note.txt", "2025-01-01T00:00:00Z"},
	} {
		run, err := s.BeginIngest(ctx, "cli", desc)
		require.NoError(t, err)
		receipt, _, err := s.ReplaceContentForIngest(ctx, run, node.ID, node.Revision, fakeHash("a1"), 4, "text/plain", input.path, input.mtime)
		require.NoError(t, err)
		require.True(t, run.Stored(), "observation %s %s", input.path, input.mtime)
		node = receipt.Node
	}
}

func TestIngestOverlappingRunsObserveCommitOrder(t *testing.T) {
	t.Parallel()
	checkIngestOverlappingRunsObserveCommitOrder(t, newTestStore)
}

func checkIngestOverlappingRunsObserveCommitOrder(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	first, err := s.BeginIngest(ctx, "cli", "Synthetic import")
	require.NoError(t, err)
	first.record.StartedAt = "2020-01-01T00:00:00.000000000Z"
	node, _, err := s.IngestFileWithMembership(ctx, first, s.RootID(), "note.txt", fakeHash("a1"), 4, "text/plain", "/source/note.txt", "2025-01-01T00:00:00Z")
	require.NoError(t, err)
	older, err := s.BeginIngest(ctx, "cli", "Synthetic import")
	require.NoError(t, err)
	newer, err := s.BeginIngest(ctx, "cli", "Synthetic import")
	require.NoError(t, err)
	older.record.StartedAt = "2021-01-01T00:00:00.000000000Z"
	newer.record.StartedAt = "2022-01-01T00:00:00.000000000Z"
	for _, input := range []struct {
		run   IngestRun
		mtime string
	}{{newer, "2025-01-02T00:00:00Z"}, {older, "2025-01-01T00:00:00Z"}} {
		receipt, _, err := s.ReplaceContentForIngest(ctx, input.run, node.ID, node.Revision, fakeHash("a1"), 4, "text/plain", "/source/note.txt", input.mtime)
		require.NoError(t, err)
		node = receipt.Node
	}
	canonical, _, err := document.MarshalSourceMetadataV1(document.SourceMetadataV1{ContractVersion: document.SourceMetadataContractV1})
	require.NoError(t, err)
	_, err = s.PublishSourceMetadata(ctx, node.BlobHash, fakeHash("f1"), canonical)
	require.NoError(t, err)
	view, err := s.NodeSourceMetadataViewByID(ctx, node.ID)
	require.NoError(t, err)
	require.NotNil(t, view.SourceMetadata)
	assert.Equal(t, "2025-01-01T00:00:00Z", view.SourceMetadata.Attachment.FilesystemMTime)
	again, err := s.BeginIngest(ctx, "cli", "Synthetic import")
	require.NoError(t, err)
	_, _, err = s.ReplaceContentForIngest(ctx, again, node.ID, node.Revision, fakeHash("a1"), 4, "text/plain", "/source/note.txt", "2025-01-02T00:00:00Z")
	require.NoError(t, err)
	require.True(t, again.Stored())
}

func TestBeginIngestTimeIgnoresFutureHistory(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	first, err := s.BeginIngest(ctx, "cli", "Synthetic import")
	require.NoError(t, err)
	first.record.StartedAt = "2099-01-01T00:00:00.000000000Z"
	_, _, err = s.IngestFileWithMembership(ctx, first, s.RootID(), "note.txt", fakeHash("a1"), 4, "text/plain", "/source/note.txt", "")
	require.NoError(t, err)
	next, err := s.BeginIngest(ctx, "cli", "Synthetic import")
	require.NoError(t, err)
	assert.Less(t, next.record.StartedAt, first.record.StartedAt)
}
