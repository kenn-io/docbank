package querystore_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/storetest"
)

// Losing the exact head, profile, or serving-generation join changes these
// independently constructed complete/partial/failed/unprocessed/empty counts.
func TestCollectionCoverageFiveStatesAndExactAuthority(t *testing.T) {
	t.Parallel()
	s, run, nodes, profile := storetest.CollectionCoverageFixture(t, 5)
	selection := photostore.CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint}
	storetest.CollectionCoveragePublish(t, s, nodes[0], profile, "complete")
	storetest.CollectionCoveragePublish(t, s, nodes[1], profile, "partial")
	storetest.CollectionCoverageFail(t, s, nodes[2], profile, false)
	storetest.CollectionCoveragePublish(t, s, nodes[4], profile, "none")
	storetest.AddCollectionMembership(t, s, run, nodes[0].ID, "duplicate fact", nil)
	got, err := s.CollectionQuality(t.Context(), run.ID(), selection, nil)
	require.NoError(t, err)
	require.Equal(t, int64(5), got.Collection.FileCount)
	require.Equal(t, querystore.CoverageCounts{Complete: 1, Partial: 1, Failed: 1, Unprocessed: 1, None: 1}, *got.Collection.Coverage.Counts)
	require.NotEmpty(t, got.Collection.Coverage.GenerationID)

	other := storetest.CatalogProcessingProfile(t, true)
	isolated, err := s.CollectionQuality(t.Context(), run.ID(), photostore.CoverageSelection{Configuration: "configured", ProfileFingerprint: other.Fingerprint}, nil)
	require.NoError(t, err)
	require.Equal(t, querystore.CoverageCounts{Unprocessed: 5}, *isolated.Collection.Coverage.Counts)
	storetest.MustReplace(t, s, nodes[0].ID, nodes[0].Revision, nodes[0].BlobHash, nodes[0].Size, nodes[0].MimeType)
	// Same bytes still create an exact new version; prior output cannot transfer.
	updated, err := s.CollectionQuality(t.Context(), run.ID(), selection, nil)
	require.NoError(t, err)
	require.Equal(t, querystore.CoverageCounts{Partial: 1, Failed: 1, Unprocessed: 2, None: 1}, *updated.Collection.Coverage.Counts)
}

func TestCollectionCoverageRetainsActivatedOutputAfterFailure(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"complete", "none", "empty_segments", "blank_segments", "degraded", "truncated", "partial_success"} {
		t.Run(state, func(t *testing.T) {
			s, run, nodes, profile := storetest.CollectionCoverageFixture(t, 1)
			storetest.CollectionCoveragePublish(t, s, nodes[0], profile, state)
			storetest.CollectionCoverageFail(t, s, nodes[0], profile, false)
			got, err := s.CollectionQuality(t.Context(), run.ID(), photostore.CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint}, nil)
			require.NoError(t, err)
			want := querystore.CoverageCounts{Complete: 1}
			if state == "none" || state == "empty_segments" || state == "blank_segments" {
				want = querystore.CoverageCounts{None: 1}
			}
			if state == "truncated" || state == "partial_success" {
				want = querystore.CoverageCounts{Partial: 1}
			}
			require.Equal(t, want, *got.Collection.Coverage.Counts)
		})
	}
}

func TestCollectionCoverageServingTextSkipsExtractionCache(t *testing.T) {
	t.Parallel()
	s, run, _, profile := storetest.CollectionCoverageFixture(t, 0)
	const content = "harbor notes"
	node, err := s.IngestFileExact(t.Context(), run, s.RootID(), "notes.txt", storetest.TestSHA256([]byte(content)), int64(len(content)), "text/plain", "notes.txt", "")
	require.NoError(t, err)
	require.NoError(t, s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{
		BlobHash: node.BlobHash, Extractor: processingstore.LegacyPlainTextExtractor, ExtractorVersion: processingstore.LegacyPlainTextExtractorVersion,
		Status: processingstore.ExtractionOK, Text: content,
	}))
	// Make SQLite raise an overflow if coverage reads the cached body.
	s.DB.SetMaxOpenConns(1)
	storetest.MustExec(t, s.DB, `CREATE TEMP VIEW extracted_text AS
		SELECT blob_hash, status, abs(-9223372036854775808) AS text FROM main.extracted_text`)
	got, err := s.CollectionQuality(t.Context(), run.ID(), photostore.CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint}, nil)
	require.NoError(t, err)
	require.NotEmpty(t, got.Collection.Coverage.GenerationID)
	require.Equal(t, querystore.CoverageCounts{Complete: 1}, *got.Collection.Coverage.Counts)
}

