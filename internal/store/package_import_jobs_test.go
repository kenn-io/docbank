package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/canonical"
)

func seededPackageImportJob(t *testing.T, s *Store) (IngestRun, PackageRequest, PackageImportJobRequest) {
	t.Helper()
	pkg, run, _ := prepareReceivedPackage(t, s, "leased")
	return run, pkg, packageImportJobRequest(t, s, pkg)
}

func checkPackageImportJobAdmissionReplaysExactOperation(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	run, packageRequest, request := seededPackageImportJob(t, s)
	// This key was valid admission data before failure codes were introduced.
	request.JobJSON = []byte(`{"failure_code":"source_changed","source_kind":"root","source_locator":"synthetic-root"}`)
	first, err := s.AdmitPackageImport(t.Context(), run, packageRequest, request)
	require.NoError(t, err)
	require.Equal(t, packageJobQueued, first.State)
	replay, err := s.AdmitPackageImport(t.Context(), run, packageRequest, request)
	require.NoError(t, err)
	require.Equal(t, first, replay)
	retry := request
	retry.ID, err = newUUIDv4()
	require.NoError(t, err)
	replay, err = s.AdmitPackageImport(t.Context(), run, packageRequest, retry)
	require.NoError(t, err, "retry identity is the operation and request, not a new internal job id")
	require.Equal(t, first, replay)
	changed := request
	changed.RequestSHA256 = fakeHash("ac")
	_, err = s.AdmitPackageImport(t.Context(), run, packageRequest, changed)
	require.ErrorIs(t, err, ErrPackageConflict)

	job, err := s.ClaimPackageImportJob(t.Context(), "worker", time.Minute)
	require.NoError(t, err)
	_, err = s.FinishPackageImportJob(t.Context(), job.ID, job.Epoch, job.Token, "failed", "unknown", "", nil)
	require.ErrorIs(t, err, ErrPackageConflict)
	failed, err := s.FinishPackageImportJob(t.Context(), job.ID, job.Epoch, job.Token, "failed", PackageImportSourceChanged, "", nil)
	require.NoError(t, err)
	replay, err = s.AdmitPackageImport(t.Context(), run, packageRequest, retry)
	require.NoError(t, err)
	require.Equal(t, failed, replay)
	require.Equal(t, "source_changed", replay.FailureCode)
	require.Equal(t, request.JobJSON, replay.JobJSON)
}

func TestPackageImportFailureAtJobSizeLimit(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	run, pkg, request := seededPackageImportJob(t, s)
	const binding = `{"padding":"","source_kind":"root","source_locator":"synthetic-root"}`
	padding := strings.Repeat("x", (128<<10)-len(binding))
	request.JobJSON = []byte(strings.Replace(binding, `""`, `"`+padding+`"`, 1))
	_, err := s.AdmitPackageImport(t.Context(), run, pkg, request)
	require.NoError(t, err)
	job, err := s.ClaimPackageImportJob(t.Context(), "worker", time.Minute)
	require.NoError(t, err)
	failed, err := s.FinishPackageImportJob(t.Context(), job.ID, job.Epoch, job.Token, "failed", PackageImportSourceChanged, "", nil)
	require.NoError(t, err)
	require.Equal(t, "failed", failed.State)
	require.Equal(t, PackageImportSourceChanged, failed.FailureCode)
	require.Equal(t, request.JobJSON, failed.JobJSON)
}

func checkPackageImportJobAdmissionRejectsSecondOperationForPackage(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	run, packageRequest, request := seededPackageImportJob(t, s)
	first, err := s.AdmitPackageImport(t.Context(), run, packageRequest, request)
	require.NoError(t, err)
	second := request
	second.ID, err = newUUIDv4()
	require.NoError(t, err)
	second.OperationID, err = newUUIDv4()
	require.NoError(t, err)
	_, err = s.AdmitPackageImport(t.Context(), run, packageRequest, second)
	require.ErrorIs(t, err, ErrPackageConflict)
	got, err := s.PackageImportJob(t.Context(), request.Owner, request.OperationID)
	require.NoError(t, err)
	require.Equal(t, first, got)
}

