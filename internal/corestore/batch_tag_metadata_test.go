package corestore_test

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/storetest"
)

func TestBatchTagReceiptV1WireFormat(t *testing.T) {
	t.Parallel()
	// Persisted receipt bytes are immutable and must outlive API response changes.
	const stored = `{"version":1,"operation_id":"11111111-1111-4111-8111-111111111111","request_digest":"9d29429ce1a103db51351b4d136306a00fb8dc77ae392b506ba09e625073c725","tag_id":"22222222-2222-4222-8222-222222222222","assign":true,"tag_revision":3,"assignment_count":2,"completed_at":"2026-09-11T12:00:00.000000000Z","nodes":[{"node_id":7,"expected_revision":3,"revision":4,"changed":true},{"node_id":9,"expected_revision":4,"revision":5,"changed":true}]}`
	receipt, err := corestore.DecodeBatchTagReceiptV1([]byte(stored))
	require.NoError(t, err)
	require.Equal(t, validBatchTagReceiptForTest(), receipt)
}

func TestDecodeBatchTagReceiptRejectsOversizedInput(t *testing.T) {
	t.Parallel()
	_, err := corestore.DecodeBatchTagReceiptV1(bytes.Repeat([]byte{' '}, corestore.MaxBatchTagReceiptJSONBytes+1))
	require.ErrorIs(t, err, corestore.ErrInvalidBatchTag)
}

func TestBatchTagReceiptRejectsImpossibleFinalTagState(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		mutate func(*corestore.BatchTagReceiptV1)
	}{
		{name: "tag revision does not exceed change count", mutate: func(r *corestore.BatchTagReceiptV1) {
			r.TagRevision = 2
		}},
		{name: "assign count omits a target", mutate: func(r *corestore.BatchTagReceiptV1) {
			r.AssignmentCount = 1
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			receipt := validBatchTagReceiptForTest()
			test.mutate(&receipt)
			encoded, err := json.Marshal(receipt, json.Deterministic(true))
			require.NoError(t, err)
			_, err = corestore.DecodeBatchTagReceiptV1(encoded)
			require.ErrorIs(t, err, corestore.ErrInvalidBatchTag)
		})
	}
}

func TestBatchTagReceiptMetadataRejectsTamperingTransactionally(t *testing.T) {
	t.Parallel()
	source := storetest.New(t)
	node := storetest.MustDir(t, source, source.RootID(), "portable")
	tag := storetest.MustTag(t, source, "Portable")
	_, err := source.BatchTags(t.Context(), corestore.BatchTagRequest{
		OperationID: "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
		TagID:       tag.ID, Assign: true,
		Nodes: []corestore.BatchTagTarget{{NodeID: node.ID, Revision: node.Revision}},
	})
	require.NoError(t, err)
	exported := storetest.ExportMetadata(t, source)
	record := batchTagMetadataRecordFromExport(t, exported)

	duplicate := storetest.AppendMetadataRecords(t, exported, record)
	missingField := mutateBatchTagMetadataLine(t, exported, func(fields map[string]jsontext.Value) {
		delete(fields, audithistory.AuditOperationIDField)
	})
	unknownField := mutateBatchTagMetadataLine(t, exported, func(fields map[string]jsontext.Value) {
		fields["unexpected"] = jsontext.Value(`true`)
	})
	mismatchedOperation := mutateBatchTagMetadata(t, exported, func(record *corestore.MetadataBatchTagReceipt) {
		record.OperationID = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	})
	mismatchedDigest := mutateBatchTagMetadata(t, exported, func(record *corestore.MetadataBatchTagReceipt) {
		record.RequestDigest = "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
	})
	noncanonicalReceipt := mutateBatchTagMetadata(t, exported, func(record *corestore.MetadataBatchTagReceipt) {
		record.ReceiptJSON = append(record.ReceiptJSON, '\n')
	})
	invalidTransition := mutateBatchTagMetadata(t, exported, func(record *corestore.MetadataBatchTagReceipt) {
		var receipt corestore.BatchTagReceiptV1
		require.NoError(t, json.Unmarshal(record.ReceiptJSON, &receipt))
		receipt.Nodes[0].Revision++
		record.ReceiptJSON, err = json.Marshal(receipt, json.Deterministic(true))
		require.NoError(t, err)
	})

	for _, test := range []struct {
		name  string
		input []byte
	}{
		{name: "duplicate", input: duplicate},
		{name: "missing field", input: missingField},
		{name: "unknown field", input: unknownField},
		{name: "mismatched operation", input: mismatchedOperation},
		{name: "mismatched digest", input: mismatchedDigest},
		{name: "noncanonical receipt", input: noncanonicalReceipt},
		{name: "invalid revision transition", input: invalidTransition},
	} {
		t.Run(test.name, func(t *testing.T) {
			target := storetest.New(t)
			targetVaultID := target.VaultID()
			err := target.ImportMetadata(t.Context(), bytes.NewReader(test.input))
			require.Error(t, err)
			assert.Equal(t, targetVaultID, target.VaultID())
			var nodes, receipts int
			require.NoError(t, target.DB.QueryRowContext(t.Context(), `SELECT
				(SELECT COUNT(*) FROM nodes),
				(SELECT COUNT(*) FROM batch_tag_receipts)`).Scan(&nodes, &receipts))
			assert.Equal(t, 1, nodes)
			assert.Zero(t, receipts)
		})
	}
}

