package auditstore_test

import (
	"bytes"
	"context"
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
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func TestAuditedProvenanceAppendAndSupersessionRoundTrip(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.SeedMetadataRoundTrip(t, s)
	scope := storetest.MustNodeAt(t, s, "/Projects")
	node := storetest.MustNodeAt(t, s, "/Projects/report.txt")
	storetest.SeedInitialAuditAuthority(t, s, scope.ID)

	mtime := "2026-08-26T12:00:00Z"
	first, err := s.AppendNodeProvenance(t.Context(), corestore.ProvenanceAppendInput{
		NodeID: node.ID, IfRevision: node.Revision, SourceKind: "agent",
		SourceDescription: "triage", OriginalPath: "opaque://report", OriginalMTime: &mtime,
	})
	require.NoError(t, err)
	assert.Equal(t, node.Revision+1, first.Node.Revision)
	assert.Equal(t, "provenance_add", storetest.AuditEventKindForSequence(t, s, 2))

	second, err := s.AppendNodeProvenance(t.Context(), corestore.ProvenanceAppendInput{
		NodeID: node.ID, IfRevision: first.Node.Revision, SourceKind: "agent",
		SourceDescription: "reconcile", OriginalPath: "opaque://report-corrected",
		Supersedes: &first.Fact.Identity,
	})
	require.NoError(t, err)
	assert.Equal(t, first.Node.Revision+1, second.Node.Revision)
	assert.Equal(t, "provenance_supersede", storetest.AuditEventKindForSequence(t, s, 3))
	page, err := s.NodeProvenance(t.Context(), node.ID, 10, 0)
	require.NoError(t, err)
	require.Len(t, page.Items, 3)
	assert.False(t, findProvenanceFact(page.Items, first.Fact.Identity).Active)
	assert.True(t, findProvenanceFact(page.Items, second.Fact.Identity).Active)
	history, err := s.AuditHistory(t.Context(), node.ID, 10, "")
	require.NoError(t, err)
	var supersession auditstore.AuditEvent
	for _, event := range history.Items {
		if event.Kind == "provenance_supersede" {
			supersession = event
			break
		}
	}
	require.NotNil(t, supersession.Attachment)
	require.NotNil(t, supersession.Attachment.Before)
	require.NotNil(t, supersession.Attachment.After)
	assert.Equal(t, first.Fact.Identity, supersession.Attachment.Before.ProvenanceID)
	assert.Equal(t, second.Fact.Identity, supersession.Attachment.After.ProvenanceID)
	require.NoError(t, s.ValidateMetadata(t.Context()))

	assertAuditMetadataRoundTrip(t, s)
}

func TestAuditedProvenanceAppendRollsBackAllMetadata(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.SeedMetadataRoundTrip(t, s)
	scope := storetest.MustNodeAt(t, s, "/Projects")
	node := storetest.MustNodeAt(t, s, "/Projects/report.txt")
	storetest.SeedInitialAuditAuthority(t, s, scope.ID)
	require.NoError(t, createAuditScopeFailureTrigger(t.Context(), s))

	_, err := s.AppendNodeProvenance(t.Context(), corestore.ProvenanceAppendInput{
		NodeID: node.ID, IfRevision: node.Revision, SourceKind: "agent",
		SourceDescription: "rollback", OriginalPath: "opaque://rollback",
	})
	require.ErrorContains(t, err, "forced audited provenance failure")
	unchanged := storetest.MustNode(t, s, node.ID)
	assert.Equal(t, node.Revision, unchanged.Revision)
	var ingests, provenance, sequence int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM ingests WHERE source_desc=?),
		(SELECT COUNT(*) FROM provenance WHERE original_path=?),
		(SELECT operation_sequence_high_water FROM audit_authority)`,
		"rollback", "opaque://rollback").Scan(&ingests, &provenance, &sequence))
	assert.Zero(t, ingests)
	assert.Zero(t, provenance)
	assert.Equal(t, int64(1), sequence)
}

func TestAuditedProvenanceReplayRejectsOperationalPredecessor(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	run, err := s.BeginCallerSuppliedIngest(ctx, "agent", "source")
	require.NoError(t, err)
	node, err := s.IngestFileExact(ctx, run, s.RootID(), "report.txt", storetest.FakeHash("a1"),
		7, "text/plain", "/source/report.txt", "")
	require.NoError(t, err)
	page, err := s.NodeProvenance(ctx, node.ID, 10, 0)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	storetest.SeedInitialAuditAuthority(t, s, s.RootID())
	_, err = s.AppendNodeProvenance(ctx, corestore.ProvenanceAppendInput{
		NodeID: node.ID, IfRevision: node.Revision, SourceKind: "agent",
		SourceDescription: "correction", OriginalPath: "opaque://corrected",
		Supersedes: &page.Items[0].Identity,
	})
	require.NoError(t, err)

	authority, scope, err := loadInitialAuditProjection(ctx, s.DB)
	require.NoError(t, err)
	records, err := audithistory.LoadInitialAuditRecords(ctx, s.DB)
	require.NoError(t, err)
	initial, err := audithistory.SelectInitialAuditRecords(authority, scope, records)
	require.NoError(t, err)
	replay, err := audithistory.NewAuditedHistoryReplay(authority, scope, initial)
	require.NoError(t, err)
	mutations, err := audithistory.AuditRecordsByOptionalSequence(records["canonical_mutation"], authority.Sequence)
	require.NoError(t, err)
	mutation := mutations[2]
	operationID, err := audithistory.AuditUUIDField(mutation.Record, audithistory.AuditOperationIDField)
	require.NoError(t, err)
	deltas := audithistory.AuditRecordsByDigest(records["attached_metadata_delta"])
	_, err = replay.ValidateProvenanceAppendDelta(mutation.Record, operationID, deltas, map[string]bool{})
	require.NoError(t, err)

	// Keep the same predecessor identity and supersession delta, but make
	// its baseline ingest operational. Replay must enforce the write policy.
	operationalKind, err := audit.Text("cli")
	require.NoError(t, err)
	changed := false
	for key, record := range replay.Attachments {
		if record.Kind != vaultrecord.MetadataIngestType {
			continue
		}
		ingestID, err := audithistory.AuditUUIDField(record, "ingest_id")
		require.NoError(t, err)
		if ingestID != run.ID() {
			continue
		}
		replay.Attachments[key], err = audithistory.ReplaceAuditRecordField(record, "source_kind", operationalKind)
		require.NoError(t, err)
		changed = true
	}
	require.True(t, changed)
	_, err = replay.ValidateProvenanceAppendDelta(mutation.Record, operationID, deltas, map[string]bool{})
	require.ErrorContains(t, err, "operational ingest provenance cannot be superseded")
}

func TestAuditedProvenanceReplayRejectsTamperedIngestIdentity(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.SeedMetadataRoundTrip(t, s)
	scope := storetest.MustNodeAt(t, s, "/Projects")
	node := storetest.MustNodeAt(t, s, "/Projects/report.txt")
	storetest.SeedInitialAuditAuthority(t, s, scope.ID)
	_, err := s.AppendNodeProvenance(t.Context(), corestore.ProvenanceAppendInput{
		NodeID: node.ID, IfRevision: node.Revision, SourceKind: "agent",
		SourceDescription: "tamper", OriginalPath: "opaque://source",
	})
	require.NoError(t, err)

	replay, records, authority, _ := loadAuditReplayFixture(t, s)
	mutations, err := audithistory.AuditRecordsByOptionalSequence(records["canonical_mutation"], authority.Sequence)
	require.NoError(t, err)
	mutation := mutations[2]
	deltas := audithistory.AuditRecordsByDigest(records["attached_metadata_delta"])
	digest, err := audithistory.AuditDigestField(mutation.Record, "attached_metadata_change_digest")
	require.NoError(t, err)
	delta := deltas[digest]
	changes, err := audithistory.AuditRecordListField(delta.Record, "changes")
	require.NoError(t, err)
	var appendedIngest audit.Record
	for _, change := range changes {
		kind, kindErr := audithistory.AuditTextField(change, "record_kind")
		require.NoError(t, kindErr)
		if kind == vaultrecord.MetadataIngestType {
			appendedIngest, err = audithistory.ValidateAuditedIngestAddition(change)
			require.NoError(t, err)
		}
	}
	ingestKey, err := audithistory.AttachedAuditKey(appendedIngest)
	require.NoError(t, err)
	replay.Attachments[ingestKey] = appendedIngest
	used := map[string]bool{}
	operationID, err := audithistory.AuditUUIDField(mutation.Record, audithistory.AuditOperationIDField)
	require.NoError(t, err)
	_, err = replay.ValidateProvenanceAppendDelta(mutation.Record, operationID, deltas, used)
	require.ErrorContains(t, err, "provenance mutation reuses ingest identity")
	delete(replay.Attachments, ingestKey)
	for index, change := range changes {
		kind, kindErr := audithistory.AuditTextField(change, "record_kind")
		require.NoError(t, kindErr)
		if kind != vaultrecord.MetadataIngestType {
			continue
		}
		tampered, tamperErr := audithistory.ReplaceAuditRecordField(change, "stable_identity", audit.Nested(audit.Record{
			Kind: "tampered_identity",
		}))
		require.NoError(t, tamperErr)
		changes[index] = tampered
	}
	delta.Record, err = audithistory.ReplaceAuditRecordField(delta.Record, "changes", audit.List(auditstore.AuditNestedValues(changes)...))
	require.NoError(t, err)
	deltas[digest] = delta
	used = map[string]bool{}
	_, err = replay.ValidateProvenanceAppendDelta(mutation.Record, operationID, deltas, used)
	require.ErrorContains(t, err, "audited ingest attachment identity does not match its post record")
}

func TestAuditedProvenanceImportRejectsTamperedFact(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.SeedMetadataRoundTrip(t, s)
	scope := storetest.MustNodeAt(t, s, "/Projects")
	node := storetest.MustNodeAt(t, s, "/Projects/report.txt")
	storetest.SeedInitialAuditAuthority(t, s, scope.ID)
	_, err := s.AppendNodeProvenance(t.Context(), corestore.ProvenanceAppendInput{
		NodeID: node.ID, IfRevision: node.Revision, SourceKind: "agent",
		SourceDescription: "tamper", OriginalPath: "opaque://original",
	})
	require.NoError(t, err)
	exported := storetest.ExportMetadata(t, s)
	malformed := rewriteAppendedProvenancePath(t, exported, node.ID)

	restored := storetest.New(t)
	err = restored.ImportMetadata(t.Context(), bytes.NewReader(malformed))
	require.ErrorContains(t, err, "replayed audit attachments do not match current metadata")
	var auditRows int64
	require.NoError(t, restored.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM audit_records`).Scan(&auditRows))
	assert.Zero(t, auditRows)
}

