package store

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func checkAuditedTagWritesPostgres(t *testing.T) {
	t.Helper()
	s := newPostgresQueryStore(t)
	ctx := t.Context()
	scope := mustDir(t, s, s.RootID(), "scope")
	first := mustDir(t, s, scope.ID, "first")
	second := mustDir(t, s, scope.ID, "second")
	outside := mustDir(t, s, s.RootID(), "outside")
	seedInitialAuditAuthority(t, s, scope.ID)
	tag := mustTag(t, s, "Review")
	request := corestore.BatchTagRequest{OperationID: "11111111-1111-4111-8111-111111111111", TagID: tag.ID, Assign: true,
		Nodes: []corestore.BatchTagTarget{{NodeID: second.ID, Revision: second.Revision}, {NodeID: first.ID, Revision: first.Revision}}}
	preview, err := s.PreviewBatchTags(ctx, tag.ID, request.Nodes)
	require.NoError(t, err)
	require.Len(t, preview.Nodes, 2)
	require.False(t, preview.Nodes[0].Assigned)
	receipt, err := s.BatchTags(ctx, request)
	require.NoError(t, err)
	require.Equal(t, 2, receipt.AssignmentCount)
	checkRetentionMetadata(t, s)
	renamed, err := s.RenameTag(ctx, tag.ID, receipt.TagRevision, "Filed")
	require.NoError(t, err)
	require.Equal(t, 2, renamed.AssignmentCount)
	checkRetentionMetadata(t, s)
	replay, err := s.BatchTags(ctx, request)
	require.NoError(t, err)
	require.Equal(t, receipt, replay)
	current := mustNode(t, s, first.ID)
	_, err = s.BatchTags(ctx, corestore.BatchTagRequest{OperationID: "22222222-2222-4222-8222-222222222222", TagID: tag.ID, Assign: false,
		Nodes: []corestore.BatchTagTarget{{NodeID: first.ID, Revision: current.Revision}, {NodeID: outside.ID, Revision: outside.Revision}}})
	// Unassigning an absent outside target is a no-op, so use assignment to reach its unsupported audit mutation.
	require.NoError(t, err)
	current = mustNode(t, s, first.ID)
	before, err := s.AuditStatus(ctx, nil)
	require.NoError(t, err)
	_, err = s.BatchTags(ctx, corestore.BatchTagRequest{OperationID: "33333333-3333-4333-8333-333333333333", TagID: tag.ID, Assign: true,
		Nodes: []corestore.BatchTagTarget{{NodeID: first.ID, Revision: current.Revision}, {NodeID: outside.ID, Revision: outside.Revision}}})
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
	after, err := s.AuditStatus(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, before, after)
	unchanged := mustNode(t, s, first.ID)
	require.Equal(t, current, unchanged)
	var failedReceipts int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM batch_tag_receipts WHERE operation_id=$1`, "33333333-3333-4333-8333-333333333333").Scan(&failedReceipts))
	require.Zero(t, failedReceipts)
	currentTag, err := s.TagByID(ctx, tag.ID)
	require.NoError(t, err)
	_, err = s.DeleteTag(ctx, tag.ID, currentTag.Revision)
	require.NoError(t, err)
	checkRetentionMetadata(t, s)
	replay, err = s.BatchTags(ctx, request)
	require.NoError(t, err)
	require.Equal(t, receipt, replay)
}

func checkTagPhotoWork(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	photo := mustFile(t, s, s.RootID(), "photo.jpg", fakeHash("a3"), 4, "image/jpeg")
	tag := mustTag(t, s, "Publish")
	var queued int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM photo_xmp_unsettled`).Scan(&queued))
	require.Zero(t, queued)
	changed := mustAssignTag(t, s, tag.ID, photo.ID, photo.Revision)
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM photo_xmp_unsettled`).Scan(&queued))
	require.Equal(t, 1, queued)
	_, err := s.UnassignTag(ctx, tag.ID, photo.ID, changed.Node.Revision)
	require.NoError(t, err)
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM photo_xmp_unsettled`).Scan(&queued))
	require.Zero(t, queued)
	current := mustNode(t, s, photo.ID)
	_, err = s.BatchTags(ctx, corestore.BatchTagRequest{OperationID: "44444444-4444-4444-8444-444444444444", TagID: tag.ID, Assign: true, Nodes: []corestore.BatchTagTarget{{NodeID: photo.ID, Revision: current.Revision}}})
	require.NoError(t, err)
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM photo_xmp_unsettled`).Scan(&queued))
	require.Equal(t, 1, queued)
}

func checkBatchTagSnapshotPostgres(t *testing.T) {
	t.Helper()
	s := newPostgresQueryStore(t)
	ctx := t.Context()
	node := mustDir(t, s, s.RootID(), "selected")
	tag := mustTag(t, s, "Review")
	conn, err := s.DB.Conn(ctx)
	require.NoError(t, err)
	var cfg *pgx.ConnConfig
	err = conn.Raw(func(c any) error {
		pgConn, ok := c.(interface{ Conn() *pgx.Conn })
		require.True(t, ok)
		cfg = pgConn.Conn().Config().Copy()
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	var writeErr error
	cfg.Tracer = &afterFirstSelect{run: func() { _, writeErr = s.AssignTag(ctx, tag.ID, node.ID, node.Revision) }}
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	reader := New(&corestore.Core{DB: db})
	nodes := []corestore.BatchTagTarget{{NodeID: node.ID, Revision: node.Revision}}
	preview, err := reader.PreviewBatchTags(ctx, tag.ID, nodes)
	require.NoError(t, writeErr)
	require.NoError(t, err)
	require.Equal(t, tag.Revision, preview.TagRevision)
	require.Equal(t, []corestore.BatchTagPreviewNode{{NodeID: node.ID, Revision: node.Revision, Assigned: false}}, preview.Nodes)
	_, err = s.PreviewBatchTags(ctx, tag.ID, nodes)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
}

func checkTagPhotoReceiptsPostgres(t *testing.T) {
	t.Helper()
	for _, action := range []string{"rename", "delete", "sidecar batch", "unowned sidecar batch"} {
		t.Run(action, func(t *testing.T) {
			source, asset, raw := xmpSidecarPhoto(t, newTestStore(t))
			var unowned int64
			if action == "unowned sidecar batch" {
				n := mustFile(t, source, source.RootID(), "capture.cr2.xmp", fakeHash("e5"), 4, "application/rdf+xml")
				unowned = n.ID
			}
			importXMP(t, source, raw.ID, vaultrecord.PhotoAuthored{Rating: 4, Confirmed: vaultrecord.PhotoConfirmedRating}, "Travel")
			tag, err := source.TagByName(t.Context(), "Travel")
			require.NoError(t, err)
			require.Empty(t, xmpTargets(t, source))
			target, _ := copyRetentionStore(t, source)
			for _, s := range []*Store{source, target} {
				switch action {
				case "rename":
					_, err = s.RenameTag(t.Context(), tag.ID, tag.Revision, "Journey")
				case "delete":
					_, err = s.DeleteTag(t.Context(), tag.ID, tag.Revision)
				default:
					var sidecar int64
					require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT node_id FROM photo_files WHERE asset_id=$1 AND role='sidecar'`, asset.ID).Scan(&sidecar))
					if unowned != 0 {
						sidecar = unowned
					}
					node, readErr := s.NodeByID(t.Context(), sidecar)
					require.NoError(t, readErr)
					_, err = s.BatchTags(t.Context(), corestore.BatchTagRequest{OperationID: "55555555-5555-4555-8555-555555555555", TagID: tag.ID, Assign: true, Nodes: []corestore.BatchTagTarget{{NodeID: node.ID, Revision: node.Revision}}})
				}
				require.NoError(t, err)
				targets, err := s.PhotoXMPTargetsAfter(t.Context(), "", 10)
				require.NoError(t, err)
				if unowned != 0 {
					// Only occupancy of an unowned sibling enters the original's token.
					require.Empty(t, targets)
				} else {
					require.Contains(t, targets, photostore.PhotoSidecarTarget{FileID: raw.ID, NodeID: raw.NodeID, AssetID: asset.ID})
				}
			}
		})
	}
}

