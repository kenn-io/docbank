// Package processingstore owns processing profiles, consent, renditions, embeddings, vectors, and media.
package processingstore

import (
	"sync"

	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
)

// Processing is the part of the store that this package owns, on top of the areas it uses.
type Processing struct {
	*auditstore.Audit
	*corestore.Core

	VaultDir                string
	ProviderEgressMu        corestore.WaitRWMutex // Orders call registration against revocation.
	providerCalls           sync.Map              // *ProviderEgressFence -> ProcessingConsentRevocationRequest
	laneControlsMu          sync.Mutex
	vectorSourceMu          sync.Mutex
	VectorSourceMemos       map[string]vectorSourceMemo
	vectorBackend           vectorStoreState
	maxSearchSourceFenceIDs int // Test override; zero uses MaxSearchSourceFenceIDs.
	RenditionClaimScanLimit int // Test override; zero uses 64.
}
