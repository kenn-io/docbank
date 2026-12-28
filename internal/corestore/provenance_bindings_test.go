package corestore_test

import (
	"bytes"
	"database/sql"
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func TestProvenanceBindingsPinAnExactVersion(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	run := storetest.MustIngestRun(t, s, "filesystem", "synthetic")
	const originalMtime = "2026-09-11T10:20:30.123456789Z"
	node, _, err := s.IngestFile(
		t.Context(), run, s.RootID(), "a.txt", storetest.FakeHash("a1"), 1,
		"text/plain", "a.txt", originalMtime,
	)
	require.NoError(t, err)
	firstVersionID := node.CurrentVersionID

	bindings, err := s.ProvenanceVersionBindings(t.Context(), firstVersionID)
	require.NoError(t, err)
	require.Len(t, bindings, 1)
	require.Equal(t, []vaultrecord.ProvenanceVersionBinding{{
		ProvenanceIdentity: bindings[0].ProvenanceIdentity,
		ContentVersionID:   firstVersionID,
		ObservedAt:         run.Record.StartedAt,
		BasisRef:           "ingest:exact-version",
	}}, bindings)
	require.NotEqual(t, originalMtime, bindings[0].ObservedAt)

	replaced, _ := storetest.MustReplace(t, s, node.ID, node.Revision, storetest.FakeHash("a2"), 2, "text/plain")
	require.NotEqual(t, firstVersionID, replaced.CurrentVersionID)
	bindings, err = s.ProvenanceVersionBindings(t.Context(), replaced.CurrentVersionID)
	require.NoError(t, err)
	require.Empty(t, bindings)
	bindings, err = s.ProvenanceVersionBindings(t.Context(), firstVersionID)
	require.NoError(t, err)
	require.Len(t, bindings, 1)

	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `DELETE FROM nodes WHERE id=?`, node.ID)
		return err
	}))
	bindings, err = s.ProvenanceVersionBindings(t.Context(), firstVersionID)
	require.NoError(t, err)
	require.Empty(t, bindings)
}

func TestProvenanceBindingExistsWithoutMtime(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	run := storetest.MustIngestRun(t, s, "filesystem", "synthetic")
	node, _, err := s.IngestFile(
		t.Context(), run, s.RootID(), "a.txt", storetest.FakeHash("a1"), 1,
		"text/plain", "a.txt", "",
	)
	require.NoError(t, err)
	bindings, err := s.ProvenanceVersionBindings(t.Context(), node.CurrentVersionID)
	require.NoError(t, err)
	require.Len(t, bindings, 1)
	require.NotEmpty(t, bindings[0].ObservedAt)
	require.Equal(t, "ingest:exact-version", bindings[0].BasisRef)
}

