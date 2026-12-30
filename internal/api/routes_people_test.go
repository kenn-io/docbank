package api_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
)

func TestPeopleBrowserMergeReceiptOmitsMovedEvidence(t *testing.T) {
	t.Parallel()
	for _, firstClient := range []string{"browser", "api key"} {
		t.Run(firstClient, func(t *testing.T) {
			t.Parallel()
			ts, s := newTestServer(t, nil)
			ctx := t.Context()
			survivor, err := s.CreatePerson(ctx, "Visible Survivor", "operator")
			require.NoError(t, err)
			absorbed, err := s.CreatePerson(ctx, "Hidden Absorbed", "operator")
			require.NoError(t, err)
			for _, person := range []photostore.Person{survivor, absorbed} {
				photo := createStoredFile(t, s, s.RootID(), person.DisplayName+".jpg", person.DisplayName, "image/jpeg")
				_, err = s.MarkPersonInPhoto(ctx, photo.CurrentVersionID, person.PersonID, "")
				require.NoError(t, err)
				if person.PersonID == absorbed.PersonID {
					asset, err := s.PhotoAssetForNode(ctx, photo.ID)
					require.NoError(t, err)
					require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
					_, err = s.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
					require.NoError(t, err)
				} else {
					// Both people remain visible while Hidden is locked.
					_, err = s.MarkPersonInPhoto(ctx, photo.CurrentVersionID, absorbed.PersonID, "")
					require.NoError(t, err)
				}
			}
			path := "/api/v1/people/by-id/" + survivor.PersonID + "/merge"
			request := map[string]any{"absorbed_person_id": absorbed.PersonID, "absorbed_revision": absorbed.Revision, "operation_id": "00000000-0000-4000-8000-000000000013"}
			browser := map[string]string{"X-Api-Key": "", api.WebSessionHeader: issueWebSession(t, ts)}
			if firstClient == "browser" {
				require.NoError(t, s.LockPhotoHidden(ctx))
				browser["If-Match"] = `"1"`
				response, body := do(t, ts, http.MethodPost, path, browser, request)
				require.Equal(t, http.StatusForbidden, response.StatusCode, body)
				require.Equal(t, "hidden_locked", decodeProblem(t, body).Code)
				delete(browser, "If-Match")
			}
			response, body := do(t, ts, http.MethodPost, "/api/v1/photos/hidden/unlock", browser, map[string]string{"passcode": "synthetic-passcode"})
			require.Equal(t, http.StatusOK, response.StatusCode, body)
			require.Len(t, response.Cookies(), 1)
			browser["Cookie"] = response.Cookies()[0].String()
			browser["If-Match"] = `"1"`
			key := map[string]string{"If-Match": `"1"`}
			firstHeaders := browser
			if firstClient == "api key" {
				firstHeaders = key
			}
			response, body = do(t, ts, http.MethodPost, path, firstHeaders, request)
			first := decodeReply[api.PersonMergeReceipt](t, http.StatusOK, response, body)
			if firstClient == "browser" {
				assert.Empty(t, first.AbsorbedDisplayName, "first browser reply")
				assert.Equal(t, api.PersonMergeMovedCounts{}, first.Moved, "first browser reply")
			} else {
				assert.Equal(t, "Hidden Absorbed", first.AbsorbedDisplayName)
				assert.Equal(t, 2, first.Moved.Assertions)
			}
			require.NoError(t, s.LockPhotoHidden(ctx))
			delete(browser, "Cookie")
			response, body = do(t, ts, http.MethodPost, path, browser, request)
			replay := decodeReply[api.PersonMergeReceipt](t, http.StatusOK, response, body)
			assert.Empty(t, replay.AbsorbedDisplayName, "locked browser replay")
			assert.Equal(t, api.PersonMergeMovedCounts{}, replay.Moved, "locked browser replay")
			assert.Equal(t, first.MergeID, replay.MergeID)
			assert.Equal(t, first.OperationID, replay.OperationID)
			assert.Equal(t, survivor.PersonID, replay.SurvivorPersonID)
			assert.Equal(t, absorbed.PersonID, replay.AbsorbedPersonID)
			assert.Equal(t, `"2"`, response.Header.Get("ETag"))
			response, body = do(t, ts, http.MethodPost, path, key, request)
			full := decodeReply[api.PersonMergeReceipt](t, http.StatusOK, response, body)
			assert.Equal(t, "Hidden Absorbed", full.AbsorbedDisplayName)
			assert.Equal(t, api.PersonMergeMovedCounts{Assertions: 2, DeduplicatedAssertions: 1}, full.Moved)
			assert.Equal(t, first.MergeID, full.MergeID)
		})
	}
}

