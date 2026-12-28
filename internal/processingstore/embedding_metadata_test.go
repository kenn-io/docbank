package processingstore_test

import (
	"bytes"
	"testing"

	"encoding/json/jsontext"
	"encoding/json/v2"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
)

func TestEmbeddingGenerationAdmissionOriginMetadataCompatibility(t *testing.T) {
	t.Parallel()
	emptyOrigin := ""
	value := processingstore.MetadataEmbeddingGeneration{
		Type:               processingstore.MetadataEmbeddingGenerationType,
		ID:                 "generation-1",
		SourceVersionID:    "version-1",
		ProfileFingerprint: "profile-1",
		InputCount:         1,
		CreatedAt:          "2026-01-02T03:04:05.000000000Z",
		AdmissionOrigin:    &emptyOrigin,
	}
	var encoded bytes.Buffer
	require.NoError(t, auditstore.NewMetadataJSONWriter(&encoded)(value))
	assert.Contains(t, encoded.String(), `"admission_origin":""`)

	raw := jsontext.Value(bytes.TrimSpace(encoded.Bytes()))
	require.NoError(t, processingstore.RequireMetadataFields(raw,
		store.MetadataRequiredFields[processingstore.MetadataEmbeddingGenerationType],
		store.MetadataNullableFields[processingstore.MetadataEmbeddingGenerationType]))
	var decoded processingstore.MetadataEmbeddingGeneration
	require.NoError(t, corestore.DecodeMetadataRecord(raw, &decoded))
	require.NotNil(t, decoded.AdmissionOrigin)
	assert.Empty(t, *decoded.AdmissionOrigin)

	fields, err := processingstore.DecodeMetadataFields(raw)
	require.NoError(t, err)
	delete(fields, "admission_origin")
	legacyBytes, err := json.Marshal(fields, json.Deterministic(true))
	require.NoError(t, err)
	legacy := jsontext.Value(legacyBytes)
	require.NoError(t, processingstore.RequireMetadataFields(legacy,
		store.MetadataRequiredFields[processingstore.MetadataEmbeddingGenerationType],
		store.MetadataNullableFields[processingstore.MetadataEmbeddingGenerationType]))
	decoded = processingstore.MetadataEmbeddingGeneration{}
	require.NoError(t, corestore.DecodeMetadataRecord(legacy, &decoded))
	assert.Nil(t, decoded.AdmissionOrigin)
}
