package store

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollectionsExposeActiveOperationalMembership(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()

	first, err := s.BeginIngest(ctx, "cli", "First synthetic import")
	require.NoError(t, err)
	first.record.StartedAt = "2026-01-01T00:00:00.000000000Z"
	firstNode, added, err := s.IngestFile(ctx, first, s.RootID(), "b.txt", fakeHash("a1"),
		4, "text/plain", "/synthetic/b.txt", "")
	require.NoError(t, err)
	require.True(t, added)
	secondNode, added, err := s.IngestFile(ctx, first, s.RootID(), "a.txt", fakeHash("b2"),
		6, "text/plain", "/synthetic/a.txt", "")
	require.NoError(t, err)
	require.True(t, added)

	second, err := s.BeginIngest(ctx, "watch", "Second synthetic import")
	require.NoError(t, err)
	second.record.StartedAt = "2026-01-01T00:00:01.000000000Z"
	thirdNode, err := s.IngestFileExact(ctx, second, s.RootID(), "c.txt", fakeHash("c3"),
		8, "text/plain", "c.txt", "")
	require.NoError(t, err)

	// One node may belong to multiple active operational runs, while repeated
	// facts within a run must not inflate its current counts.
	addCollectionMembership(t, s, second, firstNode.ID, "/other/b.txt", nil)
	addCollectionMembership(t, s, first, firstNode.ID, "/duplicate/b.txt", nil)

	embedded, err := s.BeginCallerSuppliedIngest(ctx, "cli", "Application assertion")
	require.NoError(t, err)
	_, err = s.IngestFileExact(ctx, embedded, s.RootID(), "private.txt", fakeHash("d4"),
		10, "text/plain", "opaque/private.txt", "")
	require.NoError(t, err)

	collections, total, err := s.Collections(ctx, 100, 0)
	require.NoError(t, err)
	require.Equal(t, 2, total)
	require.Len(t, collections, 2)
	assert.Equal(t, second.ID(), collections[0].ID)
	assert.Equal(t, int64(2), collections[0].FileCount)
	assert.Equal(t, int64(12), collections[0].TotalBytes)
	assert.Equal(t, first.ID(), collections[1].ID)
	assert.Equal(t, int64(2), collections[1].FileCount)
	assert.Equal(t, int64(10), collections[1].TotalBytes)
	assert.Nil(t, collections[1].Label)
	assert.Equal(t, int64(1), collections[1].LabelRevision)
	assert.Equal(t, first.record.StartedAt, collections[1].LabelUpdatedAt)

	// The newer embedded run cannot consume a page slot. Totals describe all
	// eligible collections even when the selected page is exhausted.
	for _, test := range []struct {
		offset int
		id     string
		bytes  int64
	}{
		{offset: 0, id: second.ID(), bytes: 12},
		{offset: 1, id: first.ID(), bytes: 10},
		{offset: 2},
		{offset: 10},
	} {
		page, total, err := s.Collections(ctx, 1, test.offset)
		require.NoError(t, err)
		require.Equal(t, 2, total)
		if test.id == "" {
			require.Empty(t, page)
			continue
		}
		require.Len(t, page, 1)
		assert.Equal(t, test.id, page[0].ID)
		assert.Equal(t, int64(2), page[0].FileCount)
		assert.Equal(t, test.bytes, page[0].TotalBytes)
	}

	page, err := s.CollectionMembers(ctx, first.ID(), 1, 0)
	require.NoError(t, err)
	assert.Equal(t, 2, page.Total)
	require.Len(t, page.Items, 1)
	assert.Equal(t, secondNode.ID, page.Items[0].Node.ID)
	assert.Equal(t, "/a.txt", page.Items[0].Path)
	assert.Equal(t, collections[1], page.Collection)

	page, err = s.CollectionMembers(ctx, first.ID(), 1, 1)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, firstNode.ID, page.Items[0].Node.ID)
	assert.Equal(t, "/b.txt", page.Items[0].Path)

	detail, err := s.CollectionByID(ctx, second.ID())
	require.NoError(t, err)
	assert.Equal(t, thirdNode.Size+firstNode.Size, detail.TotalBytes)
	_, err = s.CollectionByID(ctx, embedded.ID())
	require.ErrorIs(t, err, ErrNotFound)
	_, err = s.CollectionMembers(ctx, embedded.ID(), 10, 0)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestCollectionsOrderEqualStartTimesByID(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	ids := []string{
		"00000000-0000-4000-8000-000000000001",
		"00000000-0000-4000-8000-000000000002",
	}

	// Insert the larger ID first so insertion order opposes ID order.
	// SQLite's query plan may coincidentally return ascending IDs even
	// without the ORDER BY tie-breaker; this test documents the contract.
	for _, id := range []string{ids[1], ids[0]} {
		run, err := s.BeginIngest(ctx, "cli", "Synthetic import")
		require.NoError(t, err)
		run.record.ID = id
		run.record.StartedAt = "2026-01-01T00:00:00.000000000Z"
		_, _, err = s.IngestFile(ctx, run, s.RootID(), id+".txt", fakeHash("a1"),
			4, "text/plain", "/synthetic/"+id+".txt", "")
		require.NoError(t, err)
	}

	for offset, id := range ids {
		collections, total, err := s.Collections(ctx, 1, offset)
		require.NoError(t, err)
		require.Equal(t, 2, total)
		require.Len(t, collections, 1)
		assert.Equal(t, id, collections[0].ID)
	}
}

