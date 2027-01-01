package api_test

import (
	"database/sql"
	"encoding/json/v2"
	"net/http"

	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/photostore"
)

func TestPhotoFaceRoutes(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	ctx := t.Context()
	node := createStoredFile(t, s, s.RootID(), "portrait.jpg", "synthetic jpeg", "image/jpeg")
	person, err := s.CreatePerson(ctx, "Ada", "operator")
	require.NoError(t, err)
	box := document.FaceBox{X: 0.1, Y: 0.2, Width: 0.3, Height: 0.4}
	faceID := uuid.NewString()
	path := "/api/v1/photos/versions/" + node.CurrentVersionID + "/faces"
	previewPath := "/api/v1/photos/people/" + person.PersonID + "/face-previews"

	response, body := do(t, ts, http.MethodPost, path, nil, api.CreatePhotoFaceRequest{FaceID: faceID, Box: &box, PersonID: person.PersonID})
	require.Equal(t, http.StatusCreated, response.StatusCode, body)
	require.NotContains(t, body, "receipt_id")
	var created api.PhotoFaceResult
	require.NoError(t, json.Unmarshal([]byte(body), &created))
	require.NotNil(t, created.Face)
	require.NotNil(t, created.Assertion)
	require.Equal(t, faceID, created.Face.FaceID)
	require.Equal(t, person.PersonID, created.Assertion.PersonID)
	response, body = get(t, ts, path, nil)
	listed := decodeReply[api.PhotoFacePage](t, http.StatusOK, response, body)
	require.Len(t, listed.People, 1)
	browserHeaders := map[string]string{"X-Api-Key": "", api.WebSessionHeader: issueWebSession(t, ts)}
	response, body = get(t, ts, previewPath, browserHeaders)
	previews := decodeReply[photostore.PersonFacePreviewPage](t, http.StatusOK, response, body)
	asset, err := s.PhotoAssetForNode(ctx, node.ID)
	require.NoError(t, err)
	require.Len(t, previews.Items, 1)

	conflictBox := box
	conflictBox.X = 0.5
	response, body = do(t, ts, http.MethodPost, path, nil, api.CreatePhotoFaceRequest{FaceID: faceID, Box: &conflictBox, PersonID: person.PersonID})
	require.Equal(t, http.StatusConflict, response.StatusCode, body)
	require.Contains(t, body, "face ID is already in use with different face details")
	for _, invalid := range []any{
		map[string]any{},
		map[string]any{"face_id": uuid.NewString(), "box": map[string]float64{"x": 0.9, "y": 0, "width": 0.2, "height": 0.1}},
		map[string]any{"box": box},
	} {
		response, body = do(t, ts, http.MethodPost, path, nil, invalid)
		require.Equal(t, http.StatusUnprocessableEntity, response.StatusCode, body)
	}

	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	_, err = s.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
	require.NoError(t, err)
	response, body = get(t, ts, path, nil)
	require.Equal(t, http.StatusForbidden, response.StatusCode, body)
	require.NotContains(t, body, faceID)
	require.Equal(t, "no-store", response.Header.Get("Cache-Control"))

	response, body = do(t, ts, http.MethodPost, "/api/v1/photos/hidden/unlock", nil, map[string]string{"passcode": "synthetic-passcode"})
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	cookies := response.Cookies()
	require.Len(t, cookies, 1)
	headers := map[string]string{"Cookie": cookies[0].Name + "=" + cookies[0].Value}
	response, body = get(t, ts, previewPath+"?hidden=true", nil)
	require.Equal(t, http.StatusForbidden, response.StatusCode, body)
	response, body = get(t, ts, path, headers)
	unlocked := decodeReply[api.PhotoFacePage](t, http.StatusOK, response, body)
	require.Equal(t, []api.PhotoFace{*created.Face}, unlocked.Faces)
	require.Equal(t, []api.PhotoPersonAssertion{*created.Assertion}, unlocked.Assertions)
	response, body = get(t, ts, previewPath+"?hidden=true", headers)
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	require.NoError(t, json.Unmarshal([]byte(body), &previews))
	require.Equal(t, []photostore.PersonFacePreview{{AssetID: asset.ID, ContentVersionID: node.CurrentVersionID, Box: &box}}, previews.Items)

	replaced, _, err := s.ReplaceContent(ctx, node.ID, node.Revision, node.BlobHash, node.Size, "image/jpeg")
	require.NoError(t, err)
	response, body = get(t, ts, "/api/v1/photos/versions/"+replaced.CurrentVersionID+"/faces", headers)
	next := decodeReply[api.PhotoFacePage](t, http.StatusOK, response, body)
	require.Equal(t, []api.PhotoFacePerson{{PersonID: person.PersonID, DisplayName: "Ada", State: "curated", CreatedAt: person.CreatedAt}}, next.EarlierPeople)
}

