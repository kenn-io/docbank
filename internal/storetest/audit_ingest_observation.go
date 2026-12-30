package storetest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func BindingForIngest(t *testing.T, s *store.Store, versionID, ingestID string) vaultrecord.ProvenanceVersionBinding {
	t.Helper()
	var binding vaultrecord.ProvenanceVersionBinding
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT b.provenance_identity,b.content_version_id,
		b.observed_at,b.basis_ref FROM provenance_version_bindings b
		JOIN provenance p ON p.identity=b.provenance_identity
		WHERE b.content_version_id=? AND p.ingest_id=?`, versionID, ingestID).Scan(
		&binding.ProvenanceIdentity, &binding.ContentVersionID,
		&binding.ObservedAt, &binding.BasisRef,
	))
	return binding
}
