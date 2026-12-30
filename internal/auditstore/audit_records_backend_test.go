package auditstore_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func auditRecordFixture(t *testing.T) map[string][]audithistory.StoredAuditRecord {
	t.Helper()
	ctx := t.Context()
	source := storetest.New(t)
	storetest.SeedInitialAuditAuthority(t, source, source.RootID())
	require.NoError(t, source.ValidateMetadata(ctx))
	records, err := audithistory.LoadInitialAuditRecords(ctx, source.DB)
	require.NoError(t, err)
	return records
}

func checkAuditRecordsPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	destination := storetest.NewPostgresQueryStore(t)
	ctx := t.Context()
	records := auditRecordFixture(t)

	t.Run("canonical records and indexes", func(t *testing.T) {
		tx, err := destination.WriteDB.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		for kind, group := range records {
			if kind == audithistory.AuditEventField {
				continue
			}
			for _, record := range group {
				require.NoError(t, auditstore.InsertAuditRecord(ctx, tx, record.Record))
			}
		}
		// The loader checks every stored index against its
		// canonical record, including absent fields and exact integer values.
		stored, err := audithistory.LoadInitialAuditRecords(ctx, tx)
		require.NoError(t, err)
		require.Equal(t, records, stored)
		require.Equal(t, int64(0), *stored["event"][0].Index.EventOrdinal)
		require.Equal(t, int64(1), *stored["canonical_mutation"][0].Index.OperationSequence)
		require.Equal(t, int64(1), *stored["scope_chain_entry"][0].Index.EntryCount)
		// A complete audit operation must also publish authority and membership
		// projections. Roll back this record-only transaction instead of
		// committing an incomplete vault as a fixture.
		require.NoError(t, tx.Rollback())
	})
}

func TestAuditRecordValidationSQLite(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	destination := storetest.New(t)
	records := auditRecordFixture(t)
	event := records["event"][0].Record
	nested, err := audithistory.AuditNestedField(event, audithistory.AuditEventField)
	require.NoError(t, err)
	invalidNode := mustReplaceAuditRecordField(t, nested, vaultrecord.MetadataNodeIDField, audit.Unsigned(0))
	for _, tc := range []struct {
		name   string
		record audit.Record
		want   string
	}{
		{"zero mutation sequence", mustReplaceAuditRecordField(t, records["canonical_mutation"][0].Record, "operation_sequence", audit.Unsigned(0)), "must be positive"},
		{"zero allocation sequence", mustReplaceAuditRecordField(t, records["allocation_entry"][0].Record, "operation_sequence", audit.Unsigned(0)), "must be positive"},
		{"zero scope count", mustReplaceAuditRecordField(t, records["scope_chain_entry"][0].Record, "entry_count", audit.Unsigned(0)), "must be positive"},
		{"zero event node", mustReplaceAuditRecordField(t, event, audithistory.AuditEventField, audit.Nested(invalidNode)), "must be positive"},
		{"overflow sequence", mustReplaceAuditRecordField(t, records["canonical_mutation"][0].Record, "operation_sequence", audit.Unsigned(math.MaxInt64+1)), "exceeds storage integer range"},
		{"nested kind", audit.Record{Kind: auditstore.AuditEventIdentityKind, Fields: []audit.Field{
			{Name: audithistory.AuditOperationIDField, Value: mustAuditUUID(t, storetest.TestAuditOperationID)},
			{Name: audithistory.AuditEventOrdinalField, Value: audit.Unsigned(0)},
		}}, "record kind"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Keep the wrapper and digest valid so only the storage-domain
			// rule can reject the record before SQL, in both entry paths.
			raw, err := audit.MarshalJSONRecord(tc.record)
			require.NoError(t, err)
			value := audithistory.MetadataAuditRecord{Type: vaultrecord.MetadataAuditRecordType,
				Digest: mustAuditRecordDigest(t, tc.record), Record: raw}
			tx, err := destination.WriteDB.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback() }()
			require.ErrorContains(t, auditstore.InsertAuditRecord(ctx, tx, tc.record), tc.want)
			require.ErrorContains(t, auditstore.ImportAuditRecord(ctx, tx, value, false), tc.want)
			var count int
			require.NoError(t, tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_records`).Scan(&count))
			require.Zero(t, count)
		})
	}
}
