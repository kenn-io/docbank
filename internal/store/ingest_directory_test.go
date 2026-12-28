package store_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestPlannedIngestRejectsConcurrentLabelWithoutDirectoryAuthority(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	label := "Synthetic review"
	plan, err := s.PrepareIngestDirectory(ctx, "/new/inbox/sub")
	require.NoError(t, err)

	winner, err := s.BeginIngestWithLabel(ctx, "cli", "winner", &label)
	require.NoError(t, err)
	_, _, err = s.IngestFileWithMembership(
		ctx, winner, s.RootID(), "winner.txt", storetest.FakeHash("a1"), 1,
		"text/plain", "/synthetic/winner.txt", "",
	)
	require.NoError(t, err)
	beforeRoot := storetest.MustNode(t, s, s.RootID())
	before := exportStoreMetadata(t, s)

	loser, err := s.BeginIngestWithLabel(ctx, "cli", "loser", &label)
	require.NoError(t, err)
	var resolution photostore.IngestDirectoryResolution
	_, _, resolution, err = s.IngestFileWithMembershipPlanned(
		ctx, loser, plan, "note.txt", storetest.FakeHash("b2"), 1,
		"text/plain", "/synthetic/sub/note.txt", "",
	)
	require.ErrorIs(t, err, corestore.ErrExists)
	assert.Zero(t, resolution)
	assert.True(t, store.IsInitialIngestAdmissionError(err))
	assert.Equal(t, before, exportStoreMetadata(t, s))
	afterRoot := storetest.MustNode(t, s, s.RootID())
	assert.Equal(t, beforeRoot, afterRoot)
	_, err = s.NodeByPath(ctx, "/new")
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestPlannedIngestRejectsAuditActivatedAfterPreparation(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	label := "Synthetic audited review"
	plan, err := s.PrepareIngestDirectory(ctx, "/new/inbox/sub")
	require.NoError(t, err)
	baseline, err := s.PreviewInitialAudit(ctx, s.RootID(), "api", nil)
	require.NoError(t, err)
	_, err = s.EnableInitialAudit(ctx, baseline)
	require.NoError(t, err)
	beforeRoot := storetest.MustNode(t, s, s.RootID())
	before := exportStoreMetadata(t, s)

	run, err := s.BeginIngestWithLabel(ctx, "cli", "audited", &label)
	require.NoError(t, err)
	var resolution photostore.IngestDirectoryResolution
	_, _, resolution, err = s.IngestFileWithMembershipPlanned(
		ctx, run, plan, "note.txt", storetest.FakeHash("a1"), 1,
		"text/plain", "/synthetic/sub/note.txt", "",
	)
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
	assert.Zero(t, resolution)
	assert.True(t, store.IsInitialIngestAdmissionError(err))
	assert.Equal(t, before, exportStoreMetadata(t, s))
	afterRoot := storetest.MustNode(t, s, s.RootID())
	assert.Equal(t, beforeRoot, afterRoot)
	_, err = s.NodeByPath(ctx, "/new")
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestPlannedIngestKeepsResolvedDirectoryIdentity(t *testing.T) {
	t.Parallel()
	t.Run("rename", func(t *testing.T) {
		s := storetest.New(t)
		ctx := t.Context()
		dest, err := s.Mkdir(ctx, s.RootID(), "inbox")
		require.NoError(t, err)
		child, err := s.Mkdir(ctx, dest.ID, "observed-child")
		require.NoError(t, err)
		plan, err := s.PrepareIngestDirectory(ctx, "/inbox/observed-child")
		require.NoError(t, err)
		moved, _, err := s.Move(ctx, child.ID, s.RootID(), "renamed", child.Revision)
		require.NoError(t, err)
		label := "Renamed destination"
		run, err := s.BeginIngestWithLabel(ctx, "cli", "rename", &label)
		require.NoError(t, err)
		node, _, _, err := s.IngestFileWithMembershipPlanned(
			ctx, run, plan, "note.txt", storetest.FakeHash("a1"), 1,
			"text/plain", "/synthetic/note.txt", "",
		)
		require.NoError(t, err)
		require.NotNil(t, node.ParentID)
		assert.Equal(t, moved.ID, *node.ParentID)
		_, err = s.NodeByPath(ctx, "/inbox/observed-child")
		require.ErrorIs(t, err, corestore.ErrNotFound)
		_, err = s.NodeByPath(ctx, "/renamed/note.txt")
		require.NoError(t, err)
	})

	t.Run("trash", func(t *testing.T) {
		s := storetest.New(t)
		ctx := t.Context()
		dest, err := s.Mkdir(ctx, s.RootID(), "inbox")
		require.NoError(t, err)
		plan, err := s.PrepareIngestDirectory(ctx, "/inbox/sub")
		require.NoError(t, err)
		_, _, err = s.Trash(ctx, dest.ID, dest.Revision)
		require.NoError(t, err)
		before := exportStoreMetadata(t, s)
		label := "Trashed destination"
		run, err := s.BeginIngestWithLabel(ctx, "cli", "trash", &label)
		require.NoError(t, err)
		_, _, _, err = s.IngestFileWithMembershipPlanned(
			ctx, run, plan, "note.txt", storetest.FakeHash("a1"), 1,
			"text/plain", "/synthetic/note.txt", "",
		)
		require.ErrorIs(t, err, corestore.ErrNotFound)
		assert.Equal(t, before, exportStoreMetadata(t, s))
		_, err = s.NodeByPath(ctx, "/inbox")
		require.ErrorIs(t, err, corestore.ErrNotFound)
	})
}

func TestFinalizePlannedIngestDirectoriesLeavesNoZeroDocumentReceipt(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	label := "Empty synthetic tree"
	run, err := s.BeginIngestWithLabel(ctx, "cli", "empty", &label)
	require.NoError(t, err)
	plan, err := s.PrepareIngestDirectory(ctx, "/new/inbox/empty")
	require.NoError(t, err)

	err = s.FinalizeIngestDirectories(ctx, run, []photostore.IngestDirectoryPlan{plan})
	require.NoError(t, err)
	storetest.MustNodeAt(t, s, "/new/inbox/empty")
	_, err = s.CollectionByID(ctx, run.ID())
	require.ErrorIs(t, err, corestore.ErrNotFound)
	var ingests, labels, provenance int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM ingests),
		(SELECT COUNT(*) FROM collection_labels),
		(SELECT COUNT(*) FROM provenance)`).Scan(&ingests, &labels, &provenance))
	assert.Zero(t, ingests)
	assert.Zero(t, labels)
	assert.Zero(t, provenance)
}

func TestFinalizePlannedIngestDirectoriesRejectsEmptyOnlyAdmission(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name  string
		setup func(*testing.T, *store.Store, *string)
		want  error
	}{
		{
			name: "label collision",
			setup: func(t *testing.T, s *store.Store, label *string) {
				t.Helper()
				run, err := s.BeginIngestWithLabel(t.Context(), "cli", "winner", label)
				require.NoError(t, err)
				_, _, err = s.IngestFileWithMembership(
					t.Context(), run, s.RootID(), "winner.txt", storetest.FakeHash("a1"), 1,
					"text/plain", "/synthetic/winner.txt", "",
				)
				require.NoError(t, err)
			},
			want: corestore.ErrExists,
		},
		{
			name: "active audit",
			setup: func(t *testing.T, s *store.Store, _ *string) {
				t.Helper()
				plan, err := s.PreviewInitialAudit(t.Context(), s.RootID(), "api", nil)
				require.NoError(t, err)
				_, err = s.EnableInitialAudit(t.Context(), plan)
				require.NoError(t, err)
			},
			want: corestore.ErrAuditMutationUnsupported,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := storetest.New(t)
			label := "Empty admission"
			plan, err := s.PrepareIngestDirectory(t.Context(), "/new/inbox/empty")
			require.NoError(t, err)
			test.setup(t, s, &label)
			before := exportStoreMetadata(t, s)
			run, err := s.BeginIngestWithLabel(t.Context(), "cli", "empty loser", &label)
			require.NoError(t, err)

			err = s.FinalizeIngestDirectories(
				t.Context(), run, []photostore.IngestDirectoryPlan{plan},
			)
			require.ErrorIs(t, err, test.want)
			assert.True(t, store.IsInitialIngestAdmissionError(err))
			assert.Equal(t, before, exportStoreMetadata(t, s))
			_, err = s.NodeByPath(t.Context(), "/new")
			require.ErrorIs(t, err, corestore.ErrNotFound)
		})
	}
}

func TestPlannedExactConflictIsNotLabelAdmissionRejection(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	plan, err := s.PrepareIngestDirectory(ctx, "/new/inbox")
	require.NoError(t, err)
	parent, err := s.MkdirAll(ctx, "/new/inbox")
	require.NoError(t, err)
	storetest.MustFile(t, s, parent.ID, "note.txt", storetest.FakeHash("a1"), 1, "text/plain")
	label := "Exact create"
	run, err := s.BeginIngestWithLabel(ctx, "cli", "exact", &label)
	require.NoError(t, err)

	_, _, err = s.IngestFileExactPlanned(
		ctx, run, plan, "note.txt", storetest.FakeHash("b2"), 1,
		"text/plain", "/synthetic/note.txt", "",
	)
	require.ErrorIs(t, err, corestore.ErrExists)
	assert.False(t, store.IsInitialIngestAdmissionError(err))
	_, err = s.NodeByPath(ctx, "/new/inbox/note (2).txt")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, err = s.CollectionByID(ctx, run.ID())
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestIngestDirectoryResolutionKeepsSharedParentIdentity(t *testing.T) {
	t.Parallel()
	for _, mutation := range []string{"move", "trash"} {
		t.Run(mutation, func(t *testing.T) {
			s := storetest.New(t)
			ctx := t.Context()
			parentPlan, err := s.PrepareIngestDirectory(ctx, "/new/inbox/source")
			require.NoError(t, err)
			emptyPlan, err := s.ExtendIngestDirectory(ctx, parentPlan, "a-empty")
			require.NoError(t, err)
			siblingPlan, err := s.ExtendIngestDirectory(ctx, parentPlan, "sibling")
			require.NoError(t, err)
			label := "Common prefix " + mutation
			run, err := s.BeginIngestWithLabel(ctx, "cli", mutation, &label)
			require.NoError(t, err)
			_, _, resolution, err := s.IngestFileWithMembershipPlanned(
				ctx, run, parentPlan, "note.txt", storetest.FakeHash("a1"), 1,
				"text/plain", "/synthetic/note.txt", "",
			)
			require.NoError(t, err)
			resolvedParent := resolution.Rebase(parentPlan)
			parentID, ok := resolvedParent.ResolvedID()
			require.True(t, ok)
			emptyPlan = resolution.Rebase(emptyPlan)
			siblingPlan = resolution.Rebase(siblingPlan)
			parent := storetest.MustNode(t, s, parentID)
			if mutation == "move" {
				_, _, err = s.Move(ctx, parent.ID, s.RootID(), "moved-source", parent.Revision)
			} else {
				_, _, err = s.Trash(ctx, parent.ID, parent.Revision)
			}
			require.NoError(t, err)
			beforeFinalize := exportStoreMetadata(t, s)

			err = s.FinalizeIngestDirectories(
				ctx, run, []photostore.IngestDirectoryPlan{emptyPlan, siblingPlan},
			)
			if mutation == "move" {
				require.NoError(t, err)
				storetest.MustNodeAt(t, s, "/moved-source/a-empty")
				storetest.MustNodeAt(t, s, "/moved-source/sibling")
			} else {
				require.ErrorIs(t, err, corestore.ErrNotFound)
				assert.Equal(t, beforeFinalize, exportStoreMetadata(t, s))
			}
			_, err = s.NodeByPath(ctx, "/new/inbox/source")
			require.ErrorIs(t, err, corestore.ErrNotFound)
		})
	}
}

func exportStoreMetadata(t *testing.T, s *store.Store) string {
	t.Helper()
	exported := storetest.ExportMetadata(t, s)
	return string(exported)
}
