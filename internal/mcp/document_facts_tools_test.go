package mcp

import (
	"fmt"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
)

func TestDocumentFactsToolsRejectAmbiguousSelection(t *testing.T) {
	for _, name := range []string{"get_document_dates", "get_document_people"} {
		for _, args := range []map[string]any{{}, {"node_id": 1, "content_version_id": "00000000-0000-4000-8000-000000000000"}} {
			wireErr := decodeWireError(t, callToolWire(t, name, args))
			require.EqualValues(t, jsonrpc.CodeInvalidParams, wireErr.Code)
			require.Equal(t, "invalid tool arguments: "+name+" needs either node_id or content_version_id, not both", wireErr.Message)
		}
	}
}

func TestDocumentFactsPagesRejectChangedFacts(t *testing.T) {
	f := newNativeExportFixture(t)
	file := f.addFile(t, "pages.txt", "synthetic")
	for i := range 101 {
		person, err := f.catalog.CreatePerson(t.Context(), fmt.Sprintf("Person %03d", i), "operator")
		require.NoError(t, err)
		_, err = f.catalog.AssertDocumentPerson(t.Context(), photostore.PersonDocumentAssertion{ContentVersionID: file.VersionID, PersonID: person.PersonID, Role: "custodian", Action: "assert", Revision: 1})
		require.NoError(t, err)
	}
	server := newSearchProcessingServer(t, f, nil)
	page := func() map[string]any {
		return exportCall(t, server, "get_document_people", map[string]any{"node_id": file.NodeID})
	}
	continuePage := func(p map[string]any) map[string]any {
		return exportCall(t, server, "get_document_people", map[string]any{"node_id": file.NodeID, "offset": p["next_offset"], "snapshot": p["snapshot"]})
	}
	p := page()
	require.NotNil(t, p["next_offset"])
	require.NotEmpty(t, continuePage(p)["assertions"])
	require.Equal(t, "stale_facts", exportCall(t, server, "get_document_people", map[string]any{"node_id": file.NodeID, "offset": p["next_offset"]})["code"])
	person, err := f.catalog.CreatePerson(t.Context(), "Earlier Author", "operator")
	require.NoError(t, err)
	_, err = f.catalog.AssertDocumentPerson(t.Context(), photostore.PersonDocumentAssertion{ContentVersionID: file.VersionID, PersonID: person.PersonID, Role: "author", Action: "assert", Revision: 1})
	require.NoError(t, err)
	require.Equal(t, "stale_facts", continuePage(p)["code"])
	p = page()
	hash, size, err := f.blobs.WriteContext(t.Context(), strings.NewReader("replacement"))
	require.NoError(t, err)
	node, err := f.catalog.NodeByID(t.Context(), file.NodeID)
	require.NoError(t, err)
	_, _, err = f.catalog.ReplaceContent(t.Context(), node.ID, node.Revision, hash, size, "text/plain")
	require.NoError(t, err)
	require.Equal(t, "stale_facts", continuePage(p)["code"])
}

func TestDocumentFactsToolsUseSafeDisclosure(t *testing.T) {
	f := newNativeExportFixture(t)
	file := f.addFile(t, "example.txt", "synthetic")
	publicDate := publishDocumentFactsTestDates(t, f.catalog, file.VersionID)
	person, err := f.catalog.CreatePerson(t.Context(), "Bcc Person", "operator")
	require.NoError(t, err)
	_, err = f.catalog.AssertDocumentPerson(t.Context(), photostore.PersonDocumentAssertion{ContentVersionID: file.VersionID, PersonID: person.PersonID, Role: "blind_copy", Action: "assert", Revision: 1})
	require.NoError(t, err)
	author, err := f.catalog.CreatePerson(t.Context(), "Visible Author", "operator")
	require.NoError(t, err)
	_, err = f.catalog.AssertDocumentPerson(t.Context(), photostore.PersonDocumentAssertion{ContentVersionID: file.VersionID, PersonID: author.PersonID, Role: "author", Action: "assert", Revision: 1})
	require.NoError(t, err)
	directory, err := f.catalog.Mkdir(t.Context(), f.catalog.RootID(), "empty")
	require.NoError(t, err)
	server := newSearchProcessingServer(t, f, nil)
	for _, selector := range []map[string]any{{"node_id": file.NodeID}, {"content_version_id": file.VersionID}} {
		for _, name := range []string{"get_document_dates", "get_document_people"} {
			output := exportCall(t, server, name, selector)
			require.Equal(t, file.VersionID, output["content_version_id"])
			assertSchemaAccepts(t, catalogMap(toolCatalog(ServerOptions{}))[name].OutputSchema, output)
			if name == "get_document_people" {
				assertions, ok := output["assertions"].([]any)
				require.True(t, ok)
				require.Len(t, assertions, 1)
				assertion, ok := assertions[0].(map[string]any)
				require.True(t, ok)
				require.Equal(t, "Visible Author", assertion["display_name"])
			} else {
				require.Equal(t, "published", output["state"])
				claims, ok := output["claims"].([]any)
				require.True(t, ok)
				require.Len(t, claims, 1)
				claim, ok := claims[0].(map[string]any)
				require.True(t, ok)
				require.Equal(t, publicDate, claim["event_id"])
			}
		}
	}
	for _, name := range []string{"get_document_dates", "get_document_people"} {
		for _, args := range []map[string]any{{"node_id": directory.ID}, {"node_id": directory.ID, "offset": 1, "snapshot": "sha256:" + strings.Repeat("0", 64)}} {
			output := exportCall(t, server, name, args)
			require.Equal(t, "no_content_version", output["code"])
			require.Contains(t, output["message"], "no current content version")
		}
	}
}

