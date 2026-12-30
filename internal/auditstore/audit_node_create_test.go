package auditstore_test

import (
	"bytes"
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func TestAuditedNodeCreationInheritsMembershipAndRoundTrips(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	scope := storetest.AuditProjects(t, s)

	directory := storetest.MustDir(t, s, scope.ID, "2026")
	file := storetest.MustFile(t, s, directory.ID, "return.txt", storetest.FakeHash("ac1"), 31, "text/plain")
	require.NoError(t, s.ValidateMetadata(t.Context()))

	var sequence, allocationCount, scopeCount, baselineCount int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT operation_sequence_high_water FROM audit_authority),
		(SELECT allocation_entry_count FROM audit_authority),
		(SELECT entry_count FROM audit_scopes),
		(SELECT COUNT(*) FROM audit_baselines)`).Scan(
		&sequence, &allocationCount, &scopeCount, &baselineCount,
	))
	assert.Equal(t, int64(3), sequence)
	assert.Equal(t, sequence, allocationCount)
	assert.Equal(t, sequence, scopeCount)
	assert.Equal(t, int64(3), baselineCount)

	rows, err := s.DB.QueryContext(t.Context(), `SELECT node_id FROM audit_memberships
		WHERE node_id IN (?,?) ORDER BY node_id`, directory.ID, file.ID)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var inherited []int64
	for rows.Next() {
		var nodeID int64
		require.NoError(t, rows.Scan(&nodeID))
		inherited = append(inherited, nodeID)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []int64{directory.ID, file.ID}, inherited)

	_, restored := assertAuditMetadataRoundTrip(t, s)
	restoredFile := storetest.MustNodeAt(t, restored, "/Projects/2026/return.txt")
	assert.Equal(t, file.ID, restoredFile.ID)
	assert.Equal(t, file.CurrentVersionID, restoredFile.CurrentVersionID)
}

func TestAuditedMkdirPathRecordsInheritedCreation(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.AuditProjects(t, s)

	created, path, err := s.MkdirPath(t.Context(), "/Projects/2027")
	require.NoError(t, err)
	assert.Equal(t, "/Projects/2027", path)
	require.NoError(t, s.ValidateMetadata(t.Context()))

	var scopeID string
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT scope_id FROM audit_memberships WHERE node_id=?`, created.ID,
	).Scan(&scopeID))
	assert.Equal(t, storetest.TestAuditScopeID, scopeID)
}

func TestAuditedNodeCreationImportRejectsMembershipRetarget(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	scope := storetest.AuditProjects(t, s)
	created := storetest.MustDir(t, s, scope.ID, "retargeted")
	var initialBaseline string
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT digest FROM audit_baselines WHERE operation_id=?`, storetest.TestAuditOperationID,
	).Scan(&initialBaseline))
	exported := storetest.ExportMetadata(t, s)
	malformed := retargetAuditMembership(
		t, exported, uint64(created.ID), initialBaseline,
	)

	restored := storetest.New(t)
	err := restored.ImportMetadata(t.Context(), bytes.NewReader(malformed))
	require.ErrorContains(t, err, "membership")
	var auditRows int64
	require.NoError(t, restored.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM audit_records`).Scan(&auditRows))
	assert.Zero(t, auditRows)
}

func TestAuditedNodeCreationImportRejectsCrossVaultBaseline(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	scope := storetest.AuditProjects(t, s)
	storetest.MustDir(t, s, scope.ID, "cross-vault")
	exported := storetest.ExportMetadata(t, s)
	malformed := rewriteCreatedBaselineVault(
		t, exported, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
	)

	restored := storetest.New(t)
	err := restored.ImportMetadata(t.Context(), bytes.NewReader(malformed))
	require.ErrorContains(t, err, "enrollment_baseline.vault_id")
	var auditRows int64
	require.NoError(t, restored.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM audit_records`).Scan(&auditRows))
	assert.Zero(t, auditRows)
}

func TestAuditedNodeCreationImportRejectsProtectedVersionReuse(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	scope := storetest.AuditProjects(t, s)
	created := storetest.MustFile(t, s, scope.ID, "collision.txt", storetest.FakeHash("ac3"), 23, "text/plain")
	exported := storetest.ExportMetadata(t, s)
	malformed := rewriteCreatedVersionCollision(
		t, exported, created.ID, created.CurrentVersionID,
		storetest.MetadataVersionOld, storetest.MetadataHashVersion,
	)

	restored := storetest.New(t)
	err := restored.ImportMetadata(t.Context(), bytes.NewReader(malformed))
	require.ErrorContains(t, err, "reuses protected content version "+storetest.MetadataVersionOld)
	var auditRows int64
	require.NoError(t, restored.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM audit_records`).Scan(&auditRows))
	assert.Zero(t, auditRows)
}

