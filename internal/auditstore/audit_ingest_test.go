package auditstore_test

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func TestLegacyAuditedIngestCreationRoundTripsWithoutBindings(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.SeedMetadataRoundTrip(t, s)
	s.Vault = "99999999-9999-4999-8999-999999999999"
	storetest.MustExec(t, s.DB, `UPDATE vault_metadata SET vault_uid=?`, s.Vault)
	scope := storetest.MustNodeAt(t, s, "/Projects")
	storetest.SeedInitialAuditAuthority(t, s, scope.ID)

	run := photostore.IngestRun{Record: vaultrecord.MetadataIngest{
		Type: vaultrecord.MetadataIngestType, ID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		StartedAt: storetest.TestAuditTimestamp, SourceKind: "cli", SourceDesc: "Synthetic legacy ingest",
	}}
	operation := corestore.ContentVersionOperation{
		VersionID:   "dddddddd-dddd-4ddd-8ddd-dddddddddddd",
		OperationID: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
		RecordedAt:  storetest.TestAuditTimestamp,
	}
	var created corestore.Node
	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		prior, err := corestore.LiveDirTx(t.Context(), tx, scope.ID)
		if err != nil {
			return err
		}
		authority, scopes, _, err := s.LoadAuditedNodeAuthority(t.Context(), tx, scope.ID)
		if err != nil {
			return err
		}
		ingestAdded, err := s.EnsureIngestRunTx(t.Context(), tx, run)
		if err != nil {
			return err
		}
		var version corestore.ContentVersion
		created, version, err = s.CreateFileWithOperationTx(
			t.Context(), tx, scope.ID, "legacy-ingest.txt", storetest.FakeHash("ad0"), 13,
			"text/plain", operation,
		)
		if err != nil {
			return err
		}
		originalMtime := "2026-07-16T08:00:00Z"
		provenance := corestore.MetadataProvenance{
			Type: vaultrecord.MetadataProvenanceType, NodeID: created.ID, IngestID: run.ID(),
			OriginalPath: "/synthetic/legacy-ingest.txt", OriginalMTime: &originalMtime,
		}
		provenance.Identity, err = corestore.ProvenanceIdentity(provenance)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(t.Context(), `INSERT INTO provenance(
			identity,node_id,ingest_id,original_path,original_mtime,supersedes
		) VALUES(?,?,?,?,?,?)`, provenance.Identity, provenance.NodeID, provenance.IngestID,
			provenance.OriginalPath, provenance.OriginalMTime, provenance.Supersedes); err != nil {
			return err
		}
		resulting, err := corestore.NodeByIDTx(t.Context(), tx, scope.ID)
		if err != nil {
			return err
		}
		legacy, err := makeLegacyAuditedIngestCreationMetadata(
			run.Record, provenance, ingestAdded, operation.OperationID,
		)
		if err != nil {
			return err
		}
		return s.PersistAuditedNodeCreation(
			t.Context(), tx, authority, scopes, prior, resulting,
			created, version, operation.OperationID, operation.RecordedAt, &legacy,
		)
	}))
	require.NoError(t, s.ValidateMetadata(t.Context()))

	var bindings int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM provenance_version_bindings`).Scan(&bindings))
	assert.Zero(t, bindings)
	records, err := audithistory.LoadInitialAuditRecords(t.Context(), s.DB)
	require.NoError(t, err)
	mutations, err := audithistory.AuditRecordsByOptionalSequence(records["canonical_mutation"], 2)
	require.NoError(t, err)
	attachmentCount, err := audithistory.AuditUnsignedField(
		mutations[2].Record, audithistory.AuditAttachedMetadataChangeCountField,
	)
	require.NoError(t, err)
	assert.Equal(t, uint64(2), attachmentCount,
		"pre-binding creation history carries only ingest and provenance attachments")

	var exported, auditBefore bytes.Buffer
	require.NoError(t, s.ExportMetadata(t.Context(), &exported))
	require.NoError(t, auditstore.ExportAuditRecords(
		t.Context(), s.DB, auditstore.NewMetadataJSONWriter(&auditBefore),
	))
	assert.Equal(t, "32555732f581b4973572fc1186f8368c2c1b2c3779175513e87f621bed2dc40a",
		fmt.Sprintf("%x", sha256.Sum256(auditBefore.Bytes())))

	restored := storetest.RestoreMetadata(t, exported.Bytes())
	require.NoError(t, restored.DB.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM provenance_version_bindings`,
	).Scan(&bindings))
	assert.Zero(t, bindings)
	var roundTrip, auditAfter bytes.Buffer
	require.NoError(t, restored.ExportMetadata(t.Context(), &roundTrip))
	assert.Equal(t, exported.Bytes(), roundTrip.Bytes())
	require.NoError(t, auditstore.ExportAuditRecords(
		t.Context(), restored.DB, auditstore.NewMetadataJSONWriter(&auditAfter),
	))
	assert.Equal(t, auditBefore.Bytes(), auditAfter.Bytes(), "legacy audit hashes must survive import")
	restoredCreated := storetest.MustNodeAt(t, restored, "/Projects/legacy-ingest.txt")
	assert.Equal(t, created.ID, restoredCreated.ID)
}

