package productionstore_test

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/loadfile"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkPackageLabelCandidatesPublishedBates(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	ctx := t.Context()
	s := newStore(t)
	// Redaction snapshots have no package. Page three starts the second document.
	artifact, _ := seedBatesSearchArtifact(t, s)
	other := artifact.Pages[2]
	const nulLabel = "sender\x00label"
	received, snapshot, inputs := importPDFPackage(t, s, other.Label, nulLabel)

	first, cursor, err := s.PackageLabelCandidates(ctx, other.Label, "", "", "", "", 1)
	require.NoError(t, err)
	require.NotEmpty(t, cursor)
	require.Len(t, first, 1)
	require.Empty(t, first[0].PackageID)
	require.Equal(t, other.OccurrenceID, first[0].OccurrenceID)
	require.Equal(t, 1, first[0].PageNumber)
	last, end, err := s.PackageLabelCandidates(ctx, other.Label, "", "", "", cursor, 1)
	require.NoError(t, err)
	require.Empty(t, end)
	require.Len(t, last, 1)
	require.Equal(t, received.PackageID, last[0].PackageID)
	imported, _, err := s.PackageLabelCandidates(ctx, other.Label, received.PackageID, "", "", "", 2)
	require.NoError(t, err)
	require.Equal(t, last, imported)
	nul, _, err := s.PackageLabelCandidates(ctx, nulLabel, "", "", "", "", 2)
	require.NoError(t, err)
	require.Len(t, nul, 1)
	require.Equal(t, nulLabel, nul[0].Label)
	require.Equal(t, received.PackageID, nul[0].PackageID)

	stamped := publishBatesStamps(t, s, snapshot, inputs, "OUR")
	allocation, err := s.BatesAllocation(ctx, stamped.AllocationID)
	require.NoError(t, err)
	label := stamped.Pages[1].Label
	items, next, err := s.PackageLabelCandidates(ctx, label, "", "", "", "", 1)
	require.NoError(t, err)
	require.Empty(t, next)
	require.Equal(t, []productionstore.PackageLabelRow{{
		PackageID: received.PackageID, Provenance: "assigned", LabelSet: allocation.NamespaceID, Label: label,
		OccurrenceID: inputs[1].OccurrenceID, ContentVersionID: last[0].ContentVersionID,
		ArtifactID: stamped.ArtifactID, PageNumber: 2, PageState: "verified", Endpoint: "page",
	}}, items)
	scoped, _, err := s.PackageLabelCandidates(ctx, label, received.PackageID, allocation.NamespaceID, "assigned", "", 1)
	require.NoError(t, err)
	require.Equal(t, items, scoped)
	for _, filter := range []struct{ pkg, set, provenance string }{
		{allocation.NamespaceID, "", ""}, {"", "sender", ""}, {"", "", "received"},
	} {
		rows, _, err := s.PackageLabelCandidates(ctx, label, filter.pkg, filter.set, filter.provenance, "", 1)
		require.NoError(t, err)
		require.Empty(t, rows)
	}
}

