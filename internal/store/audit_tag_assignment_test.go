package store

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
	"go.kenn.io/docbank/internal/vaultrecord"
)

func TestAuditedTagAssignmentRoundTrips(t *testing.T) {
	t.Parallel()
	s, tag, report := newAuditedTagStore(t)
	assigned, err := s.AssignTagPath(t.Context(), tag.ID, "/Projects/report.txt")
	require.NoError(t, err)
	assert.True(t, assigned.Changed)
	assert.Equal(t, report.Revision+1, assigned.Node.Revision)
	assert.Equal(t, tag.Revision+1, assigned.Tag.Revision)
	assert.Equal(t, 1, assigned.Tag.AssignmentCount)
	require.NoError(t, s.ValidateMetadata(t.Context()))
	assert.Equal(t, "tag_assign", auditEventKindForSequence(t, s, 2))

	unassigned, err := s.UnassignTag(
		t.Context(), tag.ID, assigned.Node.ID, assigned.Node.Revision,
	)
	require.NoError(t, err)
	assert.True(t, unassigned.Changed)
	assert.Equal(t, assigned.Node.Revision+1, unassigned.Node.Revision)
	assert.Equal(t, assigned.Tag.Revision+1, unassigned.Tag.Revision)
	assert.Zero(t, unassigned.Tag.AssignmentCount)
	require.NoError(t, s.ValidateMetadata(t.Context()))
	assert.Equal(t, "tag_unassign", auditEventKindForSequence(t, s, 3))

	assertAuditMetadataRoundTrip(t, s)
}

func TestAuditedTagAssignmentNoOpDoesNotAdvanceHistory(t *testing.T) {
	t.Parallel()
	s, tag, report := newAuditedTagStore(t)
	assigned := mustAssignTag(t, s, tag.ID, report.ID, report.Revision)
	var before int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT operation_sequence_high_water FROM audit_authority`,
	).Scan(&before))

	repeated := mustAssignTag(t, s, tag.ID, report.ID, assigned.Node.Revision)
	assert.False(t, repeated.Changed)
	assert.Equal(t, assigned.Node.Revision, repeated.Node.Revision)
	var after int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT operation_sequence_high_water FROM audit_authority`,
	).Scan(&after))
	assert.Equal(t, before, after)
	require.NoError(t, s.ValidateMetadata(t.Context()))
}

func TestAuditedTagAssignmentOutsideScopeRollsBack(t *testing.T) {
	t.Parallel()
	s, tag, _ := newAuditedTagStore(t)
	empty := mustNodeAt(t, s, "/Empty")

	changed, err := s.AssignTag(t.Context(), tag.ID, empty.ID, empty.Revision)
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
	assert.Zero(t, changed)
	unchanged := mustNode(t, s, empty.ID)
	assert.Equal(t, empty.Revision, unchanged.Revision)
	currentTag, err := s.TagByID(t.Context(), tag.ID)
	require.NoError(t, err)
	assert.Equal(t, tag.Revision, currentTag.Revision)
	assert.Zero(t, currentTag.AssignmentCount)
	require.NoError(t, s.ValidateMetadata(t.Context()))
}

