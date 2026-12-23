//go:build screenshots

package store

import (
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/recordtime"
	"go.kenn.io/docbank/report"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScreenshotIDs(t *testing.T) {
	a, b := fixtureIDs("vault", ""), fixtureIDs("vault", "")
	first := a("photo")
	require.NoError(t, validateUUIDv4(first))
	assert.Equal(t, first, b("photo"))
	assert.NotEqual(t, first, a("tag"))
	second := a("photo")
	assert.NotEqual(t, first, second)
	assert.Equal(t, second, b("photo"))
	assert.NotEqual(t, first, fixtureIDs("other", "")("photo"))
}

// A daemon restarted in the same capture run continues its vault's sequence
// rather than reusing identifiers the vault already holds.
func TestScreenshotIDsContinueAfterRestart(t *testing.T) {
	state := filepath.Join(t.TempDir(), "ids.json")
	reference := fixtureIDs("vault", "")
	want := []string{reference("import"), reference("import"), reference("import")}
	first := fixtureIDs("vault", state)
	assert.Equal(t, want[:2], []string{first("import"), first("import")})
	restarted := fixtureIDs("vault", state)
	assert.Equal(t, want[2], restarted("import"))
}

func TestScreenshotIDStateIsPerVaultAndSeed(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("DOCBANK_HOME", "")
	assert.Empty(t, fixtureIDState("daemon"))
	t.Setenv("DOCBANK_HOME", "/vaults/one")
	one := fixtureIDState("daemon")
	assert.NotEqual(t, one, fixtureIDState("photo"))
	t.Setenv("DOCBANK_HOME", "/vaults/two")
	assert.NotEqual(t, one, fixtureIDState("daemon"))
}

func TestScreenshotSeed(t *testing.T) {
	t.Cleanup(configureScreenshotIDs)
	t.Setenv("DOCBANK_FIXED_EPOCH", "2026-01-15T10:00:00Z")
	t.Setenv("DOCBANK_SCREENSHOT_SEED", "example")
	configureScreenshotIDs()
	first, err := newDisplayUUID("photo")
	require.NoError(t, err)
	s := newTestStore(t)
	dir, err := s.Mkdir(t.Context(), s.rootID, "proof")
	require.NoError(t, err)
	assert.Equal(t, "2026-01-15T10:00:00.000000000Z", dir.ModifiedAt)
	budget := report.NewBudget(8 << 20)
	defer func() { _ = budget.Close() }()
	observe := func() time.Time {
		frame, err := s.MaterializeTermReportFrame(t.Context(), termFrameRequest(), report.CoverageSelection{Configuration: "unconfigured"}, budget, budget)
		require.NoError(t, err)
		return frame.ObservedAt
	}
	earlier, later := observe(), observe()
	assert.True(t, earlier.Before(later))
	configureScreenshotIDs()
	assert.Equal(t, earlier, observe())
	assert.Equal(t, later, observe())
	again, err := newDisplayUUID("photo")
	require.NoError(t, err)
	assert.Equal(t, first, again)
	t.Setenv("DOCBANK_SCREENSHOT_SEED", "")
	configureScreenshotIDs()
	ordinary, err := newDisplayUUID("photo")
	require.NoError(t, err)
	assert.NotEqual(t, first, ordinary)
}

func TestScreenshotExportAfterLongSetup(t *testing.T) {
	t.Cleanup(configureScreenshotIDs)
	t.Setenv(recordtime.FixedEpochEnv, "2026-01-15T10:00:00Z")
	t.Setenv("DOCBANK_SCREENSHOT_START", "")
	t.Setenv("DOCBANK_SCREENSHOT_SEED", "example")
	configureScreenshotIDs()
	synctest.Test(t, func(t *testing.T) {
		epoch, err := recordtime.StartFixedEpochFromEnv()
		require.NoError(t, err)
		defer recordtime.Start(time.Time{})
		ctx := t.Context()
		s := newTestStore(t)
		n, err := s.CreateFile(ctx, s.RootID(), "sample.txt", fakeHash("a1"), 1, "text/plain")
		require.NoError(t, err)
		members := []bundle.Member{{NodeID: n.ID, VersionID: n.CurrentVersionID, SHA256: n.BlobHash, Size: n.Size}}
		time.Sleep(11 * time.Minute)
		source, err := s.CreateExportSource(ctx, "owner", bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "upload", Total: 1, MemberHash: ExportMemberHash(members)}, nil)
		require.NoError(t, err)
		assert.Equal(t, exportTime(Now().Add(10*time.Minute)), source.ExpiresAt)
		require.NoError(t, s.PutExportChunk(ctx, "owner", source.ID, 0, members))
		time.Sleep(time.Minute)
		sealed, err := s.SealExportSource(ctx, "owner", source.ID)
		require.NoError(t, err)
		assert.Equal(t, exportTime(Now().Add(10*time.Minute)), sealed.ExpiresAt)
		plan, err := s.CreateExportPlan(ctx, "owner", bundle.PlanRequest{OperationID: uuid.New().String(), SourceID: source.ID, MemberHash: sealed.MemberHash, Roles: []bundle.RolePolicy{{Role: "original"}}})
		require.NoError(t, err)
		assert.Equal(t, exportTime(Now().Add(10*time.Minute)), plan.ExpiresAt)
		_, err = s.QueueExportJob(ctx, "owner", bundle.JobRequest{OperationID: uuid.New().String(), PlanID: plan.ID, Fingerprint: plan.Fingerprint})
		require.NoError(t, err)
		claim, err := s.ClaimExportJob(ctx)
		require.NoError(t, err)
		archive, err := s.ExportPlanForClaim(ctx, claim)
		require.NoError(t, err)
		assert.Equal(t, "synthetic", archive.Toolchain)
		assert.Equal(t, exportTime(epoch), archive.CreatedAt)
		assert.Equal(t, exportTime(epoch), archive.Source.CreatedAt)
		digest, err := bundle.Fingerprint(archive, func(visit func(bundle.Document) error) error { return s.WalkExportDocuments(ctx, plan.ID, visit) })
		require.NoError(t, err)
		assert.Equal(t, plan.Fingerprint, digest)
	})
}