func checkAdmitPackageImportPublishesIngestPackageAndJobAtomically(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	request := validPackageRequest(t, s)
	run, err := s.BeginIngest(t.Context(), "package:loadfile", "synthetic-package")
	require.NoError(t, err)
	request.SnapshotID = ""
	request.Direction = packageDirectionReceived
	request.State = "importing"
	request.IngestID = run.ID()
	request.ManifestSHA256 = request.ManifestBlobSHA256
	owner := "synthetic-operator"
	preflightID, err := newUUIDv4()
	require.NoError(t, err)
	_, err = s.PutPackagePreflight(t.Context(), PackagePreflightRecord{
		PreflightID: preflightID, Owner: owner, SourceKind: "root", SourceRef: "synthetic-root-digest",
		SourceLocator: "synthetic-root", ProfileJSON: request.ProfileJSON, MappingJSON: request.MappingJSON,
		ProfileSHA256: request.ProfileSHA256, MappingSHA256: request.MappingSHA256,
		ManifestSHA256: request.ManifestSHA256, ManifestBlobSHA256: request.ManifestBlobSHA256,
		CanonicalJSON: []byte(`{}`), DiagnosticsJSON: []byte(`[]`),
	})
	require.NoError(t, err)
	operationID, err := newUUIDv4()
	require.NoError(t, err)
	jobID, err := newUUIDv4()
	require.NoError(t, err)
	jobRequest := PackageImportJobRequest{ID: jobID, Owner: owner, OperationID: operationID,
		RequestSHA256: fakeHash("a1"), PreflightID: preflightID, PackageID: request.PackageID,
		JobJSON: []byte(`{"source_kind":"root","source_locator":"synthetic-root"}`)}
	bad := jobRequest
	bad.PreflightID, err = newUUIDv4()
	require.NoError(t, err)
	_, err = s.AdmitPackageImport(t.Context(), run, request, bad)
	require.ErrorIs(t, err, ErrPackageConflict)
	var retained int
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM ingests WHERE id=$1`, run.ID()).Scan(&retained))
	require.Zero(t, retained, "failed admission must not retain a source collection")
	_, err = s.Package(t.Context(), request.PackageID)
	require.ErrorIs(t, err, ErrNotFound)

	first, err := s.AdmitPackageImport(t.Context(), run, request, jobRequest)
	require.NoError(t, err)
	require.Equal(t, packageJobQueued, first.State)
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM ingests WHERE id=$1 AND source_kind='package:loadfile'`, run.ID()).Scan(&retained))
	require.Equal(t, 1, retained)
	pkg, err := s.Package(t.Context(), request.PackageID)
	require.NoError(t, err)
	require.Equal(t, request.IngestID, pkg.IngestID)
	loadedRun, err := s.PackageIngestRun(t.Context(), request.PackageID)
	require.NoError(t, err)
	require.Equal(t, run.record, loadedRun.record)
	competing := jobRequest
	competing.ID, err = newUUIDv4()
	require.NoError(t, err)
	competing.OperationID, err = newUUIDv4()
	require.NoError(t, err)
	_, err = s.AdmitPackageImport(t.Context(), run, request, competing)
	require.ErrorIs(t, err, ErrPackageConflict)

	retryRun, err := s.BeginIngest(t.Context(), "package:loadfile", "synthetic-package")
	require.NoError(t, err)
	retryPackage := request
	retryPackage.PackageID, err = newUUIDv4()
	require.NoError(t, err)
	retryPackage.IngestID = retryRun.ID()
	retryJob := jobRequest
	retryJob.ID, err = newUUIDv4()
	require.NoError(t, err)
	retryJob.PackageID = retryPackage.PackageID
	replayed, err := s.AdmitPackageImport(t.Context(), retryRun, retryPackage, retryJob)
	require.NoError(t, err)
	require.Equal(t, first, replayed)
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM ingests WHERE id=$1`, retryRun.ID()).Scan(&retained))
	require.Zero(t, retained, "replay must not create a second source collection")

	changed := retryJob
	changed.RequestSHA256 = fakeHash("a2")
	_, err = s.AdmitPackageImport(t.Context(), retryRun, retryPackage, changed)
	require.ErrorIs(t, err, ErrPackageConflict)
	wrongSource := jobRequest
	wrongSource.OperationID, err = newUUIDv4()
	require.NoError(t, err)
	wrongSource.ID, err = newUUIDv4()
	require.NoError(t, err)
	wrongSource.PackageID = retryPackage.PackageID
	wrongSource.JobJSON = []byte(`{"source_kind":"root","source_locator":"different-root"}`)
	_, err = s.AdmitPackageImport(t.Context(), retryRun, retryPackage, wrongSource)
	require.ErrorIs(t, err, ErrPackageConflict)
}

func checkPackageImportJobCancelFencesStaleFinalization(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	run, packageRequest, request := seededPackageImportJob(t, s)
	_, err := s.AdmitPackageImport(t.Context(), run, packageRequest, request)
	require.NoError(t, err)
	claimed, err := s.ClaimPackageImportJob(t.Context(), "worker-one", 5*time.Minute)
	require.NoError(t, err)
	require.Equal(t, packageJobRunning, claimed.State)
	require.EqualValues(t, 1, claimed.Epoch)
	require.NotEmpty(t, claimed.Token)
	cancelled, err := s.CancelPackageImportJob(t.Context(), request.Owner, request.OperationID)
	require.NoError(t, err)
	require.Equal(t, "cancelled", cancelled.State)
	_, err = s.FinishPackageImportJob(t.Context(), claimed.ID, claimed.Epoch, claimed.Token,
		"failed", "", "", nil)
	require.ErrorIs(t, err, ErrPackageConflict)
	pkg, err := s.Package(t.Context(), request.PackageID)
	require.NoError(t, err)
	require.Equal(t, "cancelled", pkg.State)
}

func checkPackageImportLeaseReclaimInvalidatesEarlierToken(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	run, packageRequest, request := seededPackageImportJob(t, s)
	_, err := s.AdmitPackageImport(t.Context(), run, packageRequest, request)
	require.NoError(t, err)
	first, err := s.ClaimPackageImportJob(t.Context(), "worker-one", time.Minute)
	require.NoError(t, err)
	_, err = s.db.ExecContext(t.Context(), `UPDATE package_import_jobs SET lease_expires_at=$1 WHERE id=$2`,
		"2000-01-01T00:00:00Z", first.ID)
	require.NoError(t, err)
	second, err := s.ClaimPackageImportJob(t.Context(), "worker-two", time.Minute)
	require.NoError(t, err)
	require.Equal(t, first.ID, second.ID)
	require.Greater(t, second.Epoch, first.Epoch)
	require.NotEqual(t, first.Token, second.Token)
	_, err = s.FinishPackageImportJob(t.Context(), first.ID, first.Epoch, first.Token,
		"failed", "", "", nil)
	require.ErrorIs(t, err, ErrPackageConflict)
	finished, err := s.FinishPackageImportJob(t.Context(), second.ID, second.Epoch, second.Token,
		"failed", "", "", nil)
	require.NoError(t, err)
	require.Equal(t, "failed", finished.State)
}

func checkPackageImportGapReceiptIsFencedAndIdempotent(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	run, packageRequest, request := seededPackageImportJob(t, s)
	_, err := s.AdmitPackageImport(t.Context(), run, packageRequest, request)
	require.NoError(t, err)
	job, err := s.ClaimPackageImportJob(t.Context(), "gap-worker", time.Minute)
	require.NoError(t, err)
	key, err := PackageRecordKey("VOL001.dat", 1, "DOC-MISSING")
	require.NoError(t, err)
	raw := []byte(`{"doc_id":"DOC-MISSING"}`)
	digest := sha256.Sum256(raw)
	record := PackageRecordRow{PackageID: request.PackageID, RowID: key, LoadFile: "VOL001.dat",
		RowOrdinal: 1, OccurrenceID: PackageOccurrenceID(request.PackageID, key),
		RawJSON: raw, RawSHA256: hex.EncodeToString(digest[:])}
	receiptID, err := newUUIDv4()
	require.NoError(t, err)
	receipt := PackageImportReceipt{ReceiptID: receiptID, PackageID: request.PackageID,
		RecordKey: key, OccurrenceID: record.OccurrenceID, State: "rejected",
		ReceiptJSON: []byte(`{"reason":"missing_declared_file"}`)}
	_, err = s.RecordPackageGapWithLease(t.Context(), job.ID, job.Epoch, "stale", record, receipt)
	require.ErrorIs(t, err, ErrPackageConflict)
	_, err = s.PackageImportHead(t.Context(), request.PackageID, key)
	require.ErrorIs(t, err, ErrNotFound)
	first, err := s.RecordPackageGapWithLease(t.Context(), job.ID, job.Epoch, job.Token, record, receipt)
	require.NoError(t, err)
	require.Empty(t, first.ContentVersionID)
	replayed, err := s.RecordPackageGapWithLease(t.Context(), job.ID, job.Epoch, job.Token, record, receipt)
	require.NoError(t, err)
	require.Equal(t, first, replayed)
	changed := receipt
	changed.State = "skipped"
	_, err = s.RecordPackageGapWithLease(t.Context(), job.ID, job.Epoch, job.Token, record, changed)
	require.ErrorIs(t, err, ErrPackageConflict)
}

func checkPackageImportProgressIncludesGapsOnCommittedRecords(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	run, packageRequest, request := seededPackageImportJob(t, s)
	_, err := s.AdmitPackageImport(t.Context(), run, packageRequest, request)
	require.NoError(t, err)
	job, err := s.ClaimPackageImportJob(t.Context(), "gap-worker", time.Minute)
	require.NoError(t, err)
	var versionID string
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT b.content_version_id
		FROM provenance_version_bindings b JOIN provenance p ON p.identity=b.provenance_identity
		JOIN packages k ON k.ingest_id=p.ingest_id WHERE k.package_id=$1 LIMIT 1`, request.PackageID).Scan(&versionID))
	key, err := PackageRecordKey("VOL001.dat", 1, "DOC-A")
	require.NoError(t, err)
	occurrence := PackageOccurrenceID(request.PackageID, key)
	raw := []byte(`{"doc_id":"DOC-A"}`)
	digest := sha256.Sum256(raw)
	receiptID, err := newUUIDv4()
	require.NoError(t, err)
	_, err = s.CommitPackageRecordWithLease(t.Context(), job.ID, job.Epoch, job.Token,
		PackageRecordRow{PackageID: request.PackageID, RowID: key, LoadFile: "VOL001.dat",
			RowOrdinal: 1, OccurrenceID: occurrence, RawJSON: raw,
			RawSHA256: hex.EncodeToString(digest[:])}, nil,
		PackageImportReceipt{ReceiptID: receiptID, PackageID: request.PackageID, RecordKey: key,
			OccurrenceID: occurrence, ContentVersionID: versionID, State: "committed",
			ReceiptJSON: []byte(`{"gaps":["VOL001/TEXT/A.txt"]}`)})
	require.NoError(t, err)

	progress, err := s.PackageImportProgress(t.Context(), request.PackageID)
	require.NoError(t, err)
	require.Equal(t, 1, progress.Committed)
	require.Equal(t, 1, progress.GapCount)
	require.Equal(t, []string{"VOL001/TEXT/A.txt"}, progress.Gaps)
}

