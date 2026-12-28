package corestore_test

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func TestBatchTagsReplayAfterInterveningChange(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	node := storetest.MustDir(t, s, s.RootID(), "selected")
	tag := storetest.MustTag(t, s, "Review")
	request := corestore.BatchTagRequest{
		OperationID: "11111111-1111-4111-8111-111111111111",
		TagID:       tag.ID, Assign: true,
		Nodes: []corestore.BatchTagTarget{{NodeID: node.ID, Revision: node.Revision}},
	}
	first, err := s.BatchTags(ctx, request)
	require.NoError(t, err)
	require.Len(t, first.Nodes, 1)
	require.True(t, first.Nodes[0].Changed)
	_, err = s.UnassignTag(ctx, tag.ID, node.ID, first.Nodes[0].Revision)
	require.NoError(t, err)
	replay, err := s.BatchTags(ctx, request)
	require.NoError(t, err)
	require.Equal(t, first, replay)
	request.Assign = false
	_, err = s.BatchTags(ctx, request)
	require.ErrorIs(t, err, corestore.ErrBatchTagOperationConflict)

	exported := storetest.ExportMetadata(t, s)
	restored := storetest.New(t)
	require.NoError(t, restored.ImportMetadata(ctx, bytes.NewReader(exported)))
	request.Assign = true
	restoredReplay, err := restored.BatchTags(ctx, request)
	require.NoError(t, err)
	require.Equal(t, first, restoredReplay)
	reexported := storetest.ExportMetadata(t, restored)
	require.Equal(t, exported, reexported)
}

func TestBatchTagDigestGoldenVector(t *testing.T) {
	t.Parallel()
	targets := []corestore.BatchTagTarget{{NodeID: 9, Revision: 4}, {NodeID: 7, Revision: 3}}
	sorted, digest, err := corestore.ValidateBatchTagTargets(
		"22222222-2222-4222-8222-222222222222", true, targets,
	)
	require.NoError(t, err)
	assert.Equal(t, []corestore.BatchTagTarget{{NodeID: 7, Revision: 3}, {NodeID: 9, Revision: 4}}, sorted)
	assert.Equal(t, "9d29429ce1a103db51351b4d136306a00fb8dc77ae392b506ba09e625073c725", digest)
	assert.Equal(t, []corestore.BatchTagTarget{{NodeID: 9, Revision: 4}, {NodeID: 7, Revision: 3}}, targets,
		"digest canonicalization must not mutate caller input")
}