func TestCollectionCoverageFailedRunOnSearchableCSV(t *testing.T) {
	t.Parallel()
	s, run, _, profile := storetest.CollectionCoverageFixture(t, 0)
	const content = "port,count\nharbor,3\n"
	node, err := s.IngestFileExact(t.Context(), run, s.RootID(), "ports.csv", storetest.TestSHA256([]byte(content)), int64(len(content)), "text/csv", "ports.csv", "")
	require.NoError(t, err)
	require.NoError(t, s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{
		BlobHash: node.BlobHash, Extractor: processingstore.LegacyPlainTextExtractor, ExtractorVersion: processingstore.LegacyPlainTextExtractorVersion,
		Status: processingstore.ExtractionOK, Text: content,
	}))
	storetest.CollectionCoverageFail(t, s, node, profile, false)
	hits, _, err := s.SearchPage(t.Context(), "harbor", 10)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	got, err := s.CollectionQuality(t.Context(), run.ID(), photostore.CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint}, nil)
	require.NoError(t, err)
	require.Equal(t, querystore.CoverageCounts{Failed: 1}, *got.Collection.Coverage.Counts)
}

func TestCollectionCoverageNativeTextFollowsServingSearchPath(t *testing.T) {
	t.Parallel()
	s, run, nodes, profile := storetest.CollectionCoverageFixture(t, 1)
	native, err := s.IngestFileExact(t.Context(), run, s.RootID(), "native.txt", storetest.FakeHash("c9"), 19, "text/plain", "native.txt", "")
	require.NoError(t, err)
	require.NoError(t, s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{
		BlobHash: native.BlobHash, Extractor: "synthetic-native", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: "nativeuniqueterm",
	}))
	selection := photostore.CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint}
	before, err := s.CollectionQuality(t.Context(), run.ID(), selection, nil)
	require.NoError(t, err)
	require.Equal(t, querystore.CoverageCounts{Complete: 1, Unprocessed: 1}, *before.Collection.Coverage.Counts)
	hits, _, err := s.SearchPage(t.Context(), "nativeuniqueterm", 10)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	storetest.CollectionCoveragePublish(t, s, nodes[0], profile, "complete")
	after, err := s.CollectionQuality(t.Context(), run.ID(), selection, nil)
	require.NoError(t, err)
	require.Equal(t, querystore.CoverageCounts{Complete: 1, Unprocessed: 1}, *after.Collection.Coverage.Counts)
	hits, _, err = s.SearchPage(t.Context(), "nativeuniqueterm", 10)
	require.NoError(t, err)
	require.Empty(t, hits, "legacy native text stops serving after a rendition generation activates")
}

func TestCollectionCoverageOtherRenditionCannotSupplyNativeText(t *testing.T) {
	t.Parallel()
	s, run, _, profile := storetest.CollectionCoverageFixture(t, 0)
	const content = "harbor notes"
	original := storetest.MustFile(t, s, s.RootID(), "notes.txt", storetest.TestSHA256([]byte(content)), int64(len(content)), "text/plain")
	require.NoError(t, s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{
		BlobHash: original.BlobHash, Extractor: processingstore.LegacyPlainTextExtractor, ExtractorVersion: processingstore.LegacyPlainTextExtractorVersion,
		Status: processingstore.ExtractionOK, Text: content,
	}))

	// The copy shares the cached text, but its rendition isn't from the plain-text provider.
	duplicate, err := s.IngestFileExact(t.Context(), run, s.RootID(), "copy.txt", original.BlobHash, original.Size, original.MimeType, "copy.txt", "")
	require.NoError(t, err)
	storetest.CollectionCoveragePublish(t, s, duplicate, profile, "complete")
	other := storetest.CatalogProcessingProfile(t, true)
	got, err := s.CollectionQuality(t.Context(), run.ID(), photostore.CoverageSelection{Configuration: "configured", ProfileFingerprint: other.Fingerprint}, nil)
	require.NoError(t, err)
	require.Equal(t, querystore.CoverageCounts{Unprocessed: 1}, *got.Collection.Coverage.Counts)
}

func TestCollectionCoverageSelectionAndUnavailableStates(t *testing.T) {
	t.Parallel()
	s, run, _, profile := storetest.CollectionCoverageFixture(t, 1)
	for _, selection := range []photostore.CoverageSelection{{}, {Configuration: "unconfigured"}, {Configuration: "profile_required"}} {
		got, err := s.CollectionQuality(t.Context(), run.ID(), selection, nil)
		require.NoError(t, err)
		require.Nil(t, got.Collection.Coverage.Counts)
		require.NotEmpty(t, got.Collection.Coverage.Configuration)
	}
	got, err := s.CollectionQuality(t.Context(), run.ID(), photostore.CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint}, nil)
	require.NoError(t, err)
	require.Equal(t, querystore.CoverageCounts{Unprocessed: 1}, *got.Collection.Coverage.Counts, "valid policy need not have catalog rows yet")
	_, err = s.CollectionQuality(t.Context(), run.ID(), photostore.CoverageSelection{Configuration: "configured"}, nil)
	require.ErrorIs(t, err, photostore.ErrInvalidCoverageSelection)
}

