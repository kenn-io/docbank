package store

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

const (
	testAuditScopeID     = "66666666-6666-4666-8666-666666666666"
	testAuditOperationID = "77777777-7777-4777-8777-777777777777"
	testAuditLineageID   = "88888888-8888-4888-8888-888888888888"
	testAuditTimestamp   = "2026-07-17T12:34:56.123456789Z"
)

func TestInitialAuditAuthorityMetadataRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	source := newTestStore(t)
	auditProjects(t, source)

	var first, second bytes.Buffer
	require.NoError(t, source.ExportMetadata(ctx, &first))
	require.NoError(t, source.ExportMetadata(ctx, &second))
	assert.Equal(t, first.Bytes(), second.Bytes())
	assert.Contains(t, first.String(), `"type":"audit_authority"`)
	assert.Contains(t, first.String(), `"type":"audit_scope"`)
	assert.Contains(t, first.String(), `"kind":"allocation_entry"`)

	restored := newTestStore(t)
	require.NoError(t, restored.ImportMetadata(ctx, bytes.NewReader(first.Bytes())))
	roundTrip := exportMetadata(t, restored)
	assert.Equal(t, first.Bytes(), roundTrip)

	want, err := source.AuditScopeHistory(ctx, testAuditScopeID, 500, "")
	require.NoError(t, err)
	got, err := restored.AuditScopeHistory(ctx, testAuditScopeID, 500, "")
	require.NoError(t, err)
	require.Equal(t, want, got)

	var scopes, memberships, records int64
	require.NoError(t, restored.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM audit_scopes),
		(SELECT COUNT(*) FROM audit_memberships),
		(SELECT COUNT(*) FROM audit_records)`).Scan(&scopes, &memberships, &records))
	assert.Equal(t, int64(1), scopes)
	assert.Equal(t, int64(3), memberships, "scope adopts live descendants and retained origin trash")
	assert.Equal(t, int64(8), records)
}

func TestInitialAuditGenesisRejectsLiveSiblingCollision(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	seedMetadataRoundTrip(t, s)
	projects := mustNodeAt(t, s, "/Projects")
	report := mustNodeAt(t, s, "/Projects/report.txt")
	other := mustFile(t, s, projects.ID, "other.txt", fakeHash("a724"), 10, "text/plain")
	seedInitialAuditAuthority(t, s, projects.ID)

	authority, scope, err := loadInitialAuditProjection(t.Context(), s.DB)
	require.NoError(t, err)
	records, err := audithistory.LoadInitialAuditRecords(t.Context(), s.DB)
	require.NoError(t, err)
	initial, err := audithistory.SelectInitialAuditRecords(authority, scope, records)
	require.NoError(t, err)
	topology := initial["topology_genesis"][0]
	nodes, err := audithistory.AuditRecordListField(topology.Record, "nodes")
	require.NoError(t, err)
	for index, node := range nodes {
		if mustAuditUnsignedField(t, node, vaultrecord.MetadataNodeIDField) != uint64(report.ID) {
			continue
		}
		nodes[index] = mustReplaceAuditRecordField(
			t, node, "name", audit.Bytes([]byte(other.Name)),
		)
	}
	topology.Record = mustReplaceAuditRecordField(
		t, topology.Record, "nodes", audit.List(auditstore.AuditNestedValues(nodes)...),
	)

	err = audithistory.ValidateInitialGenesis(
		s.VaultID(), authority, topology,
		initial["attached_metadata_genesis"][0], initial["allocation_genesis"][0],
	)
	require.ErrorContains(t, err, "same parent and name")
}

func TestInitialAuditAuthorityImportRejectsCorruptionAndRollsBack(t *testing.T) {
	t.Parallel()
	source := newTestStore(t)
	auditProjects(t, source)
	exported := exportMetadata(t, source)

	corrupt := mutateAuditMetadataRecord(t, exported, auditstore.MetadataAuditAuthorityType, func(raw []byte) []byte {
		var authority auditstore.MetadataAuditAuthority
		require.NoError(t, json.Unmarshal(raw, &authority))
		authority.AllocationHead = metadataHashTrashed
		result, marshalErr := json.Marshal(authority)
		require.NoError(t, marshalErr)
		return result
	})
	restored := newTestStore(t)
	originalVaultID := restored.VaultID()
	err := restored.ImportMetadata(t.Context(), bytes.NewReader(corrupt))
	require.ErrorContains(t, err, "allocation authority does not match")
	assert.Equal(t, originalVaultID, restored.VaultID())
	var nodes, auditRows int64
	require.NoError(t, restored.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM nodes`).Scan(&nodes))
	require.NoError(t, restored.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM audit_records`).Scan(&auditRows))
	assert.Equal(t, int64(1), nodes)
	assert.Zero(t, auditRows)
}

func TestInitialAuditAuthorityImportRejectsIncompleteMembership(t *testing.T) {
	t.Parallel()
	source := newTestStore(t)
	auditProjects(t, source)
	exported := exportMetadata(t, source)

	incomplete := removeFirstAuditMetadataRecord(t, exported, auditstore.MetadataAuditMembershipType)
	restored := newTestStore(t)
	err := restored.ImportMetadata(t.Context(), bytes.NewReader(incomplete))
	require.ErrorContains(t, err, "membership projection does not match")
	var records int64
	require.NoError(t, restored.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM audit_records`).Scan(&records))
	assert.Zero(t, records)
}

