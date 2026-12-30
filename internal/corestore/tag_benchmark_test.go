package corestore_test

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"uuid"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

// BenchmarkNodeTags measures a node's tag pages as its assignments grow.
// Each tag has 100 members; synthetic catalog creation is outside the timer.
func BenchmarkNodeTags(b *testing.B) {
	for _, definitions := range []int{1, 100, 1000} {
		b.Run(fmt.Sprintf("tags=%d", definitions), func(b *testing.B) {
			s, err := store.Open(b.Context(), filepath.Join(b.TempDir(), "docbank.db"))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, s.Close()) })
			ctx := b.Context()
			var selected int64
			require.NoError(b, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
				nodes := make([]int64, 100)
				for i := range nodes {
					node, _, err := s.CreateFileTx(ctx, tx, s.RootID(),
						fmt.Sprintf("file-%04d.bin", i), fmt.Sprintf("%064x", i+1),
						128, "application/octet-stream")
					if err != nil {
						return err
					}
					nodes[i] = node.ID
				}
				selected = nodes[0]
				for i := range definitions {
					// Permute IDs so membership-index order differs from name order.
					id := fmt.Sprintf("%08x-1111-4111-8111-111111111111", (i*7919)%definitions+1)
					if _, err := tx.ExecContext(ctx, `INSERT INTO tags(id,name,assignment_count) VALUES(?,?,100)`,
						id, fmt.Sprintf("tag-%04d", i)); err != nil {
						return err
					}
					for _, nodeID := range nodes {
						if _, err := tx.ExecContext(ctx,
							`INSERT INTO node_tags(node_id,tag_id) VALUES(?,?)`, nodeID, id,
						); err != nil {
							return err
						}
					}
				}
				return nil
			}))
			for _, limit := range slices.Compact([]int{min(definitions, 50), min(definitions, 100), definitions}) {
				for _, offset := range slices.Compact([]int{0, definitions - limit}) {
					b.Run(fmt.Sprintf("limit=%d/offset=%d", limit, offset), func(b *testing.B) {
						first, last := fmt.Sprintf("tag-%04d", offset), fmt.Sprintf("tag-%04d", offset+limit-1)
						b.ReportAllocs()
						for b.Loop() {
							page, total, err := s.NodeTags(ctx, selected, limit, offset)
							if err != nil || total != definitions || len(page) != limit {
								b.Fatalf("tags=%d total=%d err=%v", len(page), total, err)
							}
							if page[0].Name != first || page[len(page)-1].Name != last || page[0].AssignmentCount != 100 {
								b.Fatal("unexpected node tag page")
							}
						}
					})
				}
			}
		})
	}
}

// BenchmarkTags measures listing definitions as assignments outside the page grow.
func BenchmarkTags(b *testing.B) {
	for _, definitions := range []int{100, 1000} {
		b.Run(fmt.Sprintf("tags=%d", definitions), func(b *testing.B) {
			s, err := store.Open(b.Context(), filepath.Join(b.TempDir(), "docbank.db"))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, s.Close()) })
			tags := make([]vaultrecord.Tag, definitions)
			for i := range tags {
				tags[i] = storetest.MustTag(b, s, fmt.Sprintf("tag-%04d", i))
			}
			require.NoError(b, s.WithStorageTx(b.Context(), func(tx *sql.Tx) error {
				nodes := make([]int64, 100)
				for i := range nodes {
					node, _, err := s.CreateFileTx(b.Context(), tx, s.RootID(),
						fmt.Sprintf("file-%04d.bin", i), fmt.Sprintf("%064x", i+1),
						128, "application/octet-stream")
					if err != nil {
						return err
					}
					nodes[i] = node.ID
				}
				for _, tag := range tags {
					for _, nodeID := range nodes {
						if _, err := tx.ExecContext(b.Context(),
							`INSERT INTO node_tags(node_id,tag_id) VALUES(?,?)`, nodeID, tag.ID,
						); err != nil {
							return err
						}
					}
				}
				_, err := tx.ExecContext(b.Context(), `UPDATE tags SET assignment_count=100`)
				return err
			}))
			for _, offset := range []int{0, definitions - 50} {
				b.Run(fmt.Sprintf("offset=%d", offset), func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						page, total, err := s.Tags(b.Context(), 50, offset)
						require.NoError(b, err)
						require.Equal(b, definitions, total)
						require.Len(b, page, 50)
						require.Equal(b, fmt.Sprintf("tag-%04d", offset), page[0].Name)
						require.Equal(b, fmt.Sprintf("tag-%04d", offset+49), page[49].Name)
						require.Equal(b, 100, page[0].AssignmentCount)
					}
				})
			}
		})
	}
}