func checkPackageImportProgressNamesRejectedRecordWithEmptyGapArray(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	run, packageRequest, request := seededPackageImportJob(t, s)
	_, err := s.AdmitPackageImport(t.Context(), run, packageRequest, request)
	require.NoError(t, err)
	job, err := s.ClaimPackageImportJob(t.Context(), "gap-worker", time.Minute)
	require.NoError(t, err)
	key, err := PackageRecordKey("VOL001.dat", 1, "DOC-EMPTY")
	require.NoError(t, err)
	occurrence := PackageOccurrenceID(request.PackageID, key)
	raw := []byte(`{"doc_id":"DOC-EMPTY"}`)
	digest := sha256.Sum256(raw)
	receiptID, err := newUUIDv4()
	require.NoError(t, err)
	_, err = s.RecordPackageGapWithLease(t.Context(), job.ID, job.Epoch, job.Token,
		PackageRecordRow{PackageID: request.PackageID, RowID: key, LoadFile: "VOL001.dat",
			RowOrdinal: 1, OccurrenceID: occurrence, RawJSON: raw,
			RawSHA256: hex.EncodeToString(digest[:])},
		PackageImportReceipt{ReceiptID: receiptID, PackageID: request.PackageID,
			RecordKey: key, OccurrenceID: occurrence, State: "rejected",
			ReceiptJSON: []byte(`{"gaps":[]}`)})
	require.NoError(t, err)

	progress, err := s.PackageImportProgress(t.Context(), request.PackageID)
	require.NoError(t, err)
	require.Zero(t, progress.Committed)
	require.Equal(t, 1, progress.GapCount)
	require.Equal(t, []string{key}, progress.Gaps)
}

