package api_test

import (
	"bytes"
	"encoding/json/v2"
	"image"
	"image/png"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
)

func sendMsgvaultSender(t *testing.T, url string, req api.MsgvaultSenderRequest, headers map[string]string, status int) int64 {
	t.Helper()
	body, err := json.Marshal(req)
	require.NoError(t, err)
	response, payload := rawJSONRequest(t, url, http.MethodPost, "/api/v1/people/msgvault-sender", headers, string(body))
	require.Equal(t, status, response.StatusCode, payload)
	if status != http.StatusOK {
		return -1
	}
	var receipt api.MsgvaultSenderReceipt
	require.NoError(t, json.Unmarshal([]byte(payload), &receipt))
	require.Equal(t, "msgvault-sender/v1", receipt.Protocol)
	require.Equal(t, req.MessageRef, receipt.MessageRef)
	require.Equal(t, req.VersionID, receipt.VersionID)
	require.NotContains(t, payload, req.ArchiveID)
	return receipt.Revision
}

func TestMsgvaultSenderUploadAndSearch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	ts, s := newTestServer(t, nil)
	var photo bytes.Buffer
	require.NoError(t, png.Encode(&photo, image.NewRGBA(image.Rect(0, 0, 4, 4))))
	content := photo.Bytes()
	resp, raw := sendUpload(t, ts.URL, ts.Client(), s.RootID(), uploadRequest{
		name: "photo.png", mimeType: "image/png", content: content, expectedHash: uploadIdentity(content), expectedSize: int64(len(content)),
	})
	require.Equal(t, http.StatusCreated, resp.StatusCode, raw)
	var upload api.UploadReceipt
	require.NoError(t, json.Unmarshal([]byte(raw), &upload))
	version := upload.Node.CurrentVersionID
	_, err := s.PhotoAssetForNode(ctx, upload.Node.ID)
	require.NoError(t, err)
	archive := strings.Repeat("a", 64)
	params := api.MsgvaultSenderRequest{NodeID: upload.Node.ID, VersionID: version,
		ArchiveID: archive, MessageRef: strings.Repeat("b", 64)}
	master := map[string]string{"X-Api-Key": testAPIKey}
	sendMsgvaultSender(t, ts.URL, params, nil, http.StatusUnauthorized)
	sendMsgvaultSender(t, ts.URL, params, map[string]string{api.WebSessionHeader: issueWebSession(t, ts)}, http.StatusForbidden)
	require.Zero(t, sendMsgvaultSender(t, ts.URL, params, master, http.StatusOK))
	require.NoError(t, s.EnsureDocumentEventRecipe(ctx, store.DocumentEventsDeriverFingerprint))
	targets, err := s.MissingDocumentEventTargetsAfter(ctx, store.DocumentEventsDeriverFingerprint, "", 100)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	target := targets[0]
	evidence, err := s.LoadDocumentEventEvidence(ctx, target)
	require.NoError(t, err)
	events, _, err := processing.DeriveDocumentEvents(evidence)
	require.NoError(t, err)
	eventJSON, _, err := document.MarshalDocumentEventsV1(events)
	require.NoError(t, err)
	_, err = s.PublishDocumentEvents(ctx, target, store.DocumentEventsDeriverFingerprint, evidence.InputsSHA256, eventJSON)
	require.NoError(t, err)
	require.NoError(t, processing.RebuildDocumentPeople(ctx, s.Store))
	params.Sender = &api.MsgvaultSender{Kind: "email", Value: `"first last"@example.test`, SentAt: "2026-01-02T03:04:05Z"}
	require.EqualValues(t, 1, sendMsgvaultSender(t, ts.URL, params, master, http.StatusOK))
	require.EqualValues(t, 1, sendMsgvaultSender(t, ts.URL, params, master, http.StatusOK))
	facts := func() api.VersionPeople {
		t.Helper()
		require.NoError(t, processing.RebuildDocumentPeople(ctx, s.Store))
		response, body := get(t, ts, "/api/v1/versions/"+version+"/people", nil)
		require.Equal(t, http.StatusOK, response.StatusCode, body)
		require.NotContains(t, body, "first last@example.test")
		require.NotContains(t, body, "vendor-uid")
		require.NotContains(t, body, archive)
		var people api.VersionPeople
		require.NoError(t, json.Unmarshal([]byte(body), &people))
		require.Equal(t, "published", people.State)
		return people
	}
	people := facts()
	require.Empty(t, people.Edges)
	require.Len(t, people.Unresolved, 1)
	require.Equal(t, "msgvault_sender", people.Unresolved[0].EvidenceKind)
	_, body := get(t, ts, "/api/v1/versions/"+version+"/people?disclosure=full", nil)
	require.Contains(t, body, "first last@example.test")
	p, err := s.CreatePerson(ctx, "Synthetic Vendor", "operator")
	require.NoError(t, err)
	_, err = s.AddPersonIdentity(ctx, p.PersonID, p.Revision, store.PersonIdentity{Kind: "email", ValueDisplay: `"first last"@example.test`, Origin: "operator", EvidenceKind: "operator_assertion", EvidenceID: "synthetic", Confidence: "operator_asserted"})
	require.NoError(t, err)
	people = facts()
	require.Len(t, people.Edges, 1)
	require.Equal(t, p.PersonID, people.Edges[0].PersonID)
	require.Equal(t, "archive_asserted", people.Edges[0].Basis)
	p, _, err = s.PersonByID(ctx, p.PersonID)
	require.NoError(t, err)
	_, err = s.LinkExternalIdentity(ctx, store.PersonExternalIdentity{PersonID: p.PersonID, System: "msgvault", ArchiveID: archive, UID: "vendor-uid", UIDKind: "vcard_uid", UIDState: "current"}, p.Revision)
	require.NoError(t, err)
	// Consume the identity change so only the sender update can schedule this version.
	require.NoError(t, processing.RebuildDocumentPeople(ctx, s.Store))
	old, err := s.PrepareDocumentPeopleInputs(ctx, version)
	require.NoError(t, err)
	params.Sender = &api.MsgvaultSender{Kind: "vcard_uid", Value: "vendor-uid", SentAt: "2026-01-03T03:04:05Z", Revision: 1}
	require.EqualValues(t, 2, sendMsgvaultSender(t, ts.URL, params, master, http.StatusOK))
	require.ErrorIs(t, s.MarkDocumentPeopleFailed(ctx, old, "derivation_failed"), store.ErrPeopleInputsChanged)
	require.Len(t, facts().Edges, 1)
	_, body = get(t, ts, "/api/v1/versions/"+version+"/people?disclosure=full", nil)
	require.Contains(t, body, params.Sender.SentAt)

	params.MessageRef = strings.Repeat("c", 64)
	params.Sender.Revision = 0
	params.Sender.SentAt = "2026-01-04T03:04:05.123Z"
	require.EqualValues(t, 1, sendMsgvaultSender(t, ts.URL, params, master, http.StatusOK))
	people = facts()
	require.Empty(t, people.Unresolved)
	require.Len(t, people.Edges, 1)
	require.Equal(t, 2, people.Edges[0].ClaimCount)
	for _, edge := range people.Edges {
		require.Equal(t, "archive_asserted", edge.Basis)
		require.Equal(t, "sender", edge.Role)
		require.Equal(t, p.PersonID, edge.PersonID)
	}
	_, body = get(t, ts, "/api/v1/versions/"+version+"/people?disclosure=full", nil)
	require.Contains(t, body, "vendor-uid")
	require.Contains(t, body, `"first_sent_at":"2026-01-03T03:04:05Z"`)
	require.Contains(t, body, `"last_sent_at":"2026-01-04T03:04:05.123Z"`)
	search := func(name string) int { return senderSearchCount(t, ts.URL, name) }
	require.Equal(t, 1, search("Synthetic Vendor"))

	// A second message still supports the sender until both are withdrawn.
	withdraw := params
	withdraw.Sender = &api.MsgvaultSender{Kind: "withdrawn", Revision: 1}
	require.EqualValues(t, 2, sendMsgvaultSender(t, ts.URL, withdraw, master, http.StatusOK))
	require.Len(t, facts().Edges, 1)
	require.Equal(t, 1, search("Synthetic Vendor"))
	withdraw.MessageRef = strings.Repeat("b", 64)
	withdraw.Sender.Revision = 2
	require.EqualValues(t, 3, sendMsgvaultSender(t, ts.URL, withdraw, master, http.StatusOK))
	people = facts()
	require.Empty(t, people.Edges)
	require.Empty(t, people.Unresolved)
	require.Zero(t, search("Synthetic Vendor"))

	second, err := s.CreatePerson(ctx, "Synthetic Second", "operator")
	require.NoError(t, err)
	_, err = s.AddPersonIdentity(ctx, second.PersonID, second.Revision, store.PersonIdentity{Kind: "email", ValueDisplay: "second@example.test", Origin: "operator", EvidenceKind: "operator_assertion", EvidenceID: "synthetic-second", Confidence: "operator_asserted"})
	require.NoError(t, err)
	firstOccurrence := params
	firstOccurrence.MessageRef = strings.Repeat("e", 64)
	firstOccurrence.Sender = &api.MsgvaultSender{Kind: "email", Value: `"first last"@example.test`}
	secondOccurrence := params
	secondOccurrence.MessageRef = strings.Repeat("f", 64)
	secondOccurrence.Sender = &api.MsgvaultSender{Kind: "email", Value: "second@example.test"}
	require.EqualValues(t, 1, sendMsgvaultSender(t, ts.URL, firstOccurrence, master, http.StatusOK))
	require.EqualValues(t, 1, sendMsgvaultSender(t, ts.URL, secondOccurrence, master, http.StatusOK))
	photoPeople := facts()
	require.Len(t, photoPeople.Edges, 2)
	require.ElementsMatch(t, []string{p.PersonID, second.PersonID}, []string{photoPeople.Edges[0].PersonID, photoPeople.Edges[1].PersonID})
	require.Equal(t, 1, search("Synthetic Vendor"))
	require.Equal(t, 1, search("Synthetic Second"))
	firstOccurrence.Sender = &api.MsgvaultSender{Kind: "withdrawn", Revision: 1}
	require.EqualValues(t, 2, sendMsgvaultSender(t, ts.URL, firstOccurrence, master, http.StatusOK))
	require.Len(t, facts().Edges, 1)
	require.Zero(t, search("Synthetic Vendor"))
	require.Equal(t, 1, search("Synthetic Second"))

	_, err = s.AssertDocumentPerson(ctx, store.PersonDocumentAssertion{ContentVersionID: version, PersonID: p.PersonID, Role: "sender", Action: "suppress", Revision: 1})
	require.NoError(t, err)
	params.MessageRef = strings.Repeat("d", 64)
	require.EqualValues(t, 1, sendMsgvaultSender(t, ts.URL, params, master, http.StatusOK))
	people = facts()
	require.Len(t, people.Edges, 1)
	require.Len(t, people.Assertions, 1)
	require.Equal(t, "suppress", people.Assertions[0].Action)
	require.Zero(t, search("Synthetic Vendor"))
}