func TestAuditedProvenanceImportRequiresCallerSuppliedIngest(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		kind  string
		valid bool
	}{
		{kind: "cli"},
		{kind: "watch"},
		{kind: "embedded:"},
		{kind: "embedded:agent", valid: true},
		{kind: "embedded:watch", valid: true},
	} {
		t.Run(test.kind, func(t *testing.T) {
			s := storetest.New(t)
			ctx := t.Context()
			node := storetest.MustFile(t, s, s.RootID(), "report.txt", storetest.FakeHash("a1"), 7, "text/plain")
			storetest.SeedInitialAuditAuthority(t, s, s.RootID())
			run := storetest.MustIngestRun(t, s, test.kind, "source")

			// Build a correctly hashed append with the supplied stored kind,
			// bypassing the writer that always adds the caller-supplied prefix.
			require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
				if _, err := s.EnsureIngestRunTx(ctx, tx, run); err != nil {
					return err
				}
				fact := corestore.MetadataProvenance{
					Type: vaultrecord.MetadataProvenanceType, NodeID: node.ID, IngestID: run.ID(),
					OriginalPath: "report.txt",
				}
				var err error
				fact.Identity, err = corestore.ProvenanceIdentity(fact)
				if err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO provenance(identity,node_id,ingest_id,original_path) VALUES(?,?,?,?)`,
					fact.Identity, fact.NodeID, fact.IngestID, fact.OriginalPath); err != nil {
					return err
				}
				if test.kind == "watch" {
					if err := photostore.InsertWatchSourceTx(t.Context(), tx, "source", fact.OriginalPath, node.ID, node.BlobHash, node.Size, false, false, ""); err != nil {
						return err
					}
				}
				if err := corestore.BumpRevisionTx(t.Context(), tx, node.ID, run.Record.StartedAt); err != nil {
					return err
				}
				resulting, err := corestore.NodeByIDTx(t.Context(), tx, node.ID)
				if err != nil {
					return err
				}
				authority, scopes, sequence, err := s.LoadAuditedNodeAuthority(ctx, tx, node.ID)
				if err != nil {
					return err
				}
				return auditstore.PersistAuditedProvenanceAppend(ctx, tx, s.Vault, run.ID(), run.Record.StartedAt,
					sequence, authority, scopes, node, resulting, run.Record, fact)
			}))

			// Export the fixture's populated tables directly: ExportMetadata
			// itself validates replay and would reject the malformed source.
			var exported bytes.Buffer
			write := auditstore.NewMetadataJSONWriter(&exported)
			require.NoError(t, write(store.MetadataHeader{
				Type: "meta", Format: "docbank-metadata", Version: store.MetadataFormatVersion,
				VaultID: s.VaultID(), NodeSequence: node.ID,
			}))
			require.NoError(t, store.ExportBlobs(ctx, s.DB, write, false))
			require.NoError(t, store.ExportNodes(ctx, s.DB, write))
			require.NoError(t, store.ExportIngests(ctx, s.DB, write))
			require.NoError(t, store.ExportContentVersions(ctx, s.DB, write))
			require.NoError(t, store.ExportProvenance(ctx, s.DB, write))
			require.NoError(t, store.ExportWatchSources(ctx, s.DB, write, vaultrecord.CurrentStorageSchemaVersion))
			require.NoError(t, auditstore.ExportAuditMetadata(ctx, s.DB, write))

			restored := storetest.New(t)
			err := restored.ImportMetadata(ctx, bytes.NewReader(exported.Bytes()))
			if test.valid {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, "provenance mutation ingest requires a non-empty caller-supplied source kind")
			var auditRows int
			require.NoError(t, restored.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM audit_records`).Scan(&auditRows))
			assert.Zero(t, auditRows, "rejected import must roll back audit history")
		})
	}
}

