package storetest

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func AddCollectionMembership(
	tb testing.TB, s *store.Store, run photostore.IngestRun, nodeID int64, originalPath string, supersedes *string,
) {
	tb.Helper()
	ctx := context.Background()
	require.NoError(tb, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if _, err := s.EnsureIngestRunTx(ctx, tx, run); err != nil {
			return err
		}
		fact := corestore.MetadataProvenance{
			Type: vaultrecord.MetadataProvenanceType, NodeID: nodeID, IngestID: run.ID(),
			OriginalPath: originalPath, Supersedes: supersedes,
		}
		identity, err := corestore.ProvenanceIdentity(fact)
		if err != nil {
			return err
		}
		fact.Identity = identity
		_, err = tx.ExecContext(tb.Context(), `INSERT INTO provenance(
			identity,node_id,ingest_id,original_path,original_mtime,supersedes
		) VALUES($1,$2,$3,$4,$5,$6)`, fact.Identity, fact.NodeID, fact.IngestID,
			fact.OriginalPath, fact.OriginalMTime, fact.Supersedes)
		return err
	}))
}
