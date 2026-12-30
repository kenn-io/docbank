package auditstore_test

import (
	"go.kenn.io/docbank/internal/storetest"
	"testing"
)

// backendSuites is the executable evidence inventory of this area, not a
// production capability switch. Each scenario runs once on each selected
// backend. Backend-specific cases keep their own fixtures; a copied catalog
// never qualifies its producer.
var backendSuites = []storetest.BackendSuite{
	{Name: "audit", Postgres: "native operations", Scope: "Canonical records, status, history, head advancement and transactional node allocation.", Scenarios: []storetest.BackendScenario{
		{Name: "AuditTrashOriginMove", SQLite: func(t *testing.T) {
			t.Helper()
			checkAuditTrashOriginMove(t, storetest.New)
		}, Postgres: func(t *testing.T) {
			t.Helper()
			checkAuditTrashOriginMove(t, storetest.NewPostgresQueryStore)
		}},
		{Name: "AuditHistory", SQLite: nil, Postgres: checkAuditHistoryPostgres},
		{Name: "AuditHistorySnapshot", SQLite: nil, Postgres: checkAuditHistorySnapshotPostgres},
		{Name: "AuditRecords", SQLite: nil, Postgres: checkAuditRecordsPostgres},
		{Name: "AuditStatus", SQLite: nil, Postgres: checkAuditStatusPostgres},
		{Name: "AuditStatusSnapshot", SQLite: nil, Postgres: checkAuditStatusSnapshotPostgres},
		{Name: "NodeAllocationAfterDelete", SQLite: nil, Postgres: checkNodeAllocationAfterDeletePostgres},
		{Name: "AuditAuthorityAfterRollback", SQLite: nil, Postgres: checkAuditAuthorityAfterRollbackPostgres},
		{Name: "AuditAdvancement", SQLite: nil, Postgres: checkAuditAdvancementPostgres},
	}},
	{Name: "enrollment", Postgres: "native operations", Scope: "Native initial/additional enrollment; copied retained catalogs qualify validation, not their producers.", Scenarios: []storetest.BackendScenario{
		{Name: "AuditEnrollmentPhotos", SQLite: nil, Postgres: checkAuditEnrollmentPhotosPostgres},
		{Name: "AuditEnrollmentCatalogs", SQLite: nil, Postgres: checkAuditEnrollmentCatalogsPostgres},
		{Name: "AuditEnrollmentFresh", SQLite: nil, Postgres: checkAuditEnrollmentFreshPostgres},
		{Name: "AuditEnrollmentChangedPreview", SQLite: nil, Postgres: checkAuditEnrollmentChangedPreviewPostgres},
		{Name: "AuditEnrollmentPhotoReceipt", SQLite: nil, Postgres: checkAuditEnrollmentPhotoReceiptPostgres},
	}},
}

func TestBackendContractsSQLite(t *testing.T) {
	t.Parallel()
	storetest.RunBackendContracts(t, backendSuites, false)
}

func TestBackendContractsPostgres(t *testing.T) {
	t.Parallel()
	storetest.RunBackendContracts(t, backendSuites, true)
}
