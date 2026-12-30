package auditstore_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func TestAuditedContentReplacementAdvancesPortableAuthority(t *testing.T) {
	t.Parallel()
	source := storetest.New(t)
	storetest.AuditProjects(t, source)
	file := storetest.MustNodeAt(t, source, "/Projects/report.txt")

	updated, version := storetest.MustReplace(t, source, file.ID, file.Revision, storetest.FakeHash("d4"), 14, "text/markdown")
	assert.Equal(t, file.Revision+1, updated.Revision)
	assert.Equal(t, version.ID, updated.CurrentVersionID)
	assert.Equal(t, "content_replace", version.TransitionKind)

	var sequence, allocationCount, scopeCount, recordCount int64
	require.NoError(t, source.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT operation_sequence_high_water FROM audit_authority),
		(SELECT allocation_entry_count FROM audit_authority),
		(SELECT entry_count FROM audit_scopes),
		(SELECT COUNT(*) FROM audit_records)`).Scan(
		&sequence, &allocationCount, &scopeCount, &recordCount,
	))
	assert.Equal(t, int64(2), sequence)
	assert.Equal(t, int64(2), allocationCount)
	assert.Equal(t, int64(2), scopeCount)
	assert.Equal(t, int64(12), recordCount)

	_, restored := assertAuditMetadataRoundTrip(t, source)

	restoredFile := storetest.MustNodeAt(t, restored, "/Projects/report.txt")
	assert.Equal(t, updated.CurrentVersionID, restoredFile.CurrentVersionID)
	versions, total, err := restored.ContentVersions(t.Context(), file.ID, 10, 0)
	require.NoError(t, err)
	assert.Equal(t, 3, total)
	require.Len(t, versions, 3)
	assert.Equal(t, version.ID, versions[0].ID)
}

func TestAuditedContentRevertAdvancesPortableAuthority(t *testing.T) {
	t.Parallel()
	source := storetest.New(t)
	storetest.AuditProjects(t, source)
	file := storetest.MustNodeAt(t, source, "/Projects/report.txt")

	updated, version, revertedFrom, err := source.RevertContent(
		t.Context(), file.ID, file.Revision, storetest.MetadataVersionOld,
	)
	require.NoError(t, err)
	assert.Equal(t, file.Revision+1, updated.Revision)
	assert.Equal(t, version.ID, updated.CurrentVersionID)
	assert.Equal(t, "content_revert", version.TransitionKind)
	require.NotNil(t, version.SourceVersionID)
	assert.Equal(t, storetest.MetadataVersionOld, *version.SourceVersionID)
	assert.Equal(t, storetest.MetadataVersionOld, revertedFrom.ID)
	assert.Equal(t, revertedFrom.BlobHash, version.BlobHash)
	assert.Equal(t, revertedFrom.Size, version.Size)
	assert.Equal(t, revertedFrom.MimeType, version.MimeType)

	assertAuditMetadataRoundTrip(t, source)

	replay, records, authority, _ := loadAuditReplayFixture(t, source)
	mutations, err := audithistory.AuditRecordsBySequence(records["canonical_mutation"], authority.Sequence)
	require.NoError(t, err)
	events, err := audithistory.AuditRecordListField(mutations[2].Record, "events")
	require.NoError(t, err)
	require.Len(t, events, 1)
	post, err := audithistory.AuditNestedField(events[0], "post")
	require.NoError(t, err)
	nodeID, err := audithistory.AuditUnsignedField(events[0], vaultrecord.MetadataNodeIDField)
	require.NoError(t, err)
	priorRevision, err := audithistory.AuditUnsignedField(replay.States[nodeID], "node_revision")
	require.NoError(t, err)
	priorVersionID, err := audithistory.AuditUUIDField(replay.Versions[storetest.MetadataVersionCurrent], "version_id")
	require.NoError(t, err)
	require.NoError(t, replay.ValidateContentTransitionSource(
		events[0], post, "content_revert", nodeID, priorVersionID, priorRevision,
	))
	tamperedPost, err := audithistory.ReplaceAuditRecordField(
		post, "blob_hash", mustAuditDigest(t, storetest.FakeHash("deadbeef")),
	)
	require.NoError(t, err)
	require.ErrorContains(t, replay.ValidateContentTransitionSource(
		events[0], tamperedPost, "content_revert", nodeID, priorVersionID, priorRevision,
	), "bytes do not match")
}

func TestAuditedContentRevertRejectsMissingPhysicalAuthority(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.SeedMetadataRoundTrip(t, s)
	storetest.MustExec(t, s.DB, `DELETE FROM blob_locations WHERE blob_hash=?`, storetest.MetadataHashVersion)
	scope := storetest.MustNodeAt(t, s, "/Projects")
	storetest.SeedInitialAuditAuthority(t, s, scope.ID)
	file := storetest.MustNodeAt(t, s, "/Projects/report.txt")

	revertedNode, revertedVersion, revertedSource, err := s.RevertContent(
		t.Context(), file.ID, file.Revision, storetest.MetadataVersionOld,
	)
	require.ErrorIs(t, err, corestore.ErrPhysicalAuthorityMissing)
	assert.Empty(t, revertedNode.Kind)
	assert.Empty(t, revertedVersion.ID)
	assert.Empty(t, revertedSource.ID)
	unchanged := storetest.MustNode(t, s, file.ID)
	assert.Equal(t, file.Revision, unchanged.Revision)
	assert.Equal(t, file.CurrentVersionID, unchanged.CurrentVersionID)
}

func TestAuditedVaultRejectsRevertOutsideScope(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.SeedMetadataRoundTrip(t, s)
	empty := storetest.MustNodeAt(t, s, "/Empty")
	outside := storetest.MustFile(t, s, empty.ID, "outside.txt", storetest.FakeHash("aa11"), 11, "text/plain")
	priorVersionID := outside.CurrentVersionID
	outside, _ = storetest.MustReplace(t, s, outside.ID, outside.Revision, storetest.FakeHash("bb22"), 12, "text/plain")
	projects := storetest.MustNodeAt(t, s, "/Projects")
	storetest.SeedInitialAuditAuthority(t, s, projects.ID)

	revertedNode, revertedVersion, revertedSource, err := s.RevertContent(
		t.Context(), outside.ID, outside.Revision, priorVersionID,
	)
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
	assert.Zero(t, revertedNode)
	assert.Zero(t, revertedVersion)
	assert.Zero(t, revertedSource)
	unchanged := storetest.MustNode(t, s, outside.ID)
	assert.Equal(t, outside, unchanged)
}

func TestAuditedContentRevertRollsBackWholeOperation(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.AuditProjects(t, s)
	file := storetest.MustNodeAt(t, s, "/Projects/report.txt")
	storetest.MustExec(t, s.DB, `CREATE TRIGGER reject_audit_revert_scope_advance
		BEFORE UPDATE ON audit_scopes BEGIN
		SELECT RAISE(ABORT, 'forced audit revert failure'); END`)

	revertedNode, revertedVersion, revertedSource, err := s.RevertContent(
		t.Context(), file.ID, file.Revision, storetest.MetadataVersionOld,
	)
	require.ErrorContains(t, err, "forced audit revert failure")
	assert.Zero(t, revertedNode)
	assert.Zero(t, revertedVersion)
	assert.Zero(t, revertedSource)
	unchanged := storetest.MustNode(t, s, file.ID)
	assert.Equal(t, file, unchanged)
	var versions, records int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM content_versions WHERE node_id=?),
		(SELECT COUNT(*) FROM audit_records)`, file.ID).Scan(&versions, &records))
	assert.Equal(t, int64(2), versions)
	assert.Equal(t, int64(8), records)
}

