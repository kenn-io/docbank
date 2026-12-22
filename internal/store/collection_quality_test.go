package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/query"
)

func TestCollectionQualityBucketsMatchSuggestedQueries(t *testing.T) {
	t.Parallel()
	s, run, _, _ := collectionCoverageFixture(t, 0)
	nodes := make([]Node, 0, 9)
	for _, file := range []struct{ name, mime string }{
		{"report.txt~", "text/plain; charset=utf-8"},
		{"main.c++", "text/*"},
		{"report.éxt", ""},
		{"report.İCS", "text/plain; charset"},
		{"résumé.TXT", "TEXT/PLAIN"},
		{"notes.ICS", "text/calendar"},
		{".pdf", ""},
		{".report.PDF", "APPLICATION/PDF"},
		{"tabbed.bin", "\ttext/plain\t"},
	} {
		node, err := s.IngestFileExact(t.Context(), run, s.RootID(), file.name, testSHA256([]byte(file.name)), 1, file.mime, file.name, "")
		require.NoError(t, err)
		nodes = append(nodes, node)
	}
	got, err := s.CollectionQuality(t.Context(), run.ID(), CoverageSelection{}, []string{"extension", "media_type"})
	require.NoError(t, err)
	require.Equal(t, QualityDimension{Field: "extension", Values: []QualityBucket{{"bin", 1}, {"ics", 1}, {"pdf", 1}, {"txt", 1}}, Missing: 5}, qualityDimension(t, got, "extension"))
	require.Equal(t, QualityDimension{Field: "media_type", Values: []QualityBucket{{"text/plain", 3}, {"application/pdf", 1}, {"text/calendar", 1}}, Missing: 4}, qualityDimension(t, got, "media_type"))
	want := map[string][]int64{
		`extension:"bin"`: {nodes[8].ID}, `extension:"ics"`: {nodes[5].ID},
		`extension:"pdf"`: {nodes[7].ID}, `extension:"txt"`: {nodes[4].ID},
		`mime:"text/plain"`:      {nodes[0].ID, nodes[3].ID, nodes[4].ID},
		`mime:"application/pdf"`: {nodes[7].ID}, `mime:"text/calendar"`: {nodes[5].ID},
	}
	for _, dimension := range got.Dimensions {
		field := dimension.Field
		if field == "media_type" {
			field = "mime"
		}
		for _, bucket := range dimension.Values {
			text := fmt.Sprintf("%s:%q", field, bucket.Value)
			value := compilerQuery(t, text)
			value.Filters = query.Filters{CollectionIDs: []string{run.ID()}}
			compiled, err := s.CompileQuery(t.Context(), value)
			require.NoError(t, err, text)
			ids := compiledFixtureIDs(t, s.db, compiled, "")
			require.Equal(t, want[text], ids, text)
			require.Equal(t, bucket.Count, int64(len(ids)), text)
		}
	}
}