func TestPhotoFaceDecisionRoutes(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	ctx := t.Context()
	node := createStoredFile(t, s, s.RootID(), "portrait.jpg", "synthetic portrait", "image/jpeg")
	p, err := s.CreatePerson(ctx, "Ada", "operator")
	require.NoError(t, err)
	face, _, err := s.CreatePhotoFace(ctx, node.CurrentVersionID, uuid.NewString(), document.FaceBox{Width: .2, Height: .2}, "")
	require.NoError(t, err)
	path := "/api/v1/photos/versions/" + node.CurrentVersionID + "/face-decisions"
	response, body := do(t, ts, http.MethodPost, path, nil, api.PhotoFaceDecisionRequest{FaceID: face.FaceID, PersonID: p.PersonID, Action: "name", Revision: 1})
	receipt := decodeReply[api.PhotoFaceDecisionResult](t, http.StatusOK, response, body)
	require.NotEmpty(t, receipt.ReceiptID)
	response, body = do(t, ts, http.MethodPost, path, nil, api.PhotoFaceDecisionRequest{FaceID: face.FaceID, Action: "dismiss", Revision: 1})
	require.Equal(t, http.StatusPreconditionFailed, response.StatusCode, body)
	require.Contains(t, body, "stale_revision")
	response, body = do(t, ts, http.MethodPost, path, nil, api.PhotoFaceDecisionRequest{AssertionID: uuid.NewString(), Action: "retract", Revision: 1})
	require.Equal(t, http.StatusNotFound, response.StatusCode, body)
	operationID := uuid.NewString()
	response, body = do(t, ts, http.MethodPost, "/api/v1/photos/face-decisions/"+receipt.ReceiptID+"/undo?operation_id="+operationID, nil, nil)
	undone := decodeReply[api.PhotoFaceDecisionResult](t, http.StatusOK, response, body)
	require.Equal(t, operationID, undone.ReceiptID)
}

func TestPersonAssertionSelectorPageRoute(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	ctx := t.Context()
	p, err := s.CreatePerson(ctx, "Ada", "operator")
	require.NoError(t, err)
	n := createStoredFile(t, s, s.RootID(), "letter.txt", "synthetic letter", "text/plain")
	for _, role := range []string{"author", "recipient"} {
		_, err = s.AssertDocumentPerson(ctx, photostore.PersonDocumentAssertion{ContentVersionID: n.CurrentVersionID, PersonID: p.PersonID, Role: role, Action: "assert", Revision: 1})
		require.NoError(t, err)
	}
	path := "/api/v1/people/by-id/" + p.PersonID + "?assertion_limit=1"
	response, body := get(t, ts, path, nil)
	first := decodeReply[api.PersonDetail](t, http.StatusOK, response, body)
	require.Len(t, first.Assertions, 1)
	require.NotEmpty(t, first.AssertionsNextCursor)
	response, body = get(t, ts, path+"&assertion_cursor="+first.AssertionsNextCursor, nil)
	second := decodeReply[api.PersonDetail](t, http.StatusOK, response, body)
	require.Len(t, second.Assertions, 1)
	require.NotEqual(t, first.Assertions[0].AssertionID, second.Assertions[0].AssertionID)
}