func TestAuditedContentTransitionsChainMultipleOperations(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.AuditProjects(t, s)
	file := storetest.MustNodeAt(t, s, "/Projects/report.txt")

	var firstReplacementID string
	for index, replacement := range []struct {
		hash string
		size int64
		mime string
	}{
		{storetest.FakeHash("d4"), 14, "text/markdown"},
		{storetest.FakeHash("e5"), 23, "application/pdf"},
	} {
		var version corestore.ContentVersion
		var err error
		file, version, err = s.ReplaceContent(
			t.Context(), file.ID, file.Revision,
			replacement.hash, replacement.size, replacement.mime,
		)
		require.NoError(t, err, index)
		if index == 0 {
			firstReplacementID = version.ID
		}
	}
	file, reverted, source, err := s.RevertContent(
		t.Context(), file.ID, file.Revision, firstReplacementID,
	)
	require.NoError(t, err)
	assert.Equal(t, firstReplacementID, source.ID)
	require.NotNil(t, reverted.SourceVersionID)
	assert.Equal(t, firstReplacementID, *reverted.SourceVersionID)
	assert.Equal(t, reverted.ID, file.CurrentVersionID)

	var sequence, records int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT operation_sequence_high_water FROM audit_authority),
		(SELECT COUNT(*) FROM audit_records)`).Scan(&sequence, &records))
	assert.Equal(t, int64(4), sequence)
	assert.Equal(t, int64(20), records)
	require.NoError(t, s.ExportMetadata(t.Context(), &bytes.Buffer{}))
}

func TestAuditedVaultRejectsReplacementOutsideScope(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.SeedMetadataRoundTrip(t, s)
	empty := storetest.MustNodeAt(t, s, "/Empty")
	outside := storetest.MustFile(t, s, empty.ID, "outside.txt", storetest.FakeHash("d4"), 14, "text/plain")
	scope := storetest.MustNodeAt(t, s, "/Projects")
	storetest.SeedInitialAuditAuthority(t, s, scope.ID)
	require.ErrorIs(t,
		s.CheckContentReplacementTarget(t.Context(), outside.ID, outside.Revision),
		corestore.ErrAuditMutationUnsupported,
	)

	_, _, err := s.ReplaceContent(
		t.Context(), outside.ID, outside.Revision, storetest.FakeHash("e5"), 23, "text/markdown",
	)
	require.ErrorContains(t, err, "is not in an audit scope")
	unchanged := storetest.MustNode(t, s, outside.ID)
	assert.Equal(t, outside, unchanged)
	var candidateBlobs int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM blobs WHERE hash=?`, storetest.FakeHash("e5"),
	).Scan(&candidateBlobs))
	assert.Zero(t, candidateBlobs)
}

