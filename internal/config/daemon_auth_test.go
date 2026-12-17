package config

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProofVerification(t *testing.T) {
	nonce := bytes.Repeat([]byte{0x42}, DaemonAuthNonceBytes)
	proof := DaemonAuthProof("runtime-secret", nonce)

	assert.True(t, VerifyDaemonAuthProof("runtime-secret", nonce, proof))
	assert.False(t, VerifyDaemonAuthProof("wrong-secret", nonce, proof))
	assert.False(t, VerifyDaemonAuthProof("runtime-secret", append([]byte{0x00}, nonce...), proof))
	assert.False(t, VerifyDaemonAuthProof("runtime-secret", nonce, "not-hex"))
}

func TestKeyProofIsDomainSeparatedFromOwnershipProof(t *testing.T) {
	nonce := bytes.Repeat([]byte{0x42}, DaemonAuthNonceBytes)
	proof := DaemonKeyProof("api-key", nonce)

	assert.True(t, VerifyDaemonKeyProof("api-key", nonce, proof))
	assert.False(t, VerifyDaemonKeyProof("other-key", nonce, proof))
	assert.False(t, VerifyDaemonAuthProof("api-key", nonce, proof), "an API key proof is not an ownership proof")
	assert.False(t, VerifyDaemonKeyProof("api-key", nonce, DaemonAuthProof("api-key", nonce)))
}

func TestDaemonExclusionProofRejectsTamperingAndOverflow(t *testing.T) {
	const token = "synthetic-token"
	nonce := []byte("synthetic-nonce")
	cfg := Config{}
	cfg.Server.APIKey = "synthetic-master"
	for i := range 49 {
		name := fmt.Sprintf("DOCBANK_SYNTHETIC_KEY_%d", i)
		t.Setenv(name, fmt.Sprintf("synthetic-key-%d", i))
		cfg.Server.Clients = append(cfg.Server.Clients, ServerClientConfig{Name: fmt.Sprintf("client-%d", i), APIKeyEnv: name})
	}
	require.NoError(t, cfg.ResolveClientKeys(t.TempDir()))
	overflow := cfg.Server.KeyExclusions(token, nonce)
	require.True(t, overflow.Overflow)
	require.True(t, VerifyExclusionsProof(token, nonce, overflow, ExclusionsProof(token, nonce, overflow)))
	cfg.Server.Clients = cfg.Server.Clients[:1]
	data := cfg.Server.KeyExclusions(token, nonce)
	proof := ExclusionsProof(token, nonce, data)
	require.True(t, VerifyExclusionsProof(token, nonce, data, proof))
	data.Fingerprints = []string{}
	require.False(t, VerifyExclusionsProof(token, nonce, data, proof))
	require.False(t, VerifyExclusionsProof(token, []byte("other-nonce"), data, proof))
}
