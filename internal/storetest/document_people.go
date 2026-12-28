package storetest

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/store"
)

func SeedDocumentPeopleEvent(t *testing.T, s *store.Store, name, seed string, actors []document.DocumentEventActorV1, fingerprints ...string) corestore.ContentVersion {
	t.Helper()
	fingerprint := FakeHash("e0")
	if len(fingerprints) > 0 {
		fingerprint = fingerprints[0]
	}
	version, target := IngestDocumentEventTarget(t, s, name, seed)
	MustExec(t, s.DB, `INSERT INTO document_event_state(singleton,contract_version,deriver_fingerprint,input_epoch,publication_epoch,updated_at) VALUES(1,$1,$2,$3,$4,$5) ON CONFLICT(singleton) DO NOTHING`,
		document.DocumentEventsContractV1, fingerprint, 1, 1, corestore.NowRFC3339())
	record := DocumentEventRecord(t, s.VaultID(), version.ID, seed)
	if actors != nil {
		record.Events[0].Actors = actors
	}
	raw, _, err := document.MarshalDocumentEventsV1(record)
	require.NoError(t, err)
	inputsSHA := RequireDocumentEventInputsSHA256(t, s, target)
	_, err = s.PublishDocumentEvents(t.Context(), target, fingerprint, inputsSHA, raw)
	require.NoError(t, err)
	return version
}

func DocumentPeoplePublicationForInput(t *testing.T, input peoplestore.DocumentPeopleInputs) peoplestore.DocumentPeoplePublication {
	t.Helper()
	raw, err := canonical.Marshal(input)
	require.NoError(t, err)
	sum := FakeSHA256(raw)
	claim := input.Actors[0]
	person := input.Bindings[claim.ActorKey][0]
	return peoplestore.DocumentPeoplePublication{
		People: document.DocumentPeopleV1{ContractVersion: document.PersonContractV1,
			ContentVersionID: input.ContentVersionID, EventGenerationID: input.EventGenerationID,
			Edges: []document.DocumentPersonEdgeV1{{PersonID: person.PersonID, Role: claim.Role,
				ActorKey: claim.ActorKey, EvidenceKind: claim.EvidenceKind, EvidenceID: claim.EvidenceID,
				Confidence: "exact_identifier", Basis: "identifier_match", RawLabel: claim.DisplayName,
				ClaimCount: 1, FirstAxisKey: claim.AxisKey, LastAxisKey: claim.AxisKey}}},
		InputsSHA256: sum, ResolverFingerprint: document.PersonResolverFingerprint(), NodeID: input.NodeID,
		BindingEpoch: input.BindingEpoch, AssertionRevisions: input.AssertionRevisions, NodeRevision: input.NodeRevision,
	}
}

func FakeSHA256(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
