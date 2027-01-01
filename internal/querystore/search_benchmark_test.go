package querystore_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vectorindex"
)

// Include the complete final validity check and path refresh for a result page.
func BenchmarkSearchRevalidation(b *testing.B) {
	for _, depth := range []int{0, 16} {
		b.Run(fmt.Sprintf("depth=%d", depth), func(b *testing.B) {
			s, err := store.Open(b.Context(), filepath.Join(b.TempDir(), "docbank.db"))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, s.Close()) })
			ctx := b.Context()
			prefix := strings.Repeat("/folder", depth)
			parent, err := s.MkdirAll(ctx, prefix)
			require.NoError(b, err)
			candidates := make([]querystore.SearchCandidateIdentity, 1000)
			paths := make([]string, len(candidates))
			require.NoError(b, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
				for i := range candidates {
					name := fmt.Sprintf("report-%04d.txt", i)
					node, _, err := s.CreateFileTx(ctx, tx, parent.ID, name,
						fmt.Sprintf("%064x", i+1), 8, "text/plain")
					if err != nil {
						return err
					}
					candidates[i] = querystore.SearchCandidateIdentity{NodeID: node.ID, ContentVersionID: node.CurrentVersionID,
						Evidence: []querystore.SearchEvidenceIdentity{{NodeID: node.ID, ContentVersionID: node.CurrentVersionID, Kind: "node_name", NodeName: node.Name}}}
					paths[i] = prefix + "/" + name
				}
				return nil
			}))
			for _, count := range []int{1, 50, 1000} {
				b.Run(fmt.Sprintf("candidates=%d", count), func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						result, err := s.RevalidateSearchCandidates(ctx, candidates[:count], querystore.SearchOptions{}, "", "")
						if err != nil || len(result.Candidates) != count {
							b.Fatalf("candidates=%d err=%v", len(result.Candidates), err)
						}
						for i, candidate := range result.Candidates {
							if candidate.NodeID != candidates[i].NodeID || candidate.Path != paths[i] {
								b.Fatalf("candidate %d: node=%d path=%q", i, candidate.NodeID, candidate.Path)
							}
						}
					}
				})
			}
		})
	}
}

// BenchmarkNameSearch measures returning 50 ranked results as the number of
// matching filenames grows. Catalog creation is excluded from the timer.
func BenchmarkNameSearch(b *testing.B) {
	for _, files := range []int{100, 1000, 10000} {
		b.Run(fmt.Sprintf("matches=%d", files), func(b *testing.B) {
			s, err := store.Open(b.Context(), filepath.Join(b.TempDir(), "docbank.db"))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, s.Close()) })
			for i := range files {
				storetest.MustFile(b, s, s.RootID(), fmt.Sprintf("report-%06d.bin", i),
					fmt.Sprintf("%064x", i+1), 1024, "application/octet-stream")
			}
			b.Run("page", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					hits, truncated, err := s.SearchPage(b.Context(), "report", 50)
					require.NoError(b, err)
					require.Len(b, hits, 50)
					require.True(b, truncated)
				}
			})
			b.Run("explained", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					hits, truncated, err := s.SearchExplainedLexicalCandidates(b.Context(), "report", 50, querystore.SearchOptions{}, false)
					require.NoError(b, err)
					require.Len(b, hits, 50)
					require.True(b, truncated)
				}
			})
		})
	}
}

func seedLexicalBenchmark(b *testing.B, docs int) (*store.Store, []string) {
	b.Helper()
	return benchmarkLexicalDocuments(b, docs, func(i int) string {
		text := fmt.Sprintf("common invoice summary document %05d", i)
		if i == 0 {
			text += " rareneedle"
		}
		return text
	})
}

