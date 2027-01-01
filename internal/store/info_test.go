package store_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/storetest"
)

func TestInfoSummarizesLogicalVaultAuthority(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	docs := storetest.MustDir(t, s, s.RootID(), "docs")
	archive := storetest.MustDir(t, s, docs.ID, "archive")
	first := storetest.MustFile(t, s, docs.ID, "first.txt", storetest.FakeHash("shared"), 7, "text/plain")
	storetest.MustFile(t, s, archive.ID, "second.txt", storetest.FakeHash("shared"), 7, "text/plain")
	storetest.MustFile(t, s, docs.ID, "third.txt", storetest.FakeHash("unique"), 11, "text/plain")
	storetest.MustTrash(t, s, first.ID, -1)

	info, err := s.Info(ctx)
	require.NoError(t, err)
	assert.Equal(t, s.VaultID(), info.VaultID)
	assert.Equal(t, int64(2), info.LiveFiles)
	assert.Equal(t, int64(2), info.LiveDirectories)
	assert.Equal(t, int64(1), info.TrashedNodes)
	assert.Equal(t, int64(3), info.ContentVersions)
	assert.Equal(t, int64(25), info.LogicalVersionBytes)
	assert.Equal(t, int64(2), info.TrackedBlobs)
	assert.Equal(t, int64(18), info.TrackedBlobBytes)
}

func TestInfoEmptyVaultExcludesVirtualRoot(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)

	info, err := s.Info(t.Context())
	require.NoError(t, err)
	assert.Zero(t, info.LiveFiles)
	assert.Zero(t, info.LiveDirectories)
	assert.Zero(t, info.TrashedNodes)
	assert.Zero(t, info.ContentVersions)
	assert.Zero(t, info.LogicalVersionBytes)
	assert.Zero(t, info.TrackedBlobs)
	assert.Zero(t, info.TrackedBlobBytes)
}
