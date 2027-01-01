// Package photostore owns photo assets, edits, stacks, faces, checkouts, and the file imports that create them.
package photostore

import (
	"sync"
	"time"

	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
)

// Photos is the part of the store that this package owns, on top of the areas it uses.
type Photos struct {
	*processingstore.Processing
	*auditstore.Audit
	*corestore.Core

	PhotoPublicationTreeMu   sync.RWMutex
	photoPublicationMu       sync.Mutex
	photoPublicationLocks    map[string]*photoPublicationLock
	PhotoHiddenNow           func() time.Time
	photoHiddenAuthMu        sync.Mutex // Serialize session creation and revocation across database commits.
	photoHiddenSessionsMu    sync.Mutex
	PhotoHiddenSessions      map[string]time.Time
	MaxOpenPersonCandidates  int // Test override; zero uses MaxOpenPersonCandidates.
	photoEditReceiptMaxBytes int // Test override; zero uses MaxBatchTagReceiptJSONBytes.
	PhotoFaceMaxRejections   int // Test override; zero uses maxPhotoFaceRejections.
	PhotoSetReceiptChunkSize int // Test override; zero uses 256.
	MaxPhotoAuthoredTargets  int // Test override; zero uses MaxBatchTagTargets.
	PhotoSelectChunkSize     int // Test override; zero uses PhotoSelectionChunkSize.
}