// BenchmarkTaggedNodes measures tag lookups, filtered searches, and bounded node
// pages as the catalog grows. Creation and assignments are excluded from timing.
func BenchmarkTaggedNodes(b *testing.B) {
	for _, files := range []int{0, 100, 10000, 100000} {
		b.Run(fmt.Sprintf("files=%d", files), func(b *testing.B) {
			s, err := store.Open(b.Context(), filepath.Join(b.TempDir(), "docbank.db"))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, s.Close()) })
			tag := storetest.MustTag(b, s, "records")
			var selected corestore.Node
			require.NoError(b, s.WithStorageTx(b.Context(), func(tx *sql.Tx) error {
				for i := range files {
					node, _, err := s.CreateFileTx(b.Context(), tx, s.RootID(),
						fmt.Sprintf("file-%06d.bin", i), fmt.Sprintf("%064x", i+1),
						128, "application/octet-stream")
					if err != nil {
						return err
					}
					if i == 0 {
						selected = node
					}
					if _, err := tx.ExecContext(b.Context(),
						`INSERT INTO node_tags(node_id,tag_id) VALUES(?,?)`, node.ID, tag.ID,
					); err != nil {
						return err
					}
				}
				_, err := tx.ExecContext(b.Context(), `UPDATE tags SET assignment_count=? WHERE id=?`, files, tag.ID)
				return err
			}))
			for _, mode := range []string{"lookup_id", "lookup_name", "assign_noop", "batch_noop"} {
				if (mode == "assign_noop" || mode == "batch_noop") && files == 0 {
					continue
				}
				b.Run(mode, func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						var got vaultrecord.Tag
						var err error
						switch mode {
						case "lookup_id":
							got, err = s.TagByID(b.Context(), tag.ID)
						case "lookup_name":
							got, err = s.TagByName(b.Context(), tag.Name)
						case "assign_noop":
							var change corestore.TagAssignmentChange
							change, err = s.AssignTag(b.Context(), tag.ID, selected.ID, selected.Revision)
							if change.Changed {
								b.Fatal("changed existing assignment")
							}
							got = change.Tag
						case "batch_noop":
							var receipt corestore.BatchTagReceiptV1
							receipt, err = s.BatchTags(b.Context(), corestore.BatchTagRequest{
								OperationID: uuid.New().String(), TagID: tag.ID, Assign: true,
								Nodes: []corestore.BatchTagTarget{{NodeID: selected.ID, Revision: selected.Revision}},
							})
							if err == nil && receipt.Nodes[0].Changed {
								b.Fatal("changed existing assignment")
							}
							got = vaultrecord.Tag{ID: receipt.TagID, AssignmentCount: receipt.AssignmentCount}
						}
						if err != nil || got.ID != tag.ID || got.AssignmentCount != files {
							b.Fatalf("tag=%+v err=%v", got, err)
						}
					}
				})
			}
			opts := querystore.SearchOptions{TagID: tag.ID}
			b.Run("search_validate", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					got, err := s.NormalizeSearchOptions(b.Context(), opts)
					if err != nil || got.TagID != tag.ID {
						b.Fatalf("options=%+v err=%v", got, err)
					}
				}
			})
			sparseTag := storetest.MustTag(b, s, "one-record")
			if files != 0 {
				storetest.MustExec(b, s.DB, `INSERT INTO node_tags(node_id,tag_id) VALUES(?,?)`, selected.ID, sparseTag.ID)
				storetest.MustExec(b, s.DB, `UPDATE tags SET assignment_count=1 WHERE id=?`, sparseTag.ID)
			}
			for _, scope := range []struct {
				name, tagID string
				members     int
			}{
				{"all", tag.ID, files},
				{"one", sparseTag.ID, min(files, 1)},
			} {
				for _, query := range []string{"file-000000", "file", ""} {
					want := scope.members
					if query == "file-000000" {
						want = min(want, 1)
					}
					b.Run(fmt.Sprintf("search/members=%s/query=%s", scope.name, query), func(b *testing.B) {
						b.ReportAllocs()
						for b.Loop() {
							hits, truncated, err := s.SearchPageWithOptions(b.Context(), query, 50,
								querystore.SearchOptions{TagID: scope.tagID})
							if err != nil || truncated != (want > 50) || len(hits) != min(want, 50) {
								b.Fatalf("hits=%d truncated=%t err=%v", len(hits), truncated, err)
							}
							if want == 1 && (hits[0].Node.ID != selected.ID || hits[0].Path != "/file-000000.bin") {
								b.Fatalf("unexpected hit: %+v", hits[0])
							}
						}
					})
				}
			}

			if files == 0 {
				return
			}
			for _, liveOnly := range []bool{false, true} {
				for _, offset := range []int{0, files - 50} {
					b.Run(fmt.Sprintf("live=%t/offset=%d", liveOnly, offset), func(b *testing.B) {
						b.ReportAllocs()
						for b.Loop() {
							nodes, total, omitted, err := s.TaggedNodesPage(b.Context(), tag.ID, 50, offset, liveOnly)
							require.NoError(b, err)
							require.Equal(b, files, total)
							require.Zero(b, omitted)
							require.Len(b, nodes, 50)
							require.Equal(b, fmt.Sprintf("/file-%06d.bin", offset), nodes[0].Path)
							require.Equal(b, fmt.Sprintf("/file-%06d.bin", offset+49), nodes[49].Path)
						}
					})
				}
			}
		})
	}
}