func TestAuditedTagAssignmentRollsBackWithHistory(t *testing.T) {
	t.Parallel()
	s, tag, report := newAuditedTagStore(t)
	mustExec(t, s.DB, `CREATE TRIGGER reject_audit_tag_scope_advance
		BEFORE UPDATE ON audit_scopes BEGIN
		SELECT RAISE(ABORT, 'forced audit tag failure'); END`)

	changed, err := s.AssignTag(t.Context(), tag.ID, report.ID, report.Revision)
	require.ErrorContains(t, err, "forced audit tag failure")
	assert.Zero(t, changed)
	unchanged := mustNode(t, s, report.ID)
	assert.Equal(t, report.Revision, unchanged.Revision)
	currentTag, err := s.TagByID(t.Context(), tag.ID)
	require.NoError(t, err)
	assert.Equal(t, tag.Revision, currentTag.Revision)
	assert.Zero(t, currentTag.AssignmentCount)
	var sequence int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT operation_sequence_high_water FROM audit_authority`,
	).Scan(&sequence))
	assert.Equal(t, int64(1), sequence)
	require.NoError(t, s.ValidateMetadata(t.Context()))
}

func TestAuditedTagAssignmentReplayRejectsRetargetedNode(t *testing.T) {
	t.Parallel()
	s, tag, report := newAuditedTagStore(t)
	mustAssignTag(t, s, tag.ID, report.ID, report.Revision)
	replay, records, authority, _ := loadAuditReplayFixture(t, s)
	mutations, err := audithistory.AuditRecordsBySequence(records["canonical_mutation"], authority.Sequence)
	require.NoError(t, err)
	mutation := mutations[2]
	digest, err := audithistory.AuditDigestField(mutation.Record, "attached_metadata_change_digest")
	require.NoError(t, err)
	deltas := audithistory.AuditRecordsByDigest(records["attached_metadata_delta"])
	delta := deltas[digest]
	empty := mustNodeAt(t, s, "/Empty")
	retargeted, err := auditstore.AuditTagAssignmentRecord(tag.ID, empty.ID)
	require.NoError(t, err)
	change, err := auditstore.MakeAttachedMetadataPresenceChange(retargeted, true)
	require.NoError(t, err)
	delta.Record = mustReplaceAuditRecordField(
		t, delta.Record, "changes", audit.List(audit.Nested(change)),
	)
	deltas[digest] = delta

	_, err = replay.ValidateTagAssignmentDelta(
		mutation.Record, mustAuditOperationID(t, mutation.Record),
		deltas, map[string]bool{},
	)
	require.ErrorContains(t, err, "unaudited node")
}

func TestAuditedTagAssignmentImportRejectsMissingCurrentAssignment(t *testing.T) {
	t.Parallel()
	s, tag, report := newAuditedTagStore(t)
	mustAssignTag(t, s, tag.ID, report.ID, report.Revision)
	exported := exportMetadata(t, s)
	malformed := omitMetadataTagAssignment(t, exported, tag.ID, report.ID)

	restored := newTestStore(t)
	err := restored.ImportMetadata(t.Context(), bytes.NewReader(malformed))
	require.ErrorContains(t, err, "replayed audit attachments do not match current metadata")
	var assignmentRows, auditRows int64
	require.NoError(t, restored.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM node_tags),
		(SELECT COUNT(*) FROM audit_records)`).Scan(&assignmentRows, &auditRows))
	assert.Zero(t, assignmentRows)
	assert.Zero(t, auditRows)
}

func newAuditedTagStore(t *testing.T) (*Store, vaultrecord.Tag, corestore.Node) {
	t.Helper()
	s := newTestStore(t)
	seedMetadataRoundTrip(t, s)
	tag := mustTag(t, s, "reviewed")
	projects := mustNodeAt(t, s, "/Projects")
	report := mustNodeAt(t, s, "/Projects/report.txt")
	seedInitialAuditAuthority(t, s, projects.ID)
	return s, tag, report
}

func auditEventKindForSequence(t *testing.T, s *Store, sequence int64) string {
	t.Helper()
	records, err := audithistory.LoadInitialAuditRecords(t.Context(), s.DB)
	require.NoError(t, err)
	mutations, err := audithistory.AuditRecordsByOptionalSequence(records["canonical_mutation"], sequence)
	require.NoError(t, err)
	events, err := audithistory.AuditRecordListField(mutations[sequence].Record, "events")
	require.NoError(t, err)
	require.Len(t, events, 1)
	kind, err := audithistory.AuditTextField(events[0], "event_kind")
	require.NoError(t, err)
	return kind
}

func omitMetadataTagAssignment(
	t *testing.T, input []byte, tagID string, nodeID int64,
) []byte {
	t.Helper()
	lines := bytes.Split(bytes.TrimSpace(input), []byte{'\n'})
	kept := lines[:0]
	found := false
	for _, line := range lines {
		var header struct {
			Type string `json:"type"`
		}
		require.NoError(t, json.Unmarshal(line, &header))
		if header.Type == "node_tag" {
			var assignment metadataNodeTag
			require.NoError(t, json.Unmarshal(line, &assignment))
			if assignment.TagID == tagID && assignment.NodeID == nodeID {
				found = true
				continue
			}
		}
		kept = append(kept, line)
	}
	require.True(t, found)
	return append(bytes.Join(kept, []byte{'\n'}), '\n')
}
