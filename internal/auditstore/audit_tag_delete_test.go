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
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func TestAuditedTagDeleteRoundTripsCompleteFanout(t *testing.T) {
	t.Parallel()
	s, tag, report := storetest.NewAuditedTagStore(t)
	projects := storetest.MustNodeAt(t, s, "/Projects")
	reportAssignment := storetest.MustAssignTag(t, s, tag.ID, report.ID, report.Revision)
	projectsAssignment := storetest.MustAssignTag(t, s, tag.ID, projects.ID, projects.Revision)

	deleted, err := s.DeleteTag(t.Context(), tag.ID, projectsAssignment.Tag.Revision)
	require.NoError(t, err)
	assert.Equal(t, 2, deleted.AssignmentCount)
	_, err = s.TagByID(t.Context(), tag.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	currentReport := storetest.MustNode(t, s, report.ID)
	assert.Equal(t, reportAssignment.Node.Revision+1, currentReport.Revision)
	currentProjects := storetest.MustNode(t, s, projects.ID)
	assert.Equal(t, projectsAssignment.Node.Revision+1, currentProjects.Revision)
	events := auditEventsForSequence(t, s, 4)
	require.Len(t, events, 4)
	assert.Equal(t, []string{
		"tag_delete", "tag_unassign", "tag_delete", "tag_unassign",
	}, auditEventKinds(t, events))
	assert.Equal(t, []uint64{
		uint64(projects.ID), uint64(projects.ID), uint64(report.ID), uint64(report.ID),
	}, auditEventNodeIDs(t, events))
	require.NoError(t, s.ValidateMetadata(t.Context()))
	assertAuditMetadataRoundTrip(t, s)
}

func TestAuditedTagDeleteOutsideScopeAdvancesOnlyAllocation(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.SeedMetadataRoundTrip(t, s)
	tag := storetest.MustTag(t, s, "reviewed")
	empty := storetest.MustNodeAt(t, s, "/Empty")
	assigned := storetest.MustAssignTag(t, s, tag.ID, empty.ID, empty.Revision)
	projects := storetest.MustNodeAt(t, s, "/Projects")
	storetest.SeedInitialAuditAuthority(t, s, projects.ID)

	_, err := s.DeleteTag(t.Context(), tag.ID, assigned.Tag.Revision)
	require.NoError(t, err)
	current := storetest.MustNode(t, s, empty.ID)
	assert.Equal(t, assigned.Node.Revision+1, current.Revision)
	assert.Equal(t, assigned.Node.ModifiedAt, current.ModifiedAt)
	var sequence, scopeEntries, mutations int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT operation_sequence_high_water FROM audit_authority),
		(SELECT entry_count FROM audit_scopes),
		(SELECT COUNT(*) FROM audit_records WHERE kind='canonical_mutation')`,
	).Scan(&sequence, &scopeEntries, &mutations))
	assert.Equal(t, int64(2), sequence)
	assert.Equal(t, int64(1), scopeEntries)
	assert.Equal(t, int64(1), mutations)
	records, err := audithistory.LoadInitialAuditRecords(t.Context(), s.DB)
	require.NoError(t, err)
	allocations, err := audithistory.AuditRecordsBySequence(records["allocation_entry"], sequence)
	require.NoError(t, err)
	changes, err := audithistory.AuditUnsignedField(
		allocations[2].Record, audithistory.AuditAttachedMetadataChangeCountField,
	)
	require.NoError(t, err)
	assert.Equal(t, uint64(2), changes)
	require.NoError(t, s.ValidateMetadata(t.Context()))
	assertAuditMetadataRoundTrip(t, s)
}

func TestAuditedTagDeleteRollsBackDefinitionNodesAndHistory(t *testing.T) {
	t.Parallel()
	s, tag, report := storetest.NewAuditedTagStore(t)
	assigned := storetest.MustAssignTag(t, s, tag.ID, report.ID, report.Revision)
	storetest.MustExec(t, s.DB, `CREATE TRIGGER reject_audit_tag_delete_scope_advance
		BEFORE UPDATE ON audit_scopes BEGIN
		SELECT RAISE(ABORT, 'forced audit tag delete failure'); END`)

	_, err := s.DeleteTag(t.Context(), tag.ID, assigned.Tag.Revision)
	require.ErrorContains(t, err, "forced audit tag delete failure")
	currentTag, err := s.TagByID(t.Context(), tag.ID)
	require.NoError(t, err)
	assert.Equal(t, assigned.Tag, currentTag)
	currentNode := storetest.MustNode(t, s, report.ID)
	assert.Equal(t, assigned.Node.Revision, currentNode.Revision)
	var sequence int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT operation_sequence_high_water FROM audit_authority`,
	).Scan(&sequence))
	assert.Equal(t, int64(2), sequence)
	require.NoError(t, s.ValidateMetadata(t.Context()))
}

