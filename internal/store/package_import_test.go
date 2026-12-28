package store

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/loadfile"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/querystore"
)

func TestPackageRecordKeysSeparateStructuredInputs(t *testing.T) {
	t.Parallel()
	first, err := productionstore.PackageRecordKey("a", 1, "x/2/y")
	require.NoError(t, err)
	second, err := productionstore.PackageRecordKey("a/1/x", 2, "y")
	require.NoError(t, err)
	require.NotEqual(t, first, second)
	require.True(t, canonical.IsSHA256Hex(first))
	require.Len(t, productionstore.PackageOccurrenceID("package-a", first), 32)
	require.NotEqual(t, productionstore.PackageOccurrenceID("package-a", first), productionstore.PackageOccurrenceID("package-b", first))
	_, err = productionstore.PackageRecordKey("a", 0, "x")
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
}

func prepareReceivedPackage(t *testing.T, s *Store, name string) (productionstore.PackageRequest, photostore.IngestRun, corestore.Node) {
	t.Helper()
	request := validPackageRequest(t, s)
	run := mustIngestRun(t, s, "package:loadfile", name)
	content := []byte("Synthetic imported record " + name)
	digest := sha256.Sum256(content)
	node, err := s.IngestFileExact(t.Context(), run, s.RootID(), name+".txt",
		hex.EncodeToString(digest[:]), int64(len(content)), "text/plain", name+".txt", "")
	require.NoError(t, err)
	request.SnapshotID = ""
	request.Direction = productionstore.PackageDirectionReceived
	request.State = "importing"
	request.IngestID = run.ID()
	request.ManifestSHA256 = request.ManifestBlobSHA256
	profile, err := canonical.Marshal(loadfile.Profile{ID: "dat-concordance-v1"})
	require.NoError(t, err)
	profileHash := sha256.Sum256(profile)
	request.ProfileJSON, request.ProfileSHA256 = string(profile), hex.EncodeToString(profileHash[:])

	return request, run, node
}

func packageImportJobRequest(t *testing.T, s *Store, pkg productionstore.PackageRequest) productionstore.PackageImportJobRequest {
	t.Helper()
	preflightID := uuid.New().String()
	owner := "synthetic-operator"
	_, err := s.PutPackagePreflight(t.Context(), productionstore.PackagePreflightRecord{
		PreflightID: preflightID, Owner: owner, SourceKind: "root", SourceRef: "synthetic-root-digest",
		SourceLocator: "synthetic-root", ProfileJSON: pkg.ProfileJSON, MappingJSON: pkg.MappingJSON,
		ProfileSHA256: pkg.ProfileSHA256, MappingSHA256: pkg.MappingSHA256,
		ManifestSHA256: pkg.ManifestSHA256, ManifestBlobSHA256: pkg.ManifestBlobSHA256,
		CanonicalJSON: []byte(`{}`), DiagnosticsJSON: []byte(`[]`),
	})
	require.NoError(t, err)
	return productionstore.PackageImportJobRequest{ID: uuid.New().String(), Owner: owner, OperationID: uuid.New().String(),
		RequestSHA256: fakeHash("ab"), PreflightID: preflightID, PackageID: pkg.PackageID,
		JobJSON: []byte(`{"accept_partial":false,"index_supplied_text":true,"source_kind":"root","source_locator":"synthetic-root"}`)}
}

func seedReceivedPackage(t *testing.T, s *Store, name string) (productionstore.Package, corestore.Node) {
	t.Helper()
	request, run, node := prepareReceivedPackage(t, s, name)
	_, err := s.AdmitPackageImport(t.Context(), run, request, packageImportJobRequest(t, s, request))
	require.NoError(t, err)
	pkg, err := s.Package(t.Context(), request.PackageID)
	require.NoError(t, err)
	return pkg, node
}

