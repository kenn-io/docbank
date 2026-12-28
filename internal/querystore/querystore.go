// Package querystore owns search, saved queries, collections, and query snapshots.
package querystore

import (
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
)

// Query is the part of the store that this package owns, on top of the areas it uses.
type Query struct {
	*photostore.Photos
	*processingstore.Processing
	*corestore.Core

	BeforeLexicalPinHook func() // Test hook invoked between reading and pinning a retained lexical generation.
}