// Ignoring current-version metadata, using per-fact membership, or scoping
// duplicates to this collection would change these hand-counted buckets.
func TestCollectionQualityCensusAndFreshFingerprint(t *testing.T) {
	t.Parallel()
	s, run, nodes, profile := collectionCoverageFixture(t, 1)
	_, err := s.IngestFileExact(t.Context(), run, s.RootID(), "image.PDF", fakeHash("d7"), 0, "image/png", "image.PDF", "")
	require.NoError(t, err)
	_, err = s.IngestFileExact(t.Context(), run, s.RootID(), ".pdf", fakeHash("d8"), 1024, "", ".pdf", "")
	require.NoError(t, err)
	_, err = s.CreateFile(t.Context(), s.RootID(), "outside.pdf", nodes[0].BlobHash, nodes[0].Size, nodes[0].MimeType)
	require.NoError(t, err)
	addCollectionMembership(t, s, run, nodes[0].ID, "repeated fact", nil)
	selection := CoverageSelection{"configured", profile.Fingerprint}
	got, err := s.CollectionQuality(t.Context(), run.ID(), selection, []string{"extension", "duplicates", "size", "text_coverage"})
	require.NoError(t, err)
	require.Equal(t, int64(3), got.Collection.FileCount)
	require.Equal(t, int64(1), got.ZeroBytes)
	require.Equal(t, int64(1), got.Mismatches)
	require.Equal(t, int64(1), got.DuplicateDocuments)
	require.Equal(t, QualityDimension{Field: "extension", Values: []QualityBucket{{"pdf", 2}}, Missing: 1}, qualityDimension(t, got, "extension"))
	require.Equal(t, []QualityBucket{{"unique", 2}, {"duplicate", 1}}, qualityDimension(t, got, "duplicates").Values)
	require.Equal(t, []QualityBucket{{"unprocessed", 3}}, qualityDimension(t, got, "text_coverage").Values)
	require.Len(t, got.SourceFingerprint, 64)
	again, err := s.CollectionQuality(t.Context(), run.ID(), selection, []string{"size", "extension", "text_coverage", "duplicates"})
	require.NoError(t, err)
	require.Equal(t, got.SourceFingerprint, again.SourceFingerprint)
	_, _, err = s.Move(t.Context(), nodes[0].ID, s.RootID(), "changed.txt", nodes[0].Revision)
	require.NoError(t, err)
	changed, err := s.CollectionQuality(t.Context(), run.ID(), selection, []string{"extension"})
	require.NoError(t, err)
	require.NotEqual(t, got.SourceFingerprint, changed.SourceFingerprint)
}

func TestCollectionQualityCountsDuplicatesOutsideCollection(t *testing.T) {
	t.Parallel()
	s, run, _, _ := collectionCoverageFixture(t, 0)
	for i, hash := range []string{fakeHash("a1"), fakeHash("b1"), fakeHash("c1")} {
		name := fmt.Sprintf("selected-%d.pdf", i)
		_, err := s.IngestFileExact(t.Context(), run, s.RootID(), name, hash, 8, "application/pdf", name, "")
		require.NoError(t, err)
	}
	live, err := s.CreateFile(t.Context(), s.RootID(), "outside-live.pdf", fakeHash("a1"), 8, "application/pdf")
	require.NoError(t, err)
	historical, err := s.CreateFile(t.Context(), s.RootID(), "outside-history.pdf", fakeHash("b1"), 8, "application/pdf")
	require.NoError(t, err)
	_, _, err = s.ReplaceContent(t.Context(), historical.ID, historical.Revision, fakeHash("d1"), 8, "application/pdf")
	require.NoError(t, err)
	trashed, err := s.CreateFile(t.Context(), s.RootID(), "outside-trash.pdf", fakeHash("c1"), 8, "application/pdf")
	require.NoError(t, err)
	_, _, err = s.Trash(t.Context(), trashed.ID, trashed.Revision)
	require.NoError(t, err)
	_, err = s.CreateFile(t.Context(), s.RootID(), "unrelated-duplicate.pdf", fakeHash("d1"), 8, "application/pdf")
	require.NoError(t, err)

	before, err := s.CollectionQuality(t.Context(), run.ID(), CoverageSelection{}, []string{"duplicates"})
	require.NoError(t, err)
	require.Equal(t, int64(3), before.Collection.FileCount)
	require.Equal(t, int64(1), before.DuplicateDocuments)
	require.Equal(t, []QualityBucket{{"unique", 2}, {"duplicate", 1}}, qualityDimension(t, before, "duplicates").Values)

	_, _, err = s.Trash(t.Context(), live.ID, live.Revision)
	require.NoError(t, err)
	after, err := s.CollectionQuality(t.Context(), run.ID(), CoverageSelection{}, []string{"duplicates"})
	require.NoError(t, err)
	require.Equal(t, int64(0), after.DuplicateDocuments)
	require.Equal(t, []QualityBucket{{"unique", 3}}, qualityDimension(t, after, "duplicates").Values)
	require.NotEqual(t, before.SourceFingerprint, after.SourceFingerprint)
}