func TestBatchTagsRejectsInvalidStructureWithoutWrites(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	node := storetest.MustDir(t, s, s.RootID(), "selected")
	tag := storetest.MustTag(t, s, "Bounds")
	valid := corestore.BatchTagRequest{
		OperationID: "11111111-1111-4111-8111-111111111111",
		TagID:       tag.ID, Assign: true,
		Nodes: []corestore.BatchTagTarget{{NodeID: node.ID, Revision: node.Revision}},
	}
	tooMany := make([]corestore.BatchTagTarget, corestore.MaxBatchTagTargets+1)
	for i := range tooMany {
		tooMany[i] = corestore.BatchTagTarget{NodeID: int64(i + 1), Revision: 1}
	}
	tests := []struct {
		name   string
		mutate func(*corestore.BatchTagRequest)
	}{
		{name: "empty", mutate: func(r *corestore.BatchTagRequest) { r.Nodes = nil }},
		{name: "oversized", mutate: func(r *corestore.BatchTagRequest) { r.Nodes = tooMany }},
		{name: "duplicate", mutate: func(r *corestore.BatchTagRequest) { r.Nodes = append(r.Nodes, r.Nodes[0]) }},
		{name: "invalid operation ID", mutate: func(r *corestore.BatchTagRequest) { r.OperationID = "not-a-uuid" }},
		{name: "invalid tag ID", mutate: func(r *corestore.BatchTagRequest) { r.TagID = "not-a-uuid" }},
		{name: "zero node ID", mutate: func(r *corestore.BatchTagRequest) { r.Nodes[0].NodeID = 0 }},
		{name: "zero revision", mutate: func(r *corestore.BatchTagRequest) { r.Nodes[0].Revision = 0 }},
		{name: "negative revision", mutate: func(r *corestore.BatchTagRequest) { r.Nodes[0].Revision = -1 }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := valid
			request.Nodes = append([]corestore.BatchTagTarget(nil), valid.Nodes...)
			test.mutate(&request)
			_, err := s.BatchTags(ctx, request)
			require.ErrorIs(t, err, corestore.ErrInvalidBatchTag)
		})
	}
	var receipts, assignments int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM batch_tag_receipts),
		(SELECT COUNT(*) FROM node_tags)`).Scan(&receipts, &assignments))
	assert.Zero(t, receipts)
	assert.Zero(t, assignments)
	unchanged := storetest.MustNode(t, s, node.ID)
	assert.Equal(t, node.Revision, unchanged.Revision)
}

func checkBatchTagsMixedChangesNoOpsAndCallerOrder(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	first := storetest.MustDir(t, s, s.RootID(), "first")
	second := storetest.MustDir(t, s, s.RootID(), "second")
	tag := storetest.MustTag(t, s, "Mixed")
	assigned := storetest.MustAssignTag(t, s, tag.ID, first.ID, first.Revision)
	first, tag = assigned.Node, assigned.Tag
	targets := []corestore.BatchTagTarget{
		{NodeID: second.ID, Revision: second.Revision},
		{NodeID: first.ID, Revision: first.Revision},
	}
	wantTargets := append([]corestore.BatchTagTarget(nil), targets...)

	request := corestore.BatchTagRequest{
		OperationID: "22222222-2222-4222-8222-222222222222",
		TagID:       tag.ID, Assign: true, Nodes: targets,
	}
	receipt, err := s.BatchTags(ctx, request)
	require.NoError(t, err)
	assert.Equal(t, wantTargets, targets)
	assert.Equal(t, tag.Revision+1, receipt.TagRevision)
	assert.Equal(t, 2, receipt.AssignmentCount)
	assert.Equal(t, []corestore.BatchTagNodeResultV1{
		{NodeID: first.ID, ExpectedRevision: first.Revision, Revision: first.Revision, Changed: false},
		{NodeID: second.ID, ExpectedRevision: second.Revision, Revision: second.Revision + 1, Changed: true},
	}, receipt.Nodes)
	require.NoError(t, corestore.CheckMetadataTime("completed_at", receipt.CompletedAt))
	canonical, err := corestore.CanonicalBatchTagReceiptV1JSON(receipt)
	require.NoError(t, err)
	var stored []byte
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT receipt_json FROM batch_tag_receipts
		WHERE operation_id=$1`, receipt.OperationID).Scan(&stored))
	assert.Equal(t, canonical, stored)
	request.Nodes = []corestore.BatchTagTarget{
		{NodeID: first.ID, Revision: first.Revision},
		{NodeID: second.ID, Revision: second.Revision},
	}
	reorderedReplay, err := s.BatchTags(ctx, request)
	require.NoError(t, err)
	assert.Equal(t, receipt, reorderedReplay)
}

func checkBatchTagsAcceptsOneAndOneThousandTargets(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	for _, count := range []int{1, corestore.MaxBatchTagTargets} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			s := open(t)
			nodes := createBatchTagDirectories(t, s, count)
			tag := storetest.MustTag(t, s, "Bounded")
			targets := make([]corestore.BatchTagTarget, len(nodes))
			for i := range nodes {
				targets[len(nodes)-1-i] = corestore.BatchTagTarget{NodeID: nodes[i].ID, Revision: nodes[i].Revision}
			}
			receipt, err := s.BatchTags(t.Context(), corestore.BatchTagRequest{
				OperationID: fmt.Sprintf("33333333-3333-4333-8333-%012d", count),
				TagID:       tag.ID, Assign: true, Nodes: targets,
			})
			require.NoError(t, err)
			require.Len(t, receipt.Nodes, count)
			assert.Equal(t, count, receipt.AssignmentCount)
			assert.Equal(t, tag.Revision+int64(count), receipt.TagRevision)
			for i, result := range receipt.Nodes {
				assert.Equal(t, nodes[i].ID, result.NodeID)
				assert.True(t, result.Changed)
				assert.Equal(t, nodes[i].Revision+1, result.Revision)
				targets[i] = corestore.BatchTagTarget{NodeID: result.NodeID, Revision: result.Revision}
			}
			removed, err := s.BatchTags(t.Context(), corestore.BatchTagRequest{
				OperationID: fmt.Sprintf("34343434-3434-4343-8343-%012d", count),
				TagID:       tag.ID, Assign: false, Nodes: targets,
			})
			require.NoError(t, err)
			assert.Zero(t, removed.AssignmentCount)
			assert.Equal(t, tag.Revision+2*int64(count), removed.TagRevision)
			storetest.CheckRetentionMetadata(t, s)
		})
	}
}

