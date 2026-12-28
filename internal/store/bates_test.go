package store

import (
	"bytes"
	"database/sql"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/pdfstamp"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/querystore"
)

func batesFixture(t *testing.T, s *Store) (productionstore.CollectionSnapshot, []productionstore.BatesPageInput) {
	t.Helper()
	var members []querystore.CollectionSnapshotMember
	var inputs []productionstore.BatesPageInput
	for i, count := range []int{2, 1} {
		name := []string{"A.pdf", "B.pdf"}[i]
		node := mustFile(t, s, s.RootID(), name, fakeHash([]string{"a1", "b1"}[i]), 123, "application/pdf")
		source := document.PageSource{VersionID: node.CurrentVersionID, SHA256: node.BlobHash, Size: 123}
		frames := make([]document.PageFrameV1, count)
		for p := range frames {
			var err error
			frames[p], err = document.NewPDFPageFrame(source, p+1, [4]float64{0, 0, 72, 72}, [4]float64{0, 0, 72, 72}, 0)
			require.NoError(t, err)
		}
		require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
			return processingstore.PutPageDocument(t.Context(), tx, document.PageDocumentV1{Contract: document.PageFrameContractV1, Source: source, PageCount: count, Frames: frames})
		}))
		occurrence := strings.Repeat([]string{"a", "b"}[i], 32)
		member := querystore.CollectionSnapshotMember{Ordinal: i + 1, OccurrenceID: occurrence, NodeID: node.ID,
			ContentVersionID: node.CurrentVersionID, BlobSHA256: node.BlobHash, Size: 123,
			FamilyID: strings.Repeat("a", 32), FamilyOrder: i + 1, DisplayName: name,
			FrozenFieldsJSON: "{}", DocumentKind: "other", SourcePageCount: count,
			SelectedPDFSHA256: node.BlobHash}
		if i == 1 {
			member.ParentOccurrenceID = members[0].OccurrenceID
		}
		members = append(members, member)
		for p := 1; p <= count; p++ {
			inputs = append(inputs, productionstore.BatesPageInput{OccurrenceID: occurrence, UnstampedSHA256: node.BlobHash, SourcePage: p, VerifiedPageCount: count})
		}
	}
	id, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	snapshot, err := s.SealCollectionSnapshot(t.Context(), productionstore.SnapshotSealRequest{SnapshotID: id, Members: members})
	require.NoError(t, err)
	return snapshot, inputs
}

func batesRequest(t *testing.T, ns productionstore.BatesNamespace, snapshot productionstore.CollectionSnapshot, inputs []productionstore.BatesPageInput) productionstore.BatesPlanRequest {
	t.Helper()
	id, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	return productionstore.BatesPlanRequest{OperationID: id, NamespaceID: ns.NamespaceID, SnapshotID: snapshot.SnapshotID,
		RecipeSHA256: strings.Repeat("d", 64), StartAt: 1, Pages: inputs}
}

func TestBatesRangeContinuesAndRejectsExplicitOverlap(t *testing.T) {
	t.Parallel()
	start, end, err := productionstore.BatesRange(44, 0, 3, 6)
	require.NoError(t, err)
	require.Equal(t, int64(44), start)
	require.Equal(t, int64(46), end)
	_, _, err = productionstore.BatesRange(44, 41, 3, 6)
	require.ErrorIs(t, err, productionstore.ErrBatesReservationConflict)
	_, _, err = productionstore.BatesRange(1, 9_999_999_999, 2, 10)
	require.ErrorIs(t, err, productionstore.ErrBatesOverflow)
}

func checkBatesPreviewIsTentativeAndRepeatable(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	snapshot, inputs := batesFixture(t, s)
	ns, err := s.EnsureBatesNamespace(t.Context(), "OUR", "", 6)
	require.NoError(t, err)
	request := batesRequest(t, ns, snapshot, inputs)
	request.StartAt = 41
	first, err := s.PreviewBatesRange(t.Context(), request)
	require.NoError(t, err)
	second, err := s.PreviewBatesRange(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, first, second)
	require.Equal(t, int64(41), first.StartSequence)
	require.Equal(t, []string{"OUR000041", "OUR000042", "OUR000043"}, []string{first.Labels[0].Label, first.Labels[1].Label, first.Labels[2].Label})
	var cursor, allocations int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT next_sequence FROM bates_namespace_cursors WHERE namespace_id=$1`, ns.NamespaceID).Scan(&cursor))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM bates_allocations`).Scan(&allocations))
	require.Equal(t, int64(1), cursor)
	require.Zero(t, allocations)
}

