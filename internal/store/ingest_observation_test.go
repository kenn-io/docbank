package store

import (
	"database/sql"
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
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprintf("clock rollback/replace=%t", replace), func(t *testing.T) {
			s := open(t)
			ctx := t.Context()
			first, err := s.BeginIngest(ctx, "cli", "Synthetic import")
			require.NoError(t, err)
			first.record.StartedAt = "9999-01-01T00:00:00.000000000Z"
			node, _, err := s.IngestFileWithMembership(ctx, first, s.RootID(), "note.txt", fakeHash("a1"), 4, "text/plain", "/source/note.txt", "2025-01-01T00:00:00Z")
			require.NoError(t, err)
			var firstObserved string
			require.NoError(t, s.db.QueryRowContext(ctx, `SELECT b.observed_at FROM provenance_version_bindings b JOIN provenance p ON p.identity=b.provenance_identity WHERE p.ingest_id=$1`, first.ID()).Scan(&firstObserved))
			require.Equal(t, first.record.StartedAt, firstObserved)
			second, err := s.BeginIngest(ctx, "cli", "Synthetic import")
			require.NoError(t, err)
			if replace {
				var receipt ContentWriteReceipt
				receipt, _, err = s.ReplaceContentForIngest(ctx, second, node.ID, node.Revision, fakeHash("a1"), 4, "text/plain", "/source/note.txt", "2025-01-02T00:00:00Z")
				node = receipt.Node
			} else {
				node, _, err = s.IngestFileWithMembership(ctx, second, s.RootID(), "note.txt", fakeHash("a1"), 4, "text/plain", "/source/note.txt", "2025-01-02T00:00:00Z")
			}
			require.NoError(t, err)
			var secondObserved string
			require.NoError(t, s.db.QueryRowContext(ctx, `SELECT b.observed_at FROM provenance_version_bindings b JOIN provenance p ON p.identity=b.provenance_identity WHERE p.ingest_id=$1`, second.ID()).Scan(&secondObserved))
			require.Less(t, secondObserved, firstObserved)
			collection, err := s.CollectionByID(ctx, second.ID())
			require.NoError(t, err)
			assert.Equal(t, int64(1), collection.FileCount)
			third, err := s.BeginIngest(ctx, "cli", "Synthetic import")
			require.NoError(t, err)
			before := s.WriteRevision()
			var unchanged Node
			if replace {
				var receipt ContentWriteReceipt
				receipt, _, err = s.ReplaceContentForIngest(ctx, third, node.ID, node.Revision, fakeHash("a1"), 4, "text/plain", "/source/note.txt", "2025-01-02T00:00:00Z")
				unchanged = receipt.Node
			} else {
				unchanged, _, err = s.IngestFileWithMembership(ctx, third, s.RootID(), "note.txt", fakeHash("a1"), 4, "text/plain", "/source/note.txt", "2025-01-02T00:00:00Z")
			}
			require.NoError(t, err)
			assert.Equal(t, node.Revision, unchanged.Revision)
			assert.Equal(t, before, s.WriteRevision())
			_, err = s.CollectionByID(ctx, third.ID())
			assert.ErrorIs(t, err, ErrNotFound)
		})
	}
}

func checkIngestObservationBackfillsMixedRun(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	first, err := s.BeginIngest(ctx, "cli", "First source list")
	require.NoError(t, err)
	node, _, err := s.IngestFileWithMembership(ctx, first, s.RootID(), "a.txt", fakeHash("a1"), 4, "text/plain", "/source/a.txt", "")
	require.NoError(t, err)
	run, err := s.BeginIngest(ctx, "cli", "Different source list")
	require.NoError(t, err)
	for range 2 {
		unchanged, added, err := s.IngestFileWithMembership(ctx, run, s.RootID(), "a.txt", fakeHash("a1"), 4, "text/plain", "/source/a.txt", "")
		require.NoError(t, err)
		assert.False(t, added)
		assert.Equal(t, node.Revision, unchanged.Revision)
	}
	_, err = s.CollectionByID(ctx, run.ID())
	require.ErrorIs(t, err, ErrNotFound)
	_, err = s.IngestFileExact(ctx, run, s.RootID(), "a.txt", fakeHash("b2"), 4, "text/plain", "/source/conflict.txt", "")
	require.ErrorIs(t, err, ErrExists)
	_, err = s.CollectionByID(ctx, run.ID())
	require.ErrorIs(t, err, ErrNotFound)
	_, added, err := s.IngestFileWithMembership(ctx, run, s.RootID(), "b.txt", fakeHash("b2"), 4, "text/plain", "/source/b.txt", "")
	require.NoError(t, err)
	require.True(t, added)
	collection, err := s.CollectionByID(ctx, run.ID())
	require.NoError(t, err)
	assert.Equal(t, int64(2), collection.FileCount)
	var count int
	var version string
	require.NoError(t, s.db.QueryRowContext(ctx, `SELECT COUNT(*), MIN(b.content_version_id) FROM provenance p JOIN provenance_version_bindings b ON b.provenance_identity=p.identity WHERE p.ingest_id=$1 AND p.node_id=$2`, run.ID(), node.ID).Scan(&count, &version))
	assert.Equal(t, 1, count)
	assert.Equal(t, node.CurrentVersionID, version)
	direct, err := s.BeginIngest(ctx, "cli", "Direct transaction")
	require.NoError(t, err)
	require.NoError(t, s.withStorageTx(ctx, func(tx *sql.Tx) error {
		_, _, _, err := s.ingestFileTx(ctx, tx, direct, s.RootID(), "a.txt", fakeHash("a1"), 4, "text/plain", "/source/a.txt", "", ingestFileOptions{observeMembership: true})
		return err
	}))
	collection, err = s.CollectionByID(ctx, direct.ID())
	require.NoError(t, err)
	assert.Equal(t, int64(1), collection.FileCount)
	other, err := s.BeginIngest(ctx, "filesystem", "Different source kind")
	require.NoError(t, err)
	current, err := s.NodeByID(ctx, node.ID)
	require.NoError(t, err)
	_, changed, err := s.ReplaceContentForIngest(ctx, other, node.ID, current.Revision, fakeHash("a1"), 4, "text/plain", "/source/a.txt", "")
	require.NoError(t, err)
	assert.False(t, changed)
	collection, err = s.CollectionByID(ctx, other.ID())
	require.NoError(t, err)
	assert.Equal(t, int64(1), collection.FileCount)
}

