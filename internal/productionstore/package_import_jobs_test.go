package productionstore_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func seededPackageImportJob(t *testing.T, s *store.Store) (photostore.IngestRun, productionstore.PackageRequest, productionstore.PackageImportJobRequest) {
	t.Helper()
	pkg, run, _ := storetest.PrepareReceivedPackage(t, s, "leased")
	return run, pkg, storetest.PackageImportJobRequest(t, s, pkg)
}

func checkPackageImportJobAdmissionReplaysExactOperation(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	run, packageRequest, request := seededPackageImportJob(t, s)
	first, err := s.AdmitPackageImport(t.Context(), run, packageRequest, request)
	require.NoError(t, err)
	require.Equal(t, productionstore.PackageJobQueued, first.State)
	replay, err := s.AdmitPackageImport(t.Context(), run, packageRequest, request)
	require.NoError(t, err)
	require.Equal(t, first, replay)
	retry := request
	retry.ID, err = corestore.NewUUIDv4()
	require.NoError(t, err)
	replay, err = s.AdmitPackageImport(t.Context(), run, packageRequest, retry)
	require.NoError(t, err, "retry identity is the operation and request, not a new internal job id")
	require.Equal(t, first, replay)
	changed := request
	changed.RequestSHA256 = storetest.FakeHash("ac")
	_, err = s.AdmitPackageImport(t.Context(), run, packageRequest, changed)
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
}

func checkPackageImportJobAdmissionRejectsSecondOperationForPackage(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	run, packageRequest, request := seededPackageImportJob(t, s)
	first, err := s.AdmitPackageImport(t.Context(), run, packageRequest, request)
	require.NoError(t, err)
	second := request
	second.ID, err = corestore.NewUUIDv4()
	require.NoError(t, err)
	second.OperationID, err = corestore.NewUUIDv4()
	require.NoError(t, err)
	_, err = s.AdmitPackageImport(t.Context(), run, packageRequest, second)
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
	got, err := s.PackageImportJob(t.Context(), request.Owner, request.OperationID)
	require.NoError(t, err)
	require.Equal(t, first, got)
}

