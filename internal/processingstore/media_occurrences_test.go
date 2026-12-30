package processingstore_test

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkMediaRevokeIsPrincipalScopedAndIdempotent(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	storetest.MustExec(t, s.DB, `INSERT INTO media_sources VALUES('source','supplied_media','','',$1,$2)`,
		strings.Repeat("a", 64), corestore.NowRFC3339())
	in := processingstore.MediaOccurrenceInput{
		ID: "occ-a", SourceID: "source", Principal: "a", Ref: "r", Revision: "1", MessageJSON: "{}",
	}
	require.NoError(t, declareTestOccurrence(ctx, s, in))
	require.ErrorIs(t, revokeTestOccurrence(ctx, s, "b", "occ-a"), corestore.ErrNotFound)
	require.NoError(t, revokeTestOccurrence(ctx, s, "a", "occ-a"))
	require.NoError(t, revokeTestOccurrence(ctx, s, "a", "occ-a"))
	in.Revision = "2"
	in.ID = "occ-a-2"
	require.NoError(t, declareTestOccurrence(ctx, s, in))
	var visible int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM media_occurrences
		WHERE caller_principal='a' AND visible=1`).Scan(&visible))
	require.Equal(t, 1, visible)
	item, err := s.MediaOccurrence(ctx, "a", in.ID)
	require.NoError(t, err)
	require.Equal(t, in.ID, item.OccurrenceID)
	_, err = s.MediaOccurrence(ctx, "b", in.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, err = s.MediaOccurrence(ctx, "a", "occ-a")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	for _, source := range []string{"", "source"} {
		items, total, more, err := s.MediaOccurrences(ctx, "a", source, "", 1)
		require.NoError(t, err)
		require.Equal(t, 1, total)
		require.False(t, more)
		require.Len(t, items, 1)
		require.Equal(t, in.ID, items[0].OccurrenceID)
		items, total, more, err = s.MediaOccurrences(ctx, "a", source, in.ID, 1)
		require.NoError(t, err)
		require.Equal(t, 1, total)
		require.False(t, more)
		require.Empty(t, items)
	}
}

func checkMediaOccurrenceRejectsChangedClaimsAndKeepsOtherPrincipalVisible(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	storetest.MustExec(t, s.DB, `INSERT INTO media_sources VALUES('source','supplied_media','','',$1,$2)`,
		strings.Repeat("a", 64), corestore.NowRFC3339())
	a := processingstore.MediaOccurrenceInput{ID: "occ-a", SourceID: "source", Principal: "a", Ref: "same", Revision: "1", MessageJSON: "{}"}
	b := processingstore.MediaOccurrenceInput{ID: "occ-b", SourceID: "source", Principal: "b", Ref: "same", Revision: "1", MessageJSON: "{}"}
	require.NoError(t, declareTestOccurrence(ctx, s, a))
	require.NoError(t, declareTestOccurrence(ctx, s, b))
	a.Filename = "changed.mp3"
	require.ErrorIs(t, declareTestOccurrence(ctx, s, a), processingstore.ErrMediaOccurrenceConflict)
	require.NoError(t, revokeTestOccurrence(ctx, s, "a", "occ-a"))
	var visible int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT visible FROM media_occurrences WHERE occurrence_id='occ-b'`).Scan(&visible))
	require.Equal(t, 1, visible)
}