func checkTagMailboxGuardPostgres(t *testing.T) {
	t.Helper()
	for _, state := range []string{"queued", "running", "partial"} {
		t.Run(state, func(t *testing.T) {
			source := newTestStore(t)
			ctx := t.Context()
			tag := mustTag(t, source, "Project")
			c := productionstore.MailboxContainerRequest{ID: "source", Owner: "operator", SHA256: fakeHash("aa"), Size: 3, Format: "mbox"}
			_, err := source.BeginMailboxContainer(ctx, c)
			require.NoError(t, err)
			require.NoError(t, source.RecordRenditionBlob(ctx, c.SHA256, c.Size, corestore.BlobPhysical{Encoding: "raw", StoredBytes: c.Size, PackEligible: true, Created: true}))
			require.NoError(t, source.PutMailboxChunk(ctx, c.Owner, c.ID, productionstore.MailboxChunk{Index: 0, SHA256: c.SHA256, Size: c.Size}))
			_, err = source.SealMailboxContainer(ctx, c.Owner, c.ID, c.SHA256, c.Size)
			require.NoError(t, err)
			_, err = source.BeginMailboxJob(ctx, c.Owner, productionstore.MailboxJobRequest{ID: "job", ContainerID: c.ID, ContainerSHA256: c.SHA256, Settings: productionstore.MailboxSettings{DestinationID: source.RootID(), LabelTags: map[string]string{"Project": tag.ID}}})
			require.NoError(t, err)
			if state != "queued" {
				job, err := source.ClaimMailboxJob(ctx)
				require.NoError(t, err)
				if state == "partial" {
					require.NoError(t, source.FinishMailboxJob(ctx, job.ID, job.Claim, "partial", "segment limit", false))
				}
			}
			target, _ := copyRetentionStore(t, source)
			_, err = target.DeleteTag(ctx, tag.ID, tag.Revision)
			if state == "partial" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, corestore.ErrMailboxConflict)
				current, err := target.TagByID(ctx, tag.ID)
				require.NoError(t, err)
				require.Equal(t, tag, current)
			}
			unrelated := mustTag(t, target, "Unrelated")
			_, err = target.DeleteTag(ctx, unrelated.ID, unrelated.Revision)
			require.NoError(t, err)
		})
	}
}