func receivedRecordPublication(t *testing.T, s *Store) (productionstore.PackageImportJob, productionstore.PackageRecordRow, []productionstore.PackageLabelRow, productionstore.PackageImportReceipt) {
	t.Helper()
	pkg, node := seedReceivedPackage(t, s, "alpha")
	job, err := s.ClaimPackageImportJob(t.Context(), "record-worker", time.Minute)
	require.NoError(t, err)
	key, err := productionstore.PackageRecordKey("VOL001.dat", 1, "DOC-A")
	require.NoError(t, err)
	occurrence := productionstore.PackageOccurrenceID(pkg.PackageID, key)
	raw := []byte(`{"BEGBATES":"EXT000001"}`)
	hash := sha256.Sum256(raw)
	record := productionstore.PackageRecordRow{PackageID: pkg.PackageID, RowID: key, LoadFile: "VOL001.dat",
		RowOrdinal: 1, OccurrenceID: occurrence, RawJSON: raw,
		RawSHA256: hex.EncodeToString(hash[:]), Sensitive: true}
	labels := []productionstore.PackageLabelRow{{PackageID: pkg.PackageID, Provenance: productionstore.PackageDirectionReceived, LabelSet: "EXT",
		Label: "EXT000001", OccurrenceID: occurrence,
		ContentVersionID: node.CurrentVersionID, PageState: "unknown", Endpoint: "begin"}}
	for _, number := range []int{2, 1} {
		page := labels[0]
		page.Endpoint, page.PageNumber = "page", number
		labels = append(labels, page)
	}
	receiptID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	receipt := productionstore.PackageImportReceipt{ReceiptID: receiptID, PackageID: pkg.PackageID,
		RecordKey: key, OccurrenceID: occurrence, ContentVersionID: node.CurrentVersionID,
		State: "committed", ReceiptJSON: []byte(`{}`)}
	return job, record, labels, receipt
}

func checkCommitPackageRecordWithLeaseReplaysExactPayload(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	job, record, labels, receipt := receivedRecordPublication(t, s)
	first, err := s.CommitPackageRecordWithLease(t.Context(), job.ID, job.Epoch, job.Token, record, labels, receipt)
	require.NoError(t, err)
	second, err := s.CommitPackageRecordWithLease(t.Context(), job.ID, job.Epoch, job.Token, record, labels, receipt)
	require.NoError(t, err)
	require.Equal(t, first, second)
	assigned := labels[0]
	assigned.Provenance, assigned.LabelSet, assigned.Label = "assigned", "LOCAL", "OUR000041"
	require.NoError(t, s.AssignPackageLabels(t.Context(), record.PackageID, record.OccurrenceID, receipt.ContentVersionID, []productionstore.PackageLabelRow{assigned}))
	require.NoError(t, s.AssignPackageLabels(t.Context(), record.PackageID, record.OccurrenceID, receipt.ContentVersionID, []productionstore.PackageLabelRow{assigned}))
	changedAssignment := assigned
	changedAssignment.Label = "OUR000042"
	require.ErrorIs(t, s.AssignPackageLabels(t.Context(), record.PackageID, record.OccurrenceID, receipt.ContentVersionID, []productionstore.PackageLabelRow{changedAssignment}), querystore.ErrPackageConflict)

	third, err := s.CommitPackageRecordWithLease(t.Context(), job.ID, job.Epoch, job.Token, record, labels, receipt)
	require.NoError(t, err, "an assigned label cannot change a received-record replay")
	require.Equal(t, first, third)
	read, err := s.PackageRecord(t.Context(), record.PackageID, record.RowID)
	require.NoError(t, err)
	require.Equal(t, record, read)
	changed := record
	changed.RawJSON = []byte(`{"BEGBATES":"EXT000009"}`)
	changedHash := sha256.Sum256(changed.RawJSON)
	changed.RawSHA256 = hex.EncodeToString(changedHash[:])
	_, err = s.CommitPackageRecordWithLease(t.Context(), job.ID, job.Epoch, job.Token, changed, labels, receipt)
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
	changedLabels := append([]productionstore.PackageLabelRow{}, labels...)
	changedLabels[0].Label = "EXT000009"
	_, err = s.CommitPackageRecordWithLease(t.Context(), job.ID, job.Epoch, job.Token, record, changedLabels, receipt)
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
}