func TestCollectionMemberPathsFollowPagingAndMoves(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	directory, err := s.MkdirAll(ctx, "/資料/deep")
	require.NoError(t, err)
	run, err := s.BeginIngest(ctx, "cli", "Synthetic paths")
	require.NoError(t, err)
	nested, err := s.IngestFileExact(ctx, run, directory.ID, "same.txt", fakeHash("a1"),
		4, "text/plain", "/synthetic/first.txt", "")
	require.NoError(t, err)
	rootFile, err := s.IngestFileExact(ctx, run, s.RootID(), "same.txt", fakeHash("b2"),
		6, "text/plain", "/synthetic/second.txt", "")
	require.NoError(t, err)
	_, err = s.IngestFileExact(ctx, run, directory.ID, "a.txt", fakeHash("c3"),
		8, "text/plain", "/synthetic/third.txt", "")
	require.NoError(t, err)

	// Equal filenames retain node-ID order, even when their paths sort differently.
	page, err := s.CollectionMembers(ctx, run.ID(), 2, 1)
	require.NoError(t, err)
	require.Equal(t, 3, page.Total)
	require.Len(t, page.Items, 2)
	assert.Equal(t, nested.ID, page.Items[0].Node.ID)
	assert.Equal(t, "/資料/deep/same.txt", page.Items[0].Path)
	assert.Equal(t, rootFile.ID, page.Items[1].Node.ID)
	assert.Equal(t, "/same.txt", page.Items[1].Path)

	_, _, err = s.Move(ctx, directory.ID, s.RootID(), "renamed", UnconditionalRev)
	require.NoError(t, err)
	page, err = s.CollectionMembers(ctx, run.ID(), 1, 1)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, nested.ID, page.Items[0].Node.ID)
	assert.Equal(t, "/renamed/same.txt", page.Items[0].Path)

	page, err = s.CollectionMembers(ctx, run.ID(), 2, 3)
	require.NoError(t, err)
	assert.Equal(t, 3, page.Total)
	assert.Empty(t, page.Items)
}