func checkAdmitPackageImportPublishesIngestPackageAndJobAtomically(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	request := storetest.ValidPackageRequest(t, s)
	run := storetest.MustIngestRun(t, s, "package:loadfile", "synthetic-package")
	request.SnapshotID = ""
	request.Direction = productionstore.PackageDirectionReceived
	request.State = "importing"
	request.IngestID = run.ID()
	request.ManifestSHA256 = request.ManifestBlobSHA256
	owner := "synthetic-operator"
	preflightID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	_, err = s.PutPackagePreflight(t.Context(), productionstore.PackagePreflightRecord{
		PreflightID: preflightID, Owner: owner, SourceKind: "root", SourceRef: "synthetic-root-digest",
		SourceLocator: "synthetic-root", ProfileJSON: request.ProfileJSON, MappingJSON: request.MappingJSON,
		ProfileSHA256: request.ProfileSHA256, MappingSHA256: request.MappingSHA256,
		ManifestSHA256: request.ManifestSHA256, ManifestBlobSHA256: request.ManifestBlobSHA256,
		CanonicalJSON: []byte(`{}`), DiagnosticsJSON: []byte(`[]`),
	})
	require.NoError(t, err)
	operationID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	jobID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	jobRequest := productionstore.PackageImportJobRequest{ID: jobID, Owner: owner, OperationID: operationID,
		RequestSHA256: storetest.FakeHash("a1"), PreflightID: preflightID, PackageID: request.PackageID,
		JobJSON: []byte(`{"source_kind":"root","source_locator":"synthetic-root"}`)}
	bad := jobRequest
	bad.PreflightID, err = corestore.NewUUIDv4()
	require.NoError(t, err)
	_, err = s.AdmitPackageImport(t.Context(), run, request, bad)
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
	var retained int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM ingests WHERE id=$1`, run.ID()).Scan(&retained))
	require.Zero(t, retained, "failed admission must not retain a source collection")
	_, err = s.Package(t.Context(), request.PackageID)
	require.ErrorIs(t, err, corestore.ErrNotFound)

	first, err := s.AdmitPackageImport(t.Context(), run, request, jobRequest)
	require.NoError(t, err)
	require.Equal(t, productionstore.PackageJobQueued, first.State)
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM ingests WHERE id=$1 AND source_kind='package:loadfile'`, run.ID()).Scan(&retained))
	require.Equal(t, 1, retained)
	pkg, err := s.Package(t.Context(), request.PackageID)
	require.NoError(t, err)
	require.Equal(t, request.IngestID, pkg.IngestID)
	loadedRun, err := s.PackageIngestRun(t.Context(), request.PackageID)
	require.NoError(t, err)
	require.Equal(t, run.Record, loadedRun.Record)
	competing := jobRequest
	competing.ID, err = corestore.NewUUIDv4()
	require.NoError(t, err)
	competing.OperationID, err = corestore.NewUUIDv4()
	require.NoError(t, err)
	_, err = s.AdmitPackageImport(t.Context(), run, request, competing)
	require.ErrorIs(t, err, querystore.ErrPackageConflict)

	retryRun := storetest.MustIngestRun(t, s, "package:loadfile", "synthetic-package")
	retryPackage := request
	retryPackage.PackageID, err = corestore.NewUUIDv4()
	require.NoError(t, err)
	retryPackage.IngestID = retryRun.ID()
	retryJob := jobRequest
	retryJob.ID, err = corestore.NewUUIDv4()
	require.NoError(t, err)
	retryJob.PackageID = retryPackage.PackageID
	replayed, err := s.AdmitPackageImport(t.Context(), retryRun, retryPackage, retryJob)
	require.NoError(t, err)
	require.Equal(t, first, replayed)
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM ingests WHERE id=$1`, retryRun.ID()).Scan(&retained))
	require.Zero(t, retained, "replay must not create a second source collection")

	changed := retryJob
	changed.RequestSHA256 = storetest.FakeHash("a2")
	_, err = s.AdmitPackageImport(t.Context(), retryRun, retryPackage, changed)
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
	wrongSource := jobRequest
	wrongSource.OperationID, err = corestore.NewUUIDv4()
	require.NoError(t, err)
	wrongSource.ID, err = corestore.NewUUIDv4()
	require.NoError(t, err)
	wrongSource.PackageID = retryPackage.PackageID
	wrongSource.JobJSON = []byte(`{"source_kind":"root","source_locator":"different-root"}`)
	_, err = s.AdmitPackageImport(t.Context(), retryRun, retryPackage, wrongSource)
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
}

func checkPackageImportJobCancelFencesStaleFinalization(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	run, packageRequest, request := seededPackageImportJob(t, s)
	_, err := s.AdmitPackageImport(t.Context(), run, packageRequest, request)
	require.NoError(t, err)
	claimed, err := s.ClaimPackageImportJob(t.Context(), "worker-one", 5*time.Minute)
	require.NoError(t, err)
	require.Equal(t, productionstore.PackageJobRunning, claimed.State)
	require.EqualValues(t, 1, claimed.Epoch)
	require.NotEmpty(t, claimed.Token)
	cancelled, err := s.CancelPackageImportJob(t.Context(), request.Owner, request.OperationID)
	require.NoError(t, err)
	require.Equal(t, "cancelled", cancelled.State)
	_, err = s.FinishPackageImportJob(t.Context(), claimed.ID, claimed.Epoch, claimed.Token,
		"failed", "", "", nil)
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
	pkg, err := s.Package(t.Context(), request.PackageID)
	require.NoError(t, err)
	require.Equal(t, "cancelled", pkg.State)
}

func checkPackageImportLeaseReclaimInvalidatesEarlierToken(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	run, packageRequest, request := seededPackageImportJob(t, s)
	_, err := s.AdmitPackageImport(t.Context(), run, packageRequest, request)
	require.NoError(t, err)
	first, err := s.ClaimPackageImportJob(t.Context(), "worker-one", time.Minute)
	require.NoError(t, err)
	storetest.MustExec(t, s.DB, `UPDATE package_import_jobs SET lease_expires_at=$1 WHERE id=$2`,
		"2000-01-01T00:00:00Z", first.ID)
	second, err := s.ClaimPackageImportJob(t.Context(), "worker-two", time.Minute)
	require.NoError(t, err)
	require.Equal(t, first.ID, second.ID)
	require.Greater(t, second.Epoch, first.Epoch)
	require.NotEqual(t, first.Token, second.Token)
	_, err = s.FinishPackageImportJob(t.Context(), first.ID, first.Epoch, first.Token,
		"failed", "", "", nil)
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
	finished, err := s.FinishPackageImportJob(t.Context(), second.ID, second.Epoch, second.Token,
		"failed", "", "", nil)
	require.NoError(t, err)
	require.Equal(t, "failed", finished.State)
}

func checkPackageImportGapReceiptIsFencedAndIdempotent(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	run, packageRequest, request := seededPackageImportJob(t, s)
	_, err := s.AdmitPackageImport(t.Context(), run, packageRequest, request)
	require.NoError(t, err)
	job, err := s.ClaimPackageImportJob(t.Context(), "gap-worker", time.Minute)
	require.NoError(t, err)
	key, err := productionstore.PackageRecordKey("VOL001.dat", 1, "DOC-MISSING")
	require.NoError(t, err)
	raw := []byte(`{"doc_id":"DOC-MISSING"}`)
	digest := sha256.Sum256(raw)
	record := productionstore.PackageRecordRow{PackageID: request.PackageID, RowID: key, LoadFile: "VOL001.dat",
		RowOrdinal: 1, OccurrenceID: productionstore.PackageOccurrenceID(request.PackageID, key),
		RawJSON: raw, RawSHA256: hex.EncodeToString(digest[:])}
	receiptID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	receipt := productionstore.PackageImportReceipt{ReceiptID: receiptID, PackageID: request.PackageID,
		RecordKey: key, OccurrenceID: record.OccurrenceID, State: "rejected",
		ReceiptJSON: []byte(`{"reason":"missing_declared_file"}`)}
	_, err = s.RecordPackageGapWithLease(t.Context(), job.ID, job.Epoch, "stale", record, receipt)
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
	_, err = s.PackageImportHead(t.Context(), request.PackageID, key)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	first, err := s.RecordPackageGapWithLease(t.Context(), job.ID, job.Epoch, job.Token, record, receipt)
	require.NoError(t, err)
	require.Empty(t, first.ContentVersionID)
	replayed, err := s.RecordPackageGapWithLease(t.Context(), job.ID, job.Epoch, job.Token, record, receipt)
	require.NoError(t, err)
	require.Equal(t, first, replayed)
	changed := receipt
	changed.State = "skipped"
	_, err = s.RecordPackageGapWithLease(t.Context(), job.ID, job.Epoch, job.Token, record, changed)
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
}

func checkPackageImportProgressIncludesGapsOnCommittedRecords(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	run, packageRequest, request := seededPackageImportJob(t, s)
	_, err := s.AdmitPackageImport(t.Context(), run, packageRequest, request)
	require.NoError(t, err)
	job, err := s.ClaimPackageImportJob(t.Context(), "gap-worker", time.Minute)
	require.NoError(t, err)
	var versionID string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT b.content_version_id
		FROM provenance_version_bindings b JOIN provenance p ON p.identity=b.provenance_identity
		JOIN packages k ON k.ingest_id=p.ingest_id WHERE k.package_id=$1 LIMIT 1`, request.PackageID).Scan(&versionID))
	key, err := productionstore.PackageRecordKey("VOL001.dat", 1, "DOC-A")
	require.NoError(t, err)
	occurrence := productionstore.PackageOccurrenceID(request.PackageID, key)
	raw := []byte(`{"doc_id":"DOC-A"}`)
	digest := sha256.Sum256(raw)
	receiptID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	_, err = s.CommitPackageRecordWithLease(t.Context(), job.ID, job.Epoch, job.Token,
		productionstore.PackageRecordRow{PackageID: request.PackageID, RowID: key, LoadFile: "VOL001.dat",
			RowOrdinal: 1, OccurrenceID: occurrence, RawJSON: raw,
			RawSHA256: hex.EncodeToString(digest[:])}, nil,
		productionstore.PackageImportReceipt{ReceiptID: receiptID, PackageID: request.PackageID, RecordKey: key,
			OccurrenceID: occurrence, ContentVersionID: versionID, State: "committed",
			ReceiptJSON: []byte(`{"gaps":["VOL001/TEXT/A.txt"]}`)})
	require.NoError(t, err)

	progress, err := s.PackageImportProgress(t.Context(), request.PackageID)
	require.NoError(t, err)
	require.Equal(t, 1, progress.Committed)
	require.Equal(t, 1, progress.GapCount)
	require.Equal(t, []string{"VOL001/TEXT/A.txt"}, progress.Gaps)
}

