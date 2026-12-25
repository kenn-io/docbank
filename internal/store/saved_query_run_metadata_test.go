package store

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSavedQueryRunMetadataImportRequiresReachableComparisonChain(t *testing.T) {
	t.Parallel()
	source := newTestStore(t)
	definition, err := source.CreateSavedQuery(t.Context(), "root", "", SavedQueryKindQuery, []byte(`{}`))
	require.NoError(t, err)
	now := time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC)
	service := newQuerySnapshotService(source, querySnapshotServiceOptions{
		HMACKey: bytes.Repeat([]byte{0x58}, 32), Now: func() time.Time { return now },
	})
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	first, _, err := service.RunSaved(t.Context(), "owner", definition.ID, definition.Revision, SnapshotRequest{}, nil)
	require.NoError(t, err)
	second, _, err := service.RunSaved(t.Context(), "owner", definition.ID, definition.Revision, SnapshotRequest{}, nil)
	require.NoError(t, err)
	third, _, err := service.RunSaved(t.Context(), "owner", definition.ID, definition.Revision, SnapshotRequest{}, nil)
	require.NoError(t, err)
	photoRun, _, err := service.RunSaved(t.Context(), "owner", definition.ID, definition.Revision, SnapshotRequest{Photos: true}, nil)
	require.NoError(t, err)
	require.NoError(t, service.Close())
	exported := exportMetadata(t, source)

	restoreMetadata(t, exported)

	// Keep the root, but make the other two receipts a cycle with matching
	// previous hashes, counts, and fingerprints.
	cyclic := mutateSavedQueryRunMetadataRecordByID(t, string(exported), second.RunID,
		func(record metadataSavedQueryRun) metadataSavedQueryRun {
			record.PreviousRunID = new(third.RunID)
			record.PreviousMemberHash = new(third.MemberHash)
			record.PreviousTotal = new(third.Total)
			record.PreviousQueryFingerprint = new(third.QueryFingerprint)
			return record
		})
	target := newTestStore(t)
	err = target.ImportMetadata(t.Context(), strings.NewReader(cyclic))
	require.ErrorContains(t, err, "comparison chain")
	_, err = target.SavedQueryByID(t.Context(), definition.ID)
	require.ErrorIs(t, err, ErrNotFound, "invalid chain must roll back the complete import")

	crossMode := mutateSavedQueryRunMetadataRecordByID(t, string(exported), photoRun.RunID,
		func(record metadataSavedQueryRun) metadataSavedQueryRun {
			record.PreviousRunID = new(first.RunID)
			record.PreviousMemberHash = new(first.MemberHash)
			record.PreviousTotal = new(first.Total)
			record.PreviousQueryFingerprint = new(first.QueryFingerprint)
			return record
		})
	crossModeTarget := newTestStore(t)
	require.ErrorContains(t, crossModeTarget.ImportMetadata(t.Context(), strings.NewReader(crossMode)), "previous receipt")
}

