package storetest

import (
	"cmp"
	"database/sql"
	"encoding/json/v2"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/vectorindex"
)

// VectorIndexDocuments is a cosine document space with one indexed row per
// member, in vector set order.
type VectorIndexDocuments struct {
	S     *store.Store
	First processingstore.EmbeddingSetRecord
	Space string
	Rows  []vectorindex.RowIdentity
}

// NewVectorIndexDocuments creates members original-file embedding sets in one
// space and lists their rows.
func NewVectorIndexDocuments(t *testing.T, open func(*testing.T) *store.Store, members int) VectorIndexDocuments {
	t.Helper()
	s, first, source := PublishedVectorIndexFixture(t, open(t))
	PublishVectorIndexMembersForTest(t, s, first, members)
	docs := VectorIndexDocuments{S: s, First: first, Space: source.VectorSpaceID}
	docs.Rows = docs.currentRows(t)
	require.Len(t, docs.Rows, members)
	return docs
}

// currentRows lists the rows of the space's current members.
func (d VectorIndexDocuments) currentRows(t *testing.T) []vectorindex.RowIdentity {
	t.Helper()
	source, err := d.S.CaptureVectorIndexSource(t.Context(), d.Space)
	require.NoError(t, err)
	var rows []vectorindex.RowIdentity
	for _, member := range source.Members {
		require.NoError(t, corestore.QueryRows(t.Context(), d.S.DB, `SELECT vector_set_id,input_id,checksum FROM embedding_vector_rows WHERE vector_set_id=$1`,
			[]any{member.VectorSetID}, func(r *sql.Rows) error {
				var row vectorindex.RowIdentity
				if err := r.Scan(&row.SetID, &row.InputKey, &row.InputChecksum); err != nil {
					return err
				}
				rows = append(rows, row)
				return nil
			}))
	}
	slices.SortFunc(rows, func(a, b vectorindex.RowIdentity) int {
		return cmp.Or(
			cmp.Compare(a.SetID, b.SetID),
			cmp.Compare(a.InputKey, b.InputKey),
			cmp.Compare(a.InputChecksum, b.InputChecksum),
		)
	})
	return rows
}

// Vectors assigns each row's set the given 2-D direction, padded to the
// space's 8 dimensions.
func (d VectorIndexDocuments) Vectors(values ...[2]float32) map[string][][]float32 {
	result := make(map[string][][]float32, len(values))
	for i, value := range values {
		row := make([]float32, 8)
		row[0], row[1] = value[0], value[1]
		result[d.Rows[i].SetID] = [][]float32{row}
	}
	return result
}

func VectorIndexQuery(x, y float32) []float32 {
	row := make([]float32, 8)
	row[0], row[1] = x, y
	return row
}

func NeighborRows(neighbors []vectorindex.Neighbor) []vectorindex.RowIdentity {
	rows := make([]vectorindex.RowIdentity, len(neighbors))
	for i, neighbor := range neighbors {
		rows[i] = neighbor.RowIdentity
	}
	return rows
}

// ImageFixtureWithMetric moves the fixture's image binding to another metric
// and grants consent for the resulting profile.
func ImageFixtureWithMetric(t *testing.T, f ImageEmbeddingCatalogFixture, metric string) ImageEmbeddingCatalogFixture {
	t.Helper()
	f.Request.Descriptor.Metric = metric
	var err error
	f.Request.Descriptor, err = document.NewEmbeddingDescriptor(f.Request.Descriptor)
	require.NoError(t, err)
	var profile document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(f.Request.Profile.CanonicalProfile, &profile))
	for i := range profile.Embeddings {
		if profile.Embeddings[i].Name == f.Binding.Name {
			profile.Embeddings[i].Metric = metric
			profile.Embeddings[i].Descriptor.Fingerprint = f.Request.Descriptor.Fingerprint
		}
	}
	fingerprints := RefingerprintImageEmbeddingProfile(t, &f, profile)
	_, err = f.S.GrantConsent(t.Context(), processingstore.ProcessingConsentGrantRequest{Principal: f.Request.Authorization.Principal, Scope: f.Request.Authorization.Scope, ProfileFingerprint: fingerprints.Profile, DisclosureFingerprint: f.Binding.DisclosureFingerprint, InputClasses: f.Request.Authorization.InputClasses, RetainedArtifactClasses: f.Request.Authorization.RetainedArtifactClasses})
	require.NoError(t, err)
	return f
}
