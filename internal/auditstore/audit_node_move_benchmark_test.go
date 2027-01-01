package auditstore_test

import (
	"database/sql"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/storetest"
)

// BenchmarkAuditedMove measures a complete rename with retained trash elsewhere.
// Each case has nodes live files. Folder adds nodes inherited trash descendants;
// roots adds nodes/5 separately trashed files. Both are outside the moved subtree.
// Catalog creation and audit enrollment are outside the timer.
func BenchmarkAuditedMove(b *testing.B) {
	for _, nodes := range []int{1000, 10000, 100000} {
		for _, trash := range []string{"plain", "folder", "roots"} {
			b.Run(fmt.Sprintf("nodes=%d/trash=%s", nodes, trash), func(b *testing.B) {
				s := storetest.New(b)
				ctx := b.Context()
				projects, _, err := s.MkdirPath(ctx, "/Projects")
				require.NoError(b, err)
				work := storetest.MustDir(b, s, projects.ID, "Work")
				kept := storetest.MustDir(b, s, s.RootID(), "Kept")
				require.NoError(b, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
					for folder := range 100 {
						dir, err := s.MkdirTx(ctx, tx, s.RootID(), fmt.Sprintf("folder-%03d", folder), "2026-01-01T00:00:00.000000000Z")
						if err != nil {
							return err
						}
						for i := range nodes / 100 {
							if _, _, err := s.CreateFileTx(ctx, tx, dir.ID,
								fmt.Sprintf("file-%06d.txt", i), fmt.Sprintf("%064x", folder*nodes+i+1), 8, "text/plain"); err != nil {
								return err
							}
						}
					}
					if trash != "plain" {
						count := nodes
						if trash == "roots" {
							count = nodes / 5
						}
						for i := range count {
							file, _, err := s.CreateFileTx(ctx, tx, kept.ID, fmt.Sprintf("trash-%06d.txt", i), storetest.FakeHash("b2"), 8, "text/plain")
							if err != nil {
								return err
							}
							if trash == "roots" {
								if err := s.TrashNodeTx(ctx, tx, file, "2026-01-01T00:00:00.000000000Z", false); err != nil {
									return err
								}
							}
						}
						if trash == "folder" {
							return s.TrashNodeTx(ctx, tx, kept, "2026-01-01T00:00:00.000000000Z", false)
						}
					}
					return nil
				}))
				plan, err := s.PreviewInitialAudit(ctx, s.RootID(), "cli", nil)
				require.NoError(b, err)
				_, err = s.EnableInitialAudit(ctx, plan)
				require.NoError(b, err)
				name := "Renamed"
				b.ReportAllocs()
				for b.Loop() {
					moved, path, err := s.Move(ctx, work.ID, projects.ID, name, corestore.UnconditionalRev)
					if err != nil || moved.ID != work.ID || path != "/Projects/"+name {
						b.Fatalf("unexpected move: node=%d path=%q err=%v", moved.ID, path, err)
					}
					if name == "Renamed" {
						name = "Work"
					} else {
						name = "Renamed"
					}
				}
			})
		}
	}
}
