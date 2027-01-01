package querystore_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkSearchTextCoverage(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, _, pdfs, profile := storetest.CollectionCoverageFixtureWithStore(t, open(t), 1)
	storetest.MustFile(t, s, s.RootID(), "untyped", storetest.TestSHA256([]byte("untyped")), 7, "")
	storetest.MustFile(t, s, s.RootID(), "message.eml", storetest.TestSHA256([]byte("email")), 5, "message/rfc822")
	text := storetest.MustFile(t, s, s.RootID(), "notes.txt", storetest.TestSHA256([]byte("notes")), 5, "text/plain")
	require.NoError(t, s.DeferTextExtraction(t.Context(), text.BlobHash, time.Now().Add(time.Hour)))
	got, err := s.SearchTextCoverage(t.Context(), querystore.SearchOptions{}, "", "", "", nil, nil, nil)
	require.NoError(t, err)
	require.Equal(t, querystore.SearchTextCoverage{NoText: 1, Families: []string{"pdf"}, Pending: 1}, got)
	emptyDir := storetest.MustDir(t, s, s.RootID(), "empty")
	outside, err := s.SearchTextCoverage(t.Context(), querystore.SearchOptions{UnderNodeID: emptyDir.ID}, "", "", "", nil, nil, nil)
	require.NoError(t, err)
	require.Equal(t, querystore.SearchTextCoverage{Families: []string{}}, outside)
	// Shared bytes are two files, while the worker's queue contains one blob.
	duplicate := storetest.MustFile(t, s, s.RootID(), "copy.txt", text.BlobHash, 5, "text/plain")
	got, err = s.SearchTextCoverage(t.Context(), querystore.SearchOptions{MIMEType: "text/plain"}, "", "", "", nil, nil, nil)
	require.NoError(t, err)
	require.Equal(t, 2, got.Pending)
	storetest.MustTrash(t, s, duplicate.ID, duplicate.Revision)
	storetest.CollectionCoveragePublish(t, s, pdfs[0], profile, "complete")
	got, err = s.SearchTextCoverage(t.Context(), querystore.SearchOptions{}, "", "", "", nil, nil, nil)
	require.NoError(t, err)
	require.Equal(t, querystore.SearchTextCoverage{Families: []string{}, Pending: 1}, got)
	require.NoError(t, s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{BlobHash: text.BlobHash,
		Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: "lease renewal"}))
	got, err = s.SearchTextCoverage(t.Context(), querystore.SearchOptions{}, "", "", "", nil, nil, nil)
	require.NoError(t, err)
	require.Equal(t, querystore.SearchTextCoverage{Families: []string{}}, got)
	// An exact replacement does not inherit its old rendition.
	storetest.MustReplace(t, s, pdfs[0].ID, pdfs[0].Revision, pdfs[0].BlobHash, pdfs[0].Size, pdfs[0].MimeType)
	got, err = s.SearchTextCoverage(t.Context(), querystore.SearchOptions{MIMEType: "application/pdf"}, "", "", "", nil, nil, nil)
	require.NoError(t, err)
	require.Equal(t, querystore.SearchTextCoverage{NoText: 1, Families: []string{"pdf"}}, got)
	storetest.MustFile(t, s, s.RootID(), "slides.pptx", storetest.TestSHA256([]byte("slides")), 6, "application/vnd.openxmlformats-officedocument.presentationml.presentation")
	storetest.MustFile(t, s, s.RootID(), "photo.png", storetest.TestSHA256([]byte("photo")), 5, "image/png")
	failed := storetest.MustFile(t, s, s.RootID(), "invalid.txt", storetest.TestSHA256([]byte("invalid")), 7, "text/plain")
	require.NoError(t, s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{BlobHash: failed.BlobHash, Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionFailed, Error: "invalid UTF-8"}))
	large := storetest.MustFile(t, s, s.RootID(), "large.log", storetest.TestSHA256([]byte("large")), processingstore.MaxExtractTextBytes/2, "text/plain")
	require.NoError(t, s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{BlobHash: large.BlobHash, Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionFailed, Error: querystore.TextLimitFailure}))
	got, err = s.SearchTextCoverage(t.Context(), querystore.SearchOptions{}, "", "", "", nil, nil, nil)
	require.NoError(t, err)
	require.Equal(t, querystore.SearchTextCoverage{NoText: 2, Families: []string{"pdf", "office"}, TextTooLarge: 1, TextUnreadable: 1}, got)
	t.Run("blank_text_is_not_serving", func(t *testing.T) {
		t.Parallel()
		s, _, pdfs, profile := storetest.CollectionCoverageFixtureWithStore(t, open(t), 1)
		storetest.CollectionCoveragePublish(t, s, pdfs[0], profile, "blank_segments")
		got, err := s.SearchTextCoverage(t.Context(), querystore.SearchOptions{}, profile.Fingerprint, "", "", nil, nil, nil)
		require.NoError(t, err)
		require.Equal(t, querystore.SearchTextCoverage{NoText: 1, Families: []string{"pdf"}}, got)
	})
	t.Run("unqueued pending", func(t *testing.T) {
		t.Parallel()
		s, _, pdfs, profile := storetest.CollectionCoverageFixtureWithStore(t, open(t), 2)
		skipped := ""
		unqueued := func(version string, size int64) bool {
			require.Equal(t, pdfs[0].Size, size)
			return version != skipped
		}
		coverage, err := s.SearchTextCoverage(t.Context(), querystore.SearchOptions{}, profile.Fingerprint, "", "", nil, unqueued, nil)
		require.NoError(t, err)
		require.Equal(t, 2, coverage.Pending)
		skipped = pdfs[0].CurrentVersionID
		coverage, err = s.SearchTextCoverage(t.Context(), querystore.SearchOptions{}, profile.Fingerprint, "", "", nil, unqueued, nil)
		require.NoError(t, err)
		require.Equal(t, 1, coverage.Pending)
		require.Equal(t, 1, coverage.NoText)
	})
	t.Run("scanned reader backlog", func(t *testing.T) {
		t.Parallel()
		s, _, pdfs, profile := storetest.CollectionCoverageFixtureWithStore(t, open(t), 1)
		storetest.CollectionCoveragePublish(t, s, pdfs[0], profile, "candidate_empty")
		noText := func(context.Context, string) ([]int, error) { return []int{1}, nil }
		for _, tc := range []struct {
			name              string
			queueable         bool
			pending, scanPDFs int
		}{{"not queued yet", true, 1, 0}, {"skipped by the lane", false, 0, 1}} {
			got, err := s.SearchTextCoverage(t.Context(), querystore.SearchOptions{}, profile.Fingerprint, "scanned-reader", "", noText, nil,
				func(version string, size int64) bool {
					return tc.queueable && version == pdfs[0].CurrentVersionID && size == pdfs[0].Size
				})
			require.NoError(t, err, tc.name)
			require.Equal(t, tc.pending, got.Pending, tc.name)
			require.Equal(t, tc.scanPDFs, got.PDFsWithoutText, tc.name)
		}
	})
	t.Run("pdf waiting and terminal", func(t *testing.T) {
		t.Parallel()
		s := open(t)
		versions := storetest.SeedRenditionCatalogVersions(t, s)
		profile := storetest.CatalogProcessingProfileWith(t, false, func(profile *document.ProcessingProfileV1) {
			profile.Rendition.Descriptor.ID = document.PDFTextProviderID
		})
		coverage, err := s.SearchTextCoverage(t.Context(), querystore.SearchOptions{}, profile.Fingerprint, "", "", nil, nil, nil)
		require.NoError(t, err)
		require.Zero(t, coverage.Pending)
		require.Equal(t, 2, coverage.NoText)
		request := storetest.RenditionJobTestRequest(versions[0], profile)
		request.ExecutionIdentity.Authorization.ProviderID = document.PDFTextProviderID
		job, _ := storetest.QueueRendition(t, s, request)
		coverage, err = s.SearchTextCoverage(t.Context(), querystore.SearchOptions{}, profile.Fingerprint, "", "", nil, nil, nil)
		require.NoError(t, err)
		require.Equal(t, 1, coverage.Pending)
		require.Equal(t, 1, coverage.NoText)
		claim, now := storetest.ClaimRendition(t, s, job.ID, "pdf-worker")
		require.NoError(t, s.MarkRenditionJobFailed(t.Context(), claim, processingstore.RenditionFailureTerminal, now))
		coverage, err = s.SearchTextCoverage(t.Context(), querystore.SearchOptions{}, profile.Fingerprint, "", "", nil, nil, nil)
		require.NoError(t, err)
		require.Zero(t, coverage.Pending)
		require.Equal(t, 2, coverage.NoText)
	})
	for _, tc := range []struct {
		name    string
		active  bool
		pending int
	}{
		{name: "native"},
		{name: "rendition", active: true, pending: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, _, pdfs, profile := storetest.CollectionCoverageFixtureWithStore(t, open(t), 1)
			if tc.active {
				storetest.CollectionCoveragePublish(t, s, pdfs[0], profile, "complete")
			}
			text := storetest.MustFile(t, s, s.RootID(), "notes.txt", storetest.TestSHA256([]byte("notes")), 5, "text/plain")
			if tc.active {
				require.NoError(t, s.RecordExtraction(t.Context(), peoplestore.ExtractionResult{BlobHash: text.BlobHash,
					Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: "lease renewal"}))
			} else {
				storetest.SeedCachedPlainText(t, s, text.BlobHash, "lease renewal")
			}
			storetest.MustFile(t, s, s.RootID(), "copy.txt", text.BlobHash, 5, "text/plain")
			got, err := s.SearchTextCoverage(t.Context(), querystore.SearchOptions{MIMEType: "text/plain"}, "", "", "", nil, nil, nil)
			require.NoError(t, err)
			require.Equal(t, tc.pending, got.Pending)
		})
	}
}