func TestAuditAuthorityImportRejectsUntrustedScopeCounts(t *testing.T) {
	t.Parallel()
	source := newTestStore(t)
	auditProjects(t, source)
	exported := exportMetadata(t, source)
	original := firstAuditScopeMetadataRecord(t, exported)

	const maxScopes = 16
	scopes := make([]any, 0, maxScopes)
	for index := range maxScopes {
		scope := original
		scope.ScopeID = fmt.Sprintf("10000000-0000-4000-8000-%012x", index)
		scope.EnableOperationID = fmt.Sprintf("20000000-0000-4000-8000-%012x", index)
		scopes = append(scopes, scope)
	}
	input := appendMetadataRecords(t, exported, scopes...)
	restored := newTestStore(t)
	restored.maxAuditEvidenceScopes = maxScopes
	originalVaultID := restored.VaultID()

	err := restored.ImportMetadata(t.Context(), bytes.NewReader(input))
	require.ErrorContains(t, err, fmt.Sprintf("maximum %d", maxScopes))
	assert.Equal(t, originalVaultID, restored.VaultID())
	var nodes, scopeCount int64
	require.NoError(t, restored.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM nodes),
		(SELECT COUNT(*) FROM audit_scopes)`).Scan(&nodes, &scopeCount))
	assert.Equal(t, int64(1), nodes)
	assert.Zero(t, scopeCount)
}

func TestInitialAuditAuthorityImportActivatesAfterWholeStream(t *testing.T) {
	t.Parallel()
	source := newTestStore(t)
	auditProjects(t, source)
	exported := exportMetadata(t, source)

	reordered := moveFirstMetadataRecordAfterHeader(t, exported, auditstore.MetadataAuditAuthorityType)
	restored := newTestStore(t)
	require.NoError(t, restored.ImportMetadata(t.Context(), bytes.NewReader(reordered)))
	require.NoError(t, restored.ExportMetadata(t.Context(), &bytes.Buffer{}))
}

func TestInitialAuditRootEnrollmentAdoptsUnknownOriginTrash(t *testing.T) {
	t.Parallel()
	source := newTestStore(t)
	seedMetadataRoundTrip(t, source)
	mustExec(t, source.DB, `UPDATE nodes SET trash_parent=NULL WHERE id=11`)
	seedInitialAuditAuthority(t, source, source.RootID())

	exported := exportMetadata(t, source)
	restored := newTestStore(t)
	require.NoError(t, restored.ImportMetadata(t.Context(), bytes.NewReader(exported)))
	var memberships int64
	require.NoError(t, restored.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM audit_memberships`).Scan(&memberships))
	assert.Equal(t, int64(5), memberships, "root scope adopts live nodes and unresolved retained trash")
}