func TestCollectionCoverageStagedAndMismatchedGenerationAreUnprocessed(t *testing.T) {
	t.Parallel()
	s, run, nodes, profile := storetest.CollectionCoverageFixture(t, 1)
	selection := photostore.CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint}
	build := storetest.CatalogRenditionBuild(s, profile)
	build.SourceSHA256 = nodes[0].BlobHash
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	_, err := s.StageLexicalGeneration(t.Context(), storetest.FakeHash("d1"))
	require.NoError(t, err)
	staged, err := s.CollectionQuality(t.Context(), run.ID(), selection, nil)
	require.NoError(t, err)
	require.Equal(t, querystore.CoverageCounts{Unprocessed: 1}, *staged.Collection.Coverage.Counts)
	require.Empty(t, staged.Collection.Coverage.GenerationID)
	require.NoError(t, storetest.PublishAttachmentForTest(t, s, processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: nodes[0].CurrentVersionID,
		BuildID: build.ID, Profile: profile, AttachedAt: corestore.NowRFC3339(),
	}))
	active, err := s.ActiveLexicalGeneration(t.Context())
	require.NoError(t, err)
	// Deliberately damage derivative membership; a read must neither repair it
	// nor count a retained catalog head outside the generation that serves search.
	storetest.MustExec(t, s.DB, `DELETE FROM rendition_lexical_stream_builds
		WHERE stream_id=(SELECT stream_id FROM rendition_lexical_generations WHERE generation_id=?)`, active.ID)
	mismatch, err := s.CollectionQuality(t.Context(), run.ID(), selection, nil)
	require.NoError(t, err)
	require.Equal(t, querystore.CoverageCounts{Unprocessed: 1}, *mismatch.Collection.Coverage.Counts)
	require.Equal(t, active.ID, mismatch.Collection.Coverage.GenerationID)
	hits, _, err := s.SearchPage(t.Context(), "Synthetic", 10)
	require.NoError(t, err)
	require.Empty(t, hits)
	var count int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_lexical_generation_builds WHERE generation_id=?`, active.ID).Scan(&count))
	require.Zero(t, count)
}

func TestCollectionCoverageBrokenGenerationIsNotMissingCollection(t *testing.T) {
	t.Parallel()
	s, run, nodes, profile := storetest.CollectionCoverageFixture(t, 1)
	storetest.CollectionCoveragePublish(t, s, nodes[0], profile, "complete")
	storetest.MustExec(t, s.DB, `DELETE FROM rendition_lexical_generation_manifests`)
	t.Run("browsing ignores processing catalog", func(t *testing.T) {
		_, _, err := s.Collections(t.Context(), 10, 0)
		require.NoError(t, err)
		_, err = s.CollectionByID(t.Context(), run.ID())
		require.NoError(t, err)
		_, err = s.CollectionMembers(t.Context(), run.ID(), 10, 0)
		require.NoError(t, err)
	})
	t.Run("unconfigured quality ignores processing catalog", func(t *testing.T) {
		got, err := s.CollectionQuality(t.Context(), run.ID(), photostore.CoverageSelection{}, nil)
		require.NoError(t, err)
		require.Nil(t, got.Collection.Coverage.Counts)
	})
	_, err := s.CollectionQuality(t.Context(), run.ID(), photostore.CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint}, nil)
	require.Error(t, err)
	require.NotErrorIs(t, err, corestore.ErrNotFound, "broken serving catalog must not become a missing-collection response")
}

func TestCollectionCoverageSupersessionMultiImportAndEmptyRetainedCollection(t *testing.T) {
	t.Parallel()
	s, first, nodes, profile := storetest.CollectionCoverageFixture(t, 1)
	selection := photostore.CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint}
	storetest.CollectionCoveragePublish(t, s, nodes[0], profile, "complete")
	second := storetest.MustIngestRun(t, s, "watch", "Another synthetic import")
	storetest.AddCollectionMembership(t, s, second, nodes[0].ID, "source.pdf", nil)
	for _, id := range []string{first.ID(), second.ID()} {
		got, err := s.CollectionQuality(t.Context(), id, selection, nil)
		require.NoError(t, err)
		require.Equal(t, querystore.CoverageCounts{Complete: 1}, *got.Collection.Coverage.Counts)
	}
	_, err := s.SetCollectionLabel(t.Context(), first.ID(), 1, new("Retained synthetic collection"))
	require.NoError(t, err)
	var prior string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT identity FROM provenance WHERE ingest_id=?`, first.ID()).Scan(&prior))
	storetest.AddCollectionMembership(t, s, second, nodes[0].ID, "corrected.pdf", &prior)
	got, err := s.CollectionQuality(t.Context(), first.ID(), selection, nil)
	require.NoError(t, err)
	require.Equal(t, int64(0), got.Collection.FileCount)
	require.Equal(t, querystore.CoverageCounts{}, *got.Collection.Coverage.Counts)
	quality, err := s.CollectionQuality(t.Context(), first.ID(), selection, nil)
	require.NoError(t, err)
	require.Equal(t, got, quality)
	for _, dimension := range quality.Dimensions {
		require.Empty(t, dimension.Values)
		require.Zero(t, dimension.Missing)
		require.Zero(t, dimension.Other)
	}
}

