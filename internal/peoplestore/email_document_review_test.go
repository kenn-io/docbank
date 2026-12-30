package peoplestore_test

import (
	"database/sql"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkEmailDocumentsBulkPurgeSkipsRetainedInventory(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	retained := storetest.NewEmailFixture(t, s, "retained.eml")
	view, err := s.PublishEmailGeneration(t.Context(), retained.Publication)
	require.NoError(t, err)
	receipt, err := s.PublishEmailDocuments(t.Context(), storetest.AttachmentRequest(t, s, view, "retain-inventory"))
	require.NoError(t, err)
	unrelated := storetest.NewEmailSourceFixture(t, s, "unrelated.eml", "Subject: Unrelated\r\n\r\nUnrelated body")
	unrelatedView, err := s.PublishEmailGeneration(t.Context(), unrelated.Publication)
	require.NoError(t, err)
	_, err = s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{ContentVersionIDs: []string{view.Version.ID}})
	require.ErrorIs(t, err, processingstore.ErrEmailDocumentConflict)
	targetedErr := err
	report, err := s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{All: true})
	require.NoError(t, err)
	require.ErrorContains(t, targetedErr, receipt.OperationID)
	require.Equal(t, 1, report.RemovedEmailAttachments)
	_, err = s.EmailMetadata(t.Context(), unrelatedView.Version.ID)
	require.ErrorIs(t, err, photostore.ErrEmailDerivativeSuppressed)
	_, err = s.EmailMetadata(t.Context(), view.Version.ID)
	require.NoError(t, err)
	got, err := s.EmailDocumentPublication(t.Context(), receipt.OperationID)
	require.NoError(t, err)
	require.Equal(t, receipt, got)
	storetest.CheckRetentionMetadata(t, s)
}

func TestEmailDocumentsProcessingClassifiesInvalidAndStaleRequests(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	f := storetest.NewEmailFixture(t, s, "source.eml")
	view, err := s.PublishEmailGeneration(t.Context(), f.Publication)
	require.NoError(t, err)
	receipt, err := s.PublishEmailDocuments(t.Context(), storetest.AttachmentRequest(t, s, view, "processing-errors"))
	require.NoError(t, err)
	child := receipt.Relations[0].Child
	profile := storetest.CatalogProcessingProfile(t, false)
	job := storetest.RenditionJobTestRequest(child.VersionID, profile)
	job.ExecutionIdentity.Upload.SHA256 = child.SHA256
	job.ExecutionIdentity.Upload.ByteLength = child.Size
	job.ExecutionIdentity.Authorization.SourceSHA256 = child.SHA256
	job.ExecutionIdentity.Authorization.SourceBytes = child.Size
	storetest.GrantRenditionJobConsent(t, s, job)
	var p document.ProcessingProfileV1
	require.NoError(t, json.Unmarshal(profile.CanonicalProfile, &p))
	request := document.EmailDocumentProcessingRequest{
		OperationID: receipt.OperationID, RequestDigest: receipt.RequestDigest, Order: 1,
		Profile: p, ExecutionIdentity: job.ExecutionIdentity, CapturedArtifactPolicy: job.CapturedArtifactPolicy,
		Principal: job.Authorization.Principal, Scope: job.Authorization.Scope,
		InputClasses: job.Authorization.InputClasses, RetainedArtifactClasses: job.Authorization.RetainedArtifactClasses,
	}
	_, err = s.RequestEmailDocumentProcessing(t.Context(), request)
	require.NoError(t, err)
	for _, change := range []string{"policy", "identity", "profile binding", "principal", "input classes", "retained classes"} {
		t.Run(change, func(t *testing.T) {
			bad := request
			switch change {
			case "policy":
				bad.CapturedArtifactPolicy = []byte(`{}`)
			case "identity":
				bad.ExecutionIdentity.Upload.CapabilityRecordChecksum = "invalid"
			case "profile binding":
				bad.ExecutionIdentity.Authorization.RenditionRequestFingerprint = storetest.FakeHash("ff")
			case "principal":
				bad.Principal = ""
			case "input classes":
				bad.InputClasses = []string{"other_input"}
			case "retained classes":
				bad.RetainedArtifactClasses = nil
			}
			_, err := s.RequestEmailDocumentProcessing(t.Context(), bad)
			require.ErrorIs(t, err, peoplestore.ErrInvalidEmailDocumentRequest)
		})
	}
	storetest.MustExec(t, s.DB, `CREATE TRIGGER fail_email_job BEFORE INSERT ON rendition_jobs BEGIN SELECT RAISE(ABORT,'synthetic job write failure'); END`)
	_, err = s.RequestEmailDocumentProcessing(t.Context(), request)
	require.ErrorContains(t, err, "synthetic job write failure")
	require.NotErrorIs(t, err, peoplestore.ErrInvalidEmailDocumentRequest)
	require.NotErrorIs(t, err, processingstore.ErrEmailDocumentConflict)
	storetest.MustReplace(t, s, child.NodeID, corestore.UnconditionalRev, storetest.FakeHash("ed"), 3, "text/plain")
	_, err = s.RequestEmailDocumentProcessing(t.Context(), request)
	require.ErrorIs(t, err, processingstore.ErrEmailDocumentConflict)
	require.ErrorIs(t, err, processingstore.ErrRenditionJobStaleAuthority)
}