func TestProvenanceBindingsFollowRevertAndPruneLifecycle(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	firstRun := storetest.MustIngestRun(t, s, "filesystem", "Synthetic first import")
	created, _, err := s.IngestFile(
		t.Context(), firstRun, s.RootID(), "history.txt", storetest.FakeHash("a31"), 3,
		"text/plain", "/synthetic/history.txt", "",
	)
	require.NoError(t, err)
	originalVersionID := created.CurrentVersionID
	originalBinding := storetest.BindingForIngest(t, s, originalVersionID, firstRun.ID())

	_, replacement := storetest.MustReplace(t, s, created.ID, created.Revision, storetest.FakeHash("b31"), 4, "text/plain")
	secondRun := storetest.MustIngestRun(t, s, "filesystem", "Synthetic second import")
	observed, added, err := s.IngestFileWithMembership(
		t.Context(), secondRun, s.RootID(), "history.txt", replacement.BlobHash,
		replacement.Size, replacement.MimeType, "/synthetic/history.txt", "",
	)
	require.NoError(t, err)
	require.False(t, added)
	replacementBinding := storetest.BindingForIngest(t, s, replacement.ID, secondRun.ID())

	reverted, revertVersion, source, err := s.RevertContent(
		t.Context(), created.ID, observed.Revision, originalVersionID,
	)
	require.NoError(t, err)
	require.Equal(t, originalVersionID, source.ID)
	require.Equal(t, revertVersion.ID, reverted.CurrentVersionID)
	bindings, err := s.ProvenanceVersionBindings(t.Context(), revertVersion.ID)
	require.NoError(t, err)
	require.Empty(t, bindings, "a revert is a new version and does not inherit source bindings")
	require.Equal(t, originalBinding,
		storetest.BindingForIngest(t, s, originalVersionID, firstRun.ID()))
	require.Equal(t, replacementBinding,
		storetest.BindingForIngest(t, s, replacement.ID, secondRun.ID()))

	receipt, err := s.PruneContentVersions(
		t.Context(), created.ID, reverted.Revision,
		store.VersionPruneSelector{VersionIDs: []string{replacement.ID}}, true,
	)
	require.NoError(t, err)
	require.Equal(t, 1, receipt.DeletedVersions)
	bindings, err = s.ProvenanceVersionBindings(t.Context(), replacement.ID)
	require.NoError(t, err)
	require.Empty(t, bindings, "pruning a version cascades only its exact bindings")
	require.Equal(t, originalBinding,
		storetest.BindingForIngest(t, s, originalVersionID, firstRun.ID()))
	bindings, err = s.ProvenanceVersionBindings(t.Context(), revertVersion.ID)
	require.NoError(t, err)
	require.Empty(t, bindings)
}

func TestProvenanceBindingWriterIsImmutableAndIdempotent(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	run := storetest.MustIngestRun(t, s, "filesystem", "synthetic")
	node, _, err := s.IngestFile(
		t.Context(), run, s.RootID(), "a.txt", storetest.FakeHash("a1"), 1,
		"text/plain", "a.txt", "",
	)
	require.NoError(t, err)
	binding := storetest.BindingForIngest(t, s, node.CurrentVersionID, run.ID())
	var revision int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT revision FROM document_event_dirty
		WHERE content_version_id=?`, node.CurrentVersionID).Scan(&revision))

	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		return s.BindProvenanceVersionTx(t.Context(), tx, binding)
	}))
	var replayRevision int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT revision FROM document_event_dirty
		WHERE content_version_id=?`, node.CurrentVersionID).Scan(&replayRevision))
	require.Equal(t, revision, replayRevision)

	conflict := binding
	conflict.ObservedAt = "2026-09-10T00:00:00.000000000Z"
	err = s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		return s.BindProvenanceVersionTx(t.Context(), tx, conflict)
	})
	require.ErrorContains(t, err, "provenance binding conflict")
	require.Equal(t, binding, storetest.BindingForIngest(t, s, node.CurrentVersionID, run.ID()))

	invalid := binding
	invalid.ObservedAt = "not-a-time"
	err = s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		return s.BindProvenanceVersionTx(t.Context(), tx, invalid)
	})
	require.ErrorContains(t, err, "observation time")
	invalid = binding
	invalid.BasisRef = "inferred"
	err = s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		return s.BindProvenanceVersionTx(t.Context(), tx, invalid)
	})
	require.ErrorContains(t, err, "invalid provenance binding basis")

	other := storetest.MustFile(t, s, s.RootID(), "other.txt", storetest.FakeHash("b2"), 2, "text/plain")
	invalid = binding
	invalid.ContentVersionID = other.CurrentVersionID
	err = s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		return s.BindProvenanceVersionTx(t.Context(), tx, invalid)
	})
	require.ErrorIs(t, err, corestore.ErrProvenanceMismatch)

	_, err = s.DB.ExecContext(t.Context(), `UPDATE provenance_version_bindings SET basis_ref='changed'
		WHERE provenance_identity=? AND content_version_id=?`,
		binding.ProvenanceIdentity, binding.ContentVersionID)
	require.ErrorContains(t, err, "immutable")
}

