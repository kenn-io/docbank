package auditstore_test

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/storetest"
)

func checkAuditAdvancementPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	source, destination, publish, _, child, _ := newAuditHistoryPostgresFixture(t)
	publish()
	ctx := t.Context()
	before, err := destination.AuditStatus(ctx, &child.ID)
	require.NoError(t, err)
	original, err := audithistory.LoadInitialAuditRecords(ctx, destination.DB)
	require.NoError(t, err)
	known := make(map[string]bool)
	for _, group := range original {
		for _, record := range group {
			known[record.Digest] = true
		}
	}
	moved := storetest.MustMove(t, source, child.ID, *child.ParentID, "advanced", child.Revision)
	require.NoError(t, source.ValidateMetadata(ctx))
	want, err := source.AuditStatus(ctx, &child.ID)
	require.NoError(t, err)
	records, err := audithistory.LoadInitialAuditRecords(ctx, source.DB)
	require.NoError(t, err)
	var mutation, allocation audithistory.StoredAuditRecord
	var pending []audit.Record
	for _, group := range records {
		for _, record := range group {
			if known[record.Digest] {
				continue
			}
			switch record.Record.Kind {
			case audithistory.AuditEventField, "scope_chain_entry": // Mutation insertion and scope advancement supply these.
				continue
			case "allocation_entry":
				allocation = record
				continue
			case "canonical_mutation":
				mutation = record
			}
			pending = append(pending, record.Record)
		}
	}
	require.NotNil(t, mutation.Index.OperationSequence)
	require.NotNil(t, mutation.Index.OperationID)
	mutationHash, err := audit.DigestHex(mutation.Digest)
	require.NoError(t, err)
	parent := storetest.MustNode(t, source, *child.ParentID)

	// Supply the native rename's resulting node projections. Complete PostgreSQL
	// move operations still need the remaining catalogs and their maintenance.
	discard := errors.New("discard audit advancement")
	for _, commit := range []bool{false, true} {
		err := destination.WithStorageTx(ctx, func(tx *sql.Tx) error {
			authority, scopes, _, err := destination.LoadAuditedNodeAuthority(ctx, tx, child.ID)
			if err != nil {
				return err
			}
			for _, node := range []corestore.Node{moved, parent} {
				if _, err := tx.ExecContext(ctx, `UPDATE nodes SET name=$1,revision=$2,modified_at=$3 WHERE id=$4`,
					node.Name, node.Revision, node.ModifiedAt, node.ID); err != nil {
					return err
				}
			}
			for _, record := range pending {
				if err := auditstore.InsertAuditRecord(ctx, tx, record); err != nil {
					return err
				}
			}
			values, err := auditstore.MakeAuditedMutationValues(source.Vault, authority.LineageID, *mutation.Index.OperationID, moved.ModifiedAt)
			if err != nil {
				return err
			}
			if err := auditstore.AdvanceAuditedMutationScopes(ctx, tx, values, scopes, mutationHash); err != nil {
				return err
			}
			if err := auditstore.AdvanceAuditAuthority(ctx, tx, authority, *mutation.Index.OperationSequence, allocation.Record); err != nil {
				return err
			}
			if !commit {
				return discard
			}
			return nil
		})
		expected, expectedRecords := before, original
		if commit {
			require.NoError(t, err)
			expected, expectedRecords = want, records
		} else {
			require.ErrorIs(t, err, discard)
		}
		got, err := destination.AuditStatus(ctx, &child.ID)
		require.NoError(t, err)
		require.Equal(t, expected, got)
		gotRecords, err := audithistory.LoadInitialAuditRecords(ctx, destination.DB)
		require.NoError(t, err)
		require.Len(t, gotRecords, len(expectedRecords))
		for kind, group := range expectedRecords {
			require.ElementsMatch(t, group, gotRecords[kind], kind)
		}
	}
}
