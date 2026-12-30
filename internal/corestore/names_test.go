package corestore_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func TestSuffixRoundTrip(t *testing.T) {
	t.Parallel()
	base, ext := vaultrecord.SplitSuffix("report.pdf")
	assert.Equal(t, "report", base)
	assert.Equal(t, ".pdf", ext)

	base, ext = vaultrecord.SplitSuffix(".bashrc")
	assert.Equal(t, ".bashrc", base)
	assert.Empty(t, ext)

	base, ext = vaultrecord.SplitSuffix("archive.tar.gz")
	assert.Equal(t, "archive.tar", base)
	assert.Equal(t, ".gz", ext)

	assert.Equal(t, "report.pdf", vaultrecord.SuffixedName("report", ".pdf", 1))
	assert.Equal(t, "report (2).pdf", vaultrecord.SuffixedName("report", ".pdf", 2))

	n, ok := corestore.ParseSuffix("report.pdf", "report", ".pdf")
	assert.True(t, ok)
	assert.Equal(t, 1, n)
	n, ok = corestore.ParseSuffix("report (7).pdf", "report", ".pdf")
	assert.True(t, ok)
	assert.Equal(t, 7, n)
	_, ok = corestore.ParseSuffix("other.pdf", "report", ".pdf")
	assert.False(t, ok)
	_, ok = corestore.ParseSuffix("report (x).pdf", "report", ".pdf")
	assert.False(t, ok)
}
