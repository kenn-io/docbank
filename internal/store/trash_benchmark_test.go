package store_test

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/pgstoretest"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

// BenchmarkRestoreFolder restores a trashed folder of synthetic files.
// The PostgreSQL runs need DOCBANK_TEST_POSTGRES_DSN.
func BenchmarkRestoreFolder(b *testing.B) {
	sizes := []int{2500, 10000, 20000}
	b.Run("sqlite", func(b *testing.B) {
		for _, files := range sizes {
			b.Run(fmt.Sprintf("files=%d", files), func(b *testing.B) {
				benchmarkRestoreFolder(b, storetest.New(b), files)
			})
		}
	})
	b.Run("postgres", func(b *testing.B) {
		for _, files := range sizes {
			b.Run(fmt.Sprintf("files=%d", files), func(b *testing.B) {
				_, cfg, login := pgstoretest.NewDatabase(b)
				benchmarkRestoreFolder(b, storetest.OpenPostgresStore(b, cfg.SchemaOwner, login), files)
			})
		}
	})
}

func benchmarkRestoreFolder(b *testing.B, s *store.Store, files int) {
	b.Helper()
	ctx := b.Context()
	folder := storetest.MustDir(b, s, s.RootID(), "folder")
	require.NoError(b, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		for i := range files {
			if _, _, err := s.CreateFileTx(ctx, tx, folder.ID,
				fmt.Sprintf("file-%05d.txt", i),
				fmt.Sprintf("%064x", i+1), 128, "text/plain"); err != nil {
				return err
			}
		}
		return nil
	}))
	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		if _, _, err := s.Trash(ctx, folder.ID, corestore.UnconditionalRev); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		restored, _, err := s.Restore(ctx, folder.ID, corestore.UnconditionalRev)
		if err != nil || restored.TrashedAt != nil {
			b.Fatalf("restored=%+v err=%v", restored, err)
		}
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*files), "ns/file")
}

// BenchmarkTrashEmptyVaultSize grows the vault with 10% of its folders trashed.
// Synthetic catalog creation is excluded from the timer.
func BenchmarkTrashEmptyVaultSize(b *testing.B) {
	for _, nodes := range []int{1000, 4000, 16000} {
		b.Run(fmt.Sprintf("nodes=%d", nodes), func(b *testing.B) {
			ctx := b.Context()
			s := storetest.New(b)
			const stamp = "2026-01-01T00:00:00Z"
			trashed := nodes / 10
			require.NoError(b, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
				for i := range nodes - trashed {
					if _, err := s.MkdirTx(ctx, tx, s.RootID(), fmt.Sprintf("live-%05d", i), stamp); err != nil {
						return err
					}
				}
				return nil
			}))
			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				require.NoError(b, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
					for i := range trashed {
						node, err := s.MkdirTx(ctx, tx, s.RootID(), fmt.Sprintf("trash-%05d", i), stamp)
						if err != nil {
							return err
						}
						if err := s.TrashNodeTx(ctx, tx, node, stamp, false); err != nil {
							return err
						}
					}
					return nil
				}))
				b.StartTimer()
				result, err := s.TrashEmpty(ctx, 0, true)
				if err != nil || result.Candidates != int64(trashed) || result.Deleted != int64(trashed) {
					b.Fatalf("candidates=%d deleted=%d, want %d, err=%v", result.Candidates, result.Deleted, trashed, err)
				}
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*trashed), "ns/node")
		})
	}
}

