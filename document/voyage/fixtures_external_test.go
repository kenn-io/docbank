package voyage_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/voyage"
	"go.kenn.io/docbank/document/voyage/voyagetest"
)

// The must helpers are setup steps that tests share. Each one fails the test when
// its step fails. Call the operation directly when its error is what is checked.

func mustPolicy(tb testing.TB, config voyage.PolicyConfig) voyage.Policy {
	tb.Helper()
	result, err := voyage.NewPolicy(config)
	require.NoError(tb, err)
	return result
}

func mustProbe(tb testing.TB, client *voyage.Client, config voyage.ProbeConfig) voyage.CapabilityManifest {
	tb.Helper()
	result, err := voyage.RunCapabilityProbe(tb.Context(), client, config)
	require.NoError(tb, err)
	return result
}

func mustManifest(tb testing.TB, policy voyage.Policy, passed ...string) voyage.CapabilityManifest {
	tb.Helper()
	result, err := voyagetest.SyntheticManifest(policy, passed...)
	require.NoError(tb, err)
	return result
}
