package storetest

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
)

func PublishVectorIndexMembersForTest(tb testing.TB, s *store.Store, first processingstore.EmbeddingSetRecord, members int) {
	tb.Helper()
	for i := 1; i < members; i++ {
		node := MustFile(tb, s, s.RootID(), fmt.Sprintf("member-%06d.pdf", i), fmt.Sprintf("%064x", i), 20, "application/pdf")
		record := EmbeddingSetFixture(tb.Context(), s, node.CurrentVersionID, first.ProcessingProfileFingerprint, first.InputKind, first.BindingID, "")
		require.NoError(tb, s.StageEmbeddingSet(tb.Context(), record))
		require.NoError(tb, s.PublishEmbeddingHead(tb.Context(), processingstore.EmbeddingHeadRecord{
			FencingToken: 1, Key: processingstore.EmbeddingHeadKey{ContentVersionID: node.CurrentVersionID, BindingID: record.BindingID, InputKind: record.InputKind},
			SetID: record.ID, VectorSpaceID: record.VectorSpace.ID, ProcessingProfileFingerprint: record.ProcessingProfileFingerprint, PublishedAt: EmbeddingCatalogTime,
		}))
	}
}