// importPDFPackage imports one two-page PDF carrying the given sender labels and
// returns the package with its sealed snapshot, ready to stamp.
func importPDFPackage(t *testing.T, s *store.Store, senderLabels ...string) (productionstore.Package, productionstore.CollectionSnapshot, []productionstore.BatesPageInput) {
	t.Helper()
	ctx := t.Context()
	request, run, _ := storetest.PrepareReceivedPackage(t, s, "stampable")
	node, err := s.IngestFileExact(ctx, run, s.RootID(), "imported.pdf", storetest.FakeHash("c1"), 123,
		"application/pdf", "imported.pdf", "")
	require.NoError(t, err)
	source := document.PageSource{VersionID: node.CurrentVersionID, SHA256: node.BlobHash, Size: 123}
	frames := make([]document.PageFrameV1, 2)
	for page := range frames {
		frames[page], err = document.NewPDFPageFrame(source, page+1, [4]float64{0, 0, 72, 72}, [4]float64{0, 0, 72, 72}, 0)
		require.NoError(t, err)
	}
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		return processingstore.PutPageDocument(ctx, tx, document.PageDocumentV1{Contract: document.PageFrameContractV1,
			Source: source, PageCount: len(frames), Frames: frames})
	}))
	_, err = s.AdmitPackageImport(ctx, run, request, storetest.PackageImportJobRequest(t, s, request))
	require.NoError(t, err)
	job, err := s.ClaimPackageImportJob(ctx, "record-worker", time.Minute)
	require.NoError(t, err)
	key, err := productionstore.PackageRecordKey("VOL001.dat", 1, "DOC-A")
	require.NoError(t, err)
	occurrence := productionstore.PackageOccurrenceID(request.PackageID, key)
	raw := []byte("{}")
	hash := sha256.Sum256(raw)
	labels := make([]productionstore.PackageLabelRow, len(senderLabels))
	for index, label := range senderLabels {
		labels[index] = productionstore.PackageLabelRow{PackageID: request.PackageID, Provenance: productionstore.PackageDirectionReceived,
			LabelSet: "sender", Label: label, OccurrenceID: occurrence, ContentVersionID: node.CurrentVersionID,
			PageState: "unknown", Endpoint: []string{"begin", "end"}[index]}
	}
	receiptID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	_, err = s.CommitPackageRecordWithLease(ctx, job.ID, job.Epoch, job.Token, productionstore.PackageRecordRow{
		PackageID: request.PackageID, RowID: key, LoadFile: "VOL001.dat", RowOrdinal: 1,
		OccurrenceID: occurrence, RawJSON: raw, RawSHA256: hex.EncodeToString(hash[:]),
	}, labels, productionstore.PackageImportReceipt{ReceiptID: receiptID, PackageID: request.PackageID, RecordKey: key,
		OccurrenceID: occurrence, ContentVersionID: node.CurrentVersionID, State: "committed",
		ReceiptJSON: []byte(`{}`)})
	require.NoError(t, err)
	snapshotID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	_, err = s.FinishPackageImportJob(ctx, job.ID, job.Epoch, job.Token, "complete", "", snapshotID,
		storetest.StreamSnapshotMembers(t, querystore.CollectionSnapshotMember{Ordinal: 1, OccurrenceID: occurrence, NodeID: node.ID,
			ContentVersionID: node.CurrentVersionID, BlobSHA256: node.BlobHash, Size: 123, FamilyID: occurrence,
			FamilyOrder: 1, DocumentKind: "other", FrozenFieldsJSON: "{}", SourcePageCount: len(frames),
			SelectedPDFSHA256: node.BlobHash}))
	require.NoError(t, err)
	pkg, err := s.Package(ctx, request.PackageID)
	require.NoError(t, err)
	inputs := make([]productionstore.BatesPageInput, len(frames))
	for index := range inputs {
		inputs[index] = productionstore.BatesPageInput{OccurrenceID: occurrence, UnstampedSHA256: node.BlobHash,
			SourcePage: index + 1, VerifiedPageCount: len(frames)}
	}
	return pkg, productionstore.CollectionSnapshot{SnapshotID: snapshotID}, inputs
}

func checkPackageMembersReadSealedOccurrenceThroughPackageID(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	request := storetest.ValidPackageRequest(t, s)
	run := storetest.MustIngestRun(t, s, "package:loadfile", "synthetic")
	publishPackageTestIngest(t, s, run, "member-source.txt")
	request.Direction, request.State, request.IngestID = "received", "importing", run.ID()
	_, err := s.CreatePackage(t.Context(), request)
	require.NoError(t, err)
	members, err := s.PackageMembers(t.Context(), request.PackageID, 0, 100)
	require.NoError(t, err)
	require.Len(t, members, 1)
	require.Equal(t, 1, members[0].Ordinal)
	require.NotEmpty(t, members[0].ContentVersionID)
	empty, err := s.PackageMembers(t.Context(), request.PackageID, 1, 100)
	require.NoError(t, err)
	require.Empty(t, empty)
	_, err = s.PackageMembers(t.Context(), request.PackageID, 0, 251)
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
}