func checkPackageImportLeaseMayBeReleasedForImmediateRetry(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	run, packageRequest, request := seededPackageImportJob(t, s)
	_, err := s.AdmitPackageImport(t.Context(), run, packageRequest, request)
	require.NoError(t, err)
	claimed, err := s.ClaimPackageImportJob(t.Context(), "first", time.Minute)
	require.NoError(t, err)
	_, err = s.ReleasePackageImportJob(t.Context(), claimed.ID, claimed.Epoch, "stale")
	require.ErrorIs(t, err, ErrPackageConflict)
	released, err := s.ReleasePackageImportJob(t.Context(), claimed.ID, claimed.Epoch, claimed.Token)
	require.NoError(t, err)
	require.Equal(t, packageJobQueued, released.State)
	require.Empty(t, released.Token)
	reclaimed, err := s.ClaimPackageImportJob(t.Context(), "second", time.Minute)
	require.NoError(t, err)
	require.Equal(t, claimed.ID, reclaimed.ID)
	require.Greater(t, reclaimed.Epoch, claimed.Epoch)
}

func checkStalePackageWorkerCannotCommitARecordAfterCancel(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	run, packageRequest, request := seededPackageImportJob(t, s)
	_, err := s.AdmitPackageImport(t.Context(), run, packageRequest, request)
	require.NoError(t, err)
	claimed, err := s.ClaimPackageImportJob(t.Context(), "worker-one", 5*time.Minute)
	require.NoError(t, err)
	key, err := PackageRecordKey("VOL001.dat", 1, "DOC-A")
	require.NoError(t, err)
	var versionID string
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT b.content_version_id
		FROM provenance_version_bindings b JOIN provenance p ON p.identity=b.provenance_identity
		JOIN packages k ON k.ingest_id=p.ingest_id WHERE k.package_id=$1 LIMIT 1`, request.PackageID).Scan(&versionID))
	_, err = s.CancelPackageImportJob(t.Context(), request.Owner, request.OperationID)
	require.NoError(t, err)
	occurrence := PackageOccurrenceID(request.PackageID, key)
	raw := []byte(`{}`)
	digest := sha256.Sum256(raw)
	receiptID, err := newUUIDv4()
	require.NoError(t, err)
	_, err = s.CommitPackageRecordWithLease(t.Context(), claimed.ID, claimed.Epoch, claimed.Token,
		PackageRecordRow{PackageID: request.PackageID, RowID: key, LoadFile: "VOL001.dat",
			RowOrdinal: 1, OccurrenceID: occurrence, RawJSON: raw,
			RawSHA256: hex.EncodeToString(digest[:])}, nil,
		PackageImportReceipt{ReceiptID: receiptID, PackageID: request.PackageID, RecordKey: key,
			OccurrenceID: occurrence, ContentVersionID: versionID, State: "committed", ReceiptJSON: []byte(`{}`)})
	require.ErrorIs(t, err, ErrPackageConflict)
	_, err = s.PackageRecord(t.Context(), request.PackageID, key)
	require.ErrorIs(t, err, ErrNotFound)
}

func checkPackageImportFinishRejectsUnrelatedSnapshot(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	run, packageRequest, request := seededPackageImportJob(t, s)
	_, err := s.AdmitPackageImport(t.Context(), run, packageRequest, request)
	require.NoError(t, err)
	claimed, err := s.ClaimPackageImportJob(t.Context(), "worker-one", 5*time.Minute)
	require.NoError(t, err)
	var unrelated string
	require.NoError(t, s.db.QueryRowContext(t.Context(),
		`SELECT snapshot_id FROM collection_snapshots ORDER BY snapshot_id LIMIT 1`).Scan(&unrelated))
	members, err := s.SnapshotMembers(t.Context(), unrelated, 0, 10)
	require.NoError(t, err)
	_, err = s.FinishPackageImportJob(t.Context(), claimed.ID, claimed.Epoch, claimed.Token,
		"complete", "", unrelated, streamSnapshotMembers(t, members...))
	require.ErrorIs(t, err, ErrPackageConflict)
	pkg, err := s.Package(t.Context(), request.PackageID)
	require.NoError(t, err)
	require.Equal(t, "importing", pkg.State)
}

func checkPackageImportFinishPublishesOnlyMatchingReceiptSnapshot(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	run, packageRequest, request := seededPackageImportJob(t, s)
	_, err := s.AdmitPackageImport(t.Context(), run, packageRequest, request)
	require.NoError(t, err)
	claimed, err := s.ClaimPackageImportJob(t.Context(), "worker-one", 5*time.Minute)
	require.NoError(t, err)
	pkg, err := s.Package(t.Context(), request.PackageID)
	require.NoError(t, err)
	var nodeID int64
	var versionID, blobSHA, name string
	var size int64
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT n.id,v.version_id,v.blob_hash,v.size,n.name
		FROM provenance p JOIN nodes n ON n.id=p.node_id
		JOIN content_versions v ON v.version_id=n.current_version_id
		WHERE p.ingest_id=$1 LIMIT 1`, pkg.IngestID).Scan(&nodeID, &versionID, &blobSHA, &size, &name))
	key, err := PackageRecordKey("VOL001.dat", 1, "DOC-A")
	require.NoError(t, err)
	occurrence := PackageOccurrenceID(pkg.PackageID, key)
	raw := []byte(`{}`)
	hash := sha256.Sum256(raw)
	receiptID, err := newUUIDv4()
	require.NoError(t, err)
	_, err = s.CommitPackageRecordWithLease(t.Context(), claimed.ID, claimed.Epoch, claimed.Token,
		PackageRecordRow{PackageID: pkg.PackageID, RowID: key, LoadFile: "VOL001.dat", RowOrdinal: 1,
			OccurrenceID: occurrence, RawJSON: raw, RawSHA256: hex.EncodeToString(hash[:])}, nil,
		PackageImportReceipt{ReceiptID: receiptID, PackageID: pkg.PackageID, RecordKey: key,
			OccurrenceID: occurrence, ContentVersionID: versionID, State: "committed", ReceiptJSON: []byte(`{}`)})
	require.NoError(t, err)
	snapshotID, err := newUUIDv4()
	require.NoError(t, err)
	member := CollectionSnapshotMember{
		Ordinal: 1, OccurrenceID: occurrence, NodeID: nodeID, ContentVersionID: versionID,
		BlobSHA256: blobSHA, Size: size, FamilyID: occurrence, FamilyOrder: 1,
		DisplayName: name, FrozenFieldsJSON: "{}", DocumentKind: "other",
	}
	wrongOccurrence := member
	wrongOccurrence.OccurrenceID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	wrongOccurrence.FamilyID = wrongOccurrence.OccurrenceID
	_, err = s.FinishPackageImportJob(t.Context(), claimed.ID, claimed.Epoch, claimed.Token,
		"complete", "", snapshotID, streamSnapshotMembers(t, wrongOccurrence))
	require.ErrorIs(t, err, ErrPackageConflict)
	_, err = s.CollectionSnapshot(t.Context(), snapshotID)
	require.ErrorIs(t, err, ErrNotFound, "receipt mismatch must roll back the sealed snapshot")
	members, err := s.SnapshotMembers(t.Context(), snapshotID, 0, 10)
	require.NoError(t, err)
	require.Empty(t, members)
	_, err = s.FinishPackageImportJob(t.Context(), claimed.ID, claimed.Epoch, claimed.Token,
		"complete", PackageImportSourceChanged, snapshotID, streamSnapshotMembers(t, member))
	require.ErrorIs(t, err, ErrPackageConflict)
	finished, err := s.FinishPackageImportJob(t.Context(), claimed.ID, claimed.Epoch, claimed.Token,
		"complete", "", snapshotID, streamSnapshotMembers(t, member))
	require.NoError(t, err)
	require.Equal(t, "complete", finished.State)
	pkg, err = s.Package(t.Context(), pkg.PackageID)
	require.NoError(t, err)
	require.Equal(t, snapshotID, pkg.SnapshotID)
	require.Equal(t, "complete", pkg.State)
}

