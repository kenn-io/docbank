package ingest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/pgstoretest"
	"go.kenn.io/docbank/internal/store"
)

func postgresIngesterFixture(t *testing.T, options blob.Options) *Ingester {
	t.Helper()
	return postgresStagingFixture(t, options).Ingester
}

func postgresStagingFixture(t *testing.T, options blob.Options) ingesterTestFixture {
	t.Helper()
	_, cfg, connection := pgstoretest.NewDatabase(t)
	dir := t.TempDir()
	s, err := store.OpenPostgres(t.Context(), connection, cfg, dir)
	require.NoError(t, err)
	fixture := ingesterFixtureWithStore(t, s, dir, options)
	fixture.postgres = true
	return fixture
}

func TestFilesystemImportPostgres(t *testing.T) {
	t.Parallel()
	for _, scenario := range []struct {
		name  string
		check func(*testing.T, ingesterFixtureFactory)
	}{
		{"AddSingleFile", checkAddSingleFile},
		{"AddDirectoryPreservesStructure", checkAddDirectoryPreservesStructure},
		{"AddRerunConverges", checkAddRerunConverges},
		{"AddReplaceVersionsDestinationWithoutSuffix", checkAddReplaceVersionsDestinationWithoutSuffix},
		{"AddWithoutReplaceStillSuffixesChangedContent", checkAddWithoutReplaceStillSuffixesChangedContent},
		{"AddReplaceSkipsUnchangedBytesAndStoredMIME", checkAddReplaceSkipsUnchangedBytesAndStoredMIME},
		{"AddDirectoryTrailingSlash", checkAddDirectoryTrailingSlash},
		{"AddPathsHonorsPreflightExclusions", checkAddPathsHonorsPreflightExclusions},
		{"AddContinuesPastDirCollision", checkAddContinuesPastDirCollision},
		{"AddMissingSourceIsReportedNotFatal", checkAddMissingSourceIsReportedNotFatal},
		{"AddTreeStaleDestinationIsNotResurrected", checkAddTreeStaleDestinationIsNotResurrected},
		{"AddTreeStaleDestinationDefaultSelectionDoesNotResurrect", checkAddTreeStaleDestinationDefaultSelectionDoesNotResurrect},
		{"AddRecordsCompressedLooseAuthority", checkAddRecordsCompressedLooseAuthority},
		{"PackedDuplicateIngestRemovesLooseCopy", checkPackedDuplicateIngestRemovesLooseCopy},
		{"RerunRestagesMissingHeldContent", checkRerunRestagesMissingHeldContent},
		{"RerunImportsSameSizeEditWithRestoredModTime", checkRerunImportsSameSizeEditWithRestoredModTime},
		{"RerunDoesNotStageHeldContent", func(t *testing.T, _ ingesterFixtureFactory) {
			t.Helper()
			checkRerunDoesNotStageHeldContent(t, postgresStagingFixture)
		}},
		{"RerunDoesNotStageCollisionOrRenamedFile", func(t *testing.T, _ ingesterFixtureFactory) {
			t.Helper()
			checkRerunDoesNotStageCollisionOrRenamedFile(t, postgresStagingFixture)
		}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			scenario.check(t, postgresIngesterFixture)
		})
	}
}

func TestPhotoFilesystemImportPostgres(t *testing.T) {
	t.Parallel()
	for _, scenario := range []struct {
		name  string
		check func(*testing.T, ingesterFixtureFactory)
	}{
		{"PhotoImportAmbiguity", checkPhotoImportAmbiguity},
		{"PhotoImportLateJPEGJoinsEarlierRAW", checkPhotoImportLateJPEGJoinsEarlierRAW},
		{"PhotoImportSkipsGroupChangedAfterScan", checkPhotoImportSkipsGroupChangedAfterScan},
		{"PhotoImportAuditedVaultDoesNotCreateDestination", checkPhotoImportAuditedVaultDoesNotCreateDestination},
		{"PhotoImportRunnerHonorsCancelAfterLastGroup", checkPhotoImportRunnerHonorsCancelAfterLastGroup},
		{"PhotoImportRunnerCancelsAndResumes", checkPhotoImportRunnerCancelsAndResumes},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			scenario.check(t, postgresIngesterFixture)
		})
	}
}
