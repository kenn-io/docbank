package store_test

import (
	"bytes"
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func TestBackupExcludesTheProjectionButShipsBindings(t *testing.T) {
	t.Parallel()
	source := storetest.New(t)
	version, target := storetest.IngestDocumentEventTarget(t, source, "bound.txt", "a1")
	storetest.MustExec(t, source.DB, `INSERT INTO document_event_state(
		singleton,contract_version,deriver_fingerprint,input_epoch,publication_epoch,updated_at
	) VALUES(1,?,?,?,?,?)`, document.DocumentEventsContractV1, storetest.FakeHash("f1"), 1, 1,
		"2020-01-01T00:00:00Z")
	record := storetest.DocumentEventRecord(t, source.VaultID(), version.ID, "b1")
	_, err := source.PublishDocumentEvents(t.Context(), target, storetest.FakeHash("f1"),
		storetest.RequireDocumentEventInputsSHA256(t, source, target), storetest.MustMarshalDocumentEvents(t, record))
	require.NoError(t, err)
	sourceBindings, err := source.ProvenanceVersionBindings(t.Context(), version.ID)
	require.NoError(t, err)
	require.Len(t, sourceBindings, 1)

	exported := storetest.ExportMetadata(t, source)
	for _, derivedType := range []string{
		"document_event_state",
		"document_event_generation",
		"document_event_head",
		"document_event",
		"document_event_actor",
		"document_event_primary",
		"document_event_build",
		"document_event_dirty",
		"document_event_attempt",
	} {
		assert.NotContains(t, string(exported), `"type":"`+derivedType+`"`)
	}

	lines := bytes.Split(bytes.TrimSpace(exported), []byte{'\n'})
	provenanceIndex, bindingIndex, bindingCount := -1, -1, 0
	for index, line := range lines {
		var header struct {
			Type string `json:"type"`
		}
		require.NoError(t, json.Unmarshal(line, &header))
		switch header.Type {
		case vaultrecord.MetadataProvenanceType:
			provenanceIndex = index
		case vaultrecord.MetadataProvenanceVersionBindingType:
			bindingIndex = index
			bindingCount++
		}
	}
	require.Equal(t, 1, bindingCount)
	assert.Equal(t, provenanceIndex+1, bindingIndex,
		"bindings must immediately follow provenance records")

	restored := storetest.RestoreMetadata(t, exported)
	bindings, err := restored.ProvenanceVersionBindings(t.Context(), version.ID)
	require.NoError(t, err)
	assert.Equal(t, sourceBindings, bindings)

	missing, err := restored.MissingDocumentEventTargetsAfter(t.Context(), storetest.FakeHash("f1"), "", 10)
	require.NoError(t, err)
	require.Len(t, missing, 1)
	assert.Equal(t, version.ID, missing[0].ContentVersionID)
	var stateRows int
	require.NoError(t, restored.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM document_event_state`).Scan(&stateRows))
	assert.Zero(t, stateRows, "read-only coverage must keep event control state lazy")
}

func TestPristineCheckRefusesAnExistingProjection(t *testing.T) {
	t.Parallel()
	source := storetest.New(t)
	exported := storetest.ExportMetadata(t, source)

	target := storetest.New(t)
	storetest.MustExec(t, target.DB, `INSERT INTO document_event_state(
		singleton,contract_version,deriver_fingerprint,input_epoch,publication_epoch,updated_at
	) VALUES(1,'document-events/v1','test',1,1,'2020-01-01T00:00:00Z')`)
	err := target.ImportMetadata(t.Context(), bytes.NewReader(exported))
	require.ErrorContains(t, err, "metadata import target is not pristine")
}
