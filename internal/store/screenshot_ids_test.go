//go:build screenshots

package store

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScreenshotIDs(t *testing.T) {
	a, b := fixtureIDs("vault"), fixtureIDs("vault")
	first := a("photo")
	require.NoError(t, validateUUIDv4(first))
	assert.Equal(t, first, b("photo"))
	assert.NotEqual(t, first, a("tag"))
	second := a("photo")
	assert.NotEqual(t, first, second)
	assert.Equal(t, second, b("photo"))
	assert.NotEqual(t, first, fixtureIDs("other")("photo"))
}

func TestScreenshotSeed(t *testing.T) {
	previousIDs, previousTime := screenshotID, catalogTime
	t.Cleanup(func() { screenshotID, catalogTime = previousIDs, previousTime })
	t.Setenv("DOCBANK_FIXED_EPOCH", "2026-01-15T10:00:00Z")
	t.Setenv("DOCBANK_SCREENSHOT_SEED", "example")
	configureScreenshotIDs()
	first, err := newDisplayUUID("photo")
	require.NoError(t, err)
	s := newTestStore(t)
	dir, err := s.Mkdir(t.Context(), s.rootID, "proof")
	require.NoError(t, err)
	assert.Equal(t, "2026-01-15T10:00:00.000000000Z", dir.ModifiedAt)
	configureScreenshotIDs()
	again, err := newDisplayUUID("photo")
	require.NoError(t, err)
	assert.Equal(t, first, again)
	t.Setenv("DOCBANK_SCREENSHOT_SEED", "")
	configureScreenshotIDs()
	ordinary, err := newDisplayUUID("photo")
	require.NoError(t, err)
	assert.NotEqual(t, first, ordinary)
}
