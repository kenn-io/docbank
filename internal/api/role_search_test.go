package api_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/report"
)

// Every snapshot-building route refuses Bcc, including inside saved queries.
func TestRoleSearchBrowserPrivacyRouteMatrix(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	person, err := s.CreatePerson(t.Context(), "Matrix Concealed", "operator")
	require.NoError(t, err)
	hash, size, err := s.Blobs.WriteContext(t.Context(), strings.NewReader("synthetic letter"))
	require.NoError(t, err)
	node, err := s.CreateFile(t.Context(), s.RootID(), "letter.txt", hash, size, "text/plain")
	require.NoError(t, err)
	_, err = s.AssertDocumentPerson(t.Context(), store.PersonDocumentAssertion{ContentVersionID: node.CurrentVersionID, PersonID: person.PersonID, Role: "blind_copy", Action: "assert", Revision: 1})
	require.NoError(t, err)
	browser := map[string]string{"X-Api-Key": "", api.WebSessionHeader: issueWebSession(t, ts), "If-Match": `"1"`}
	payload := `{"syntax":"advanced","text":"bcc:\"Matrix Concealed\""}`
	saved, _ := createSavedQuery(t, ts.URL, "Matrix concealed", payload)
	nested := fmt.Sprintf(`{"syntax":"advanced","text":%q}`, `saved:"Matrix concealed"`)
	exportQuery := fmt.Sprintf(`{"v":1,"syntax":"advanced","mode":"lexical","filters":{},"sort":{"field":"name","direction":"asc"},"text":%q}`, `saved:"Matrix concealed"`)
	routes := []struct{ name, path, body string }{
		{"parse", queryParsePath, payload},
		{"highlights", queryHighlightsPath, nested},
		{"workspace", "/api/v1/workspace/queries", `{"query":` + payload + `}`},
		{"saved run", "/api/v1/saved-queries/" + saved.ID + "/runs", `{}`},
		{"query export", "/api/v1/exports/sources", `{"operation_id":"33333333-3333-4333-8333-333333333333","kind":"query","query":` + exportQuery + `}`},
		{"saved export", "/api/v1/exports/sources", fmt.Sprintf(`{"operation_id":"44444444-4444-4444-8444-444444444444","kind":"saved_query","saved_query_id":%q,"saved_query_revision":1}`, saved.ID)},
		{"report", "/api/v1/search-exports", fmt.Sprintf(`{"version":1,"all_documents":true,"timezone":"UTC","coverage_mode":"available_only","terms":[{"number":1,"expression":%q,"syntax":"advanced","dates":{"start":"2020-01-01","end":"2100-01-01"}}]}`, `saved:"Matrix concealed"`)},
	}
	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			resp, body := rawJSONRequest(t, ts.URL, http.MethodPost, route.path, browser, route.body)
			require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
			require.Contains(t, body, "invalid_query")
			require.Contains(t, body, "bcc searches are unavailable here")
		})
	}
	t.Run("API key retains Bcc", func(t *testing.T) {
		resp, body := rawJSONRequest(t, ts.URL, http.MethodPost, "/api/v1/workspace/queries", map[string]string{"X-Api-Key": testAPIKey}, `{"query":{"syntax":"advanced","text":"bcc:\"Matrix Concealed\""},"page_size":50}`)
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		var page api.WorkspaceQueryResponse
		require.NoError(t, json.Unmarshal([]byte(body), &page))
		require.Len(t, page.Rows, 1)
		require.Equal(t, "letter.txt", page.Rows[0].Name)
	})
}

