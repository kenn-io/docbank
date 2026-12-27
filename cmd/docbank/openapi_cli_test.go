package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestOpenAPICommand(t *testing.T) {
	out := mustCLI(t, "openapi")
	assert.Contains(t, out, "openapi: 3", "output is the YAML document")
	assert.Contains(t, out, "/api/v1/nodes")
}