func TestProvenanceBindingsInGenesisRespectEnrollmentScope(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	inScope := storetest.MustDir(t, s, s.RootID(), "in-scope")
	outOfScope := storetest.MustDir(t, s, s.RootID(), "out-of-scope")
	run := storetest.MustIngestRun(t, s, "filesystem", "synthetic")
	inNode, _, err := s.IngestFile(
		t.Context(), run, inScope.ID, "in.txt", storetest.FakeHash("11"), 1,
		"text/plain", "/synthetic/in.txt", "",
	)
	require.NoError(t, err)
	outNode, _, err := s.IngestFile(
		t.Context(), run, outOfScope.ID, "out.txt", storetest.FakeHash("22"), 2,
		"text/plain", "/synthetic/out.txt", "",
	)
	require.NoError(t, err)
	firstInVersion := inNode.CurrentVersionID
	inNode, _ = storetest.MustReplace(t, s, inNode.ID, inNode.Revision, storetest.FakeHash("33"), 3, "text/plain")
	storetest.SeedInitialAuditAuthority(t, s, inScope.ID)

	records, err := audithistory.LoadInitialAuditRecords(t.Context(), s.DB)
	require.NoError(t, err)
	genesis, err := audithistory.AuditRecordListField(records["attached_metadata_genesis"][0].Record, "records")
	require.NoError(t, err)
	baseline, err := audithistory.AuditRecordListField(records["enrollment_baseline"][0].Record, "attachments")
	require.NoError(t, err)
	require.Equal(t, 2, auditRecordKindCount(genesis, vaultrecord.MetadataProvenanceVersionBindingType))
	require.Equal(t, 1, auditRecordKindCount(baseline, vaultrecord.MetadataProvenanceVersionBindingType))
	require.Equal(t, firstInVersion,
		auditBindingVersionForProvenance(t, baseline,
			storetest.BindingForIngest(t, s, firstInVersion, run.ID()).ProvenanceIdentity))
	require.Empty(t, auditBindingVersionForProvenance(t, baseline,
		storetest.BindingForIngest(t, s, outNode.CurrentVersionID, run.ID()).ProvenanceIdentity))
	require.NotEqual(t, firstInVersion, inNode.CurrentVersionID)

	exported := storetest.ExportMetadata(t, s)
	restored := storetest.New(t)
	require.NoError(t, restored.ImportMetadata(t.Context(), bytes.NewReader(exported)))
	roundTrip := storetest.ExportMetadata(t, restored)
	require.Equal(t, exported, roundTrip)
}

func TestMetadataImportRejectsProvenanceBindingTamperingAndRollsBack(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	scope := storetest.AuditProjects(t, s)
	run := storetest.MustIngestRun(t, s, "filesystem", "synthetic")
	node, _, err := s.IngestFile(
		t.Context(), run, scope.ID, "bound.txt", storetest.FakeHash("44"), 4,
		"text/plain", "/synthetic/bound.txt", "",
	)
	require.NoError(t, err)
	boundVersion := node.CurrentVersionID
	node, _ = storetest.MustReplace(t, s, node.ID, node.Revision, storetest.FakeHash("55"), 5, "text/plain")
	exported := storetest.ExportMetadata(t, s)
	binding := firstMetadataBinding(t, exported, boundVersion)

	tests := []struct {
		name  string
		input []byte
		want  string
	}{
		{name: "removed", input: omitMetadataBinding(t, exported, boundVersion),
			want: "replayed audit attachments do not match current metadata"},
		{name: "unaudited addition", input: storetest.AppendMetadataRecords(t, exported,
			func() store.MetadataProvenanceVersionBinding {
				added := binding
				added.ContentVersionID = node.CurrentVersionID
				return added
			}()), want: "replayed audit attachments do not match current metadata"},
		{name: "changed time", input: mutateMetadataBinding(t, exported, boundVersion,
			func(record *store.MetadataProvenanceVersionBinding) {
				record.ObservedAt = "2026-09-10T00:00:00.000000000Z"
			}), want: "replayed audit attachments do not match current metadata"},
		{name: "changed basis", input: mutateMetadataBinding(t, exported, boundVersion,
			func(record *store.MetadataProvenanceVersionBinding) { record.BasisRef = "inferred" }),
			want: "invalid provenance binding basis"},
		{name: "other retained version", input: mutateMetadataBinding(t, exported, boundVersion,
			func(record *store.MetadataProvenanceVersionBinding) {
				record.ContentVersionID = node.CurrentVersionID
			}), want: "replayed audit attachments do not match current metadata"},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			target := storetest.New(t)
			err := target.ImportMetadata(t.Context(), bytes.NewReader(testCase.input))
			require.ErrorContains(t, err, testCase.want)
			var bindings, audits int64
			require.NoError(t, target.DB.QueryRowContext(t.Context(), `SELECT
				(SELECT COUNT(*) FROM provenance_version_bindings),
				(SELECT COUNT(*) FROM audit_records)`).Scan(&bindings, &audits))
			require.Zero(t, bindings)
			require.Zero(t, audits)
		})
	}
}