func TestCollectionQualityTopFiftyAndConcentrations(t *testing.T) {
	t.Parallel()
	s, run, _, _ := collectionCoverageFixture(t, 0)
	mediaType := "application/" + strings.Repeat("a", 1024)
	for i := range 52 {
		name := fmt.Sprintf("document.e%02d", i)
		_, err := s.IngestFileExact(t.Context(), run, s.RootID(), name, testSHA256([]byte(name)), 10, mediaType, name, "")
		require.NoError(t, err)
	}
	got, err := s.CollectionQuality(t.Context(), run.ID(), CoverageSelection{}, []string{"extension", "media_type"})
	require.NoError(t, err)
	ext := qualityDimension(t, got, "extension")
	require.Len(t, ext.Values, 50)
	require.Equal(t, QualityBucket{"e00", 1}, ext.Values[0])
	require.Equal(t, QualityBucket{"e49", 1}, ext.Values[49])
	require.Equal(t, int64(2), ext.Other)
	require.Equal(t, []QualityBucket{{mediaType, 52}}, qualityDimension(t, got, "media_type").Values)
	require.Equal(t, []QualitySpike{{Field: "media_type", Value: mediaType, Count: 52}}, got.Spikes)
}

func TestCollectionQualityRejectsInvalidDimensionsAndCancellation(t *testing.T) {
	t.Parallel()
	s, run, _, _ := collectionCoverageFixture(t, 1)
	for _, fields := range [][]string{{"unknown"}, {"extension", "extension"}} {
		_, err := s.CollectionQuality(t.Context(), run.ID(), CoverageSelection{}, fields)
		require.ErrorIs(t, err, ErrInvalidQualityFields)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := s.CollectionQuality(ctx, run.ID(), CoverageSelection{}, nil)
	require.ErrorIs(t, err, ErrQualityUnavailable)
	require.ErrorIs(t, err, context.Canceled)
}

func TestCollectionQualitySizeBoundariesAndUTCMonth(t *testing.T) {
	t.Parallel()
	s, run, _, _ := collectionCoverageFixture(t, 0)
	sizes := []int64{0, 1, 1023, 1024, 1<<20 - 1, 1 << 20, 10<<20 - 1, 10 << 20, 100<<20 - 1, 100 << 20, 1<<30 - 1, 1 << 30}
	for i, size := range sizes {
		name := fmt.Sprintf("size-%d.pdf", i)
		node, err := s.IngestFileExact(t.Context(), run, s.RootID(), name, testSHA256([]byte(name)), size, "application/octet-stream", name, "")
		require.NoError(t, err)
		_, err = s.db.ExecContext(t.Context(), `UPDATE nodes SET modified_at=? WHERE id=?`, "2026-03-01T00:30:00+02:00", node.ID)
		require.NoError(t, err)
	}
	got, err := s.CollectionQuality(t.Context(), run.ID(), CoverageSelection{}, []string{"size", "modified_month", "media_family", "text_coverage"})
	require.NoError(t, err)
	require.Equal(t, []QualityBucket{{"2026-02", 12}}, qualityDimension(t, got, "modified_month").Values)
	require.Equal(t, []QualityBucket{{"(0,1KiB)", 2}, {"[100MiB,1GiB)", 2}, {"[10MiB,100MiB)", 2}, {"[1KiB,1MiB)", 2}, {"[1MiB,10MiB)", 2}, {">=1GiB", 1}, {"zero", 1}}, qualityDimension(t, got, "size").Values)
	require.Equal(t, []QualityBucket{{"document", 12}}, qualityDimension(t, got, "media_family").Values)
	require.Zero(t, got.Mismatches, "generic MIME is not a mismatch")
	require.Equal(t, int64(12), qualityDimension(t, got, "text_coverage").Missing)
	require.Equal(t, []QualitySpike{{"media_family", "document", 12}, {"modified_month", "2026-02", 12}}, got.Spikes)
}

func TestCollectionQualityConcentrationNeedsTenAndEightyPercent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		matching, total int
		spike           bool
	}{
		{"nine of nine", 9, 9, false}, {"ten of thirteen", 10, 13, false}, {"twelve of fifteen", 12, 15, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, run, _, _ := collectionCoverageFixture(t, 0)
			for i := range tc.total {
				name := fmt.Sprintf("document-%d", i)
				mediaType := ""
				if i < tc.matching {
					mediaType = "text/plain"
				}
				_, err := s.IngestFileExact(t.Context(), run, s.RootID(), name, testSHA256([]byte(name)), 1, mediaType, name, "")
				require.NoError(t, err)
			}
			got, err := s.CollectionQuality(t.Context(), run.ID(), CoverageSelection{}, []string{"media_type"})
			require.NoError(t, err)
			if tc.spike {
				require.Equal(t, []QualitySpike{{"media_type", "text/plain", 12}}, got.Spikes)
			} else {
				require.Empty(t, got.Spikes)
			}
		})
	}
}