func checkPackageImportProgressNamesRejectedRecordWithEmptyGapArray(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	run, packageRequest, request := seededPackageImportJob(t, s)
	_, err := s.AdmitPackageImport(t.Context(), run, packageRequest, request)
	require.NoError(t, err)
	job, err := s.ClaimPackageImportJob(t.Context(), "gap-worker", time.Minute)
	require.NoError(t, err)
	key, err := productionstore.PackageRecordKey("VOL001.dat", 1, "DOC-EMPTY")
	require.NoError(t, err)
	occurrence := productionstore.PackageOccurrenceID(request.PackageID, key)
	raw := []byte(`{"doc_id":"DOC-EMPTY"}`)
	digest := sha256.Sum256(raw)
	receiptID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	_, err = s.RecordPackageGapWithLease(t.Context(), job.ID, job.Epoch, job.Token,
		productionstore.PackageRecordRow{PackageID: request.PackageID, RowID: key, LoadFile: "VOL001.dat",
			RowOrdinal: 1, OccurrenceID: occurrence, RawJSON: raw,
			RawSHA256: hex.EncodeToString(digest[:])},
		productionstore.PackageImportReceipt{ReceiptID: receiptID, PackageID: request.PackageID,
			RecordKey: key, OccurrenceID: occurrence, State: "rejected",
			ReceiptJSON: []byte(`{"gaps":[]}`)})
	require.NoError(t, err)

	progress, err := s.PackageImportProgress(t.Context(), request.PackageID)
	require.NoError(t, err)
	require.Zero(t, progress.Committed)
	require.Equal(t, 1, progress.GapCount)
	require.Equal(t, []string{key}, progress.Gaps)
}