func TestAuditedTagDeleteImportRejectsReappearingDefinition(t *testing.T) {
	t.Parallel()
	s, tag, _ := storetest.NewAuditedTagStore(t)
	_, err := s.DeleteTag(t.Context(), tag.ID, tag.Revision)
	require.NoError(t, err)
	exported := storetest.ExportMetadata(t, s)
	malformed := appendMetadataTag(t, exported, tag)

	restored := storetest.New(t)
	err = restored.ImportMetadata(t.Context(), bytes.NewReader(malformed))
	require.ErrorContains(t, err, "replayed audit attachments do not match current metadata")
	var tagRows, auditRows int64
	require.NoError(t, restored.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM tags),
		(SELECT COUNT(*) FROM audit_records)`).Scan(&tagRows, &auditRows))
	assert.Zero(t, tagRows)
	assert.Zero(t, auditRows)
}

func TestAuditedTagDeleteReplayRejectsOmittedAssignmentTombstone(t *testing.T) {
	t.Parallel()
	s, tag, report := storetest.NewAuditedTagStore(t)
	assigned := storetest.MustAssignTag(t, s, tag.ID, report.ID, report.Revision)
	_, err := s.DeleteTag(t.Context(), tag.ID, assigned.Tag.Revision)
	require.NoError(t, err)
	replay, records, authority, scope := loadAuditReplayFixture(t, s)
	mutations, err := audithistory.AuditRecordsByOptionalSequence(records["canonical_mutation"], authority.Sequence)
	require.NoError(t, err)
	allocations, err := audithistory.AuditRecordsBySequence(records["allocation_entry"], authority.Sequence)
	require.NoError(t, err)
	entries, err := auditScopeRecordsByCount(records["scope_chain_entry"], scope)
	require.NoError(t, err)
	deltas := audithistory.AuditRecordsByDigest(records["attached_metadata_delta"])
	events, err := audithistory.AuditEventRecordsByID(records[audithistory.AuditEventField])
	require.NoError(t, err)
	usedDeltas, usedEvents := map[string]bool{}, map[string]bool{}
	require.NoError(t, replay.ApplyTagAssignment(
		s.Vault, mutations[2], allocations[2], entries[2],
		deltas, events, usedDeltas, usedEvents,
	))
	deleteDigest, err := audithistory.AuditDigestField(
		mutations[3].Record, "attached_metadata_change_digest",
	)
	require.NoError(t, err)
	malformed := deltas[deleteDigest]
	changes, err := audithistory.AuditRecordListField(malformed.Record, "changes")
	require.NoError(t, err)
	filtered := changes[:0]
	for _, change := range changes {
		kind, err := audithistory.AuditTextField(change, "record_kind")
		require.NoError(t, err)
		if kind != "tag_assignment" {
			filtered = append(filtered, change)
		}
	}
	malformed.Record = mustReplaceAuditRecordField(
		t, malformed.Record, "changes", audit.List(auditstore.AuditNestedValues(filtered)...),
	)
	deltas[deleteDigest] = malformed

	err = replay.ApplyTagDefinitionDelete(
		s.Vault, mutations[3], allocations[3], []string{scope.ScopeID},
		map[string]audithistory.StoredAuditRecord{scope.ScopeID: entries[3]},
		deltas, events, usedDeltas, usedEvents,
	)
	require.ErrorContains(t, err, "complete assignment set")
}

func TestAuditedTagDeleteReplayRetainsUsedDefinitionIdentity(t *testing.T) {
	t.Parallel()
	s, tag, _ := storetest.NewAuditedTagStore(t)
	_, err := s.DeleteTag(t.Context(), tag.ID, tag.Revision)
	require.NoError(t, err)
	replay, records, authority, _ := loadAuditReplayFixture(t, s)
	allocations, err := audithistory.AuditRecordsBySequence(records["allocation_entry"], authority.Sequence)
	require.NoError(t, err)
	deltas := audithistory.AuditRecordsByDigest(records["attached_metadata_delta"])
	require.NoError(t, replay.ApplyUnscopedTagDefinitionChange(
		s.Vault, allocations[2], deltas, map[string]bool{},
	))
	reused := tag
	reused.Name = "reused"
	definition, err := audithistory.TagDefinitionAuditRecord(reused)
	require.NoError(t, err)
	change, err := auditstore.MakeAttachedMetadataPresenceChange(definition, true)
	require.NoError(t, err)
	operationID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	operationValue, err := audit.UUID(operationID)
	require.NoError(t, err)
	delta, digest, err := auditstore.MakeAttachedMetadataDelta(operationValue, []audit.Record{change})
	require.NoError(t, err)

	_, err = replay.ValidateTagDefinitionDelta(
		operationID, digest.Text,
		map[string]audithistory.StoredAuditRecord{digest.Text: {Digest: digest.Text, Record: delta}},
		map[string]bool{},
	)
	require.ErrorContains(t, err, "reuses definition identity")
}

func loadAuditReplayFixture(
	t *testing.T, s *store.Store,
) (*audithistory.AuditedHistoryReplay, map[string][]audithistory.StoredAuditRecord, audithistory.InitialAuditAuthority, audithistory.InitialAuditScope) {
	t.Helper()
	authority, scope, err := loadInitialAuditProjection(t.Context(), s.DB)
	require.NoError(t, err)
	records, err := audithistory.LoadInitialAuditRecords(t.Context(), s.DB)
	require.NoError(t, err)
	initial, err := audithistory.SelectInitialAuditRecords(authority, scope, records)
	require.NoError(t, err)
	replay, err := audithistory.NewAuditedHistoryReplay(authority, scope, initial)
	require.NoError(t, err)
	return replay, records, authority, scope
}

func auditEventsForSequence(t *testing.T, s *store.Store, sequence int64) []audit.Record {
	t.Helper()
	records, err := audithistory.LoadInitialAuditRecords(t.Context(), s.DB)
	require.NoError(t, err)
	mutations, err := audithistory.AuditRecordsByOptionalSequence(records["canonical_mutation"], sequence)
	require.NoError(t, err)
	events, err := audithistory.AuditRecordListField(mutations[sequence].Record, "events")
	require.NoError(t, err)
	return events
}

func auditEventKinds(t *testing.T, events []audit.Record) []string {
	t.Helper()
	result := make([]string, len(events))
	for index, event := range events {
		var err error
		result[index], err = audithistory.AuditTextField(event, "event_kind")
		require.NoError(t, err)
	}
	return result
}

func auditEventNodeIDs(t *testing.T, events []audit.Record) []uint64 {
	t.Helper()
	result := make([]uint64, len(events))
	for index, event := range events {
		var err error
		result[index], err = audithistory.AuditUnsignedField(event, vaultrecord.MetadataNodeIDField)
		require.NoError(t, err)
	}
	return result
}

func appendMetadataTag(t *testing.T, input []byte, tag vaultrecord.Tag) []byte {
	t.Helper()
	encoded, err := json.Marshal(store.MetadataTag{
		Type: store.MetadataTagRecordType, ID: tag.ID, Name: tag.Name, Revision: tag.Revision,
	})
	require.NoError(t, err)
	lines := bytes.Split(bytes.TrimSpace(input), []byte{'\n'})
	for index, line := range lines {
		var header struct {
			Type string `json:"type"`
		}
		require.NoError(t, json.Unmarshal(line, &header))
		if header.Type != auditstore.MetadataAuditAuthorityType {
			continue
		}
		lines = append(lines, nil)
		copy(lines[index+1:], lines[index:])
		lines[index] = encoded
		return append(bytes.Join(lines, []byte{'\n'}), '\n')
	}
	t.Fatal("metadata export lacks audit authority")
	return nil
}
