package productionstore_test

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestPackagePreflightReadExpiresBeforeCleanup(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := storetest.New(t)
		record := putPreflight(t, s, hoursFromNow(t, 0), hoursFromNow(t, 24))
		time.Sleep(24*time.Hour - time.Nanosecond)
		_, err := s.PackagePreflight(t.Context(), record.Owner, record.PreflightID)
		require.NoError(t, err)
		time.Sleep(time.Nanosecond)
		_, err = s.PackagePreflight(t.Context(), record.Owner, record.PreflightID)
		require.ErrorIs(t, err, corestore.ErrNotFound)
		var retained int
		require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM package_preflights WHERE preflight_id=?`, record.PreflightID).Scan(&retained))
		require.Equal(t, 1, retained, "expiry must be enforced before cleanup deletes the row")
	})
}

func checkExpiredPreflightsAreSweptAndUnexpiredOnesSurvive(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	fresh := putPreflight(t, s, hoursFromNow(t, 0), hoursFromNow(t, 24))
	stale := putPreflight(t, s, hoursFromNow(t, -48), hoursFromNow(t, -24))
	removed, err := s.ExpirePackagePreflights(t.Context(), hoursFromNow(t, 0))
	require.NoError(t, err)
	assert.Equal(t, int64(1), removed)
	_, err = s.PackagePreflight(t.Context(), stale.Owner, stale.PreflightID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, err = s.PackagePreflight(t.Context(), fresh.Owner, fresh.PreflightID)
	require.NoError(t, err)
}

func checkPackagePreflightOwnerBlockingAndExpiry(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	record := productionstore.PackagePreflightRecord{
		PreflightID: mustPackagePreflightID(t), Owner: "synthetic", SourceKind: "root", SourceRef: "synthetic-root",
		ProfileSHA256: strings.Repeat("a", 64), MappingSHA256: strings.Repeat("b", 64),
		ManifestSHA256: strings.Repeat("c", 64), ManifestBlobSHA256: strings.Repeat("c", 64),
		CanonicalJSON: []byte("{}"), DiagnosticsJSON: []byte("[]"), Blocking: true,
		CreatedAt: hoursFromNow(t, 0), ExpiresAt: hoursFromNow(t, 24),
	}
	stored, err := s.PutPackagePreflight(t.Context(), record)
	require.NoError(t, err)
	read, err := s.PackagePreflight(t.Context(), record.Owner, record.PreflightID)
	require.NoError(t, err)
	require.Equal(t, stored, read)
	require.True(t, read.Blocking)
	_, err = s.PackagePreflight(t.Context(), "other-owner", record.PreflightID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	record.PreflightID = mustPackagePreflightID(t)
	record.CreatedAt, record.ExpiresAt = hoursFromNow(t, -24), hoursFromNow(t, -1)
	_, err = s.PutPackagePreflight(t.Context(), record)
	require.NoError(t, err)
	_, err = s.PackagePreflight(t.Context(), record.Owner, record.PreflightID)
	require.ErrorIs(t, err, corestore.ErrNotFound, "reads enforce expiry before the sweep runs")
	var retained int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM package_preflights WHERE preflight_id=$1`, record.PreflightID).Scan(&retained))
	require.Equal(t, 1, retained)
}

func TestPackagePreflightBlobStagingIsAGCHold(t *testing.T) {
	t.Parallel()
	want := map[string]bool{"manifest_blob_sha256": false, "diagnostics_blob_sha256": false}
	for _, reference := range corestore.BlobGCHolds {
		if reference.Table == "package_preflights" {
			want[reference.Column] = true
		}
	}
	assert.Equal(t, map[string]bool{"manifest_blob_sha256": true, "diagnostics_blob_sha256": true}, want)
}

func TestPackagePreflightRequiresExactManifestBlobIdentity(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	record := productionstore.PackagePreflightRecord{
		PreflightID: mustPackagePreflightID(t), Owner: "synthetic", SourceKind: "root", SourceRef: "synthetic-root",
		ProfileSHA256: strings.Repeat("a", 64), MappingSHA256: strings.Repeat("b", 64),
		ManifestSHA256: strings.Repeat("c", 64), ManifestBlobSHA256: strings.Repeat("d", 64),
		CanonicalJSON: []byte("{}"), DiagnosticsJSON: []byte("[]"),
	}
	_, err := s.PutPackagePreflight(t.Context(), record)
	require.ErrorContains(t, err, "manifest blob must match")
}

func putPreflight(t *testing.T, s *store.Store, createdAt, expiresAt string) productionstore.PackagePreflightRecord {
	t.Helper()
	id := mustPackagePreflightID(t)
	record := productionstore.PackagePreflightRecord{
		PreflightID: id, Owner: "synthetic", SourceKind: "root", SourceRef: "root-" + id,
		ProfileSHA256: strings.Repeat("a", 64), MappingSHA256: strings.Repeat("b", 64),
		ManifestSHA256: strings.Repeat("c", 64), ManifestBlobSHA256: strings.Repeat("c", 64),
		CanonicalJSON: []byte("{}"), DiagnosticsJSON: []byte("[]"),
		CreatedAt: createdAt, ExpiresAt: expiresAt,
	}
	stored, err := s.PutPackagePreflight(t.Context(), record)
	require.NoError(t, err)
	return stored
}

func hoursFromNow(t *testing.T, delta int) string {
	t.Helper()
	return time.Now().UTC().Add(time.Duration(delta) * time.Hour).Format(corestore.TimestampLayout)
}

func mustPackagePreflightID(t *testing.T) string {
	t.Helper()
	id, err := corestore.NewUUIDv4()
	require.NoError(t, err)
	return id
}