func TestBatchTagReceiptStateValidationRejectsCorruptStoredBytes(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	node := storetest.MustDir(t, s, s.RootID(), "corrupt")
	tag := storetest.MustTag(t, s, "Corrupt")
	receipt, err := s.BatchTags(t.Context(), corestore.BatchTagRequest{
		OperationID: "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee",
		TagID:       tag.ID, Assign: true,
		Nodes: []corestore.BatchTagTarget{{NodeID: node.ID, Revision: node.Revision}},
	})
	require.NoError(t, err)
	_, err = s.DB.ExecContext(t.Context(), `DROP TRIGGER batch_tag_receipts_immutable_update`)
	require.NoError(t, err, "simulate corruption outside the supported Store boundary")
	storetest.MustExec(t, s.DB, `UPDATE batch_tag_receipts SET receipt_json=receipt_json||x'0a'
		WHERE operation_id=?`, receipt.OperationID)
	err = s.ValidateMetadata(t.Context())
	require.ErrorContains(t, err, "not canonical")
	_, err = s.BatchTags(t.Context(), corestore.BatchTagRequest{
		OperationID: receipt.OperationID, TagID: tag.ID, Assign: true,
		Nodes: []corestore.BatchTagTarget{{NodeID: node.ID, Revision: node.Revision}},
	})
	require.ErrorContains(t, err, "not canonical")
}

func TestBatchTagReceiptRowsAreImmutable(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	node := storetest.MustDir(t, s, s.RootID(), "immutable")
	tag := storetest.MustTag(t, s, "Immutable")
	receipt, err := s.BatchTags(t.Context(), corestore.BatchTagRequest{
		OperationID: "13131313-1313-4313-8313-131313131313",
		TagID:       tag.ID, Assign: true,
		Nodes: []corestore.BatchTagTarget{{NodeID: node.ID, Revision: node.Revision}},
	})
	require.NoError(t, err)
	_, err = s.DB.ExecContext(t.Context(), `UPDATE batch_tag_receipts SET request_digest=request_digest
		WHERE operation_id=?`, receipt.OperationID)
	require.ErrorContains(t, err, "immutable")
	_, err = s.DB.ExecContext(t.Context(), `DELETE FROM batch_tag_receipts WHERE operation_id=?`, receipt.OperationID)
	require.ErrorContains(t, err, "immutable")
	var rows int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM batch_tag_receipts
		WHERE operation_id=?`, receipt.OperationID).Scan(&rows))
	assert.Equal(t, 1, rows)
}

func TestBatchTagReceiptMakesMetadataTargetNonPristine(t *testing.T) {
	t.Parallel()
	source := storetest.New(t)
	emptyExport := storetest.ExportMetadata(t, source)
	target := storetest.New(t)
	node := storetest.MustDir(t, target, target.RootID(), "existing")
	tag := storetest.MustTag(t, target, "Existing")
	_, err := target.BatchTags(t.Context(), corestore.BatchTagRequest{
		OperationID: "ffffffff-ffff-4fff-8fff-ffffffffffff",
		TagID:       tag.ID, Assign: true,
		Nodes: []corestore.BatchTagTarget{{NodeID: node.ID, Revision: node.Revision}},
	})
	require.NoError(t, err)
	err = target.ImportMetadata(t.Context(), bytes.NewReader(emptyExport))
	require.ErrorContains(t, err, "not pristine")
	var receipts int
	require.NoError(t, target.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM batch_tag_receipts`).Scan(&receipts))
	assert.Equal(t, 1, receipts)
}