func TestBatchTagsRejectsLateInvalidTargetAtomically(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		prepare func(*testing.T, *store.Store, corestore.Node) corestore.BatchTagTarget
	}{
		{name: "stale", prepare: func(_ *testing.T, _ *store.Store, node corestore.Node) corestore.BatchTagTarget {
			return corestore.BatchTagTarget{NodeID: node.ID, Revision: node.Revision + 1}
		}},
		{name: "missing", prepare: func(_ *testing.T, _ *store.Store, node corestore.Node) corestore.BatchTagTarget {
			return corestore.BatchTagTarget{NodeID: node.ID + 10000, Revision: node.Revision}
		}},
		{name: "trashed", prepare: func(t *testing.T, s *store.Store, node corestore.Node) corestore.BatchTagTarget {
			t.Helper()
			trashed := storetest.MustTrash(t, s, node.ID, node.Revision)
			return corestore.BatchTagTarget{NodeID: trashed.ID, Revision: trashed.Revision}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := storetest.New(t)
			first := storetest.MustDir(t, s, s.RootID(), "first")
			last := storetest.MustDir(t, s, s.RootID(), "last")
			tag := storetest.MustTag(t, s, "Atomic")
			lastTarget := test.prepare(t, s, last)
			_, err := s.BatchTags(t.Context(), corestore.BatchTagRequest{
				OperationID: "44444444-4444-4444-8444-444444444444",
				TagID:       tag.ID, Assign: true,
				Nodes: []corestore.BatchTagTarget{
					{NodeID: first.ID, Revision: first.Revision}, lastTarget,
				},
			})
			if test.name == "stale" {
				require.ErrorIs(t, err, corestore.ErrStaleRevision)
			} else {
				require.ErrorIs(t, err, corestore.ErrNotFound)
			}
			unchanged, readErr := s.NodeByID(t.Context(), first.ID)
			require.NoError(t, readErr)
			assert.Equal(t, first.Revision, unchanged.Revision)
			currentTag, readErr := s.TagByID(t.Context(), tag.ID)
			require.NoError(t, readErr)
			assert.Equal(t, tag, currentTag)
			var receipts, assignments int
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
				(SELECT COUNT(*) FROM batch_tag_receipts),
				(SELECT COUNT(*) FROM node_tags WHERE node_id=?)`, first.ID,
			).Scan(&receipts, &assignments))
			assert.Zero(t, receipts)
			assert.Zero(t, assignments)
		})
	}
}

func TestBatchTagsRejectsRevisionOverflowBeforeWrites(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		update string
	}{
		{name: "node", update: `UPDATE nodes SET revision=? WHERE id=?`},
		{name: "tag", update: `UPDATE tags SET revision=? WHERE id=?`},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := storetest.New(t)
			node := storetest.MustDir(t, s, s.RootID(), "overflow")
			tag := storetest.MustTag(t, s, "Overflow")
			id := any(node.ID)
			if test.name == "tag" {
				id = tag.ID
			}
			storetest.MustExec(t, s.DB, test.update, int64(math.MaxInt64), id)
			if test.name == "node" {
				node.Revision = math.MaxInt64
			}
			_, err := s.BatchTags(t.Context(), corestore.BatchTagRequest{
				OperationID: "55555555-5555-4555-8555-555555555555",
				TagID:       tag.ID, Assign: true,
				Nodes: []corestore.BatchTagTarget{{NodeID: node.ID, Revision: node.Revision}},
			})
			require.ErrorIs(t, err, corestore.ErrInvalidBatchTag)
			var receipts, assignments int
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
				(SELECT COUNT(*) FROM batch_tag_receipts),
				(SELECT COUNT(*) FROM node_tags)`).Scan(&receipts, &assignments))
			assert.Zero(t, receipts)
			assert.Zero(t, assignments)
		})
	}
}

