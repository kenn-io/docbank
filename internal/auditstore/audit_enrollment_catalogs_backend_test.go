package auditstore_test

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

// Enrollment must validate retained catalogs even when their documents are
// outside the new scope. Use native publications so nested readers see real rows.
func checkAuditEnrollmentCatalogsPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	for name, seed := range storetest.RetainedMetadataCatalogSeeds() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			setup, owner, login := storetest.NewTemplateDatabase(t)
			source := seed(t)
			target := storetest.MustDir(t, source, source.RootID(), "Audited")
			destination := storetest.OpenPostgresStore(t, owner, login)
			destination.Vault = source.Vault
			_, err := setup.ExecContext(t.Context(), `UPDATE documents.vault_metadata SET vault_uid=$1`, source.Vault)
			require.NoError(t, err)
			storetest.CopyStoreCatalogFixture(t, source, setup, storetest.PostgresEnrollmentCatalogs)
			plan, err := destination.PreviewInitialAudit(t.Context(), target.ID, "cli", nil)
			require.NoError(t, err)
			want, err := source.EnableInitialAudit(t.Context(), plan)
			require.NoError(t, err)
			got, err := destination.EnableInitialAudit(t.Context(), plan)
			require.NoError(t, err)
			require.Equal(t, want, got)
			wantRecords, err := audithistory.LoadInitialAuditRecords(t.Context(), source.DB)
			require.NoError(t, err)
			records, err := audithistory.LoadInitialAuditRecords(t.Context(), destination.DB)
			require.NoError(t, err)
			require.Len(t, records, len(wantRecords))
			for kind, group := range wantRecords {
				require.ElementsMatch(t, group, records[kind], kind)
			}
		})
	}
}

func checkAuditEnrollmentFreshPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	_, owner, login := storetest.NewTemplateDatabase(t)
	s := storetest.OpenPostgresStore(t, owner, login)
	plan, err := s.PreviewInitialAudit(t.Context(), s.RootID(), "cli", nil)
	require.NoError(t, err)
	status, err := s.EnableInitialAudit(t.Context(), plan)
	require.NoError(t, err)
	require.Len(t, status.Scopes, 1)
	_, err = s.EnableInitialAudit(t.Context(), plan)
	require.ErrorIs(t, err, corestore.ErrAuditAlreadyEnabled)
}

func checkAuditEnrollmentChangedPreviewPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	setup, owner, login := storetest.NewTemplateDatabase(t)
	destination := storetest.OpenPostgresStore(t, owner, login)
	source := storetest.New(t)
	source.Vault = destination.Vault
	_, err := source.WriteDB.ExecContext(t.Context(), `UPDATE vault_metadata SET vault_uid=$1`, source.Vault)
	require.NoError(t, err)
	first := storetest.MustDir(t, source, source.RootID(), "First")
	second := storetest.MustDir(t, source, source.RootID(), "Second")
	storetest.CopyStoreCatalogFixture(t, source, setup, storetest.PostgresEnrollmentCatalogs)
	for _, target := range []corestore.Node{first, second} {
		plan, err := destination.PreviewInitialAudit(t.Context(), target.ID, "cli", nil)
		require.NoError(t, err)
		// A real directory write changes the frozen topology and allocation head.
		storetest.MustDir(t, source, first.ID, "Created after "+target.Name)
		storetest.CopyStoreCatalogFixture(t, source, setup, storetest.PostgresEnrollmentCatalogs)
		before, err := destination.AuditStatus(t.Context(), nil)
		require.NoError(t, err)
		_, err = destination.EnableInitialAudit(t.Context(), plan)
		require.ErrorIs(t, err, corestore.ErrAuditPreviewStale)
		status, err := destination.AuditStatus(t.Context(), nil)
		require.NoError(t, err)
		require.Equal(t, before, status)
		plan, err = destination.PreviewInitialAudit(t.Context(), target.ID, "cli", nil)
		require.NoError(t, err)
		want, err := source.EnableInitialAudit(t.Context(), plan)
		require.NoError(t, err)
		got, err := destination.EnableInitialAudit(t.Context(), plan)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
}

func checkAuditEnrollmentPhotoReceiptPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	setup, owner, login := storetest.NewTemplateDatabase(t)
	destination := storetest.OpenPostgresStore(t, owner, login)
	source := storetest.New(t)
	source.Vault = destination.Vault
	_, err := source.WriteDB.ExecContext(t.Context(), `UPDATE vault_metadata SET vault_uid=$1`, source.Vault)
	require.NoError(t, err)
	asset := storetest.AlbumAsset(t, source, "photo.jpg")
	receipt, err := storetest.EditPhotoAuthored(t.Context(), source, []photostore.PhotoAuthoredTarget{{FileID: asset.Files[0].ID, Revision: 1, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(3)}}})
	require.NoError(t, err)
	target := storetest.MustDir(t, source, source.RootID(), "Audited")
	storetest.CopyStoreCatalogFixture(t, source, setup, storetest.PostgresEnrollmentCatalogs)
	plan, err := destination.PreviewInitialAudit(t.Context(), target.ID, "cli", nil)
	require.NoError(t, err)
	// Keep canonical receipt fields consistent, but refer to a different node.
	receipt.Before[0].NodeID = target.ID
	receipt.After[0].NodeID = target.ID
	beforeJSON, err := json.Marshal(receipt.Before, json.Deterministic(true))
	require.NoError(t, err)
	afterJSON, err := json.Marshal(receipt.AfterState(), json.Deterministic(true))
	require.NoError(t, err)
	lookup, err := photostore.PhotoReceiptQueryJSON("authored", string(afterJSON))
	require.NoError(t, err)
	_, err = setup.ExecContext(t.Context(), `UPDATE documents.photo_change_receipts
 SET before_json=$1,after_json=$2,query_json=$3 WHERE receipt_id=$4`, string(beforeJSON), string(afterJSON), lookup, receipt.ReceiptID)
	require.NoError(t, err)

	_, err = destination.EnableInitialAudit(t.Context(), plan)
	require.ErrorContains(t, err, "authored receipts reference missing or different file nodes")
	counts, err := audithistory.AuditAuthorityCounts(t.Context(), destination.DB)
	require.NoError(t, err)
	require.Equal(t, [5]int64{}, counts)
}
