package processingstore_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/processingstore"
)

// Media receipts store the grant they were made under, and reading one back
// requires the exact bytes. Released receipts never recorded the grant's expiry.
func TestReleasedReceiptKeepsItsPriorAuthorization(t *testing.T) {
	t.Parallel()
	const released = `{"DisclosureFingerprint":"","InputClasses":[],"Principal":"owner","PriorAuthorization":{"AuthorizedAt":"2026-01-02T03:04:05Z","GrantID":"grant","ProcessingIncarnationID":"incarnation","RevocationFence":1},"ProfileFingerprint":"","RetainedArtifactClasses":[],"Scope":""}`
	request, err := canonical.Decode[processingstore.ProviderOperationAuthorizationRequest]([]byte(released))
	require.NoError(t, err)
	assert.Equal(t, "grant", request.PriorAuthorization.GrantID)

	request.PriorAuthorization.Expiry = time.Date(2026, time.February, 1, 0, 0, 0, 0, time.UTC)
	encoded, err := canonical.Marshal(request)
	require.NoError(t, err)
	assert.True(t, bytes.Equal([]byte(released), encoded), "receipt bytes changed: %s", encoded)
}