func TestRoleSearchPeopleEvidenceWireFields(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	hash, size, err := s.Blobs.WriteContext(t.Context(), strings.NewReader("synthetic letter"))
	require.NoError(t, err)
	node, err := s.CreateFile(t.Context(), s.RootID(), "letter.txt", hash, size, "text/plain")
	require.NoError(t, err)
	browser := map[string]string{"X-Api-Key": "", api.WebSessionHeader: issueWebSession(t, ts)}

	visible, err := s.CreatePerson(t.Context(), "Matrix Sender", "operator")
	require.NoError(t, err)
	_, err = s.AssertDocumentPerson(t.Context(), store.PersonDocumentAssertion{ContentVersionID: node.CurrentVersionID, PersonID: visible.PersonID, Role: "sender", Action: "assert", Revision: 1})
	require.NoError(t, err)
	_, err = s.AssertDocumentPerson(t.Context(), store.PersonDocumentAssertion{ContentVersionID: node.CurrentVersionID, PersonID: visible.PersonID, Role: "author", Action: "assert", Revision: 1})
	require.NoError(t, err)
	ctx := t.Context()
	require.NoError(t, s.EnsureDocumentEventRecipe(ctx, store.DocumentEventsDeriverFingerprint))
	targets, err := s.MissingDocumentEventTargetsAfter(ctx, store.DocumentEventsDeriverFingerprint, "", 100)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	target := targets[0]
	evidence, err := s.LoadDocumentEventEvidence(ctx, target)
	require.NoError(t, err)
	record := document.DocumentEventsV1{VaultUID: s.VaultID(), ContentVersionID: target.ContentVersionID, ContractVersion: document.DocumentEventsContractV1, DocumentKind: store.DocumentEventKindForMIMEType(target.MIMEType), Diagnostics: []document.DocumentEventDiagnosticV1{}, Events: []document.DocumentEventV1{}, Primaries: []document.DocumentEventPrimaryV1{}, Sources: []document.DocumentEventSourceV1{}}
	raw, _, err := document.MarshalDocumentEventsV1(record)
	require.NoError(t, err)
	_, err = s.PublishDocumentEvents(ctx, target, store.DocumentEventsDeriverFingerprint, evidence.InputsSHA256, raw)
	require.NoError(t, err)
	input, err := s.PrepareDocumentPeopleInputs(ctx, node.CurrentVersionID)
	require.NoError(t, err)
	raw, err = canonical.Marshal(input)
	require.NoError(t, err)
	digest := sha256.Sum256(raw)
	_, err = s.PublishDocumentPeople(ctx, store.DocumentPeoplePublication{People: document.DocumentPeopleV1{ContractVersion: document.PersonContractV1, ContentVersionID: node.CurrentVersionID, EventGenerationID: input.EventGenerationID, Edges: []document.DocumentPersonEdgeV1{}}, InputsSHA256: hex.EncodeToString(digest[:]), ResolverFingerprint: document.PersonResolverFingerprint(), NodeID: input.NodeID, NodeRevision: input.NodeRevision, BindingEpoch: input.BindingEpoch})
	require.NoError(t, err)
	request := fmt.Sprintf(`{"query":{"syntax":"advanced","text":"from:\"Matrix Sender\"","filters":{"people":[{"person_id":%q,"roles":["sender"]},{"person_id":%q,"roles":["author"]}]}},"facets":["person_role"]}`, visible.PersonID, visible.PersonID)
	resp, body := rawJSONRequest(t, ts.URL, http.MethodPost, "/api/v1/workspace/queries", browser, request)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var page api.WorkspaceQueryResponse
	require.NoError(t, json.Unmarshal([]byte(body), &page))
	require.Len(t, page.Rows, 1)
	require.NotEmpty(t, page.Rows[0].MatchedRoles)
	require.Len(t, page.Facets, 1)
	require.Len(t, page.Facets[0].Values, 1)
	require.NotEmpty(t, page.Facets[0].Values[0].Roles)
	require.NotEmpty(t, page.Facets[0].Values[0].SelectedPersonIDs)
}