func TestSavedQueryRunBackupRestorePreservesReceipts(t *testing.T) {
	t.Parallel()
	source := newTestStore(t)
	mustFile(t, source, source.RootID(), "member.txt", browseHash("saved-run-backup-doc"), 1, "text/plain")
	browsePhotoNode(t, source, "member.jpg", browseHash("saved-run-backup-photo"), "image/jpeg")
	definition, err := source.CreateSavedQuery(t.Context(), "root", "", SavedQueryKindQuery, []byte(`{}`))
	require.NoError(t, err)
	service := newQuerySnapshotService(source, querySnapshotServiceOptions{HMACKey: bytes.Repeat([]byte{0x51}, 32)})
	first, _, err := service.RunSaved(t.Context(), "owner", definition.ID, definition.Revision, SnapshotRequest{}, nil)
	require.NoError(t, err)
	photoFirst, _, err := service.RunSaved(t.Context(), "owner", definition.ID, definition.Revision, SnapshotRequest{Photos: true}, nil)
	require.NoError(t, err)
	run, _, err := service.RunSaved(t.Context(), "owner", definition.ID, definition.Revision, SnapshotRequest{}, nil)
	require.NoError(t, err)
	require.Equal(t, first.RunID, run.PreviousRunID)
	photoRun, _, err := service.RunSaved(t.Context(), "owner", definition.ID, definition.Revision, SnapshotRequest{Photos: true}, nil)
	require.NoError(t, err)
	require.NoError(t, service.Close())

	snapshot, err := source.BeginMetadataSnapshot(t.Context())
	require.NoError(t, err)
	var exported bytes.Buffer
	require.NoError(t, snapshot.ExportBackup(t.Context(), &exported))
	require.NoError(t, snapshot.Close())
	assert.Contains(t, exported.String(), `"type":"saved_query_run"`)

	restored := restoreMetadata(t, exported.Bytes())
	assert.Equal(t, 2, savedQueryRunCount(t, restored, definition.ID, false))
	restoredRun := persistedSavedQueryRun(t, restored, run.RunID)
	assert.Equal(t, run, restoredRun)
	assert.Equal(t, run.MemberHash, restoredRun.MemberHash)
	assert.Equal(t, 2, savedQueryRunCount(t, restored, definition.ID, true))
	assert.Equal(t, photoRun, persistedSavedQueryRun(t, restored, photoRun.RunID))
	assert.Equal(t, photoFirst, persistedSavedQueryRun(t, restored, photoFirst.RunID))
	roundTrip := exportMetadata(t, restored)
	assert.Equal(t, exported.Bytes(), roundTrip)
	restoredService := NewQuerySnapshotService(restored)
	t.Cleanup(func() { require.NoError(t, restoredService.Close()) })
	_, restoredSnapshotErr := restoredService.Page(t.Context(), "owner", restoredRun.SnapshotID, "")
	require.ErrorIs(t, restoredSnapshotErr, ErrSnapshotGone)
}

func TestSavedQueryRunMetadataImportRejectsMalformedReceiptTransactionally(t *testing.T) {
	t.Parallel()
	source := newTestStore(t)
	definition, err := source.CreateSavedQuery(t.Context(), "root", "", SavedQueryKindQuery, []byte(`{}`))
	require.NoError(t, err)
	service := newQuerySnapshotService(source, querySnapshotServiceOptions{HMACKey: bytes.Repeat([]byte{0x53}, 32)})
	_, _, err = service.RunSaved(t.Context(), "owner", definition.ID, definition.Revision, SnapshotRequest{}, nil)
	require.NoError(t, err)
	require.NoError(t, service.Close())
	exported := exportMetadata(t, source)
	malformed := mutateSavedQueryRunMetadataRecord(t, string(exported), func(record metadataSavedQueryRun) metadataSavedQueryRun {
		record.MemberHash = "not-a-hash"
		return record
	})

	target := newTestStore(t)
	err = target.ImportMetadata(t.Context(), strings.NewReader(malformed))
	require.ErrorContains(t, err, "saved query run")
	assert.Zero(t, savedQueryRunCount(t, target, definition.ID, false))
	_, lookupErr := target.SavedQueryByID(t.Context(), definition.ID)
	require.ErrorIs(t, lookupErr, ErrNotFound, "failed import must roll back the definition too")
}

func TestSavedQueryRunMetadataImportRejectsInventedPreviousReceipt(t *testing.T) {
	t.Parallel()
	source := newTestStore(t)
	definition, err := source.CreateSavedQuery(t.Context(), "root", "", SavedQueryKindQuery, []byte(`{}`))
	require.NoError(t, err)
	service := newQuerySnapshotService(source, querySnapshotServiceOptions{HMACKey: bytes.Repeat([]byte{0x54}, 32)})
	_, _, err = service.RunSaved(t.Context(), "owner", definition.ID, definition.Revision, SnapshotRequest{}, nil)
	require.NoError(t, err)
	require.NoError(t, service.Close())
	exported := exportMetadata(t, source)
	inventedID := "99999999-9999-4999-8999-999999999999"
	invented := mutateSavedQueryRunMetadataRecord(t, string(exported), func(record metadataSavedQueryRun) metadataSavedQueryRun {
		record.PreviousRunID = &inventedID
		record.PreviousMemberHash = new(record.MemberHash)
		record.PreviousTotal = new(record.Total)
		record.PreviousQueryFingerprint = new(record.QueryFingerprint)
		return record
	})

	target := newTestStore(t)
	err = target.ImportMetadata(t.Context(), strings.NewReader(invented))
	require.ErrorContains(t, err, "previous receipt")
}

