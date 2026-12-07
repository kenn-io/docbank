package store

import (
	"bytes"
	"testing"

	"encoding/json/jsontext"
	"encoding/json/v2"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEmbeddingGenerationAdmissionOriginMetadataCompatibility(t *testing.T) {
	t.Parallel()
	emptyOrigin := ""
	value := metadataEmbeddingGeneration{
		Type:               metadataEmbeddingGenerationType,
		ID:                 "generation-1",
		SourceVersionID:    "version-1",
		ProfileFingerprint: "profile-1",
		InputCount:         1,
		CreatedAt:          "2026-01-02T03:04:05.000000000Z",
		AdmissionOrigin:    &emptyOrigin,
	}
	var encoded bytes.Buffer
	require.NoError(t, newMetadataJSONWriter(&encoded)(value))
	assert.Contains(t, encoded.String(), `"admission_origin":""`)

	raw := jsontext.Value(bytes.TrimSpace(encoded.Bytes()))
	require.NoError(t, requireMetadataFields(raw,
		metadataRequiredFields[metadataEmbeddingGenerationType],
		metadataNullableFields[metadataEmbeddingGenerationType]))
	var decoded metadataEmbeddingGeneration
	require.NoError(t, decodeMetadataRecord(raw, &decoded))
	require.NotNil(t, decoded.AdmissionOrigin)
	assert.Empty(t, *decoded.AdmissionOrigin)

	fields, err := decodeMetadataFields(raw)
	require.NoError(t, err)
	delete(fields, "admission_origin")
	legacyBytes, err := json.Marshal(fields, json.Deterministic(true))
	require.NoError(t, err)
	legacy := jsontext.Value(legacyBytes)
	require.NoError(t, requireMetadataFields(legacy,
		metadataRequiredFields[metadataEmbeddingGenerationType],
		metadataNullableFields[metadataEmbeddingGenerationType]))
	decoded = metadataEmbeddingGeneration{}
	require.NoError(t, decodeMetadataRecord(legacy, &decoded))
	assert.Nil(t, decoded.AdmissionOrigin)
}