func publishDocumentFactsTestDates(t *testing.T, catalog *store.Store, versionID string) string {
	t.Helper()
	ctx := t.Context()
	fingerprint := querystore.DocumentEventsDeriverFingerprint
	targets, err := catalog.MissingDocumentEventTargetsAfter(ctx, fingerprint, "", 1)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, versionID, targets[0].ContentVersionID)
	evidence, err := catalog.LoadDocumentEventEvidence(ctx, targets[0])
	require.NoError(t, err)
	source := document.DocumentEventSourceV1{
		EvidenceKind: "source_metadata", EvidenceID: "synthetic-metadata", EvidenceSHA256: strings.Repeat("a", 64),
	}
	record := document.DocumentEventsV1{
		VaultUID: catalog.VaultID(), ContentVersionID: versionID, ContractVersion: document.DocumentEventsContractV1,
		DocumentKind: "other", Sources: []document.DocumentEventSourceV1{source},
	}
	for _, fixture := range []struct {
		kind      document.DateKind
		date      string
		sensitive bool
	}{{"created", "2026-03-10", false}, {"modified", "2026-03-11", true}} {
		claim := document.DocumentEventV1{
			DateKind: fixture.kind, DateValue: fixture.date, Precision: "date", TimezoneKind: "omitted",
			AxisKey: fixture.date + "T00:00:00.000000000", ClaimBasis: "source_asserted", ParseConfidence: "exact",
			EvidenceKind: source.EvidenceKind, EvidenceID: source.EvidenceID, EvidenceSHA256: source.EvidenceSHA256,
			SourceKey: "synthetic/" + string(fixture.kind), Sensitive: fixture.sensitive,
		}
		claim.EventID = document.DocumentEventID(record.VaultUID, versionID, claim.SourceKey, claim.DateKind, claim.DateValue,
			claim.Precision, claim.TimezoneKind, claim.EvidenceSHA256)
		record.Events = append(record.Events, claim)
	}
	raw, _, err := document.MarshalDocumentEventsV1(record)
	require.NoError(t, err)
	_, err = catalog.PublishDocumentEvents(ctx, targets[0], fingerprint, evidence.InputsSHA256, raw)
	require.NoError(t, err)
	return record.Events[0].EventID
}