func makeLegacyAuditedIngestCreationMetadata(
	ingest vaultrecord.MetadataIngest, provenance corestore.MetadataProvenance, ingestAdded bool, operationID string,
) (auditstore.AuditedCreationMetadata, error) {
	ingestRecord, err := audithistory.IngestAuditRecord(ingest)
	if err != nil {
		return auditstore.AuditedCreationMetadata{}, err
	}
	provenanceRecord, err := audithistory.ProvenanceAuditRecord(
		provenance.Identity, provenance.NodeID, provenance.IngestID,
		provenance.OriginalPath, auditstore.NullString(provenance.OriginalMTime), auditstore.NullString(provenance.Supersedes),
	)
	if err != nil {
		return auditstore.AuditedCreationMetadata{}, err
	}
	baseline := []audit.Record{ingestRecord, provenanceRecord}
	if err := audithistory.SortAuditRecordsByCanonicalIdentity(baseline, audithistory.AttachedAuditIdentity); err != nil {
		return auditstore.AuditedCreationMetadata{}, err
	}
	changes := make([]audit.Record, 0, 2)
	if ingestAdded {
		change, err := auditstore.MakeAttachedMetadataAddition(ingestRecord)
		if err != nil {
			return auditstore.AuditedCreationMetadata{}, err
		}
		changes = append(changes, change)
	}
	provenanceChange, err := auditstore.MakeAttachedMetadataAddition(provenanceRecord)
	if err != nil {
		return auditstore.AuditedCreationMetadata{}, err
	}
	changes = append(changes, provenanceChange)
	operationValue, err := audit.UUID(operationID)
	if err != nil {
		return auditstore.AuditedCreationMetadata{}, err
	}
	delta, digest, err := auditstore.MakeAttachedMetadataDelta(operationValue, changes)
	if err != nil {
		return auditstore.AuditedCreationMetadata{}, err
	}
	groupingID, err := audit.UUID(ingest.ID)
	if err != nil {
		return auditstore.AuditedCreationMetadata{}, err
	}
	return auditstore.AuditedCreationMetadata{
		GroupingID: groupingID, BaselineRecords: baseline, Changes: changes,
		Delta: delta, DeltaDigest: digest, Provenance: provenanceRecord,
	}, nil
}

