package store_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestOperationalReimportKeepsVersionAndAddsMembership(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	firstRun := storetest.MustIngestRun(t, s, "cli", "First synthetic import")
	first, _, err := s.IngestFile(ctx, firstRun, s.RootID(), "note.txt", storetest.FakeHash("a1"),
		4, "text/plain", "/synthetic/note.txt", "")
	require.NoError(t, err)
	secondRun := storetest.MustIngestRun(t, s, "cli", "Second synthetic import")
	second, added, err := s.IngestFileWithMembership(ctx, secondRun, s.RootID(), "note.txt",
		storetest.FakeHash("a1"), 4, "text/plain", "/synthetic/note.txt", "2025-01-01T00:00:00Z")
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
		storetest.FakeHash("a1"), 4, "text/plain", "/synthetic/note.txt", "2025-01-01T00:00:00Z")
	require.NoError(t, err)
	assert.False(t, replayAdded)
	assert.Equal(t, second.Revision, replayed.Revision)
	var facts int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM provenance WHERE node_id=? AND ingest_id=?`, second.ID, secondRun.ID(),
	).Scan(&facts))
	assert.Equal(t, int64(1), facts)
}

func TestMembershipIngestSourceKinds(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"cli", "upload", "filesystem", "custom-source", "watch"} {
		for _, operation := range []string{"create", "reimport", "replace", "planned", "planned exact"} {
			t.Run(kind+"/"+operation, func(t *testing.T) {
				s := storetest.New(t)
				ctx := t.Context()
				seed := storetest.MustIngestRun(t, s, kind, "synthetic-initial-import")
				prior, _, err := s.IngestFile(ctx, seed, s.RootID(), "note.txt", storetest.FakeHash("a1"),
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
						storetest.FakeHash("b2"), 8, "text/plain", "new.txt", "")
				case "reimport":
					_, _, err = s.IngestFileWithMembership(ctx, run, s.RootID(), "note.txt",
						storetest.FakeHash("a1"), 4, "text/plain", "note.txt", "2025-01-01T00:00:00Z")
				case "replace":
					_, _, err = s.ReplaceContentForIngest(ctx, run, prior.ID, prior.Revision,
						storetest.FakeHash("b2"), 8, "text/plain", "note.txt", "")
				case "planned":
					_, _, _, err = s.IngestFileWithMembershipPlanned(ctx, run, plan, "new.txt",
						storetest.FakeHash("b2"), 8, "text/plain", "new.txt", "")
				case "planned exact":
					_, _, err = s.IngestFileExactPlanned(ctx, run, plan, "new.txt",
						storetest.FakeHash("b2"), 8, "text/plain", "new.txt", "")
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
	s := storetest.New(t)
	ctx := t.Context()
	firstRun := storetest.MustIngestRun(t, s, "cli", "First synthetic import")
	first, _, err := s.IngestFile(ctx, firstRun, s.RootID(), "note.txt", storetest.FakeHash("a1"),
		4, "text/plain", "/synthetic/note.txt", "")
	require.NoError(t, err)

	secondRun := storetest.MustIngestRun(t, s, "cli", "Replacement import")
	receipt, changed, err := s.ReplaceContentForIngest(
		ctx, secondRun, first.ID, first.Revision, storetest.FakeHash("b2"), 8,
		"text/markdown", "/synthetic/note.txt", "",
	)
	require.NoError(t, err)
	require.True(t, changed)
	assert.Equal(t, storetest.FakeHash("b2"), receipt.Node.BlobHash)
	assert.Equal(t, receipt.Version.ID, receipt.Node.CurrentVersionID)
	assert.Equal(t, first.Revision+2, receipt.Node.Revision)

	thirdRun := storetest.MustIngestRun(t, s, "cli", "Unchanged import")
	confirmed, changed, err := s.ReplaceContentForIngest(
		ctx, thirdRun, first.ID, receipt.Node.Revision, storetest.FakeHash("b2"), 8,
		"text/markdown", "/synthetic/note.txt", "2025-01-01T00:00:00Z",
	)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, receipt.Version.ID, confirmed.Version.ID)
	assert.Equal(t, receipt.Node.Revision+1, confirmed.Node.Revision)
}

func TestReplaceContentForIngestRollsBackOnLabelConflict(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	label := "Synthetic batch"
	firstRun, err := s.BeginIngestWithLabel(ctx, "cli", "First", &label)
	require.NoError(t, err)
	first, _, err := s.IngestFileWithMembership(
		ctx, firstRun, s.RootID(), "note.txt", storetest.FakeHash("a1"), 4,
		"text/plain", "/synthetic/note.txt", "",
	)
	require.NoError(t, err)
	conflictRun, err := s.BeginIngestWithLabel(ctx, "cli", "Conflict", &label)
	require.NoError(t, err)

	_, _, err = s.ReplaceContentForIngest(
		ctx, conflictRun, first.ID, first.Revision, storetest.FakeHash("b2"), 8,
		"text/markdown", "/synthetic/note.txt", "",
	)
	require.ErrorIs(t, err, corestore.ErrExists)
	unchanged := storetest.MustNode(t, s, first.ID)
	assert.Equal(t, first, unchanged)
	var versions, ingests int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM content_versions WHERE node_id=?),
		(SELECT COUNT(*) FROM ingests WHERE id=?)`, first.ID, conflictRun.ID()).Scan(&versions, &ingests))
	assert.Equal(t, int64(1), versions)
	assert.Zero(t, ingests)
}