func TestPhotoFaceBrowserDecisions(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	ctx := t.Context()
	node := createStoredFile(t, s, s.RootID(), "synthetic-portrait.jpg", "synthetic portrait", "image/jpeg")
	headers := map[string]string{"X-Api-Key": "", api.WebSessionHeader: issueWebSession(t, ts)}
	person, err := s.CreatePerson(ctx, "Ada", "operator")
	require.NoError(t, err)

	faceID := uuid.NewString()
	_, _, err = s.CreatePhotoFace(ctx, node.CurrentVersionID, faceID, document.FaceBox{X: .98, Y: .98, Width: .01, Height: .01}, "")
	require.NoError(t, err)
	decisions := "/api/v1/photos/versions/" + node.CurrentVersionID + "/face-decisions"
	response, body := do(t, ts, http.MethodPost, decisions, headers, api.PhotoFaceDecisionRequest{Action: "name", FaceID: faceID, PersonName: "Grace", Revision: 1, OperationID: uuid.NewString()})
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	response, body = do(t, ts, http.MethodPost, decisions, headers, api.PhotoFaceDecisionRequest{Action: "reject", FaceID: faceID, PersonID: person.PersonID, Revision: 2, OperationID: uuid.NewString()})
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	for _, action := range []string{"key", "withdraw_rejection"} {
		response, body = do(t, ts, http.MethodPost, decisions, headers, api.PhotoFaceDecisionRequest{Action: action, FaceID: faceID, PersonID: person.PersonID, Revision: 3, OperationID: uuid.NewString(), PersonRevision: 1})
		require.Equal(t, http.StatusForbidden, response.StatusCode, body)
	}
	response, body = do(t, ts, http.MethodPost, decisions, headers, api.PhotoFaceDecisionRequest{Action: "retract", FaceID: faceID, Revision: 3})
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	response, body = do(t, ts, http.MethodPost, decisions, headers, api.PhotoFaceDecisionRequest{Action: "dismiss", FaceID: faceID, Revision: 4})
	require.Equal(t, http.StatusOK, response.StatusCode, body)

	marks := "/api/v1/photos/versions/" + node.CurrentVersionID + "/faces"
	response, body = do(t, ts, http.MethodPost, marks, headers, api.CreatePhotoFaceRequest{PersonName: new("Grace"), FaceID: uuid.NewString(), Box: &document.FaceBox{Width: .2, Height: .2}})
	require.Equal(t, http.StatusUnprocessableEntity, response.StatusCode, body)
	require.Contains(t, body, "invalid_photo_face")
	response, body = do(t, ts, http.MethodPost, marks, headers, api.CreatePhotoFaceRequest{PersonID: uuid.NewString(), PersonName: new("Grace")})
	namedMark := decodeReply[api.PhotoFaceResult](t, http.StatusCreated, response, body)
	require.NotNil(t, namedMark.Assertion)
	require.True(t, namedMark.Assertion.PhotoMark)
	response, body = do(t, ts, http.MethodPost, marks, headers, api.CreatePhotoFaceRequest{PersonID: person.PersonID})
	mark := decodeReply[api.PhotoFaceResult](t, http.StatusCreated, response, body)
	require.Nil(t, mark.Face)
	require.NotNil(t, mark.Assertion)
	require.True(t, mark.Assertion.PhotoMark)
	require.Equal(t, person.PersonID, mark.Assertion.PersonID)
	response, body = do(t, ts, http.MethodPost, decisions, headers, api.PhotoFaceDecisionRequest{Action: "retract", AssertionID: mark.Assertion.AssertionID, Revision: mark.Assertion.Revision})
	require.Equal(t, http.StatusOK, response.StatusCode, body)
}