func TestCollectionMembershipFollowsSupersessionAndTrash(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	dir, err := s.Mkdir(ctx, s.RootID(), "records")
	require.NoError(t, err)
	run, err := s.BeginIngest(ctx, "cli", "Synthetic import")
	require.NoError(t, err)
	node, added, err := s.IngestFile(ctx, run, dir.ID, "note.txt", fakeHash("a1"),
		4, "text/plain", "/synthetic/note.txt", "")
	require.NoError(t, err)
	require.True(t, added)

	collection, err := s.CollectionByID(ctx, run.ID())
	require.NoError(t, err)
	assert.Equal(t, int64(1), collection.FileCount)

	_, _, err = s.Trash(ctx, dir.ID, UnconditionalRev)
	require.NoError(t, err)
	_, err = s.CollectionByID(ctx, run.ID())
	require.ErrorIs(t, err, ErrNotFound)
	collections, total, err := s.Collections(ctx, 100, 0)
	require.NoError(t, err)
	assert.Empty(t, collections)
	assert.Zero(t, total)

	_, _, err = s.Restore(ctx, dir.ID, UnconditionalRev)
	require.NoError(t, err)
	collection, err = s.CollectionByID(ctx, run.ID())
	require.NoError(t, err)
	assert.Equal(t, int64(1), collection.FileCount)

	var prior string
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT identity FROM provenance WHERE node_id=?`, node.ID).Scan(&prior))
	correction, err := s.BeginCallerSuppliedIngest(ctx, "correction", "Synthetic correction")
	require.NoError(t, err)
	addCollectionMembership(t, s, correction, node.ID, "opaque/corrected.txt", &prior)
	_, err = s.CollectionByID(ctx, run.ID())
	require.ErrorIs(t, err, ErrNotFound)
	collections, total, err = s.Collections(ctx, 1, 0)
	require.NoError(t, err)
	assert.Empty(t, collections)
	assert.Zero(t, total)
}

func TestCollectionMembershipUsesIngestIndex(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	plan := explainQueryPlan(t, s, `WITH `+filteredCollectionMembershipSQL(false, ` AND p.ingest_id=$1`)+`
		SELECT node_id FROM collection_members`, "00000000-0000-4000-8000-000000000001")
	assert.Contains(t, plan, "provenance_ingest")
}

func TestCollectionReadBounds(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	run, err := s.BeginIngest(ctx, "cli", "Synthetic import")
	require.NoError(t, err)
	_, _, err = s.IngestFile(ctx, run, s.RootID(), "note.txt", fakeHash("a1"),
		4, "text/plain", "/synthetic/note.txt", "")
	require.NoError(t, err)

	collections, total, err := s.Collections(ctx, 100, 0)
	require.NoError(t, err)
	assert.Len(t, collections, 1)
	assert.Equal(t, 1, total)
	_, _, err = s.Collections(ctx, 0, 0)
	require.Error(t, err)
	_, _, err = s.Collections(ctx, 1001, 0)
	require.Error(t, err)
	_, _, err = s.Collections(ctx, 10, -1)
	require.Error(t, err)
	_, err = s.CollectionMembers(ctx, run.ID(), 1001, 0)
	require.Error(t, err)
	_, err = s.CollectionMembers(ctx, run.ID(), 10, -1)
	require.Error(t, err)
}

func addCollectionMembership(
	tb testing.TB, s *Store, run IngestRun, nodeID int64, originalPath string, supersedes *string,
) {
	tb.Helper()
	ctx := context.Background()
	require.NoError(tb, s.withStorageTx(ctx, func(tx *sql.Tx) error {
		if _, err := s.ensureIngestRunTx(ctx, tx, run); err != nil {
			return err
		}
		fact := metadataProvenance{
			Type: metadataProvenanceType, NodeID: nodeID, IngestID: run.ID(),
			OriginalPath: originalPath, Supersedes: supersedes,
		}
		identity, err := provenanceIdentity(fact)
		if err != nil {
			return err
		}
		fact.Identity = identity
		_, err = tx.ExecContext(tb.Context(), `INSERT INTO provenance(
			identity,node_id,ingest_id,original_path,original_mtime,supersedes
		) VALUES($1,$2,$3,$4,$5,$6)`, fact.Identity, fact.NodeID, fact.IngestID,
			fact.OriginalPath, fact.OriginalMTime, fact.Supersedes)
		return err
	}))
}
