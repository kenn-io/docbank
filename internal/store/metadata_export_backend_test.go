package store

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
)

func checkMetadataExportRecovery(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	ctx := t.Context()
	s := open(t)
	run := mustIngestRun(t, s, "cli", "metadata recovery")
	file, err := s.IngestFileExact(ctx, run, s.RootID(), "report.txt", fakeHash("a1"), 9, "text/plain", "report.txt", "")
	require.NoError(t, err)
	file, _ = mustReplace(t, s, file.ID, file.Revision, fakeHash("a2"), 11, "text/plain")
	tag := mustTag(t, s, "retained")
	mustAssignTag(t, s, tag.ID, file.ID, file.Revision)
	mustPerson(t, s, "Example Person", "operator")
	deleted := mustDir(t, s, s.RootID(), "removed")
	mustTrash(t, s, deleted.ID, deleted.Revision)
	purged, err := s.TrashEmptyBounded(ctx, 0, 10, true)
	require.NoError(t, err)
	require.Equal(t, int64(1), purged.Deleted)
	plan, err := s.PreviewInitialAudit(ctx, s.RootID(), "cli", nil)
	require.NoError(t, err)
	_, err = s.EnableInitialAudit(ctx, plan)
	require.NoError(t, err)
	first, err := s.VerifyAudit(ctx, nil)
	require.NoError(t, err)
	file = mustNode(t, s, file.ID)
	mustMove(t, s, file.ID, s.RootID(), "renamed-report.txt", file.Revision)
	current, err := s.VerifyAudit(ctx, &first.Evidence)
	require.NoError(t, err)
	require.True(t, current.EvidenceCheck.Extends)
	require.Equal(t, int64(20), current.ProtectedBytes)

	var exported, repeated bytes.Buffer
	require.NoError(t, s.ExportMetadata(ctx, &exported))
	require.NoError(t, s.ExportMetadata(ctx, &repeated))
	require.Equal(t, exported.Bytes(), repeated.Bytes())
	target := restoreMetadata(t, exported.Bytes())
	require.Equal(t, s.VaultID(), target.VaultID())
	require.NoError(t, target.ValidateMetadata(ctx))
	restored := exportMetadata(t, target)
	require.Equal(t, exported.Bytes(), restored)
	recovered, err := target.VerifyAudit(ctx, &first.Evidence)
	require.NoError(t, err)
	require.Equal(t, current, recovered)
	last := mustDir(t, target, target.RootID(), "after-recovery")
	require.Equal(t, deleted.ID+1, last.ID, "recovery preserves allocation authority above the highest surviving node")
	_, err = target.VerifyAudit(ctx, &current.Evidence)
	require.NoError(t, err)
}

func checkMetadataSnapshotPinnedPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	s := newPostgresQueryStore(t)
	ctx := t.Context()
	mustFile(t, s, s.RootID(), "before.txt", fakeHash("c1"), 7, "text/plain")
	var before bytes.Buffer
	require.NoError(t, s.ExportMetadata(ctx, &before))
	snapshot, err := s.BeginMetadataSnapshot(ctx)
	require.NoError(t, err)
	defer func() { require.NoError(t, snapshot.Close()) }()
	mustFile(t, s, s.RootID(), "after.txt", fakeHash("c2"), 8, "text/plain")
	var pinned, backup, after bytes.Buffer
	require.NoError(t, snapshot.Export(ctx, &pinned))
	require.NoError(t, snapshot.ExportBackup(ctx, &backup))
	require.Equal(t, before.Bytes(), pinned.Bytes())
	require.Equal(t, pinned.Bytes(), backup.Bytes())
	var retained int
	require.NoError(t, snapshot.QueryRowContext(ctx, corestore.BackupBlobAuthorityCTE()+`SELECT COUNT(*) FROM backup_authorized_blobs`).Scan(&retained))
	require.Equal(t, 1, retained)
	require.NoError(t, s.ExportMetadata(ctx, &after))
	require.NotEqual(t, pinned.Bytes(), after.Bytes())
}

func checkMetadataRetainedCatalogsPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	for name, seed := range retainedMetadataCatalogSeeds() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			source := seed(t)
			postgres, _ := copyRetentionStore(t, source)
			var want, got bytes.Buffer
			require.NoError(t, source.ExportMetadata(t.Context(), &want))
			require.NoError(t, postgres.ExportMetadata(t.Context(), &got))
			require.Equal(t, want.Bytes(), got.Bytes())
			// Reuse the released logical reader, not a test SQL copier, for recovery.
			restored := restoreMetadata(t, got.Bytes())
			after := exportMetadata(t, restored)
			require.Equal(t, want.Bytes(), after)
		})
	}
}

func checkMetadataBackupAuthority(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	file := mustFile(t, s, s.RootID(), "retained.txt", fakeHash("b1"), 5, "text/plain")
	staged := fakeHash("b2")
	require.NoError(t, s.RecordRenditionBlob(ctx, staged, 7,
		corestore.BlobPhysical{Encoding: "raw", StoredBytes: 7, PackEligible: true, Created: true}))
	// The same staging mechanism must not hide bytes retained by a document.
	require.NoError(t, s.RecordRenditionBlob(ctx, file.BlobHash, 5,
		corestore.BlobPhysical{Encoding: "raw", StoredBytes: 5, PackEligible: true, Created: true}))
	snapshot, err := s.BeginMetadataSnapshot(ctx)
	require.NoError(t, err)
	defer func() { require.NoError(t, snapshot.Close()) }()
	var exported, backup bytes.Buffer
	require.NoError(t, snapshot.Export(ctx, &exported))
	require.Contains(t, exported.String(), staged)
	require.NoError(t, snapshot.ExportBackup(ctx, &backup))
	require.NotContains(t, backup.String(), staged)
	require.Contains(t, backup.String(), file.BlobHash)
	target := restoreMetadata(t, backup.Bytes())
	require.NoError(t, target.ValidateMetadata(ctx))
	restored := mustNodeAt(t, target, "/retained.txt")
	require.Equal(t, file.CurrentVersionID, restored.CurrentVersionID)
}

func checkMetadataProcessingJobs(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	versions := seedRenditionCatalogVersions(t, s)
	original := renditionJobTestRequest(versions[0], catalogProcessingProfile(t, false))
	job, waiter := queueRendition(t, s, original)
	asset := albumAsset(t, s, "described.jpg")
	node := mustNode(t, s, asset.Files[0].NodeID)
	derived := photoDescriptionJobRequest(t, s, node.CurrentVersionID, producerB, false)
	omittedJob, omittedWaiter := queueRendition(t, s, derived)
	snapshot, err := s.BeginMetadataSnapshot(ctx)
	require.NoError(t, err)
	defer func() { require.NoError(t, snapshot.Close()) }()
	for _, export := range []func(context.Context, io.Writer) error{snapshot.Export, snapshot.ExportBackup} {
		var stream bytes.Buffer
		require.NoError(t, export(ctx, &stream))
		require.Contains(t, stream.String(), `"type":"rendition_job","job_id":"`+job.ID+`"`)
		require.Contains(t, stream.String(), `"waiter_id":"`+waiter.ID+`"`)
		require.NotContains(t, stream.String(), omittedJob.ID)
		require.NotContains(t, stream.String(), omittedWaiter.ID)
		restored := restoreMetadata(t, stream.Bytes())
		require.NoError(t, restored.ValidateMetadata(ctx))
	}
}

type failedMetadataWriter struct{ err error }

func (w failedMetadataWriter) Write([]byte) (int, error) { return 0, w.err }

func checkMetadataExportFailures(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, s.ExportMetadata(ctx, io.Discard), context.Canceled)
	writeErr := errors.New("metadata destination unavailable")
	require.ErrorIs(t, s.ExportMetadata(t.Context(), failedMetadataWriter{writeErr}), writeErr)
	require.Zero(t, s.DB.Stats().InUse)
	// Closing a failed snapshot releases its connection without closing the
	// Store's caller-owned pool or leaving a transaction behind.
	mustDir(t, s, s.RootID(), "after-failure")
	require.NoError(t, s.ValidateMetadata(t.Context()))
}
