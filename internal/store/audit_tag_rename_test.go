package store

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/audit"
)

func TestAuditedTagRenameRoundTripsAssignedDefinition(t *testing.T) {
	t.Parallel()
	s, tag, report := newAuditedTagStore(t)
	assigned := mustAssignTag(t, s, tag.ID, report.ID, report.Revision)

	renamed, err := s.RenameTag(t.Context(), tag.ID, assigned.Tag.Revision, "needs review")
	require.NoError(t, err)
	assert.Equal(t, "needs review", renamed.Name)
	assert.Equal(t, assigned.Tag.Revision+1, renamed.Revision)
	current := mustNode(t, s, report.ID)
	assert.Equal(t, assigned.Node.Revision+1, current.Revision)
	assert.Equal(t, "tag_rename", auditEventKindForSequence(t, s, 3))
	require.NoError(t, s.ValidateMetadata(t.Context()))

	assertAuditMetadataRoundTrip(t, s)
}

func TestAuditedTagRenameWithoutAuditedAssignmentsAdvancesOnlyAllocation(t *testing.T) {
	t.Parallel()
	s, tag, _ := newAuditedTagStore(t)
	renamed, err := s.RenameTag(t.Context(), tag.ID, tag.Revision, "renamed")
	require.NoError(t, err)
	assert.Equal(t, "renamed", renamed.Name)

	var sequence, allocations, scopeEntries, mutations, deltas int64
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT
		(SELECT operation_sequence_high_water FROM audit_authority),
		(SELECT allocation_entry_count FROM audit_authority),
		(SELECT entry_count FROM audit_scopes),
		(SELECT COUNT(*) FROM audit_records WHERE kind='canonical_mutation'),
		(SELECT COUNT(*) FROM audit_records WHERE kind='attached_metadata_delta')`,
	).Scan(&sequence, &allocations, &scopeEntries, &mutations, &deltas))
	assert.Equal(t, int64(2), sequence)
	assert.Equal(t, int64(2), allocations)
	assert.Equal(t, int64(1), scopeEntries)
	assert.Equal(t, int64(1), mutations)
	assert.Equal(t, int64(1), deltas)
	require.NoError(t, s.ValidateMetadata(t.Context()))
	assertAuditMetadataRoundTrip(t, s)
}

func TestAuditedTagRenamePreservesUnscopedTopology(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	seedMetadataRoundTrip(t, s)
	tag := mustTag(t, s, "reviewed")
	empty := mustNodeAt(t, s, "/Empty")
	assigned := mustAssignTag(t, s, tag.ID, empty.ID, empty.Revision)
	projects := mustNodeAt(t, s, "/Projects")
	seedInitialAuditAuthority(t, s, projects.ID)

	_, err := s.RenameTag(t.Context(), tag.ID, assigned.Tag.Revision, "renamed")
	require.NoError(t, err)
	current := mustNode(t, s, empty.ID)
	assert.Equal(t, assigned.Node.Revision+1, current.Revision)
	assert.Equal(t, assigned.Node.ModifiedAt, current.ModifiedAt)
	require.NoError(t, s.ValidateMetadata(t.Context()))
	assertAuditMetadataRoundTrip(t, s)
}

func TestAuditedTagRenameNoOpDoesNotAdvanceHistory(t *testing.T) {
	t.Parallel()
	s, tag, _ := newAuditedTagStore(t)
	unchanged, err := s.RenameTag(t.Context(), tag.ID, tag.Revision, tag.Name)
	require.NoError(t, err)
	assert.Equal(t, tag, unchanged)

	var sequence int64
	require.NoError(t, s.db.QueryRowContext(t.Context(),
		`SELECT operation_sequence_high_water FROM audit_authority`,
	).Scan(&sequence))
	assert.Equal(t, int64(1), sequence)
	require.NoError(t, s.ValidateMetadata(t.Context()))
}

func TestAuditedTagDefinitionChangesAdvanceEveryAffectedScope(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"rename", "delete"} {
		t.Run(name, func(t *testing.T) {
			s, tag, first, second := newMultiScopeAuditedTagStore(t)
			beforeScopes := auditScopeEntryCounts(t, s)
			var beforeSequence int64
			require.NoError(t, s.db.QueryRowContext(t.Context(),
				`SELECT operation_sequence_high_water FROM audit_authority`,
			).Scan(&beforeSequence))

			if name == "rename" {
				renamed, err := s.RenameTag(t.Context(), tag.ID, tag.Revision, "renamed")
				require.NoError(t, err)
				assert.Equal(t, "renamed", renamed.Name)
			} else {
				_, err := s.DeleteTag(t.Context(), tag.ID, tag.Revision)
				require.NoError(t, err)
				_, err = s.TagByID(t.Context(), tag.ID)
				require.ErrorIs(t, err, ErrNotFound)
			}
			for _, prior := range []Node{first, second} {
				node := mustNode(t, s, prior.ID)
				assert.Equal(t, prior.Revision+1, node.Revision)
			}
			var afterSequence int64
			require.NoError(t, s.db.QueryRowContext(t.Context(),
				`SELECT operation_sequence_high_water FROM audit_authority`,
			).Scan(&afterSequence))
			assert.Equal(t, beforeSequence+1, afterSequence)
			afterScopes := auditScopeEntryCounts(t, s)
			require.Len(t, afterScopes, len(beforeScopes))
			for scopeID, before := range beforeScopes {
				assert.Equal(t, before+1, afterScopes[scopeID])
			}
			events := auditEventsForSequence(t, s, afterSequence)
			if name == "rename" {
				require.Len(t, events, 2)
			} else {
				require.Len(t, events, 4)
			}
			assert.Equal(t, sortedStringKeys(beforeScopes), auditEventScopeIDs(t, events))
			require.NoError(t, s.ValidateMetadata(t.Context()))
			assertAuditMetadataRoundTrip(t, s)
		})
	}
}

func TestAuditedTagDefinitionChangesAcrossScopesRollBackAtomically(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"rename", "delete"} {
		t.Run(name, func(t *testing.T) {
			s, tag, first, second := newMultiScopeAuditedTagStore(t)
			beforeScopes := auditScopeEntryCounts(t, s)
			scopeIDs := sortedStringKeys(beforeScopes)
			require.Len(t, scopeIDs, 2)
			mustExec(t, s.db, fmt.Sprintf(`CREATE TRIGGER reject_second_scope_advance
				BEFORE UPDATE ON audit_scopes WHEN OLD.scope_id='%s' BEGIN
				SELECT RAISE(ABORT, 'forced second scope failure'); END`, scopeIDs[1]))
			var beforeSequence int64
			require.NoError(t, s.db.QueryRowContext(t.Context(),
				`SELECT operation_sequence_high_water FROM audit_authority`,
			).Scan(&beforeSequence))

			var err error
			if name == "rename" {
				_, err = s.RenameTag(t.Context(), tag.ID, tag.Revision, "renamed")
			} else {
				_, err = s.DeleteTag(t.Context(), tag.ID, tag.Revision)
			}
			require.ErrorContains(t, err, "forced second scope failure")
			current, err := s.TagByID(t.Context(), tag.ID)
			require.NoError(t, err)
			assert.Equal(t, tag, current)
			for _, prior := range []Node{first, second} {
				node := mustNode(t, s, prior.ID)
				assert.Equal(t, prior, node)
			}
			assert.Equal(t, beforeScopes, auditScopeEntryCounts(t, s))
			var afterSequence int64
			require.NoError(t, s.db.QueryRowContext(t.Context(),
				`SELECT operation_sequence_high_water FROM audit_authority`,
			).Scan(&afterSequence))
			assert.Equal(t, beforeSequence, afterSequence)
			require.NoError(t, s.ValidateMetadata(t.Context()))
		})
	}
}

func TestAuditedTagDefinitionReplayRejectsOmittedScopeFanout(t *testing.T) {
	t.Parallel()
	candidates := []replayedAuditedTagCandidate{
		{nodeID: 10, scopeID: "11111111-1111-4111-8111-111111111111"},
		{nodeID: 20, scopeID: "22222222-2222-4222-8222-222222222222"},
	}
	err := requireAuditedTagScopeFanout(
		"rename", []string{"11111111-1111-4111-8111-111111111111"}, candidates,
	)
	require.ErrorContains(t, err, "scope chains do not match assigned audited nodes")
}

func sortedStringKeys(values map[string]int64) []string {
	result := make([]string, 0, len(values))
	for value := range values {
		result = append(result, value)
	}
	slices.Sort(result)
	return result
}

func auditEventScopeIDs(t *testing.T, events []audit.Record) []string {
	t.Helper()
	seen := make(map[string]bool)
	for _, event := range events {
		scopeID, err := auditUUIDField(event, auditScopeIDField)
		require.NoError(t, err)
		seen[scopeID] = true
	}
	result := make([]string, 0, len(seen))
	for scopeID := range seen {
		result = append(result, scopeID)
	}
	slices.Sort(result)
	return result
}

func auditScopeEntryCounts(t *testing.T, s *Store) map[string]int64 {
	t.Helper()
	rows, err := s.db.QueryContext(t.Context(), `SELECT scope_id,entry_count FROM audit_scopes ORDER BY scope_id`)
	require.NoError(t, err)
	t.Cleanup(func() { _ = rows.Close() })
	result := make(map[string]int64)
	for rows.Next() {
		var scopeID string
		var count int64
		require.NoError(t, rows.Scan(&scopeID, &count))
		result[scopeID] = count
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	return result
}

func newMultiScopeAuditedTagStore(t *testing.T) (*Store, Tag, Node, Node) {
	t.Helper()
	s := newTestStore(t)
	seedMetadataRoundTrip(t, s)
	tag := mustTag(t, s, "shared")
	projects := mustNodeAt(t, s, "/Projects")
	firstPlan, err := s.PreviewInitialAudit(t.Context(), projects.ID, "api", nil)
	require.NoError(t, err)
	_, err = s.EnableInitialAudit(t.Context(), firstPlan)
	require.NoError(t, err)
	empty := mustNodeAt(t, s, "/Empty")
	secondPlan, err := s.PreviewInitialAudit(t.Context(), empty.ID, "api", nil)
	require.NoError(t, err)
	_, err = s.EnableInitialAudit(t.Context(), secondPlan)
	require.NoError(t, err)
	report := mustNodeAt(t, s, "/Projects/report.txt")
	first := mustAssignTag(t, s, tag.ID, report.ID, report.Revision)
	second := mustAssignTag(t, s, tag.ID, empty.ID, empty.Revision)
	return s, second.Tag, first.Node, second.Node
}

func TestAuditedTagRenameRollsBackDefinitionNodesAndHistory(t *testing.T) {
	t.Parallel()
	s, tag, report := newAuditedTagStore(t)
	assigned := mustAssignTag(t, s, tag.ID, report.ID, report.Revision)
	mustExec(t, s.db, `CREATE TRIGGER reject_audit_tag_rename_scope_advance
		BEFORE UPDATE ON audit_scopes BEGIN
		SELECT RAISE(ABORT, 'forced audit tag rename failure'); END`)

	_, err := s.RenameTag(t.Context(), tag.ID, assigned.Tag.Revision, "rollback")
	require.ErrorContains(t, err, "forced audit tag rename failure")
	currentTag, err := s.TagByID(t.Context(), tag.ID)
	require.NoError(t, err)
	assert.Equal(t, assigned.Tag, currentTag)
	currentNode := mustNode(t, s, report.ID)
	assert.Equal(t, assigned.Node.Revision, currentNode.Revision)
	var sequence int64
	require.NoError(t, s.db.QueryRowContext(t.Context(),
		`SELECT operation_sequence_high_water FROM audit_authority`,
	).Scan(&sequence))
	assert.Equal(t, int64(2), sequence)
	require.NoError(t, s.ValidateMetadata(t.Context()))
}

func TestAuditedTagRenameImportRejectsMismatchedCurrentDefinition(t *testing.T) {
	t.Parallel()
	s, tag, _ := newAuditedTagStore(t)
	_, err := s.RenameTag(t.Context(), tag.ID, tag.Revision, "renamed")
	require.NoError(t, err)
	exported := exportMetadata(t, s)
	malformed := rewriteMetadataTagName(t, exported, tag.ID, tag.Name)

	restored := newTestStore(t)
	err = restored.ImportMetadata(t.Context(), bytes.NewReader(malformed))
	require.ErrorContains(t, err, "replayed audit attachments do not match current metadata")
	var tagRows, auditRows int64
	require.NoError(t, restored.db.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM tags),
		(SELECT COUNT(*) FROM audit_records)`).Scan(&tagRows, &auditRows))
	assert.Zero(t, tagRows)
	assert.Zero(t, auditRows)
}

