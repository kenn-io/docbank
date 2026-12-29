package processingstore_test

import (
	"context"
	"database/sql/driver"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkRenditionWorkerResume(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	request := storetest.RenditionJobTestRequest(versions[0], profile)
	job, waiter := storetest.QueueRendition(t, s, request)
	at := time.Now().UTC().Add(time.Second)
	claim, found, err := s.ClaimNextRenditionJob(ctx, "first-worker", at, time.Minute, nil, "")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, job.ID, claim.JobID)
	work, err := s.RenditionJobWorkByClaim(ctx, claim, at)
	require.NoError(t, err)
	require.Equal(t, waiter.ID, work.Waiter.ID)
	snapshot := storetest.RenditionJobTestSnapshot(request)
	_, err = s.BeginRenditionProvider(ctx, claim, waiter.ID, at, snapshot)
	require.NoError(t, err)
	require.NoError(t, s.CheckpointRenditionProvider(ctx, claim, "synthetic-resume-handle", at))
	renewed, err := s.RenewRenditionJobClaim(ctx, claim, at.Add(30*time.Second), time.Minute)
	require.NoError(t, err)
	require.Equal(t, at.Add(90*time.Second), renewed.LeaseExpires)
	_, found, err = s.ClaimNextRenditionJob(ctx, "second-worker", at.Add(70*time.Second), time.Minute, nil, "")
	require.NoError(t, err)
	require.False(t, found, "renewal keeps another worker from reclaiming the job")
	resumed, found, err := s.ClaimNextRenditionJob(ctx, "second-worker", at.Add(2*time.Minute), time.Minute, nil, "")
	require.NoError(t, err)
	require.True(t, found)
	require.Greater(t, resumed.Epoch, claim.Epoch)
	require.Equal(t, "synthetic-resume-handle", resumed.ResumeHandle)
	work, err = s.RenditionJobWorkByClaim(ctx, resumed, at.Add(2*time.Minute))
	require.NoError(t, err)
	require.NotNil(t, work.ExecutionSnapshot)
	require.Equal(t, snapshot, *work.ExecutionSnapshot)
	require.ErrorIs(t, s.CheckpointRenditionProvider(ctx, claim, "stale-handle", at.Add(2*time.Minute)), processingstore.ErrRenditionJobFenced)
	require.NoError(t, s.MarkRenditionJobRetry(ctx, resumed, processingstore.RenditionFailureTransient, at.Add(2*time.Minute), at.Add(4*time.Minute)))
	_, found, err = s.ClaimNextRenditionJob(ctx, "third-worker", at.Add(3*time.Minute), time.Minute, nil, "")
	require.NoError(t, err)
	require.False(t, found, "retry waits until its scheduled time")
	resumed, found, err = s.ClaimNextRenditionJob(ctx, "third-worker", at.Add(4*time.Minute), time.Minute, nil, "")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "synthetic-resume-handle", resumed.ResumeHandle)
	require.Equal(t, 1, resumed.ProviderAttempts, "resuming must not consume a fresh provider attempt")
	storetest.CheckRetentionMetadata(t, s)
}