func TestBatchTagsConcurrentSameOperationReturnsOneReceipt(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "vault.db")
	firstStore, err := store.Open(t.Context(), dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, firstStore.Close()) })
	secondStore, err := store.Open(t.Context(), dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, secondStore.Close()) })
	node := storetest.MustDir(t, firstStore, firstStore.RootID(), "concurrent")
	tag := storetest.MustTag(t, firstStore, "Concurrent")
	request := corestore.BatchTagRequest{
		OperationID: "66666666-6666-4666-8666-666666666666",
		TagID:       tag.ID, Assign: true,
		Nodes: []corestore.BatchTagTarget{{NodeID: node.ID, Revision: node.Revision}},
	}
	stores := []*store.Store{firstStore, secondStore}
	receipts := make([]corestore.BatchTagReceiptV1, len(stores))
	errs := make([]error, len(stores))
	var wg sync.WaitGroup
	for i := range stores {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			receipts[i], errs[i] = stores[i].BatchTags(context.Background(), request)
		}(i)
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	assert.Equal(t, receipts[0], receipts[1])
	var receiptRows, assignments int
	require.NoError(t, firstStore.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM batch_tag_receipts),
		(SELECT COUNT(*) FROM node_tags)`).Scan(&receiptRows, &assignments))
	assert.Equal(t, 1, receiptRows)
	assert.Equal(t, 1, assignments)
}

func TestBatchTagsReplaysAfterRestartDeletionAndNodePurge(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "vault.db")
	s, err := store.Open(t.Context(), dbPath)
	require.NoError(t, err)
	node := storetest.MustDir(t, s, s.RootID(), "historical")
	tag := storetest.MustTag(t, s, "Historical")
	request := corestore.BatchTagRequest{
		OperationID: "77777777-7777-4777-8777-777777777777",
		TagID:       tag.ID, Assign: true,
		Nodes: []corestore.BatchTagTarget{{NodeID: node.ID, Revision: node.Revision}},
	}
	receipt, err := s.BatchTags(t.Context(), request)
	require.NoError(t, err)
	require.NoError(t, s.Close())

	s, err = store.Open(t.Context(), dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	restarted, err := s.BatchTags(t.Context(), request)
	require.NoError(t, err)
	assert.Equal(t, receipt, restarted)
	unassigned, err := s.UnassignTag(t.Context(), tag.ID, node.ID, receipt.Nodes[0].Revision)
	require.NoError(t, err)
	_, err = s.DeleteTag(t.Context(), tag.ID, unassigned.Tag.Revision)
	require.NoError(t, err)
	trashed := storetest.MustTrash(t, s, node.ID, unassigned.Node.Revision)
	assert.Equal(t, node.ID, trashed.ID)
	empty, err := s.TrashEmpty(t.Context(), 0, true)
	require.NoError(t, err)
	assert.Equal(t, int64(1), empty.Deleted)
	_, err = s.NodeByID(t.Context(), node.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, err = s.TagByID(t.Context(), tag.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)

	historical, err := s.BatchTags(t.Context(), request)
	require.NoError(t, err)
	assert.Equal(t, receipt, historical)
	request.Assign = false
	_, err = s.BatchTags(t.Context(), request)
	require.ErrorIs(t, err, corestore.ErrBatchTagOperationConflict)
	require.NoError(t, s.ValidateMetadata(t.Context()))
	exported := storetest.ExportMetadata(t, s)
	restored := storetest.RestoreMetadata(t, exported)
	request.Assign = true
	restoredHistorical, err := restored.BatchTags(t.Context(), request)
	require.NoError(t, err)
	assert.Equal(t, receipt, restoredHistorical)
}

func TestBatchTagsPropagatesCanceledContextAndBackendErrors(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	node := storetest.MustDir(t, s, s.RootID(), "cancel")
	tag := storetest.MustTag(t, s, "Cancel")
	request := corestore.BatchTagRequest{
		OperationID: "88888888-8888-4888-8888-888888888888",
		TagID:       tag.ID, Assign: true,
		Nodes: []corestore.BatchTagTarget{{NodeID: node.ID, Revision: node.Revision}},
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := s.BatchTags(ctx, request)
	require.ErrorIs(t, err, context.Canceled)
	_, err = s.PreviewBatchTags(ctx, tag.ID, request.Nodes)
	require.ErrorIs(t, err, context.Canceled)

	closed, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "closed.db"))
	require.NoError(t, err)
	closedNode := storetest.MustDir(t, closed, closed.RootID(), "closed")
	closedTag := storetest.MustTag(t, closed, "Closed")
	require.NoError(t, closed.Close())
	closedRequest := corestore.BatchTagRequest{
		OperationID: "99999999-9999-4999-8999-999999999999",
		TagID:       closedTag.ID, Assign: true,
		Nodes: []corestore.BatchTagTarget{{NodeID: closedNode.ID, Revision: closedNode.Revision}},
	}
	_, err = closed.BatchTags(t.Context(), closedRequest)
	require.Error(t, err)
	_, err = closed.PreviewBatchTags(t.Context(), closedTag.ID, closedRequest.Nodes)
	require.Error(t, err)
}

func TestAuditedBatchTagsCommitAndReplayCanonicalHistory(t *testing.T) {
	t.Parallel()
	s, tag, report := storetest.NewAuditedTagStore(t)
	projects := storetest.MustNodeAt(t, s, "/Projects")
	request := corestore.BatchTagRequest{
		OperationID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		TagID:       tag.ID, Assign: true,
		Nodes: []corestore.BatchTagTarget{
			{NodeID: report.ID, Revision: report.Revision},
			{NodeID: projects.ID, Revision: projects.Revision},
		},
	}
	receipt, err := s.BatchTags(t.Context(), request)
	require.NoError(t, err)
	require.Len(t, receipt.Nodes, 2)
	assert.True(t, receipt.Nodes[0].Changed)
	assert.True(t, receipt.Nodes[1].Changed)
	assert.Equal(t, "tag_assign", storetest.AuditEventKindForSequence(t, s, 3))
	var before int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT operation_sequence_high_water FROM audit_authority`).Scan(&before))
	assert.Equal(t, int64(3), before)
	require.NoError(t, s.ValidateMetadata(t.Context()))

	replayed, err := s.BatchTags(t.Context(), request)
	require.NoError(t, err)
	assert.Equal(t, receipt, replayed)
	var after int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT operation_sequence_high_water FROM audit_authority`).Scan(&after))
	assert.Equal(t, before, after)
	require.NoError(t, s.ValidateMetadata(t.Context()))
}

func TestAuditedBatchTagsRollsBackEarlierTargetWhenLaterTargetIsUnsupported(t *testing.T) {
	t.Parallel()
	s, tag, report := storetest.NewAuditedTagStore(t)
	empty := storetest.MustNodeAt(t, s, "/Empty")
	_, err := s.BatchTags(t.Context(), corestore.BatchTagRequest{
		OperationID: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		TagID:       tag.ID, Assign: true,
		Nodes: []corestore.BatchTagTarget{
			{NodeID: report.ID, Revision: report.Revision},
			{NodeID: empty.ID, Revision: empty.Revision},
		},
	})
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
	currentReport := storetest.MustNode(t, s, report.ID)
	assert.Equal(t, report.Revision, currentReport.Revision)
	currentTag, err := s.TagByID(t.Context(), tag.ID)
	require.NoError(t, err)
	assert.Equal(t, tag, currentTag)
	var sequence, receipts, assignments int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT operation_sequence_high_water FROM audit_authority),
		(SELECT COUNT(*) FROM batch_tag_receipts),
		(SELECT COUNT(*) FROM node_tags WHERE tag_id=?)`, tag.ID,
	).Scan(&sequence, &receipts, &assignments))
	assert.Equal(t, 1, sequence)
	assert.Zero(t, receipts)
	assert.Zero(t, assignments)
	require.NoError(t, s.ValidateMetadata(t.Context()))
}

