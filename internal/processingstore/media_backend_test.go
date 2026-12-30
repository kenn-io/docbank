package processingstore_test

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkMediaConsentAndContinuations(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	request := storetest.SuppliedMediaPublicationFixture(t, s)
	consent := storetest.TestProviderAuthorizationRequest()
	consent.Principal = request.Operation.Principal
	grantOp := storetest.TestMediaOperation("grant_media_acquisition", consent.Principal)
	grant, err := s.GrantMediaAcquisitionConsent(ctx, grantOp, "synthetic-origin", storetest.GrantRequestForAuthorization(consent, nil))
	require.NoError(t, err)
	replay, err := s.GrantMediaAcquisitionConsent(ctx, grantOp, "synthetic-origin", storetest.GrantRequestForAuthorization(consent, nil))
	require.NoError(t, err)
	require.Equal(t, grant, replay)
	authorization, err := s.AuthorizeProviderOperation(ctx, consent)
	require.NoError(t, err)
	require.Equal(t, grant.GrantID, authorization.GrantID)
	consent.PriorAuthorization = &authorization
	request.ProcessingProfile, request.ProcessingPrincipal = "speech", consent.Principal
	request.ProcessingScope, request.ProcessingProfileFingerprint = consent.Scope, consent.ProfileFingerprint
	request.ProcessingAuthorization = consent
	retained, err := s.RetainSuppliedMedia(ctx, request)
	require.NoError(t, err)
	bound, err := s.SetMediaProcessingJob(ctx, request.Operation.ID, consent.Principal, storetest.TestSHA256([]byte("synthetic-job")))
	require.NoError(t, err)
	require.Equal(t, retained.SourceVersionID, bound.SourceVersionID)

	retry := request.Operation
	retry.ID, retry.Verb = "00000000-0000-4000-8000-000000000099", "retry_media"
	retryReceipt := retained
	retryReceipt.OperationID = retry.ID
	retryReceipt, err = s.QueueMediaRetry(ctx, retry, retryReceipt)
	require.NoError(t, err)
	pending, err := s.MediaProcessingContinuations(ctx, consent.Principal, "", 1)
	require.NoError(t, err)
	require.Equal(t, []processingstore.MediaPublicationReceipt{bound}, pending)
	pending, err = s.MediaProcessingContinuations(ctx, consent.Principal, bound.OperationID, 1)
	require.NoError(t, err)
	require.Equal(t, []processingstore.MediaPublicationReceipt{retryReceipt}, pending)
	pending, err = s.MediaProcessingContinuations(ctx, "other", "", 10)
	require.NoError(t, err)
	require.Empty(t, pending)
	_, err = s.FailMediaProcessing(ctx, request.Operation.ID, "other")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	failed, err := s.FailMediaProcessing(ctx, request.Operation.ID, consent.Principal)
	require.NoError(t, err)
	require.Equal(t, "unavailable", failed.CoverageState)
	finished, err := s.FinishMediaProcessing(ctx, retry.ID, consent.Principal, true)
	require.NoError(t, err)
	require.Equal(t, "transcribed", finished.CoverageState)
	pending, err = s.MediaProcessingContinuations(ctx, consent.Principal, "", 10)
	require.NoError(t, err)
	require.Empty(t, pending)
	view, err := s.MediaSourceVersion(ctx, consent.Principal, retained.SourceID, retained.SourceVersionID)
	require.NoError(t, err)
	require.Equal(t, []processingstore.MediaPublicationReceipt{finished, failed}, view.ProcessingReceipts)

	revokeOp := storetest.TestMediaOperation("revoke_media_acquisition", consent.Principal)
	revoke := processingstore.ProcessingConsentRevocationRequest{Principal: consent.Principal, Scope: consent.Scope}
	revoked, err := s.RevokeMediaAcquisitionConsent(ctx, revokeOp, "synthetic-origin", revoke)
	require.NoError(t, err)
	revokedAgain, err := s.RevokeMediaAcquisitionConsent(ctx, revokeOp, "synthetic-origin", revoke)
	require.NoError(t, err)
	require.Equal(t, revoked, revokedAgain)
	require.Greater(t, revoked.Fence, grant.Fence)
	consent.PriorAuthorization = nil
	_, err = s.AuthorizeProviderOperation(ctx, consent)
	require.ErrorIs(t, err, processingstore.ErrProcessingConsentRevoked)
	_, err = s.MediaSource(ctx, consent.Principal, retained.SourceID)
	require.NoError(t, err, "revoking acquisition keeps retained content readable")
	storetest.CheckRetentionMetadata(t, s)
}