func TestPeopleBrowserMergeReplayAfterChainedMerge(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	ctx := t.Context()
	ada, err := s.CreatePerson(ctx, "Ada", "operator")
	require.NoError(t, err)
	grace, err := s.CreatePerson(ctx, "Grace", "operator")
	require.NoError(t, err)
	lin, err := s.CreatePerson(ctx, "Lin", "operator")
	require.NoError(t, err)
	headers := map[string]string{"X-Api-Key": "", api.WebSessionHeader: issueWebSession(t, ts), "If-Match": `"1"`}
	path := "/api/v1/people/by-id/" + grace.PersonID + "/merge"
	request := map[string]any{"absorbed_person_id": ada.PersonID, "absorbed_revision": ada.Revision, "operation_id": "00000000-0000-4000-8000-000000000011"}
	response, original := do(t, ts, http.MethodPost, path, headers, request)
	receipt := decodeReply[api.PersonMergeReceipt](t, http.StatusOK, response, original)
	response, body := do(t, ts, http.MethodPost, "/api/v1/people/by-id/"+lin.PersonID+"/merge", headers, map[string]any{
		"absorbed_person_id": grace.PersonID, "absorbed_revision": receipt.SurvivorRevisionAfter, "operation_id": "00000000-0000-4000-8000-000000000012",
	})
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	response, body = do(t, ts, http.MethodPost, path, headers, request)
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	require.Equal(t, strconv.Quote(strconv.FormatInt(receipt.SurvivorRevisionAfter, 10)), response.Header.Get("ETag"))

	// A concealed canonical survivor maps the replay refusal to 404.
	photo := createStoredFile(t, s, s.RootID(), "portrait.jpg", "synthetic portrait", "image/jpeg")
	_, err = s.MarkPersonInPhoto(ctx, photo.CurrentVersionID, lin.PersonID, "")
	require.NoError(t, err)
	asset, err := s.PhotoAssetForNode(ctx, photo.ID)
	require.NoError(t, err)
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	_, err = s.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
	require.NoError(t, err)
	response, body = do(t, ts, http.MethodPost, path, headers, request)
	require.Equal(t, http.StatusNotFound, response.StatusCode, body)
	delete(headers, "If-Match")
	response, body = do(t, ts, http.MethodPost, "/api/v1/photos/hidden/unlock", headers, map[string]string{"passcode": "synthetic-passcode"})
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	require.Len(t, response.Cookies(), 1)
	headers["Cookie"] = response.Cookies()[0].String()
	headers["If-Match"] = `"1"`
	response, body = do(t, ts, http.MethodPost, path, headers, request)
	require.Equal(t, http.StatusOK, response.StatusCode, body)
}

