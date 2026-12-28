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
)

func TestAuditedTagCreationRoundTripsBeforeAssignment(t *testing.T) {
	t.Parallel()
	s, _, report := storetest.NewAuditedTagStore(t)
	created := storetest.MustTag(t, s, "post-enrollment")
	assert.Equal(t, int64(1), created.Revision)
	assert.Zero(t, created.AssignmentCount)

	assigned := storetest.MustAssignTag(t, s, created.ID, report.ID, report.Revision)
	assert.True(t, assigned.Changed)
	require.NoError(t, s.ValidateMetadata(t.Context()))
	assert.Equal(t, "tag_assign", storetest.AuditEventKindForSequence(t, s, 3))

	var sequence, allocations, scopeEntries, mutations, deltas int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT operation_sequence_high_water FROM audit_authority),
		(SELECT allocation_entry_count FROM audit_authority),
		(SELECT entry_count FROM audit_scopes),
		(SELECT COUNT(*) FROM audit_records WHERE kind='canonical_mutation'),
		(SELECT COUNT(*) FROM audit_records WHERE kind='attached_metadata_delta')`,
	).Scan(&sequence, &allocations, &scopeEntries, &mutations, &deltas))
	assert.Equal(t, int64(3), sequence)
	assert.Equal(t, int64(3), allocations)
	assert.Equal(t, int64(2), scopeEntries)
	assert.Equal(t, int64(2), mutations)
	assert.Equal(t, int64(2), deltas)

	assertAuditMetadataRoundTrip(t, s)
}

func TestAuditedTagCreationNameConflictDoesNotAdvanceLineage(t *testing.T) {
	t.Parallel()
	s, existing, _ := storetest.NewAuditedTagStore(t)
	_, err := s.CreateTag(t.Context(), existing.Name)
	require.ErrorIs(t, err, corestore.ErrExists)

	var sequence, deltas int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT operation_sequence_high_water FROM audit_authority),
		(SELECT COUNT(*) FROM audit_records WHERE kind='attached_metadata_delta')`,
	).Scan(&sequence, &deltas))
	assert.Equal(t, int64(1), sequence)
	assert.Zero(t, deltas)
	require.NoError(t, s.ValidateMetadata(t.Context()))
}

func TestAuditedTagCreationRollsBackWithLineage(t *testing.T) {
	t.Parallel()
	s, _, _ := storetest.NewAuditedTagStore(t)
	storetest.MustExec(t, s.DB, `CREATE TRIGGER reject_tag_creation_authority_advance
		BEFORE UPDATE ON audit_authority BEGIN
		SELECT RAISE(ABORT, 'forced tag-creation failure'); END`)

	_, err := s.CreateTag(t.Context(), "rollback")
	require.ErrorContains(t, err, "forced tag-creation failure")
	_, err = s.TagByName(t.Context(), "rollback")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	var sequence, deltas int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT operation_sequence_high_water FROM audit_authority),
		(SELECT COUNT(*) FROM audit_records WHERE kind='attached_metadata_delta')`,
	).Scan(&sequence, &deltas))
	assert.Equal(t, int64(1), sequence)
	assert.Zero(t, deltas)
	require.NoError(t, s.ValidateMetadata(t.Context()))
}

func TestAuditedTagCreationImportRejectsMissingCurrentDefinition(t *testing.T) {
	t.Parallel()
	s, _, _ := storetest.NewAuditedTagStore(t)
	created := storetest.MustTag(t, s, "missing")
	exported := storetest.ExportMetadata(t, s)
	malformed := omitMetadataTagDefinition(t, exported, created.ID)

	restored := storetest.New(t)
	err := restored.ImportMetadata(t.Context(), bytes.NewReader(malformed))
	require.ErrorContains(t, err, "replayed audit attachments do not match current metadata")
	var tagRows, auditRows int64
	require.NoError(t, restored.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM tags),
		(SELECT COUNT(*) FROM audit_records)`).Scan(&tagRows, &auditRows))
	assert.Zero(t, tagRows)
	assert.Zero(t, auditRows)
}

func TestAuditedTagCreationReplayRejectsReusedIdentity(t *testing.T) {
	t.Parallel()
	s, existing, _ := storetest.NewAuditedTagStore(t)
	storetest.MustTag(t, s, "new")
	replay, records, authority, _ := loadAuditReplayFixture(t, s)
	allocations, err := audithistory.AuditRecordsBySequence(records["allocation_entry"], authority.Sequence)
	require.NoError(t, err)
	allocation := allocations[2]
	digest, err := audithistory.AuditDigestField(allocation.Record, "attached_metadata_change_digest")
	require.NoError(t, err)
	deltas := audithistory.AuditRecordsByDigest(records["attached_metadata_delta"])
	delta := deltas[digest]
	existingDefinition, err := audithistory.TagDefinitionAuditRecord(existing)
	require.NoError(t, err)
	change, err := auditstore.MakeAttachedMetadataPresenceChange(existingDefinition, true)
	require.NoError(t, err)
	delta.Record = mustReplaceAuditRecordField(
		t, delta.Record, "changes", audit.List(audit.Nested(change)),
	)
	deltas[digest] = delta

	_, err = replay.ValidateTagDefinitionDelta(
		mustAuditOperationID(t, allocation.Record),
		digest, deltas, map[string]bool{},
	)
	require.ErrorContains(t, err, "reuses definition identity")
}

func omitMetadataTagDefinition(t *testing.T, input []byte, tagID string) []byte {
	t.Helper()
	lines := bytes.Split(bytes.TrimSpace(input), []byte{'\n'})
	kept := lines[:0]
	found := false
	for _, line := range lines {
		var header struct {
			Type string `json:"type"`
		}
		require.NoError(t, json.Unmarshal(line, &header))
		if header.Type == "tag" {
			var definition store.MetadataTag
			require.NoError(t, json.Unmarshal(line, &definition))
			if definition.ID == tagID {
				found = true
				continue
			}
		}
		kept = append(kept, line)
	}
	require.True(t, found)
	return append(bytes.Join(kept, []byte{'\n'}), '\n')
}