func checkMediaPublicationRollbackPostgres(t *testing.T) {
	t.Helper()
	for _, operation := range []string{"supplied", "remote", "input"} {
		t.Run(operation, func(t *testing.T) {
			setup, owner, login := storetest.NewTemplateDatabase(t)
			s := storetest.OpenPostgresStore(t, owner, login)
			ctx := t.Context()
			hash := storetest.TestSHA256([]byte("new media content"))
			sourceID := storetest.TestSHA256([]byte("new media source"))
			physical := corestore.BlobPhysical{Encoding: "raw", StoredBytes: 17, Created: true}
			op := processingstore.MediaOperation{ID: "00000000-0000-4000-8000-000000000091", Principal: "operator:remote",
				Verb: "submit_supplied_media", SourceID: sourceID, RequestSHA256: storetest.TestSHA256([]byte("new request"))}
			virtualPath := "/retained/media/original.wav"
			var publish func() (processingstore.MediaPublicationReceipt, error)
			if operation == "supplied" {
				request := processingstore.MediaPublicationRequest{Operation: op, SourceID: sourceID, VirtualPath: virtualPath,
					ContentVersion: corestore.ContentVersion{BlobHash: hash, Size: 17, MimeType: "audio/wav"}, Physical: physical,
					CaptureJSON: "{}", Occurrence: processingstore.MediaOccurrenceInput{SourceID: sourceID, Principal: op.Principal,
						Ref: "recording", Revision: "1", Filename: "original.wav", MessageJSON: "{}"}}
				publish = func() (processingstore.MediaPublicationReceipt, error) { return s.RetainSuppliedMedia(ctx, request) }
			} else {
				op.Verb = "import_recording_artifact"
				reference, _ := remoteStoreReference(t, s, sourceID,
					"00000000-0000-4000-8000-000000000090", "new-occurrence")
				request := remoteStoreArtifact(op.ID, sourceID, reference.OccurrenceID, "", storetest.TestSHA256([]byte("new input")), hash, 17, physical)
				request.Operation, request.VirtualPath = op, virtualPath
				publish = func() (processingstore.MediaPublicationReceipt, error) {
					return s.RetainRemoteRecordingMedia(ctx, request)
				}
				if operation == "input" {
					original := remoteStoreArtifact("00000000-0000-4000-8000-000000000092", sourceID,
						reference.OccurrenceID, "", storetest.TestSHA256([]byte("original input")), storetest.TestSHA256([]byte("original")), 17, physical)
					retained, err := s.RetainRemoteRecordingMedia(ctx, original)
					require.NoError(t, err)
					request.SourceVersionID, request.Kind, request.MediaType = retained.SourceVersionID, "transcript", "text/plain"
					publish = func() (processingstore.MediaPublicationReceipt, error) {
						return s.ImportMediaInputArtifact(ctx, request)
					}
				}
			}
			counts := func() map[string]int {
				result := map[string]int{}
				for _, table := range []string{"nodes", "content_versions", "blobs", "ingests", "provenance", "media_sources", "media_source_versions", "media_occurrences", "media_input_artifacts", "media_operations"} {
					var count int
					require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&count))
					result[table] = count
				}
				return result
			}
			before := counts()
			var role string
			require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT current_user`).Scan(&role))
			role = pgx.Identifier{role}.Sanitize()
			// The receipt is the last write, after core content and media authority.
			_, err := setup.ExecContext(ctx, "REVOKE INSERT ON documents.media_operations FROM "+role)
			require.NoError(t, err)
			_, err = publish()
			require.ErrorContains(t, err, "permission denied for table media_operations")
			require.Equal(t, before, counts())
			_, err = s.NodeByPath(ctx, virtualPath)
			require.ErrorIs(t, err, corestore.ErrNotFound)
			_, err = s.MediaOperationReceipt(ctx, op)
			require.ErrorIs(t, err, corestore.ErrNotFound)
			_, err = setup.ExecContext(ctx, "GRANT INSERT ON documents.media_operations TO "+role)
			require.NoError(t, err)
			receipt, err := publish()
			require.NoError(t, err)
			replayed, err := publish()
			require.NoError(t, err)
			require.Equal(t, receipt, replayed)
			node := storetest.MustNodeAt(t, s, virtualPath)
			require.Equal(t, receipt.ContentVersionID, node.CurrentVersionID)
			storetest.CheckRetentionMetadata(t, s)
		})
	}
}

func checkMediaSnapshotsPostgres(t *testing.T) {
	t.Helper()
	for _, operation := range []string{"source", "version", "sources", "occurrences"} {
		t.Run(operation, func(t *testing.T) {
			s := storetest.NewPostgresQueryStore(t)
			ctx := t.Context()
			request := storetest.SuppliedMediaPublicationFixture(t, s)
			retained, err := s.RetainSuppliedMedia(ctx, request)
			require.NoError(t, err)
			read := func(reader *store.Store) (any, error) {
				switch operation {
				case "source":
					return reader.MediaSource(ctx, request.Operation.Principal, retained.SourceID)
				case "version":
					return reader.MediaSourceVersion(ctx, request.Operation.Principal, retained.SourceID, retained.SourceVersionID)
				case "sources":
					items, total, more, err := reader.MediaSources(ctx, request.Operation.Principal, "", 10)
					return struct {
						Items []processingstore.MediaSourceProjection
						Total int
						More  bool
					}{items, total, more}, err
				default:
					items, total, more, err := reader.MediaOccurrences(ctx, request.Operation.Principal, retained.SourceID, "", 10)
					return struct {
						Items []processingstore.MediaOccurrenceProjection
						Total int
						More  bool
					}{items, total, more}, err
				}
			}
			before, err := read(s)
			require.NoError(t, err)
			conn, err := s.DB.Conn(ctx)
			require.NoError(t, err)
			var cfg *pgx.ConnConfig
			err = conn.Raw(func(raw any) error {
				pg, ok := raw.(interface{ Conn() *pgx.Conn })
				if !ok {
					return fmt.Errorf("unexpected PostgreSQL connection %T", raw)
				}
				cfg = pg.Conn().Config().Copy()
				return nil
			})
			require.NoError(t, conn.Close())
			require.NoError(t, err)
			var changed bool
			var mutationErr error
			cfg.Tracer = &storetest.AfterFirstSelect{Run: func() {
				// Change the source-wide receipt as well as visibility between statements.
				next := request
				next.Operation = storetest.TestMediaOperation("submit_supplied_media", request.Operation.Principal)
				next.Operation.SourceID = request.SourceID
				_, mutationErr = s.RetainSuppliedMedia(ctx, next)
				if mutationErr == nil {
					mutationErr = revokeTestOccurrence(ctx, s, request.Operation.Principal, retained.OccurrenceID)
				}
				changed = true
			}}
			db := stdlib.OpenDB(*cfg)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			reader := store.New(&corestore.Core{DB: db, Root: s.Root, Vault: s.Vault, PostgresSchema: s.PostgresSchema})
			during, err := read(reader)
			require.NoError(t, mutationErr)
			require.True(t, changed)
			require.NoError(t, err)
			require.Equal(t, before, during)
			after, err := read(s)
			if operation == "source" || operation == "version" {
				require.ErrorIs(t, err, corestore.ErrNotFound)
			} else {
				require.NoError(t, err)
				require.NotEqual(t, before, after, "the next request sees the committed revocation")
			}
		})
	}
}

func checkMediaIdentityConflictsPostgres(t *testing.T) {
	t.Helper()
	s := storetest.NewPostgresQueryStore(t)
	ctx := t.Context()
	request := storetest.SuppliedMediaPublicationFixture(t, s)
	retained, err := s.RetainSuppliedMedia(ctx, request)
	require.NoError(t, err)
	// PostgreSQL reports primary-key and UNIQUE conflicts with the same code.
	// These paths must use the Store classifier, not the SQLite driver.
	occurrence := request.Occurrence
	occurrence.ID, occurrence.SourceVersionID, occurrence.Revision = retained.OccurrenceID, retained.SourceVersionID, "2"
	_, err = s.RecordMediaOccurrence(ctx, storetest.TestMediaOperation("declare_occurrence", occurrence.Principal), occurrence)
	require.ErrorIs(t, err, processingstore.ErrMediaOccurrenceConflict)
	require.ErrorIs(t, s.PublishMediaSourceVersion(ctx, processingstore.MediaSourceVersionInput{
		ID: retained.SourceVersionID, SourceID: retained.SourceID,
		Revision: 2, ExpectedHeadRevision: 1, ContentVersionID: retained.ContentVersionID, CaptureJSON: "{}",
	}), processingstore.ErrMediaSourceConflict)
	view, err := s.MediaSource(ctx, request.Operation.Principal, retained.SourceID)
	require.NoError(t, err)
	require.Equal(t, retained, view.Receipt)
	storetest.CheckRetentionMetadata(t, s)
}

func checkMediaRevocationRemovesInputBoundRendition(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	principal := `operator\name`
	storetest.SeedRenditionCatalogVersions(t, s)
	file := storetest.MustFile(t, s, s.RootID(), "recording.wav", storetest.CatalogSourceHash, 20, "audio/wav")
	version := storetest.MustVersion(t, s, file.CurrentVersionID)
	sourceID := storetest.TestSHA256([]byte("rendition-media-source"))
	publication := processingstore.MediaPublicationRequest{
		Operation: storetest.TestMediaOperation("submit_supplied_media", principal),
		SourceID:  sourceID, ContentVersion: version, CaptureJSON: "{}",
		Occurrence: processingstore.MediaOccurrenceInput{SourceID: sourceID, Principal: principal, Ref: "recording", Revision: "1", MessageJSON: "{}"},
	}
	publication.Operation.SourceID = sourceID
	retained, err := s.RetainSuppliedMedia(ctx, publication)
	require.NoError(t, err)
	input := processingstore.MediaInputArtifactRequest{
		Operation: storetest.TestMediaOperation("import_recording_artifact", publication.Operation.Principal),
		InputID:   storetest.TestSHA256([]byte("selected-transcript")), OccurrenceID: retained.OccurrenceID,
		SourceVersionID: retained.SourceVersionID, VirtualPath: "/transcript.txt", MediaType: "text/plain", ByteLength: 10,
		Physical: corestore.BlobPhysical{Encoding: "raw", StoredBytes: 10, Created: true},
		Kind:     "transcript", Origin: "supplied", InputSHA: storetest.TestSHA256([]byte("transcript")),
	}
	input.Operation.SourceID = sourceID
	_, err = s.ImportMediaInputArtifact(ctx, input)
	require.NoError(t, err)
	profile := storetest.EmbeddingCatalogProfile(t)
	request := storetest.RenditionJobTestRequest(version.ID, profile)
	request.Authorization.Principal = principal
	request.ExecutionIdentity.Upload.InputBinding = input.InputID
	request.ExecutionIdentity.Upload.MediaFamily, request.ExecutionIdentity.Authorization.MediaFamily = "audio", "audio"
	request.ExecutionIdentity.Upload.MediaType, request.ExecutionIdentity.Authorization.MediaType = "audio/wav", "audio/wav"
	job, waiter := storetest.QueueRendition(t, s, request)
	at := time.Now().UTC()
	claim, err := s.ClaimRenditionJob(ctx, job.ID, "media-worker", at, time.Minute, nil)
	require.NoError(t, err)
	_, err = s.BeginRenditionProvider(ctx, claim, waiter.ID, at, storetest.RenditionJobTestSnapshot(request))
	require.NoError(t, err)
	build := storetest.CatalogRenditionBuild(s, profile)
	build.ID = job.ID
	build.EvidenceChecksum = storetest.EmbeddingCatalogEvidence(t).Checksum
	require.NoError(t, s.StageRenditionJobBuild(ctx, claim, build, at))
	_, err = s.StageRenditionJobGeneration(ctx, claim, storetest.TestSHA256([]byte("media-generation")), at)
	require.NoError(t, err)
	published, err := s.PublishRenditionJob(ctx, claim, at)
	require.NoError(t, err)
	require.Equal(t, 1, published.PublishedWaiterCount)
	active, err := s.ActiveRendition(ctx, version.ID, profile.Fingerprint)
	require.NoError(t, err)
	embedding := storetest.EmbeddingSetFixture(ctx, s, version.ID, profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", active.Attachment.ID)
	require.NoError(t, s.StageEmbeddingSet(ctx, embedding))
	require.NoError(t, s.PublishEmbeddingHead(ctx, processingstore.EmbeddingHeadRecord{
		FencingToken: 1, Key: processingstore.EmbeddingHeadKey{ContentVersionID: version.ID, BindingID: embedding.BindingID, InputKind: embedding.InputKind},
		SetID: embedding.ID, VectorSpaceID: embedding.VectorSpace.ID, ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
	}))
	original := storetest.EmbeddingSetFixture(ctx, s, version.ID, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
	require.NoError(t, s.StageEmbeddingSet(ctx, original))
	require.NoError(t, s.PublishEmbeddingHead(ctx, processingstore.EmbeddingHeadRecord{
		FencingToken: 1, Key: processingstore.EmbeddingHeadKey{ContentVersionID: version.ID, BindingID: original.BindingID, InputKind: original.InputKind},
		SetID: original.ID, VectorSpaceID: original.VectorSpace.ID, ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime,
	}))
	require.NoError(t, s.RecordEmbeddingFailure(ctx, processingstore.EmbeddingFailureRecord{
		ContentVersionID: version.ID, ProcessingProfileFingerprint: profile.Fingerprint,
		BindingID: "chunk-alt", InputKind: document.EmbeddingInputRenditionChunk,
		AttachmentID: active.Attachment.ID, FencingToken: 1,
		FailureCode: processingstore.EmbeddingFailureProviderUnavailable, FailedAt: storetest.EmbeddingCatalogTime,
	}))
	storetest.CheckRetentionMetadata(t, s)
	source, err := s.CaptureVectorIndexSource(ctx, embedding.VectorSpace.ID)
	require.NoError(t, err)
	require.Len(t, source.Members, 2)
	require.Equal(t, source.ManifestChecksum, memoVectorSourceChecksum(t, s, source.VectorSpaceID))
	require.NoError(t, revokeTestOccurrence(ctx, s, publication.Operation.Principal, retained.OccurrenceID))
	_, err = s.ActiveRendition(ctx, version.ID, profile.Fingerprint)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	after, err := s.CaptureVectorIndexSource(ctx, source.VectorSpaceID)
	require.NoError(t, err)
	require.Len(t, after.Members, 1)
	require.Equal(t, original.ID, after.Members[0].EmbeddingSetID, "revocation keeps original-file embeddings")
	require.NotEqual(t, source.ManifestChecksum, after.ManifestChecksum)
	require.Equal(t, after.ManifestChecksum, memoVectorSourceChecksum(t, s, source.VectorSpaceID), "revocation must invalidate the cached chunk membership")
	require.NoError(t, s.WithReadTx(ctx, func(tx *sql.Tx) error {
		_, err := processingstore.LoadEmbeddingSetTx(ctx, tx, embedding.ID)
		return err
	}))
	_, err = s.RenditionBuild(ctx, job.ID)
	require.NoError(t, err, "revocation removes serving authority, not retained evidence")
	_, _, err = s.EnqueueRenditionJob(ctx, request)
	require.ErrorIs(t, err, processingstore.ErrRenditionJobStaleAuthority)
	storetest.CheckRetentionMetadata(t, s)
}
