package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"testing"

	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
)

func TestResolveProcessingSourceFenceExplicitIDsAreSortedAndCurrentLive(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	first := mustFile(t, s, s.RootID(), "first.txt", fakeHash("first"), 5, "text/plain")
	second := mustFile(t, s, s.RootID(), "second.txt", fakeHash("second"), 6, "text/plain")

	resolved, err := s.ResolveProcessingSourceFence(t.Context(), querystore.ProcessingSourceFenceRequest{
		ContentVersionIDs: []string{second.CurrentVersionID, first.CurrentVersionID},
	})
	require.NoError(t, err)
	assert.Equal(t, 2, resolved.ObservedScopeCount)
	want := []string{first.CurrentVersionID, second.CurrentVersionID}
	slices.Sort(want)
	assert.Equal(t, want, resolved.ContentVersionIDs)

	replaced, replacement := mustReplace(t, s, first.ID, first.Revision,
		fakeHash("replacement"), 11, "text/plain")
	_, err = s.ResolveProcessingSourceFence(t.Context(), querystore.ProcessingSourceFenceRequest{
		ContentVersionIDs: []string{first.CurrentVersionID},
	})
	require.ErrorIs(t, err, processingstore.ErrProcessingSourceFenceStaleVersion)

	mustTrash(t, s, replaced.ID, replaced.Revision)
	_, err = s.ResolveProcessingSourceFence(t.Context(), querystore.ProcessingSourceFenceRequest{
		ContentVersionIDs: []string{replacement.ID},
	})
	require.ErrorIs(t, err, processingstore.ErrProcessingSourceFenceStaleVersion)

	_, err = s.ResolveProcessingSourceFence(t.Context(), querystore.ProcessingSourceFenceRequest{
		ContentVersionIDs: []string{"33333333-3333-4333-8333-333333333333"},
	})
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestResolveProcessingSourceFenceMetadataFiltersReuseSearchNormalization(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	scope := mustDir(t, s, s.RootID(), "scope")
	inside := mustFile(t, s, scope.ID, "inside.txt", fakeHash("inside"), 6,
		"Text/Plain; Charset=UTF-8")
	outside := mustFile(t, s, s.RootID(), "outside.pdf", fakeHash("outside"), 7,
		"application/pdf")
	tag := mustTag(t, s, "selected")
	inside, err := func() (corestore.Node, error) {
		change, assignErr := s.AssignTag(t.Context(), tag.ID, inside.ID, inside.Revision)
		return change.Node, assignErr
	}()
	require.NoError(t, err)
	require.NoError(t, setProcessingFenceModifiedAt(t.Context(), s, inside.ID, "2026-08-28T10:00:00.000000000Z"))
	require.NoError(t, setProcessingFenceModifiedAt(t.Context(), s, outside.ID, "2026-08-28T11:00:00.000000000Z"))

	filters := querystore.SearchOptions{TagID: tag.ID, MIMEType: "TEXT/PLAIN", UnderNodeID: scope.ID,
		ModifiedSince: "2026-08-28T12:00:00+02:00", ModifiedBefore: "2026-08-28T10:00:01Z"}
	resolved, err := s.ResolveProcessingSourceFence(t.Context(), querystore.ProcessingSourceFenceRequest{Filters: &filters})
	require.NoError(t, err)
	assert.Equal(t, []string{inside.CurrentVersionID}, resolved.ContentVersionIDs)
	assert.Equal(t, 1, resolved.ObservedScopeCount)

	all := querystore.SearchOptions{}
	resolved, err = s.ResolveProcessingSourceFence(t.Context(), querystore.ProcessingSourceFenceRequest{Filters: &all})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{inside.CurrentVersionID, outside.CurrentVersionID}, resolved.ContentVersionIDs)
	assert.Equal(t, 2, resolved.ObservedScopeCount)

	bad := querystore.SearchOptions{ModifiedSince: "2026-08-28T10:00:00Z", ModifiedBefore: "2026-08-28T10:00:00Z"}
	_, err = s.ResolveProcessingSourceFence(t.Context(), querystore.ProcessingSourceFenceRequest{Filters: &bad})
	require.ErrorContains(t, err, "modified_since must be earlier")
}

func TestResolveProcessingSourceFenceAccepts4096AndNeverTruncates4097(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ids := insertProcessingFenceFiles(t, s, 4097)

	resolved, err := s.ResolveProcessingSourceFence(t.Context(), querystore.ProcessingSourceFenceRequest{
		ContentVersionIDs: ids[:4096],
	})
	require.NoError(t, err)
	assert.Len(t, resolved.ContentVersionIDs, 4096)
	assert.Equal(t, 4096, resolved.ObservedScopeCount)

	_, err = s.ResolveProcessingSourceFence(t.Context(), querystore.ProcessingSourceFenceRequest{
		ContentVersionIDs: ids,
	})
	var tooLarge *processingstore.ProcessingSourceFenceScopeError
	require.ErrorAs(t, err, &tooLarge)
	require.ErrorIs(t, err, processingstore.ErrProcessingSourceFenceScopeTooLarge)
	assert.Equal(t, 4097, tooLarge.ObservedScopeCount)
	assert.Contains(t, err.Error(), "narrow the source scope")

	filters := querystore.SearchOptions{}
	resolved, err = s.ResolveProcessingSourceFence(t.Context(), querystore.ProcessingSourceFenceRequest{Filters: &filters})
	require.ErrorAs(t, err, &tooLarge)
	assert.Empty(t, resolved.ContentVersionIDs, "an oversized scope must not return a partial fence")
	assert.Equal(t, 4097, tooLarge.ObservedScopeCount, "the full observed population must be reported")
}