func TestImportMetadataRejectsOrphanAuditRecord(t *testing.T) {
	t.Parallel()
	source := newTestStore(t)
	exported := exportMetadata(t, source)
	record := audit.Record{Kind: "scope_chain_entry", Fields: []audit.Field{
		{Name: "vault_id", Value: mustAuditUUID(t, source.VaultID())},
		{Name: audithistory.AuditScopeIDField, Value: mustAuditUUID(t, testAuditScopeID)},
		{Name: "entry_count", Value: audit.Unsigned(1)},
		{Name: "previous_head", Value: audit.Absent()},
		{Name: "mutation_hash", Value: mustAuditDigest(t, metadataHashCurrent)},
	}}
	recordJSON, err := audit.MarshalJSONRecord(record)
	require.NoError(t, err)
	input := appendMetadataRecords(t, exported, audithistory.MetadataAuditRecord{
		Type: vaultrecord.MetadataAuditRecordType, Digest: mustAuditRecordDigest(t, record), Record: recordJSON,
	})
	restored := newTestStore(t)
	err = restored.ImportMetadata(t.Context(), bytes.NewReader(input))
	require.ErrorContains(t, err, "dormant audit authority")
	var records int64
	require.NoError(t, restored.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM audit_records`).Scan(&records))
	assert.Zero(t, records)
}

func TestImportMetadataRejectsAuditRecordDigestMismatch(t *testing.T) {
	t.Parallel()
	source := newTestStore(t)
	auditProjects(t, source)
	exported := exportMetadata(t, source)
	corrupt := mutateAuditMetadataRecord(t, exported, vaultrecord.MetadataAuditRecordType, func(raw []byte) []byte {
		var wrapper audithistory.MetadataAuditRecord
		require.NoError(t, json.Unmarshal(raw, &wrapper))
		var record map[string]any
		require.NoError(t, json.Unmarshal(wrapper.Record, &record))
		fields, ok := record["fields"].(map[string]any)
		require.True(t, ok)
		fields["lineage_id"] = "99999999-9999-4999-8999-999999999999"
		var err error
		wrapper.Record, err = json.Marshal(record)
		require.NoError(t, err)
		result, err := json.Marshal(wrapper)
		require.NoError(t, err)
		return result
	})
	restored := newTestStore(t)
	err := restored.ImportMetadata(t.Context(), bytes.NewReader(corrupt))
	require.ErrorContains(t, err, "digest does not match")
	var records int64
	require.NoError(t, restored.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM audit_records`).Scan(&records))
	assert.Zero(t, records)
}

func TestAuditImportAppliesExactMetadataV1RecordSchemas(t *testing.T) {
	t.Parallel()
	source := newTestStore(t)
	auditProjects(t, source)
	exported := exportMetadata(t, source)

	malformed := mutateAuditMetadataRecord(
		t, exported, vaultrecord.MetadataAuditRecordType, func(raw []byte) []byte {
			var wrapper audithistory.MetadataAuditRecord
			require.NoError(t, json.Unmarshal(raw, &wrapper))
			var record map[string]any
			require.NoError(t, json.Unmarshal(wrapper.Record, &record))
			fields, ok := record["fields"].(map[string]any)
			require.True(t, ok)
			fields["future"] = nil
			var err error
			wrapper.Record, err = json.Marshal(record)
			require.NoError(t, err)
			result, err := json.Marshal(wrapper)
			require.NoError(t, err)
			return result
		},
	)
	restored := newTestStore(t)
	err := restored.ImportMetadata(t.Context(), bytes.NewReader(malformed))
	require.ErrorContains(t, err, `contains unknown field "future"`)
}