func checkABFixtureAllocatesFortyOneToFortyThree(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	snapshot, inputs := batesFixture(t, s)
	ns, err := s.EnsureBatesNamespace(t.Context(), "OUR", "", 6)
	require.NoError(t, err)
	request := batesRequest(t, ns, snapshot, inputs)
	request.StartAt = 41
	allocation, err := s.ReserveBatesRange(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, "reserved", allocation.State)
	require.Equal(t, []string{"OUR000041", "OUR000042", "OUR000043"}, []string{allocation.Labels[0].Label, allocation.Labels[1].Label, allocation.Labels[2].Label})
	require.Equal(t, inputs[0].OccurrenceID, allocation.Labels[1].OccurrenceID)
	retry, err := s.ReserveBatesRange(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, allocation, retry)
	changed := request
	changed.Pages = append([]productionstore.BatesPageInput{}, request.Pages...)
	changed.Pages[0].UnstampedSHA256 = strings.Repeat("e", 64)
	_, err = s.ReserveBatesRange(t.Context(), changed)
	require.ErrorIs(t, err, productionstore.ErrBatesReservationConflict)
	stale := batesRequest(t, ns, snapshot, inputs)
	stale.StartAt = 43
	_, err = s.ReserveBatesRange(t.Context(), stale)
	require.ErrorIs(t, err, productionstore.ErrBatesReservationConflict, "a start behind the cursor must not reserve")
	next := batesRequest(t, ns, snapshot, inputs)
	next.StartAt = 44
	reserved, err := s.ReserveBatesRange(t.Context(), next)
	require.NoError(t, err)
	require.Equal(t, int64(44), reserved.StartSequence)
}

func TestBatesReserveRequiresTheRecipeStart(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	snapshot, inputs := batesFixture(t, s)
	ns, err := s.EnsureBatesNamespace(t.Context(), "OUR", "", 6)
	require.NoError(t, err)
	request := batesRequest(t, ns, snapshot, inputs)
	request.StartAt = 0
	_, err = s.ReserveBatesRange(t.Context(), request)
	require.ErrorIs(t, err, productionstore.ErrInvalidBatesRequest)
	var allocations int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM bates_allocations`).Scan(&allocations))
	require.Zero(t, allocations, "a cursor-following reservation could never match its recipe")
}

func TestBatesExportPageLimit(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	snapshot, inputs := batesFixture(t, s)
	ns, err := s.EnsureBatesNamespace(t.Context(), "OUR", "", 6)
	require.NoError(t, err)
	request := batesRequest(t, ns, snapshot, inputs)
	request.Pages = make([]productionstore.BatesPageInput, productionstore.MaxBatesExportPages+1)
	_, err = s.PreviewBatesRange(t.Context(), request)
	require.ErrorIs(t, err, productionstore.ErrBatesPageLimit)
	_, err = s.ReserveBatesRange(t.Context(), request)
	require.ErrorIs(t, err, productionstore.ErrBatesPageLimit)
}

func checkNamespaceUniquenessOverflowAndUnverifiedPages(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	snapshot, inputs := batesFixture(t, s)
	for _, prefix := range []string{"BAD%", `BAD\`, "BÄD"} {
		_, err := s.EnsureBatesNamespace(t.Context(), prefix, "", 6)
		require.ErrorIs(t, err, productionstore.ErrInvalidBatesRequest)
	}
	for _, padding := range []int{0, 11} {
		_, err := s.EnsureBatesNamespace(t.Context(), "OUR", "", padding)
		require.ErrorIs(t, err, productionstore.ErrInvalidBatesRequest)
	}
	ns, err := s.EnsureBatesNamespace(t.Context(), "OUR", "", 6)
	require.NoError(t, err)
	second, err := s.EnsureBatesNamespace(t.Context(), "OUR", "", 8)
	require.ErrorIs(t, err, productionstore.ErrBatesReservationConflict)
	require.Empty(t, second.NamespaceID)
	request := batesRequest(t, ns, snapshot, inputs)
	request.StartAt = 999999
	_, err = s.ReserveBatesRange(t.Context(), request)
	require.ErrorIs(t, err, productionstore.ErrBatesOverflow)
	request.StartAt = 1
	request.Pages[0].VerifiedPageCount = 0
	_, err = s.ReserveBatesRange(t.Context(), request)
	require.ErrorIs(t, err, productionstore.ErrBatesPageCountMismatch)
}

func checkBatesGlobalLabelCollisionRollsBackCursor(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	snapshot, inputs := batesFixture(t, s)
	first, err := s.EnsureBatesNamespace(t.Context(), "A", "", 2)
	require.NoError(t, err)
	second, err := s.EnsureBatesNamespace(t.Context(), "A0", "", 1)
	require.NoError(t, err)
	firstRequest := batesRequest(t, first, snapshot, inputs)
	_, err = s.ReserveBatesRange(t.Context(), firstRequest)
	require.NoError(t, err)
	secondRequest := batesRequest(t, second, snapshot, inputs)
	_, err = s.PreviewBatesRange(t.Context(), secondRequest)
	require.ErrorIs(t, err, productionstore.ErrBatesLabelCollision, "preview must show the collision before reserving")
	_, err = s.ReserveBatesRange(t.Context(), secondRequest)
	require.ErrorIs(t, err, productionstore.ErrBatesLabelCollision)
	var cursor int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT next_sequence FROM bates_namespace_cursors WHERE namespace_id=$1`, second.NamespaceID).Scan(&cursor))
	require.Equal(t, int64(1), cursor)
	secondRequest.StartAt = 4
	allocation, err := s.ReserveBatesRange(t.Context(), secondRequest)
	require.NoError(t, err)
	require.Equal(t, int64(4), allocation.StartSequence)
}

