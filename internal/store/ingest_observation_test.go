package store

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBufferedIngestObservationSQLite(t *testing.T) {
	t.Parallel()
	checkBufferedIngestObservation(t, newTestStore)
}

func checkBufferedIngestObservation(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	for _, audited := range []bool{false, true} {
		for _, sameBytes := range []bool{false, true} {
			t.Run(fmt.Sprintf("audit=%t/same-bytes=%t", audited, sameBytes), func(t *testing.T) {
				s := open(t)
				ctx := t.Context()
				if audited {
					plan, err := s.PreviewInitialAudit(ctx, s.RootID(), "cli", nil)
					require.NoError(t, err)
					_, err = s.EnableInitialAudit(ctx, plan)
					require.NoError(t, err)
				}
				first, err := s.BeginIngest(ctx, "cli", "Synthetic import")
				require.NoError(t, err)
				node, _, err := s.IngestFileWithMembership(ctx, first, s.RootID(), "note.txt", fakeHash("a1"), 4, "text/plain", "/source/note.txt", "")
				require.NoError(t, err)
				run, err := s.BeginIngest(ctx, "cli", "Synthetic import")
				require.NoError(t, err)
				observation, unchanged, err := s.UnchangedIngestSource(ctx, run, s.RootID(), "note.txt", 0, fakeHash("a1"), 4, "/source/note.txt", "")
				require.NoError(t, err)
				require.True(t, unchanged)
				require.Equal(t, node.CurrentVersionID, observation.VersionID)
				_, changedMtime, err := s.UnchangedIngestSource(ctx, run, s.RootID(), "note.txt", 0, fakeHash("a1"), 4, "/source/note.txt", "2026-01-01T00:00:00Z")
				require.NoError(t, err)
				assert.False(t, changedMtime)
				_, changedBytes, err := s.UnchangedIngestSource(ctx, run, s.RootID(), "note.txt", 0, fakeHash("a2"), 4, "/source/note.txt", "")
				require.NoError(t, err)
				assert.False(t, changedBytes)
				label := "Synthetic label"
				labeled, err := s.BeginIngestWithLabel(ctx, "cli", "Synthetic import", &label)
				require.NoError(t, err)
				_, labeledHit, err := s.UnchangedIngestSource(ctx, labeled, s.RootID(), "note.txt", 0, fakeHash("a1"), 4, "/source/note.txt", "")
				require.NoError(t, err)
				assert.False(t, labeledHit)
				success, err := s.BeginIngest(ctx, "cli", "Synthetic import")
				require.NoError(t, err)
				require.NoError(t, s.ObserveUnchangedIngest(ctx, success, observation))
				node, err = s.NodeByID(ctx, node.ID)
				require.NoError(t, err)
				require.NoError(t, s.ObserveUnchangedIngest(ctx, success, observation))
				replayed, err := s.NodeByID(ctx, node.ID)
				require.NoError(t, err)
				assert.Equal(t, node.Revision, replayed.Revision)
				bindings, err := s.ProvenanceVersionBindings(ctx, observation.VersionID)
				require.NoError(t, err)
				assert.Len(t, bindings, 2)
				require.NoError(t, s.ValidateMetadata(ctx))
				hash := fakeHash("a2")
				if sameBytes {
					hash = fakeHash("a1")
				}
				updated, _, err := s.ReplaceContent(ctx, node.ID, node.Revision, hash, 4, "text/plain")
				require.NoError(t, err)
				require.NotEqual(t, observation.VersionID, updated.CurrentVersionID)
				var before, after [5]int64
				query := `SELECT (SELECT COUNT(*) FROM ingests), (SELECT COUNT(*) FROM provenance), (SELECT COUNT(*) FROM provenance_version_bindings), (SELECT COALESCE(SUM(revision),0) FROM nodes), (SELECT COUNT(*) FROM document_event_heads)`
				require.NoError(t, s.db.QueryRowContext(ctx, query).Scan(&before[0], &before[1], &before[2], &before[3], &before[4]))
				require.ErrorIs(t, s.ObserveUnchangedIngest(ctx, success, observation), ErrStaleRevision)
				require.ErrorIs(t, s.ObserveUnchangedIngest(ctx, run, observation), ErrStaleRevision)
				require.NoError(t, s.db.QueryRowContext(ctx, query).Scan(&after[0], &after[1], &after[2], &after[3], &after[4]))
				assert.Equal(t, before, after)
				_, err = s.CollectionByID(ctx, run.ID())
				require.ErrorIs(t, err, ErrNotFound)
				currentRun, err := s.BeginIngest(ctx, "cli", "Synthetic import")
				require.NoError(t, err)
				for _, replacementID := range []int64{0, node.ID} {
					_, hit, err := s.UnchangedIngestSource(ctx, currentRun, s.RootID(), "note.txt", replacementID, hash, 4, "/source/note.txt", "")
					require.NoError(t, err)
					assert.False(t, hit)
				}
				_, added, err := s.IngestFileWithMembership(ctx, currentRun, s.RootID(), "note.txt", hash, 4, "text/plain", "/source/note.txt", "")
				require.NoError(t, err)
				assert.False(t, added)
				for _, replacementID := range []int64{0, node.ID} {
					_, hit, err := s.UnchangedIngestSource(ctx, currentRun, s.RootID(), "note.txt", replacementID, hash, 4, "/source/note.txt", "")
					require.NoError(t, err)
					assert.True(t, hit)
				}
			})
		}
	}
}

