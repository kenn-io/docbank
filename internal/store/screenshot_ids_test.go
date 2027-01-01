//go:build screenshots

package store_test

import (
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/recordtime"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/report"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScreenshotIDs(t *testing.T) {
	a, b := store.FixtureIDs("vault", ""), store.FixtureIDs("vault", "")
	first := a("photo")
	require.NoError(t, corestore.ValidateUUIDv4(first))
	assert.Equal(t, first, b("photo"))
	assert.NotEqual(t, first, a("tag"))
	second := a("photo")
	assert.NotEqual(t, first, second)
	assert.Equal(t, second, b("photo"))
	assert.NotEqual(t, first, store.FixtureIDs("other", "")("photo"))
}

// A daemon restarted in the same capture run continues its vault's sequence
// rather than reusing identifiers the vault already holds.
func TestScreenshotIDsContinueAfterRestart(t *testing.T) {
	state := filepath.Join(t.TempDir(), "ids.json")
	reference := store.FixtureIDs("vault", "")
	want := []string{reference("import"), reference("import"), reference("import")}
	first := store.FixtureIDs("vault", state)
	assert.Equal(t, want[:2], []string{first("import"), first("import")})
	restarted := store.FixtureIDs("vault", state)
	assert.Equal(t, want[2], restarted("import"))
}

func TestScreenshotIDStateIsPerVaultAndSeed(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("DOCBANK_HOME", "")
	assert.Empty(t, store.FixtureIDState("daemon"))
	t.Setenv("DOCBANK_HOME", "/vaults/one")
	one := store.FixtureIDState("daemon")
	assert.NotEqual(t, one, store.FixtureIDState("photo"))
	t.Setenv("DOCBANK_HOME", "/vaults/two")
	assert.NotEqual(t, one, store.FixtureIDState("daemon"))
}

func TestScreenshotSeed(t *testing.T) {
	t.Cleanup(store.ConfigureScreenshotIDs)
	t.Setenv("DOCBANK_FIXED_EPOCH", "2026-01-15T10:00:00Z")
	t.Setenv("DOCBANK_SCREENSHOT_SEED", "example")
	store.ConfigureScreenshotIDs()
	first, err := corestore.NewDisplayUUID("photo")
	require.NoError(t, err)
	s := storetest.New(t)
	dir := storetest.MustDir(t, s, s.Root, "proof")
	assert.Equal(t, "2026-01-15T10:00:00.000000000Z", dir.ModifiedAt)
	budget := report.NewBudget(8 << 20)
	defer func() { _ = budget.Close() }()
	observe := func() time.Time {
		frame, err := s.MaterializeTermReportFrame(t.Context(), storetest.TermFrameRequest(), report.CoverageSelection{Configuration: "unconfigured"}, budget, budget)
		require.NoError(t, err)
		return frame.ObservedAt
	}
	earlier, later := observe(), observe()
	assert.True(t, earlier.Before(later))
	store.ConfigureScreenshotIDs()
	assert.Equal(t, earlier, observe())
	assert.Equal(t, later, observe())
	again, err := corestore.NewDisplayUUID("photo")
	require.NoError(t, err)
	assert.Equal(t, first, again)
	t.Setenv("DOCBANK_SCREENSHOT_SEED", "")
	store.ConfigureScreenshotIDs()
	ordinary, err := corestore.NewDisplayUUID("photo")
	require.NoError(t, err)
	assert.NotEqual(t, first, ordinary)
}

func TestScreenshotExportAfterLongSetup(t *testing.T) {
	t.Cleanup(store.ConfigureScreenshotIDs)
	t.Setenv(recordtime.FixedEpochEnv, "2026-01-15T10:00:00Z")
	t.Setenv("DOCBANK_SCREENSHOT_START", "")
	t.Setenv("DOCBANK_SCREENSHOT_SEED", "example")
	store.ConfigureScreenshotIDs()
	synctest.Test(t, func(t *testing.T) {
		epoch, err := recordtime.StartFixedEpochFromEnv()
		require.NoError(t, err)
		defer recordtime.Start(time.Time{})
		ctx := t.Context()
		s := storetest.New(t)
		n := storetest.MustFile(t, s, s.RootID(), "sample.txt", storetest.FakeHash("a1"), 1, "text/plain")
		members := []bundle.Member{{NodeID: n.ID, VersionID: n.CurrentVersionID, SHA256: n.BlobHash, Size: n.Size}}
		time.Sleep(11 * time.Minute)
		source, err := s.CreateExportSource(ctx, "owner", bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "upload", Total: 1, MemberHash: productionstore.ExportMemberHash(members)}, nil)
		require.NoError(t, err)
		assert.Equal(t, productionstore.ExportTime(corestore.Now().Add(10*time.Minute)), source.ExpiresAt)
		require.NoError(t, s.PutExportChunk(ctx, "owner", source.ID, 0, members))
		time.Sleep(time.Minute)
		sealed, err := s.SealExportSource(ctx, "owner", source.ID)
		require.NoError(t, err)
		assert.Equal(t, productionstore.ExportTime(corestore.Now().Add(10*time.Minute)), sealed.ExpiresAt)
		plan, err := s.CreateExportPlan(ctx, "owner", bundle.PlanRequest{OperationID: uuid.New().String(), SourceID: source.ID, MemberHash: sealed.MemberHash, Roles: []bundle.RolePolicy{{Role: "original"}}})
		require.NoError(t, err)
		assert.Equal(t, productionstore.ExportTime(corestore.Now().Add(10*time.Minute)), plan.ExpiresAt)
		_, err = s.QueueExportJob(ctx, "owner", bundle.JobRequest{OperationID: uuid.New().String(), PlanID: plan.ID, Fingerprint: plan.Fingerprint})
		require.NoError(t, err)
		claim, err := s.ClaimExportJob(ctx)
		require.NoError(t, err)
		archive, err := s.ExportPlanForClaim(ctx, claim)
		require.NoError(t, err)
		assert.Equal(t, productionstore.ExportTime(epoch), archive.CreatedAt)
		assert.Equal(t, productionstore.ExportTime(epoch), archive.Source.CreatedAt)
		digest, err := bundle.Fingerprint(archive, func(visit func(bundle.Document) error) error { return s.WalkExportDocuments(ctx, plan.ID, visit) })
		require.NoError(t, err)
		assert.Equal(t, plan.Fingerprint, digest)
	})
}