func TestEmailDocumentsProcessingReportsNativeExtractionOutcomes(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"indexed", "none", "failed"} {
		t.Run(state, func(t *testing.T) {
			s := storetest.New(t)
			f := storetest.NewEmailSourceFixture(t, s, "source.eml", "Content-Type: multipart/mixed; boundary=m\r\n\r\n--m\r\nContent-Type: text/plain\r\nContent-Disposition: attachment; filename=source.txt\r\n\r\nattachmentuniqueterm\r\n--m--\r\n")
			view, err := s.PublishEmailGeneration(t.Context(), f.Publication)
			require.NoError(t, err)
			receipt, err := s.PublishEmailDocuments(t.Context(), storetest.AttachmentRequest(t, s, view, "native-status"))
			require.NoError(t, err)
			child := receipt.Relations[0].Child
			query := document.EmailDocumentRelationQuery{ChildVersionID: child.VersionID}
			page, err := s.EmailDocumentRelations(t.Context(), query)
			require.NoError(t, err)
			require.Equal(t, "pending", page.Items[0].State)
			result := peoplestore.ExtractionResult{BlobHash: child.SHA256, Extractor: processingstore.LegacyPlainTextExtractor, ExtractorVersion: processingstore.LegacyPlainTextExtractorVersion, Status: processingstore.ExtractionOK}
			switch state {
			case "indexed":
				result.Text = "attachmentuniqueterm"
			case "failed":
				result.Status, result.Error = processingstore.ExtractionFailed, "synthetic extraction failure"
			}
			require.NoError(t, s.RecordExtraction(t.Context(), result))
			page, err = s.EmailDocumentRelations(t.Context(), query)
			require.NoError(t, err)
			require.Equal(t, state, page.Items[0].State)
			hits, _, err := s.SearchPage(t.Context(), "attachmentuniqueterm", 10)
			require.NoError(t, err)
			if state == "indexed" {
				require.Len(t, hits, 1)
			} else {
				require.Empty(t, hits)
			}
		})
	}
}

