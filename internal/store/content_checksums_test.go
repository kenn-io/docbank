package store_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestAuxiliaryChecksumPersistsByAuthoritativeSHA256Identity(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	hash := storetest.FakeHash("a9")
	const md5sum = "f6fdffe48c908deb0f4c3bd36c032e72"
	physical := corestore.BlobPhysical{
		Encoding: "raw", StoredBytes: 9, PackEligible: true, Created: true, MD5: md5sum,
	}
	node := storetest.MustFile(t, s, s.RootID(), "source.bin", hash, 9, "", physical)

	record, err := s.BlobChecksums(t.Context(), hash)
	require.NoError(t, err)
	assert.Equal(t, corestore.BlobChecksumRecord{BlobSHA256: hash, MD5: md5sum}, record)
	assert.Equal(t, hash, node.BlobHash, "MD5 must not replace SHA-256 identity")

	storetest.MustFile(t, s, s.RootID(), "deduplicated.bin", hash, 9, "",
		corestore.BlobPhysical{Encoding: "raw", StoredBytes: 9, PackEligible: true, MD5: md5sum})
	_, err = s.CreateFile(t.Context(), s.RootID(), "disagreement.bin", hash, 9, "",
		corestore.BlobPhysical{Encoding: "raw", StoredBytes: 9, PackEligible: true,
			MD5: "00000000000000000000000000000000"})
	require.ErrorContains(t, err, "different MD5")
}

func TestAuxiliaryChecksumValidationAndMissingBackfillTargets(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	hash := storetest.FakeHash("b8")
	storetest.MustFile(t, s, s.RootID(), "legacy.bin", hash, 4, "")
	_, err := s.BlobChecksums(t.Context(), hash)
	require.ErrorIs(t, err, corestore.ErrNotFound)

	targets, err := s.MissingBlobChecksumTargetsAfter(t.Context(), "", 10)
	require.NoError(t, err)
	require.Equal(t, []store.BlobChecksumTarget{{BlobSHA256: hash, Size: 4}}, targets)

	for _, invalid := range []string{"", "ABCDEF0123456789ABCDEF0123456789", strings.Repeat("g", 32), "abcd"} {
		err = s.RecordVerifiedBlobChecksum(context.Background(), corestore.BlobChecksumRecord{
			BlobSHA256: hash, MD5: invalid,
		})
		require.ErrorContains(t, err, "canonical lowercase MD5")
	}
	require.NoError(t, s.RecordVerifiedBlobChecksum(t.Context(), corestore.BlobChecksumRecord{
		BlobSHA256: hash, MD5: "8d777f385d3dfec8815d20f7496026dc",
	}))
	targets, err = s.MissingBlobChecksumTargetsAfter(t.Context(), "", 10)
	require.NoError(t, err)
	assert.Empty(t, targets)
}

func TestMissingBlobChecksumTargetsCanAdvancePastAFailingHash(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	for index, hash := range []string{storetest.FakeHash("a1"), storetest.FakeHash("b2"), storetest.FakeHash("c3")} {
		storetest.MustFile(t, s, s.RootID(), "source-"+string(rune('a'+index))+".bin", hash, 4, "")
	}

	first, err := s.MissingBlobChecksumTargetsAfter(t.Context(), "", 1)
	require.NoError(t, err)
	require.Equal(t, []store.BlobChecksumTarget{{BlobSHA256: storetest.FakeHash("a1"), Size: 4}}, first)
	second, err := s.MissingBlobChecksumTargetsAfter(t.Context(), first[0].BlobSHA256, 1)
	require.NoError(t, err)
	assert.Equal(t, []store.BlobChecksumTarget{{BlobSHA256: storetest.FakeHash("b2"), Size: 4}}, second)
}