func TestAssignPackageLabelsIsIdempotentAndSeparateFromReceivedAuthority(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	pkg, node := seedReceivedPackage(t, s, "assigned-labels")
	key, err := productionstore.PackageRecordKey("VOL001.dat", 1, "DOC-A")
	require.NoError(t, err)
	occurrence := productionstore.PackageOccurrenceID(pkg.PackageID, key)
	commitReceivedLabel(t, s, pkg, node.CurrentVersionID, "EXT000001")
	received := productionstore.PackageLabelRow{PackageID: pkg.PackageID, Provenance: productionstore.PackageDirectionReceived,
		LabelSet: "sender", Label: "EXT000001", OccurrenceID: occurrence,
		ContentVersionID: node.CurrentVersionID, PageState: "unknown", Endpoint: "begin"}
	assigned := productionstore.PackageLabelRow{PackageID: pkg.PackageID, Provenance: "assigned", LabelSet: "CASE",
		Label: "CASE000001", OccurrenceID: occurrence,
		ContentVersionID: node.CurrentVersionID, PageState: "verified", Endpoint: "begin"}
	pageOne, pageTwo := assigned, assigned
	pageOne.Endpoint, pageOne.PageNumber = "page", 1
	pageTwo.Endpoint, pageTwo.PageNumber = "page", 2
	require.NoError(t, s.AssignPackageLabels(t.Context(), pkg.PackageID, occurrence,
		node.CurrentVersionID, []productionstore.PackageLabelRow{pageTwo, assigned, pageOne}))
	require.NoError(t, s.AssignPackageLabels(t.Context(), pkg.PackageID, occurrence,
		node.CurrentVersionID, []productionstore.PackageLabelRow{pageOne, pageTwo, assigned}))
	labels, err := s.PackageLabels(t.Context(), pkg.PackageID, occurrence)
	require.NoError(t, err)
	require.Equal(t, []productionstore.PackageLabelRow{assigned, pageOne, pageTwo, received}, labels)
	original := exportMetadata(t, s)
	restored := restoreMetadata(t, original)
	require.NoError(t, restored.AssignPackageLabels(t.Context(), pkg.PackageID, occurrence,
		node.CurrentVersionID, []productionstore.PackageLabelRow{pageTwo, pageOne, assigned}))
	restoredLabels, err := restored.PackageLabels(t.Context(), pkg.PackageID, occurrence)
	require.NoError(t, err)
	require.Equal(t, labels, restoredLabels)
	exported := exportMetadata(t, restored)
	require.Equal(t, original, exported)
	changed := assigned
	changed.Label = "CASE000002"
	require.ErrorIs(t, s.AssignPackageLabels(t.Context(), pkg.PackageID, occurrence,
		node.CurrentVersionID, []productionstore.PackageLabelRow{changed}), querystore.ErrPackageConflict)
}

func TestPackageImportReceiptIsUniquePerRecordKey(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	pkg, node := seedReceivedPackage(t, s, "unique-receipt")
	commitReceivedLabel(t, s, pkg, node.CurrentVersionID, "EXT000001")
	key, err := productionstore.PackageRecordKey("VOL001.dat", 1, "DOC-A")
	require.NoError(t, err)
	original, err := s.PackageImportHead(t.Context(), pkg.PackageID, key)
	require.NoError(t, err)
	_, err = s.DB.ExecContext(t.Context(), `INSERT INTO package_import_receipts
		SELECT ?,package_id,record_key,occurrence_id,content_version_id,state,receipt_json,recorded_at
		FROM package_import_receipts WHERE receipt_id=?`, uuid.New().String(), original.ReceiptID)
	require.ErrorContains(t, err, "UNIQUE constraint failed: package_import_receipts.package_id, package_import_receipts.record_key")
	selected, err := s.PackageImportHead(t.Context(), pkg.PackageID, key)
	require.NoError(t, err)
	require.Equal(t, original, selected)
}