func checkEmailDocumentsProcessingReportsServingRenditionOutcomes(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, state := range []string{"complete", "partial", "truncated", "partial_success", "none", "too long"} {
		t.Run(state, func(t *testing.T) {
			s := open(t)
			f := storetest.NewEmailFixture(t, s, "source.eml")
			view, err := s.PublishEmailGeneration(t.Context(), f.Publication)
			require.NoError(t, err)
			receipt, err := s.PublishEmailDocuments(t.Context(), storetest.AttachmentRequest(t, s, view, "rendition-status"))
			require.NoError(t, err)
			child := storetest.MustNode(t, s, receipt.Relations[0].Child.NodeID)
			require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
				for _, hash := range []string{storetest.CatalogEvidenceBlobHash, storetest.CatalogMarkdownBlobHash} {
					if err := s.EnsureBlobTx(t.Context(), tx, hash, int64(len(storetest.CatalogBlobContents[hash]))); err != nil {
						return err
					}
				}
				return nil
			}))
			profile := storetest.CatalogProcessingProfile(t, false)
			request := storetest.RenditionJobTestRequest(child.CurrentVersionID, profile)
			request.ExecutionIdentity.Upload.SHA256 = child.BlobHash
			request.ExecutionIdentity.Upload.ByteLength = child.Size
			request.ExecutionIdentity.Authorization.SourceSHA256 = child.BlobHash
			request.ExecutionIdentity.Authorization.SourceBytes = child.Size
			job, waiter := storetest.QueueRendition(t, s, request)
			at := time.Now().UTC().Add(time.Second)
			claim, err := s.ClaimRenditionJob(t.Context(), job.ID, "email-status-worker", at, time.Minute, nil)
			require.NoError(t, err)
			_, err = s.BeginRenditionProvider(t.Context(), claim, waiter.ID, at.Add(time.Second), storetest.RenditionJobTestSnapshot(request))
			require.NoError(t, err)
			if state == "too long" {
				require.NoError(t, s.MarkRenditionJobTooLong(t.Context(), claim, 101, 100, at.Add(2*time.Second)))
				page, err := s.EmailDocumentRelations(t.Context(), document.EmailDocumentRelationQuery{ChildVersionID: child.CurrentVersionID})
				require.NoError(t, err)
				require.Equal(t, "failed", page.Items[0].State)
				require.Equal(t, "document_chars_exceeded", page.Items[0].Reason)
				return
			}
			build := storetest.CatalogRenditionBuild(s, profile)
			build.ID, build.SourceSHA256 = job.ID, child.BlobHash
			switch state {
			case "partial":
				build.Completeness = document.EvidencePartial
			case "truncated":
				build.Truncated = true
			case "partial_success":
				build.PartialSuccess = true
			case "none":
				build.Units, build.LexicalSegments = nil, nil
			}
			require.NoError(t, s.StageRenditionJobBuild(t.Context(), claim, build, at.Add(2*time.Second)))
			_, err = s.StageRenditionJobGeneration(t.Context(), claim, storetest.FakeHash("bc"), at.Add(3*time.Second))
			require.NoError(t, err)
			_, err = s.PublishRenditionJob(t.Context(), claim, at.Add(4*time.Second))
			require.NoError(t, err)
			// Relations retain exact historical versions after the ordinary child changes.
			storetest.MustReplace(t, s, child.ID, child.Revision, storetest.FakeHash("ce"), 3, "text/plain")
			page, err := s.EmailDocumentRelations(t.Context(), document.EmailDocumentRelationQuery{ChildVersionID: child.CurrentVersionID})
			require.NoError(t, err)
			want := "partial"
			switch state {
			case "complete":
				want = "indexed"
			case "none":
				want = "none"
			}
			require.Equal(t, want, page.Items[0].State)
		})
	}
}

func checkEmailDocumentsRepublishReleasedReceiptReportsConflict(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	f := storetest.NewEmailFixture(t, s, "source.eml")
	view, err := s.PublishEmailGeneration(t.Context(), f.Publication)
	require.NoError(t, err)
	receipt, err := s.PublishEmailDocuments(t.Context(), storetest.AttachmentRequest(t, s, view, "released-operation"))
	require.NoError(t, err)
	require.NoError(t, s.RemoveEmailDocumentPublication(t.Context(), receipt.OperationID, receipt.RequestDigest))
	_, err = s.PublishEmailDocuments(t.Context(), storetest.AttachmentRequest(t, s, view, receipt.OperationID))
	require.ErrorIs(t, err, processingstore.ErrEmailDocumentConflict)
	require.ErrorContains(t, err, receipt.OperationID)
	_, err = s.EmailDocumentPublication(t.Context(), receipt.OperationID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	storetest.MustVersion(t, s, receipt.Relations[0].Child.VersionID)
	page, err := s.EmailDocumentRelations(t.Context(), document.EmailDocumentRelationQuery{ParentVersionID: view.Version.ID})
	require.NoError(t, err)
	require.Empty(t, page.Items)
	storetest.CheckRetentionMetadata(t, s)
}
