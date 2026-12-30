package storetest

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
	"go.kenn.io/docbank/internal/store"
)

func PrepareReceivedPackage(t *testing.T, s *store.Store, name string) (productionstore.PackageRequest, photostore.IngestRun, corestore.Node) {
	t.Helper()
	request := ValidPackageRequest(t, s)
	run := MustIngestRun(t, s, "package:loadfile", name)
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

func PackageImportJobRequest(t *testing.T, s *store.Store, pkg productionstore.PackageRequest) productionstore.PackageImportJobRequest {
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
		RequestSHA256: FakeHash("ab"), PreflightID: preflightID, PackageID: pkg.PackageID,
		JobJSON: []byte(`{"accept_partial":false,"index_supplied_text":true,"source_kind":"root","source_locator":"synthetic-root"}`)}
}

func SeedReceivedPackage(t *testing.T, s *store.Store, name string) (productionstore.Package, corestore.Node) {
	t.Helper()
	request, run, node := PrepareReceivedPackage(t, s, name)
	_, err := s.AdmitPackageImport(t.Context(), run, request, PackageImportJobRequest(t, s, request))
	require.NoError(t, err)
	pkg, err := s.Package(t.Context(), request.PackageID)
	require.NoError(t, err)
	return pkg, node
}

func ReceivedRecordPublication(t *testing.T, s *store.Store) (productionstore.PackageImportJob, productionstore.PackageRecordRow, []productionstore.PackageLabelRow, productionstore.PackageImportReceipt) {
	t.Helper()
	pkg, node := SeedReceivedPackage(t, s, "alpha")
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

func CommitReceivedLabel(t *testing.T, s *store.Store, pkg productionstore.Package, versionID, label string) {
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
	version := MustVersion(t, s, versionID)
	members := StreamSnapshotMembers(t, querystore.CollectionSnapshotMember{Ordinal: 1, OccurrenceID: occurrence, NodeID: version.NodeID,
		ContentVersionID: versionID, BlobSHA256: version.BlobHash, Size: version.Size,
		FamilyID: occurrence, FamilyOrder: 1, DocumentKind: "other", FrozenFieldsJSON: "{}"})
	_, err = s.FinishPackageImportJob(t.Context(), job.ID, job.Epoch, job.Token, "complete", "", uuid.New().String(), members)
	require.NoError(t, err)
}
