package store_test

import (
	"bytes"
	"database/sql"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/storetest"
)

func TestBackupCaptureFollowsBlobRootReferences(t *testing.T) { //nolint:paralleltest // swaps the package-level BlobRootReferences
	s := storetest.New(t)
	ctx := t.Context()
	probe := storetest.FakeHash("267")
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		return s.EnsureBlobTx(t.Context(), tx, probe, 7)
	}))

	canonical, _, err := document.MarshalSourceMetadataV1(document.SourceMetadataV1{
		ContractVersion: document.SourceMetadataContractV1,
	})
	require.NoError(t, err)
	_, err = s.PublishSourceMetadata(ctx, probe, storetest.FakeHash("f1"), canonical)
	require.NoError(t, err)
	_, err = s.PublishSourceMetadata(ctx, probe, storetest.FakeHash("f2"), canonical)
	require.NoError(t, err)

	originalRoots := corestore.BlobRootReferences
	corestore.BlobRootReferences = append([]corestore.BlobReference{{
		Table: "source_metadata_generations", Column: "source_sha256",
	}}, originalRoots...)
	t.Cleanup(func() { corestore.BlobRootReferences = originalRoots })

	unreachable, err := s.UnreachableBlobs(ctx)
	require.NoError(t, err)
	assert.NotContains(t, storetest.BlobHashes(unreachable), probe,
		"the synthetic sixth root must keep its blob reachable")

	var exported bytes.Buffer
	snapshot, err := s.BeginMetadataSnapshot(ctx)
	require.NoError(t, err)
	require.NoError(t, snapshot.ExportBackup(ctx, &exported))
	require.NoError(t, snapshot.Close())

	blobRecord := `"type":"blob","hash":"` + probe + `"`
	assert.Equal(t, 1, strings.Count(exported.String(), blobRecord),
		"duplicate root rows must produce one exported blob record")
}