func TestOverlappingIngestUsesLastRecordedSource(t *testing.T) {
	t.Parallel()
	checkOverlappingIngestUsesLastRecordedSource(t, newTestStore)
}

func checkOverlappingIngestUsesLastRecordedSource(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	early, err := s.BeginIngest(ctx, "cli", "Synthetic import")
	require.NoError(t, err)
	late, err := s.BeginIngest(ctx, "cli", "Synthetic import")
	require.NoError(t, err)
	early.record.StartedAt = "2025-01-01T00:00:00.000000000Z"
	late.record.StartedAt = "2025-01-02T00:00:00.000000000Z"
	_, _, err = s.IngestFileWithMembership(ctx, late, s.RootID(), "note.txt", fakeHash("a1"), 4, "text/plain", "/source/note.txt", "2025-02-01T00:00:00Z")
	require.NoError(t, err)
	_, _, err = s.IngestFileWithMembership(ctx, early, s.RootID(), "note.txt", fakeHash("a1"), 4, "text/plain", "/source/note.txt", "2025-02-02T00:00:00Z")
	require.NoError(t, err)
	run, err := s.BeginIngest(ctx, "cli", "Synthetic import")
	require.NoError(t, err)
	found, err := s.HasIngestSource(ctx, run, s.RootID(), "/source/note.txt")
	require.NoError(t, err)
	require.True(t, found)
	found, err = s.HasIngestSource(ctx, run, s.RootID(), "/source/new.txt")
	require.NoError(t, err)
	require.False(t, found)
	_, unchanged, err := s.UnchangedIngestSource(ctx, run, s.RootID(), "note.txt", 0, fakeHash("a1"), 4, "/source/note.txt", "2025-02-02T00:00:00Z")
	require.NoError(t, err)
	require.True(t, unchanged)
}

func TestOperationalReimportRecordsReturningMtime(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	var last Node
	for _, mtime := range []string{"2026-01-01T00:00:00Z", "2026-01-02T00:00:00Z", "2026-01-01T00:00:00Z"} {
		run, err := s.BeginIngest(t.Context(), "cli", "Synthetic import")
		require.NoError(t, err)
		if last.ID != 0 {
			_, unchanged, err := s.UnchangedIngestSource(t.Context(), run, s.RootID(), "note.txt", 0, fakeHash("a1"), 4, "/source/note.txt", mtime)
			require.NoError(t, err)
			assert.False(t, unchanged)
		}
		node, _, err := s.IngestFileWithMembership(t.Context(), run, s.RootID(), "note.txt", fakeHash("a1"), 4, "text/plain", "/source/note.txt", mtime)
		require.NoError(t, err)
		if last.ID != 0 {
			assert.Equal(t, last.Revision+1, node.Revision)
		}
		collection, err := s.CollectionByID(t.Context(), run.ID())
		require.NoError(t, err)
		assert.Equal(t, int64(1), collection.FileCount)
		last = node
	}
}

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
		fakeHash("a1"), 4, "text/plain", "/synthetic/note.txt", "")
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
		fakeHash("a1"), 4, "text/plain", "/synthetic/note.txt", "")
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
						fakeHash("a1"), 4, "text/plain", "note.txt", "")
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
		"text/markdown", "/synthetic/note.txt", "",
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
	second, _, err := s.IngestFile(ctx, firstRun, s.RootID(), "other.txt", fakeHash("a2"), 4, "text/plain", "/synthetic/other.txt", "")
	require.NoError(t, err)
	run, err := s.BeginIngest(ctx, "cli", "Stale")
	require.NoError(t, err)

	observations := []UnchangedIngest{
		{NodeID: first.ID, VersionID: first.CurrentVersionID, Path: "/synthetic/note.txt"},
		{NodeID: second.ID, VersionID: second.CurrentVersionID, Path: "/synthetic/other.txt"},
	}
	_, _, err = s.ReplaceContentForIngest(
		ctx, run.WithDeferredObservations(observations), first.ID, first.Revision-1, fakeHash("b2"), 8,
		"text/markdown", "/synthetic/note.txt", "",
	)
	require.ErrorIs(t, err, ErrStaleRevision)
	unchanged, err := s.NodeByID(ctx, first.ID)
	require.NoError(t, err)
	assert.Equal(t, first, unchanged)
	other, err := s.NodeByID(ctx, second.ID)
	require.NoError(t, err)
	assert.Equal(t, second, other)
	var ingests, facts int64
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM ingests WHERE id=?),
		(SELECT COUNT(*) FROM provenance WHERE ingest_id=?)`, run.ID(), run.ID()).Scan(&ingests, &facts))
	assert.Zero(t, ingests)
	assert.Zero(t, facts)
}
