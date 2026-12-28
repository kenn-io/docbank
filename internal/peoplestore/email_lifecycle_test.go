package peoplestore_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/emailmime"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkEmailPurgeSharedGenerationAndPendingSuppression(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	f := storetest.NewEmailFixture(t, s, "first.eml")
	a, err := s.PublishEmailGeneration(t.Context(), f.Publication)
	require.NoError(t, err)
	n := storetest.MustFile(t, s, s.RootID(), "second.eml", a.Version.BlobHash, a.Version.Size, "message/rfc822")
	p := f.Publication
	p.ContentVersionID = n.CurrentVersionID
	b, err := s.PublishEmailGeneration(t.Context(), p)
	require.NoError(t, err)
	pending := storetest.MustFile(t, s, s.RootID(), "pending.eml", a.Version.BlobHash, a.Version.Size, "message/rfc822")
	report, err := s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{ContentVersionIDs: []string{a.Version.ID, pending.CurrentVersionID}})
	require.NoError(t, err)
	require.Equal(t, 1, report.RemovedEmailHeads)
	require.Equal(t, 1, report.RemovedEmailAttachments)
	require.Zero(t, report.RemovedEmailGenerations)
	require.Zero(t, report.RemovedEmailPartArtifacts)
	_, err = s.EmailMetadata(t.Context(), a.Version.ID)
	require.ErrorIs(t, err, photostore.ErrEmailDerivativeSuppressed)
	_, err = s.EmailMetadata(t.Context(), pending.CurrentVersionID)
	require.ErrorIs(t, err, photostore.ErrEmailDerivativeSuppressed)
	_, err = s.PublishEmailGeneration(t.Context(), f.Publication)
	require.ErrorIs(t, err, photostore.ErrEmailDerivativeSuppressed)
	_, err = s.EmailMetadata(t.Context(), b.Version.ID)
	require.NoError(t, err)
	for hash := range f.Bytes {
		require.NotContains(t, report.PhysicalDerivativeBlobsPendingGC, hash)
	}
	if s.PostgresSchema == "" { // Metadata restore remains SQLite-only.
		exported := storetest.ExportMetadata(t, s)
		restored := storetest.RestoreMetadata(t, exported)
		_, err = restored.EmailMetadata(t.Context(), a.Version.ID)
		require.ErrorIs(t, err, photostore.ErrEmailDerivativeSuppressed)
	}

	report, err = s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{All: true})
	require.NoError(t, err)
	require.Equal(t, 1, report.RemovedEmailGenerations)
	require.Equal(t, len(f.Publication.Artifacts), report.RemovedEmailPartArtifacts)
	for hash := range f.Bytes {
		if hash != a.Version.BlobHash {
			require.Contains(t, report.PhysicalDerivativeBlobsPendingGC, hash)
		}
	}
	storetest.CheckRetentionMetadata(t, s)
}

