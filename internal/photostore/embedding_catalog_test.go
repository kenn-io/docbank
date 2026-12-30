package photostore_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkEmbeddingReconciliationRestoresPendingImageGenerationInMixedProfile(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	f := storetest.SeedImageEmbeddingCatalog(t, open(t))
	require.NoError(t, f.S.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		return processingstore.EnsureProcessingProfileTx(t.Context(), tx, f.Request.Profile, f.S.PostgresSchema != "")
	}))
	var secondVersion string
	require.NoError(t, f.S.DB.QueryRowContext(t.Context(), `SELECT version_id FROM content_versions WHERE blob_hash=$1 ORDER BY version_id LIMIT 1`, storetest.CatalogSourceHash).Scan(&secondVersion))
	record := storetest.EmbeddingSetFixture(t.Context(), f.S, secondVersion, f.Request.Profile.Fingerprint, document.EmbeddingInputOriginalFile, "required", "")
	require.NoError(t, f.S.StageEmbeddingSet(t.Context(), record))
	require.NoError(t, f.S.PublishEmbeddingHead(t.Context(), processingstore.EmbeddingHeadRecord{
		FencingToken: 1,
		Key:          processingstore.EmbeddingHeadKey{ContentVersionID: secondVersion, BindingID: "required", InputKind: document.EmbeddingInputOriginalFile},
		SetID:        record.ID, VectorSpaceID: record.VectorSpace.ID,
		ProcessingProfileFingerprint: f.Request.Profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
	}))
	binding := storetest.WorkerProfileEmbeddingBinding(t, f.Request.Profile, "required")
	_, err := f.S.GrantConsent(t.Context(), processingstore.ProcessingConsentGrantRequest{
		Principal: "operator:original-reconcile", Scope: "embedding:required",
		ProfileFingerprint: f.Request.Profile.Fingerprint, DisclosureFingerprint: binding.DisclosureFingerprint,
		InputClasses: []string{string(document.EmbeddingInputOriginalFile)}, RetainedArtifactClasses: []string{"embedding_vector_set"},
	})
	require.NoError(t, err)
	_, err = f.S.EnqueueEmbeddingJob(t.Context(), f.Request)
	require.NoError(t, err)
	// Restore retains pending generations but omits job rows.
	storetest.MustExec(t, f.S.DB, `DELETE FROM embedding_jobs`)
	_, err = f.S.ReconcileEmbeddingJobs(t.Context(), processingstore.EmbeddingReconcileRequest{
		ImageProfiles: []processingstore.ProcessingProfileRecord{f.Request.Profile},
		ImageAfter:    processingstore.ImageReconcilePosition{ProfileFingerprint: f.Request.Profile.Fingerprint, ContentVersionID: f.Node.CurrentVersionID},
		Limit:         100, At: time.Now(), Mutate: storetest.EmbeddingTestMutation,
		DescriptorFingerprints: []string{f.Request.Descriptor.Fingerprint, record.VectorSpace.Descriptor.Fingerprint},
		PrepareImageGeneration: func(_ context.Context, _ processingstore.ProcessingProfileRecord, _ document.EmbeddingBindingV1, _ string) (processingstore.EmbeddingInputGenerationRecord, document.EmbeddingDescriptor, error) {
			t.Fatal("discovery must start past the restored photo")
			return processingstore.EmbeddingInputGenerationRecord{}, document.EmbeddingDescriptor{}, nil
		},
	})
	require.NoError(t, err)
	var imageJobs, originalJobs int
	require.NoError(t, f.S.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM embedding_jobs WHERE content_version_id=$1 AND binding_id='optional' AND input_kind='image'),
		(SELECT COUNT(*) FROM embedding_jobs WHERE content_version_id=$2 AND binding_id='required')`,
		f.Node.CurrentVersionID, f.Node.CurrentVersionID).Scan(&imageJobs, &originalJobs))
	require.Equal(t, 1, imageJobs)
	require.Zero(t, originalJobs)
}

func checkEmbeddingReconciliationPreparesEachImageOnce(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, name := range []string{"paged discovery", "published heads not reopened", "purge-suppressed"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := storetest.SeedImageEmbeddingCatalog(t, open(t))
			if name == "paged discovery" {
				// Eight photos span two full pages and one partial page. Only the
				// fixture photo has a preview; the others still consume discovery slots.
				for i := range 7 {
					storetest.MustFile(t, f.S, f.S.RootID(), fmt.Sprintf("scope-%04d.jpg", i), storetest.TestSHA256([]byte(fmt.Sprintf("scope-%04d", i))), 20, "image/jpeg")
				}
			} else {
				for _, binding := range []string{"optional", "other-image"} {
					bound := f
					bound.Binding.Name, bound.Request.BindingID = binding, binding
					bound.Request.InputGeneration.ID = processingstore.ImageEmbeddingGenerationID(f.Node.CurrentVersionID, f.Request.Profile.Fingerprint, binding, f.Request.InputGeneration.EvidenceFingerprint)
					bound.Publish(t)
				}
				if name == "purge-suppressed" {
					_, err := f.S.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{ContentVersionIDs: []string{f.Node.CurrentVersionID}})
					require.NoError(t, err)
				} else {
					// Job rows would also suppress reopening; only the published heads may.
					storetest.MustExec(t, f.S.DB, `DELETE FROM embedding_jobs`)
				}
			}
			calls := 0
			request := processingstore.EmbeddingReconcileRequest{ImageProfiles: []processingstore.ProcessingProfileRecord{f.Request.Profile}, Limit: 3, At: time.Now(), DescriptorFingerprints: []string{f.Request.Descriptor.Fingerprint}, Mutate: storetest.EmbeddingTestMutation, PrepareImageGeneration: func(_ context.Context, _ processingstore.ProcessingProfileRecord, binding document.EmbeddingBindingV1, version string) (processingstore.EmbeddingInputGenerationRecord, document.EmbeddingDescriptor, error) {
				require.Equal(t, f.Node.CurrentVersionID, version)
				calls++
				generation := f.Request.InputGeneration
				generation.ID = processingstore.ImageEmbeddingGenerationID(version, f.Request.Profile.Fingerprint, binding.Name, generation.EvidenceFingerprint)
				return generation, f.Request.Descriptor, nil
			}}
			for range 2 {
				pages := 0
				for {
					result, err := f.S.ReconcileEmbeddingJobs(t.Context(), request)
					require.NoError(t, err)
					pages++
					request.After, request.ImageAfter = result.Next, result.ImageNext
					if request.ImageAfter == (processingstore.ImageReconcilePosition{}) {
						break
					}
					require.Less(t, pages, 3, "discovery cursor must advance")
				}
				if name == "paged discovery" {
					require.Equal(t, 3, pages, "discover all eight photos, including those without previews")
				}
			}
			if name == "paged discovery" {
				require.Equal(t, 2, calls, "each binding prepares its own generation once")
			} else {
				require.Zero(t, calls, "published or purge-suppressed photos must not reopen their previews")
			}
		})
	}
}