func benchmarkLexicalDocuments(b *testing.B, docs int, body func(int) string) (*store.Store, []string) {
	b.Helper()
	ctx := b.Context()
	s := storetest.New(b)
	versionIDs := make([]string, docs)
	require.NoError(b, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		for i := range docs {
			hash := fmt.Sprintf("%064x", i+1)
			node, _, err := s.CreateFileTx(ctx, tx, s.RootID(), fmt.Sprintf("doc-%05d.txt", i), hash, 32, "text/plain")
			if err != nil {
				return err
			}
			versionIDs[i] = node.CurrentVersionID
			text := body(i)
			if err := querystore.InsertExtractedTextMetadata(ctx, tx, querystore.MetadataExtractedText{
				BlobHash: hash, Extractor: "plain-text", ExtractorVersion: 1,
				Status: processingstore.ExtractionOK, Attempts: 1, Text: &text, ExtractedAt: "2026-01-01T00:00:00.000000000Z",
			}, false); err != nil {
				return err
			}
		}
		return nil
	}))
	report, err := s.MigrateLegacyPlainText(ctx)
	require.NoError(b, err)
	require.Equal(b, docs, report.MigratedAttachments)
	return s, versionIDs
}

// BenchmarkPublishRendition measures one append and publication under the
// writer lock. Roll back each sample to keep the number of heads fixed.
func BenchmarkPublishRendition(b *testing.B) {
	for _, heads := range []int{1000, 10000} {
		b.Run(fmt.Sprintf("heads=%d", heads), func(b *testing.B) {
			ctx := b.Context()
			s, _ := seedLexicalBenchmark(b, heads)
			versions := storetest.SeedRenditionCatalogVersions(b, s)
			profile := storetest.CatalogProcessingProfile(b, false)
			build := storetest.CatalogRenditionBuild(s, profile)
			require.NoError(b, s.StageRenditionBuild(ctx, build))
			pair := lexicalPublicationPair(versions[0], storetest.CatalogAttachmentFirst, profile, build)
			rollback := errors.New("roll back benchmark publication")
			b.ReportAllocs()
			for b.Loop() {
				err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
					generation, err := querystore.ExtendLexicalHeadTx(ctx, tx, []string{build.ID}, false)
					if err != nil {
						return err
					}
					if err := s.PublishRenditionAttachmentsAndLexicalHeadsTx(ctx, tx,
						[]querystore.RenditionPublicationPair{pair}, generation.ID, nil); err != nil {
						return err
					}
					return rollback
				})
				require.ErrorIs(b, err, rollback)
			}
		})
	}
}

// Every document matches. Vary the length so the first page cuts through a rank tie
// and narrow filters expose any rank-order table scatter.
func BenchmarkExplainedLexicalSearch(b *testing.B) {
	for _, docs := range []int{2000, 10000} {
		b.Run(fmt.Sprintf("matches=%d", docs), func(b *testing.B) {
			s, versionIDs := benchmarkLexicalDocuments(b, docs, func(i int) string {
				return fmt.Sprintf("invoice %05d", i) + strings.Repeat(" item", i%128)
			})
			b.Run("filter=none", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					hits, truncated, err := s.SearchExplainedLexicalCandidates(b.Context(), "invoice", 50, querystore.SearchOptions{}, false)
					if err != nil || len(hits) != 50 || !truncated {
						b.Fatalf("hits=%d truncated=%t err=%v", len(hits), truncated, err)
					}
				}
			})
			b.Run("filter=narrow", func(b *testing.B) {
				opts := querystore.SearchOptions{ContentVersionIDs: versionIDs[:1]}
				b.ReportAllocs()
				for b.Loop() {
					hits, truncated, err := s.SearchExplainedLexicalCandidates(b.Context(), "invoice", 50, opts, false)
					if err != nil || len(hits) != 1 || truncated {
						b.Fatalf("hits=%d truncated=%t err=%v", len(hits), truncated, err)
					}
				}
			})
		})
	}
}

// Vary tag coverage independently of rank. Include a page large enough
// to exhaust a narrow tag and one that ends inside a rank tie.
func BenchmarkFilteredLexicalSearch(b *testing.B) {
	for _, tied := range []bool{false, true} {
		b.Run(fmt.Sprintf("tied=%t", tied), func(b *testing.B) {
			benchmarkFilteredLexicalSearch(b, tied)
		})
	}
}