func checkAuditedIngestObservationBackfillsMixedRun(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	seedInitialAuditAuthority(t, s, s.RootID())
	first, err := s.BeginIngest(ctx, "cli", "Synthetic import")
	require.NoError(t, err)
	_, _, err = s.IngestFileWithMembership(ctx, first, s.RootID(), "a.txt", fakeHash("a1"), 4, "text/plain", "/source/a.txt", "")
	require.NoError(t, err)
	run, err := s.BeginIngest(ctx, "cli", "Synthetic import")
	require.NoError(t, err)
	_, _, err = s.IngestFileWithMembership(ctx, run, s.RootID(), "a.txt", fakeHash("a1"), 4, "text/plain", "/source/a.txt", "")
	require.NoError(t, err)
	_, _, err = s.IngestFileWithMembership(ctx, run, s.RootID(), "b.txt", fakeHash("b2"), 4, "text/plain", "/source/b.txt", "")
	require.NoError(t, err)
	collection, err := s.CollectionByID(ctx, run.ID())
	require.NoError(t, err)
	assert.Equal(t, int64(2), collection.FileCount)
	require.NoError(t, s.ValidateMetadata(ctx))
	t.Run("buffer order", func(t *testing.T) {
		s := open(t)
		ctx := t.Context()
		seedInitialAuditAuthority(t, s, s.RootID())
		first, err := s.BeginIngest(ctx, "cli", "Synthetic import")
		require.NoError(t, err)
		a, _, err := s.IngestFileWithMembership(ctx, first, s.RootID(), "a.txt", fakeHash("a1"), 4, "text/plain", "/source/a.txt", "")
		require.NoError(t, err)
		b, _, err := s.IngestFileWithMembership(ctx, first, s.RootID(), "b.txt", fakeHash("b2"), 4, "text/plain", "/source/b.txt", "")
		require.NoError(t, err)
		run, err := s.BeginIngest(ctx, "cli", "Synthetic import")
		require.NoError(t, err)
		for _, input := range []Node{b, a, b} {
			_, _, err = s.IngestFileWithMembership(ctx, run, s.RootID(), input.Name, input.BlobHash, input.Size, input.MimeType, "/source/"+input.Name, "")
			require.NoError(t, err)
		}
		_, _, err = s.IngestFileWithMembership(ctx, run, s.RootID(), "c.txt", fakeHash("c3"), 4, "text/plain", "/source/c.txt", "")
		require.NoError(t, err)
		aHistory, err := s.AuditHistory(ctx, a.ID, 10, "")
		require.NoError(t, err)
		bHistory, err := s.AuditHistory(ctx, b.ID, 10, "")
		require.NoError(t, err)
		require.NotEmpty(t, aHistory.Items)
		require.NotEmpty(t, bHistory.Items)
		assert.Equal(t, "ingest_observe", aHistory.Items[0].Kind)
		assert.Equal(t, "ingest_observe", bHistory.Items[0].Kind)
		assert.Less(t, bHistory.Items[0].OperationSequence, aHistory.Items[0].OperationSequence)
	})
	t.Run("repeated target", func(t *testing.T) {
		s := open(t)
		ctx := t.Context()
		seedInitialAuditAuthority(t, s, s.RootID())
		first, err := s.BeginIngest(ctx, "cli", "Synthetic import")
		require.NoError(t, err)
		node, _, err := s.IngestFileWithMembership(ctx, first, s.RootID(), "a.txt", fakeHash("a1"), 4, "text/plain", "/source/a.txt", "")
		require.NoError(t, err)
		run, err := s.BeginIngest(ctx, "cli", "Synthetic import")
		require.NoError(t, err)
		_, changed, err := s.ReplaceContentForIngest(ctx, run, node.ID, node.Revision, fakeHash("a1"), 4, "text/plain", "/source/a.txt", "")
		require.NoError(t, err)
		require.False(t, changed)
		receipt, changed, err := s.ReplaceContentForIngest(ctx, run, node.ID, node.Revision, fakeHash("b2"), 4, "text/plain", "/other/a.txt", "")
		require.NoError(t, err)
		require.True(t, changed)
		assert.Equal(t, fakeHash("b2"), receipt.Node.BlobHash)
		collection, err := s.CollectionByID(ctx, run.ID())
		require.NoError(t, err)
		assert.Equal(t, int64(1), collection.FileCount)
		require.NoError(t, s.ValidateMetadata(ctx))
	})
}