func TestAuditedContentReplacementImportRejectsFinalStateDivergence(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.AuditProjects(t, s)
	file := storetest.MustNodeAt(t, s, "/Projects/report.txt")
	storetest.MustReplace(t, s, file.ID, file.Revision, storetest.FakeHash("d4"), 14, "text/markdown")
	exported := storetest.ExportMetadata(t, s)

	divergent := mutateMetadataNodeRecord(t, exported, file.ID, func(node *store.MetadataNode) {
		node.ModifiedAt = "2026-01-09T00:00:00.000000000Z"
	})
	restored := storetest.New(t)
	err := restored.ImportMetadata(t.Context(), bytes.NewReader(divergent))
	require.ErrorContains(t, err, "replayed audit topology does not match")
	var auditRows int64
	require.NoError(t, restored.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM audit_records`).Scan(&auditRows))
	assert.Zero(t, auditRows)
}

func TestAuditedContentReplacementRollsBackWholeOperation(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.AuditProjects(t, s)
	file := storetest.MustNodeAt(t, s, "/Projects/report.txt")
	storetest.MustExec(t, s.DB, `CREATE TRIGGER reject_audit_scope_advance
		BEFORE UPDATE ON audit_scopes BEGIN
		SELECT RAISE(ABORT, 'forced audit replacement failure'); END`)

	_, _, err := s.ReplaceContent(
		t.Context(), file.ID, file.Revision, storetest.FakeHash("d4"), 14, "text/markdown",
	)
	require.ErrorContains(t, err, "forced audit replacement failure")

	unchanged := storetest.MustNode(t, s, file.ID)
	assert.Equal(t, file, unchanged)
	var versions, records, candidateBlobs int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM content_versions WHERE node_id=?),
		(SELECT COUNT(*) FROM audit_records),
		(SELECT COUNT(*) FROM blobs WHERE hash=?)`, file.ID, storetest.FakeHash("d4")).Scan(
		&versions, &records, &candidateBlobs,
	))
	assert.Equal(t, int64(2), versions)
	assert.Equal(t, int64(8), records)
	assert.Zero(t, candidateBlobs)
}

func mutateMetadataNodeRecord(t *testing.T, input []byte, nodeID int64, mutate func(*store.MetadataNode)) []byte {
	t.Helper()
	return storetest.EditMetadataRecord(t, input, "node", mutate, func(node store.MetadataNode) bool { return node.ID == nodeID })
}
