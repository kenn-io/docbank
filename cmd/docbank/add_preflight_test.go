package main

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/docbank/internal/api"
)

func TestIngestPreflightLinesUpWideExtensions(t *testing.T) {
	cmd, out := processingTestCommand()
	printIngestPreflight(cmd, api.IngestPreflightReport{FileTypes: []api.IngestFileType{
		{Extension: ".請求書", Files: 7},
		{Extension: ".txt", Files: 9},
	}})
	assert.Equal(t, displayColumn(t, out.String(), "7 file(s)"), displayColumn(t, out.String(), "9 file(s)"))
}