func TestAuditedTagRenameReplayRejectsOmittedMemberEffect(t *testing.T) {
	t.Parallel()
	s, tag, report := newAuditedTagStore(t)
	assigned := mustAssignTag(t, s, tag.ID, report.ID, report.Revision)
	_, err := s.RenameTag(t.Context(), tag.ID, assigned.Tag.Revision, "renamed")
	require.NoError(t, err)

	replay, records, authority, scope := loadAuditReplayFixture(t, s)
	mutations, err := auditRecordsByOptionalSequence(records["canonical_mutation"], authority.sequence)
	require.NoError(t, err)
	allocations, err := auditRecordsBySequence(records["allocation_entry"], authority.sequence)
	require.NoError(t, err)
	entries, err := auditScopeRecordsByCount(records["scope_chain_entry"], scope)
	require.NoError(t, err)
	deltas := auditRecordsByDigest(records["attached_metadata_delta"])
	events, err := auditEventRecordsByID(records[auditEventField])
	require.NoError(t, err)
	usedDeltas, usedEvents := map[string]bool{}, map[string]bool{}
	require.NoError(t, replay.applyTagAssignment(
		s.vaultID, mutations[2], allocations[2], entries[2],
		deltas, events, usedDeltas, usedEvents,
	))
	malformed := mutations[3]
	malformed.record = mustReplaceAuditRecordField(
		t, malformed.record, "events", audit.List(),
	)

	err = replay.applyTagDefinitionRename(
		s.vaultID, malformed, allocations[3], []string{scope.scopeID},
		map[string]storedAuditRecord{scope.scopeID: entries[3]},
		deltas, events, usedDeltas, usedEvents,
	)
	require.ErrorContains(t, err, "event set does not match assigned audited nodes")
}