func TestMsgvaultSenderWithdrawBeforeArrival(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	content := []byte("synthetic delayed attachment")
	response, body := sendUpload(t, ts.URL, ts.Client(), s.RootID(), uploadRequest{
		name: "delayed.txt", content: content, expectedHash: uploadIdentity(content), expectedSize: int64(len(content)),
	})
	require.Equal(t, http.StatusCreated, response.StatusCode, body)
	var upload api.UploadReceipt
	require.NoError(t, json.Unmarshal([]byte(body), &upload))
	request := api.MsgvaultSenderRequest{NodeID: upload.Node.ID, VersionID: upload.Node.CurrentVersionID,
		ArchiveID: strings.Repeat("a", 64), MessageRef: strings.Repeat("b", 64)}
	master := map[string]string{"X-Api-Key": testAPIKey}
	request.Sender = &api.MsgvaultSender{Kind: "withdrawn", Revision: 0}
	require.EqualValues(t, 1, sendMsgvaultSender(t, ts.URL, request, master, http.StatusOK))
	require.EqualValues(t, 1, sendMsgvaultSender(t, ts.URL, request, master, http.StatusOK))
	request.Sender = nil
	require.EqualValues(t, 1, sendMsgvaultSender(t, ts.URL, request, master, http.StatusOK))
	request.Sender = &api.MsgvaultSender{Kind: "email", Value: "sender@example.test", Revision: 0}
	sendMsgvaultSender(t, ts.URL, request, master, http.StatusPreconditionFailed)
	request.Sender.Revision = 1
	require.EqualValues(t, 2, sendMsgvaultSender(t, ts.URL, request, master, http.StatusOK))
}