func TestAuditedNodeCreationRollsBackWholeOperation(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	scope := storetest.AuditProjects(t, s)
	storetest.MustExec(t, s.DB, `CREATE TRIGGER reject_creation_scope_advance
		BEFORE UPDATE ON audit_scopes BEGIN
		SELECT RAISE(ABORT, 'forced audited creation failure'); END`)

	_, err := s.CreateFile(
		t.Context(), scope.ID, "rollback.txt", storetest.FakeHash("ac2"), 19, "text/plain",
	)
	require.ErrorContains(t, err, "forced audited creation failure")
	_, err = s.NodeByPath(t.Context(), "/Projects/rollback.txt")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	var blobRows, baselineRows, recordRows int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM blobs WHERE hash=?),
		(SELECT COUNT(*) FROM audit_baselines),
		(SELECT COUNT(*) FROM audit_records)`, storetest.FakeHash("ac2")).Scan(
		&blobRows, &baselineRows, &recordRows,
	))
	assert.Zero(t, blobRows)
	assert.Equal(t, int64(1), baselineRows)
	assert.Equal(t, int64(8), recordRows)
	require.NoError(t, s.ValidateMetadata(t.Context()))
}

func retargetAuditMembership(
	t *testing.T, input []byte, nodeID uint64, baselineDigest string,
) []byte {
	t.Helper()
	lines := bytes.Split(bytes.TrimSpace(input), []byte{'\n'})
	for index, line := range lines {
		var membership auditstore.MetadataAuditMembership
		if err := json.Unmarshal(line, &membership); err != nil ||
			membership.Type != auditstore.MetadataAuditMembershipType || membership.NodeID != nodeID {
			continue
		}
		membership.BaselineDigest = baselineDigest
		var err error
		lines[index], err = json.Marshal(membership)
		require.NoError(t, err)
		return append(bytes.Join(lines, []byte{'\n'}), '\n')
	}
	require.FailNow(t, "audit membership not found", nodeID)
	return nil
}

type auditRecordRewriteFixture struct {
	wrapper audithistory.MetadataAuditRecord
	record  audit.Record
}

func rewriteCreatedBaselineVault(t *testing.T, input []byte, vaultID string) []byte {
	t.Helper()
	return rewriteCreatedOperation(t, input, createdOperationRewrite{
		baseline: func(record audit.Record) audit.Record {
			return mustReplaceAuditRecordField(
				t, record, audithistory.AuditVaultIDField, mustAuditUUID(t, vaultID),
			)
		},
	})
}

func rewriteCreatedVersionCollision(
	t *testing.T, input []byte, nodeID int64,
	createdVersionID, protectedVersionID, protectedBlobHash string,
) []byte {
	t.Helper()
	protectedVersion := mustAuditUUID(t, protectedVersionID)
	return rewriteCreatedOperation(t, input, createdOperationRewrite{
		baseline: func(record audit.Record) audit.Record {
			states, err := audithistory.AuditRecordListField(record, "member_states")
			require.NoError(t, err)
			require.Len(t, states, 1)
			states[0] = mustReplaceAuditRecordField(
				t, states[0], "current_version_id", protectedVersion,
			)
			versions, err := audithistory.AuditRecordListField(record, "versions")
			require.NoError(t, err)
			require.Len(t, versions, 1)
			versions[0] = mustReplaceAuditRecordField(
				t, versions[0], "version_id", protectedVersion,
			)
			record = mustReplaceAuditRecordField(
				t, record, "member_states", audit.List(audit.Nested(states[0])),
			)
			return mustReplaceAuditRecordField(
				t, record, "versions", audit.List(audit.Nested(versions[0])),
			)
		},
		event: func(record audit.Record) audit.Record {
			record = mustReplaceAuditRecordField(
				t, record, "resulting_current_version_id", protectedVersion,
			)
			kind, err := audithistory.AuditTextField(record, "event_kind")
			require.NoError(t, err)
			if kind != "content_create" {
				return record
			}
			post, err := audithistory.AuditNestedField(record, "post")
			require.NoError(t, err)
			post = mustReplaceAuditRecordField(t, post, "version_id", protectedVersion)
			return mustReplaceAuditRecordField(t, record, "post", audit.Nested(post))
		},
		metadata: func(kind string, raw []byte) []byte {
			switch kind {
			case "blob":
				var blob store.MetadataBlob
				require.NoError(t, json.Unmarshal(raw, &blob))
				if blob.Hash == protectedBlobHash {
					return nil
				}
			case "content_version":
				var version processingstore.MetadataContentVersion
				require.NoError(t, json.Unmarshal(raw, &version))
				switch version.VersionID {
				case protectedVersionID:
					return nil
				case createdVersionID:
					version.VersionID = protectedVersionID
					return mustMarshalJSON(t, version)
				}
			case "node":
				var node store.MetadataNode
				require.NoError(t, json.Unmarshal(raw, &node))
				if node.ID == nodeID {
					node.CurrentVersionID = &protectedVersionID
					return mustMarshalJSON(t, node)
				}
			}
			return raw
		},
	})
}

type createdOperationRewrite struct {
	baseline func(audit.Record) audit.Record
	event    func(audit.Record) audit.Record
	metadata func(string, []byte) []byte
}

func rewriteCreatedOperation(
	t *testing.T, input []byte, plan createdOperationRewrite,
) []byte {
	t.Helper()
	lines := bytes.Split(bytes.TrimSpace(input), []byte{'\n'})
	records := make(map[string]auditRecordRewriteFixture)
	for _, line := range lines {
		var header struct {
			Type string `json:"type"`
		}
		require.NoError(t, json.Unmarshal(line, &header))
		if header.Type != vaultrecord.MetadataAuditRecordType {
			continue
		}
		var wrapper audithistory.MetadataAuditRecord
		require.NoError(t, json.Unmarshal(line, &wrapper))
		record, err := audit.UnmarshalJSONRecord(wrapper.Record)
		require.NoError(t, err)
		records[wrapper.Digest] = auditRecordRewriteFixture{wrapper: wrapper, record: record}
	}

	rewrites := make(map[string]audithistory.MetadataAuditRecord)
	rewrite := func(oldDigest string, record audit.Record) string {
		raw, err := audit.MarshalJSONRecord(record)
		require.NoError(t, err)
		wrapper := records[oldDigest].wrapper
		wrapper.Digest, wrapper.Record = mustAuditRecordDigest(t, record), raw
		rewrites[oldDigest] = wrapper
		return wrapper.Digest
	}

	oldBaseline, baseline := findAuditRecord(t, records, func(record audit.Record) bool {
		if record.Kind != "enrollment_baseline" {
			return false
		}
		cause, err := audithistory.AuditTextField(record, "cause")
		return err == nil && cause == "node_create"
	})
	if plan.baseline != nil {
		baseline = plan.baseline(baseline)
	}
	newBaseline := rewrite(oldBaseline, baseline)

	operationID, err := audithistory.AuditUUIDField(baseline, audithistory.AuditOperationIDField)
	require.NoError(t, err)
	rewrittenEvents := make(map[string]audit.Record)
	for digest, fixture := range records {
		if fixture.record.Kind != audithistory.AuditEventField {
			continue
		}
		event, eventErr := audithistory.AuditNestedField(fixture.record, audithistory.AuditEventField)
		require.NoError(t, eventErr)
		eventOperationID, eventErr := audithistory.AuditUUIDField(event, audithistory.AuditOperationIDField)
		require.NoError(t, eventErr)
		if eventOperationID != operationID {
			continue
		}
		baselineValue, eventErr := audithistory.AuditField(event, "baseline_digest")
		require.NoError(t, eventErr)
		if eventBaseline, ok := baselineValue.DigestValue(); ok && eventBaseline == oldBaseline {
			event = mustReplaceAuditRecordField(
				t, event, "baseline_digest", mustAuditDigest(t, newBaseline),
			)
		}
		if plan.event != nil {
			event = plan.event(event)
		}
		wrapper := mustReplaceAuditRecordField(
			t, fixture.record, audithistory.AuditEventField, audit.Nested(event),
		)
		rewrite(digest, wrapper)
		eventID, eventErr := audithistory.AuditDigestField(event, "event_id")
		require.NoError(t, eventErr)
		rewrittenEvents[eventID] = event
	}
	require.NotEmpty(t, rewrittenEvents)

	oldMutation, mutation := findAuditRecord(t, records, func(record audit.Record) bool {
		if record.Kind != "canonical_mutation" {
			return false
		}
		bindings, err := audithistory.AuditRecordListField(record, "baselines")
		if err != nil || len(bindings) != 1 {
			return false
		}
		digest, err := audithistory.AuditDigestField(bindings[0], "baseline_digest")
		return err == nil && digest == oldBaseline
	})
	bindings, err := audithistory.AuditRecordListField(mutation, "baselines")
	require.NoError(t, err)
	bindings[0], err = audithistory.ReplaceAuditRecordField(
		bindings[0], "baseline_digest", mustAuditDigest(t, newBaseline),
	)
	require.NoError(t, err)
	mutation, err = audithistory.ReplaceAuditRecordField(
		mutation, "baselines", audit.List(audit.Nested(bindings[0])),
	)
	require.NoError(t, err)
	events, err := audithistory.AuditRecordListField(mutation, "events")
	require.NoError(t, err)
	for index := range events {
		eventID, eventErr := audithistory.AuditDigestField(events[index], "event_id")
		require.NoError(t, eventErr)
		if replacement, ok := rewrittenEvents[eventID]; ok {
			events[index] = replacement
		}
	}
	mutation, err = audithistory.ReplaceAuditRecordField(
		mutation, "events", audit.List(auditstore.AuditNestedValues(events)...),
	)
	require.NoError(t, err)
	newMutation := rewrite(oldMutation, mutation)

	oldScopeEntry, scopeEntry := findAuditRecord(t, records, func(record audit.Record) bool {
		if record.Kind != "scope_chain_entry" {
			return false
		}
		digest, err := audithistory.AuditDigestField(record, "mutation_hash")
		return err == nil && digest == oldMutation
	})
	scopeEntry, err = audithistory.ReplaceAuditRecordField(
		scopeEntry, "mutation_hash", mustAuditDigest(t, newMutation),
	)
	require.NoError(t, err)
	newScopeEntry := rewrite(oldScopeEntry, scopeEntry)

	oldAllocation, allocation := findAuditRecord(t, records, func(record audit.Record) bool {
		if record.Kind != "allocation_entry" {
			return false
		}
		digest, err := audithistory.AuditDigestField(record, "mutation_hash")
		return err == nil && digest == oldMutation
	})
	allocation, err = audithistory.ReplaceAuditRecordField(
		allocation, "mutation_hash", mustAuditDigest(t, newMutation),
	)
	require.NoError(t, err)
	newAllocation := rewrite(oldAllocation, allocation)

	for index, line := range lines {
		var header struct {
			Type string `json:"type"`
		}
		require.NoError(t, json.Unmarshal(line, &header))
		switch header.Type {
		case vaultrecord.MetadataAuditRecordType:
			var wrapper audithistory.MetadataAuditRecord
			require.NoError(t, json.Unmarshal(line, &wrapper))
			if replacement, ok := rewrites[wrapper.Digest]; ok {
				lines[index], err = json.Marshal(replacement)
				require.NoError(t, err)
			}
		case auditstore.MetadataAuditMembershipType:
			var membership auditstore.MetadataAuditMembership
			require.NoError(t, json.Unmarshal(line, &membership))
			if membership.BaselineDigest == oldBaseline {
				membership.BaselineDigest = newBaseline
				lines[index], err = json.Marshal(membership)
				require.NoError(t, err)
			}
		case auditstore.MetadataAuditScopeType:
			var scope auditstore.MetadataAuditScope
			require.NoError(t, json.Unmarshal(line, &scope))
			if scope.ChainHead == oldScopeEntry {
				scope.ChainHead = newScopeEntry
				lines[index], err = json.Marshal(scope)
				require.NoError(t, err)
			}
		case auditstore.MetadataAuditAuthorityType:
			var authority auditstore.MetadataAuditAuthority
			require.NoError(t, json.Unmarshal(line, &authority))
			if authority.AllocationHead == oldAllocation {
				authority.AllocationHead = newAllocation
				lines[index], err = json.Marshal(authority)
				require.NoError(t, err)
			}
		}
		if plan.metadata != nil {
			lines[index] = plan.metadata(header.Type, lines[index])
		}
	}
	kept := lines[:0]
	for _, line := range lines {
		if line != nil {
			kept = append(kept, line)
		}
	}
	return append(bytes.Join(kept, []byte{'\n'}), '\n')
}

func mustReplaceAuditRecordField(
	t *testing.T, record audit.Record, name string, value audit.Value,
) audit.Record {
	t.Helper()
	result, err := audithistory.ReplaceAuditRecordField(record, name, value)
	require.NoError(t, err)
	return result
}

func mustMarshalJSON(t *testing.T, value any) []byte {
	t.Helper()
	result, err := json.Marshal(value)
	require.NoError(t, err)
	return result
}

func findAuditRecord(
	t *testing.T, records map[string]auditRecordRewriteFixture,
	match func(audit.Record) bool,
) (string, audit.Record) {
	t.Helper()
	for digest, fixture := range records {
		if match(fixture.record) {
			return digest, fixture.record
		}
	}
	require.FailNow(t, "matching audit record not found")
	return "", audit.Record{}
}