func checkPackageCommittedReceiptsPageByRowID(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	ctx := t.Context()
	s := newStore(t)
	request, run, firstNode := storetest.PrepareReceivedPackage(t, s, "receipts")
	secondVersionID := publishPackageTestIngest(t, s, run, "receipt-second.txt").CurrentVersionID
	versionID := firstNode.CurrentVersionID
	require.NotEqual(t, versionID, secondVersionID)
	_, err := s.AdmitPackageImport(ctx, run, request, storetest.PackageImportJobRequest(t, s, request))
	require.NoError(t, err)
	job, err := s.ClaimPackageImportJob(ctx, "receipt-worker", time.Minute)
	require.NoError(t, err)
	gapID, err := productionstore.PackageRecordKey("VOL001.dat", 1, "DOC-A")
	require.NoError(t, err)
	occurrence := productionstore.PackageOccurrenceID(job.PackageID, gapID)
	raw := []byte(`{}`)
	hash := sha256.Sum256(raw)
	gap := productionstore.PackageRecordRow{PackageID: job.PackageID, RowID: gapID, LoadFile: "VOL001.dat",
		RowOrdinal: 1, OccurrenceID: occurrence, RawJSON: raw, RawSHA256: hex.EncodeToString(hash[:])}
	receiptID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	receipt := productionstore.PackageImportReceipt{ReceiptID: receiptID, PackageID: job.PackageID, RecordKey: gapID,
		OccurrenceID: occurrence, State: "skipped", ReceiptJSON: raw}
	_, err = s.RecordPackageGapWithLease(ctx, job.ID, job.Epoch, job.Token, gap, receipt)
	require.NoError(t, err)
	firstDoc, secondDoc := timelineDocIDsWithDescendingKeys(t)
	first := commitTimelineInput(t, s, job, versionID, 1, firstDoc, `{}`)
	second := commitTimelineInput(t, s, job, secondVersionID, 2, secondDoc, `{}`)

	page, err := s.PackageCommittedReceipts(ctx, job.PackageID, "", 1)
	require.NoError(t, err)
	require.Equal(t, []productionstore.PackageCommittedReceipt{{
		PackageID: job.PackageID, RowID: second, LoadFile: "VOL001.dat", RowOrdinal: 2, ContentVersionID: secondVersionID,
	}}, page)
	next, err := s.PackageCommittedReceipts(ctx, job.PackageID, page[0].RowID, 1)
	require.NoError(t, err)
	require.Equal(t, []productionstore.PackageCommittedReceipt{{
		PackageID: job.PackageID, RowID: first, LoadFile: "VOL001.dat", RowOrdinal: 1, ContentVersionID: versionID,
	}}, next)
	last, err := s.PackageCommittedReceipts(ctx, job.PackageID, next[0].RowID, 1)
	require.NoError(t, err)
	require.Empty(t, last)

	unknown, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	_, err = s.PackageCommittedReceipts(ctx, unknown, "", 100)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, err = s.PackageCommittedReceipts(ctx, "bad-id", "", 100)
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
	_, err = s.PackageCommittedReceipts(ctx, job.PackageID, "bad-cursor", 100)
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
	all, err := s.PackageCommittedReceipts(ctx, job.PackageID, hex.EncodeToString(make([]byte, 32)), 100)
	require.NoError(t, err)
	require.Equal(t, append(page, next...), all)
	_, err = s.PackageCommittedReceipts(ctx, job.PackageID, gap.RowID, 100)
	require.NoError(t, err, "a retained gap row is a valid cursor")
	for _, limit := range []int{0, 251} {
		_, err = s.PackageCommittedReceipts(ctx, job.PackageID, "", limit)
		require.ErrorIs(t, err, querystore.ErrPackageConflict)
	}
}