func TestAuditValidationRejectsDirectDatabaseDivergence(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	auditProjects(t, s)

	var wrongHead string
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT digest FROM audit_records WHERE kind='allocation_entry'`,
	).Scan(&wrongHead))
	mustExec(t, s.DB, `UPDATE audit_scopes SET chain_head=?`, wrongHead)
	err := s.ValidateMetadata(t.Context())
	require.ErrorContains(t, err, "audit scope authority does not match replayed history")
	err = s.ExportMetadata(t.Context(), &bytes.Buffer{})
	require.ErrorContains(t, err, "audit scope authority does not match replayed history")
}

func TestInitialAuditAuthorityRejectsUnsupportedLogicalMutations(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	auditProjects(t, s)

	_, err := s.Mkdir(t.Context(), s.RootID(), "blocked")
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
	run := mustIngestRun(t, s, "cli", "blocked")
	_, _, err = s.IngestFile(
		t.Context(), run, s.RootID(), "blocked.txt", fakeHash("blocked"), 1,
		"text/plain", "/blocked.txt", "",
	)
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
	_, err = s.TrashEmpty(t.Context(), 0, true)
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
}

func TestSavedQueryRunRejectsActiveAuditAuthorityWithoutPublishingHandle(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	seedMetadataRoundTrip(t, s)
	definition, err := s.CreateSavedQuery(t.Context(), "audit run", "", querystore.SavedQueryKindQuery, []byte(`{}`))
	require.NoError(t, err)
	target := mustNodeAt(t, s, "/Projects")
	seedInitialAuditAuthority(t, s, target.ID)
	service := querystore.NewQuerySnapshotServiceWith(s.Query, querystore.QuerySnapshotServiceOptions{HMACKey: bytes.Repeat([]byte{0x71}, 32)})
	t.Cleanup(func() { require.NoError(t, service.Close()) })

	_, _, err = service.RunSaved(t.Context(), "owner", definition.ID, definition.Revision, querystore.SnapshotRequest{}, nil)
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
	assert.Zero(t, savedQueryRunCount(t, s, definition.ID, false))
	assert.Equal(t, querystore.SnapshotCacheStats{}, service.Stats())
}

func TestInitialAuditAuthorityAllowsReadOnlyMaintenancePreviews(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	auditProjects(t, s)
	file := mustNodeAt(t, s, "/Projects/report.txt")

	trashPreview, err := s.TrashEmpty(t.Context(), 0, false)
	require.NoError(t, err)
	assert.False(t, trashPreview.Run)
	prunePreview, err := s.PruneContentVersions(
		t.Context(), file.ID, file.Revision, VersionPruneSelector{KeepNewest: 1}, false,
	)
	require.NoError(t, err)
	assert.False(t, prunePreview.Run)
	assert.NotEmpty(t, prunePreview.Candidates)

	_, err = s.TrashEmpty(t.Context(), 0, true)
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
	_, err = s.PruneContentVersions(
		t.Context(), file.ID, file.Revision, VersionPruneSelector{KeepNewest: 1}, true,
	)
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
}

func TestInitialAuditAuthorityAllowsUnreferencedBlobGC(t *testing.T) {
	t.Parallel()
	const orphanHash = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	s := newTestStore(t)
	seedMetadataRoundTrip(t, s)
	mustExec(t, s.DB, `INSERT INTO blobs(hash,size,created_at)
		VALUES(?,4,'2026-07-17T00:00:00.000000000Z')`, orphanHash)
	mustExec(t, s.DB, `INSERT INTO extracted_text(
		blob_hash,extractor,extractor_version,status,attempts,extracted_at)
		VALUES(?,'synthetic',1,'ok',1,'2026-07-17T00:00:00.000000000Z')`, orphanHash)
	target := mustNodeAt(t, s, "/Projects")
	seedInitialAuditAuthority(t, s, target.ID)

	unreachable, err := s.UnreachableBlobs(t.Context())
	require.NoError(t, err)
	require.Equal(t, []auditstore.BlobInfo{{Hash: orphanHash, Size: 4}}, unreachable)
	require.NoError(t, s.DeleteBlobRows(t.Context(), []string{orphanHash}))

	var rows int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM blobs WHERE hash=?) +
		(SELECT COUNT(*) FROM extracted_text WHERE blob_hash=?)`, orphanHash, orphanHash).Scan(&rows))
	assert.Zero(t, rows)
	require.NoError(t, s.ExportMetadata(t.Context(), &bytes.Buffer{}))
}

func TestInitialAuditAuthorityReopens(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "vault.db")
	s, err := Open(t.Context(), path)
	require.NoError(t, err)
	auditProjects(t, s)
	require.NoError(t, s.Close())

	reopened, err := Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	require.NoError(t, reopened.ExportMetadata(t.Context(), &bytes.Buffer{}))
}

// auditProjects seeds the standard synthetic tree and enrolls /Projects in
// auditing.
func auditProjects(t *testing.T, s *Store) corestore.Node {
	t.Helper()
	seedMetadataRoundTrip(t, s)
	projects := mustNodeAt(t, s, "/Projects")
	seedInitialAuditAuthority(t, s, projects.ID)
	return projects
}

func seedInitialAuditAuthority(t *testing.T, s *Store, targetNodeID int64) {
	t.Helper()
	result, err := s.initializeAuditAuthorityWithInput(context.Background(), auditstore.InitialAuditEnrollmentInput{
		TargetNodeID: targetNodeID,
		ScopeID:      testAuditScopeID,
		OperationID:  testAuditOperationID,
		LineageID:    testAuditLineageID,
		RecordedAt:   testAuditTimestamp,
		Origin:       "cli",
	})
	require.NoError(t, err)
	require.NotEmpty(t, result.BaselineDigest)
}

func mustAuditRecordDigest(t *testing.T, record audit.Record) string {
	t.Helper()
	digest, err := audit.Hash(record)
	require.NoError(t, err)
	return hex.EncodeToString(digest[:])
}

func mustAuditUUID(t *testing.T, value string) audit.Value {
	t.Helper()
	result, err := audit.UUID(value)
	require.NoError(t, err)
	return result
}

func mustAuditDigest(t *testing.T, value string) audit.Value {
	t.Helper()
	result, err := audit.DigestHex(value)
	require.NoError(t, err)
	return result
}

