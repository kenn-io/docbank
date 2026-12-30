package storetest

import (
	"testing"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
)

func SeedCurrentRoleSearchEvent(t *testing.T, s *store.Store, name, seed string, actors []document.DocumentEventActorV1) corestore.ContentVersion {
	t.Helper()
	return SeedDocumentPeopleEvent(t, s, name, seed, actors, querystore.DocumentEventsDeriverFingerprint)
}