func createBatchTagDirectories(t *testing.T, s *store.Store, count int) []corestore.Node {
	t.Helper()
	result := make([]corestore.Node, 0, count)
	recordedAt := time.Date(2026, time.September, 11, 12, 0, 0, 0, time.UTC).Format(corestore.TimestampLayout)
	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		for i := range count {
			id, err := s.InsertNodeTx(t.Context(), tx, s.RootID(), fmt.Sprintf("node-%04d", i), vaultrecord.NodeKindDir, nil, recordedAt)
			if err != nil {
				return err
			}
			node, err := corestore.NodeByIDTx(t.Context(), tx, id)
			if err != nil {
				return err
			}
			result = append(result, node)
		}
		return nil
	}))
	return result
}

func checkPreviewBatchTagsExactMembershipAndStaleFences(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	first := storetest.MustDir(t, s, s.RootID(), "first")
	second := storetest.MustDir(t, s, s.RootID(), "second")
	third := storetest.MustDir(t, s, s.RootID(), "third")
	tag := storetest.MustTag(t, s, "Preview")
	assigned := storetest.MustAssignTag(t, s, tag.ID, second.ID, second.Revision)
	second = assigned.Node
	tag = assigned.Tag
	targets := []corestore.BatchTagTarget{
		{NodeID: third.ID, Revision: third.Revision},
		{NodeID: first.ID, Revision: first.Revision},
		{NodeID: second.ID, Revision: second.Revision},
	}
	wantTargets := append([]corestore.BatchTagTarget(nil), targets...)

	preview, err := s.PreviewBatchTags(ctx, tag.ID, targets)
	require.NoError(t, err)
	assert.Equal(t, wantTargets, targets)
	assert.Equal(t, corestore.BatchTagPreview{
		TagID: tag.ID, TagRevision: tag.Revision,
		Nodes: []corestore.BatchTagPreviewNode{
			{NodeID: first.ID, Revision: first.Revision, Assigned: false},
			{NodeID: second.ID, Revision: second.Revision, Assigned: true},
			{NodeID: third.ID, Revision: third.Revision, Assigned: false},
		},
	}, preview)
	var receipts int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM batch_tag_receipts`).Scan(&receipts))
	assert.Zero(t, receipts)

	targets[2].Revision--
	stale, err := s.PreviewBatchTags(ctx, tag.ID, targets)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	assert.Zero(t, stale)
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM batch_tag_receipts`).Scan(&receipts))
	assert.Zero(t, receipts)
}

