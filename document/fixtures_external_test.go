package document_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
)

// The must helpers are setup steps that tests share. Each one fails the test when
// its step fails. Call the operation directly when its error is what is checked.

func mustEmbeddingDescriptor(tb testing.TB, value document.EmbeddingDescriptor) document.EmbeddingDescriptor {
	tb.Helper()
	result, err := document.NewEmbeddingDescriptor(value)
	require.NoError(tb, err)
	return result
}

func mustEvidencePolicy(tb testing.TB, maxDocumentChars int) document.EvidencePolicy {
	tb.Helper()
	result, err := document.NewEvidencePolicy(maxDocumentChars)
	require.NoError(tb, err)
	return result
}

func mustInputContract(tb testing.TB, config document.ModelInputContractConfig) document.ModelInputContract {
	tb.Helper()
	result, err := document.NewModelInputContract(config)
	require.NoError(tb, err)
	return result
}

func mustNormalizeEvidence(tb testing.TB, source document.SourceEvidenceV1, policy document.EvidencePolicy) document.NormalizedEvidenceV1 {
	tb.Helper()
	result, err := document.NormalizeEvidenceV1(source, policy)
	require.NoError(tb, err)
	return result
}