func benchmarkFilteredLexicalSearch(b *testing.B, tied bool) {
	b.Helper()
	const docs = 10000
	s, _ := benchmarkLexicalDocuments(b, docs, func(i int) string {
		text := fmt.Sprintf("invoice %05d", i)
		if tied {
			return text
		}
		if i%10 == 0 {
			text += " quarterly"
		}
		return text + strings.Repeat(" item", i%127)
	})
	run := func(name, word string, opts querystore.SearchOptions, matches int) {
		for _, limit := range []int{20, 1000} {
			b.Run(fmt.Sprintf("%s/limit=%d", name, limit), func(b *testing.B) {
				for b.Loop() {
					hits, truncated, err := s.SearchPageWithOptions(b.Context(), word, limit, opts)
					if err != nil || len(hits) != min(limit, matches) || truncated != (matches > limit) {
						b.Fatalf("hits=%d truncated=%t err=%v", len(hits), truncated, err)
					}
				}
			})
		}
	}
	for _, percent := range []int{1, 10, 50} {
		tag := storetest.MustTag(b, s, fmt.Sprintf("project-%d", percent))
		_, err := s.DB.ExecContext(b.Context(), `INSERT INTO node_tags(node_id,tag_id)
			SELECT id,? FROM nodes WHERE kind='file' AND id%100 < ?`, tag.ID, percent)
		require.NoError(b, err)
		run(fmt.Sprintf("tag=%d", percent), "invoice", querystore.SearchOptions{TagID: tag.ID}, docs*percent/100)
	}
	mime := querystore.SearchOptions{MIMEType: "text/plain"}
	run("mime", "invoice", mime, docs)
	if !tied {
		run("mime-rare", "quarterly", mime, docs/10)
	}
}

// BenchmarkFencedLexicalSearch measures explained published-rendition lexical
// search with an explicit ContentVersionIDs fence as the fence grows up to
// MaxSearchSourceFenceIDs.
func BenchmarkFencedLexicalSearch(b *testing.B) {
	ctx := b.Context()
	s, versionIDs := seedLexicalBenchmark(b, 5000)

	sparseFence := make([]string, processingstore.MaxSearchSourceFenceIDs)
	sparseFence[0] = versionIDs[0]
	for i := 1; i < len(sparseFence); i++ {
		sparseFence[i] = fmt.Sprintf("11111111-1111-4111-8111-%012d", i)
	}

	for _, tc := range []struct {
		name  string
		query string
		ids   []string
		want  int
	}{
		{name: "common_sparse", query: "invoice", ids: sparseFence, want: 1},
		{name: "common_dense", query: "invoice", ids: versionIDs, want: 50},
		{name: "rare", query: "rareneedle", ids: versionIDs, want: 1},
	} {
		b.Run(tc.name, func(b *testing.B) {
			for _, fenceSize := range []int{1, 100, 1000, processingstore.MaxSearchSourceFenceIDs} {
				b.Run(fmt.Sprintf("fence=%d", fenceSize), func(b *testing.B) {
					opts := querystore.SearchOptions{ContentVersionIDs: tc.ids[:fenceSize]}
					want := min(fenceSize, tc.want)
					b.ReportAllocs()
					for b.Loop() {
						hits, _, err := s.SearchExplainedLexicalCandidates(ctx, tc.query, 50, opts, true)
						if err != nil || len(hits) != want {
							b.Fatalf("fence=%d hits=%d want=%d err=%v", fenceSize, len(hits), want, err)
						}
					}
				})
			}
		})
	}
}