func checkPackageImportLeaseMayBeReleasedForImmediateRetry(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	run, packageRequest, request := seededPackageImportJob(t, s)
	_, err := s.AdmitPackageImport(t.Context(), run, packageRequest, request)
	require.NoError(t, err)
	claimed, err := s.ClaimPackageImportJob(t.Context(), "first", time.Minute)
	require.NoError(t, err)
	_, err = s.ReleasePackageImportJob(t.Context(), claimed.ID, claimed.Epoch, "stale", "")
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
	_, err = s.ReleasePackageImportJob(t.Context(), claimed.ID, claimed.Epoch, claimed.Token, productionstore.PackageImportSourceChanged)
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
	released, err := s.ReleasePackageImportJob(t.Context(), claimed.ID, claimed.Epoch, claimed.Token, productionstore.PackageImportStorageFull)
	require.NoError(t, err)
	require.Equal(t, productionstore.PackageJobQueued, released.State)
	require.Empty(t, released.Token)
	require.Equal(t, productionstore.PackageImportStorageFull, released.FailureCode)
	reclaimed, err := s.ClaimPackageImportJob(t.Context(), "second", time.Minute)
	require.NoError(t, err)
	require.Equal(t, claimed.ID, reclaimed.ID)
	require.Greater(t, reclaimed.Epoch, claimed.Epoch)
	require.Empty(t, reclaimed.FailureCode)
	_, err = s.ReleasePackageImportJob(t.Context(), reclaimed.ID, reclaimed.Epoch, reclaimed.Token, productionstore.PackageImportAttemptFailed)
	require.NoError(t, err)
	cancelled, err := s.CancelPackageImportJob(t.Context(), request.Owner, request.OperationID)
	require.NoError(t, err)
	require.Equal(t, "cancelled", cancelled.State)
	require.Empty(t, cancelled.FailureCode)
}