// BenchmarkTrashedRootsPage includes the count, page, and read transaction.
// Synthetic files and photo groups are created outside the timer.
func BenchmarkTrashedRootsPage(b *testing.B) {
	for _, groups := range []int{10, 1000, 10000} {
		for _, members := range []int{1, 3} {
			b.Run(fmt.Sprintf("groups=%d/members=%d", groups, members), func(b *testing.B) {
				s, err := store.Open(b.Context(), filepath.Join(b.TempDir(), "docbank.db"))
				require.NoError(b, err)
				b.Cleanup(func() { require.NoError(b, s.Close()) })
				ctx := b.Context()
				const stamp = "2026-01-01T00:00:00Z"
				representatives := make([]int64, 0, groups)
				require.NoError(b, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
					for group := range groups {
						var asset photostore.PhotoAsset
						ext, mediaType := "bin", "application/octet-stream"
						if members > 1 {
							ext, mediaType = "jpg", "image/jpeg"
						}
						for member := range members {
							node, _, err := s.CreateFileTx(ctx, tx, s.RootID(),
								fmt.Sprintf("file-%05d-%d.%s", group, member, ext),
								fmt.Sprintf("%064x", group*members+member+1), 128, mediaType)
							if err != nil {
								return err
							}
							if err := s.TrashNodeTx(ctx, tx, node, stamp, false); err != nil {
								return err
							}
							if member == 0 {
								representatives = append(representatives, node.ID)
							}
							if members == 1 {
								continue
							}
							if member == 0 {
								asset, err = s.InsertPhotoAssetTx(ctx, tx, node.ID, photostore.PhotoRoleImage, photostore.PhotoKindPhoto)
							} else {
								err = s.InsertPhotoFileTx(ctx, tx, photostore.PhotoFile{
									AssetID: asset.ID, NodeID: node.ID, Role: photostore.PhotoRoleImage, CreatedAt: stamp,
								})
							}
							if err != nil {
								return err
							}
						}
					}
					return nil
				}))
				for _, limit := range []int{50, 1000} {
					if limit == 1000 && groups < 1000 {
						continue
					}
					for _, offset := range slices.Compact([]int{0, max(0, groups-limit), groups}) {
						b.Run(fmt.Sprintf("limit=%d/offset=%d", limit, offset), func(b *testing.B) {
							wantCount := min(limit, groups-offset)
							wantMembers := 0
							if members > 1 {
								wantMembers = members
							}
							b.ReportAllocs()
							for b.Loop() {
								page, total, err := s.TrashedRootsPage(ctx, limit, offset)
								if err != nil || total != groups || len(page) != wantCount {
									b.Fatalf("items=%d total=%d err=%v", len(page), total, err)
								}
								for i, item := range page {
									if item.ID != representatives[groups-offset-i-1] || item.PhotoFileCount != wantMembers {
										b.Fatal("unexpected trash representative or member count")
									}
								}
							}
						})
					}
				}
			})
		}
	}
}

// BenchmarkRestoreNameCollision measures restore's name selection inside its
// transaction. Synthetic catalog creation and transaction setup are excluded.
func BenchmarkRestoreNameCollision(b *testing.B) {
	for _, conflicts := range []int{0, 1, 10, 1000, 10000} {
		b.Run(fmt.Sprintf("conflicts=%d", conflicts), func(b *testing.B) {
			s, err := store.Open(b.Context(), filepath.Join(b.TempDir(), "docbank.db"))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, s.Close()) })
			require.NoError(b, s.WithStorageTx(b.Context(), func(tx *sql.Tx) error {
				for i := range conflicts {
					name := "report.pdf"
					if i > 0 {
						name = fmt.Sprintf("report (%d).pdf", i+1)
					}
					if _, err := s.MkdirTx(b.Context(), tx, s.RootID(), name, "2026-01-01T00:00:00Z"); err != nil {
						return err
					}
				}
				return nil
			}))
			tx, err := s.WriteDB.BeginTx(b.Context(), nil)
			require.NoError(b, err)
			defer func() { require.NoError(b, tx.Rollback()) }()
			want := "report.pdf"
			if conflicts > 0 {
				want = fmt.Sprintf("report (%d).pdf", conflicts+1)
			}
			b.ReportAllocs()
			for b.Loop() {
				name, err := auditstore.NextFreeNameTx(b.Context(), tx, s.RootID(), "report.pdf")
				if err != nil || name != want {
					b.Fatalf("name=%q, want %q, err=%v", name, want, err)
				}
			}
		})
	}
}

// BenchmarkVersionDeletionLinkedRecords deletes a fixed number of documents or
// old versions while live documents hold a growing number of package, people,
// custodian, media, and page records. Synthetic rows are created outside the timer.
func BenchmarkVersionDeletionLinkedRecords(b *testing.B) {
	const removed = 50
	for _, documents := range []int{5000, 50000} {
		b.Run(fmt.Sprintf("documents=%d", documents), func(b *testing.B) {
			ctx := b.Context()
			s := storetest.New(b)
			seed := storetest.MustFile(b, s, s.RootID(), "seed.txt", storetest.FakeHash("a1"), 1, "text/plain")
			require.NoError(b, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
				if err := storetest.BulkBenchmarkFileVersionsTx(ctx, tx, seed, seed.ID, documents); err != nil {
					return err
				}
				return seedBenchmarkLinkedRecordsTx(ctx, tx, seed)
			}))
			b.Run("trash-empty", func(b *testing.B) {
				for b.Loop() {
					b.StopTimer()
					require.NoError(b, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
						for i := range removed {
							node, _, err := s.CreateFileTx(ctx, tx, s.RootID(), fmt.Sprintf("trash-%d.txt", i), storetest.FakeHash("b2"), 1, "text/plain")
							if err != nil {
								return err
							}
							if err := s.TrashNodeTx(ctx, tx, node, corestore.NowRFC3339(), false); err != nil {
								return err
							}
						}
						return nil
					}))
					b.StartTimer()
					result, err := s.TrashEmpty(ctx, 0, true)
					if err != nil || result.Deleted != removed {
						b.Fatalf("deleted=%d, want %d, err=%v", result.Deleted, removed, err)
					}
				}
			})
			b.Run("prune", func(b *testing.B) {
				node := storetest.MustFile(b, s, s.RootID(), "history.txt", storetest.FakeHash("c3"), 1, "text/plain")
				for b.Loop() {
					b.StopTimer()
					old := make([]string, removed)
					for i := range old {
						old[i] = node.CurrentVersionID
						node, _ = storetest.MustReplace(b, s, node.ID, node.Revision, storetest.FakeHash(fmt.Sprintf("%02x", i+1)), 1, "text/plain")
					}
					b.StartTimer()
					result, err := s.PruneContentVersions(ctx, node.ID, node.Revision, store.VersionPruneSelector{VersionIDs: old}, true)
					if err != nil || result.DeletedVersions != removed {
						b.Fatalf("deleted=%d, want %d, err=%v", result.DeletedVersions, removed, err)
					}
					node = result.Node
				}
			})
		})
	}
}