func checkMediaOccurrenceConcurrentDeclarationCreatesOneRevision(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	storetest.MustExec(t, s.DB, `INSERT INTO media_sources VALUES('source','supplied_media','','',$1,$2)`,
		strings.Repeat("a", 64), corestore.NowRFC3339())
	in := processingstore.MediaOccurrenceInput{ID: "occ", SourceID: "source", Principal: "a", Ref: "r", Revision: "1", MessageJSON: "{}"}
	start := make(chan struct{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			<-start
			errs <- declareTestOccurrence(ctx, s, in)
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	var occurrences int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM media_occurrences`).Scan(&occurrences))
	require.Equal(t, 1, occurrences)
}

func checkPublishMediaSourceVersionBindsOnlyUnboundOccurrences(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	first := storetest.MustFile(t, s, s.RootID(), "first.mp3", storetest.FakeHash("a1"), 10, "audio/mpeg")
	second := storetest.MustFile(t, s, s.RootID(), "second.mp3", storetest.FakeHash("b2"), 20, "audio/mpeg")
	storetest.MustExec(t, s.DB, `INSERT INTO media_sources VALUES('source','supplied_media','','',$1,$2)`,
		strings.Repeat("a", 64), corestore.NowRFC3339())
	require.NoError(t, declareTestOccurrence(ctx, s, processingstore.MediaOccurrenceInput{
		ID: "unbound", SourceID: "source", Principal: "a", Ref: "r", Revision: "1", MessageJSON: "{}",
	}))
	require.NoError(t, s.PublishMediaSourceVersion(ctx, processingstore.MediaSourceVersionInput{
		ID: "version-1", SourceID: "source", Revision: 1, ContentVersionID: first.CurrentVersionID,
		CaptureJSON:          "{}",
		ExpectedHeadRevision: 0, BindOccurrenceIDs: []string{"unbound"},
	}))
	require.NoError(t, declareTestOccurrence(ctx, s, processingstore.MediaOccurrenceInput{
		ID: "bound", SourceID: "source", SourceVersionID: "version-1", Principal: "a", Ref: "r", Revision: "2", MessageJSON: "{}",
	}))
	err := s.PublishMediaSourceVersion(ctx, processingstore.MediaSourceVersionInput{
		ID: "version-2", SourceID: "source", Revision: 2, ContentVersionID: second.CurrentVersionID,
		CaptureJSON:          "{}",
		ExpectedHeadRevision: 1, BindOccurrenceIDs: []string{"bound"},
	})
	require.ErrorIs(t, err, processingstore.ErrMediaOccurrenceConflict)
	var boundVersion string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT source_version_id FROM media_occurrences WHERE occurrence_id='bound'`).Scan(&boundVersion))
	require.Equal(t, "version-1", boundVersion)
	var versions int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM media_source_versions`).Scan(&versions))
	require.Equal(t, 1, versions, "failed binding rolls back the new source version")
}

func TestPublishMediaSourceVersionRejectsNonObjectCaptureBeforeMutation(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	recording := storetest.MustFile(t, s, s.RootID(), "recording.mp3", storetest.FakeHash("a1"), 10, "audio/mpeg")
	storetest.MustExec(t, s.DB, `INSERT INTO media_sources VALUES('source','supplied_media','','',$1,$2)`,
		strings.Repeat("a", 64), corestore.NowRFC3339())

	err := s.PublishMediaSourceVersion(ctx, processingstore.MediaSourceVersionInput{
		ID: "version-1", SourceID: "source", Revision: 1,
		ContentVersionID: recording.CurrentVersionID,
		CaptureJSON:      "[]",
	})
	require.ErrorIs(t, err, processingstore.ErrMediaSourceConflict)
	var rows int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM media_source_versions`).Scan(&rows))
	require.Zero(t, rows)
	require.NoError(t, s.ExportMetadata(ctx, &bytes.Buffer{}))
}

func TestMediaOccurrenceMutationsRespectAuditedVaultGuard(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	storetest.MustExec(t, s.DB, `INSERT INTO media_sources VALUES('source','supplied_media','','',$1,$2)`,
		strings.Repeat("a", 64), corestore.NowRFC3339())
	storetest.SeedInitialAuditAuthority(t, s, s.RootID())
	err := declareTestOccurrence(t.Context(), s, processingstore.MediaOccurrenceInput{
		ID: "blocked", SourceID: "source", Principal: "a", Ref: "r", Revision: "1", MessageJSON: "{}",
	})
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
}

func declareTestOccurrence(ctx context.Context, s *store.Store, in processingstore.MediaOccurrenceInput) error {
	_, err := s.RecordMediaOccurrence(ctx, storetest.TestMediaOperation("declare_occurrence", in.Principal), in)
	return err
}

func revokeTestOccurrence(ctx context.Context, s *store.Store, principal, id string) error {
	var revision string
	_ = s.DB.QueryRowContext(ctx, `SELECT caller_revision FROM media_occurrences WHERE occurrence_id=$1`, id).Scan(&revision)
	_, err := s.RecordMediaOccurrenceRevocation(ctx, storetest.TestMediaOperation("revoke_occurrence", principal), id, revision)
	return err
}