func TestCollectionCoverageOperatorRequired(t *testing.T) {
	t.Parallel()
	s, run, nodes, profile := storetest.CollectionCoverageFixture(t, 1)
	storetest.CollectionCoverageFail(t, s, nodes[0], profile, true)
	selection := photostore.CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint}
	got, err := s.CollectionQuality(t.Context(), run.ID(), selection, nil)
	require.NoError(t, err)
	require.Equal(t, querystore.CoverageCounts{Failed: 1}, *got.Collection.Coverage.Counts)
}

func TestCollectionCoverageLatestExactAttemptUsesWaiterAndJobTimes(t *testing.T) {
	t.Parallel()
	s, run, nodes, profile := storetest.CollectionCoverageFixture(t, 1)
	selection := photostore.CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint}
	first := storetest.RenditionJobTestRequest(nodes[0].CurrentVersionID, profile)
	first.ExecutionIdentity.Upload.SHA256 = nodes[0].BlobHash
	first.ExecutionIdentity.Authorization.SourceSHA256 = nodes[0].BlobHash
	oldJob, _ := storetest.QueueRendition(t, s, first)
	at := time.Now().UTC().Add(time.Second)
	claim, err := s.ClaimRenditionJob(t.Context(), oldJob.ID, "first-worker", at, time.Minute, nil)
	require.NoError(t, err)
	require.NoError(t, s.MarkRenditionJobFailed(t.Context(), claim, processingstore.RenditionFailureTerminal, at.Add(time.Second)))
	second := first
	second.CapturedArtifactPolicy = []byte(strings.Replace(string(first.CapturedArtifactPolicy), `"max_count":1,"min_count":0`, `"max_count":2,"min_count":0`, 1))
	newJob, newWaiter := storetest.MustEnqueueRendition(t, s, second)
	require.NotEqual(t, oldJob.ID, newJob.ID)
	// Only mutable attempt timestamps are controlled; jobs and exact waiters
	// were created by their catalog APIs. New waiter activity beats old failure.
	storetest.MustExec(t, s.DB, `UPDATE rendition_jobs SET updated_at='2026-01-01T00:00:00.000000000Z'`)
	storetest.MustExec(t, s.DB, `UPDATE rendition_job_waiters SET updated_at='2026-01-01T00:00:00.000000000Z'`)
	storetest.MustExec(t, s.DB, `UPDATE rendition_job_waiters SET updated_at='2026-01-02T00:00:00.000000000Z' WHERE waiter_id=?`, newWaiter.ID)
	got, err := s.CollectionQuality(t.Context(), run.ID(), selection, nil)
	require.NoError(t, err)
	require.Equal(t, querystore.CoverageCounts{Unprocessed: 1}, *got.Collection.Coverage.Counts)
	// A later job transition also counts even if its waiter timestamp is older.
	storetest.MustExec(t, s.DB, `UPDATE rendition_jobs SET updated_at='2026-01-03T00:00:00.000000000Z' WHERE job_id=?`, oldJob.ID)
	got, err = s.CollectionQuality(t.Context(), run.ID(), selection, nil)
	require.NoError(t, err)
	require.Equal(t, querystore.CoverageCounts{Failed: 1}, *got.Collection.Coverage.Counts)
	// Rejection is waiter-local and outranks a queued job for that exact waiter.
	storetest.MustExec(t, s.DB, `UPDATE rendition_job_waiters SET state='rejected', updated_at='2026-01-04T00:00:00.000000000Z' WHERE waiter_id=?`, newWaiter.ID)
	got, err = s.CollectionQuality(t.Context(), run.ID(), selection, nil)
	require.NoError(t, err)
	require.Equal(t, querystore.CoverageCounts{Failed: 1}, *got.Collection.Coverage.Counts)
}