func TestAuditedIngestRecordsProvenanceAndRoundTrips(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	scope := storetest.AuditProjects(t, s)

	run := storetest.MustIngestRun(t, s, "cli", "/source/reports")
	var runRows int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM ingests WHERE id=?`, run.ID(),
	).Scan(&runRows))
	assert.Zero(t, runRows, "preparing a run must not publish metadata authority")

	first, added, err := s.IngestFile(
		t.Context(), run, scope.ID, "first.txt", storetest.FakeHash("ad1"), 11,
		"text/plain", "/source/reports/first.txt", "2026-07-17T12:00:00Z",
	)
	require.NoError(t, err)
	require.True(t, added)
	second, added, err := s.IngestFile(
		t.Context(), run, scope.ID, "second.txt", storetest.FakeHash("ad2"), 12,
		"text/plain", "/source/reports/second.txt", "2026-07-17T12:00:01Z",
	)
	require.NoError(t, err)
	require.True(t, added)

	skipped, added, err := s.IngestFile(
		t.Context(), run, scope.ID, "second.txt", storetest.FakeHash("ad2"), 12,
		"text/plain", "/source/reports/second.txt", "2026-07-17T12:00:01Z",
	)
	require.NoError(t, err)
	assert.False(t, added)
	assert.Equal(t, second.ID, skipped.ID)
	require.NoError(t, s.ValidateMetadata(t.Context()))

	var ingests, provenance, sequence, membership int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM ingests WHERE id=?),
		(SELECT COUNT(*) FROM provenance WHERE ingest_id=?),
		(SELECT operation_sequence_high_water FROM audit_authority),
		(SELECT COUNT(*) FROM audit_memberships WHERE node_id IN (?,?))`,
		run.ID(), run.ID(), first.ID, second.ID,
	).Scan(&ingests, &provenance, &sequence, &membership))
	assert.Equal(t, int64(1), ingests)
	assert.Equal(t, int64(2), provenance)
	assert.Equal(t, int64(3), sequence)
	assert.Equal(t, int64(2), membership)

	rows, err := s.DB.QueryContext(t.Context(), `SELECT record_json FROM audit_records
		WHERE kind='canonical_mutation' AND operation_sequence>1 ORDER BY operation_sequence`)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var attachmentCounts []uint64
	for rows.Next() {
		var raw []byte
		require.NoError(t, rows.Scan(&raw))
		record, err := audit.UnmarshalJSONRecord(raw)
		require.NoError(t, err)
		groupingID, err := audithistory.AuditUUIDField(record, "grouping_id")
		require.NoError(t, err)
		assert.Equal(t, run.ID(), groupingID)
		count, err := audithistory.AuditUnsignedField(record, audithistory.AuditAttachedMetadataChangeCountField)
		require.NoError(t, err)
		attachmentCounts = append(attachmentCounts, count)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []uint64{3, 2}, attachmentCounts)
	for _, node := range []corestore.Node{first, second} {
		bindings, err := s.ProvenanceVersionBindings(t.Context(), node.CurrentVersionID)
		require.NoError(t, err)
		require.Len(t, bindings, 1)
		assert.Equal(t, run.Record.StartedAt, bindings[0].ObservedAt)
		assert.Equal(t, vaultrecord.ProvenanceVersionBindingBasis, bindings[0].BasisRef)
	}

	exported, restored := assertAuditMetadataRoundTrip(t, s)
	assert.Contains(t, string(exported), `"type":"provenance_version_binding"`)
	restoredBindings, err := restored.ProvenanceVersionBindings(t.Context(), first.CurrentVersionID)
	require.NoError(t, err)
	assert.Len(t, restoredBindings, 1)
}

func TestAuditedIngestRollsBackFileAndAttachments(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	scope := storetest.AuditProjects(t, s)
	run := storetest.MustIngestRun(t, s, "cli", "/source")
	var dirtyRowsBefore int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM document_event_dirty`).Scan(&dirtyRowsBefore))
	storetest.MustExec(t, s.DB, `CREATE TRIGGER reject_ingest_scope_advance
		BEFORE UPDATE ON audit_scopes BEGIN
		SELECT RAISE(ABORT, 'forced audited ingest failure'); END`)

	_, _, err := s.IngestFile(
		t.Context(), run, scope.ID, "rollback.txt", storetest.FakeHash("ad3"), 7,
		"text/plain", "/source/rollback.txt", "",
	)
	require.ErrorContains(t, err, "forced audited ingest failure")
	_, err = s.NodeByPath(t.Context(), "/Projects/rollback.txt")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	var ingestRows, provenanceRows, bindingRows, dirtyRows, orphanDirtyRows int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM ingests WHERE id=?),
		(SELECT COUNT(*) FROM provenance WHERE ingest_id=?),
		(SELECT COUNT(*) FROM provenance_version_bindings b
		 JOIN provenance p ON p.identity=b.provenance_identity WHERE p.ingest_id=?),
		(SELECT COUNT(*) FROM document_event_dirty),
		(SELECT COUNT(*) FROM document_event_dirty d LEFT JOIN content_versions cv
		 ON cv.version_id=d.content_version_id WHERE cv.version_id IS NULL)`,
		run.ID(), run.ID(), run.ID(),
	).Scan(&ingestRows, &provenanceRows, &bindingRows, &dirtyRows, &orphanDirtyRows))
	assert.Zero(t, ingestRows)
	assert.Zero(t, provenanceRows)
	assert.Zero(t, bindingRows)
	assert.Equal(t, dirtyRowsBefore, dirtyRows,
		"a rejected creation must roll back the new version's dirty row")
	assert.Zero(t, orphanDirtyRows)
}