func checkRenditionSnapshotsPostgres(t *testing.T) {
	t.Helper()
	for _, operation := range []string{"build", "active", "metadata", "current attachment", "text"} {
		t.Run(operation, func(t *testing.T) {
			s := storetest.NewPostgresQueryStore(t)
			versions := storetest.SeedRenditionCatalogVersions(t, s)
			ctx := t.Context()
			profile := storetest.CatalogProcessingProfile(t, false)
			build := storetest.CatalogRenditionBuild(s, profile)
			require.NoError(t, s.StageRenditionBuild(ctx, build))
			attachment := processingstore.RenditionAttachmentRecord{ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0], BuildID: build.ID, Profile: profile, AttachedAt: corestore.NowRFC3339()}
			generationID := storetest.TestSHA256([]byte("snapshot-generation"))
			require.NoError(t, storetest.PublishRenditionForTest(t, s, attachment, corestore.NowRFC3339(), generationID))
			node := storetest.MustNodeAt(t, s, "/synthetic-source-a.pdf")
			read := func(s *store.Store) (any, error) {
				switch operation {
				case "build":
					return s.RenditionBuild(ctx, build.ID)
				case "active":
					return s.ActiveRendition(ctx, versions[0], profile.Fingerprint)
				case "metadata":
					return s.ActiveRenditionMetadata(ctx, versions[0], profile.Fingerprint)
				case "current attachment":
					_, view, err := s.CurrentRenditionByAttachment(ctx, node.ID, versions[0], node.BlobHash, attachment.ID)
					return view, err
				default:
					return s.ResolveRenditionText(ctx, processingstore.RenditionTextBinding{NodeID: node.ID, NodeRevision: node.Revision, ContentVersionID: versions[0], SourceSHA256: node.BlobHash, SourceSize: node.Size, ProfileFingerprint: profile.Fingerprint, GenerationID: generationID})
				}
			}
			before, err := read(s)
			require.NoError(t, err)
			conn, err := s.DB.Conn(ctx)
			require.NoError(t, err)
			var cfg *pgx.ConnConfig
			err = conn.Raw(func(c any) error {
				pgConn, ok := c.(interface{ Conn() *pgx.Conn })
				if !ok {
					return fmt.Errorf("unexpected PostgreSQL connection %T", c)
				}
				cfg = pgConn.Conn().Config().Copy()
				return nil
			})
			require.NoError(t, conn.Close())
			require.NoError(t, err)
			var purged int
			var purgeErr error
			cfg.Tracer = &storetest.AfterFirstSelect{Run: func() {
				report, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{All: true})
				purged, purgeErr = report.RemovedBuilds, err
			}}
			db := stdlib.OpenDB(*cfg)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			reader := store.New(&corestore.Core{DB: db, Root: s.Root, Vault: s.Vault, PostgresSchema: s.PostgresSchema})
			during, err := read(reader)
			require.NoError(t, purgeErr)
			require.Equal(t, 1, purged)
			require.NoError(t, err)
			require.Equal(t, before, during)
			_, err = read(s)
			require.ErrorIs(t, err, corestore.ErrNotFound, "the next read sees the committed purge")
		})
	}
}

