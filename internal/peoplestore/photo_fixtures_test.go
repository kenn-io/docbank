package peoplestore_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
)

func mustLinkIdentity(tb testing.TB, s *store.Store, identity peoplestore.PersonExternalIdentity, revision int64) peoplestore.PersonExternalIdentity {
	tb.Helper()
	linked, err := s.LinkExternalIdentity(tb.Context(), identity, revision)
	require.NoError(tb, err)
	return linked
}

func mustRetirePerson(tb testing.TB, s *store.Store, id string, revision int64) photostore.Person {
	tb.Helper()
	person, err := s.RetirePerson(tb.Context(), id, revision)
	require.NoError(tb, err)
	return person
}

func mustMergePersons(tb testing.TB, s *store.Store, survivorID, absorbedID, operationID string, survivorRevision, absorbedRevision int64) peoplestore.PersonMergeReceipt {
	tb.Helper()
	receipt, err := s.MergePersons(tb.Context(), survivorID, absorbedID, operationID, survivorRevision, absorbedRevision)
	require.NoError(tb, err)
	return receipt
}

func mustSetCustodian(tb testing.TB, s *store.Store, request peoplestore.CustodianRequest) peoplestore.CustodianAssignment {
	tb.Helper()
	assignment, err := s.SetCustodian(tb.Context(), request)
	require.NoError(tb, err)
	return assignment
}