func TestPeopleRoutesWorkflow(t *testing.T) {
	t.Parallel()
	ts, fixture := newTestServer(t, nil)
	coverageResponse, coverageRaw := get(t, ts, "/api/v1/people/coverage", nil)
	beforeCoverage := decodeReply[api.PeopleCoverage](t, http.StatusOK, coverageResponse, coverageRaw)

	createdResponse, createdBody := do(t, ts, http.MethodPost, "/api/v1/people", nil, map[string]string{"display_name": "Synthetic Ada"})
	created := decodeReply[api.Person](t, http.StatusCreated, createdResponse, createdBody)
	require.Equal(t, strconv.Quote("1"), createdResponse.Header.Get("ETag"))

	path := "/api/v1/people/by-id/" + created.PersonID
	missing, missingBody := do(t, ts, http.MethodPatch, path, nil, map[string]string{"display_name": "Renamed Ada"})
	require.Equal(t, http.StatusPreconditionRequired, missing.StatusCode, missingBody)
	require.Equal(t, "precondition_required", decodeProblem(t, missingBody).Code)
	malformed, malformedBody := do(t, ts, http.MethodPatch, path, map[string]string{"If-Match": "not-an-etag"}, map[string]string{"display_name": "Renamed Ada"})
	require.Equal(t, http.StatusBadRequest, malformed.StatusCode, malformedBody)
	require.Equal(t, "validation", decodeProblem(t, malformedBody).Code)
	stale, staleBody := do(t, ts, http.MethodPatch, path, map[string]string{"If-Match": strconv.Quote("99")}, map[string]string{"display_name": "Renamed Ada"})
	require.Equal(t, http.StatusPreconditionFailed, stale.StatusCode, staleBody)
	require.Equal(t, "stale_revision", decodeProblem(t, staleBody).Code)

	renamed := doJSON[api.Person](t, ts, http.MethodPatch, path, map[string]string{"If-Match": strconv.Quote("1")}, map[string]string{"display_name": "Renamed Ada"}, http.StatusOK)
	require.Equal(t, int64(2), renamed.Revision)

	listedResponse, listedBody := get(t, ts, "/api/v1/people?query=Renamed", nil)
	page := decodeReply[api.PersonPage](t, http.StatusOK, listedResponse, listedBody)
	require.Len(t, page.Items, 1)
	require.Equal(t, created.PersonID, page.Items[0].PersonID)
	require.Equal(t, created.CreatedAt, page.Items[0].CreatedAt)
	require.NotEmpty(t, page.Items[0].DisplayNameFolded)
	require.Equal(t, "no-store", listedResponse.Header.Get("Cache-Control"))
	require.Equal(t, "X-Api-Key, Authorization, Cookie, "+api.WebSessionHeader, listedResponse.Header.Get("Vary"))
	identity, err := fixture.AddPersonIdentity(t.Context(), created.PersonID, renamed.Revision, peoplestore.PersonIdentity{
		Kind: "name_alias", ValueDisplay: "Renamed Ada", Origin: "operator",
		EvidenceKind: "operator_assertion", EvidenceID: "synthetic-workflow", Confidence: "operator_asserted",
	})
	require.NoError(t, err)
	node := createFileWithContent(t, ts, fixture, "/people-workflow.txt", "synthetic person record")
	assignment, err := fixture.SetCustodian(t.Context(), peoplestore.CustodianRequest{
		Scope:    peoplestore.CustodianScope{Kind: "document", NodeID: node.ID, ContentVersionID: node.CurrentVersionID},
		PersonID: created.PersonID, RawLabel: "Renamed Ada", Rank: "primary", Basis: "operator_assigned",
		SourceRef: "api-workflow", IfMatchRevision: 1,
	})
	require.NoError(t, err)
	absorbed := doJSON[api.Person](t, ts, http.MethodPost, "/api/v1/people", nil, map[string]string{"display_name": "Synthetic absorbed"}, http.StatusCreated)
	mergeBody := map[string]any{"absorbed_person_id": absorbed.PersonID, "absorbed_revision": absorbed.Revision, "operation_id": "00000000-0000-4000-8000-000000000003"}
	staleAbsorbedBody := map[string]any{"absorbed_person_id": absorbed.PersonID, "absorbed_revision": absorbed.Revision + 1, "operation_id": "00000000-0000-4000-8000-000000000007"}
	staleAbsorbedResponse, staleAbsorbedRaw := do(t, ts, http.MethodPost, path+"/merge", map[string]string{"If-Match": strconv.Quote("3")}, staleAbsorbedBody)
	require.Equal(t, http.StatusPreconditionFailed, staleAbsorbedResponse.StatusCode, staleAbsorbedRaw)
	require.Equal(t, "stale_revision", decodeProblem(t, staleAbsorbedRaw).Code)
	mergeResponse, mergeRaw := do(t, ts, http.MethodPost, path+"/merge", map[string]string{"If-Match": strconv.Quote("3")}, mergeBody)
	merge := decodeReply[api.PersonMergeReceipt](t, http.StatusOK, mergeResponse, mergeRaw)
	require.Equal(t, int64(4), merge.SurvivorRevisionAfter)
	require.Equal(t, strconv.Quote(strconv.FormatInt(merge.SurvivorRevisionAfter, 10)), mergeResponse.Header.Get("ETag"))
	conflictMergeBody := map[string]any{"absorbed_person_id": absorbed.PersonID, "absorbed_revision": absorbed.Revision + 1, "operation_id": "00000000-0000-4000-8000-000000000003"}
	conflictMergeResponse, conflictMergeRaw := do(t, ts, http.MethodPost, path+"/merge", map[string]string{"If-Match": strconv.Quote("3")}, conflictMergeBody)
	require.Equal(t, http.StatusConflict, conflictMergeResponse.StatusCode, conflictMergeRaw)
	require.Equal(t, "person_merge_conflict", decodeProblem(t, conflictMergeRaw).Code)
	replayResponse, replayRaw := do(t, ts, http.MethodPost, path+"/merge", map[string]string{"If-Match": strconv.Quote("3")}, mergeBody)
	require.Equal(t, http.StatusOK, replayResponse.StatusCode, replayRaw)
	require.JSONEq(t, mergeRaw, replayRaw)
	alias := getJSON[api.PersonDetail](t, ts, "/api/v1/people/by-id/"+absorbed.PersonID)
	require.Equal(t, created.PersonID, alias.PersonID)
	require.Equal(t, absorbed.PersonID, alias.ReachedThroughPersonID)
	coverageResponse, coverageRaw = get(t, ts, "/api/v1/people/coverage", nil)
	afterMergeCoverage := decodeReply[api.PeopleCoverage](t, http.StatusOK, coverageResponse, coverageRaw)
	require.Greater(t, afterMergeCoverage.BindingEpoch, beforeCoverage.BindingEpoch)
	emptySplitBody := map[string]any{"operation_id": "00000000-0000-4000-8000-000000000008", "display_name": "Empty split"}
	emptySplitResponse, emptySplitRaw := do(t, ts, http.MethodPost, path+"/split", map[string]string{"If-Match": strconv.Quote("4")}, emptySplitBody)
	require.Equal(t, http.StatusUnprocessableEntity, emptySplitResponse.StatusCode, emptySplitRaw)
	require.Equal(t, "invalid_person", decodeProblem(t, emptySplitRaw).Code)
	splitBody := map[string]any{"operation_id": "00000000-0000-4000-8000-000000000004", "display_name": "Split Ada", "identity_ids": []string{identity.IdentityID}, "assignment_ids": []string{assignment.AssignmentID}}
	splitResponse, splitRaw := do(t, ts, http.MethodPost, path+"/split", map[string]string{"If-Match": strconv.Quote("4")}, splitBody)
	split := decodeReply[api.PersonSplitReceipt](t, http.StatusOK, splitResponse, splitRaw)
	require.Equal(t, created.PersonID, split.SourcePersonID)
	require.Equal(t, int64(5), split.SourceRevisionAfter)
	require.Equal(t, strconv.Quote("5"), splitResponse.Header.Get("ETag"))
	renameAfterSplitResponse, renameAfterSplitRaw := do(t, ts, http.MethodPatch, path, map[string]string{"If-Match": strconv.Quote("5")}, map[string]string{"display_name": "Renamed after split"})
	require.Equal(t, http.StatusOK, renameAfterSplitResponse.StatusCode, renameAfterSplitRaw)
	splitReplayBody := map[string]any{"operation_id": splitBody["operation_id"], "display_name": splitBody["display_name"], "identity_ids": splitBody["identity_ids"], "assignment_ids": splitBody["assignment_ids"], "external_identities": []any{}}
	splitReplayResponse, splitReplayRaw := do(t, ts, http.MethodPost, path+"/split", map[string]string{"If-Match": strconv.Quote("4")}, splitReplayBody)
	require.Equal(t, http.StatusOK, splitReplayResponse.StatusCode, splitReplayRaw)
	require.JSONEq(t, splitRaw, splitReplayRaw)
	require.Equal(t, strconv.Quote("5"), splitReplayResponse.Header.Get("ETag"))
	changedSplitBody := map[string]any{"operation_id": splitBody["operation_id"], "display_name": "Changed split", "identity_ids": splitBody["identity_ids"], "assignment_ids": splitBody["assignment_ids"]}
	changedSplitResponse, changedSplitRaw := do(t, ts, http.MethodPost, path+"/split", map[string]string{"If-Match": strconv.Quote("4")}, changedSplitBody)
	require.Equal(t, http.StatusConflict, changedSplitResponse.StatusCode, changedSplitRaw)
	require.Equal(t, "person_merge_conflict", decodeProblem(t, changedSplitRaw).Code)
	custodians, _, err := fixture.Custodians(t.Context(), peoplestore.CustodianScope{Kind: "document", NodeID: node.ID, ContentVersionID: node.CurrentVersionID}, false, 1, 0)
	require.NoError(t, err)
	require.Len(t, custodians, 1)
	require.Equal(t, assignment.AssignmentID, custodians[0].AssignmentID)
	require.NotNil(t, custodians[0].PersonID)
	require.Equal(t, split.NewPersonID, *custodians[0].PersonID)
	coverageResponse, coverageRaw = get(t, ts, "/api/v1/people/coverage", nil)
	afterSplitCoverage := decodeReply[api.PeopleCoverage](t, http.StatusOK, coverageResponse, coverageRaw)
	require.Greater(t, afterSplitCoverage.BindingEpoch, afterMergeCoverage.BindingEpoch)

	retired := doJSON[api.Person](t, ts, http.MethodPost, path+"/retire", map[string]string{"If-Match": strconv.Quote("6")}, nil, http.StatusOK)
	require.Equal(t, "retired", retired.State)
	retiredGetResponse, retiredGetRaw := get(t, ts, path, nil)
	require.Equal(t, http.StatusNotFound, retiredGetResponse.StatusCode, retiredGetRaw)
	require.Equal(t, "not_found", decodeProblem(t, retiredGetRaw).Code)
	retiredRenameResponse, retiredRenameRaw := do(t, ts, http.MethodPatch, path, map[string]string{"If-Match": strconv.Quote("6")}, map[string]string{"display_name": "Retired rename"})
	require.Equal(t, http.StatusConflict, retiredRenameResponse.StatusCode, retiredRenameRaw)
	require.Equal(t, "person_retired", decodeProblem(t, retiredRenameRaw).Code)

	listedResponse, listedBody = get(t, ts, "/api/v1/people?query=Renamed", nil)
	require.Equal(t, http.StatusOK, listedResponse.StatusCode, listedBody)
	require.NoError(t, json.Unmarshal([]byte(listedBody), &page))
	require.Empty(t, page.Items)
}

