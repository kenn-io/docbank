package storetest

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
)

func BatesFixture(t *testing.T, s *store.Store) (productionstore.CollectionSnapshot, []productionstore.BatesPageInput) {
	t.Helper()
	var members []querystore.CollectionSnapshotMember
	var inputs []productionstore.BatesPageInput
	for i, count := range []int{2, 1} {
		name := []string{"A.pdf", "B.pdf"}[i]
		node := MustFile(t, s, s.RootID(), name, FakeHash([]string{"a1", "b1"}[i]), 123, "application/pdf")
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

func BatesRequest(t *testing.T, ns productionstore.BatesNamespace, snapshot productionstore.CollectionSnapshot, inputs []productionstore.BatesPageInput) productionstore.BatesPlanRequest {
	t.Helper()
	id, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	return productionstore.BatesPlanRequest{OperationID: id, NamespaceID: ns.NamespaceID, SnapshotID: snapshot.SnapshotID,
		RecipeSHA256: strings.Repeat("d", 64), StartAt: 1, Pages: inputs}
}