// seedBenchmarkLinkedRecordsTx gives every document except the seed six package
// labels, one import receipt, two people, and one custodian, and gives every
// tenth document a media input and a page job.
func seedBenchmarkLinkedRecordsTx(ctx context.Context, tx *sql.Tx, seed corestore.Node) error {
	const stamp = "2026-01-01T00:00:00Z"
	const documents = ` FROM content_versions v WHERE v.node_id>$1`
	for _, statement := range []string{
		`INSERT INTO packages(package_id,direction,package_name,party_label,profile_sha256,profile_json,mapping_sha256,mapping_json,
			manifest_sha256,manifest_blob_sha256,relation,state,created_at)
			SELECT 'package','received','Synthetic package','','',x'7b7d','',x'7b7d','','','original','complete',$2 WHERE $1>0`,
		`INSERT INTO package_labels(package_id,provenance,label_set,label,occurrence_id,content_version_id,page_number,page_state,endpoint)
			SELECT 'package','received','SET',printf('DOC%08d-%d',v.node_id,page.value),v.version_id,v.version_id,page.value,'known','page'
			FROM content_versions v CROSS JOIN json_each('[1,2,3,4,5,6]') page WHERE v.node_id>$1 AND $2<>''`,
		`INSERT INTO package_import_receipts(receipt_id,package_id,record_key,occurrence_id,content_version_id,state,receipt_json,recorded_at)
			SELECT v.version_id,'package',v.version_id,v.version_id,v.version_id,'committed',x'7b7d',$2` + documents,
		`WITH RECURSIVE seq(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM seq WHERE i<199)
			INSERT INTO persons(person_id,display_name,display_name_folded,origin,state,created_at,updated_at)
			SELECT printf('person-%d',i),'Synthetic person','synthetic person','operator','curated',$2,$2 FROM seq WHERE $1>0`,
		`INSERT INTO document_people(content_version_id,node_id,person_id,generation_id,role,actor_key,evidence_kind,evidence_id,
			confidence,basis,raw_label,claim_count,sensitive)
			SELECT v.version_id,v.node_id,printf('person-%d',(v.node_id+role.key)%200),'generation',role.value,'actor','header','evidence',
			'exact','header','Synthetic person',1,0
			FROM content_versions v CROSS JOIN json_each('["author","recipient"]') role WHERE v.node_id>$1 AND $2<>''`,
		`INSERT INTO custodian_assignments(assignment_id,scope_kind,node_id,content_version_id,raw_label,raw_label_folded,rank,basis,source_ref,recorded_at)
			SELECT v.version_id,'document',v.node_id,v.version_id,'Synthetic person','synthetic person','primary','operator','',$2` + documents,
		`INSERT INTO media_sources(source_id,kind,provider,origin_scope,identity_sha256,created_at)
			SELECT 'source','upload','synthetic','','identity',$2 WHERE $1>0`,
		`INSERT INTO media_occurrences(occurrence_id,source_id,caller_principal,caller_occurrence_ref,caller_revision,caller_filename,
			caller_person_ref,speaker_label,message_json,visible,first_seen_at)
			SELECT 'occurrence','source','synthetic','','','','','','{}',1,$2 WHERE $1>0`,
		`INSERT INTO media_input_artifacts(input_id,occurrence_id,source_id,content_version_id,kind,origin,provider,language,input_sha256,created_at)
			SELECT v.version_id,'occurrence','source',v.version_id,'caption','supplied','synthetic','en',v.blob_hash,$2` + documents + ` AND v.node_id%10=0`,
		`INSERT INTO page_render_jobs(id,node_id,version_id,request_sha256,request_json,state,results_json,failure_code,epoch,token,created_at,updated_at)
			SELECT v.version_id,v.node_id,v.version_id,v.version_id,x'7b7d','complete',x'5b5d','',1,'',$2,$2` + documents + ` AND v.node_id%10=0`,
	} {
		if _, err := tx.ExecContext(ctx, statement, seed.ID, stamp); err != nil {
			return fmt.Errorf("seeding linked records: %w", err)
		}
	}
	return nil
}
