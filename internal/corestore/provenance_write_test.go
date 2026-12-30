package corestore_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/storetest"
)

func TestAppendNodeProvenanceAppendsAndFencesHistory(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	run := storetest.MustIngestRun(t, s, "cli", "/source")
	node, err := s.IngestFileExact(ctx, run, s.RootID(), "report.txt", storetest.FakeHash("a1"),
		7, "text/plain", "/source/report.txt", "")
	require.NoError(t, err)

	mtime := "2026-08-26T12:00:00Z"
	first, err := s.AppendNodeProvenance(ctx, corestore.ProvenanceAppendInput{
		NodeID: node.ID, IfRevision: node.Revision, SourceKind: "agent",
		SourceDescription: "triage", OriginalPath: "laptop/Downloads/report.txt",
		OriginalMTime: &mtime,
	})
	require.NoError(t, err)
	assert.Equal(t, node.Revision+1, first.Node.Revision)
	assert.Equal(t, "/report.txt", first.Path)
	assert.Equal(t, "agent", first.Fact.SourceKind)
	assert.True(t, first.Fact.Active)

	second, err := s.AppendNodeProvenance(ctx, corestore.ProvenanceAppendInput{
		NodeID: node.ID, IfRevision: first.Node.Revision, SourceKind: "agent",
		SourceDescription: "reconcile", OriginalPath: "drive/report.txt",
		Supersedes: &first.Fact.Identity,
	})
	require.NoError(t, err)
	assert.Equal(t, first.Node.Revision+1, second.Node.Revision)
	assert.Equal(t, &first.Fact.Identity, second.Fact.Supersedes)

	page, err := s.NodeProvenance(ctx, node.ID, 10, 0)
	require.NoError(t, err)
	require.Len(t, page.Items, 3)
	active := make(map[string]bool, len(page.Items))
	for _, item := range page.Items {
		active[item.Identity] = item.Active
	}
	assert.True(t, active[second.Fact.Identity])
	assert.False(t, active[first.Fact.Identity])
	_, err = s.AppendNodeProvenance(ctx, corestore.ProvenanceAppendInput{
		NodeID: node.ID, IfRevision: first.Node.Revision, SourceKind: "agent",
		SourceDescription: "stale", OriginalPath: "stale",
	})
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	_, err = s.AppendNodeProvenance(ctx, corestore.ProvenanceAppendInput{
		NodeID: node.ID, IfRevision: second.Node.Revision, SourceKind: "agent",
		SourceDescription: "bad", OriginalPath: "bad", Supersedes: &first.Fact.Identity,
	})
	require.ErrorIs(t, err, corestore.ErrProvenanceMismatch)
	_, err = s.AppendNodeProvenance(ctx, corestore.ProvenanceAppendInput{
		NodeID: s.RootID(), IfRevision: 1, SourceKind: "agent",
		SourceDescription: "dir", OriginalPath: "dir",
	})
	require.ErrorIs(t, err, corestore.ErrNotFile)
	other := storetest.MustFile(t, s, s.RootID(), "other.txt", storetest.FakeHash("b2"), 7, "text/plain")
	_, err = s.AppendNodeProvenance(ctx, corestore.ProvenanceAppendInput{
		NodeID: other.ID, IfRevision: other.Revision, SourceKind: "agent",
		SourceDescription: "cross-node", OriginalPath: "other", Supersedes: &second.Fact.Identity,
	})
	require.ErrorIs(t, err, corestore.ErrProvenanceMismatch)
	_, err = s.AppendNodeProvenance(ctx, corestore.ProvenanceAppendInput{
		NodeID: 99999, IfRevision: 1, SourceKind: "agent",
		SourceDescription: "missing", OriginalPath: "missing",
	})
	require.ErrorIs(t, err, corestore.ErrNotFound)
	require.NoError(t, s.ValidateMetadata(ctx))
}