func TestMsgvaultSenderOnSkippedUploadWithoutProvenance(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	content := []byte("synthetic previously created file")
	node, err := s.CreateFile(t.Context(), s.RootID(), "existing.txt", uploadIdentity(content), int64(len(content)), "text/plain")
	require.NoError(t, err)
	response, body := sendUpload(t, ts.URL, ts.Client(), s.RootID(), uploadRequest{
		name: "existing.txt", content: content, expectedHash: uploadIdentity(content), expectedSize: int64(len(content)),
	})
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	var upload api.UploadReceipt
	require.NoError(t, json.Unmarshal([]byte(body), &upload))
	require.Equal(t, "skipped", upload.Status)
	require.Equal(t, node.ID, upload.Node.ID)
	request := api.MsgvaultSenderRequest{NodeID: node.ID, VersionID: node.CurrentVersionID,
		ArchiveID: strings.Repeat("a", 64), MessageRef: strings.Repeat("b", 64), Sender: &api.MsgvaultSender{Kind: "email", Value: "sender@example.test"}}
	require.EqualValues(t, 1, sendMsgvaultSender(t, ts.URL, request, map[string]string{"X-Api-Key": testAPIKey}, http.StatusOK))
}

func senderSearchCount(t *testing.T, url, name string) int {
	t.Helper()
	query, err := json.Marshal(map[string]any{"query": map[string]string{"syntax": "advanced", "text": `from:"` + name + `"`}})
	require.NoError(t, err)
	r, b := rawJSONRequest(t, url, http.MethodPost, "/api/v1/workspace/queries", map[string]string{"X-Api-Key": testAPIKey}, string(query))
	require.Equal(t, http.StatusOK, r.StatusCode, b)
	var page api.WorkspaceQueryResponse
	require.NoError(t, json.Unmarshal([]byte(b), &page))
	return len(page.Rows)
}