func commitReceivedLabel(t *testing.T, s *Store, pkg productionstore.Package, versionID, label string) {
	t.Helper()
	job, err := s.ClaimPackageImportJob(t.Context(), "record-worker", time.Minute)
	require.NoError(t, err)
	require.Equal(t, pkg.PackageID, job.PackageID)
	key, err := productionstore.PackageRecordKey("VOL001.dat", 1, "DOC-A")
	require.NoError(t, err)
	occurrence := productionstore.PackageOccurrenceID(pkg.PackageID, key)
	raw := []byte(`{"BEGBATES":"` + label + `"}`)
	hash := sha256.Sum256(raw)
	record := productionstore.PackageRecordRow{PackageID: pkg.PackageID, RowID: key, LoadFile: "VOL001.dat",
		RowOrdinal: 1, OccurrenceID: occurrence, RawJSON: raw,
		RawSHA256: hex.EncodeToString(hash[:])}
	labelRow := productionstore.PackageLabelRow{PackageID: pkg.PackageID, Provenance: productionstore.PackageDirectionReceived,
		LabelSet: "sender", Label: label,
		OccurrenceID: occurrence, ContentVersionID: versionID,
		PageState: "unknown", Endpoint: "begin"}
	receiptID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	_, err = s.CommitPackageRecordWithLease(t.Context(), job.ID, job.Epoch, job.Token, record, []productionstore.PackageLabelRow{labelRow}, productionstore.PackageImportReceipt{
		ReceiptID: receiptID, PackageID: pkg.PackageID, RecordKey: key,
		OccurrenceID: occurrence, ContentVersionID: versionID, State: "committed",
		ReceiptJSON: []byte(`{}`),
	})
	require.NoError(t, err)
	version := mustVersion(t, s, versionID)
	members := streamSnapshotMembers(t, querystore.CollectionSnapshotMember{Ordinal: 1, OccurrenceID: occurrence, NodeID: version.NodeID,
		ContentVersionID: versionID, BlobSHA256: version.BlobHash, Size: version.Size,
		FamilyID: occurrence, FamilyOrder: 1, DocumentKind: "other", FrozenFieldsJSON: "{}"})
	_, err = s.FinishPackageImportJob(t.Context(), job.ID, job.Epoch, job.Token, "complete", "", uuid.New().String(), members)
	require.NoError(t, err)
}

func checkReceivedLabelLookupRequiresScopeWhenSenderReusesIt(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	first, firstNode := seedReceivedPackage(t, s, "alpha")
	commitReceivedLabel(t, s, first, firstNode.CurrentVersionID, "EXT000001")
	run := mustIngestRun(t, s, "package:loadfile", "beta")
	content := []byte("Second imported record")
	digest := sha256.Sum256(content)
	secondNode, err := s.IngestFileExact(t.Context(), run, s.RootID(), "beta.txt",
		hex.EncodeToString(digest[:]), int64(len(content)), "text/plain", "beta.txt", "")
	require.NoError(t, err)
	secondRequest := first.PackageRequest
	secondRequest.PackageID, err = corestore.NewUUIDv4()
	require.NoError(t, err)
	secondRequest.IngestID = run.ID()
	_, err = s.AdmitPackageImport(t.Context(), run, secondRequest, packageImportJobRequest(t, s, secondRequest))
	require.NoError(t, err)
	second, err := s.Package(t.Context(), secondRequest.PackageID)
	require.NoError(t, err)
	commitReceivedLabel(t, s, second, secondNode.CurrentVersionID, "EXT000001")
	_, err = s.LookupPackageLabel(t.Context(), "EXT000001", "", "", productionstore.PackageDirectionReceived)
	require.ErrorIs(t, err, productionstore.ErrAmbiguousLabel)
	require.ErrorContains(t, err, first.PackageID)
	require.ErrorContains(t, err, second.PackageID)
	rows, err := s.LookupPackageLabel(t.Context(), "EXT000001", first.PackageID, "", productionstore.PackageDirectionReceived)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, first.PackageID, rows[0].PackageID)
	require.Equal(t, "unknown", rows[0].PageState)
}

