package storetest

import (
	"testing"
	"time"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/processingstore"
)

// CursorIndexFixture accumulates published image vectors and builds index
// generations over them for the cursor tests.
type CursorIndexFixture struct {
	f         ImageEmbeddingCatalogFixture
	Vectors   []document.VectorSetV1
	Checksums []string
	Space     string
}

func NewCursorIndexFixture(f ImageEmbeddingCatalogFixture) *CursorIndexFixture {
	return &CursorIndexFixture{f: f}
}

func (x *CursorIndexFixture) Publish(t *testing.T, assetID string, values []float64) {
	t.Helper()
	asset := MustAsset(t, x.f.S, assetID)
	node := MustNode(t, x.f.S, asset.Files[0].NodeID)
	record, vector := x.f.ForNode(t, node).Publish(t, values)
	x.Add(record, vector)
}

// Add accumulates a vector set the caller published itself.
func (x *CursorIndexFixture) Add(record processingstore.EmbeddingSetRecord, vector document.VectorSetV1) {
	x.Vectors, x.Checksums, x.Space = append(x.Vectors, vector), append(x.Checksums, record.VectorSet.ID), record.VectorSpace.ID
}

// Generation publishes the space's current membership, using the
// accumulated vectors for the sets they name.
func (x *CursorIndexFixture) Generation(t *testing.T, label string) processingstore.VectorIndexGenerationRecord {
	t.Helper()
	return x.PublishGeneration(t, label, false)
}

// ReplaceGeneration builds and publishes a new generation ID rather than
// updating the current head in place.
func (x *CursorIndexFixture) ReplaceGeneration(t *testing.T, label string) processingstore.VectorIndexGenerationRecord {
	t.Helper()
	return x.PublishGeneration(t, label, true)
}

func (x *CursorIndexFixture) PublishGeneration(t *testing.T, label string, rebuild bool) processingstore.VectorIndexGenerationRecord {
	t.Helper()
	vectors := make(map[string][][]float32, len(x.Vectors))
	for i, set := range x.Vectors {
		vectors[x.Checksums[i]] = set.Vectors
	}
	return PublishVectorIndexForTest(t, x.f.S, x.Space, time.Now().UTC(), VectorIndexPublish{Vectors: vectors, Rebuild: rebuild, Owner: label})
}