func TestPackageImportFailureSurvivesReopenAndMetadataRestore(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	run, pkg, request := seededPackageImportJob(t, s)
	_, err := s.AdmitPackageImport(t.Context(), run, pkg, request)
	require.NoError(t, err)
	job, err := s.ClaimPackageImportJob(t.Context(), "worker", time.Minute)
	require.NoError(t, err)
	_, err = s.FinishPackageImportJob(t.Context(), job.ID, job.Epoch, job.Token, "failed", PackageImportSourceChanged, "", nil)
	require.NoError(t, err)
	require.NoError(t, s.Close())
	reopened, err := Open(t.Context(), s.path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	var exported bytes.Buffer
	require.NoError(t, reopened.ExportMetadata(t.Context(), &exported))
	restored := newTestStore(t)
	require.NoError(t, restored.ImportMetadata(t.Context(), &exported))
	for _, catalog := range []*Store{reopened, restored} {
		got, err := catalog.PackageImportJob(t.Context(), request.Owner, request.OperationID)
		require.NoError(t, err)
		require.Equal(t, "source_changed", got.FailureCode)
		require.Equal(t, request.JobJSON, got.JobJSON)
	}
}

func TestPackageImportRejectsInvalidStoredFailureCode(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	run, pkg, request := seededPackageImportJob(t, s)
	_, err := s.AdmitPackageImport(t.Context(), run, pkg, request)
	require.NoError(t, err)
	for _, tc := range []struct{ state, code string }{{"queued", PackageImportSourceUnavailable}, {"failed", "unknown"}} {
		_, err = s.db.ExecContext(t.Context(), `UPDATE package_import_jobs SET state=$1,failure_code=$2`, tc.state, tc.code)
		require.NoError(t, err)
		_, err = s.PackageImportJob(t.Context(), request.Owner, request.OperationID)
		require.ErrorIs(t, err, ErrPackageConflict)
	}
}

func TestPackageImportLegacyMetadataExportPreservesBinding(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	run, pkg, request := seededPackageImportJob(t, s)
	request.JobJSON = []byte(`{"failure_code":"source_changed","source_kind":"root","source_locator":"synthetic-root"}`)
	_, err := s.AdmitPackageImport(t.Context(), run, pkg, request)
	require.NoError(t, err)
	_, err = s.db.ExecContext(t.Context(), `UPDATE package_import_jobs SET state='failed'`)
	require.NoError(t, err)
	_, err = s.db.ExecContext(t.Context(), `ALTER TABLE package_import_jobs DROP COLUMN failure_code`)
	require.NoError(t, err)
	var exported packageImportJobRow
	err = exportPackageImportMetadata(t.Context(), s.db, func(value any) error {
		row := value.(metadataPackageImportRow)
		if row.Type == metadataPackageImportJobType {
			var decodeErr error
			exported, decodeErr = canonical.Decode[packageImportJobRow](row.CanonicalJSON)
			return decodeErr
		}
		return nil
	}, 50)
	require.NoError(t, err)
	require.Empty(t, exported.FailureCode)
	require.Equal(t, request.JobJSON, exported.JobJSON)
}

func TestPackageImportMetadataRejectsInvalidFailure(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	_, _, request := seededPackageImportJob(t, s)
	tx, err := s.db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	for _, tc := range []struct{ state, code string }{{"queued", "source_changed"}, {"failed", "unknown"}} {
		job := packageImportJobRow{PackageImportJobRequest: request, State: tc.state, CreatedAt: nowRFC3339(), UpdatedAt: nowRFC3339()}
		job.FailureCode = tc.code
		data, checksum, err := snapshotRowBytes(job)
		require.NoError(t, err)
		err = importPackageImportMetadata(t.Context(), tx, metadataPackageImportRow{
			Type: metadataPackageImportJobType, CanonicalJSON: data, Checksum: checksum,
		}, false)
		require.ErrorIs(t, err, ErrPackageConflict)
	}
}

func TestPackageImportJobSurvivesMetadataRestoreWithoutLease(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	run, packageRequest, request := seededPackageImportJob(t, s)
	_, err := s.AdmitPackageImport(t.Context(), run, packageRequest, request)
	require.NoError(t, err)
	claimed, err := s.ClaimPackageImportJob(t.Context(), "worker-a", time.Minute)
	require.NoError(t, err)
	require.Equal(t, packageJobRunning, claimed.State)

	var exported bytes.Buffer
	require.NoError(t, s.ExportMetadata(t.Context(), &exported))
	restored := newTestStore(t)
	require.NoError(t, restored.ImportMetadata(t.Context(), bytes.NewReader(exported.Bytes())))

	job, err := restored.PackageImportJob(t.Context(), request.Owner, request.OperationID)
	require.NoError(t, err)
	require.Equal(t, packageJobQueued, job.State)
	require.Equal(t, request.JobJSON, job.JobJSON)
	reclaimed, err := restored.ClaimPackageImportJob(t.Context(), "worker-b", time.Minute)
	require.NoError(t, err)
	require.Equal(t, job.ID, reclaimed.ID)
}

func checkRevokePackageImportOwnerCancelsQueuedWork(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	run, packageRequest, request := seededPackageImportJob(t, s)
	_, err := s.AdmitPackageImport(t.Context(), run, packageRequest, request)
	require.NoError(t, err)

	require.NoError(t, s.RevokePackageImportOwner(t.Context(), "another-operator"))
	kept, err := s.PackageImportJob(t.Context(), request.Owner, request.OperationID)
	require.NoError(t, err)
	require.Equal(t, packageJobQueued, kept.State)

	require.NoError(t, s.RevokePackageImportOwner(t.Context(), request.Owner))
	revoked, err := s.PackageImportJob(t.Context(), request.Owner, request.OperationID)
	require.NoError(t, err)
	require.Equal(t, "cancelled", revoked.State)
}

func checkPackageImportDiscardRepairsOrRetainsPhotoAssets(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	for _, outcome := range []string{"cancelled", "failed", "checkout-pinned"} {
		t.Run(outcome, func(t *testing.T) {
			s := newStore(t)
			request, run, original := prepareReceivedPackage(t, s, "photo-"+outcome)
			image, err := s.IngestFileExact(t.Context(), run, s.RootID(), "synthetic.jpg",
				fakeHash("pkg-photo"), 1, "image/jpeg", "synthetic.jpg", "")
			require.NoError(t, err)
			tag, err := s.CreateTag(t.Context(), "imported")
			require.NoError(t, err)
			for _, id := range []int64{original.ID, image.ID, s.RootID()} {
				_, err = s.AssignTag(t.Context(), tag.ID, id, UnconditionalRev)
				require.NoError(t, err)
			}
			_, before, err := s.VaultChanges(t.Context(), "", 500)
			require.NoError(t, err)
			asset, err := s.PhotoAssetForNode(t.Context(), image.ID)
			require.NoError(t, err)
			if outcome == "checkout-pinned" {
				_, _, _, err = s.CreatePhotoCheckout(t.Context(), PhotoCheckoutSelection{AssetIDs: []string{asset.ID}}, "checkout", "", 0)
				require.NoError(t, err)
			}
			job := packageImportJobRequest(t, s, request)
			_, err = s.AdmitPackageImport(t.Context(), run, request, job)
			require.NoError(t, err)
			if outcome != "failed" {
				_, err = s.CancelPackageImportJob(t.Context(), job.Owner, job.OperationID)
			} else {
				claimed, claimErr := s.ClaimPackageImportJob(t.Context(), "photo-worker", time.Minute)
				require.NoError(t, claimErr)
				_, err = s.FinishPackageImportJob(t.Context(), claimed.ID, claimed.Epoch, claimed.Token, "failed", "", "", nil)
			}
			require.NoError(t, err)
			assertTagAssignmentCounts(t, s)
			changes, _, err := s.VaultChanges(t.Context(), before, 500)
			require.NoError(t, err)
			if outcome == "checkout-pinned" {
				require.Len(t, changes, 1)
			} else {
				require.Len(t, changes, 2)
				require.Equal(t, "removed", changes[1].Kind)
				require.Equal(t, image.ID, changes[1].NodeID)
			}
			require.Equal(t, "removed", changes[0].Kind)
			require.Equal(t, original.ID, changes[0].NodeID)
			var purges int
			require.NoError(t, s.db.QueryRowContext(t.Context(),
				`SELECT COUNT(*) FROM photo_change_receipts WHERE asset_id=$1 AND operation='purge'`, asset.ID).Scan(&purges))
			repaired, err := s.PhotoAssetByID(t.Context(), asset.ID)
			require.NoError(t, err)
			if outcome == "checkout-pinned" {
				require.Equal(t, asset, repaired)
				_, err := s.NodeByID(t.Context(), image.ID)
				require.NoError(t, err)
				require.Zero(t, purges)
				return
			}
			require.Empty(t, repaired.Files)
			require.Equal(t, asset.Revision+1, repaired.Revision)
			require.Equal(t, 1, purges)
			require.NoError(t, validatePhotoMetadataState(t.Context(), s.db, currentStorageSchemaVersion, s.postgresSchema != ""))
		})
	}
}