func TestCollectionQualityBoundsRejectWholeCensus(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		members, bytes int64
		tooLarge       bool
	}{
		{250000, 64 << 20, false}, {250001, 0, true}, {1, 64<<20 + 1, true},
	} {
		err := validateCollectionQualityBounds(tc.members, tc.bytes)
		if tc.tooLarge {
			require.ErrorIs(t, err, ErrQualityTooLarge)
		} else {
			require.NoError(t, err)
		}
	}
	s, run, _, _ := collectionCoverageFixture(t, 0)
	// The real store allows arbitrary UTF-8 MIME metadata. One oversized value
	// must be refused by the SQL projection preflight even for extension-only reads.
	_, err := s.IngestFileExact(t.Context(), run, s.RootID(), "oversized.pdf", fakeHash("cc"), 1,
		strings.Repeat("a", 64<<20), "oversized.pdf", "")
	require.NoError(t, err)
	got, err := s.CollectionQuality(t.Context(), run.ID(), CoverageSelection{}, []string{"extension"})
	require.ErrorIs(t, err, ErrQualityTooLarge)
	require.Empty(t, got.SourceFingerprint)
	require.Empty(t, got.Dimensions)
}

func TestCollectionQualityCensusKeepsMetadataCoverageAndGenerationInOneSnapshot(t *testing.T) {
	t.Parallel()
	s, run, nodes, profile := collectionCoverageFixture(t, 1)
	selection := CoverageSelection{"configured", profile.Fingerprint}
	collectionCoveragePublish(t, s, nodes[0], profile, "complete")
	before, err := s.CollectionQuality(t.Context(), run.ID(), selection, []string{"extension", "text_coverage"})
	require.NoError(t, err)
	var snapshot CollectionQuality
	err = s.withLexicalGenerationRead(t.Context(), func(q metadataQuerier, _ LexicalGeneration) error {
		_, err := collectionSummaryByID(t.Context(), q, run.ID(), false)
		if err != nil {
			return err
		}
		_, _, err = s.ReplaceContent(t.Context(), nodes[0].ID, nodes[0].Revision, fakeHash("bc"), 4, "text/plain")
		if err != nil {
			return err
		}
		census, err := collectionQualityCensusTx(t.Context(), q, run.ID(), selection, false)
		if err != nil {
			return err
		}
		snapshot, err = aggregateCollectionQuality(t.Context(), census, []string{"extension", "text_coverage"})
		return err
	})
	require.NoError(t, err)
	require.Equal(t, before, snapshot)
	after, err := s.CollectionQuality(t.Context(), run.ID(), selection, []string{"extension", "text_coverage"})
	require.NoError(t, err)
	require.Equal(t, CoverageCounts{Unprocessed: 1}, *after.Collection.Coverage.Counts)
	require.Equal(t, int64(4), after.Collection.TotalBytes)
	require.NotEqual(t, before.SourceFingerprint, after.SourceFingerprint)
}