// TestAppendNodeProvenanceWatchKindStaysEvidenceOnly pins the generic-source
// negative space: appending a fact whose caller-supplied kind is "watch"
// records the evidence string and nothing operational; no watch_sources row
// appears, because the internal ingest run is namespaced under "embedded:".
func TestAppendNodeProvenanceWatchKindStaysEvidenceOnly(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	run := storetest.MustIngestRun(t, s, "cli", "/source")
	node, err := s.IngestFileExact(ctx, run, s.RootID(), "watched.txt", storetest.FakeHash("w1"),
		4, "text/plain", "/source/watched.txt", "")
	require.NoError(t, err)

	appended, err := s.AppendNodeProvenance(ctx, corestore.ProvenanceAppendInput{
		NodeID: node.ID, IfRevision: node.Revision, SourceKind: "watch",
		SourceDescription: "inbox sweep", OriginalPath: "inbox/watched.txt",
	})
	require.NoError(t, err)
	assert.Equal(t, "watch", appended.Fact.SourceKind, "the evidence string reads back verbatim")

	var watchRows int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM watch_sources`).Scan(&watchRows))
	assert.Zero(t, watchRows, "a watch-kind fact must not create operational watch state")
}

func TestAppendNodeProvenanceRejectsMissingPredecessor(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	// CreateFile leaves the node with no provenance facts at all, so the
	// supersedes target cannot exist anywhere; the append must fail before
	// writing and leave node revision and history untouched.
	node := storetest.MustFile(t, s, s.RootID(), "bare.txt", storetest.FakeHash("c3"), 5, "text/plain")
	missing := storetest.FakeHash("no-such-fact")
	_, err := s.AppendNodeProvenance(ctx, corestore.ProvenanceAppendInput{
		NodeID: node.ID, IfRevision: node.Revision, SourceKind: "agent",
		SourceDescription: "orphan correction", OriginalPath: "laptop/bare.txt",
		Supersedes: &missing,
	})
	require.ErrorIs(t, err, corestore.ErrProvenanceMismatch)
	require.ErrorContains(t, err, "was not found")

	refreshed := storetest.MustNode(t, s, node.ID)
	assert.Equal(t, node.Revision, refreshed.Revision, "failed append must not advance the revision")
	page, err := s.NodeProvenance(ctx, node.ID, 10, 0)
	require.NoError(t, err)
	assert.Empty(t, page.Items, "failed append must not record a fact")
}

func TestAppendNodeProvenancePreservesOperationalIngest(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"cli", "watch"} {
		t.Run(kind, func(t *testing.T) {
			s := storetest.New(t)
			ctx := t.Context()
			run := storetest.MustIngestRun(t, s, kind, "source")
			originalPath := "/source/report.txt"
			if kind == "watch" {
				originalPath = "report.txt"
			}
			node, added, err := s.IngestFile(ctx, run, s.RootID(), "report.txt", storetest.FakeHash("a1"),
				7, "text/plain", originalPath, "")
			require.NoError(t, err)
			require.True(t, added)
			storetest.SeedInitialAuditAuthority(t, s, s.RootID())
			page, err := s.NodeProvenance(ctx, node.ID, 10, 0)
			require.NoError(t, err)
			require.Len(t, page.Items, 1)
			before := storetest.ExportMetadata(t, s)

			_, err = s.AppendNodeProvenance(ctx, corestore.ProvenanceAppendInput{
				NodeID: node.ID, IfRevision: node.Revision, SourceKind: "agent",
				SourceDescription: "reconcile", OriginalPath: "opaque://report",
				Supersedes: &page.Items[0].Identity,
			})
			require.ErrorIs(t, err, corestore.ErrProvenanceMismatch)
			after := storetest.ExportMetadata(t, s)
			assert.Equal(t, string(before), string(after), "rejection must leave all metadata unchanged")

			appended, err := s.AppendNodeProvenance(ctx, corestore.ProvenanceAppendInput{
				NodeID: node.ID, IfRevision: node.Revision, SourceKind: "agent",
				SourceDescription: "reconcile", OriginalPath: "opaque://report",
			})
			require.NoError(t, err)
			_, err = s.AppendNodeProvenance(ctx, corestore.ProvenanceAppendInput{
				NodeID: node.ID, IfRevision: appended.Node.Revision, SourceKind: "agent",
				SourceDescription: "correction", OriginalPath: "opaque://corrected",
				Supersedes: &appended.Fact.Identity,
			})
			require.NoError(t, err)
			retryRun := storetest.MustIngestRun(t, s, kind, "source")
			retry, added, err := s.IngestFile(ctx, retryRun, s.RootID(), "report.txt", storetest.FakeHash("a1"),
				7, "text/plain", originalPath, "")
			require.NoError(t, err)
			assert.False(t, added)
			assert.Equal(t, node.ID, retry.ID)
			require.NoError(t, s.ValidateMetadata(ctx))
		})
	}
}

func TestAppendNodeProvenanceReturnsEmptyPathForTrashedNodes(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	trashRoot := storetest.MustFile(t, s, s.RootID(), "trash-root.txt", storetest.FakeHash("a1"), 1, "text/plain")
	trashedRoot := storetest.MustTrash(t, s, trashRoot.ID, trashRoot.Revision)
	appendedRoot, err := s.AppendNodeProvenance(ctx, corestore.ProvenanceAppendInput{
		NodeID: trashedRoot.ID, IfRevision: trashedRoot.Revision, SourceKind: "agent",
		SourceDescription: "trash-root", OriginalPath: "opaque://trash-root",
	})
	require.NoError(t, err)
	assert.Empty(t, appendedRoot.Path)
	assert.NotNil(t, appendedRoot.Node.TrashedAt)

	directory := storetest.MustDir(t, s, s.RootID(), "trash-parent")
	child := storetest.MustFile(t, s, directory.ID, "child.txt", storetest.FakeHash("b2"), 1, "text/plain")
	directory = storetest.MustNode(t, s, directory.ID)
	storetest.MustTrash(t, s, directory.ID, directory.Revision)
	trashedChild := storetest.MustNode(t, s, child.ID)
	appendedChild, err := s.AppendNodeProvenance(ctx, corestore.ProvenanceAppendInput{
		NodeID: trashedChild.ID, IfRevision: trashedChild.Revision, SourceKind: "agent",
		SourceDescription: "trash-child", OriginalPath: "opaque://trash-child",
	})
	require.NoError(t, err)
	assert.Empty(t, appendedChild.Path)
	assert.NotNil(t, appendedChild.Node.TrashedAt)
}

func TestAppendNodeProvenanceRejectsInvalidOriginalMTime(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	node := storetest.MustFile(t, s, s.RootID(), "report.txt", storetest.FakeHash("a1"), 1, "text/plain")
	for _, value := range []string{"not-a-time", "2026-08-26T14:00:00+02:00", ""} {
		_, err := s.AppendNodeProvenance(t.Context(), corestore.ProvenanceAppendInput{
			NodeID: node.ID, IfRevision: node.Revision, SourceKind: "agent",
			SourceDescription: "invalid-time", OriginalPath: "opaque://report", OriginalMTime: &value,
		})
		require.ErrorIs(t, err, corestore.ErrInvalidProvenanceTime)
	}
}

func TestAppendNodeProvenanceAuditedRoundTrips(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.SeedMetadataRoundTrip(t, s)
	scope := storetest.MustNodeAt(t, s, "/Projects")
	target := storetest.MustNodeAt(t, s, "/Projects/report.txt")
	storetest.SeedInitialAuditAuthority(t, s, scope.ID)

	appended, err := s.AppendNodeProvenance(t.Context(), corestore.ProvenanceAppendInput{
		NodeID: target.ID, IfRevision: target.Revision, SourceKind: "agent",
		SourceDescription: "reconcile", OriginalPath: "opaque://report",
	})
	require.NoError(t, err)
	require.NoError(t, s.ValidateMetadata(t.Context()))
	exported := storetest.ExportMetadata(t, s)
	restored := storetest.RestoreMetadata(t, exported)
	require.NoError(t, restored.ValidateMetadata(t.Context()))
	page, err := restored.NodeProvenance(t.Context(), target.ID, 10, 0)
	require.NoError(t, err)
	assert.Equal(t, appended.Fact.Identity, page.Items[0].Identity)
}

func TestImportedMixedCaseEmbeddedProvenanceCanBeCorrected(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	source := storetest.New(t)
	run := storetest.MustIngestRun(t, source, "Embedded:agent", "Synthetic application evidence")
	node, err := source.IngestFileExact(ctx, run, source.RootID(), "report.txt", storetest.FakeHash("a1"),
		7, "text/plain", "/synthetic/report.txt", "")
	require.NoError(t, err)
	exported := storetest.ExportMetadata(t, source)
	target := storetest.RestoreMetadata(t, exported)
	storetest.SeedInitialAuditAuthority(t, target, target.RootID())
	_, err = target.CollectionByID(ctx, run.ID())
	require.ErrorIs(t, err, corestore.ErrNotFound)
	page, err := target.NodeProvenance(ctx, node.ID, 10, 0)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, "agent", page.Items[0].SourceKind)
	_, err = target.AppendNodeProvenance(ctx, corestore.ProvenanceAppendInput{
		NodeID: node.ID, IfRevision: node.Revision, SourceKind: "agent",
		SourceDescription: "Synthetic correction", OriginalPath: "opaque://corrected",
		Supersedes: &page.Items[0].Identity,
	})
	require.NoError(t, err)
	require.NoError(t, target.ValidateMetadata(ctx))
}