func TestPeopleRoutesUseInheritedBodyLimit(t *testing.T) {
	t.Parallel()
	ts, fixture := newTestServer(t, nil)
	person := doJSON[api.Person](t, ts, http.MethodPost, "/api/v1/people", nil, map[string]string{"display_name": "Synthetic body limit"}, http.StatusCreated)
	assignments := make([]string, 100000)
	for index := range assignments {
		assignments[index] = fmt.Sprintf("00000000-0000-4000-8000-%012x", index+1)
	}
	response, body := do(t, ts, http.MethodPost, "/api/v1/people/by-id/"+person.PersonID+"/split", map[string]string{"If-Match": strconv.Quote("1")}, map[string]any{
		"operation_id": "00000000-0000-4000-8000-000000000001", "display_name": "Oversized split", "assignment_ids": assignments,
	})
	require.Equal(t, http.StatusRequestEntityTooLarge, response.StatusCode, body)
	current, _, err := fixture.PersonByID(t.Context(), person.PersonID)
	require.NoError(t, err)
	require.Equal(t, int64(1), current.Revision)
}

func TestPeopleSplitReplayAfterLegacyReceiptRestore(t *testing.T) {
	t.Parallel()
	sourceServer, source := newTestServer(t, nil)
	person := doJSON[api.Person](t, sourceServer, http.MethodPost, "/api/v1/people", nil, map[string]string{"display_name": "Synthetic restore"}, http.StatusCreated)
	identity, err := source.AddPersonIdentity(t.Context(), person.PersonID, person.Revision, peoplestore.PersonIdentity{
		Kind: "email", ValueDisplay: "restore@example.test", Origin: "operator", EvidenceKind: "operator_assertion",
		EvidenceID: "legacy-receipt", Confidence: "operator_asserted",
	})
	require.NoError(t, err)
	storedPerson, _, err := source.PersonByID(t.Context(), person.PersonID)
	require.NoError(t, err)
	splitBody := map[string]any{
		"operation_id": "00000000-0000-4000-8000-000000000201", "display_name": "Restored split",
		"identity_ids": []string{identity.IdentityID},
	}
	sourceResponse, sourceRaw := do(t, sourceServer, http.MethodPost, "/api/v1/people/by-id/"+person.PersonID+"/split",
		map[string]string{"If-Match": strconv.Quote(strconv.FormatInt(storedPerson.Revision, 10))}, splitBody)
	sourceReceipt := decodeReply[api.PersonSplitReceipt](t, http.StatusOK, sourceResponse, sourceRaw)
	sourceETag := sourceResponse.Header.Get("ETag")
	require.Equal(t, strconv.Quote(strconv.FormatInt(sourceReceipt.SourceRevisionAfter, 10)), sourceETag)

	var exported bytes.Buffer
	require.NoError(t, source.ExportMetadata(t.Context(), &exported))
	receiptFields := legacySplitReceiptFields(t, exported.String())
	require.ElementsMatch(t, []string{"CreatedAt", "MovedIdentityIDs", "NewPersonID", "OperationID", "SourcePersonID"}, receiptFields)
	require.NotContains(t, exported.String(), "source_revision_after")

	restoredServer, restored := newTestServer(t, nil)
	require.NoError(t, restored.ImportMetadata(t.Context(), bytes.NewReader(exported.Bytes())))
	var roundTrip bytes.Buffer
	require.NoError(t, restored.ExportMetadata(t.Context(), &roundTrip))
	require.Equal(t, exported.Bytes(), roundTrip.Bytes())
	replayResponse, replayRaw := do(t, restoredServer, http.MethodPost, "/api/v1/people/by-id/"+person.PersonID+"/split",
		map[string]string{"If-Match": strconv.Quote(strconv.FormatInt(storedPerson.Revision, 10))}, splitBody)
	replayReceipt := decodeReply[api.PersonSplitReceipt](t, http.StatusOK, replayResponse, replayRaw)
	require.Equal(t, sourceReceipt, replayReceipt)
	require.Equal(t, sourceETag, replayResponse.Header.Get("ETag"))
}