func TestReplaceContentForIngestRejectsStaleRevisionBeforePublishingRun(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	firstRun := storetest.MustIngestRun(t, s, "cli", "First")
	first, _, err := s.IngestFile(
		ctx, firstRun, s.RootID(), "note.txt", storetest.FakeHash("a1"), 4,
		"text/plain", "/synthetic/note.txt", "",
	)
	require.NoError(t, err)
	run := storetest.MustIngestRun(t, s, "cli", "Stale")

	_, _, err = s.ReplaceContentForIngest(
		ctx, run, first.ID, first.Revision-1, storetest.FakeHash("b2"), 8,
		"text/markdown", "/synthetic/note.txt", "",
	)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	unchanged := storetest.MustNode(t, s, first.ID)
	assert.Equal(t, first, unchanged)
	var ingests, facts int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM ingests WHERE id=?),
		(SELECT COUNT(*) FROM provenance WHERE ingest_id=?)`, run.ID(), run.ID()).Scan(&ingests, &facts))
	assert.Zero(t, ingests)
	assert.Zero(t, facts)
}

func checkIngestObservationCurrentVersionAndLabel(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprintf("returning mtime/replace=%t", replace), func(t *testing.T) {
			s := open(t)
			ctx := t.Context()
			var node corestore.Node
			var last photostore.IngestRun
			for i, input := range []struct{ path, mtime string }{{"/source/note.txt", "2025-01-01T00:00:00Z"}, {"/source/note.txt", "2025-01-02T00:00:00Z"}, {"/other/note.txt", "2025-01-01T00:00:00Z"}, {"/source/note.txt", "2025-01-01T00:00:00Z"}} {
				run, err := s.BeginIngest(ctx, "cli", "Synthetic import")
				require.NoError(t, err)
				if replace && i == 0 {
					run.Record.StartedAt = "2099-01-01T00:00:00.000000000Z"
				}
				if replace && i > 0 {
					var receipt corestore.ContentWriteReceipt
					receipt, _, err = s.ReplaceContentForIngest(ctx, run, node.ID, node.Revision, storetest.FakeHash("a1"), 4, "text/plain", input.path, input.mtime)
					node = receipt.Node
				} else {
					node, _, err = s.IngestFileWithMembership(ctx, run, s.RootID(), "note.txt", storetest.FakeHash("a1"), 4, "text/plain", input.path, input.mtime)
				}
				require.NoError(t, err)
				last = run
			}
			collection, err := s.CollectionByID(ctx, last.ID())
			require.NoError(t, err)
			assert.Equal(t, int64(1), collection.FileCount)
			canonical, _, err := document.MarshalSourceMetadataV1(document.SourceMetadataV1{ContractVersion: document.SourceMetadataContractV1})
			require.NoError(t, err)
			_, err = s.PublishSourceMetadata(ctx, node.BlobHash, storetest.FakeHash("f1"), canonical)
			require.NoError(t, err)
			view, err := s.NodeSourceMetadataViewByID(ctx, node.ID)
			require.NoError(t, err)
			require.NotNil(t, view.SourceMetadata)
			assert.Equal(t, "2025-01-01T00:00:00Z", view.SourceMetadata.Attachment.FilesystemMTime)
			assert.Equal(t, "/source/note.txt", view.SourceMetadata.Attachment.SourcePath)
			last, err = s.BeginIngest(ctx, "cli", "Synthetic import")
			require.NoError(t, err)
			before := s.WriteRevision()
			if replace {
				_, _, err = s.ReplaceContentForIngest(ctx, last, node.ID, node.Revision, storetest.FakeHash("a1"), 4, "text/plain", "/source/note.txt", "2025-01-01T00:00:00Z")
			} else {
				_, _, err = s.IngestFileWithMembership(ctx, last, s.RootID(), "note.txt", storetest.FakeHash("a1"), 4, "text/plain", "/source/note.txt", "2025-01-01T00:00:00Z")
			}
			require.NoError(t, err)
			assert.Equal(t, before, s.WriteRevision())
			_, err = s.CollectionByID(ctx, last.ID())
			assert.ErrorIs(t, err, corestore.ErrNotFound)
		})
	}
	for _, operation := range []string{"membership", "replace", "labeled-membership", "labeled-replace"} {
		t.Run(operation, func(t *testing.T) {
			s := open(t)
			ctx := t.Context()
			first, err := s.BeginIngest(ctx, "cli", "Synthetic import")
			require.NoError(t, err)
			node, _, err := s.IngestFileWithMembership(ctx, first, s.RootID(), "note.txt", storetest.FakeHash("a1"), 4, "text/plain", "/source/note.txt", "")
			require.NoError(t, err)
			if operation == "membership" || operation == "replace" {
				for _, hash := range []string{storetest.FakeHash("b2"), storetest.FakeHash("a1")} {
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
					node, _, err = s.IngestFileWithMembership(ctx, run, s.RootID(), "note.txt", storetest.FakeHash("a1"), 4, "text/plain", source, "")
				case "labeled-membership":
					plan, e := s.PrepareIngestDirectory(ctx, "/")
					require.NoError(t, e)
					node, _, _, err = s.IngestFileWithMembershipPlanned(ctx, run, plan, "note.txt", storetest.FakeHash("a1"), 4, "text/plain", source, "")
				default:
					var receipt corestore.ContentWriteReceipt
					receipt, _, err = s.ReplaceContentForIngest(ctx, run, node.ID, node.Revision, storetest.FakeHash("a1"), 4, "text/plain", source, "")
					node = receipt.Node
				}
				require.NoError(t, err)
				collection, err := s.CollectionByID(ctx, run.ID())
				if iteration == 1 && label == nil {
					assert.Equal(t, before, node.Revision)
					assert.ErrorIs(t, err, corestore.ErrNotFound)
				} else {
					require.NoError(t, err)
					assert.Equal(t, int64(1), collection.FileCount)
					assert.Equal(t, before+1, node.Revision)
				}
			}
		})
	}
}

func TestCanonicalSourceSet(t *testing.T) {
	t.Parallel()
	for _, desc := range []string{"Synthetic import", "[]", `["/a",]`, `["/a" "/b"]`, `["/a", ]`, `[/a]`} {
		assert.Empty(t, photostore.CanonicalSourceSet("cli", desc), desc)
	}
	assert.Empty(t, photostore.CanonicalSourceSet("watch", photostore.DescribeSourceSet([]string{"/a"})))
}

func TestIngestRepeatedScanOfIdenticalInputsIsNoOp(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	const mtime = "2025-01-01T00:00:00Z"
	scan := func(desc string, paths ...string) (stored bool, revision uint64) {
		run := storetest.MustIngestRun(t, s, "cli", desc)
		before := s.WriteRevision()
		for _, path := range paths {
			_, _, err := s.IngestFileWithMembership(ctx, run, s.RootID(), "note.txt", storetest.FakeHash("a1"), 4, "text/plain", path, mtime)
			require.NoError(t, err)
		}
		return run.Stored(), before
	}
	both := photostore.DescribeSourceSet([]string{"/a", "/b"})
	stored, _ := scan(both, "/a/note.txt", "/b/note.txt")
	require.True(t, stored)

	// Reordering the same roots stays silent, whichever path is visited first.
	reordered := photostore.DescribeSourceSet([]string{"/b", "/a"})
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
	_, err = s.PublishSourceMetadata(ctx, node.BlobHash, storetest.FakeHash("f1"), canonical)
	require.NoError(t, err)
	view, err := s.NodeSourceMetadataViewByID(ctx, node.ID)
	require.NoError(t, err)
	require.NotNil(t, view.SourceMetadata)
	stored, before := scan("single source", view.SourceMetadata.Attachment.SourcePath)
	assert.False(t, stored)
	assert.Equal(t, before, s.WriteRevision())
	otherRoot := "/a"
	if view.SourceMetadata.Attachment.SourcePath == "/a/note.txt" {
		otherRoot = "/b"
	}
	only := photostore.DescribeSourceSet([]string{otherRoot})
	stored, _ = scan(only, otherRoot+"/note.txt")
	assert.True(t, stored)
	stored, before = scan(only, otherRoot+"/note.txt")
	assert.False(t, stored)
	assert.Equal(t, before, s.WriteRevision())
}

func TestIngestSourceSetReturnsToEarlierMtime(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	desc := photostore.DescribeSourceSet([]string{"/a", "/b"})
	first := storetest.MustIngestRun(t, s, "cli", desc)
	node, _, err := s.IngestFileWithMembership(ctx, first, s.RootID(), "note.txt", storetest.FakeHash("a1"), 4, "text/plain", "/a/note.txt", "2025-01-01T00:00:00Z")
	require.NoError(t, err)
	for _, input := range []struct{ path, mtime string }{
		{"/a/note.txt", "2025-01-02T00:00:00Z"},
		{"/b/note.txt", "2025-01-01T00:00:00Z"},
		{"/a/note.txt", "2025-01-01T00:00:00Z"},
	} {
		run := storetest.MustIngestRun(t, s, "cli", desc)
		receipt, _, err := s.ReplaceContentForIngest(ctx, run, node.ID, node.Revision, storetest.FakeHash("a1"), 4, "text/plain", input.path, input.mtime)
		require.NoError(t, err)
		require.True(t, run.Stored(), "observation %s %s", input.path, input.mtime)
		node = receipt.Node
	}
}

func checkIngestOverlappingRunsObserveCommitOrder(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	first := storetest.MustIngestRun(t, s, "cli", "Synthetic import")
	first.Record.StartedAt = "2020-01-01T00:00:00.000000000Z"
	node, _, err := s.IngestFileWithMembership(ctx, first, s.RootID(), "note.txt", storetest.FakeHash("a1"), 4, "text/plain", "/source/note.txt", "2025-01-01T00:00:00Z")
	require.NoError(t, err)
	older := storetest.MustIngestRun(t, s, "cli", "Synthetic import")
	newer := storetest.MustIngestRun(t, s, "cli", "Synthetic import")
	older.Record.StartedAt = "2021-01-01T00:00:00.000000000Z"
	newer.Record.StartedAt = "2022-01-01T00:00:00.000000000Z"
	for _, input := range []struct {
		run   photostore.IngestRun
		mtime string
	}{{newer, "2025-01-02T00:00:00Z"}, {older, "2025-01-01T00:00:00Z"}} {
		receipt, _, err := s.ReplaceContentForIngest(ctx, input.run, node.ID, node.Revision, storetest.FakeHash("a1"), 4, "text/plain", "/source/note.txt", input.mtime)
		require.NoError(t, err)
		node = receipt.Node
	}
	canonical, _, err := document.MarshalSourceMetadataV1(document.SourceMetadataV1{ContractVersion: document.SourceMetadataContractV1})
	require.NoError(t, err)
	_, err = s.PublishSourceMetadata(ctx, node.BlobHash, storetest.FakeHash("f1"), canonical)
	require.NoError(t, err)
	view, err := s.NodeSourceMetadataViewByID(ctx, node.ID)
	require.NoError(t, err)
	require.NotNil(t, view.SourceMetadata)
	assert.Equal(t, "2025-01-01T00:00:00Z", view.SourceMetadata.Attachment.FilesystemMTime)
	again := storetest.MustIngestRun(t, s, "cli", "Synthetic import")
	_, _, err = s.ReplaceContentForIngest(ctx, again, node.ID, node.Revision, storetest.FakeHash("a1"), 4, "text/plain", "/source/note.txt", "2025-01-02T00:00:00Z")
	require.NoError(t, err)
	require.True(t, again.Stored())
}