func findProvenanceFact(facts []corestore.ProvenanceFact, identity string) corestore.ProvenanceFact {
	for _, fact := range facts {
		if fact.Identity == identity {
			return fact
		}
	}
	return corestore.ProvenanceFact{}
}

func createAuditScopeFailureTrigger(ctx context.Context, s *store.Store) error {
	_, err := s.DB.ExecContext(ctx, `CREATE TRIGGER reject_provenance_scope_advance
		BEFORE UPDATE ON audit_scopes BEGIN
		SELECT RAISE(ABORT, 'forced audited provenance failure'); END`)
	return err
}

func rewriteAppendedProvenancePath(t *testing.T, input []byte, nodeID int64) []byte {
	t.Helper()
	lines := bytes.Split(bytes.TrimSpace(input), []byte{'\n'})
	found := false
	for index, line := range lines {
		var header struct {
			Type string `json:"type"`
		}
		require.NoError(t, json.Unmarshal(line, &header))
		if header.Type != vaultrecord.MetadataProvenanceType {
			continue
		}
		var provenance corestore.MetadataProvenance
		require.NoError(t, json.Unmarshal(line, &provenance))
		if provenance.NodeID == nodeID && provenance.OriginalPath == "opaque://original" {
			provenance.OriginalPath = "opaque://tampered"
			var err error
			provenance.Identity, err = corestore.ProvenanceIdentity(provenance)
			require.NoError(t, err)
			lines[index], err = json.Marshal(provenance)
			require.NoError(t, err)
			found = true
			break
		}
	}
	require.True(t, found)
	return append(bytes.Join(lines, []byte{'\n'}), '\n')
}

