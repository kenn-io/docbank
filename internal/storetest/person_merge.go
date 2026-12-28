package storetest

import (
	"testing"

	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
)

func AddTestPersonIdentity(t *testing.T, s *store.Store, person photostore.Person, kind, value, evidenceID string) (photostore.Person, peoplestore.PersonIdentity) {
	t.Helper()
	identity := MustAddIdentity(t, s, person.PersonID, person.Revision, peoplestore.PersonIdentity{
		Kind: kind, ValueDisplay: value, Origin: "operator", EvidenceKind: "operator_assertion",
		EvidenceID: evidenceID, Confidence: "operator_asserted",
	})
	person = MustPersonByID(t, s, person.PersonID)
	return person, identity
}