func TestAuditedBatchTagReceiptSurvivesBackupMetadataSnapshot(t *testing.T) {
	t.Parallel()
	source, tag, report := storetest.NewAuditedTagStore(t)
	receipt, err := source.BatchTags(t.Context(), corestore.BatchTagRequest{
		OperationID: "12121212-1212-4212-8212-121212121212",
		TagID:       tag.ID, Assign: true,
		Nodes: []corestore.BatchTagTarget{{NodeID: report.ID, Revision: report.Revision}},
	})
	require.NoError(t, err)
	snapshot, err := source.BeginMetadataSnapshot(t.Context())
	require.NoError(t, err)
	var backup bytes.Buffer
	require.NoError(t, snapshot.ExportBackup(t.Context(), &backup))
	require.NoError(t, snapshot.Close())

	restored := storetest.New(t)
	require.NoError(t, restored.ImportMetadata(t.Context(), bytes.NewReader(backup.Bytes())))
	require.NoError(t, restored.ValidateMetadata(t.Context()))
	replayed, err := restored.BatchTags(t.Context(), corestore.BatchTagRequest{
		OperationID: receipt.OperationID, TagID: tag.ID, Assign: true,
		Nodes: []corestore.BatchTagTarget{{NodeID: report.ID, Revision: report.Revision}},
	})
	require.NoError(t, err)
	assert.Equal(t, receipt, replayed)
	roundTrip := storetest.ExportMetadata(t, restored)
	assert.Equal(t, backup.Bytes(), roundTrip)
}

func validBatchTagReceiptForTest() corestore.BatchTagReceiptV1 {
	return corestore.BatchTagReceiptV1{
		Version: 1, OperationID: "11111111-1111-4111-8111-111111111111",
		RequestDigest: "9d29429ce1a103db51351b4d136306a00fb8dc77ae392b506ba09e625073c725",
		TagID:         "22222222-2222-4222-8222-222222222222", Assign: true,
		TagRevision: 3, AssignmentCount: 2,
		CompletedAt: "2026-09-11T12:00:00.000000000Z",
		Nodes: []corestore.BatchTagNodeResultV1{
			{NodeID: 7, ExpectedRevision: 3, Revision: 4, Changed: true},
			{NodeID: 9, ExpectedRevision: 4, Revision: 5, Changed: true},
		},
	}
}

func batchTagMetadataRecordFromExport(t *testing.T, input []byte) corestore.MetadataBatchTagReceipt {
	t.Helper()
	for line := range bytes.SplitSeq(bytes.TrimSpace(input), []byte{'\n'}) {
		var kind struct {
			Type string `json:"type"`
		}
		require.NoError(t, json.Unmarshal(line, &kind))
		if kind.Type != corestore.MetadataBatchTagReceiptType {
			continue
		}
		var record corestore.MetadataBatchTagReceipt
		require.NoError(t, json.Unmarshal(line, &record))
		return record
	}
	require.FailNow(t, "batch tag receipt metadata record not found")
	return corestore.MetadataBatchTagReceipt{}
}

func mutateBatchTagMetadata(t *testing.T, input []byte, mutate func(*corestore.MetadataBatchTagReceipt)) []byte {
	t.Helper()
	return storetest.EditMetadataRecord(t, input, corestore.MetadataBatchTagReceiptType, mutate)
}

func mutateBatchTagMetadataLine(t *testing.T, input []byte, mutate func(map[string]jsontext.Value)) []byte {
	t.Helper()
	return storetest.MutateFirstProcessingMetadataRecord(t, input, corestore.MetadataBatchTagReceiptType, mutate)
}