func TestBatesLedgerRejectsMutationAndCursorRewind(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	snapshot, inputs := batesFixture(t, s)
	ns, err := s.EnsureBatesNamespace(t.Context(), "OUR", "", 6)
	require.NoError(t, err)
	allocation, err := s.ReserveBatesRange(t.Context(), batesRequest(t, ns, snapshot, inputs))
	require.NoError(t, err)
	_, err = s.DB.ExecContext(t.Context(), `UPDATE bates_namespace_cursors SET next_sequence=1 WHERE namespace_id=?`, ns.NamespaceID)
	require.Error(t, err)
	_, err = s.DB.ExecContext(t.Context(), `UPDATE bates_page_labels SET label='CHANGED' WHERE allocation_id=? AND ordinal=1`, allocation.AllocationID)
	require.Error(t, err)
	_, err = s.DB.ExecContext(t.Context(), `UPDATE bates_allocations SET start_sequence=2 WHERE allocation_id=?`, allocation.AllocationID)
	require.Error(t, err)
	mustExec(t, s.DB, `UPDATE bates_allocations SET state='committed',committed_at='2026-09-21T12:00:00Z' WHERE allocation_id=?`, allocation.AllocationID)
	_, err = s.DB.ExecContext(t.Context(), `UPDATE bates_allocations SET committed_at='2026-09-22T12:00:00Z' WHERE allocation_id=?`, allocation.AllocationID)
	require.Error(t, err, "a commit is final")
}

func TestConcurrentBatesReservationsNeverOverlap(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "bates.db")
	a, err := Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, a.Close()) })
	b, err := Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	snapshot, inputs := batesFixture(t, a)
	ns, err := a.EnsureBatesNamespace(t.Context(), "OUR", "", 6)
	require.NoError(t, err)
	const count = 8
	var results [count]productionstore.BatesAllocation
	var errs [count]error
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range count {
		request := batesRequest(t, ns, snapshot, inputs)
		request.StartAt = int64(i*3 + 1)
		wg.Go(func() {
			<-start
			if i%2 == 0 {
				results[i], errs[i] = a.ReserveBatesRange(t.Context(), request)
			} else {
				results[i], errs[i] = b.ReserveBatesRange(t.Context(), request)
			}
		})
	}
	close(start)
	wg.Wait()
	seen := map[int64]bool{}
	for i, result := range results {
		if errs[i] != nil {
			require.ErrorIs(t, errs[i], productionstore.ErrBatesReservationConflict, "only a start behind the cursor may lose")
			continue
		}
		require.Equal(t, int64(i*3+1), result.StartSequence)
		require.Equal(t, int64(3), result.EndSequence-result.StartSequence+1)
		for n := result.StartSequence; n <= result.EndSequence; n++ {
			require.False(t, seen[n])
			seen[n] = true
		}
	}
	require.NotEmpty(t, seen)
}