func checkStalePackageWorkerCannotCommitARecordAfterCancel(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	run, packageRequest, request := seededPackageImportJob(t, s)
	_, err := s.AdmitPackageImport(t.Context(), run, packageRequest, request)
	require.NoError(t, err)
	claimed, err := s.ClaimPackageImportJob(t.Context(), "worker-one", 5*time.Minute)
	require.NoError(t, err)
	key, err := productionstore.PackageRecordKey("VOL001.dat", 1, "DOC-A")
	require.NoError(t, err)
	var versionID string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT b.content_version_id
		FROM provenance_version_bindings b JOIN provenance p ON p.identity=b.provenance_identity
		JOIN packages k ON k.ingest_id=p.ingest_id WHERE k.package_id=$1 LIMIT 1`, request.PackageID).Scan(&versionID))
	_, err = s.CancelPackageImportJob(t.Context(), request.Owner, request.OperationID)
	require.NoError(t, err)
	occurrence := productionstore.PackageOccurrenceID(request.PackageID, key)
	raw := []byte(`{}`)
	digest := sha256.Sum256(raw)
	receiptID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	_, err = s.CommitPackageRecordWithLease(t.Context(), claimed.ID, claimed.Epoch, claimed.Token,
		productionstore.PackageRecordRow{PackageID: request.PackageID, RowID: key, LoadFile: "VOL001.dat",
			RowOrdinal: 1, OccurrenceID: occurrence, RawJSON: raw,
			RawSHA256: hex.EncodeToString(digest[:])}, nil,
		productionstore.PackageImportReceipt{ReceiptID: receiptID, PackageID: request.PackageID, RecordKey: key,
			OccurrenceID: occurrence, ContentVersionID: versionID, State: "committed", ReceiptJSON: []byte(`{}`)})
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
	_, err = s.PackageRecord(t.Context(), request.PackageID, key)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func checkPackageImportFinishRejectsUnrelatedSnapshot(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	run, packageRequest, request := seededPackageImportJob(t, s)
	_, err := s.AdmitPackageImport(t.Context(), run, packageRequest, request)
	require.NoError(t, err)
	claimed, err := s.ClaimPackageImportJob(t.Context(), "worker-one", 5*time.Minute)
	require.NoError(t, err)
	var unrelated string
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT snapshot_id FROM collection_snapshots ORDER BY snapshot_id LIMIT 1`).Scan(&unrelated))
	members, err := s.SnapshotMembers(t.Context(), unrelated, 0, 10)
	require.NoError(t, err)
	_, err = s.FinishPackageImportJob(t.Context(), claimed.ID, claimed.Epoch, claimed.Token,
		"complete", "", unrelated, storetest.StreamSnapshotMembers(t, members...))
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
	pkg, err := s.Package(t.Context(), request.PackageID)
	require.NoError(t, err)
	require.Equal(t, "importing", pkg.State)
}