func TestCurrentMetadataActiveAuditRequiresProvenanceBindingTable(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.SeedInitialAuditAuthority(t, s, s.RootID())

	storetest.MustExec(t, s.DB, `DROP TABLE provenance_version_bindings`)

	var exported bytes.Buffer
	err := store.ExportMetadataSnapshotWithVaultIdentity(
		t.Context(), s.DB, &exported, vaultrecord.CurrentMetadataLayout(),
	)
	require.ErrorContains(t, err, "no such table")
}

func auditRecordKindCount(records []audit.Record, kind string) int {
	count := 0
	for _, record := range records {
		if record.Kind == kind {
			count++
		}
	}
	return count
}

func auditBindingVersionForProvenance(t *testing.T, records []audit.Record, identity string) string {
	t.Helper()
	for _, record := range records {
		if record.Kind != vaultrecord.MetadataProvenanceVersionBindingType {
			continue
		}
		candidate, err := audithistory.AuditDigestField(record, "provenance_identity")
		require.NoError(t, err)
		if candidate != identity {
			continue
		}
		version, err := audithistory.AuditUUIDField(record, "content_version_id")
		require.NoError(t, err)
		return version
	}
	return ""
}

func firstMetadataBinding(t *testing.T, input []byte, versionID string) store.MetadataProvenanceVersionBinding {
	t.Helper()
	for line := range bytes.SplitSeq(bytes.TrimSpace(input), []byte{'\n'}) {
		var record store.MetadataProvenanceVersionBinding
		if err := json.Unmarshal(line, &record); err == nil &&
			record.Type == vaultrecord.MetadataProvenanceVersionBindingType && record.ContentVersionID == versionID {
			return record
		}
	}
	require.FailNow(t, "metadata binding not found", versionID)
	return store.MetadataProvenanceVersionBinding{}
}

func mutateMetadataBinding(
	t *testing.T, input []byte, versionID string,
	mutate func(*store.MetadataProvenanceVersionBinding),
) []byte {
	t.Helper()
	return storetest.EditMetadataRecord(t, input, vaultrecord.MetadataProvenanceVersionBindingType, mutate,
		func(record store.MetadataProvenanceVersionBinding) bool { return record.ContentVersionID == versionID })
}

func omitMetadataBinding(t *testing.T, input []byte, versionID string) []byte {
	t.Helper()
	lines := bytes.Split(bytes.TrimSpace(input), []byte{'\n'})
	kept := lines[:0]
	found := false
	for _, line := range lines {
		var record store.MetadataProvenanceVersionBinding
		if err := json.Unmarshal(line, &record); err == nil &&
			record.Type == vaultrecord.MetadataProvenanceVersionBindingType && record.ContentVersionID == versionID {
			found = true
			continue
		}
		kept = append(kept, line)
	}
	require.True(t, found)
	return append(bytes.Join(kept, []byte{'\n'}), '\n')
}