func TestBatesLedgerSurvivesMetadataRestore(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	snapshot, inputs := batesFixture(t, s)
	ns, err := s.EnsureBatesNamespace(t.Context(), "OUR", "", 6)
	require.NoError(t, err)
	_, err = s.ReserveBatesRange(t.Context(), batesRequest(t, ns, snapshot, inputs))
	require.NoError(t, err)
	encoded := exportMetadata(t, s)
	bad := bytes.Replace(encoded, []byte(`"next_sequence":4`), []byte(`"next_sequence":3`), 1)
	require.NotEqual(t, encoded, bad)
	invalid := newTestStore(t)
	err = invalid.ImportMetadata(t.Context(), bytes.NewReader(bad))
	require.ErrorIs(t, err, productionstore.ErrInvalidBatesLedger)
	require.ErrorContains(t, err, ns.NamespaceID, "a failed restore must name the bad namespace")
	badState := bytes.Replace(encoded, []byte(`"state":"reserved"`), []byte(`"state":"future"`), 1)
	require.NotEqual(t, encoded, badState)
	invalidState := newTestStore(t)
	require.ErrorIs(t, invalidState.ImportMetadata(t.Context(), bytes.NewReader(badState)), productionstore.ErrInvalidBatesLedger)
	restored := restoreMetadata(t, encoded)
	next := batesRequest(t, ns, snapshot, inputs)
	_, err = restored.ReserveBatesRange(t.Context(), next)
	require.ErrorIs(t, err, productionstore.ErrBatesReservationConflict, "restored cursor must still cover 1-3")
	next.StartAt = 4
	reserved, err := restored.ReserveBatesRange(t.Context(), next)
	require.NoError(t, err)
	require.Equal(t, int64(4), reserved.StartSequence)
}

func checkBatesArtifactReceiptsMustNameTheSealedSourcePDF(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	snapshot, inputs := batesFixture(t, s)
	namespace, err := s.EnsureBatesNamespace(t.Context(), "SRC", "", 6)
	require.NoError(t, err)
	recipe, err := canonical.Marshal(map[string]any{"contract": "bates-stamp/v1"})
	require.NoError(t, err)
	request := batesRequest(t, namespace, snapshot, inputs)
	request.RecipeSHA256 = processingstore.DigestCatalogJSON(recipe)
	allocation, err := s.ReserveBatesRange(t.Context(), request)
	require.NoError(t, err)
	pages := make([]productionstore.BatesArtifactPage, len(inputs))
	for index, input := range inputs {
		pages[index] = productionstore.BatesArtifactPage{Ordinal: index + 1, OccurrenceID: input.OccurrenceID,
			SourceBlobSHA256: input.UnstampedSHA256, SourcePage: input.SourcePage,
			OutputPage: index + 1, Label: allocation.Labels[index].Label}
	}
	pages[1].SourceBlobSHA256 = strings.Repeat("e", 64)
	_, err = s.PublishBatesArtifact(t.Context(), productionstore.BatesArtifactPublication{ArtifactID: allocation.AllocationID,
		AllocationID: allocation.AllocationID, BlobSHA256: strings.Repeat("f", 64), Size: 10,
		PageCount: len(pages), RecipeJSON: recipe, Pages: pages}, corestore.BlobPhysical{Encoding: "raw", StoredBytes: 10, Created: true})
	require.ErrorIs(t, err, productionstore.ErrBatesPageCountMismatch)
}

func TestBatesRestoreRejectsCursorPastPadding(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	snapshot, inputs := batesFixture(t, s)
	ns, err := s.EnsureBatesNamespace(t.Context(), "PAD", "", 2)
	require.NoError(t, err)
	_, err = s.ReserveBatesRange(t.Context(), batesRequest(t, ns, snapshot, inputs))
	require.NoError(t, err)
	encoded := exportMetadata(t, s)
	bad := bytes.Replace(encoded, []byte(`"next_sequence":4`), []byte(`"next_sequence":101`), 1)
	require.NotEqual(t, encoded, bad)
	err = newTestStore(t).ImportMetadata(t.Context(), bytes.NewReader(bad))
	require.ErrorIs(t, err, productionstore.ErrInvalidBatesLedger)
	require.ErrorContains(t, err, "padding")
}

