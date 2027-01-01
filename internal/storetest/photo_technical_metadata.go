package storetest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
)

func PhotoMetadataField(key, namespace, source string, value document.SourceMetadataValueV1) document.SourceMetadataFieldV1 {
	return document.SourceMetadataFieldV1{Key: key, Namespace: namespace, SourceField: source, Value: value}
}

func PhotoString(value string) document.SourceMetadataValueV1 {
	return document.SourceMetadataValueV1{Kind: document.SourceMetadataString, String: &value}
}

func PhotoInteger(value int64) document.SourceMetadataValueV1 {
	return document.SourceMetadataValueV1{Kind: document.SourceMetadataInteger, Integer: &value}
}

func PhotoTimestamp(raw, normalized string, precision document.SourceMetadataTimestampPrecision,
	timezone document.SourceMetadataTimezoneKind, offset string) document.SourceMetadataValueV1 {
	return document.SourceMetadataValueV1{Kind: document.SourceMetadataTimestamp,
		Timestamp: &document.SourceMetadataTimestampV1{Raw: raw, Normalized: normalized,
			Precision: precision, Timezone: timezone, Offset: offset}}
}

func PhotoCanonical(t *testing.T, fields ...document.SourceMetadataFieldV1) []byte {
	t.Helper()
	canonical, _, err := document.MarshalSourceMetadataV1(document.SourceMetadataV1{
		ContractVersion: document.SourceMetadataContractV1, Fields: fields,
	})
	require.NoError(t, err)
	return canonical
}