func legacySplitReceiptFields(t *testing.T, metadata string) []string {
	t.Helper()
	for line := range strings.SplitSeq(strings.TrimSpace(metadata), "\n") {
		var record map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &record))
		if record["type"] != "person_split" {
			continue
		}
		encoded, ok := record["receipt_json"].(string)
		require.True(t, ok)
		receiptJSON, err := base64.StdEncoding.DecodeString(encoded)
		require.NoError(t, err)
		var receipt map[string]any
		require.NoError(t, json.Unmarshal(receiptJSON, &receipt))
		fields := make([]string, 0, len(receipt))
		for field := range receipt {
			fields = append(fields, field)
		}
		return fields
	}
	t.Fatal("person_split metadata record not found")
	return nil
}

func TestPeopleRouteSplitAllowsTwoHundredOneAssignments(t *testing.T) {
	t.Parallel()
	ts, fixture := newTestServer(t, nil)
	person := doJSON[api.Person](t, ts, http.MethodPost, "/api/v1/people", nil, map[string]string{"display_name": "Synthetic many assignments"}, http.StatusCreated)
	run, err := fixture.BeginIngest(t.Context(), "mcp", "synthetic split assignments")
	require.NoError(t, err)
	assignmentIDs := make([]string, 201)
	for index := range assignmentIDs {
		node, ingestErr := fixture.IngestFileExact(t.Context(), run, fixture.RootID(), fmt.Sprintf("split-%03d.txt", index), fmt.Sprintf("%064x", index+1), int64(index+1), "text/plain", fmt.Sprintf("split-%03d.txt", index), "")
		require.NoError(t, ingestErr)
		rank := "additional"
		if index == 0 {
			rank = "primary"
		}
		assignment, setErr := fixture.SetCustodian(t.Context(), peoplestore.CustodianRequest{
			Scope: peoplestore.CustodianScope{Kind: "document", NodeID: node.ID, ContentVersionID: node.CurrentVersionID}, PersonID: person.PersonID,
			RawLabel: fmt.Sprintf("Synthetic assignment %03d", index), Rank: rank, Basis: "operator_assigned",
			SourceRef: fmt.Sprintf("synthetic-assignment-%03d", index), IfMatchRevision: 1,
		})
		require.NoError(t, setErr)
		assignmentIDs[index] = assignment.AssignmentID
	}
	body := map[string]any{
		"operation_id": "00000000-0000-4000-8000-000000000202", "display_name": "Many assignments",
		"assignment_ids": assignmentIDs,
	}
	response, raw := do(t, ts, http.MethodPost, "/api/v1/people/by-id/"+person.PersonID+"/split",
		map[string]string{"If-Match": strconv.Quote("1")}, body)
	receipt := decodeReply[api.PersonSplitReceipt](t, http.StatusOK, response, raw)
	require.Equal(t, int64(2), receipt.SourceRevisionAfter)
	require.NotNil(t, receipt.MovedIdentityIDs)
	require.Empty(t, receipt.MovedIdentityIDs)
	var wire map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &wire))
	require.IsType(t, []any{}, wire["moved_identity_ids"])
	items, total, err := fixture.Custodians(t.Context(), peoplestore.CustodianScope{}, false, 250, 0)
	require.NoError(t, err)
	require.EqualValues(t, 201, total)
	movedIDs := make([]string, 0, len(items))
	for _, item := range items {
		require.NotNil(t, item.PersonID)
		require.Equal(t, receipt.NewPersonID, *item.PersonID)
		movedIDs = append(movedIDs, item.AssignmentID)
	}
	require.ElementsMatch(t, assignmentIDs, movedIDs)
}