func checkEmailTargetsKeysetRetriesPendingBodiesAndSuppressionWins(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	f := storetest.NewEmailFixture(t, s, "first.eml")
	a, err := s.PublishEmailGeneration(t.Context(), f.Publication)
	require.NoError(t, err)
	var ids []string
	ids = append(ids, a.Version.ID)
	for _, name := range []string{"second.eml", "third.eml"} {
		n := storetest.MustFile(t, s, s.RootID(), name, a.Version.BlobHash, a.Version.Size, "MESSAGE/RFC822; charset=utf-8")
		ids = append(ids, n.CurrentVersionID)
	}
	whitespace := storetest.MustFile(t, s, s.RootID(), "whitespace.eml",
		a.Version.BlobHash, a.Version.Size, "message/rfc822\t; charset=utf-8")
	ids = append(ids, whitespace.CurrentVersionID)
	slices.Sort(ids)
	recipe, err := document.EmailRecipeFingerprint(emailmime.Recipe())
	require.NoError(t, err)
	bodyProfile, err := photostore.EmailBodyProfileRecord(emailmime.Recipe())
	require.NoError(t, err)
	var got []string
	after := ""
	for {
		targets, err := s.MissingEmailTargetsAfter(t.Context(), recipe, bodyProfile.Fingerprint, after, 1)
		require.NoError(t, err)
		if len(targets) == 0 {
			break
		}
		got = append(got, targets[0].Version.ID)
		after = targets[0].Version.ID
	}
	require.Equal(t, ids, got)
	for _, size := range []int{0, 101, -1} {
		_, err = s.MissingEmailTargetsAfter(t.Context(), recipe, bodyProfile.Fingerprint, "", size)
		require.Error(t, err)
	}
	bodyRecipe, err := document.EmailBodyRecipeFingerprint(a.Evidence.Recipe)
	require.NoError(t, err)
	_, cursor, err := s.VaultChanges(t.Context(), "", 500)
	require.NoError(t, err)
	require.NoError(t, s.RecordEmailBodyUnavailable(t.Context(), a.Attachment.ID, bodyRecipe, new("1.1"), "empty_body"))
	targets, err := s.MissingEmailTargetsAfter(t.Context(), recipe, bodyProfile.Fingerprint, "", 100)
	require.NoError(t, err)
	require.Len(t, targets, 3)
	v, err := s.EmailMetadata(t.Context(), a.Version.ID)
	require.NoError(t, err)
	require.Equal(t, "unavailable", v.BodySearch.State)
	require.Equal(t, "empty_body", *v.BodySearch.Reason)
	require.NoError(t, s.RecordEmailBodyUnavailable(t.Context(), a.Attachment.ID, bodyRecipe, new("1.1"), "empty_body"))
	require.Error(t, s.RecordEmailBodyUnavailable(t.Context(), a.Attachment.ID, bodyRecipe, new("1.1"), "unsupported_body"))
	require.Error(t, s.RecordEmailBodyUnavailable(t.Context(), a.Attachment.ID, bodyRecipe, nil, "network_failure"))
	changes, _, err := s.VaultChanges(t.Context(), cursor, 500)
	require.NoError(t, err)
	require.Len(t, changes, 1, "only the first terminal body result changes readable output")
	require.Equal(t, "processed", changes[0].Kind)
	require.Equal(t, a.Version.NodeID, changes[0].NodeID)
	_, err = s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{All: true})
	require.NoError(t, err)
	targets, err = s.MissingEmailTargetsAfter(t.Context(), storetest.FakeHash("ff"), bodyProfile.Fingerprint, "", 100)
	require.NoError(t, err)
	require.Empty(t, targets)
}

func TestEmailTargetsSkipCompletedCorruptionAndContinueToPending(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	f := storetest.NewEmailFixture(t, s, "complete.eml")
	complete, err := s.PublishEmailGeneration(t.Context(), f.Publication)
	require.NoError(t, err)
	bodyRecipe, err := document.EmailBodyRecipeFingerprint(complete.Evidence.Recipe)
	require.NoError(t, err)
	require.NoError(t, s.RecordEmailBodyUnavailable(
		t.Context(), complete.Attachment.ID, bodyRecipe, new("1.1"), "empty_body",
	))
	storetest.MustExec(t, s.DB, `UPDATE email_generations SET canonical_json=? WHERE generation_id=?`,
		[]byte(`{}`), complete.Generation.ID)
	pending := storetest.MustFile(t, s, s.RootID(), "pending.eml",
		complete.Version.BlobHash, complete.Version.Size, "message/rfc822")
	recipe, err := document.EmailRecipeFingerprint(emailmime.Recipe())
	require.NoError(t, err)
	bodyProfile, err := photostore.EmailBodyProfileRecord(emailmime.Recipe())
	require.NoError(t, err)

	targets, err := s.MissingEmailTargetsAfter(t.Context(), recipe, bodyProfile.Fingerprint, "", 100)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, pending.CurrentVersionID, targets[0].Version.ID)
}

func TestEmailTargetQueryUsesMIMEPartialIndex(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	rows, err := s.DB.QueryContext(t.Context(),
		"EXPLAIN QUERY PLAN "+s.MissingEmailVersionIDsQuery(), "", storetest.FakeHash("recipe"))
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	used := false
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notUsed, &detail))
		used = used || strings.Contains(detail, "content_versions_email_mime")
	}
	require.NoError(t, rows.Err())
	require.True(t, used, "email target query must use the MIME partial index")
}