func checkSavedDefinitionRetainedRunsPostgres(t *testing.T) {
	t.Helper()
	source := newTestStore(t)
	ctx := t.Context()
	mustFile(t, source, source.RootID(), "member.txt", fakeHash("b8"), 1, "text/plain")
	definition, err := source.CreateSavedQuery(ctx, "documents", "", querystore.SavedQueryKindQuery, []byte(`{}`))
	require.NoError(t, err)
	snapshots := querystore.NewQuerySnapshotServiceWith(source.Query, querystore.QuerySnapshotServiceOptions{})
	t.Cleanup(func() { require.NoError(t, snapshots.Close()) })
	_, _, err = snapshots.RunSaved(ctx, "operator", definition.ID, definition.Revision, querystore.SnapshotRequest{}, func(_ context.Context, write func() error) error { return write() })
	require.NoError(t, err)
	target, _ := copyRetentionStore(t, source)
	var count int
	require.NoError(t, target.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM saved_query_runs WHERE saved_query_id=$1`, definition.ID).Scan(&count))
	require.Equal(t, 1, count)
	_, err = target.DeleteSavedQuery(ctx, definition.ID, definition.Revision)
	require.NoError(t, err)
	require.NoError(t, target.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM saved_query_runs WHERE saved_query_id=$1`, definition.ID).Scan(&count))
	require.Zero(t, count)
}