// BenchmarkTaggedNodesDenseMemo measures the count on a dense tag before and
// after a snapshot can reuse it. Catalog creation is outside the timer.
func BenchmarkTaggedNodesDenseMemo(b *testing.B) {
	for _, largeTrash := range []bool{false, true} {
		b.Run(fmt.Sprintf("large_trash=%t", largeTrash), func(b *testing.B) {
			s, err := store.Open(b.Context(), filepath.Join(b.TempDir(), "docbank.db"))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, s.Close()) })
			tag := storetest.MustTag(b, s, "dense")
			live, omitted := 500000, 0
			if largeTrash {
				live, omitted = 200000, 300000
			}
			err = s.WithStorageTx(b.Context(), func(tx *sql.Tx) error {
				hash := fmt.Sprintf("%064x", 1)
				if _, err := tx.ExecContext(b.Context(), `INSERT INTO blobs(hash,size,created_at) VALUES($1,128,'2026-01-01T00:00:00Z')`, hash); err != nil {
					return err
				}
				_, err := tx.ExecContext(b.Context(), `WITH RECURSIVE seq(i) AS (
					SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<1000000
				) INSERT INTO nodes(id,parent_id,name,kind,current_version_id,created_at,modified_at,trashed_at,trash_parent,trash_name)
				SELECT i+1,$1,printf('node-%d',i),'file',printf('%08x-0000-4000-8000-%012x',i,i),'2026-01-01T00:00:00Z','2026-01-01T00:00:00Z',
					CASE WHEN i>995000 OR ($2 AND (i<=300000 OR (i>500000 AND i<=750000))) THEN '2026-02-01T00:00:00Z' END,
					CASE WHEN i>995000 OR ($2 AND (i<=300000 OR (i>500000 AND i<=750000))) THEN $1 END,
					CASE WHEN i>995000 OR ($2 AND (i<=300000 OR (i>500000 AND i<=750000))) THEN printf('node-%d',i) END FROM seq`, s.RootID(), largeTrash)
				if err != nil {
					return err
				}
				if _, err = tx.ExecContext(b.Context(), `WITH RECURSIVE seq(i) AS (
					SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<1000000
				) INSERT INTO content_versions(version_id,node_id,blob_hash,size,mime_type,recorded_at,node_revision,introduced_operation_id,transition_kind)
				SELECT printf('%08x-0000-4000-8000-%012x',i,i),i+1,$1,128,'application/octet-stream',
					'2026-01-01T00:00:00Z',1,printf('%08x-0000-4000-8000-%012x',i,i),'content_create' FROM seq`, hash); err != nil {
					return err
				}
				if _, err = tx.ExecContext(b.Context(), `INSERT INTO node_tags(node_id,tag_id) SELECT id,$1 FROM nodes WHERE id BETWEEN 2 AND 500001`, tag.ID); err != nil {
					return err
				}
				_, err = tx.ExecContext(b.Context(), `UPDATE tags SET assignment_count=500000 WHERE id=$1`, tag.ID)
				return err
			})
			require.NoError(b, err)
			for _, mode := range []string{"cold", "warm", "after_processing", "after_processing_middle", "after_processing_last", "after_write", "concurrent_write"} {
				b.Run(mode, func(b *testing.B) {
					var writes int
					for b.Loop() {
						b.StopTimer()
						var writerDone chan error
						switch mode {
						case "cold":
							s.TagTrashMemoMu.Lock()
							clear(s.TagTrashMemos)
							s.TagTrashMemoMu.Unlock()
						case "warm":
							_, _, _, err = s.LiveTaggedNodes(b.Context(), tag.ID, 50, 0)
							require.NoError(b, err)
						case "after_processing", "after_processing_middle", "after_processing_last":
							_, _, _, err = s.LiveTaggedNodes(b.Context(), tag.ID, 50, 0)
							require.NoError(b, err)
							err = s.WithStorageTx(b.Context(), func(tx *sql.Tx) error {
								return corestore.RecordProcessedTx(b.Context(), tx, fmt.Sprintf("%08x-0000-4000-8000-%012x", 400000, 400000), "")
							})
							require.NoError(b, err)
						case "after_write":
							writes++
							storetest.MustDir(b, s, s.RootID(), fmt.Sprintf("write-%d", writes))
						case "concurrent_write":
							writes++
							writerDone = make(chan error, 1)
							name := fmt.Sprintf("concurrent-%d", writes)
							go func() {
								_, writeErr := s.Mkdir(b.Context(), s.RootID(), name)
								writerDone <- writeErr
							}()
						}
						b.StartTimer()
						offset := 0
						switch mode {
						case "after_processing_middle":
							offset = live / 2
						case "after_processing_last":
							offset = live - 50
						}
						nodes, gotLive, gotOmitted, err := s.LiveTaggedNodes(b.Context(), tag.ID, 50, offset)
						require.NoError(b, err)
						require.Equal(b, live, gotLive)
						require.Equal(b, omitted, gotOmitted)
						require.Len(b, nodes, 50)
						if writerDone != nil {
							b.StopTimer()
							require.NoError(b, <-writerDone)
							b.StartTimer()
						}
					}
				})
			}
		})
	}
}