func TestAuditedProvenanceReplayRejectsDirectoryTarget(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	dir := storetest.AuditProjects(t, s)
	_, err := s.AppendNodeProvenance(ctx, corestore.ProvenanceAppendInput{
		NodeID: dir.ID, IfRevision: dir.Revision, SourceKind: "agent",
		SourceDescription: "synthetic directory replay", OriginalPath: "opaque://directory",
	})
	require.ErrorIs(t, err, corestore.ErrNotFile)
	run, err := s.BeginCallerSuppliedIngest(ctx, "agent", "synthetic directory replay")
	require.NoError(t, err)
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		prior, err := corestore.NodeByIDTx(t.Context(), tx, dir.ID)
		if err != nil {
			return err
		}
		if _, err = s.EnsureIngestRunTx(ctx, tx, run); err != nil {
			return err
		}
		fact := corestore.MetadataProvenance{
			Type: vaultrecord.MetadataProvenanceType, NodeID: dir.ID, IngestID: run.Record.ID,
			OriginalPath: "opaque://directory",
		}
		fact.Identity, err = corestore.ProvenanceIdentity(fact)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO provenance(identity,node_id,ingest_id,original_path) VALUES(?,?,?,?)`,
			fact.Identity, fact.NodeID, fact.IngestID, fact.OriginalPath); err != nil {
			return err
		}
		if err = corestore.BumpRevisionTx(t.Context(), tx, dir.ID, run.Record.StartedAt); err != nil {
			return err
		}
		resulting, err := corestore.NodeByIDTx(t.Context(), tx, dir.ID)
		if err != nil {
			return err
		}
		authority, scopes, sequence, err := s.LoadAuditedNodeAuthority(ctx, tx, dir.ID)
		if err != nil {
			return err
		}
		return auditstore.PersistAuditedProvenanceAppend(ctx, tx, s.Vault, run.Record.ID, run.Record.StartedAt,
			sequence, authority, scopes, prior, resulting, run.Record, fact)
	}))
	err = s.ValidateMetadata(ctx)
	require.ErrorContains(t, err, "provenance mutation targets non-file node")
}

// These digests bind the complete canonical record stream for caller-supplied
// provenance and operational observations.
func TestAuditedProvenanceCanonicalRecords(t *testing.T) {
	t.Parallel()
	for operation, want := range map[string]string{
		"append":           "a9ad4987c066f3fca86e36ff69c9c55e74b342cece6f79944dc38a75ef880b34",
		"supersede":        "a83dec2c0d2295f015e1e4154587fcaa8e15423c095ab1d0f151bbc55e2b90c7",
		"observe new":      "a7cb0b9617b42dc1ee0ccbfbcc9ef27ae3828365fc698dcd57bf2d6a7da6fd68",
		"observe existing": "4f1b5d32845ab9cb0fb7e0e98b90b22277b4c7eb583db733a7f202cec6f8a3cb",
	} {
		t.Run(operation, func(t *testing.T) {
			s := storetest.New(t)
			ctx := t.Context()
			storetest.SeedMetadataRoundTrip(t, s)
			s.Vault = "99999999-9999-4999-8999-999999999999"
			storetest.MustExec(t, s.DB, "UPDATE vault_metadata SET vault_uid=?", s.Vault)
			node := storetest.MustNodeAt(t, s, "/Projects/report.txt")
			var predecessor string
			if operation == "supersede" {
				const priorIngest = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
				storetest.MustExec(t, s.DB, "INSERT INTO ingests(id,started_at,source_kind,source_desc) VALUES(?,?,'embedded:agent','Synthetic predecessor')",
					priorIngest, storetest.TestAuditTimestamp)
				prior := corestore.MetadataProvenance{Type: vaultrecord.MetadataProvenanceType, NodeID: node.ID, IngestID: priorIngest, OriginalPath: "/synthetic/prior.txt"}
				var err error
				predecessor, err = corestore.ProvenanceIdentity(prior)
				require.NoError(t, err)
				storetest.MustExec(t, s.DB, "INSERT INTO provenance(identity,node_id,ingest_id,original_path) VALUES(?,?,?,?)",
					predecessor, prior.NodeID, prior.IngestID, prior.OriginalPath)
			}
			storetest.SeedInitialAuditAuthority(t, s, *node.ParentID)
			run := photostore.IngestRun{Record: vaultrecord.MetadataIngest{
				Type: vaultrecord.MetadataIngestType, ID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
				StartedAt: storetest.TestAuditTimestamp, SourceKind: "embedded:agent", SourceDesc: "Synthetic canonical assertion",
			}}
			observation := operation == "observe new" || operation == "observe existing"
			if observation {
				run.Record.SourceKind = "filesystem"
			}
			if operation == "observe existing" {
				require.NoError(t, s.DB.QueryRowContext(t.Context(), "SELECT id,started_at,source_kind,source_desc FROM ingests WHERE id=?", storetest.MetadataIngestID).
					Scan(&run.Record.ID, &run.Record.StartedAt, &run.Record.SourceKind, &run.Record.SourceDesc))
			}
			require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
				ingestAdded, err := s.EnsureIngestRunTx(ctx, tx, run)
				if err != nil {
					return err
				}
				fact := corestore.MetadataProvenance{Type: vaultrecord.MetadataProvenanceType, NodeID: node.ID,
					IngestID: run.ID(), OriginalPath: "/synthetic/assertion.txt"}
				if predecessor != "" {
					fact.Supersedes = &predecessor
				}
				fact.Identity, err = corestore.ProvenanceIdentity(fact)
				if err != nil {
					return err
				}
				if _, err = tx.ExecContext(t.Context(), "INSERT INTO provenance(identity,node_id,ingest_id,original_path,supersedes) VALUES(?,?,?,?,?)",
					fact.Identity, fact.NodeID, fact.IngestID, fact.OriginalPath, fact.Supersedes); err != nil {
					return err
				}
				if err = corestore.BumpRevisionTx(t.Context(), tx, node.ID, storetest.TestAuditTimestamp); err != nil {
					return err
				}
				resulting, err := corestore.NodeByIDTx(t.Context(), tx, node.ID)
				if err != nil {
					return err
				}
				authority, scopes, sequence, err := s.LoadAuditedNodeAuthority(ctx, tx, node.ID)
				if err != nil {
					return err
				}
				const operationID = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
				if observation {
					return auditstore.PersistAuditedIngestObservation(ctx, tx, s.Vault, operationID, storetest.TestAuditTimestamp,
						sequence, authority, scopes, node, resulting, run.Record, fact, nil, ingestAdded)
				}
				return auditstore.PersistAuditedProvenanceAppend(ctx, tx, s.Vault, operationID, storetest.TestAuditTimestamp,
					sequence, authority, scopes, node, resulting, run.Record, fact)
			}))
			require.NoError(t, s.ValidateMetadata(ctx))
			var bindings int64
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM provenance_version_bindings`).Scan(&bindings))
			assert.Zero(t, bindings, "legacy audited provenance histories remain explicitly unbound")
			if observation {
				wantCount := uint64(2)
				if operation == "observe existing" {
					wantCount = 1
				}
				records, err := audithistory.LoadInitialAuditRecords(ctx, s.DB)
				require.NoError(t, err)
				mutations, err := audithistory.AuditRecordsByOptionalSequence(records["canonical_mutation"], 2)
				require.NoError(t, err)
				count, err := audithistory.AuditUnsignedField(mutations[2].Record, audithistory.AuditAttachedMetadataChangeCountField)
				require.NoError(t, err)
				assert.Equal(t, wantCount, count)

				exported := storetest.ExportMetadata(t, s)
				restored := storetest.RestoreMetadata(t, exported)
				var restoredBindings int64
				require.NoError(t, restored.DB.QueryRowContext(t.Context(),
					`SELECT COUNT(*) FROM provenance_version_bindings`,
				).Scan(&restoredBindings))
				assert.Zero(t, restoredBindings)
				roundTrip := storetest.ExportMetadata(t, restored)
				assert.Equal(t, exported, roundTrip)
			}
			var records bytes.Buffer
			require.NoError(t, auditstore.ExportAuditRecords(ctx, s.DB, auditstore.NewMetadataJSONWriter(&records)))
			assert.Equal(t, want, fmt.Sprintf("%x", sha256.Sum256(records.Bytes())))
		})
	}
}