func checkPackageImportFinishPublishesOnlyMatchingReceiptSnapshot(t *testing.T, newStore func(*testing.T) *store.Store) {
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
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT n.id,v.version_id,v.blob_hash,v.size,n.name
		FROM provenance p JOIN nodes n ON n.id=p.node_id
		JOIN content_versions v ON v.version_id=n.current_version_id
		WHERE p.ingest_id=$1 LIMIT 1`, pkg.IngestID).Scan(&nodeID, &versionID, &blobSHA, &size, &name))
	key, err := productionstore.PackageRecordKey("VOL001.dat", 1, "DOC-A")
	require.NoError(t, err)
	occurrence := productionstore.PackageOccurrenceID(pkg.PackageID, key)
	raw := []byte(`{}`)
	hash := sha256.Sum256(raw)
	receiptID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	_, err = s.CommitPackageRecordWithLease(t.Context(), claimed.ID, claimed.Epoch, claimed.Token,
		productionstore.PackageRecordRow{PackageID: pkg.PackageID, RowID: key, LoadFile: "VOL001.dat", RowOrdinal: 1,
			OccurrenceID: occurrence, RawJSON: raw, RawSHA256: hex.EncodeToString(hash[:])}, nil,
		productionstore.PackageImportReceipt{ReceiptID: receiptID, PackageID: pkg.PackageID, RecordKey: key,
			OccurrenceID: occurrence, ContentVersionID: versionID, State: "committed", ReceiptJSON: []byte(`{}`)})
	require.NoError(t, err)
	snapshotID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	member := querystore.CollectionSnapshotMember{
		Ordinal: 1, OccurrenceID: occurrence, NodeID: nodeID, ContentVersionID: versionID,
		BlobSHA256: blobSHA, Size: size, FamilyID: occurrence, FamilyOrder: 1,
		DisplayName: name, FrozenFieldsJSON: "{}", DocumentKind: "other",
	}
	wrongOccurrence := member
	wrongOccurrence.OccurrenceID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	wrongOccurrence.FamilyID = wrongOccurrence.OccurrenceID
	_, err = s.FinishPackageImportJob(t.Context(), claimed.ID, claimed.Epoch, claimed.Token,
		"complete", "", snapshotID, storetest.StreamSnapshotMembers(t, wrongOccurrence))
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
	_, err = s.CollectionSnapshot(t.Context(), snapshotID)
	require.ErrorIs(t, err, corestore.ErrNotFound, "receipt mismatch must roll back the sealed snapshot")
	members, err := s.SnapshotMembers(t.Context(), snapshotID, 0, 10)
	require.NoError(t, err)
	require.Empty(t, members)
	_, err = s.FinishPackageImportJob(t.Context(), claimed.ID, claimed.Epoch, claimed.Token,
		"complete", productionstore.PackageImportSourceChanged, snapshotID, storetest.StreamSnapshotMembers(t, member))
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
	finished, err := s.FinishPackageImportJob(t.Context(), claimed.ID, claimed.Epoch, claimed.Token,
		"complete", "", snapshotID, storetest.StreamSnapshotMembers(t, member))
	require.NoError(t, err)
	require.Equal(t, "complete", finished.State)
	pkg, err = s.Package(t.Context(), pkg.PackageID)
	require.NoError(t, err)
	require.Equal(t, snapshotID, pkg.SnapshotID)
	require.Equal(t, "complete", pkg.State)

	// A separate job exercises failed finalization and admission replay.
	failedStore := newStore(t)
	run, packageRequest, request = seededPackageImportJob(t, failedStore)
	_, err = failedStore.AdmitPackageImport(t.Context(), run, packageRequest, request)
	require.NoError(t, err)
	job, err := failedStore.ClaimPackageImportJob(t.Context(), "worker", time.Minute)
	require.NoError(t, err)
	_, err = failedStore.FinishPackageImportJob(t.Context(), job.ID, job.Epoch, job.Token, "failed", "unknown", "", nil)
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
	failed, err := failedStore.FinishPackageImportJob(t.Context(), job.ID, job.Epoch, job.Token, "failed", productionstore.PackageImportSourceChanged, "", nil)
	require.NoError(t, err)
	got, err := failedStore.PackageImportJob(t.Context(), request.Owner, request.OperationID)
	require.NoError(t, err)
	require.Equal(t, failed, got)
	require.Equal(t, "source_changed", got.FailureCode)
	require.Equal(t, request.JobJSON, got.JobJSON)
	retry := request
	retry.ID, err = corestore.NewUUIDv4()
	require.NoError(t, err)
	replay, err := failedStore.AdmitPackageImport(t.Context(), run, packageRequest, retry)
	require.NoError(t, err)
	require.Equal(t, failed, replay)
}

func TestPackageImportFailureSurvivesReopenAndMetadataRestore(t *testing.T) {
	t.Parallel()
	for _, code := range []string{productionstore.PackageImportSourceChanged, productionstore.PackageImportStorageFull} {
		t.Run(code, func(t *testing.T) {
			s := storetest.New(t)
			run, pkg, request := seededPackageImportJob(t, s)
			_, err := s.AdmitPackageImport(t.Context(), run, pkg, request)
			require.NoError(t, err)
			job, err := s.ClaimPackageImportJob(t.Context(), "worker", time.Minute)
			require.NoError(t, err)
			if code == productionstore.PackageImportStorageFull {
				_, err = s.ReleasePackageImportJob(t.Context(), job.ID, job.Epoch, job.Token, code)
			} else {
				_, err = s.FinishPackageImportJob(t.Context(), job.ID, job.Epoch, job.Token, "failed", code, "", nil)
			}
			require.NoError(t, err)
			require.NoError(t, s.Close())
			reopened, err := store.Open(t.Context(), s.DBPath)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reopened.Close()) })
			var exported bytes.Buffer
			require.NoError(t, reopened.ExportMetadata(t.Context(), &exported))
			restored := storetest.New(t)
			require.NoError(t, restored.ImportMetadata(t.Context(), &exported))
			for _, catalog := range []*store.Store{reopened, restored} {
				got, err := catalog.PackageImportJob(t.Context(), request.Owner, request.OperationID)
				require.NoError(t, err)
				require.Equal(t, code, got.FailureCode)
				require.Equal(t, request.JobJSON, got.JobJSON)
			}
		})
	}
}

func TestPackageImportRejectsInvalidStoredFailureCode(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	run, pkg, request := seededPackageImportJob(t, s)
	_, err := s.AdmitPackageImport(t.Context(), run, pkg, request)
	require.NoError(t, err)
	for _, tc := range []struct{ state, code string }{{"queued", productionstore.PackageImportSourceChanged}, {"failed", "unknown"}} {
		storetest.MustExec(t, s.DB, `UPDATE package_import_jobs SET state=$1,failure_code=$2`, tc.state, tc.code)
		_, err = s.PackageImportJob(t.Context(), request.Owner, request.OperationID)
		require.ErrorIs(t, err, querystore.ErrPackageConflict)
	}
}

func TestPackageImportMetadataRejectsInvalidFailure(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	_, _, request := seededPackageImportJob(t, s)
	tx, err := s.DB.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	for _, tc := range []struct{ state, code string }{{"queued", "source_changed"}, {"failed", "unknown"}} {
		job := productionstore.PackageImportJobRow{PackageImportJobRequest: request, State: tc.state, CreatedAt: corestore.NowRFC3339(), UpdatedAt: corestore.NowRFC3339()}
		job.FailureCode = tc.code
		data, checksum, err := productionstore.SnapshotRowBytes(job)
		require.NoError(t, err)
		err = productionstore.ImportPackageImportMetadata(t.Context(), tx, productionstore.MetadataPackageImportRow{
			Type: productionstore.MetadataPackageImportJobType, CanonicalJSON: data, Checksum: checksum,
		}, false)
		require.ErrorIs(t, err, querystore.ErrPackageConflict)
	}
}

func TestPackageImportJobSurvivesMetadataRestoreWithoutLease(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	run, packageRequest, request := seededPackageImportJob(t, s)
	_, err := s.AdmitPackageImport(t.Context(), run, packageRequest, request)
	require.NoError(t, err)
	claimed, err := s.ClaimPackageImportJob(t.Context(), "worker-a", time.Minute)
	require.NoError(t, err)
	require.Equal(t, productionstore.PackageJobRunning, claimed.State)

	exported := storetest.ExportMetadata(t, s)
	restored := storetest.RestoreMetadata(t, exported)

	job, err := restored.PackageImportJob(t.Context(), request.Owner, request.OperationID)
	require.NoError(t, err)
	require.Equal(t, productionstore.PackageJobQueued, job.State)
	require.Equal(t, request.JobJSON, job.JobJSON)
	reclaimed, err := restored.ClaimPackageImportJob(t.Context(), "worker-b", time.Minute)
	require.NoError(t, err)
	require.Equal(t, job.ID, reclaimed.ID)
}

func checkRevokePackageImportOwnerCancelsQueuedWork(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	run, packageRequest, request := seededPackageImportJob(t, s)
	_, err := s.AdmitPackageImport(t.Context(), run, packageRequest, request)
	require.NoError(t, err)

	require.NoError(t, s.RevokePackageImportOwner(t.Context(), "another-operator"))
	kept, err := s.PackageImportJob(t.Context(), request.Owner, request.OperationID)
	require.NoError(t, err)
	require.Equal(t, productionstore.PackageJobQueued, kept.State)
	unfinished, err := s.UnfinishedPackageWork(t.Context())
	require.NoError(t, err)
	require.True(t, unfinished)

	require.NoError(t, s.RevokePackageImportOwner(t.Context(), request.Owner))
	unfinished, err = s.UnfinishedPackageWork(t.Context())
	require.NoError(t, err)
	require.False(t, unfinished)
	revoked, err := s.PackageImportJob(t.Context(), request.Owner, request.OperationID)
	require.NoError(t, err)
	require.Equal(t, "cancelled", revoked.State)
}

func checkPackageImportDiscardRepairsOrRetainsPhotoAssets(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, outcome := range []string{"cancelled", "failed", "checkout-pinned"} {
		t.Run(outcome, func(t *testing.T) {
			s := newStore(t)
			request, run, original := storetest.PrepareReceivedPackage(t, s, "photo-"+outcome)
			image, err := s.IngestFileExact(t.Context(), run, s.RootID(), "synthetic.jpg",
				storetest.FakeHash("pkg-photo"), 1, "image/jpeg", "synthetic.jpg", "")
			require.NoError(t, err)
			tag := storetest.MustTag(t, s, "imported")
			for _, id := range []int64{original.ID, image.ID, s.RootID()} {
				storetest.MustAssignTag(t, s, tag.ID, id, corestore.UnconditionalRev)
			}
			_, before, err := s.VaultChanges(t.Context(), "", 500)
			require.NoError(t, err)
			asset := storetest.MustAssetOf(t, s, image.ID)
			if outcome == "checkout-pinned" {
				_, _, _, err = s.CreatePhotoCheckout(t.Context(), photostore.PhotoCheckoutSelection{AssetIDs: []string{asset.ID}}, "checkout", "", 0)
				require.NoError(t, err)
			}
			job := storetest.PackageImportJobRequest(t, s, request)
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
			storetest.AssertTagAssignmentCounts(t, s)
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
			require.NoError(t, s.DB.QueryRowContext(t.Context(),
				`SELECT COUNT(*) FROM photo_change_receipts WHERE asset_id=$1 AND operation='purge'`, asset.ID).Scan(&purges))
			repaired := storetest.MustAsset(t, s, asset.ID)
			if outcome == "checkout-pinned" {
				require.Equal(t, asset, repaired)
				storetest.MustNode(t, s, image.ID)
				require.Zero(t, purges)
				return
			}
			require.Empty(t, repaired.Files)
			require.Equal(t, asset.Revision+1, repaired.Revision)
			require.Equal(t, 1, purges)
			require.NoError(t, photostore.ValidatePhotoMetadataState(t.Context(), s.DB, vaultrecord.CurrentStorageSchemaVersion, s.PostgresSchema != ""))
		})
	}
}
