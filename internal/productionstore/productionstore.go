// Package productionstore owns exports, load file packages, Bates numbering, and mailbox jobs.
package productionstore

import (
	"sync"

	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
)

// Productions is the part of the store that this package owns, on top of the areas it uses.
type Productions struct {
	*peoplestore.People
	*querystore.Query
	*photostore.Photos
	*processingstore.Processing
	*auditstore.Audit
	*corestore.Core

	unsavedImportFailures sync.Map // worker name -> unsavedImportFailure
	PhotoExportSlot       chan struct{}
	ExportChunkSize       int // Test override for upload chunks and seal checks; zero uses bundle.ChunkMembers.
	MailboxMaxChunks      int // Test override; zero uses MailboxMaxChunks.
}