// BenchmarkSemanticMemberships measures warmed production pre-search acquisition
// and isolated membership work. Each original-file set has one exact source input; 100 files share each blob.
func BenchmarkSemanticMemberships(b *testing.B) {
	for _, count := range []int{10_000, 100_000, 1_000_000} {
		b.Run(fmt.Sprintf("rows=%d", count), func(b *testing.B) {
			ctx := b.Context()
			s, err := store.Open(ctx, filepath.Join(b.TempDir(), "docbank.db"))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, s.Close()) })
			profile := storetest.EmbeddingCatalogProfile(b)
			node := storetest.MustFile(b, s, s.RootID(), "seed.txt", storetest.CatalogSourceHash, 20, "text/plain")
			require.NoError(b, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
				return processingstore.EnsureProcessingProfileTx(ctx, tx, profile, s.PostgresSchema != "")
			}))
			record := storetest.EmbeddingSetFixture(ctx, s, node.CurrentVersionID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
			require.NoError(b, s.StageEmbeddingSet(ctx, record))
			require.NoError(b, s.PublishEmbeddingHead(ctx, processingstore.EmbeddingHeadRecord{FencingToken: 1,
				Key:   processingstore.EmbeddingHeadKey{ContentVersionID: node.CurrentVersionID, BindingID: record.BindingID, InputKind: record.InputKind},
				SetID: record.ID, VectorSpaceID: record.VectorSpace.ID, ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime}))
			require.NoError(b, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `CREATE TEMP TABLE bench_members(n INTEGER,hash TEXT,version TEXT,generation TEXT,set_id TEXT,vectors TEXT,payload_hash TEXT,payload_size INTEGER,manifest TEXT)`)
				if err != nil {
					return err
				}
				var samples []processingstore.EmbeddingSetRecord
				insert, err := tx.PrepareContext(ctx, `INSERT INTO bench_members VALUES (?,?,?,?,?,?,?,?,?)`)
				if err != nil {
					return err
				}
				defer func() { require.NoError(b, insert.Close()) }()
				for i := 1; i < count; i++ {
					version := fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
					hash := fmt.Sprintf("%064x", (i-1)/100+1)
					vectors, err := document.NewVectorSetV1(document.VectorSetV1Input{
						VectorSpaceFingerprint: record.VectorSpace.ID, Metric: document.VectorMetricCosine,
						Normalization: document.VectorNormalizationNone, Dimension: 8,
						InputKeys: []string{version}, InputChecksums: []string{hash}, Values: [][]float64{{1, 2, 3, 4, 5, 6, 7, 8}},
					})
					if err != nil {
						return err
					}
					payload, checksum, err := document.EncodeVectorSetV1(vectors)
					if err != nil {
						return err
					}
					if i == 1 || i == count-1 {
						sample := storetest.CloneEmbeddingSetRecord(record)
						sample.ID = storetest.TestSHA256([]byte(version + "set"))
						sample.ContentVersionID = version
						sample.InputGeneration.ID = storetest.TestSHA256([]byte(version + "generation"))
						sample.InputGeneration.SourceVersionID = version
						sample.InputGeneration.GenerationChecksum = hash
						sample.InputGeneration.Inputs = []processingstore.EmbeddingInputReference{{ID: version, RenderedChecksum: hash}}
						sample.VectorSet = processingstore.EmbeddingVectorSetRecord{ID: checksum, ContractVersion: record.VectorSet.ContractVersion,
							VectorSpaceID: record.VectorSpace.ID, PayloadBlobHash: storetest.TestSHA256(payload), PayloadChecksum: checksum, Payload: payload}
						samples = append(samples, sample)
					}
					manifest := processingstore.EmbeddingVectorManifestChecksum([]processingstore.EmbeddingVectorRowRecord{{RowID: version, InputID: version, Dimensions: 8, Checksum: hash}})
					if _, err := insert.ExecContext(ctx, i, hash, version, storetest.TestSHA256([]byte(version+"generation")), storetest.TestSHA256([]byte(version+"set")), checksum, storetest.TestSHA256(payload), len(payload), manifest); err != nil {
						return err
					}
				}
				statements := []string{
					`INSERT INTO blobs(hash,size,created_at) SELECT DISTINCT hash,20,'2026-01-01' FROM bench_members`,
					`INSERT INTO blobs(hash,size,created_at) SELECT payload_hash,payload_size,'2026-01-01' FROM bench_members`,
					fmt.Sprintf(`INSERT INTO nodes(id,parent_id,name,kind,current_version_id,created_at,modified_at)
      SELECT n+100,%d,version,'file',version,'2026-01-01','2026-01-01' FROM bench_members`, s.RootID()),
					`INSERT INTO content_versions(version_id,node_id,blob_hash,size,mime_type,recorded_at,node_revision,introduced_operation_id,transition_kind)
      SELECT version,n+100,hash,20,'text/plain','2026-01-01',1,version,'content_create' FROM bench_members`,
					`INSERT INTO embedding_input_generations SELECT generation,NULL,0,hash,version,e.profile_fingerprint,e.evidence_fingerprint,e.tokenizer_fingerprint,e.chunk_policy_fingerprint,e.formatter_fingerprint,e.attachment_context_fingerprint,NULL,1,e.created_at,e.admission_origin FROM bench_members CROSS JOIN embedding_input_generations e WHERE e.generation_id='` + record.InputGeneration.ID + `'`,
					`INSERT INTO embedding_generation_inputs SELECT generation,version,0,hash FROM bench_members`,
					`INSERT INTO embedding_vector_sets SELECT vectors,e.contract_version,e.vector_space_id,payload_hash,b.payload_size,vectors,manifest,1,e.dimensions FROM bench_members b CROSS JOIN embedding_vector_sets e WHERE e.vector_set_id='` + record.VectorSet.ID + `'`,
					`INSERT INTO embedding_vector_rows SELECT vectors,version,0,version,8,hash FROM bench_members`,
					`INSERT INTO embedding_sets SELECT set_id,e.vault_uid,e.binding_id,e.input_kind,version,e.profile_fingerprint,e.embedding_input_fingerprint,e.vector_space_id,generation,vectors,e.created_at FROM bench_members CROSS JOIN embedding_sets e WHERE e.embedding_set_id='` + record.ID + `'`,
					`INSERT INTO embedding_heads SELECT version,e.binding_id,e.input_kind,set_id,e.vector_space_id,e.profile_fingerprint,e.published_at,e.fencing_token FROM bench_members CROSS JOIN embedding_heads e WHERE e.embedding_set_id='` + record.ID + `'`,
					`DROP TABLE bench_members`,
				}
				for _, statement := range statements {
					if _, err := tx.ExecContext(ctx, statement); err != nil {
						return err
					}
				}
				for _, sample := range samples {
					sample, err := processingstore.NormalizeEmbeddingSetRecord(sample)
					if err != nil {
						return err
					}
					if err := processingstore.ValidateEmbeddingSetRecord(sample); err != nil {
						return err
					}
					if err := processingstore.ValidateEmbeddingSetFencesTx(ctx, tx, sample); err != nil {
						return err
					}
				}
				return nil
			}))
			// Exercise the same loader as production source capture before timing membership work.
			source, err := s.CaptureVectorIndexSource(ctx, record.VectorSpace.ID)
			require.NoError(b, err)
			require.Len(b, source.Members, count)
			neighbors := make([]vectorindex.Neighbor, count-1)
			rows, err := s.DB.QueryContext(ctx, `SELECT es.vector_set_id,es.content_version_id,cv.blob_hash FROM embedding_sets es JOIN content_versions cv ON cv.version_id=es.content_version_id WHERE es.embedding_set_id<>? ORDER BY cv.version_id`, record.ID)
			require.NoError(b, err)
			defer func() { require.NoError(b, rows.Close()) }()
			for i := 0; rows.Next(); i++ {
				require.NoError(b, rows.Scan(&neighbors[i].SetID, &neighbors[i].InputKey, &neighbors[i].InputChecksum))
			}
			require.NoError(b, rows.Err())

			tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
			require.NoError(b, err)
			defer func() { require.NoError(b, tx.Rollback()) }()
			b.Run("unscoped-acquisition", func(b *testing.B) {
				now := time.Now().UTC()
				storetest.PublishVectorIndexForTest(b, s, source.VectorSpaceID, now, storetest.VectorIndexPublish{})
				acquire := func() {
					lease, err := s.AcquireVectorIndexGeneration(ctx, record.VectorSpace.ID, "benchmark", now, time.Minute)
					if err != nil {
						b.Fatal(err)
					}
					defer func() {
						require.NoError(b, s.ReleaseVectorIndexGeneration(context.WithoutCancel(ctx), lease.ID, lease.FencingToken, now))
					}()
					current, _, _, err := s.SemanticSearchAuthorityFence(ctx, profile.Fingerprint, record.BindingID, record.InputKind, record.VectorSpace.ID, querystore.SearchOptions{}, nil)
					if err != nil {
						b.Fatal(err)
					}
					if current != lease.Generation.SourceManifestChecksum {
						b.Fatal("source changed")
					}
				}
				acquire()
				b.ReportAllocs()
				for b.Loop() {
					acquire()
				}
				var leases int
				require.NoError(b, s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM vector_index_reader_leases`).Scan(&leases))
				require.Zero(b, leases, "acquisition must release reader leases")
			})
			b.Run("cold-fenced", func(b *testing.B) {
				opts := querystore.SearchOptions{}
				for _, neighbor := range neighbors[:20] {
					opts.ContentVersionIDs = append(opts.ContentVersionIDs, neighbor.InputKey)
				}
				b.ReportAllocs()
				for b.Loop() {
					rows, _, err := s.SemanticANNRowsForSourceTx(ctx, tx, profile.Fingerprint, record.BindingID, record.InputKind, record.VectorSpace.ID, opts)
					if err != nil {
						b.Fatal(err)
					}
					if len(rows) != 20 {
						b.Fatalf("rows=%d", len(rows))
					}
				}
			})
			b.Run("all", func(b *testing.B) {
				opts := querystore.SearchOptions{}
				ranked := make([]vectorindex.Neighbor, 0, len(neighbors))
				// Interleave copies so an ordinary page starts with distinct groups.
				for replica := range 100 {
					for group := range count / 100 {
						if index := group*100 + replica; index < len(neighbors) {
							ranked = append(ranked, neighbors[index])
						}
					}
				}
				for i := range ranked {
					ranked[i].Score = 1 - float64(i)/float64(count)
				}
				for _, operation := range []string{"authority", "resolve", "similar"} {
					b.Run(operation, func(b *testing.B) {
						b.ReportAllocs()
						b.StopTimer()
						var heap uint64
						for range b.N {
							runtime.GC()
							var start runtime.MemStats
							runtime.ReadMemStats(&start)
							// Sample live Go heap while the loaders own their intermediate maps.
							sampleCtx, cancel := context.WithCancel(ctx)
							sampled := make(chan uint64)
							go func() {
								ticker := time.NewTicker(time.Millisecond)
								defer ticker.Stop()
								peak := start.HeapAlloc
								for {
									var mem runtime.MemStats
									runtime.ReadMemStats(&mem)
									peak = max(peak, mem.HeapAlloc)
									select {
									case <-sampleCtx.Done():
										sampled <- peak - start.HeapAlloc
										return
									case <-ticker.C:
									}
								}
							}()
							b.StartTimer()
							switch operation {
							case "authority":
								rows, err := s.SemanticANNRowsTx(ctx, tx, profile.Fingerprint, record.BindingID, record.InputKind, record.VectorSpace.ID, opts)
								require.NoError(b, err)
								require.Len(b, rows, count)
							case "resolve":
								var result querystore.SemanticSearchResolution
								require.NoError(b, s.SemanticCandidatesTx(ctx, tx, profile.Fingerprint, record.BindingID, record.InputKind, record.VectorSpace.ID, ranked, 20, opts, nil, &result))
								require.Len(b, result.Candidates, 20)
								require.True(b, result.Truncated)
							case "similar":
								var result querystore.SimilarSearchResolution
								require.NoError(b, s.SimilarCandidatesTx(ctx, tx, profile.Fingerprint, record.BindingID, record.InputKind, record.VectorSpace.ID, ranked, 20, opts, querystore.SimilarSource{NodeID: node.ID}, &result))
								require.Len(b, result.Candidates, 20)
								require.True(b, result.Truncated)
							}
							b.StopTimer()
							cancel()
							heap = max(heap, <-sampled)
						}
						b.ReportMetric(float64(heap), "heap-B")
					})
				}
			})
		})
	}
}