func checkRenditionPublicationRollbackPostgres(t *testing.T) {
	t.Helper()
	setup, owner, login := storetest.NewTemplateDatabase(t)
	s := storetest.OpenPostgresStore(t, owner, login)
	ctx := t.Context()
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	profile := storetest.CatalogProcessingProfile(t, false)
	original := storetest.CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(ctx, original))
	attachment := processingstore.RenditionAttachmentRecord{ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0], BuildID: original.ID, Profile: profile, AttachedAt: corestore.NowRFC3339()}
	generationID := storetest.TestSHA256([]byte("rollback-original-generation"))
	require.NoError(t, storetest.PublishRenditionForTest(t, s, attachment, corestore.NowRFC3339(), generationID))
	before, err := s.ActiveRendition(ctx, versions[0], profile.Fingerprint)
	require.NoError(t, err)
	request := storetest.RenditionJobTestRequest(versions[0], profile)
	job, waiter := storetest.QueueRendition(t, s, request)
	at := time.Now().UTC().Add(time.Second)
	claim, err := s.ClaimRenditionJob(ctx, job.ID, "publication-worker", at, time.Minute, nil)
	require.NoError(t, err)
	_, err = s.BeginRenditionProvider(ctx, claim, waiter.ID, at, storetest.RenditionJobTestSnapshot(request))
	require.NoError(t, err)
	build := storetest.CatalogRenditionBuild(s, profile)
	build.ID = job.ID
	var role string
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT current_user`).Scan(&role))
	role = pgx.Identifier{role}.Sanitize()
	// Fail after the build and artifacts have been inserted, before units exist.
	_, err = setup.ExecContext(ctx, "REVOKE INSERT ON documents.rendition_units FROM "+role)
	require.NoError(t, err)
	require.ErrorContains(t, s.StageRenditionJobBuild(ctx, claim, build, at), "permission denied")
	_, err = s.RenditionBuild(ctx, build.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	current, err := s.RenditionJobByID(ctx, job.ID)
	require.NoError(t, err)
	require.Equal(t, processingstore.RenditionPhaseProvider, current.Phase)
	var artifacts int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT count(*) FROM rendition_artifacts WHERE build_id=$1`, build.ID).Scan(&artifacts))
	require.Zero(t, artifacts)
	_, err = setup.ExecContext(ctx, "GRANT INSERT ON documents.rendition_units TO "+role)
	require.NoError(t, err)
	require.NoError(t, s.StageRenditionJobBuild(ctx, claim, build, at))
	replacement := storetest.TestSHA256([]byte("rollback-replacement-generation"))
	_, err = s.StageRenditionJobGeneration(ctx, claim, replacement, at)
	require.NoError(t, err)
	// Fail after both serving heads have changed, inside the same transaction.
	_, err = setup.ExecContext(ctx, "REVOKE INSERT ON documents.rendition_lexical_superseded FROM "+role)
	require.NoError(t, err)
	_, err = s.PublishRenditionJob(ctx, claim, at)
	require.ErrorContains(t, err, "permission denied")
	after, err := s.ActiveRendition(ctx, versions[0], profile.Fingerprint)
	require.NoError(t, err)
	require.Equal(t, before, after)
	var lexicalHead string
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT generation_id FROM rendition_lexical_heads WHERE singleton=1`).Scan(&lexicalHead))
	require.Equal(t, generationID, lexicalHead)
	waiting, err := s.RenditionJobWaiterByID(ctx, waiter.ID)
	require.NoError(t, err)
	require.Equal(t, "waiting", waiting.State)
	current, err = s.RenditionJobByID(ctx, job.ID)
	require.NoError(t, err)
	require.Equal(t, processingstore.RenditionPhaseGenerationStaged, current.Phase)
	_, err = setup.ExecContext(ctx, "GRANT INSERT ON documents.rendition_lexical_superseded TO "+role)
	require.NoError(t, err)
	published, err := s.PublishRenditionJob(ctx, claim, at)
	require.NoError(t, err)
	require.Equal(t, 1, published.PublishedWaiterCount)
	after, err = s.ActiveRendition(ctx, versions[0], profile.Fingerprint)
	require.NoError(t, err)
	require.Equal(t, build.ID, after.Build.ID)
	storetest.CheckRetentionMetadata(t, s)
}

func checkRenditionRetryErrorsPostgres(t *testing.T) {
	t.Helper()
	s := store.New(&corestore.Core{PostgresSchema: "documents"})
	for _, tc := range []struct {
		code  string
		retry bool
	}{
		{"40001", true}, {"40P01", true}, {"55P03", true}, {"23505", false}, {"42501", false}, {"57014", false},
	} {
		t.Run(tc.code, func(t *testing.T) {
			require.Equal(t, tc.retry, s.RenditionJobErrorRetryable(fmt.Errorf("catalog operation: %w", &pgconn.PgError{Code: tc.code})))
			require.Equal(t, tc.retry, s.RenditionJobErrorRetryable(fmt.Errorf("%w: %w", corestore.ErrCommitTx, &pgconn.PgError{Code: tc.code})))
		})
	}
	require.False(t, s.RenditionJobErrorRetryable(errors.Join(context.Canceled, driver.ErrBadConn)))
	require.False(t, s.RenditionJobErrorRetryable(errors.Join(context.DeadlineExceeded, driver.ErrBadConn)))
	require.False(t, s.RenditionJobErrorRetryable(processingstore.ErrRenditionJobFenced))
	require.False(t, s.RenditionJobErrorRetryable(nil))
}

func checkRenditionArtifactStaging(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	storetest.MustFile(t, s, s.RootID(), "source.pdf", storetest.CatalogSourceHash, 20, "application/pdf")
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(s, profile)
	build.PartialSuccess, build.Truncated = true, true
	for _, artifact := range build.Artifacts {
		require.NoError(t, s.RecordRenditionBlob(ctx, artifact.BlobHash, artifact.Size, corestore.BlobPhysical{Encoding: "raw", StoredBytes: artifact.Size, PackEligible: true, Created: true}))
	}
	var staged int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT count(*) FROM rendition_blob_staging`).Scan(&staged))
	require.Equal(t, 2, staged)
	require.NoError(t, s.StageRenditionBuild(ctx, build))
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT count(*) FROM rendition_blob_staging`).Scan(&staged))
	require.Zero(t, staged, "a committed build owns the artifacts instead of staging")
	got, err := s.RenditionBuild(ctx, build.ID)
	require.NoError(t, err)
	require.Equal(t, build, got)
	storetest.CheckRetentionMetadata(t, s)
}

func checkRenditionReplacementEmbeddingsPostgres(t *testing.T) {
	t.Helper()
	source, version, profile, attachment := storetest.NewEmbeddingCatalogFixture(t)
	ctx := t.Context()
	chunk := storetest.EmbeddingSetFixture(ctx, source, version, profile.Fingerprint, document.EmbeddingInputRenditionChunk, "chunk", attachment)
	direct := storetest.EmbeddingSetFixture(ctx, source, version, profile.Fingerprint, document.EmbeddingInputOriginalFile, "optional", "")
	for _, record := range []processingstore.EmbeddingSetRecord{chunk, direct} {
		require.NoError(t, source.StageEmbeddingSet(ctx, record))
		require.NoError(t, source.PublishEmbeddingHead(ctx, processingstore.EmbeddingHeadRecord{FencingToken: 1,
			Key:   processingstore.EmbeddingHeadKey{ContentVersionID: version, BindingID: record.BindingID, InputKind: record.InputKind},
			SetID: record.ID, VectorSpaceID: record.VectorSpace.ID, ProcessingProfileFingerprint: profile.Fingerprint, PublishedAt: storetest.EmbeddingCatalogTime}))
		binding := ""
		if record.InputKind == document.EmbeddingInputRenditionChunk {
			binding = attachment
		}
		require.NoError(t, source.RecordEmbeddingFailure(ctx, processingstore.EmbeddingFailureRecord{ContentVersionID: version,
			ProcessingProfileFingerprint: profile.Fingerprint, BindingID: record.BindingID, InputKind: record.InputKind,
			AttachmentID: binding, FencingToken: 2, FailureCode: processingstore.EmbeddingFailureProviderUnavailable, FailedAt: storetest.EmbeddingCatalogTime}))
	}
	// Embedding production remains unqualified. Only the replacement and its
	// effects run natively on PostgreSQL, starting from valid retained evidence.
	target, _ := storetest.CopyRetentionStore(t, source)
	for _, s := range []*store.Store{source, target} {
		build := storetest.CatalogRenditionBuild(s, profile)
		build.ID = storetest.TestSHA256([]byte("replacement-embedding-build"))
		build.CapturedArtifactPolicy = jsontext.Value(`{"roles":[{"max_count":1,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":0,"role":"provider_markdown"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"}],"version":1}`)
		build.CapturedArtifactPolicyFingerprint = storetest.TestSHA256(build.CapturedArtifactPolicy)
		require.NoError(t, s.StageRenditionBuild(ctx, build))
		replacement := processingstore.RenditionAttachmentRecord{ID: storetest.TestSHA256([]byte("replacement-embedding-attachment")), VaultID: s.VaultID(), ContentVersionID: version, BuildID: build.ID, Profile: profile, AttachedAt: storetest.EmbeddingCatalogTime}
		require.NoError(t, storetest.PublishRenditionForTest(t, s, replacement, storetest.EmbeddingCatalogTime, storetest.TestSHA256([]byte("replacement-embedding-generation"))))
		for _, record := range []processingstore.EmbeddingSetRecord{chunk, direct} {
			var heads, failures int
			require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT count(*) FROM embedding_heads WHERE embedding_set_id=$1`, record.ID).Scan(&heads))
			require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT count(*) FROM embedding_failures WHERE binding_id=$1`, record.BindingID).Scan(&failures))
			if record.InputKind == document.EmbeddingInputRenditionChunk {
				require.Zero(t, heads)
				require.Zero(t, failures)
			} else {
				require.Equal(t, 1, heads)
				require.Equal(t, 1, failures)
			}
		}
		storetest.CheckRetentionMetadata(t, s)
	}
}

func checkCompatibleRenditions(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	request := storetest.RenditionJobTestRequest(versions[0], profile)
	storetest.GrantRenditionJobConsent(t, s, request)
	storetest.MustEnqueueRendition(t, s, request)
	refs, total, err := s.ContentReferencesByHash(ctx, storetest.CatalogSourceHash, 1, 0, processingstore.ContentReferenceOptions{LiveCurrent: true, Size: new(int64(20))})
	require.NoError(t, err)
	require.Equal(t, 2, total)
	require.Len(t, refs, 1)
	visible, err := s.ContentVersionVisible(ctx, versions[0], "operator")
	require.NoError(t, err)
	require.True(t, visible)
	matches, _, err := s.CompatibleRenditions(ctx, processingstore.CompatibleRenditionsQuery{SHA256: storetest.CatalogSourceHash, Size: new(int64(20)), Limit: 20}, "operator", profile)
	require.NoError(t, err)
	require.Len(t, matches, len(versions))
	require.True(t, matches[0].Processing)
	require.False(t, matches[1].Processing)

	build := storetest.CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(ctx, build))
	attachment := processingstore.RenditionAttachmentRecord{ID: storetest.CatalogAttachmentSecond, VaultID: s.VaultID(), ContentVersionID: versions[1], BuildID: build.ID, Profile: profile, AttachedAt: corestore.NowRFC3339()}
	require.NoError(t, storetest.PublishRenditionForTest(t, s, attachment, corestore.NowRFC3339(), storetest.FakeHash("c1")))
	other := storetest.CatalogProcessingProfile(t, true)
	matches, _, err = s.CompatibleRenditions(ctx, processingstore.CompatibleRenditionsQuery{SHA256: storetest.CatalogSourceHash, Size: new(int64(20)), Limit: 20}, "operator", other)
	require.NoError(t, err)
	require.Len(t, matches, 2)
	require.True(t, matches[0].Processing)
	require.Equal(t, attachment.ID, matches[1].AttachmentID)
	require.Equal(t, storetest.CatalogMarkdownBlobHash, matches[1].MarkdownSHA256)
	// Give the compatible profile a smaller attachment ID; the requested profile still wins.
	alternate := attachment
	alternate.ID, alternate.Profile = storetest.CatalogAttachmentFirst, other
	require.NoError(t, storetest.PublishRenditionForTest(t, s, alternate, corestore.NowRFC3339(), storetest.FakeHash("c2")))
	for _, p := range []processingstore.ProcessingProfileRecord{profile, other} {
		matches, _, err = s.CompatibleRenditions(ctx, processingstore.CompatibleRenditionsQuery{SHA256: storetest.CatalogSourceHash, Size: new(int64(20)), Limit: 20}, "operator", p)
		require.NoError(t, err)
		expected := attachment.ID
		if p.Fingerprint == other.Fingerprint {
			expected = alternate.ID
		}
		require.Equal(t, expected, matches[1].AttachmentID)
	}
	var jobs, attachments int
	require.NoError(t, s.DB.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM rendition_jobs),(SELECT count(*) FROM rendition_attachments)").Scan(&jobs, &attachments))
	require.Equal(t, 1, jobs)
	require.Equal(t, 2, attachments)
}