func TestSavedQueryRunMetadataImportRejectsDisconnectedComparisonChain(t *testing.T) {
	t.Parallel()
	source := newTestStore(t)
	definition, err := source.CreateSavedQuery(t.Context(), "root", "", SavedQueryKindQuery, []byte(`{}`))
	require.NoError(t, err)
	service := newQuerySnapshotService(source, querySnapshotServiceOptions{HMACKey: bytes.Repeat([]byte{0x57}, 32)})
	_, _, err = service.RunSaved(t.Context(), "owner", definition.ID, definition.Revision, SnapshotRequest{}, nil)
	require.NoError(t, err)
	second, _, err := service.RunSaved(t.Context(), "owner", definition.ID, definition.Revision, SnapshotRequest{}, nil)
	require.NoError(t, err)
	require.NoError(t, service.Close())
	exported := exportMetadata(t, source)
	disconnected := mutateSavedQueryRunMetadataRecordByID(t, string(exported), second.RunID,
		func(record metadataSavedQueryRun) metadataSavedQueryRun {
			record.PreviousRunID = nil
			record.PreviousMemberHash = nil
			record.PreviousTotal = nil
			record.PreviousQueryFingerprint = nil
			return record
		})

	target := newTestStore(t)
	err = target.ImportMetadata(t.Context(), strings.NewReader(disconnected))
	require.ErrorContains(t, err, "comparison chain")
}

func TestSavedQueryRunMetadataValidationRejectsCorruptDatabaseAuthority(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	definition, err := s.CreateSavedQuery(t.Context(), "root", "", SavedQueryKindQuery, []byte(`{}`))
	require.NoError(t, err)
	service := newQuerySnapshotService(s, querySnapshotServiceOptions{HMACKey: bytes.Repeat([]byte{0x52}, 32)})
	run, _, err := service.RunSaved(t.Context(), "owner", definition.ID, definition.Revision, SnapshotRequest{}, nil)
	require.NoError(t, err)
	require.NoError(t, service.Close())
	_, err = s.db.ExecContext(t.Context(), `UPDATE saved_query_runs SET member_hash='broken' WHERE run_id=?`, run.RunID)
	require.NoError(t, err, "schema must leave evolving receipt validation to Go")
	err = s.ValidateMetadata(t.Context())
	require.ErrorContains(t, err, "saved query run")
	assert.Error(t, s.ExportMetadata(t.Context(), &bytes.Buffer{}))
}

func TestSavedQueryRunMetadataValidationRejectsCorruptStoredRows(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, query, wantErr string
		keyByte              byte
	}{
		{"partial previous authority", `UPDATE saved_query_runs SET previous_member_hash=member_hash WHERE run_id=?`, "previous", 0x55},
		{"noncanonical timestamp", `UPDATE saved_query_runs SET ran_at='2026-09-11T12:00:00Z' WHERE run_id=?`, "ran_at", 0x56},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			s := newTestStore(t)
			definition, err := s.CreateSavedQuery(t.Context(), "root", "", SavedQueryKindQuery, []byte(`{}`))
			require.NoError(t, err)
			service := newQuerySnapshotService(s, querySnapshotServiceOptions{HMACKey: bytes.Repeat([]byte{test.keyByte}, 32)})
			run, _, err := service.RunSaved(t.Context(), "owner", definition.ID, definition.Revision, SnapshotRequest{}, nil)
			require.NoError(t, err)
			require.NoError(t, service.Close())
			mustExec(t, s.db, test.query, run.RunID)
			require.ErrorContains(t, s.ValidateMetadata(t.Context()), test.wantErr)
		})
	}
}

func mutateSavedQueryRunMetadataRecord(
	t *testing.T, input string, mutate func(metadataSavedQueryRun) metadataSavedQueryRun,
) string {
	t.Helper()
	return string(editMetadataRecord(t, []byte(input), metadataSavedQueryRunType,
		func(record *metadataSavedQueryRun) { *record = mutate(*record) }))
}

func mutateSavedQueryRunMetadataRecordByID(
	t *testing.T, input, id string, mutate func(metadataSavedQueryRun) metadataSavedQueryRun,
) string {
	t.Helper()
	return string(editMetadataRecord(t, []byte(input), metadataSavedQueryRunType,
		func(record *metadataSavedQueryRun) { *record = mutate(*record) },
		func(record metadataSavedQueryRun) bool { return record.RunID == id }))
}