func TestBatesLedgerValidationRejectsAllocationsOverThePageLimit(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	pages := productionstore.MaxBatesExportPages + 1
	node := mustFile(t, s, s.RootID(), "large.pdf", fakeHash("c1"), 123, "application/pdf")
	source := document.PageSource{VersionID: node.CurrentVersionID, SHA256: node.BlobHash, Size: 123}
	frames := make([]document.PageFrameV1, pages)
	for p := range frames {
		var err error
		frames[p], err = document.NewPDFPageFrame(source, p+1, [4]float64{0, 0, 72, 72}, [4]float64{0, 0, 72, 72}, 0)
		require.NoError(t, err)
	}
	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		return processingstore.PutPageDocument(t.Context(), tx, document.PageDocumentV1{Contract: document.PageFrameContractV1,
			Source: source, PageCount: pages, Frames: frames})
	}))
	occurrence := strings.Repeat("c", 32)
	id, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	snapshot, err := s.SealCollectionSnapshot(t.Context(), productionstore.SnapshotSealRequest{SnapshotID: id, Members: []querystore.CollectionSnapshotMember{{
		Ordinal: 1, OccurrenceID: occurrence, NodeID: node.ID, ContentVersionID: node.CurrentVersionID,
		BlobSHA256: node.BlobHash, Size: 123, FamilyID: occurrence, FamilyOrder: 1, DisplayName: node.Name,
		FrozenFieldsJSON: "{}", DocumentKind: "other", SourcePageCount: pages, SelectedPDFSHA256: node.BlobHash,
	}}})
	require.NoError(t, err)
	ns, err := s.EnsureBatesNamespace(t.Context(), "BIG", "", 6)
	require.NoError(t, err)
	// Normal writes refuse this range, so write the consistent oversized ledger directly.
	allocationID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	operationID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	mustExec(t, s.DB, `INSERT INTO bates_allocations(allocation_id,operation_id,namespace_id,snapshot_id,
		request_sha256,recipe_sha256,start_sequence,end_sequence,state,created_at) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		allocationID, operationID, ns.NamespaceID, snapshot.SnapshotID, strings.Repeat("a", 64), strings.Repeat("b", 64),
		1, pages, productionstore.BatesAllocationStateReserved, corestore.NowRFC3339())
	for page := 1; page <= pages; page++ {
		mustExec(t, s.DB, `INSERT INTO bates_page_labels(allocation_id,ordinal,namespace_id,sequence,
			occurrence_id,source_page,output_page,label) VALUES(?,?,?,?,?,?,?,?)`, allocationID, page, ns.NamespaceID,
			page, occurrence, page, page, productionstore.BatesLabel(ns, int64(page)))
	}
	mustExec(t, s.DB, `UPDATE bates_namespace_cursors SET next_sequence=? WHERE namespace_id=?`, pages+1, ns.NamespaceID)
	var encoded bytes.Buffer

	// Backup and restore share this ledger validation.
	err = s.ExportMetadata(t.Context(), &encoded)

	require.ErrorIs(t, err, productionstore.ErrInvalidBatesLedger)
	require.ErrorContains(t, err, allocationID)
}

func checkBatesExplicitPagesMatchASealedPDFWithoutPageDocument(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	node := mustFile(t, s, s.RootID(), "native.pdf", fakeHash("d1"), 123, "application/pdf")
	occurrence := strings.Repeat("d", 32)
	id, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	snapshot, err := s.SealCollectionSnapshot(t.Context(), productionstore.SnapshotSealRequest{SnapshotID: id, Members: []querystore.CollectionSnapshotMember{{
		Ordinal: 1, OccurrenceID: occurrence, NodeID: node.ID, ContentVersionID: node.CurrentVersionID,
		BlobSHA256: node.BlobHash, Size: 123, FamilyID: occurrence, FamilyOrder: 1, DisplayName: node.Name,
		FrozenFieldsJSON: "{}", DocumentKind: "other", SourcePageCount: 2, SelectedPDFSHA256: node.BlobHash,
		Representations: []querystore.CollectionSnapshotRepresentation{{OccurrenceID: occurrence, Role: "native",
			Status: productionstore.RoleAvailable, TextAuthority: "none", ContentVersionID: node.CurrentVersionID,
			BlobSHA256: node.BlobHash, MediaType: "application/pdf", Size: 123, VerifiedPageCount: 2}},
	}}})
	require.NoError(t, err)
	ns, err := s.EnsureBatesNamespace(t.Context(), "NAT", "", 6)
	require.NoError(t, err)
	request := batesRequest(t, ns, snapshot, []productionstore.BatesPageInput{
		{OccurrenceID: occurrence, UnstampedSHA256: node.BlobHash, SourcePage: 1, VerifiedPageCount: 2},
		{OccurrenceID: occurrence, UnstampedSHA256: node.BlobHash, SourcePage: 2, VerifiedPageCount: 2},
	})

	plan, err := s.PreviewBatesRange(t.Context(), request)

	require.NoError(t, err, "the sealed PDF record verifies the page count when no page document exists")
	require.Len(t, plan.Labels, 2)
}

func checkBatesRefusesToReserveASourceTooLargeToStamp(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	size := pdfstamp.MaxOutputBytes + 1
	node := mustFile(t, s, s.RootID(), "huge.pdf", fakeHash("e1"), size, "application/pdf")
	occurrence := strings.Repeat("e", 32)
	id, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	snapshot, err := s.SealCollectionSnapshot(t.Context(), productionstore.SnapshotSealRequest{SnapshotID: id, Members: []querystore.CollectionSnapshotMember{{
		Ordinal: 1, OccurrenceID: occurrence, NodeID: node.ID, ContentVersionID: node.CurrentVersionID,
		BlobSHA256: node.BlobHash, Size: size, FamilyID: occurrence, FamilyOrder: 1, DisplayName: node.Name,
		FrozenFieldsJSON: "{}", DocumentKind: "other", SourcePageCount: 1, SelectedPDFSHA256: node.BlobHash,
		Representations: []querystore.CollectionSnapshotRepresentation{{OccurrenceID: occurrence, Role: "native",
			Status: productionstore.RoleAvailable, TextAuthority: "none", ContentVersionID: node.CurrentVersionID,
			BlobSHA256: node.BlobHash, MediaType: "application/pdf", Size: size, VerifiedPageCount: 1}},
	}}})
	require.NoError(t, err)
	ns, err := s.EnsureBatesNamespace(t.Context(), "HUGE", "", 6)
	require.NoError(t, err)
	request := batesRequest(t, ns, snapshot, []productionstore.BatesPageInput{
		{OccurrenceID: occurrence, UnstampedSHA256: node.BlobHash, SourcePage: 1, VerifiedPageCount: 1},
	})

	_, err = s.PreviewBatesRange(t.Context(), request)
	require.ErrorIs(t, err, productionstore.ErrBatesSourceTooLarge)
	_, err = s.ReserveBatesRange(t.Context(), request)
	require.ErrorIs(t, err, productionstore.ErrBatesSourceTooLarge)

	var cursor int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT next_sequence FROM bates_namespace_cursors WHERE namespace_id=$1`, ns.NamespaceID).Scan(&cursor))
	require.Equal(t, int64(1), cursor, "no numbers may be reserved for a source that cannot be stamped")
}