func TestPeopleRouteSplitExternalOnlyReturnsEmptyIdentityArray(t *testing.T) {
	t.Parallel()
	ts, fixture := newTestServer(t, nil)
	person := doJSON[api.Person](t, ts, http.MethodPost, "/api/v1/people", nil, map[string]string{"display_name": "Synthetic external source"}, http.StatusCreated)
	_, err := fixture.LinkExternalIdentity(t.Context(), peoplestore.PersonExternalIdentity{
		PersonID: person.PersonID, System: "msgvault", ArchiveID: "synthetic", UID: "uid-1", UIDKind: "vcard_uid", UIDState: "current",
	}, person.Revision)
	require.NoError(t, err)
	response, raw := do(t, ts, http.MethodPost, "/api/v1/people/by-id/"+person.PersonID+"/split",
		map[string]string{"If-Match": strconv.Quote("2")}, map[string]any{
			"operation_id": "00000000-0000-4000-8000-000000000203", "display_name": "Synthetic external result",
			"external_identities": []map[string]string{{"system": "msgvault", "archive_id": "synthetic", "uid": "uid-1"}},
		})
	receipt := decodeReply[api.PersonSplitReceipt](t, http.StatusOK, response, raw)
	require.Equal(t, int64(3), receipt.SourceRevisionAfter)
	require.NotNil(t, receipt.MovedIdentityIDs)
	require.Empty(t, receipt.MovedIdentityIDs)
	var wire map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &wire))
	require.IsType(t, []any{}, wire["moved_identity_ids"])
}