func TestPreviewBatchTagsAllNoneAndInvalidTargets(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	first := storetest.MustDir(t, s, s.RootID(), "first")
	second := storetest.MustDir(t, s, s.RootID(), "second")
	tag := storetest.MustTag(t, s, "Tri-state")
	targets := []corestore.BatchTagTarget{
		{NodeID: second.ID, Revision: second.Revision},
		{NodeID: first.ID, Revision: first.Revision},
	}
	none, err := s.PreviewBatchTags(ctx, tag.ID, targets)
	require.NoError(t, err)
	for _, node := range none.Nodes {
		assert.False(t, node.Assigned)
	}
	firstAssigned := storetest.MustAssignTag(t, s, tag.ID, first.ID, first.Revision)
	secondAssigned := storetest.MustAssignTag(t, s, tag.ID, second.ID, second.Revision)
	targets = []corestore.BatchTagTarget{
		{NodeID: first.ID, Revision: firstAssigned.Node.Revision},
		{NodeID: second.ID, Revision: secondAssigned.Node.Revision},
	}
	all, err := s.PreviewBatchTags(ctx, tag.ID, targets)
	require.NoError(t, err)
	for _, node := range all.Nodes {
		assert.True(t, node.Assigned)
	}
	var receipts int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM batch_tag_receipts`).Scan(&receipts))
	assert.Zero(t, receipts)

	for name, invalid := range map[string][]corestore.BatchTagTarget{
		"empty":         nil,
		"duplicate":     {targets[0], targets[0]},
		"zero node ID":  {{NodeID: 0, Revision: 1}},
		"zero revision": {{NodeID: first.ID, Revision: 0}},
		"missing":       {{NodeID: second.ID + 10000, Revision: 1}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := s.PreviewBatchTags(ctx, tag.ID, invalid)
			if name == "missing" {
				require.ErrorIs(t, err, corestore.ErrNotFound)
			} else {
				require.ErrorIs(t, err, corestore.ErrInvalidBatchTag)
			}
		})
	}
	_, err = s.PreviewBatchTags(ctx, "not-a-uuid", targets)
	require.ErrorIs(t, err, corestore.ErrInvalidBatchTag)
	trashed := storetest.MustTrash(t, s, second.ID, secondAssigned.Node.Revision)
	_, err = s.PreviewBatchTags(ctx, tag.ID,
		[]corestore.BatchTagTarget{{NodeID: trashed.ID, Revision: trashed.Revision}})
	require.ErrorIs(t, err, corestore.ErrNotFound)
}
