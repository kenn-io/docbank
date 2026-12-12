package retrieval

import (
	"context"

	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/vectorindex"
)

// SemanticIndex reads the vector-index generation that a semantic or similar
// search leased. *store.VectorIndexView implements it.
type SemanticIndex interface {
	VectorSpaceID() string
	GenerationID() string
	Metric() string
	RowCount() int
	// SearchLimit is the largest limit Search accepts, or zero for none.
	SearchLimit() int
	Search(ctx context.Context, query []float32, limit int) ([]vectorindex.Neighbor, error)
	SearchRows(ctx context.Context, query []float32, rows []vectorindex.RowIdentity) ([]vectorindex.Neighbor, error)
	SearchSimilarRows(ctx context.Context, sources, candidates []vectorindex.RowIdentity) ([]vectorindex.Neighbor, error)
}

var _ SemanticIndex = (*store.VectorIndexView)(nil)

// LeasedIndexBackend is implemented by a backend whose authorities do not
// carry a store view, such as one serving an in-memory corpus. It returns the
// generation the authority leased, or nil when there is none.
type LeasedIndexBackend interface {
	LeasedSemanticIndex(authority store.SemanticSearchAuthority) SemanticIndex
}

// leasedSemanticIndex returns the generation an authority leased.
func leasedSemanticIndex(backend any, authority store.SemanticSearchAuthority) SemanticIndex {
	if source, ok := backend.(LeasedIndexBackend); ok {
		return source.LeasedSemanticIndex(authority)
	}
	if authority.Opened == nil {
		return nil
	}
	return authority.Opened
}