func checkPackageTimelineInputsPreserveRawDateAndDeclaredZone(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	request := storetest.ValidPackageRequest(t, s)
	profile := loadfile.Profile{ID: "dat-concordance-v1", DeclaredTimezone: "Europe/Berlin"}
	profileJSON, err := canonical.Marshal(profile)
	require.NoError(t, err)
	profileHash := sha256.Sum256(profileJSON)
	request.ProfileJSON = string(profileJSON)
	request.ProfileSHA256 = hex.EncodeToString(profileHash[:])
	run := storetest.MustIngestRun(t, s, "package:loadfile", "synthetic")
	imported := publishPackageTestIngest(t, s, run, "timeline-source.txt")
	request.Direction, request.State, request.IngestID = "received", "importing", run.ID()
	request.SnapshotID = ""
	request.ManifestSHA256 = request.ManifestBlobSHA256
	_, err = s.AdmitPackageImport(t.Context(), run, request, storetest.PackageImportJobRequest(t, s, request))
	require.NoError(t, err)
	job, err := s.ClaimPackageImportJob(t.Context(), "timeline-worker", time.Minute)
	require.NoError(t, err)
	firstDoc, secondDoc := timelineDocIDsWithDescendingKeys(t)
	firstKey := commitTimelineInput(t, s, job, imported.CurrentVersionID, 1, firstDoc, `{"DATESENT":"03/04/2026"}`)
	commitTimelineInput(t, s, job, imported.CurrentVersionID, 2, secondDoc, `{"DATESENT":"04/04/2026"}`)
	inputs, err := s.PackageTimelineInputs(t.Context(), request.PackageID, "", 1)
	require.NoError(t, err)
	require.Len(t, inputs, 1)
	require.JSONEq(t, `{"DATESENT":"03/04/2026"}`, string(inputs[0].RawJSON))
	require.Equal(t, "Europe/Berlin", inputs[0].DeclaredTimezone)
	require.Equal(t, request.PackageID, inputs[0].PackageID)
	next, err := s.PackageTimelineInputs(t.Context(), request.PackageID, firstKey, 1)
	require.NoError(t, err)
	require.Len(t, next, 1)
	require.JSONEq(t, `{"DATESENT":"04/04/2026"}`, string(next[0].RawJSON))
	_, err = s.PackageTimelineInputs(t.Context(), request.PackageID, "", 251)
	require.ErrorIs(t, err, querystore.ErrPackageConflict)
}

func timelineDocIDsWithDescendingKeys(t *testing.T) (string, string) {
	t.Helper()
	first := "DOC-0"
	firstKey, err := productionstore.PackageRecordKey("VOL001.dat", 1, first)
	require.NoError(t, err)
	for index := 1; index < 1000; index++ {
		second := "DOC-" + strconv.Itoa(index)
		secondKey, keyErr := productionstore.PackageRecordKey("VOL001.dat", 2, second)
		require.NoError(t, keyErr)
		if secondKey < firstKey {
			return first, second
		}
	}
	t.Fatal("could not construct descending row IDs")
	return "", ""
}

func commitTimelineInput(t *testing.T, s *store.Store, job productionstore.PackageImportJob, versionID string, ordinal int, docID, value string) string {
	t.Helper()
	key, err := productionstore.PackageRecordKey("VOL001.dat", ordinal, docID)
	require.NoError(t, err)
	raw := []byte(value)
	rawHash := sha256.Sum256(raw)
	receiptID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	occurrence := productionstore.PackageOccurrenceID(job.PackageID, key)
	_, err = s.CommitPackageRecordWithLease(t.Context(), job.ID, job.Epoch, job.Token, productionstore.PackageRecordRow{PackageID: job.PackageID,
		RowID: key, LoadFile: "VOL001.dat", RowOrdinal: ordinal, OccurrenceID: occurrence,
		RawJSON: raw, RawSHA256: hex.EncodeToString(rawHash[:])}, nil, productionstore.PackageImportReceipt{
		ReceiptID: receiptID, PackageID: job.PackageID, RecordKey: key, OccurrenceID: occurrence,
		ContentVersionID: versionID, State: "committed", ReceiptJSON: []byte(`{}`),
	})
	require.NoError(t, err)
	return key
}