func TestAuditedIngestImportRejectsOmittedProvenance(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	scope := storetest.AuditProjects(t, s)
	run := storetest.MustIngestRun(t, s, "cli", "/source")
	created, added, err := s.IngestFile(
		t.Context(), run, scope.ID, "missing.txt", storetest.FakeHash("ad4"), 9,
		"text/plain", "/source/missing.txt", "",
	)
	require.NoError(t, err)
	require.True(t, added)
	exported := storetest.ExportMetadata(t, s)
	malformed := omitMetadataProvenance(t, exported, created.ID)

	restored := storetest.New(t)
	err = restored.ImportMetadata(t.Context(), bytes.NewReader(malformed))
	require.ErrorContains(t, err, "replayed audit attachments do not match current metadata")
	var auditRows int64
	require.NoError(t, restored.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM audit_records`).Scan(&auditRows))
	assert.Zero(t, auditRows)
}

func TestAuditReplayRejectsGenesisProvenanceFromLaterIngest(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	scopeNode := storetest.AuditProjects(t, s)
	run := storetest.MustIngestRun(t, s, "cli", "/later")
	_, added, err := s.IngestFile(
		t.Context(), run, scopeNode.ID, "later.txt", storetest.FakeHash("ad5"), 10,
		"text/plain", "/later/later.txt", "",
	)
	require.NoError(t, err)
	require.True(t, added)

	authority, scope, err := loadInitialAuditProjection(t.Context(), s.DB)
	require.NoError(t, err)
	records, err := audithistory.LoadInitialAuditRecords(t.Context(), s.DB)
	require.NoError(t, err)
	initial, err := audithistory.SelectInitialAuditRecords(authority, scope, records)
	require.NoError(t, err)
	deltaChanges, err := audithistory.AuditRecordListField(records["attached_metadata_delta"][0].Record, "changes")
	require.NoError(t, err)
	var laterProvenance audit.Record
	for _, change := range deltaChanges {
		post, postErr := audithistory.AuditNestedField(change, "post")
		require.NoError(t, postErr)
		if post.Kind == vaultrecord.MetadataProvenanceType {
			laterProvenance = post
		}
	}
	require.Equal(t, vaultrecord.MetadataProvenanceType, laterProvenance.Kind)

	genesis := initial["attached_metadata_genesis"][0]
	genesisAttachments, err := audithistory.AuditRecordListField(genesis.Record, "records")
	require.NoError(t, err)
	genesisAttachments = append(genesisAttachments, laterProvenance)
	genesis.Record, err = audithistory.ReplaceAuditRecordField(
		genesis.Record, "records", audit.List(auditstore.AuditNestedValues(genesisAttachments)...),
	)
	require.NoError(t, err)
	initial["attached_metadata_genesis"][0] = genesis

	_, err = audithistory.NewAuditedHistoryReplay(authority, scope, initial)
	require.ErrorContains(t, err, "genesis provenance references missing ingest "+run.ID())
}

func omitMetadataProvenance(t *testing.T, input []byte, nodeID int64) []byte {
	t.Helper()
	lines := bytes.Split(bytes.TrimSpace(input), []byte{'\n'})
	kept := lines[:0]
	found := false
	for _, line := range lines {
		var header struct {
			Type string `json:"type"`
		}
		require.NoError(t, json.Unmarshal(line, &header))
		if header.Type == vaultrecord.MetadataProvenanceType {
			var provenance corestore.MetadataProvenance
			require.NoError(t, json.Unmarshal(line, &provenance))
			if provenance.NodeID == nodeID {
				found = true
				continue
			}
		}
		kept = append(kept, line)
	}
	require.True(t, found)
	return append(bytes.Join(kept, []byte{'\n'}), '\n')
}