func TestPhotoFaceBrowserPeopleHiddenScope(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	ctx := t.Context()
	node := createStoredFile(t, s, s.RootID(), "hidden.jpg", "synthetic portrait", "image/jpeg")
	hidden, err := s.CreatePerson(ctx, "Hidden Ada", "operator")
	require.NoError(t, err)
	_, err = s.MarkPersonInPhoto(ctx, node.CurrentVersionID, hidden.PersonID, "")
	require.NoError(t, err)
	asset, err := s.PhotoAssetForNode(ctx, node.ID)
	require.NoError(t, err)
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	_, err = s.SetPhotoAssetHidden(ctx, asset.ID, asset.Revision, true)
	require.NoError(t, err)
	headers := map[string]string{"X-Api-Key": "", api.WebSessionHeader: issueWebSession(t, ts)}
	response, body := get(t, ts, "/api/v1/people", headers)
	page := decodeReply[api.PersonPage](t, http.StatusOK, response, body)
	require.Empty(t, page.Items, "browser sessions apply the Hidden scope")
	// Browser writes apply the same scope; API-key writes keep theirs.
	headers["If-Match"] = `"1"`
	response, body = do(t, ts, http.MethodPatch, "/api/v1/people/by-id/"+hidden.PersonID, headers, api.RenamePersonRequest{DisplayName: "Locked rename"})
	require.Equal(t, http.StatusNotFound, response.StatusCode, body)
	delete(headers, "If-Match")
	response, body = do(t, ts, http.MethodPost, "/api/v1/photos/hidden/unlock", headers, map[string]string{"passcode": "synthetic-passcode"})
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	require.Len(t, response.Cookies(), 1)
	headers["Cookie"] = response.Cookies()[0].String()
	response, body = get(t, ts, "/api/v1/people", headers)
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	require.NoError(t, json.Unmarshal([]byte(body), &page))
	require.Len(t, page.Items, 1, "the Hidden cookie reaches the store")
	require.Equal(t, hidden.PersonID, page.Items[0].PersonID)
	headers["If-Match"] = `"1"`
	response, body = do(t, ts, http.MethodPatch, "/api/v1/people/by-id/"+hidden.PersonID, headers, api.RenamePersonRequest{DisplayName: "Unlocked rename"})
	require.Equal(t, http.StatusOK, response.StatusCode, body)
}