// assertAuditMetadataRoundTrip requires that a restored backup exports the same
// bytes. It returns the backup and the restored vault.
func assertAuditMetadataRoundTrip(t *testing.T, s *Store) ([]byte, *Store) {
	t.Helper()
	exported := exportMetadata(t, s)
	restored := newTestStore(t)
	require.NoError(t, restored.ImportMetadata(t.Context(), bytes.NewReader(exported)))
	roundTrip := exportMetadata(t, restored)
	assert.Equal(t, exported, roundTrip)
	return exported, restored
}

func rewriteMetadataTagName(t *testing.T, input []byte, tagID, name string) []byte {
	t.Helper()
	lines := bytes.Split(bytes.TrimSpace(input), []byte{'\n'})
	found := false
	for index, line := range lines {
		var header struct {
			Type string `json:"type"`
		}
		require.NoError(t, json.Unmarshal(line, &header))
		if header.Type != "tag" {
			continue
		}
		var definition metadataTag
		require.NoError(t, json.Unmarshal(line, &definition))
		if definition.ID != tagID {
			continue
		}
		definition.Name = name
		encoded, err := json.Marshal(definition)
		require.NoError(t, err)
		lines[index] = encoded
		found = true
	}
	require.True(t, found)
	return append(bytes.Join(lines, []byte{'\n'}), '\n')
}