// Both backends must produce this hand-counted report for the same files.
func checkCollectionQualityReport(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s, run, nodes, profile := collectionCoverageFixtureWithStore(t, open(t), 5)
	collectionCoveragePublish(t, s, nodes[0], profile, "complete")
	collectionCoveragePublish(t, s, nodes[1], profile, "partial")
	collectionCoverageFail(t, s, nodes[2], profile, false)
	collectionCoveragePublish(t, s, nodes[4], profile, "none")
	_, err := s.IngestFileExact(t.Context(), run, s.RootID(), "résumé.txt", fakeHash("c9"), 19, "text/plain", "résumé.txt", "")
	require.NoError(t, err)
	_, err = s.IngestFileExact(t.Context(), run, s.RootID(), "image.PDF", fakeHash("d7"), 0, "image/png", "image.PDF", "")
	require.NoError(t, err)
	_, err = s.CreateFile(t.Context(), s.RootID(), "outside.pdf", nodes[3].BlobHash, nodes[3].Size, nodes[3].MimeType)
	require.NoError(t, err)
	_, err = s.db.ExecContext(t.Context(), `UPDATE nodes SET modified_at=$1`, "2026-03-01T00:30:00+02:00")
	require.NoError(t, err)
	summary, err := s.CollectionByID(t.Context(), run.ID())
	require.NoError(t, err)

	got, err := s.CollectionQuality(t.Context(), run.ID(), CoverageSelection{"configured", profile.Fingerprint}, nil)
	require.NoError(t, err)
	require.Equal(t, summary, got.Collection.Collection)
	require.Equal(t, int64(7), got.Collection.FileCount)
	require.Equal(t, int64(119), got.Collection.TotalBytes)
	require.NotEmpty(t, got.Collection.Coverage.GenerationID)
	require.Equal(t, CoverageCounts{Complete: 1, Partial: 1, Failed: 1, Unprocessed: 3, None: 1}, *got.Collection.Coverage.Counts)
	require.Equal(t, int64(1), got.ZeroBytes)
	require.Equal(t, int64(1), got.Mismatches)
	require.Equal(t, int64(1), got.DuplicateDocuments)
	require.Equal(t, []QualityDimension{
		{Field: "duplicates", Values: []QualityBucket{{"unique", 6}, {"duplicate", 1}}},
		{Field: "extension", Values: []QualityBucket{{"pdf", 6}, {"txt", 1}}},
		{Field: "media_family", Values: []QualityBucket{{"document", 5}, {"image", 1}, {"text", 1}}},
		{Field: "media_type", Values: []QualityBucket{{"application/pdf", 5}, {"image/png", 1}, {"text/plain", 1}}},
		{Field: "modified_month", Values: []QualityBucket{{"2026-02", 7}}},
		{Field: "size", Values: []QualityBucket{{"(0,1KiB)", 6}, {"zero", 1}}},
		{Field: "text_coverage", Values: []QualityBucket{{"unprocessed", 3}, {"complete", 1}, {"failed", 1}, {"none", 1}, {"partial", 1}}},
	}, got.Dimensions)

	unconfigured, err := s.CollectionQuality(t.Context(), run.ID(), CoverageSelection{}, []string{"text_coverage"})
	require.NoError(t, err)
	require.Nil(t, unconfigured.Collection.Coverage.Counts)
	require.Equal(t, int64(7), qualityDimension(t, unconfigured, "text_coverage").Missing)

	// One oversized media type must be refused before its row is read.
	_, err = s.IngestFileExact(t.Context(), run, s.RootID(), "oversized.pdf", fakeHash("cc"), 1,
		strings.Repeat("a", maxCollectionQualityBytes), "oversized.pdf", "")
	require.NoError(t, err)
	_, err = s.CollectionQuality(t.Context(), run.ID(), CoverageSelection{}, []string{"extension"})
	require.ErrorIs(t, err, ErrQualityTooLarge)
}