func TestPeopleRoutesEnforceIfMatch(t *testing.T) {
	t.Parallel()
	ts, fixture := newTestServer(t, nil)
	survivor := doJSON[api.Person](t, ts, http.MethodPost, "/api/v1/people", nil, map[string]string{"display_name": "Synthetic survivor"}, http.StatusCreated)
	identity, err := fixture.AddPersonIdentity(t.Context(), survivor.PersonID, survivor.Revision, peoplestore.PersonIdentity{
		Kind: "name_alias", ValueDisplay: "Synthetic survivor", Origin: "operator",
		EvidenceKind: "operator_assertion", EvidenceID: "synthetic-evidence", Confidence: "operator_asserted",
	})
	require.NoError(t, err)
	absorbed := doJSON[api.Person](t, ts, http.MethodPost, "/api/v1/people", nil, map[string]string{"display_name": "Synthetic absorbed"}, http.StatusCreated)
	base := "/api/v1/people/by-id/" + survivor.PersonID
	operationID := "00000000-0000-4000-8000-000000000003"
	tests := []struct {
		name, method, path string
		body               any
	}{
		{"rename", http.MethodPatch, base, map[string]string{"display_name": "Renamed"}},
		{"retire", http.MethodPost, base + "/retire", nil},
		{"merge", http.MethodPost, base + "/merge", map[string]any{"absorbed_person_id": absorbed.PersonID, "absorbed_revision": absorbed.Revision, "operation_id": operationID}},
		{"split", http.MethodPost, base + "/split", map[string]any{"operation_id": operationID, "display_name": "Split", "identity_ids": []string{identity.IdentityID}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			missing, missingBody := do(t, ts, test.method, test.path, nil, test.body)
			require.Equal(t, http.StatusPreconditionRequired, missing.StatusCode, missingBody)
			require.Equal(t, "precondition_required", decodeProblem(t, missingBody).Code)
			malformed, malformedBody := do(t, ts, test.method, test.path, map[string]string{"If-Match": "bad"}, test.body)
			require.Equal(t, http.StatusBadRequest, malformed.StatusCode, malformedBody)
			stale, staleBody := do(t, ts, test.method, test.path, map[string]string{"If-Match": strconv.Quote("99")}, test.body)
			require.Equal(t, http.StatusPreconditionFailed, stale.StatusCode, staleBody)
			require.Equal(t, "stale_revision", decodeProblem(t, staleBody).Code)
		})
	}
}