func TestSavedDateRunUsesSameSafeDisclosureAsWorkspace(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	ctx := t.Context()
	hash, size, err := s.Blobs.WriteContext(ctx, strings.NewReader("synthetic letter"))
	require.NoError(t, err)
	node, err := s.CreateFile(ctx, s.RootID(), "letter.txt", hash, size, "text/plain")
	require.NoError(t, err)
	require.NoError(t, s.EnsureDocumentEventRecipe(ctx, store.DocumentEventsDeriverFingerprint))
	targets, err := s.MissingDocumentEventTargetsAfter(ctx, store.DocumentEventsDeriverFingerprint, "", 100)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	target := targets[0]
	evidence, err := s.LoadDocumentEventEvidence(ctx, target)
	require.NoError(t, err)
	digest := strings.Repeat("a", 64)
	event := document.DocumentEventV1{
		Actors:  []document.DocumentEventActorV1{{ActorKey: "email:hidden@example.test", Address: "hidden@example.test", Claim: `{"address":"hidden@example.test"}`, DisplayName: "Hidden", Ordinal: 0, Role: "author", Sensitive: true}},
		AxisKey: "2019-03-04T00:00:00.000000000", ClaimBasis: "source_asserted", DateKind: "created", DateValue: "2019-03-04", EvidenceID: "metadata/synthetic", EvidenceKind: "source_metadata", EvidenceLocator: "field:created", EvidenceSHA256: digest, ParseConfidence: "exact", Precision: "date", RawValue: "2019-03-04", SourceKey: "metadata/synthetic/created", TimezoneKind: "omitted",
	}
	event.EventID = document.DocumentEventID(s.VaultID(), node.CurrentVersionID, event.SourceKey, event.DateKind, event.DateValue, event.Precision, event.TimezoneKind, event.EvidenceSHA256)
	primary, ok := document.SelectPrimaryEvent([]document.DocumentEventV1{event}, "other", "vault", "full")
	require.True(t, ok)
	record := document.DocumentEventsV1{VaultUID: s.VaultID(), ContentVersionID: node.CurrentVersionID, ContractVersion: document.DocumentEventsContractV1, DocumentKind: "other", Diagnostics: []document.DocumentEventDiagnosticV1{}, Events: []document.DocumentEventV1{event}, Primaries: []document.DocumentEventPrimaryV1{primary}, Sources: []document.DocumentEventSourceV1{{EvidenceID: event.EvidenceID, EvidenceKind: event.EvidenceKind, EvidenceSHA256: digest}}}
	raw, _, err := document.MarshalDocumentEventsV1(record)
	require.NoError(t, err)
	_, err = s.PublishDocumentEvents(ctx, target, store.DocumentEventsDeriverFingerprint, evidence.InputsSHA256, raw)
	require.NoError(t, err)
	payload := `{"syntax":"advanced","text":"date_kind:created date:2019-03-04"}`
	saved, _ := createSavedQuery(t, ts.URL, "Sensitive date", payload)
	for _, tc := range []struct {
		path, body string
		count      int
	}{
		{"/api/v1/workspace/queries", `{"query":` + payload + `}`, 0},
		{"/api/v1/workspace/queries", `{"query":` + payload + `,"disclosure":"full"}`, 1},
		{"/api/v1/saved-queries/" + saved.ID + "/runs", `{}`, 0},
	} {
		headers := map[string]string{"X-Api-Key": testAPIKey, "If-Match": `"1"`}
		resp, body := rawJSONRequest(t, ts.URL, http.MethodPost, tc.path, headers, tc.body)
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		var rows []api.WorkspaceQueryRow
		if strings.Contains(tc.path, "/saved-queries/") {
			var response api.SavedQueryRunResult
			require.NoError(t, json.Unmarshal([]byte(body), &response))
			rows = response.Snapshot.Rows
		} else {
			var response api.WorkspaceQueryResponse
			require.NoError(t, json.Unmarshal([]byte(body), &response))
			rows = response.Rows
		}
		require.Len(t, rows, tc.count, tc.path)
	}

	for _, tc := range []struct{ name, body string }{
		{"empty control", `{"operation_id":"11111111-1111-4111-8111-111111111111","kind":"query","query":{"v":1,"syntax":"advanced","mode":"lexical","filters":{},"sort":{"field":"name","direction":"asc"},"text":"date_kind:created date:2019-03-05"}}`},
		{"direct date", `{"operation_id":"22222222-2222-4222-8222-222222222222","kind":"query","query":{"v":1,"syntax":"advanced","mode":"lexical","filters":{},"sort":{"field":"name","direction":"asc"},"text":"date_kind:created date:2019-03-04"}}`},
		{"saved date", fmt.Sprintf(`{"operation_id":"33333333-3333-4333-8333-333333333333","kind":"saved_query","saved_query_id":%q,"saved_query_revision":1}`, saved.ID)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, result := rawJSONRequest(t, ts.URL, http.MethodPost, "/api/v1/exports/sources", map[string]string{"X-Api-Key": testAPIKey}, tc.body)
			require.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode, result)
			require.Equal(t, "export_limit", decodeProblem(t, result).Code)
		})
	}
}