func TestResolveProcessingSourceFenceRejectsInvalidModesAndIDs(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	empty := querystore.SearchOptions{}
	for _, request := range []querystore.ProcessingSourceFenceRequest{
		{},
		{ContentVersionIDs: []string{"11111111-1111-4111-8111-111111111111"}, Filters: &empty},
		{ContentVersionIDs: []string{"not-a-uuid"}},
		{ContentVersionIDs: []string{
			"11111111-1111-4111-8111-111111111111", "11111111-1111-4111-8111-111111111111",
		}},
	} {
		_, err := s.ResolveProcessingSourceFence(t.Context(), request)
		require.ErrorIs(t, err, processingstore.ErrInvalidProcessingSourceFence)
	}
}

func TestResolveProcessingSourceFenceUsesOneReadSnapshot(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	created := mustFile(t, s, s.RootID(), "snapshot.txt", fakeHash("old"), 3, "text/plain")

	tag := mustTag(t, s, "snapshot-tag")
	change := mustAssignTag(t, s, tag.ID, created.ID, created.Revision)
	created = change.Node
	filters := querystore.SearchOptions{TagID: tag.ID}

	snapshot, err := s.BeginMetadataSnapshot(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = snapshot.Close() })

	replaced, replacement := mustReplace(t, s, created.ID, created.Revision,
		fakeHash("new"), 3, "text/plain")
	assert.Equal(t, replacement.ID, replaced.CurrentVersionID)

	_, err = s.DeleteTag(t.Context(), tag.ID, change.Tag.Revision)
	require.NoError(t, err)

	resolved, err := s.ResolveFilteredProcessingSourceFenceSnapshot(t.Context(), snapshot.tx, filters)
	require.NoError(t, err)
	assert.Equal(t, []string{created.CurrentVersionID}, resolved.ContentVersionIDs,
		"one resolution must not mix authority committed after its snapshot was pinned")
	require.NoError(t, snapshot.Close())

	_, err = s.ResolveProcessingSourceFence(t.Context(), querystore.ProcessingSourceFenceRequest{Filters: &filters})
	require.ErrorIs(t, err, corestore.ErrNotFound, "a fresh resolution must observe the tag deletion")

	resolved, err = s.ResolveProcessingSourceFence(t.Context(), querystore.ProcessingSourceFenceRequest{
		Filters: &querystore.SearchOptions{},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{replacement.ID}, resolved.ContentVersionIDs)
}

func insertProcessingFenceFiles(t *testing.T, s *Store, count int) []string {
	t.Helper()
	ids := make([]string, count)
	err := s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		for i := range count {
			ids[i] = uuid.New().String()
			hash := fakeHash(fmt.Sprintf("processing-fence-%d", i))
			if _, err := tx.ExecContext(t.Context(),
				`INSERT INTO blobs(hash,size,created_at) VALUES(?,1,'2026-08-28T00:00:00.000000000Z')`, hash); err != nil {
				return err
			}
			result, err := tx.ExecContext(t.Context(), `INSERT INTO nodes(
				parent_id,name,kind,current_version_id,created_at,modified_at
			) VALUES(?,?,'file',?,'2026-08-28T00:00:00.000000000Z','2026-08-28T00:00:00.000000000Z')`,
				s.RootID(), fmt.Sprintf("f-%04d", i), ids[i])
			if err != nil {
				return err
			}
			nodeID, err := result.LastInsertId()
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(t.Context(), `INSERT INTO content_versions(
				version_id,node_id,blob_hash,size,mime_type,recorded_at,node_revision,
				introduced_operation_id,transition_kind
			) VALUES(?,?,?,1,'text/plain','2026-08-28T00:00:00.000000000Z',1,?,'content_create')`,
				ids[i], nodeID, hash, uuid.New().String()); err != nil {
				return err
			}
		}
		return nil
	})
	require.NoError(t, err)
	return ids
}

func setProcessingFenceModifiedAt(ctx context.Context, s *Store, nodeID int64, value string) error {
	result, err := s.DB.ExecContext(ctx, `UPDATE nodes SET modified_at=? WHERE id=?`, value, nodeID)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return errors.New("synthetic node was not updated")
	}
	return nil
}

func TestProcessingSourceFencePreservesCanceledQuery(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	tag := mustTag(t, s, "cancelled-scope")
	tx, err := s.DB.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = s.ResolveFilteredProcessingSourceFenceSnapshot(ctx, tx, querystore.SearchOptions{TagID: tag.ID})
	require.ErrorIs(t, err, context.Canceled)
}
