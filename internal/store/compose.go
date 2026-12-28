package store

import (
	"time"

	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/querystore"
)

// New assembles a store from its areas. They share core, so a transaction or
// revision that one area starts is visible to the others. New opens nothing:
// Open and OpenPostgres prepare the handles that core holds.
func New(core *corestore.Core) *Store {
	audit := &auditstore.Audit{Core: core}
	processing := &processingstore.Processing{Audit: audit, Core: core, ProviderEgressMu: corestore.NewWaitRWMutex()}
	photos := &photostore.Photos{Processing: processing, Audit: audit, Core: core, PhotoHiddenSessions: make(map[string]time.Time)}
	query := &querystore.Query{Photos: photos, Processing: processing, Core: core}
	people := &peoplestore.People{Query: query, Photos: photos, Processing: processing, Core: core}
	productions := &productionstore.Productions{
		People: people, Query: query, Photos: photos, Processing: processing, Audit: audit, Core: core,
		PhotoExportSlot: make(chan struct{}, 1),
	}
	return &Store{
		Productions: productions, People: people, Query: query, Photos: photos,
		Processing: processing, Audit: audit, Core: core,
	}
}
