package api_test

import (
	"context"
	"encoding/json/v2"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/plaintext"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestTrashEmptyReportsEmailRetentionWithoutBlockingOtherRoots(t *testing.T) {
	t.Parallel()
	ts, s := newTestServer(t, nil)
	version := createEmailVersion(t, s, "synthetic-retained.eml", "Subject: Synthetic\r\n\r\nRetained body")
	response, body := do(t, ts, http.MethodPost, "/api/v1/versions/"+version.ID+"/email", nil, struct{}{})
	require.Equal(t, http.StatusOK, response.StatusCode, body)
	view, err := s.EmailMetadata(t.Context(), version.ID)
	require.NoError(t, err)
	root, err := s.NodeByID(t.Context(), s.RootID())
	require.NoError(t, err)
	_, err = s.PublishEmailDocuments(t.Context(), document.EmailDocumentPublicationRequest{
		OperationID: "synthetic-retention", Parent: document.EmailDocumentIdentity{NodeID: version.NodeID, VersionID: version.ID, SHA256: version.BlobHash, Size: version.Size},
		GenerationID: view.Generation.ID, AttachmentID: view.Attachment.ID, DestinationID: root.ID, DestinationRevision: root.Revision,
	})
	require.NoError(t, err)
	discard := createFileWithContent(t, ts, s, "/synthetic-discard.txt", "Discard")
	for _, id := range []int64{version.NodeID, discard.ID} {
		_, _, err = s.Trash(t.Context(), id, corestore.UnconditionalRev)
		require.NoError(t, err)
	}
	response, body = do(t, ts, http.MethodPost, "/api/v1/trash/empty", nil, map[string]bool{"run": true})
	report := decodeReply[api.TrashEmptyReport](t, http.StatusOK, response, body)
	require.EqualValues(t, 1, report.CandidateRoots)
	require.EqualValues(t, 1, report.Deleted)
	require.EqualValues(t, 1, report.RetainedRoots)
	_, err = s.NodeByID(t.Context(), version.NodeID)
	require.NoError(t, err)
	_, err = s.NodeByID(t.Context(), discard.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestEmailDocumentsAndConsentRequireMasterAPIKey(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, nil)
	response, body := do(t, ts, http.MethodPost, "/api/daemon/web-session", nil, nil)
	require.Equal(t, http.StatusCreated, response.StatusCode, body)
	var issued struct {
		Token string `json:"token"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &issued))
	for _, path := range []string{"/api/v1/email-document-publications", "/api/v1/email-document-processing", "/api/v1/processing/consents", "/api/v1/processing/consents/revoke"} {
		response, body = do(t, ts, http.MethodPost, path, map[string]string{"X-Api-Key": "", api.WebSessionHeader: issued.Token}, struct{}{})
		require.Equal(t, http.StatusForbidden, response.StatusCode, path+": "+body)
		response, body = do(t, ts, http.MethodPost, path, map[string]string{"X-Api-Key": ""}, struct{}{})
		require.Equal(t, http.StatusUnauthorized, response.StatusCode, path+": "+body)
	}
}

func TestEmailDocumentRequestBoundaries(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, nil)
	for _, path := range []string{"/api/v1/processing/consents", "/api/v1/processing/consents/revoke"} {
		response, body := do(t, ts, http.MethodPost, path, nil, struct{}{})
		require.Equal(t, http.StatusUnprocessableEntity, response.StatusCode, body)
	}
	postRaw := func(body string) (*http.Response, string) {
		r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/api/v1/email-document-publications", strings.NewReader(body))
		require.NoError(t, err)
		r.Header.Set("Content-Type", "application/json")
		resp, err := ts.Client().Do(r)
		require.NoError(t, err)
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		return resp, string(data)
	}
	for _, body := range []string{`{"unknown":1}`, `null`, `{"operation_id":"a","operation_id":"b"}`, `{"parent":{"node_id":9007199254740992}}`, `{"reuse":[{}]}`} {
		response, text := postRaw(body)
		require.Equal(t, http.StatusUnprocessableEntity, response.StatusCode, text)
	}
	for _, query := range []string{"limit=251", "child_version_id=nope", "unknown=1", "limit=1&limit=2", "limit=999999999999999999999999"} {
		response, body := get(t, ts, "/api/v1/email-document-relations?"+query, nil)
		require.Equal(t, 422, response.StatusCode, body)
	}
	response, body := postRaw(strings.Repeat(" ", 2<<20) + `{}`)
	require.Equal(t, 413, response.StatusCode, body)
}

func TestEmailDocumentConsentErrorStatuses(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		code   string
		cause  error
		status int
	}{
		{"processing_consent_required", processingstore.ErrProcessingConsentRequired, http.StatusPreconditionRequired},
		{"processing_consent_expired", processingstore.ErrProcessingConsentExpired, http.StatusPreconditionFailed},
		{"processing_consent_revoked", processingstore.ErrProcessingConsentRevoked, http.StatusPreconditionFailed},
	} {
		t.Run(test.code, func(t *testing.T) {
			ts, _ := newTestServer(t, func(d *api.Deps) {
				d.PublishEmailDocuments = func(context.Context, *store.Store, *blob.Store, document.EmailDocumentPublicationRequest) (document.EmailDocumentPublicationReceipt, error) {
					return document.EmailDocumentPublicationReceipt{}, test.cause
				}
			})
			problem := doJSON[api.Error](t, ts, http.MethodPost, "/api/v1/email-document-publications", nil, struct{}{}, test.status)
			require.Equal(t, test.code, problem.Code)
		})
	}
}

func TestEmailDocumentProcessingRejectsInvalidJob(t *testing.T) {
	t.Parallel()
	provider, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: 1 << 20})
	require.NoError(t, err)
	ts, s := newTestServer(t, configureProcessingTestServiceWithProvider(t, provider))
	c := daemonconn.New(ts.URL, testAPIKey)
	raw := "Content-Type: multipart/mixed; boundary=m\r\n\r\n--m\r\nContent-Type: text/plain\r\n\r\nbody\r\n--m\r\nContent-Type: text/csv\r\nContent-Disposition: attachment; filename=table.csv\r\n\r\nitem,count\nsynthetic,1\r\n--m--\r\n"
	uploaded, err := c.Upload(t.Context(), s.RootID(), "processing.eml", "message/rfc822", testHash(raw), int64(len(raw)), strings.NewReader(raw))
	require.NoError(t, err)
	view, err := c.EnsureEmailMetadata(t.Context(), uploaded.Node.CurrentVersionID)
	require.NoError(t, err)
	dir, err := s.NodeByID(t.Context(), s.RootID())
	require.NoError(t, err)
	receipt, err := c.PublishEmailDocuments(t.Context(), document.EmailDocumentPublicationRequest{
		OperationID: "invalid-processing-job", Parent: document.EmailDocumentIdentity{NodeID: view.Version.NodeID, VersionID: view.Version.ID, SHA256: view.Version.BlobHash, Size: view.Version.Size},
		GenerationID: view.GenerationID, AttachmentID: view.AttachmentID, DestinationID: dir.ID, DestinationRevision: dir.Revision,
	})
	require.NoError(t, err)
	request := document.EmailDocumentProcessingRequest{
		OperationID: receipt.OperationID, RequestDigest: receipt.RequestDigest, Order: 1,
		Profile: processingTestProfile(provider.Descriptor()),
	}
	request.ExecutionIdentity.Upload.SHA256 = receipt.Relations[0].Child.SHA256
	request.ExecutionIdentity.Upload.ByteLength = receipt.Relations[0].Child.Size
	response, body := do(t, ts, http.MethodPost, "/api/v1/email-document-processing", nil, request)
	problem := decodeReply[api.Error](t, http.StatusUnprocessableEntity, response, body)
	require.Equal(t, "validation", problem.Code)

	request.Profile.Rendition.MaxUnits++
	response, body = do(t, ts, http.MethodPost, "/api/v1/email-document-processing", nil, request)
	require.Equal(t, http.StatusUnprocessableEntity, response.StatusCode, body)
	require.NoError(t, json.Unmarshal([]byte(body), &problem))
	require.Equal(t, "processing_profile_unavailable", problem.Code)

	request.Profile = processingTestProfile(provider.Descriptor())
	_, _, err = s.ReplaceContent(t.Context(), receipt.Relations[0].Child.NodeID,
		corestore.UnconditionalRev, testHash("changed child"), int64(len("changed child")), "text/plain")
	require.NoError(t, err)
	response, body = do(t, ts, http.MethodPost, "/api/v1/email-document-processing", nil, request)
	require.Equal(t, http.StatusConflict, response.StatusCode, body)
	require.NoError(t, json.Unmarshal([]byte(body), &problem))
	require.Equal(t, "email_document_conflict", problem.Code)
	require.Contains(t, problem.Detail, receipt.OperationID)
}

func TestEmailDocumentProcessingRequiresConfiguredService(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, nil)
	problem := doJSON[api.Error](t, ts, http.MethodPost, "/api/v1/email-document-processing", nil, struct{}{}, http.StatusServiceUnavailable)
	require.Equal(t, "processing_unavailable", problem.Code)
}

// identityRecorder keeps the execution identity a provider was given.
type identityRecorder struct {
	document.RenditionProvider

	upload        document.AuthorizedUploadMetadata
	authorization document.RenditionAuthorization
}

func (r *identityRecorder) Render(ctx context.Context, upload document.AuthorizedUpload,
	authorization document.RenditionAuthorization,
) (document.RenditionResult, error) {
	r.upload, r.authorization = upload.Metadata(), authorization
	return r.RenditionProvider.Render(ctx, upload, authorization)
}

// An attachment the provider is still converting under an earlier local file
// check must be reported as retryable.
func TestEmailDocumentProcessingReportsUnfinishedConversionAsRetryable(t *testing.T) {
	t.Parallel()
	inner, err := plaintext.New(plaintext.Profile{MaxDocumentBytes: 1 << 20})
	require.NoError(t, err)
	provider := &identityRecorder{RenditionProvider: inner}
	profile := processingTestProfile(provider.Descriptor())
	attachment := "item,count\nsynthetic,1"

	// Processing a copy of the published attachment, under its name, in another
	// vault yields its execution identity and leaves no job in this one.
	other, otherStore := newTestServer(t, configureProcessingTestServiceWithProvider(t, provider))
	otherClient := daemonconn.New(other.URL, testAPIKey)
	file, err := otherClient.Upload(t.Context(), otherStore.RootID(), "table--held-processing-job-0001.csv", "text/csv",
		testHash(attachment), int64(len(attachment)), strings.NewReader(attachment))
	require.NoError(t, err)
	selector := api.ProcessingSelector{NodeID: file.Node.ID, ContentVersionID: file.Node.CurrentVersionID, Profile: "private"}
	plan, err := otherClient.API().PlanDocumentProcessing(t.Context(), &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: selector}})
	require.NoError(t, err)
	_, err = otherClient.StartProcessing(t.Context(), api.StartProcessingRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true}, plan.ProfileFingerprint)
	require.NoError(t, err)
	evidence, rendition, err := document.RenditionExecutionPoliciesForProfileV1(profile)
	require.NoError(t, err)
	identity, err := document.NewRenditionExecutionIdentityV1(provider.upload, provider.authorization, evidence, rendition)
	require.NoError(t, err)

	ts, s := newTestServer(t, configureProcessingTestServiceWithProvider(t, provider))
	c := daemonconn.New(ts.URL, testAPIKey)
	raw := "Content-Type: multipart/mixed; boundary=m\r\n\r\n--m\r\nContent-Type: text/plain\r\n\r\nbody\r\n--m\r\nContent-Type: text/csv\r\nContent-Disposition: attachment; filename=table.csv\r\n\r\n" + attachment + "\r\n--m--\r\n"
	uploaded, err := c.Upload(t.Context(), s.RootID(), "held.eml", "message/rfc822", testHash(raw), int64(len(raw)), strings.NewReader(raw))
	require.NoError(t, err)
	view, err := c.EnsureEmailMetadata(t.Context(), uploaded.Node.CurrentVersionID)
	require.NoError(t, err)
	dir, err := s.NodeByID(t.Context(), s.RootID())
	require.NoError(t, err)
	receipt, err := c.PublishEmailDocuments(t.Context(), document.EmailDocumentPublicationRequest{
		OperationID: "held-processing-job", Parent: document.EmailDocumentIdentity{NodeID: view.Version.NodeID, VersionID: view.Version.ID, SHA256: view.Version.BlobHash, Size: view.Version.Size},
		GenerationID: view.GenerationID, AttachmentID: view.AttachmentID, DestinationID: dir.ID, DestinationRevision: dir.Revision,
	})
	require.NoError(t, err)
	request := document.EmailDocumentProcessingRequest{
		OperationID: receipt.OperationID, RequestDigest: receipt.RequestDigest, Order: 1,
		Profile: profile, ExecutionIdentity: identity,
		CapturedArtifactPolicy: []byte(`{"roles":[{"max_count":1,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"}],"version":1}`),
		Principal:              "operator:synthetic", Scope: "document-processing",
		InputClasses: []string{"original_file"}, RetainedArtifactClasses: []string{"normalized_evidence", "sanitized_markdown"},
	}
	_, fingerprint, err := document.CanonicalProfile(profile)
	require.NoError(t, err)
	_, err = s.GrantProcessingConsent(t.Context(), document.ProcessingConsentRequest{
		Principal: request.Principal, Scope: request.Scope, ProfileFingerprint: fingerprint.Profile,
		DisclosureFingerprint: profile.Rendition.DisclosureFingerprint,
		InputClasses:          request.InputClasses, RetainedArtifactClasses: request.RetainedArtifactClasses,
	})
	require.NoError(t, err)

	// A job under an earlier file check reaches the provider and stays unfinished.
	earlier := request
	earlier.ExecutionIdentity.Upload.CapabilityRecordChecksum = testHash("earlier file check")
	earlier.ExecutionIdentity.Authorization.CapabilityRecordChecksum = testHash("earlier file check")
	held, err := s.RequestEmailDocumentProcessing(t.Context(), earlier)
	require.NoError(t, err)
	now := time.Now().UTC().Add(time.Second)
	claim, err := s.ClaimRenditionJob(t.Context(), held.JobID, "worker:earlier", now, time.Minute, nil)
	require.NoError(t, err)
	authorization := provider.authorization
	authorization.CapabilityRecordChecksum = testHash("earlier file check")
	snapshot, err := document.NewRenditionExecutionSnapshotV1(earlier.ExecutionIdentity, authorization)
	require.NoError(t, err)
	_, err = s.BeginRenditionProvider(t.Context(), claim, held.WaiterID, now, snapshot)
	require.NoError(t, err)
	require.NoError(t, s.CheckpointRenditionProvider(t.Context(), claim, "provider-issued-handle", now))

	response, body := do(t, ts, http.MethodPost, "/api/v1/email-document-processing", nil, request)
	problem := decodeReply[api.Error](t, http.StatusServiceUnavailable, response, body)
	require.Equal(t, "rendition_runtime_unavailable", problem.Code)
}