func TestEmailAuditPurgeRollbackReplayAndTamper(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	f := storetest.NewEmailFixture(t, s, "audited.eml")
	v, err := s.PublishEmailGeneration(t.Context(), f.Publication)
	require.NoError(t, err)
	plan, err := s.PreviewInitialAudit(t.Context(), s.RootID(), "api", nil)
	require.NoError(t, err)
	_, err = s.EnableInitialAudit(t.Context(), plan)
	require.NoError(t, err)
	before := storetest.ExportMetadata(t, s)
	storetest.MustExec(t, s.DB, `CREATE TRIGGER fail_email_audit BEFORE INSERT ON audit_records BEGIN SELECT RAISE(ABORT,'synthetic audit failure'); END`)
	_, err = s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{All: true})
	require.ErrorContains(t, err, "synthetic audit failure")
	storetest.MustExec(t, s.DB, `DROP TRIGGER fail_email_audit`)
	after := storetest.ExportMetadata(t, s)
	require.Equal(t, string(before), string(after))
	_, err = s.EmailMetadata(t.Context(), v.Version.ID)
	require.NoError(t, err)
	_, err = s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{All: true})
	require.NoError(t, err)
	require.NoError(t, s.ValidateMetadata(t.Context()))
	purged := storetest.ExportMetadata(t, s)
	_, err = s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{All: true})
	require.NoError(t, err)
	repeated := storetest.ExportMetadata(t, s)
	require.Equal(t, string(purged), string(repeated), "same inventory purge must not append another pending suppression")
	restored := storetest.RestoreMetadata(t, purged)
	require.NoError(t, restored.ValidateMetadata(t.Context()))
	_, err = restored.EmailMetadata(t.Context(), v.Version.ID)
	require.ErrorIs(t, err, photostore.ErrEmailDerivativeSuppressed)
	storetest.MustExec(t, restored.DB, `UPDATE derivative_purge_suppressions SET active=0,superseded_at=?,superseding_build_id=? WHERE profile_fingerprint=?`, "2026-09-09T12:00:00.000000000Z", storetest.FakeHash("ea"), processingstore.DerivativeAttachmentSuppressionScope(v.Version.ID, photostore.EmailInventorySuppressionProfile))
	require.Error(t, restored.ValidateMetadata(t.Context()), "unrecorded suppression rewrite must fail audit replay")
}

func checkEmailVersionPruneAndLastTrashLeaveOrphansForCollection(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	f := storetest.NewEmailFixture(t, s, "first.eml")
	a, err := s.PublishEmailGeneration(t.Context(), f.Publication)
	require.NoError(t, err)
	n := storetest.MustFile(t, s, s.RootID(), "second.eml", a.Version.BlobHash, a.Version.Size, "message/rfc822")
	p := f.Publication
	p.ContentVersionID = n.CurrentVersionID
	_, err = s.PublishEmailGeneration(t.Context(), p)
	require.NoError(t, err)
	first := storetest.MustNode(t, s, a.Version.NodeID)
	first, _ = storetest.MustReplace(t, s, first.ID, first.Revision, storetest.FakeHash("de"), 8, "text/plain")
	_, err = s.PruneContentVersions(t.Context(), first.ID, first.Revision, store.VersionPruneSelector{VersionIDs: []string{a.Version.ID}}, true)
	require.NoError(t, err)
	_, err = s.EmailMetadata(t.Context(), a.Version.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	report, err := s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{})
	require.NoError(t, err)
	require.Zero(t, report.RemovedEmailGenerations)
	storetest.MustTrash(t, s, n.ID, n.Revision)
	_, err = s.TrashEmpty(t.Context(), 0, true)
	require.NoError(t, err)
	report, err = s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{})
	require.NoError(t, err)
	require.Equal(t, 1, report.RemovedEmailGenerations)
	require.Equal(t, len(f.Publication.Artifacts), report.RemovedEmailPartArtifacts)
	storetest.CheckRetentionMetadata(t, s)
}