func TestDocumentDatesPagePreservesClaimsAndPrimaryWithinEnvelope(t *testing.T) {
	versionID := "00000000-0000-4000-8000-000000000001"
	dates := api.VersionDates{ContentVersionID: versionID, NodeID: 1, State: "published"}
	axis, err := document.EventAxisKey("2026-03-10", "date", "omitted", nil)
	require.NoError(t, err)
	for i := range 12 {
		evidenceID := fmt.Sprintf("metadata-%d", i)
		evidenceHash := strings.Repeat("a", 64)
		eventID := document.DocumentEventID("vault-uid-1", versionID, evidenceID, "created", "2026-03-10", "date", "omitted", evidenceHash)
		claim := api.VersionDateClaim{EventID: eventID, DateKind: "created", DateValue: "2026-03-10", RawValue: strings.Repeat("\\\"", 30000), Precision: "date", TimezoneKind: "omitted", AxisKey: axis, ClaimBasis: "source_asserted", ParseConfidence: "exact", EvidenceKind: "source_metadata", EvidenceID: evidenceID,
			When: api.WhenV1{State: "date", Precision: "date", Date: "2026-03-10"}}
		dates.Claims = append(dates.Claims, claim)
	}
	dates.Claims[0].Primary = true
	dates.Claims[0].When.PlacedBy = &api.WhenPlacedBy{Source: "created", Rule: document.PrimaryRuleV1, EventID: dates.Claims[0].EventID, ClaimBasis: "source_asserted"}
	dates.Primary = &api.VersionDatePrimary{EventID: dates.Claims[0].EventID, Reason: "created_date", RuleID: document.PrimaryRuleV1, Disclosure: "safe"}
	dates.Diagnostics = []api.FactDiagnostic{{Code: "warning", Detail: "synthetic"}}
	var claims []api.VersionDateClaim
	var diagnostics []api.FactDiagnostic
	snapshot, err := factsSnapshot(dates)
	require.NoError(t, err)
	offset := 0
	for {
		page, err := documentDatesPage(dates, offset, snapshot)
		require.NoError(t, err)
		_, outputSchema := getDocumentDatesSchemas()
		assertSchemaAccepts(t, outputSchema, structuredMap(t, page))
		size, err := toolEnvelopeBytes(page, nil)
		require.NoError(t, err)
		require.Less(t, size, maxToolResponseBytes)
		require.Equal(t, dates.Primary, page.Primary)
		claims = append(claims, page.Claims...)
		diagnostics = append(diagnostics, page.Diagnostics...)
		if page.NextOffset == nil {
			break
		}
		require.Greater(t, *page.NextOffset, offset)
		if offset == 0 {
			require.Less(t, *page.NextOffset, len(dates.Claims))
		}
		offset = *page.NextOffset
	}
	require.Equal(t, dates.Claims, claims)
	require.Equal(t, dates.Diagnostics, diagnostics)
	require.Positive(t, offset)
	dates.Diagnostics = []api.FactDiagnostic{{Code: "warning", Detail: strings.Repeat("x", maxToolResponseBytes)}}
	dates.Claims = nil
	_, err = documentDatesPage(dates, 0, snapshot)
	require.ErrorIs(t, err, errToolResultTooLarge)
}

func TestDocumentPeoplePagePreservesAllArraysWithinEnvelope(t *testing.T) {
	people := api.VersionPeople{ContentVersionID: "00000000-0000-4000-8000-000000000001", State: "published"}
	for i := range 40 {
		edge := api.VersionPersonEdge{PersonID: fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1), DisplayName: "Example Person", Role: "author", Basis: "identifier_match", Confidence: "exact_identifier", EvidenceKind: "source_metadata", EvidenceID: "metadata", RawLabel: "Example Person", ClaimCount: 1, LinkedContact: true}
		for j := range document.MaxPersonExternalIdentities {
			edge.External = append(edge.External, api.FactExternal{System: "msgvault", ArchiveID: fmt.Sprintf("archive-%03d-%s", j, strings.Repeat("a", 110)), UID: fmt.Sprintf("person-%03d-%s", i, strings.Repeat("u", 240))})
		}
		people.Edges = append(people.Edges, edge)
	}
	people.Assertions = []api.VersionPersonAssertion{{AssertionID: "00000000-0000-4000-8000-000000000101", PersonID: people.Edges[0].PersonID, DisplayName: "Example Person", Role: "author", Action: "assert", RecordedAt: "2026-03-10T00:00:00Z", Revision: 1}}
	people.Unresolved = []api.VersionUnresolvedName{{RawLabel: "Unresolved Person", Role: "author", CandidateIDs: []string{"00000000-0000-4000-8000-000000000102", "00000000-0000-4000-8000-000000000103"}, EvidenceKind: "source_metadata", EvidenceID: "source-a"}, {RawLabel: "Without Candidate", Role: "author", EvidenceKind: "source_metadata", EvidenceID: "source-b"}}
	var edges []api.VersionPersonEdge
	var assertions []api.VersionPersonAssertion
	var unresolved []api.VersionUnresolvedName
	snapshot, err := factsSnapshot(people)
	require.NoError(t, err)
	for offset := 0; ; {
		page, err := documentPeoplePage(people, offset, snapshot)
		require.NoError(t, err)
		size, err := toolEnvelopeBytes(page, nil)
		require.NoError(t, err)
		require.Less(t, size, maxToolResponseBytes)
		require.Equal(t, people.ContentVersionID, page.ContentVersionID)
		require.Equal(t, people.State, page.State)
		edges = append(edges, page.Edges...)
		assertions = append(assertions, page.Assertions...)
		unresolved = append(unresolved, page.Unresolved...)
		_, outputSchema := getDocumentPeopleSchemas()
		assertSchemaAccepts(t, outputSchema, structuredMap(t, page))
		if page.NextOffset == nil {
			break
		}
		require.Greater(t, *page.NextOffset, offset)
		if offset == 0 {
			require.Less(t, *page.NextOffset, len(people.Edges))
		}
		offset = *page.NextOffset
	}
	require.Equal(t, people.Edges, edges)
	require.Equal(t, people.Assertions, assertions)
	require.Equal(t, people.Unresolved, unresolved)
}