func TestPeoplePageProjectionAndCursorBinding(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	ctx := t.Context()
	ada, err := s.CreatePerson(ctx, "Ada", "operator")
	require.NoError(t, err)
	zoe, err := s.CreatePerson(ctx, "Zoe", "operator")
	require.NoError(t, err)
	// Give the visible evidence distinct dates; consecutive writes can share
	// a clock tick on Windows, which would sort the tied names alphabetically.
	for i, person := range []photostore.Person{ada, zoe} {
		node := createStoredFile(t, s, s.RootID(), person.DisplayName+".jpg", "synthetic photo of "+person.DisplayName, "image/jpeg")
		assertion, err := s.MarkPersonInPhoto(ctx, node.CurrentVersionID, person.PersonID, "")
		require.NoError(t, err)
		recorded := []string{"2026-01-01T00:00:00.000000000Z", "2026-01-02T00:00:00.000000000Z"}[i]
		require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE person_document_assertions SET recorded_at=$1 WHERE assertion_id=$2`, recorded, assertion.AssertionID)
			return err
		}))
	}
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	apiPath := "/api/v1/people?limit=1&recent_first=true"
	response, body := get(t, ts, apiPath, nil)
	apiFirst := decodeReply[api.PersonPage](t, http.StatusOK, response, body)
	require.NotEmpty(t, apiFirst.NextCursor)
	headers := map[string]string{"X-Api-Key": "", api.WebSessionHeader: issueWebSession(t, ts)}
	path := "/api/v1/people?limit=1&photo_summary=true&recent_first=true"
	response, body = get(t, ts, path, headers)
	first := decodeReply[api.PersonPage](t, http.StatusOK, response, body)
	require.Len(t, first.Items, 1)
	require.Equal(t, zoe.PersonID, first.Items[0].PersonID)
	require.NotNil(t, first.Items[0].PhotoSummary)
	require.Equal(t, int64(1), first.Items[0].PhotoSummary.LibraryCount)
	require.Nil(t, first.Items[0].PhotoSummary.HiddenCount)
	response, body = get(t, ts, path+"&cursor="+first.NextCursor, headers)
	second := decodeReply[api.PersonPage](t, http.StatusOK, response, body)
	require.Len(t, second.Items, 1)
	require.Equal(t, ada.PersonID, second.Items[0].PersonID)
	require.Equal(t, int64(1), second.Items[0].PhotoSummary.LibraryCount)
	for _, changed := range []struct {
		query  string
		unlock bool
	}{
		{query: "photo_summary=false&recent_first=true"},
		{query: "photo_summary=true&recent_first=false"},
		{query: "photo_summary=true&recent_first=true", unlock: true},
	} {
		if changed.unlock {
			unlocked, body := do(t, ts, http.MethodPost, "/api/v1/photos/hidden/unlock", headers, map[string]string{"passcode": "synthetic-passcode"})
			require.Equal(t, http.StatusOK, unlocked.StatusCode, body)
			require.Len(t, unlocked.Cookies(), 1)
			headers["Cookie"] = unlocked.Cookies()[0].String()
			response, body = get(t, ts, apiPath+"&cursor="+apiFirst.NextCursor, map[string]string{"Cookie": headers["Cookie"]})
			require.Equal(t, http.StatusUnprocessableEntity, response.StatusCode, body)
			require.Equal(t, "cursor_expired", decodeProblem(t, body).Code)
		}
		response, body = get(t, ts, "/api/v1/people?limit=1&"+changed.query+"&cursor="+first.NextCursor, headers)
		require.Equal(t, http.StatusUnprocessableEntity, response.StatusCode, body)
		require.Equal(t, "cursor_expired", decodeProblem(t, body).Code)
	}
	response, body = get(t, ts, "/api/v1/people", headers)
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	require.NotContains(t, body, "photo_summary")
	var plain api.PersonPage
	require.NoError(t, json.Unmarshal([]byte(body), &plain))
	require.NotEmpty(t, plain.Items)
	require.Equal(t, ada.PersonID, plain.Items[0].PersonID)
	response, body = get(t, ts, path, headers)
	unlocked := decodeReply[api.PersonPage](t, http.StatusOK, response, body)
	require.Len(t, unlocked.Items, 1)
	require.NotNil(t, unlocked.Items[0].PhotoSummary.HiddenCount)
	require.Zero(t, *unlocked.Items[0].PhotoSummary.HiddenCount)
	response, body = get(t, ts, path+"&cursor="+unlocked.NextCursor, headers)
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	require.NoError(t, s.LockPhotoHidden(ctx))
	response, body = get(t, ts, path+"&cursor="+unlocked.NextCursor, headers)
	require.Equal(t, http.StatusUnprocessableEntity, response.StatusCode, body)
	require.Equal(t, "cursor_expired", decodeProblem(t, body).Code)
}

// Browser merge conflicts identify the exact face version to review.
func TestBrowserMergeConflictNamesFaceVersion(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	ctx := t.Context()
	node := createStoredFile(t, s, s.RootID(), "merge-portrait.jpg", "synthetic merge portrait", "image/jpeg")
	ada, err := s.CreatePerson(ctx, "Ada", "operator")
	require.NoError(t, err)
	grace, err := s.CreatePerson(ctx, "Grace", "operator")
	require.NoError(t, err)
	face, _, err := s.CreatePhotoFace(ctx, node.CurrentVersionID, uuid.NewString(), document.FaceBox{Width: .2, Height: .2}, ada.PersonID)
	require.NoError(t, err)
	_, err = s.DecidePhotoFace(ctx, node.CurrentVersionID, photostore.PhotoFaceDecisionRequest{Action: "reject", FaceID: face.FaceID, PersonID: grace.PersonID, Revision: face.Revision})
	require.NoError(t, err)
	headers := map[string]string{"X-Api-Key": "", api.WebSessionHeader: issueWebSession(t, ts), "If-Match": `"1"`}
	merge := api.MergePersonRequest{AbsorbedPersonID: grace.PersonID, AbsorbedRevision: 1, OperationID: uuid.NewString()}
	response, body := do(t, ts, http.MethodPost, "/api/v1/people/by-id/"+ada.PersonID+"/merge", headers, merge)
	require.Equal(t, http.StatusConflict, response.StatusCode, body)
	problem := decodeProblem(t, body)
	require.Equal(t, []string{face.FaceID}, problem.FaceIDs)
	require.Equal(t, []string{node.CurrentVersionID}, problem.FaceVersionIDs)
	_, conflict := s.MergePersons(ctx, ada.PersonID, grace.PersonID, merge.OperationID, 1, 1)
	require.Error(t, conflict)
	require.Contains(t, problem.Detail, conflict.Error())
}