func qualityDimension(t *testing.T, quality CollectionQuality, field string) QualityDimension {
	t.Helper()
	for _, dimension := range quality.Dimensions {
		if dimension.Field == field {
			return dimension
		}
	}
	t.Fatalf("missing dimension %s", field)
	return QualityDimension{}
}

// BenchmarkCollectionQualityScale measures synthetic collection quality censuses
// up to 250001 real current versions. All files and text are synthetic.
func BenchmarkCollectionQualityScale(b *testing.B) {
	s, run, _, profile := collectionCoverageFixture(b, 0)
	selection := CoverageSelection{"configured", profile.Fingerprint}
	const sourceCount = 1024
	texts := make([]string, sourceCount)
	hashes := make([]string, sourceCount)
	for i := range texts {
		texts[i] = fmt.Sprintf("Synthetic census text source %04d. Shared native searchable evidence.", i)
		hashes[i] = testSHA256([]byte(texts[i]))
	}
	seeded := 0
	for _, target := range []int{25000, 118000, 250001} {
		seedStarted := time.Now()
		for seeded < target {
			batchEnd := min(seeded+1000, target)
			require.NoError(b, s.withStorageTx(b.Context(), func(tx *sql.Tx) error {
				if _, err := s.ensureIngestRunTx(b.Context(), tx, run); err != nil {
					return err
				}
				for index := seeded; index < batchEnd; index++ {
					name := fmt.Sprintf("synthetic-census-%06d.txt", index)
					source := index % sourceCount
					node, _, err := s.createFileTx(b.Context(), tx, s.RootID(), name, hashes[source], int64(len(texts[source])), "text/plain")
					if err != nil {
						return err
					}
					fact := metadataProvenance{Type: metadataProvenanceType, NodeID: node.ID, IngestID: run.ID(), OriginalPath: name}
					identity, err := provenanceIdentity(fact)
					if err != nil {
						return err
					}
					if _, err := tx.ExecContext(b.Context(), `INSERT INTO provenance(identity,node_id,ingest_id,original_path) VALUES(?,?,?,?)`, identity, node.ID, run.ID(), name); err != nil {
						return err
					}
				}
				return nil
			}))
			seeded = batchEnd
			if seeded%25000 == 0 {
				b.Logf("seed progress current_members=%d target=%d stage_elapsed=%s", seeded, target, time.Since(seedStarted))
			}
		}
		b.Logf("seed current_members=%d elapsed=%s", target, time.Since(seedStarted))
		if target == 25000 {
			for i, hash := range hashes {
				require.NoError(b, s.RecordExtraction(b.Context(), ExtractionResult{BlobHash: hash, Extractor: "synthetic-scale-native", ExtractorVersion: 1, Status: ExtractionOK, Text: texts[i]}))
			}
		}
		b.Run(fmt.Sprintf("members=%d", target), func(b *testing.B) {
			for b.Loop() {
				got, err := s.CollectionQuality(b.Context(), run.ID(), selection, nil)
				if target > 250000 {
					require.ErrorIs(b, err, ErrQualityTooLarge)
					require.Empty(b, got.SourceFingerprint)
					continue
				}
				// A timed-out census returns ErrQualityUnavailable; timing that
				// refusal would report the timeout, not the census cost.
				require.NoError(b, err)
				require.Equal(b, int64(target), got.Collection.FileCount)
				require.Equal(b, CoverageCounts{Complete: int64(target)}, *got.Collection.Coverage.Counts)
				require.Equal(b, int64(target), got.DuplicateDocuments)
			}
		})
	}
}