func TestMsgvaultSenderResolvesAfterImport(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ kind, raw, normalized string }{
		{"email", "ada@EXAMPLE.TEST", "ada@example.test"},
		{"phone", "+1 (202) 555-0142", "+12025550142"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			ts, s := newTestServer(t, nil)
			file, err := s.CreateFile(ctx, s.RootID(), "mirror.txt", testHash("mirror"), 6, "text/plain")
			require.NoError(t, err)
			req := api.MsgvaultSenderRequest{NodeID: file.ID, VersionID: file.CurrentVersionID, ArchiveID: strings.Repeat("a", 64)}
			req.MessageRef = testHash(tc.kind)
			req.Sender = &api.MsgvaultSender{Kind: tc.kind, Value: tc.raw}
			sendMsgvaultSender(t, ts.URL, req, map[string]string{"X-Api-Key": testAPIKey}, http.StatusOK)
			require.NoError(t, processing.RebuildDocumentEvents(ctx, s.Store))
			people := func() api.VersionPeople {
				t.Helper()
				require.NoError(t, processing.RebuildDocumentPeople(ctx, s.Store))
				resp, body := get(t, ts, "/api/v1/versions/"+file.CurrentVersionID+"/people", nil)
				require.Equal(t, http.StatusOK, resp.StatusCode, body)
				var result api.VersionPeople
				require.NoError(t, json.Unmarshal([]byte(body), &result))
				require.Equal(t, "published", result.State)
				return result
			}
			require.Len(t, people().Unresolved, 1)
			_, err = s.CreateFile(ctx, s.RootID(), "later.txt", testHash("later"), 5, "text/plain")
			require.NoError(t, err)
			targets, err := s.MissingDocumentEventTargetsAfter(ctx, store.DocumentEventsDeriverFingerprint, "", 100)
			require.NoError(t, err)
			require.Len(t, targets, 1)
			evidence, err := s.LoadDocumentEventEvidence(ctx, targets[0])
			require.NoError(t, err)
			events, _, err := processing.DeriveDocumentEvents(evidence)
			require.NoError(t, err)
			events.Events[0].Actors = []document.DocumentEventActorV1{
				{Role: "author", ActorKey: tc.kind + ":" + tc.normalized, DisplayName: "Ada", Address: tc.normalized, Claim: `"Ada"`},
			}
			raw, _, err := document.MarshalDocumentEventsV1(events)
			require.NoError(t, err)
			_, err = s.PublishDocumentEvents(ctx, targets[0], store.DocumentEventsDeriverFingerprint, evidence.InputsSHA256, raw)
			require.NoError(t, err)
			_, err = s.PrepareDocumentPeopleInputs(ctx, targets[0].ContentVersionID)
			require.NoError(t, err)
			resolved := people()
			require.Empty(t, resolved.Unresolved)
			require.Len(t, resolved.Edges, 1)
			require.Equal(t, 1, senderSearchCount(t, ts.URL, "Ada"))
		})
	}
}