func checkSearchTextCoverageCandidateEvidence(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, tc := range []struct {
		name, state                     string
		pages                           []int
		readError                       bool
		generic, unavailable, pageCount int
	}{
		{"no readable text", "candidate_empty", nil, false, 1, 0, 0},
		{"missing evidence", "candidate_empty", nil, true, 1, 1, 0},
		{"searchable with missing evidence", "candidate_serving", nil, true, 0, 1, 0},
		{"known scan", "candidate_empty", []int{1}, false, 0, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, pdfs, profile := storetest.CollectionCoverageFixtureWithStore(t, open(t), 1)
			storetest.CollectionCoveragePublish(t, s, pdfs[0], profile, tc.state)
			got, err := s.SearchTextCoverage(t.Context(), querystore.SearchOptions{}, profile.Fingerprint, "", "", func(context.Context, string) ([]int, error) {
				if tc.readError {
					return nil, errors.New("evidence unavailable")
				}
				return tc.pages, nil
			}, nil, nil)
			require.NoError(t, err)
			require.Equal(t, tc.generic, got.NoText)
			require.Equal(t, tc.unavailable, got.PDFPageCoverageUnavailable)
			require.Equal(t, tc.pageCount, got.PagesWithoutText)
		})
	}
}

func TestPDFTextCandidatesFiltersExactVersions(t *testing.T) {
	t.Parallel()
	s, _, nodes, profile := storetest.CollectionCoverageFixture(t, 3)
	storetest.CollectionCoveragePublish(t, s, nodes[0], profile, "candidate_complete")
	storetest.CollectionCoveragePublish(t, s, nodes[1], profile, "candidate_serving")
	storetest.CollectionCoveragePublish(t, s, nodes[2], profile, "candidate_empty")
	got, err := s.PDFTextCandidates(t.Context(), []string{nodes[0].CurrentVersionID, nodes[1].CurrentVersionID}, profile.Fingerprint)
	require.NoError(t, err)
	require.Equal(t, map[string]string{nodes[1].CurrentVersionID: storetest.TestSHA256([]byte(nodes[1].CurrentVersionID + "candidate_serving"))}, got)
}

func checkSearchTextCoverageLimitsEvidenceReads(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s, _, nodes, profile := storetest.CollectionCoverageFixtureWithStore(t, open(t), 17)
	var expected []string
	for _, node := range nodes {
		state := "candidate_empty"
		storetest.CollectionCoveragePublish(t, s, node, profile, state)
		build := storetest.TestSHA256([]byte(node.CurrentVersionID + state))
		expected = append(expected, build)
	}
	slices.Sort(expected)
	var read []string
	got, err := s.SearchTextCoverage(t.Context(), querystore.SearchOptions{}, profile.Fingerprint, "", "", func(_ context.Context, buildID string) ([]int, error) {
		read = append(read, buildID)
		return []int{1}, nil
	}, nil, nil)
	require.NoError(t, err)
	require.Equal(t, expected[:16], read)
	require.True(t, got.PDFPageCoveragePartial)
	require.Equal(t, 16, got.PDFsWithoutText)
	require.Equal(t, 16, got.PagesWithoutText)
	require.Zero(t, got.NoText)
}
