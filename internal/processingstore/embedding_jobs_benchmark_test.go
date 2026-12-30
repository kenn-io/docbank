package processingstore_test

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

// BenchmarkClaimNextEmbeddingWork grows retained sets in the queued job's
// vector space while keeping the queue fixed at one eligible job.
func BenchmarkClaimNextEmbeddingWork(b *testing.B) {
	for _, sets := range []int{1_000, 10_000, 100_000} {
		b.Run(fmt.Sprintf("sets=%d", sets), func(b *testing.B) {
			ctx := b.Context()
			s, err := store.Open(ctx, filepath.Join(b.TempDir(), "docbank.db"))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, s.Close()) })
			profile := storetest.EmbeddingCatalogProfile(b)
			var retained, pending corestore.Node
			require.NoError(b, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
				if err := processingstore.EnsureProcessingProfileTx(ctx, tx, profile, s.PostgresSchema != ""); err != nil {
					return err
				}
				var err error
				retained, _, err = s.CreateFileTx(ctx, tx, s.RootID(), "retained.txt", storetest.CatalogSourceHash, 20, "text/plain")
				if err != nil {
					return err
				}
				pending, _, err = s.CreateFileTx(ctx, tx, s.RootID(), "pending.txt", storetest.CatalogSourceHash, 20, "text/plain")
				return err
			}))
			record := storetest.EmbeddingSetFixture(ctx, s, retained.CurrentVersionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
			require.NoError(b, s.StageEmbeddingSet(ctx, record))
			// Reuse the vector payload across retained source versions.
			// Each version belongs to its own revision-1 file node.
			// Bulk inserts keep setup bounded without disabling foreign keys.
			require.NoError(b, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
				if err := storetest.BulkBenchmarkFileVersionsTx(ctx, tx, retained, pending.ID, sets-1); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<$1)
					INSERT INTO embedding_input_generations (generation_id,generation_blob_hash,generation_encoded_size,generation_checksum,
					source_version_id,profile_fingerprint,evidence_fingerprint,tokenizer_fingerprint,
					chunk_policy_fingerprint,formatter_fingerprint,attachment_context_fingerprint,attachment_id,input_count,created_at)
					SELECT printf('%064x',i),generation_blob_hash,generation_encoded_size,generation_checksum,
					printf('00000000-0000-4000-8000-%012x',i),profile_fingerprint,evidence_fingerprint,tokenizer_fingerprint,
					chunk_policy_fingerprint,formatter_fingerprint,attachment_context_fingerprint,attachment_id,input_count,created_at
					FROM seq CROSS JOIN embedding_input_generations WHERE generation_id=$2`, sets-1, record.InputGeneration.ID)
				if err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx, `INSERT INTO embedding_generation_inputs (generation_id,input_id,input_order,rendered_checksum)
					SELECT g.generation_id,i.input_id,i.input_order,i.rendered_checksum
					FROM embedding_input_generations g CROSS JOIN embedding_generation_inputs i
					WHERE g.generation_id<>$1 AND i.generation_id=$1`, record.InputGeneration.ID)
				if err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx, `INSERT INTO embedding_sets (embedding_set_id,vault_uid,binding_id,input_kind,content_version_id,
					profile_fingerprint,embedding_input_fingerprint,vector_space_id,input_generation_id,vector_set_id,created_at)
					SELECT g.generation_id,s.vault_uid,s.binding_id,s.input_kind,g.source_version_id,
					s.profile_fingerprint,s.embedding_input_fingerprint,s.vector_space_id,g.generation_id,s.vector_set_id,s.created_at
					FROM embedding_input_generations g CROSS JOIN embedding_sets s
					WHERE g.generation_id<>$1 AND s.embedding_set_id=$2`, record.InputGeneration.ID, record.ID)
				if err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx, `INSERT INTO embedding_heads (content_version_id,binding_id,input_kind,embedding_set_id,vector_space_id,
					profile_fingerprint,published_at,fencing_token)
					SELECT content_version_id,binding_id,input_kind,embedding_set_id,vector_space_id,
					profile_fingerprint,created_at,1 FROM embedding_sets`)
				return err
			}))
			request := storetest.EmbeddingJobTestRequest(b, s, pending.CurrentVersionID, profile, "benchmark")
			job, err := s.EnqueueEmbeddingJob(ctx, request)
			require.NoError(b, err)
			at := time.Now().UTC()
			fingerprints := []string{request.Descriptor.Fingerprint}
			b.ReportAllocs()
			for b.Loop() {
				claim, work, found, err := s.ClaimNextEmbeddingWork(ctx, "benchmark-worker", at, time.Minute, fingerprints)
				if err != nil || !found || claim.AttemptID != job.ID || work.InputGeneration.ID != request.InputGeneration.ID {
					b.Fatalf("claim=%+v generation=%s found=%v err=%v", claim, work.InputGeneration.ID, found, err)
				}
				b.StopTimer()
				require.NoError(b, s.ReleaseEmbeddingWork(ctx, claim, at))
				b.StartTimer()
			}
		})
	}
}