func TestBatesLedgerValidationRejectsSourcesTooLargeToStamp(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	size := pdfstamp.MaxOutputBytes + 1
	node := mustFile(t, s, s.RootID(), "huge.pdf", fakeHash("f1"), size, "application/pdf")
	occurrence := strings.Repeat("f", 32)
	id, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	snapshot, err := s.SealCollectionSnapshot(t.Context(), productionstore.SnapshotSealRequest{SnapshotID: id, Members: []querystore.CollectionSnapshotMember{{
		Ordinal: 1, OccurrenceID: occurrence, NodeID: node.ID, ContentVersionID: node.CurrentVersionID,
		BlobSHA256: node.BlobHash, Size: size, FamilyID: occurrence, FamilyOrder: 1, DisplayName: node.Name,
		FrozenFieldsJSON: "{}", DocumentKind: "other", SourcePageCount: 1, SelectedPDFSHA256: node.BlobHash,
		Representations: []querystore.CollectionSnapshotRepresentation{{OccurrenceID: occurrence, Role: "native",
			Status: productionstore.RoleAvailable, TextAuthority: "none", ContentVersionID: node.CurrentVersionID,
			BlobSHA256: node.BlobHash, MediaType: "application/pdf", Size: size, VerifiedPageCount: 1}},
	}}})
	require.NoError(t, err)
	ns, err := s.EnsureBatesNamespace(t.Context(), "BIGSRC", "", 6)
	require.NoError(t, err)
	// Normal writes refuse this source, so write its reservation directly.
	allocationID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	operationID, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	mustExec(t, s.DB, `INSERT INTO bates_allocations(allocation_id,operation_id,namespace_id,snapshot_id,
		request_sha256,recipe_sha256,start_sequence,end_sequence,state,created_at) VALUES(?,?,?,?,?,?,1,1,?,?)`,
		allocationID, operationID, ns.NamespaceID, snapshot.SnapshotID, strings.Repeat("a", 64), strings.Repeat("b", 64),
		productionstore.BatesAllocationStateReserved, corestore.NowRFC3339())
	mustExec(t, s.DB, `INSERT INTO bates_page_labels(allocation_id,ordinal,namespace_id,sequence,
		occurrence_id,source_page,output_page,label) VALUES(?,1,?,1,?,1,1,?)`, allocationID, ns.NamespaceID, occurrence,
		productionstore.BatesLabel(ns, 1))
	mustExec(t, s.DB, `UPDATE bates_namespace_cursors SET next_sequence=2 WHERE namespace_id=?`, ns.NamespaceID)
	var encoded bytes.Buffer

	// Backup and restore share this ledger validation.
	err = s.ExportMetadata(t.Context(), &encoded)

	require.ErrorIs(t, err, productionstore.ErrBatesSourceTooLarge)
}