func checkPackageLabelCandidatesPageAmbiguousSenderLabels(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	first, firstNode := storetest.SeedReceivedPackage(t, s, "candidate-a")
	storetest.CommitReceivedLabel(t, s, first, firstNode.CurrentVersionID, "EXT000001")
	_, _, err := s.MovePath(t.Context(), "/package.txt", "/package-one.txt")
	require.NoError(t, err)
	second, secondNode := storetest.SeedReceivedPackage(t, s, "candidate-b")
	storetest.CommitReceivedLabel(t, s, second, secondNode.CurrentVersionID, "EXT000001")
	page, next, err := s.PackageLabelCandidates(t.Context(), "EXT000001", "", "", "", "", 1)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.NotEmpty(t, next)
	last, final, err := s.PackageLabelCandidates(t.Context(), "EXT000001", "", "", "", next, 10)
	require.NoError(t, err)
	require.Len(t, last, 1)
	require.Empty(t, final)
	require.NotEqual(t, page[0].PackageID, last[0].PackageID)
	for _, changed := range []struct {
		name, label, packageID, labelSet, provenance string
	}{
		{name: "label", label: "EXT000002"},
		{name: "package", label: "EXT000001", packageID: page[0].PackageID},
		{name: "label set", label: "EXT000001", labelSet: "sender"},
		{name: "provenance", label: "EXT000001", provenance: "received"},
	} {
		t.Run(changed.name, func(t *testing.T) {
			_, _, err := s.PackageLabelCandidates(t.Context(), changed.label, changed.packageID,
				changed.labelSet, changed.provenance, next, 10)
			require.ErrorIs(t, err, querystore.ErrPackageConflict)
		})
	}
	scoped, next, err := s.PackageLabelCandidates(t.Context(), "EXT000001", first.PackageID, "", "received", "", 100)
	require.NoError(t, err)
	require.Len(t, scoped, 1)
	require.Empty(t, next)
	record, err := s.PackageRecordByOccurrence(t.Context(), first.PackageID, scoped[0].OccurrenceID)
	require.NoError(t, err)
	require.Equal(t, scoped[0].OccurrenceID, record.OccurrenceID)
	rowIDs, err := s.PackageRecordRowIDs(t.Context(), first.PackageID, []string{record.OccurrenceID, "00000000000000000000000000000000"})
	require.NoError(t, err)
	require.Equal(t, map[string]string{record.OccurrenceID: record.RowID}, rowIDs)

	labels, err := s.PackageLabels(t.Context(), first.PackageID, scoped[0].OccurrenceID)
	require.NoError(t, err)
	require.Equal(t, scoped, labels)
}

func publishPackageTestIngest(t *testing.T, s *store.Store, run photostore.IngestRun, name string) corestore.Node {
	t.Helper()
	body := []byte("synthetic received bytes for " + name)
	digest := sha256.Sum256(body)
	node, err := s.IngestFileExact(t.Context(), run, s.RootID(), name, hex.EncodeToString(digest[:]),
		int64(len(body)), "text/plain", name, "")
	require.NoError(t, err)
	return node
}

func checkPackageLabelCandidatesPreserveByteKeys(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	job, record, template, receipt := storetest.ReceivedRecordPublication(t, s)
	var labels []productionstore.PackageLabelRow
	for _, set := range []string{"set\x00one", `set\one`, `set\two`} {
		for index, artifact := range []string{"artifact\x00one", `artifact\one`, `artifact\two`} {
			label := template[0]
			label.LabelSet, label.ArtifactID = set, artifact
			label.Endpoint, label.PageNumber = "page", index+1
			labels = append(labels, label)
		}
	}
	_, err := s.CommitPackageRecordWithLease(t.Context(), job.ID, job.Epoch, job.Token, record, labels, receipt)
	require.NoError(t, err)
	for _, set := range []string{"set\x00one", `set\one`, `set\two`} {
		t.Run(set, func(t *testing.T) {
			var artifacts []string
			after := ""
			for range 3 {
				page, next, err := s.PackageLabelCandidates(t.Context(), "EXT000001", job.PackageID, set, "received", after, 1)
				require.NoError(t, err)
				require.Len(t, page, 1)
				require.Equal(t, set, page[0].LabelSet)
				artifacts = append(artifacts, page[0].ArtifactID)
				after = next
			}
			require.Empty(t, after)
			require.Equal(t, []string{"artifact\x00one", `artifact\one`, `artifact\two`}, artifacts)
		})
	}
	var sets []string
	after := ""
	for range 9 {
		page, next, err := s.PackageLabelCandidates(t.Context(), "EXT000001", "", "", "", after, 1)
		require.NoError(t, err)
		require.Len(t, page, 1)
		sets = append(sets, page[0].LabelSet)
		after = next
	}
	require.Empty(t, after)
	require.Equal(t, []string{"set\x00one", "set\x00one", "set\x00one", `set\one`, `set\one`, `set\one`, `set\two`, `set\two`, `set\two`}, sets)
}