func TestMsgvaultSenderRejectionNamesFieldAndFormat(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	file, err := s.CreateFile(t.Context(), s.RootID(), "mirror.txt", testHash("mirror"), 6, "text/plain")
	require.NoError(t, err)
	for _, tc := range []struct {
		sender api.MsgvaultSender
		detail string
	}{
		{api.MsgvaultSender{Kind: "email", Value: "sender@example.test", SentAt: "2026-01-02T03:04:05.000Z"},
			"sender.sent_at must be a UTC RFC3339 time ending in Z, without trailing zeros in the fraction"},
		{api.MsgvaultSender{Kind: "email", Value: "invalid"}, "sender.value must be an email address"},
		{api.MsgvaultSender{Kind: "phone", Value: "none"}, "sender.value must be a phone number"},
		{api.MsgvaultSender{Kind: "handle", Value: "alice"}, "sender.value must be service/handle"},
		{api.MsgvaultSender{Kind: "vcard_uid", Value: " uid"}, "sender.value must be a contact UID"},
		{api.MsgvaultSender{Kind: "withdrawn", Value: "sender@example.test"}, "sender.value must be empty"},
	} {
		body, err := json.Marshal(api.MsgvaultSenderRequest{NodeID: file.ID, VersionID: file.CurrentVersionID,
			ArchiveID: strings.Repeat("a", 64), MessageRef: strings.Repeat("b", 64), Sender: &tc.sender})
		require.NoError(t, err)
		response, payload := rawJSONRequest(t, ts.URL, http.MethodPost, "/api/v1/people/msgvault-sender",
			map[string]string{"X-Api-Key": testAPIKey}, string(body))
		require.Equal(t, http.StatusUnprocessableEntity, response.StatusCode, payload)
		var problem api.Error
		require.NoError(t, json.Unmarshal([]byte(payload), &problem))
		require.Equal(t, "invalid_person", problem.Code)
		require.Contains(t, problem.Detail, tc.detail)
	}
}