func TestPeopleRoutesRefuseAuditedVaultAndKeepReads(t *testing.T) {
	t.Parallel()
	ts, fixture := newTestServer(t, nil)
	person := doJSON[api.Person](t, ts, http.MethodPost, "/api/v1/people", nil, map[string]string{"display_name": "Synthetic audited"}, http.StatusCreated)
	identity, err := fixture.AddPersonIdentity(t.Context(), person.PersonID, person.Revision, peoplestore.PersonIdentity{
		Kind: "name_alias", ValueDisplay: "Synthetic audited", Origin: "operator",
		EvidenceKind: "operator_assertion", EvidenceID: "synthetic-audit", Confidence: "operator_asserted",
	})
	require.NoError(t, err)
	person.Revision++
	absorbed := doJSON[api.Person](t, ts, http.MethodPost, "/api/v1/people", nil, map[string]string{"display_name": "Synthetic absorbed"}, http.StatusCreated)
	c := daemonconn.New(ts.URL, testAPIKey)
	preview, err := c.PreviewAudit(t.Context(), daemonconn.AuditPreviewOptions{NodeID: fixture.RootID()})
	require.NoError(t, err)
	_, err = c.EnableAudit(t.Context(), preview.PreviewToken, true)
	require.NoError(t, err)

	base := "/api/v1/people/by-id/" + person.PersonID
	mutationTests := []struct {
		name, method, path string
		body               any
		headers            map[string]string
	}{
		{"create", http.MethodPost, "/api/v1/people", map[string]string{"display_name": "After audit"}, nil},
		{"rename", http.MethodPatch, base, map[string]string{"display_name": "After audit rename"}, map[string]string{"If-Match": strconv.Quote(strconv.FormatInt(person.Revision, 10))}},
		{"retire", http.MethodPost, base + "/retire", nil, map[string]string{"If-Match": strconv.Quote(strconv.FormatInt(person.Revision, 10))}},
		{"merge", http.MethodPost, base + "/merge", map[string]any{"absorbed_person_id": absorbed.PersonID, "absorbed_revision": absorbed.Revision, "operation_id": "00000000-0000-4000-8000-000000000004"}, map[string]string{"If-Match": strconv.Quote(strconv.FormatInt(person.Revision, 10))}},
		{"split", http.MethodPost, base + "/split", map[string]any{"operation_id": "00000000-0000-4000-8000-000000000005", "display_name": "Split", "identity_ids": []string{identity.IdentityID}}, map[string]string{"If-Match": strconv.Quote(strconv.FormatInt(person.Revision, 10))}},
	}
	for _, test := range mutationTests {
		t.Run(test.name, func(t *testing.T) {
			resp, body := do(t, ts, test.method, test.path, test.headers, test.body)
			require.Equal(t, http.StatusConflict, resp.StatusCode, body)
			require.Equal(t, "audit_mutation_unsupported", decodeProblem(t, body).Code)
		})
	}
	read, body := get(t, ts, base, nil)
	unchanged := decodeReply[api.PersonDetail](t, http.StatusOK, read, body)
	require.Equal(t, person.PersonID, unchanged.PersonID)
	require.Equal(t, person.Revision, unchanged.Revision)
	list, body := get(t, ts, "/api/v1/people", nil)
	require.Equal(t, http.StatusOK, list.StatusCode, body)
}

func TestPeopleListExcludesRetiredAfterRouteRetire(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, nil)
	person := doJSON[api.Person](t, ts, http.MethodPost, "/api/v1/people", nil, map[string]string{"display_name": "Synthetic list person"}, http.StatusCreated)
	retiredResponse, retiredBody := do(t, ts, http.MethodPost, "/api/v1/people/by-id/"+person.PersonID+"/retire", map[string]string{"If-Match": strconv.Quote(strconv.FormatInt(person.Revision, 10))}, nil)
	require.Equal(t, http.StatusOK, retiredResponse.StatusCode, retiredBody)
	page := getJSON[api.PersonPage](t, ts, "/api/v1/people?query=Synthetic+list")
	require.Empty(t, page.Items)
}

func TestPeoplePageContinuesFoldedName(t *testing.T) {
	t.Parallel()
	srv, catalog := newPackageTestServer(t)
	for _, name := range []string{"Alex", "ALEX", "Alice"} {
		_, err := catalog.CreatePerson(t.Context(), name, "operator")
		require.NoError(t, err)
	}
	for _, limit := range []string{"1", "2"} {
		response := srv.get(t, "/api/v1/people?query=Al&limit="+limit)
		page := decodeRecorded[api.PersonPage](t, http.StatusOK, response)
		require.NotEmpty(t, page.NextCursor)
		require.Equal(t, limit == "1", page.SameNameContinues)
	}
}