func TestBatesLedgerValidationRequiresAnExportForEveryCommit(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	snapshot, inputs := batesFixture(t, s)
	ns, err := s.EnsureBatesNamespace(t.Context(), "COMMIT", "", 6)
	require.NoError(t, err)
	allocation, err := s.ReserveBatesRange(t.Context(), batesRequest(t, ns, snapshot, inputs))
	require.NoError(t, err)
	// Publication commits and records the export together; write only the commit.
	mustExec(t, s.DB, `UPDATE bates_allocations SET state=?,committed_at=? WHERE allocation_id=?`,
		productionstore.BatesAllocationStateCommitted, corestore.NowRFC3339(), allocation.AllocationID)
	var encoded bytes.Buffer

	err = s.ExportMetadata(t.Context(), &encoded)

	require.ErrorIs(t, err, productionstore.ErrInvalidBatesLedger)
	require.ErrorContains(t, err, allocation.AllocationID)
}

func checkBatesRefusesAnEmptySource(t *testing.T, newStore func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	node := mustFile(t, s, s.RootID(), "empty.pdf", fakeHash("a0"), 0, "application/pdf")
	occurrence := strings.Repeat("a", 32)
	id, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	snapshot, err := s.SealCollectionSnapshot(t.Context(), productionstore.SnapshotSealRequest{SnapshotID: id, Members: []querystore.CollectionSnapshotMember{{
		Ordinal: 1, OccurrenceID: occurrence, NodeID: node.ID, ContentVersionID: node.CurrentVersionID,
		BlobSHA256: node.BlobHash, Size: 0, FamilyID: occurrence, FamilyOrder: 1, DisplayName: node.Name,
		FrozenFieldsJSON: "{}", DocumentKind: "other", SourcePageCount: 1, SelectedPDFSHA256: node.BlobHash,
		Representations: []querystore.CollectionSnapshotRepresentation{{OccurrenceID: occurrence, Role: "native",
			Status: productionstore.RoleAvailable, TextAuthority: "none", ContentVersionID: node.CurrentVersionID,
			BlobSHA256: node.BlobHash, MediaType: "application/pdf", Size: 0, VerifiedPageCount: 1}},
	}}})
	require.NoError(t, err)
	ns, err := s.EnsureBatesNamespace(t.Context(), "EMPTY", "", 6)
	require.NoError(t, err)

	_, err = s.PreviewBatesRange(t.Context(), batesRequest(t, ns, snapshot, []productionstore.BatesPageInput{
		{OccurrenceID: occurrence, UnstampedSHA256: node.BlobHash, SourcePage: 1, VerifiedPageCount: 1},
	}))

	require.ErrorIs(t, err, productionstore.ErrBatesPageCountMismatch)
	require.ErrorContains(t, err, "empty")
}