func TestTermReportDateZoneAndSafeDisclosure(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	ctx := t.Context()
	hash, size, err := s.Blobs.WriteContext(ctx, strings.NewReader("synthetic letter"))
	require.NoError(t, err)
	node, err := s.CreateFile(ctx, s.RootID(), "letter.txt", hash, size, "text/plain")
	require.NoError(t, err)
	require.NoError(t, s.EnsureDocumentEventRecipe(ctx, store.DocumentEventsDeriverFingerprint))
	targets, err := s.MissingDocumentEventTargetsAfter(ctx, store.DocumentEventsDeriverFingerprint, "", 100)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	target := targets[0]
	evidence, err := s.LoadDocumentEventEvidence(ctx, target)
	require.NoError(t, err)
	digest := strings.Repeat("a", 64)
	event := document.DocumentEventV1{
		Actors:  []document.DocumentEventActorV1{{ActorKey: "email:hidden@example.test", Address: "hidden@example.test", Claim: `{"address":"hidden@example.test"}`, DisplayName: "Hidden", Ordinal: 0, Role: "author", Sensitive: true}},
		AxisKey: "2019-03-04T23:30:00.000000000", UTCKey: "2019-03-04T23:30:00.000000000Z", ClaimBasis: "source_asserted", DateKind: "created", DateValue: "2019-03-04T23:30:00", EvidenceID: "metadata/synthetic", EvidenceKind: "source_metadata", EvidenceLocator: "field:created", EvidenceSHA256: digest, ParseConfidence: "exact", Precision: "second", RawValue: "2019-03-04T23:30:00Z", SourceKey: "metadata/synthetic/created", TimezoneKind: "utc",
	}
	event.EventID = document.DocumentEventID(s.VaultID(), node.CurrentVersionID, event.SourceKey, event.DateKind, event.DateValue, event.Precision, event.TimezoneKind, event.EvidenceSHA256)
	visible := event
	visible.Actors = []document.DocumentEventActorV1{}
	visible.DateKind, visible.DateValue = "modified", "2020-03-04T23:30:00"
	visible.AxisKey, visible.UTCKey = "2020-03-04T23:30:00.000000000", "2020-03-04T23:30:00.000000000Z"
	visible.RawValue, visible.SourceKey = "2020-03-04T23:30:00Z", "metadata/synthetic/modified"
	visible.EventID = document.DocumentEventID(s.VaultID(), node.CurrentVersionID, visible.SourceKey, visible.DateKind, visible.DateValue, visible.Precision, visible.TimezoneKind, visible.EvidenceSHA256)
	safe, ok := document.SelectPrimaryEvent([]document.DocumentEventV1{visible}, "other", "vault", "safe")
	require.True(t, ok)
	primary, ok := document.SelectPrimaryEvent([]document.DocumentEventV1{event, visible}, "other", "vault", "full")
	require.True(t, ok)
	record := document.DocumentEventsV1{VaultUID: s.VaultID(), ContentVersionID: node.CurrentVersionID, ContractVersion: document.DocumentEventsContractV1, DocumentKind: "other", Diagnostics: []document.DocumentEventDiagnosticV1{}, Events: []document.DocumentEventV1{event, visible}, Primaries: []document.DocumentEventPrimaryV1{safe, primary}, Sources: []document.DocumentEventSourceV1{{EvidenceID: event.EvidenceID, EvidenceKind: event.EvidenceKind, EvidenceSHA256: digest}}}
	raw, _, err := document.MarshalDocumentEventsV1(record)
	require.NoError(t, err)
	_, err = s.PublishDocumentEvents(ctx, target, store.DocumentEventsDeriverFingerprint, evidence.InputsSHA256, raw)
	require.NoError(t, err)
	for _, tc := range []struct {
		name, zone, expression string
		want                   int64
	}{
		{"sensitive hidden", "UTC", "date_kind:created date:2019-03-04", 0},
		{"Singapore next day", "Asia/Singapore", "date_kind:modified date:2020-03-05", 1},
		{"UTC same day only", "UTC", "date_kind:modified date:2020-03-05", 0},
		{"plain EST grammar", "EST", "synthetic", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := report.Request{Version: 1, AllDocuments: true, Timezone: tc.zone, CoverageMode: "available_only", Terms: []report.Term{{Number: 1, Expression: tc.expression, Syntax: "advanced", Dates: report.DateRange{Start: "2018-01-01", End: "2100-01-01"}}}}
			body, err := json.Marshal(request)
			require.NoError(t, err)
			resp, result := rawJSONRequest(t, ts.URL, http.MethodPost, "/api/v1/search-exports", map[string]string{"X-Api-Key": testAPIKey}, string(body))
			require.Equal(t, http.StatusOK, resp.StatusCode, result)
			var summary report.Summary
			require.NoError(t, json.Unmarshal([]byte(result), &summary))
			require.Len(t, summary.Counts, 1)
			if tc.name != "plain EST grammar" {
				require.Equal(t, tc.want, summary.Counts[0].Hits)
			}
		})
	}
}

