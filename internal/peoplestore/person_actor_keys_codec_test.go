package peoplestore_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/storetest"
)

func TestPersonActorKeysAreAcceptedByDocumentEvents(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	person := storetest.MustPerson(t, s, "Ada", "operator")
	storetest.MustAddIdentity(t, s, person.PersonID, person.Revision, peoplestore.PersonIdentity{
		Kind: "handle", ValueDisplay: "chat/user-a", ScopeKind: "workspace", ScopeValue: "synthetic",
		Origin: "operator", EvidenceKind: "operator_assertion", EvidenceID: "handle-claim", Confidence: "operator_asserted",
	})
	person = storetest.MustPersonByID(t, s, person.PersonID)
	mustLinkIdentity(t, s, peoplestore.PersonExternalIdentity{
		PersonID: person.PersonID, System: "msgvault", ArchiveID: "synthetic", UID: "person-a", UIDKind: "vcard_uid", UIDState: "current",
	}, person.Revision)
	page, err := s.ActorKeysForPerson(t.Context(), peoplestore.PersonActorKeysRequest{PersonID: person.PersonID})
	require.NoError(t, err)
	require.Len(t, page.Items, 2)
	for _, key := range page.Items {
		t.Run(strings.SplitN(key, ":", 2)[0], func(t *testing.T) {
			record := storetest.DocumentEventRecord(t, s.VaultID(), "synthetic-version", "a")
			record.Events[0].Actors[0].ActorKey = key
			raw, _, err := document.MarshalDocumentEventsV1(record)
			require.NoError(t, err)
			decoded, _, err := document.DecodeDocumentEventsV1(raw)
			require.NoError(t, err)
			require.Equal(t, key, decoded.Events[0].Actors[0].ActorKey)
		})
	}
}
