package storetest

import (
	"database/sql"
	"fmt"
	"testing"
	"uuid"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/store"
)

func InsertProcessingFenceFiles(t *testing.T, s *store.Store, count int) []string {
	t.Helper()
	ids := make([]string, count)
	err := s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		for i := range count {
			ids[i] = uuid.New().String()
			hash := FakeHash(fmt.Sprintf("processing-fence-%d", i))
			if _, err := tx.ExecContext(t.Context(),
				`INSERT INTO blobs(hash,size,created_at) VALUES(?,1,'2026-08-28T00:00:00.000000000Z')`, hash); err != nil {
				return err
			}
			result, err := tx.ExecContext(t.Context(), `INSERT INTO nodes(
				parent_id,name,kind,current_version_id,created_at,modified_at
			) VALUES(?,?,'file',?,'2026-08-28T00:00:00.000000000Z','2026-08-28T00:00:00.000000000Z')`,
				s.RootID(), fmt.Sprintf("f-%04d", i), ids[i])
			if err != nil {
				return err
			}
			nodeID, err := result.LastInsertId()
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(t.Context(), `INSERT INTO content_versions(
				version_id,node_id,blob_hash,size,mime_type,recorded_at,node_revision,
				introduced_operation_id,transition_kind
			) VALUES(?,?,?,1,'text/plain','2026-08-28T00:00:00.000000000Z',1,?,'content_create')`,
				ids[i], nodeID, hash, uuid.New().String()); err != nil {
				return err
			}
		}
		return nil
	})
	require.NoError(t, err)
	return ids
}
