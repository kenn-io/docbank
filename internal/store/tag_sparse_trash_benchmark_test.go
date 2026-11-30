package store

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func BenchmarkTaggedNodesSparseUnrelatedTrash(b *testing.B) {
	for _, unrelated := range []int{0, 100000} {
		b.Run(fmt.Sprintf("unrelated=%d", unrelated), func(b *testing.B) {
			s, err := Open(b.Context(), filepath.Join(b.TempDir(), "docbank.db"))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, s.Close()) })
			tag, err := s.CreateTag(b.Context(), "sparse")
			require.NoError(b, err)
			for _, name := range []string{"live", "trashed"} {
				node, err := s.Mkdir(b.Context(), s.RootID(), name)
				require.NoError(b, err)
				change, err := s.AssignTag(b.Context(), tag.ID, node.ID, node.Revision)
				require.NoError(b, err)
				if name == "trashed" {
					_, _, err = s.Trash(b.Context(), node.ID, change.Node.Revision)
					require.NoError(b, err)
				}
			}
			if unrelated > 0 {
				err = s.withStorageTx(b.Context(), func(tx *sql.Tx) error {
					_, err := tx.ExecContext(b.Context(), `WITH RECURSIVE seq(i) AS (
						SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<$1
					) INSERT INTO nodes(parent_id,name,kind,created_at,modified_at,trashed_at,trash_parent,trash_name)
					SELECT $2,printf('other-%d',i),'dir','2026-01-01T00:00:00Z',
						'2026-01-01T00:00:00Z','2026-01-01T00:00:00Z',$2,printf('other-%d',i) FROM seq`, unrelated, s.RootID())
					return err
				})
				require.NoError(b, err)
			}
			for _, liveOnly := range []bool{false, true} {
				b.Run(fmt.Sprintf("live=%t", liveOnly), func(b *testing.B) {
					for b.Loop() {
						nodes, total, omitted, err := s.taggedNodes(b.Context(), tag.ID, 50, 0, liveOnly)
						require.NoError(b, err)
						if liveOnly {
							require.Equal(b, 1, total)
							require.Equal(b, 1, omitted)
							require.Len(b, nodes, 1)
						} else {
							require.Equal(b, 2, total)
							require.Zero(b, omitted)
							require.Len(b, nodes, 2)
						}
					}
				})
			}
		})
	}
}