func TestScreenshotReportExpiryPinsDisplayWithoutShorteningTTL(t *testing.T) {
	t.Cleanup(configureScreenshotIDs)
	t.Setenv(recordtime.FixedEpochEnv, "2026-01-15T10:00:00Z")
	t.Setenv("DOCBANK_SCREENSHOT_START", "")
	t.Setenv("DOCBANK_SCREENSHOT_SEED", "example")
	configureScreenshotIDs()
	synctest.Test(t, func(t *testing.T) {
		epoch, err := recordtime.StartFixedEpochFromEnv()
		require.NoError(t, err)
		defer recordtime.Start(time.Time{})
		budget := report.NewBudget(16 << 20)
		defer func() { _ = budget.Close() }()
		cache := NewReportCache(nil, budget)
		defer cache.InvalidateAll()
		reads := 0
		service := cacheFixture(reportObservationTime(), &reads)
		time.Sleep(5 * time.Minute)
		summary, err := cache.Create(t.Context(), "owner", service, testRequest())
		require.NoError(t, err)
		assert.Equal(t, epoch.Add(30*time.Minute), summary.ExpiresAt)
		time.Sleep(26 * time.Minute)
		stillLive, err := cache.Summary("owner", summary.ID)
		require.NoError(t, err)
		assert.Equal(t, epoch.Add(30*time.Minute), stillLive.ExpiresAt)
		time.Sleep(5 * time.Minute)
		_, err = cache.Summary("owner", summary.ID)
		assert.ErrorIs(t, err, ErrReportUnavailable)
	})
}

func TestScreenshotCatalogEntitiesRepeatAcrossClockAdvance(t *testing.T) {
	t.Cleanup(configureScreenshotIDs)
	t.Setenv(recordtime.FixedEpochEnv, "2026-01-15T10:00:00Z")
	t.Setenv("DOCBANK_SCREENSHOT_START", "")
	t.Setenv("DOCBANK_SCREENSHOT_SEED", "example")
	synctest.Test(t, func(t *testing.T) {
		_, err := recordtime.StartFixedEpochFromEnv()
		require.NoError(t, err)
		defer recordtime.Start(time.Time{})
		capture := func(wait time.Duration) (SavedQuery, PhotoSet, Node) {
			configureScreenshotIDs()
			time.Sleep(wait)
			s := newTestStore(t)
			ctx := t.Context()
			saved, err := s.CreateSavedQuery(ctx, "Review", "", SavedQueryKindQuery, []byte(`{"v":1,"text":"alpha","syntax":"simple","mode":"lexical"}`))
			require.NoError(t, err)
			album, err := s.CreatePhotoSet(ctx, "Walks")
			require.NoError(t, err)
			file, err := s.CreateFile(ctx, s.RootID(), "note.txt", fakeHash("b2"), 1, "text/plain")
			require.NoError(t, err)
			trashed, _, err := s.Trash(ctx, file.ID, file.Revision)
			require.NoError(t, err)
			return saved, album, trashed
		}
		firstQuery, firstAlbum, firstTrashed := capture(0)
		secondQuery, secondAlbum, secondTrashed := capture(2 * time.Minute)
		assert.Equal(t, firstQuery.ID, secondQuery.ID)
		assert.Equal(t, "2026-01-15T10:00:00.000000000Z", firstQuery.CreatedAt)
		assert.Equal(t, firstQuery.CreatedAt, secondQuery.CreatedAt)
		assert.Equal(t, firstAlbum.ID, secondAlbum.ID)
		assert.Equal(t, firstAlbum.CreatedAt, secondAlbum.CreatedAt)
		assert.Equal(t, firstTrashed.TrashedAt, secondTrashed.TrashedAt)
	})
}