func TestSettingsDateSearchTimezoneAppliesImmediately(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	ctx := t.Context()
	hash, size, err := s.Blobs.WriteContext(ctx, strings.NewReader("synthetic letter"))
	require.NoError(t, err)
	node, err := s.CreateFile(ctx, s.RootID(), "letter.txt", hash, size, "text/plain")
	require.NoError(t, err)
	require.NoError(t, s.EnsureDocumentEventRecipe(ctx, store.DocumentEventsDeriverFingerprint))
	targets, err := s.MissingDocumentEventTargetsAfter(ctx, store.DocumentEventsDeriverFingerprint, "", 100)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	target := targets[0]
	evidence, err := s.LoadDocumentEventEvidence(ctx, target)
	require.NoError(t, err)
	digest := strings.Repeat("a", 64)
	event := document.DocumentEventV1{Actors: []document.DocumentEventActorV1{}, AxisKey: "2020-03-04T23:30:00.000000000", UTCKey: "2020-03-04T23:30:00.000000000Z", ClaimBasis: "source_asserted", DateKind: "modified", DateValue: "2020-03-04T23:30:00", EvidenceID: "metadata/synthetic", EvidenceKind: "source_metadata", EvidenceLocator: "field:modified", EvidenceSHA256: digest, ParseConfidence: "exact", Precision: "second", RawValue: "2020-03-04T23:30:00Z", SourceKey: "metadata/synthetic/modified", TimezoneKind: "utc"}
	event.EventID = document.DocumentEventID(s.VaultID(), node.CurrentVersionID, event.SourceKey, event.DateKind, event.DateValue, event.Precision, event.TimezoneKind, event.EvidenceSHA256)
	safe, ok := document.SelectPrimaryEvent([]document.DocumentEventV1{event}, "other", "vault", "safe")
	require.True(t, ok)
	full, ok := document.SelectPrimaryEvent([]document.DocumentEventV1{event}, "other", "vault", "full")
	require.True(t, ok)
	record := document.DocumentEventsV1{VaultUID: s.VaultID(), ContentVersionID: node.CurrentVersionID, ContractVersion: document.DocumentEventsContractV1, DocumentKind: "other", Diagnostics: []document.DocumentEventDiagnosticV1{}, Events: []document.DocumentEventV1{event}, Primaries: []document.DocumentEventPrimaryV1{safe, full}, Sources: []document.DocumentEventSourceV1{{EvidenceID: event.EvidenceID, EvidenceKind: event.EvidenceKind, EvidenceSHA256: digest}}}
	raw, _, err := document.MarshalDocumentEventsV1(record)
	require.NoError(t, err)
	_, err = s.PublishDocumentEvents(ctx, target, store.DocumentEventsDeriverFingerprint, evidence.InputsSHA256, raw)
	require.NoError(t, err)
	headers := map[string]string{"X-Api-Key": "", api.WebSessionHeader: issueWebSession(t, ts)}
	search := func() int64 {
		t.Helper()
		resp, body := do(t, ts, http.MethodPost, "/api/v1/workspace/queries", headers, map[string]any{"query": map[string]any{"syntax": "advanced", "text": "date_kind:modified date:2020-03-05"}})
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		var result api.WorkspaceQueryResponse
		require.NoError(t, json.Unmarshal([]byte(body), &result))
		return result.Total
	}
	require.Zero(t, search())
	resp, body := do(t, ts, http.MethodPut, "/api/v1/settings", headers, map[string]any{"date_search_timezone": "Asia/Singapore"})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	require.EqualValues(t, 1, search())
}