func checkReceivedLabelLookupTreatsDocumentAndPageEndpointsAsOneOccurrence(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	pkg, node := seedReceivedPackage(t, s, "same-occurrence")
	job, err := s.ClaimPackageImportJob(t.Context(), "record-worker", time.Minute)
	require.NoError(t, err)
	key, err := productionstore.PackageRecordKey("VOL001.dat", 1, "DOC-A")
	require.NoError(t, err)
	occurrence := productionstore.PackageOccurrenceID(pkg.PackageID, key)
	raw := []byte(`{"BEGBATES":"EXT000001"}`)
	digest := sha256.Sum256(raw)
	base := productionstore.PackageLabelRow{PackageID: pkg.PackageID, Provenance: productionstore.PackageDirectionReceived,
		LabelSet: "sender", Label: "EXT000001",
		OccurrenceID: occurrence, ContentVersionID: node.CurrentVersionID}
	begin := base
	begin.Endpoint, begin.PageState = "begin", "unknown"
	page := base
	page.Endpoint, page.PageState, page.PageNumber = "page", "verified", 1
	receiptID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	_, err = s.CommitPackageRecordWithLease(t.Context(), job.ID, job.Epoch, job.Token, productionstore.PackageRecordRow{PackageID: pkg.PackageID,
		RowID: key, LoadFile: "VOL001.dat", RowOrdinal: 1, OccurrenceID: occurrence,
		RawJSON: raw, RawSHA256: hex.EncodeToString(digest[:])}, []productionstore.PackageLabelRow{begin, page},
		productionstore.PackageImportReceipt{ReceiptID: receiptID, PackageID: pkg.PackageID, RecordKey: key,
			OccurrenceID: occurrence, ContentVersionID: node.CurrentVersionID,
			State: "committed", ReceiptJSON: []byte(`{}`)})
	require.NoError(t, err)
	labels, err := s.LookupPackageLabel(t.Context(), "EXT000001", pkg.PackageID, "sender", productionstore.PackageDirectionReceived)
	require.NoError(t, err)
	require.Len(t, labels, 2)
}

func TestPackageImportReceiptsAndLabelsSurviveMetadataRestore(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	pkg, node := seedReceivedPackage(t, s, "portable")
	commitReceivedLabel(t, s, pkg, node.CurrentVersionID, "EXT000001")
	original := exportMetadata(t, s)
	restored := restoreMetadata(t, original)
	rows, err := restored.LookupPackageLabel(t.Context(), "EXT000001", pkg.PackageID, "", productionstore.PackageDirectionReceived)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, node.CurrentVersionID, rows[0].ContentVersionID)
	key, err := productionstore.PackageRecordKey("VOL001.dat", 1, "DOC-A")
	require.NoError(t, err)
	head, err := restored.PackageImportHead(t.Context(), pkg.PackageID, key)
	require.NoError(t, err)
	require.Equal(t, productionstore.PackageOccurrenceID(pkg.PackageID, key), head.OccurrenceID)
	replay := exportMetadata(t, restored)
	require.Equal(t, original, replay)
}

func checkPackageRecordRejectsVersionOutsideItsIngest(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	pkg, _ := seedReceivedPackage(t, s, "owned")
	job, err := s.ClaimPackageImportJob(t.Context(), "record-worker", time.Minute)
	require.NoError(t, err)
	foreign := mustFile(t, s, s.RootID(), "foreign.txt", fakeHash("fe"), 10, "text/plain")
	key, err := productionstore.PackageRecordKey("VOL001.dat", 2, "DOC-B")
	require.NoError(t, err)
	occurrence := productionstore.PackageOccurrenceID(pkg.PackageID, key)
	raw := []byte(`{}`)
	digest := sha256.Sum256(raw)
	record := productionstore.PackageRecordRow{PackageID: pkg.PackageID, RowID: key, LoadFile: "VOL001.dat",
		RowOrdinal: 2, OccurrenceID: occurrence, RawJSON: raw, RawSHA256: hex.EncodeToString(digest[:])}
	receiptID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	_, err = s.CommitPackageRecordWithLease(t.Context(), job.ID, job.Epoch, job.Token, record, nil, productionstore.PackageImportReceipt{
		ReceiptID: receiptID, PackageID: pkg.PackageID, RecordKey: key,
		OccurrenceID: occurrence, ContentVersionID: foreign.CurrentVersionID,
		State: "committed", ReceiptJSON: []byte(`{}`),
	})
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
}