func mutateAuditMetadataRecord(
	t *testing.T, input []byte, kind string, mutate func([]byte) []byte,
) []byte {
	t.Helper()
	lines := bytes.Split(bytes.TrimSpace(input), []byte{'\n'})
	for index, line := range lines {
		var header struct {
			Type string `json:"type"`
		}
		require.NoError(t, json.Unmarshal(line, &header))
		if header.Type == kind {
			lines[index] = mutate(line)
			return append(bytes.Join(lines, []byte{'\n'}), '\n')
		}
	}
	require.FailNow(t, "metadata record not found", kind)
	return nil
}

func firstAuditScopeMetadataRecord(t *testing.T, input []byte) auditstore.MetadataAuditScope {
	t.Helper()
	for line := range bytes.SplitSeq(bytes.TrimSpace(input), []byte{'\n'}) {
		var header struct {
			Type string `json:"type"`
		}
		require.NoError(t, json.Unmarshal(line, &header))
		if header.Type == auditstore.MetadataAuditScopeType {
			var scope auditstore.MetadataAuditScope
			require.NoError(t, json.Unmarshal(line, &scope))
			return scope
		}
	}
	require.FailNow(t, "metadata lacks audit scope")
	return auditstore.MetadataAuditScope{}
}

func removeFirstAuditMetadataRecord(t *testing.T, input []byte, kind string) []byte {
	t.Helper()
	lines := bytes.Split(bytes.TrimSpace(input), []byte{'\n'})
	for index, line := range lines {
		var header struct {
			Type string `json:"type"`
		}
		require.NoError(t, json.Unmarshal(line, &header))
		if header.Type == kind {
			lines = append(lines[:index], lines[index+1:]...)
			return append(bytes.Join(lines, []byte{'\n'}), '\n')
		}
	}
	require.FailNow(t, "metadata record not found", kind)
	return nil
}

func moveFirstMetadataRecordAfterHeader(t *testing.T, input []byte, kind string) []byte {
	t.Helper()
	lines := bytes.Split(bytes.TrimSpace(input), []byte{'\n'})
	for index, line := range lines[1:] {
		var header struct {
			Type string `json:"type"`
		}
		require.NoError(t, json.Unmarshal(line, &header))
		if header.Type == kind {
			index++
			result := make([][]byte, 0, len(lines))
			result = append(result, lines[0], lines[index])
			result = append(result, lines[1:index]...)
			result = append(result, lines[index+1:]...)
			return append(bytes.Join(result, []byte{'\n'}), '\n')
		}
	}
	require.FailNow(t, "metadata record not found", kind)
	return nil
}

func TestAuditValidationRejectsEventSequenceDivergence(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	seedInitialAuditAuthority(t, s, s.RootID())
	for _, sequence := range []any{nil, int64(99)} {
		mustExec(t, s.DB, `UPDATE audit_records SET operation_sequence=$1 WHERE kind='event'`, sequence)
		require.ErrorContains(t, s.ValidateMetadata(t.Context()), "sequence number does not match its operation record")
	}
}

func loadInitialAuditProjection(
	ctx context.Context, tx corestore.MetadataQuerier,
) (audithistory.InitialAuditAuthority, audithistory.InitialAuditScope, error) {
	authority, err := audithistory.LoadAuditAuthorityProjection(ctx, tx)
	if err != nil {
		return authority, audithistory.InitialAuditScope{}, err
	}
	records, err := audithistory.LoadInitialAuditRecords(ctx, tx)
	if err != nil {
		return authority, audithistory.InitialAuditScope{}, err
	}
	scopes, err := audithistory.LoadAuditScopeProjections(ctx, tx)
	if err != nil {
		return authority, audithistory.InitialAuditScope{}, err
	}
	scope, err := audithistory.InitialAuditScopeProjection(scopes, records)
	return authority, scope, err
}

func auditScopeRecordsByCount(
	records []audithistory.StoredAuditRecord, scope audithistory.InitialAuditScope,
) (map[int64]audithistory.StoredAuditRecord, error) {
	result := make(map[int64]audithistory.StoredAuditRecord, len(records))
	for _, record := range records {
		if record.Index.ScopeID == nil || *record.Index.ScopeID != scope.ScopeID ||
			record.Index.EntryCount == nil {
			return nil, errors.New("audit scope-chain record has invalid relational identity")
		}
		count := *record.Index.EntryCount
		if count < 1 || count > scope.EntryCount || result[count].Record.Kind != "" {
			return nil, fmt.Errorf("audit scope chain has invalid or duplicate entry %d", count)
		}
		result[count] = record
	}
	if int64(len(result)) != scope.EntryCount {
		return nil, errors.New("audit scope chain is incomplete")
	}
	return result, nil
}
