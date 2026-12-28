package storetest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/store"
)

func IngestDocumentEventTarget(t *testing.T, s *store.Store, name, hashSeed string) (corestore.ContentVersion, peoplestore.DocumentEventTarget) {
	t.Helper()
	run, err := s.BeginIngest(t.Context(), "test", "/synthetic")
	require.NoError(t, err)
	node, _, err := s.IngestFile(t.Context(), run, s.RootID(), name, FakeHash(hashSeed), 12,
		"text/plain", "/synthetic/"+name, "2024-01-02T03:04:05Z")
	require.NoError(t, err)
	version, err := s.ContentVersionByID(t.Context(), node.CurrentVersionID)
	require.NoError(t, err)
	var inputRevision int64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COALESCE((SELECT revision
		FROM document_event_dirty WHERE content_version_id=$1),0)`, version.ID).Scan(&inputRevision))
	return version, peoplestore.DocumentEventTarget{
		ContentVersionID: version.ID, BlobHash: version.BlobHash, MIMEType: version.MimeType,
		RecordedAt: version.RecordedAt, NodeID: version.NodeID, Size: version.Size,
		InputEpoch: 1, InputRevision: inputRevision,
	}
}

func DocumentEventRecord(t *testing.T, vaultID, versionID, digestSeed string) document.DocumentEventsV1 {
	t.Helper()
	digest := FakeHash(digestSeed)
	event := document.DocumentEventV1{
		Actors: []document.DocumentEventActorV1{{
			ActorKey: "email:ada@example.test", Address: "ada@example.test",
			Claim: `{"address":"ada@example.test"}`, DisplayName: "Ada", Ordinal: 0,
			Role: "author",
		}},
		AxisKey: "2019-03-04T00:00:00.000000000", ClaimBasis: "source_asserted",
		DateKind: "created", DateValue: "2019-03-04", EvidenceID: "metadata/" + digestSeed,
		EvidenceKind: "source_metadata", EvidenceLocator: "field:created",
		EvidenceSHA256: digest, ParseConfidence: "exact", Precision: "date",
		RawValue: "2019-03-04", SourceKey: "metadata/" + digestSeed + "/created",
		TimezoneKind: "omitted",
	}
	event.EventID = document.DocumentEventID(vaultID, versionID, event.SourceKey, event.DateKind,
		event.DateValue, event.Precision, event.TimezoneKind, event.EvidenceSHA256)
	return document.DocumentEventsV1{
		VaultUID: vaultID, ContentVersionID: versionID,
		ContractVersion: document.DocumentEventsContractV1, DocumentKind: "other",
		Diagnostics: []document.DocumentEventDiagnosticV1{},
		Events:      []document.DocumentEventV1{event},
		Primaries: []document.DocumentEventPrimaryV1{{
			EventID: event.EventID, Reason: "created", RuleID: "primary-rule/v1",
			ScopeClass: "vault", Disclosure: "full",
		}},
		Sources: []document.DocumentEventSourceV1{{
			EvidenceID: event.EvidenceID, EvidenceKind: event.EvidenceKind,
			EvidenceSHA256: digest,
		}},
	}
}

func MustMarshalDocumentEvents(t *testing.T, value document.DocumentEventsV1) []byte {
	t.Helper()
	canonical, _, err := document.MarshalDocumentEventsV1(value)
	require.NoError(t, err)
	return canonical
}

func RequireDocumentEventInputsSHA256(t *testing.T, s *store.Store, target peoplestore.DocumentEventTarget) string {
	t.Helper()
	snapshot, err := s.LoadDocumentEventEvidence(t.Context(), target)
	require.NoError(t, err)
	require.NotEmpty(t, snapshot.InputsSHA256)
	return snapshot.InputsSHA256
}
