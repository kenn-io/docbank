package querystore_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func TestCollectionQualityBucketsMatchSuggestedQueries(t *testing.T) {
	t.Parallel()
	s, run, _, _ := storetest.CollectionCoverageFixture(t, 0)
	nodes := make([]corestore.Node, 0, 9)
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
		node, err := s.IngestFileExact(t.Context(), run, s.RootID(), file.name, storetest.TestSHA256([]byte(file.name)), 1, file.mime, file.name, "")
		require.NoError(t, err)
		nodes = append(nodes, node)
	}
	got, err := s.CollectionQuality(t.Context(), run.ID(), photostore.CoverageSelection{}, []string{"extension", "media_type"})
	require.NoError(t, err)
	require.Equal(t, querystore.QualityDimension{Field: "extension", Values: []querystore.QualityBucket{{Value: "bin", Count: 1}, {Value: "ics", Count: 1}, {Value: "pdf", Count: 1}, {Value: "txt", Count: 1}}, Missing: 5}, qualityDimension(t, got, "extension"))
	require.Equal(t, querystore.QualityDimension{Field: "media_type", Values: []querystore.QualityBucket{{Value: "text/plain", Count: 3}, {Value: "application/pdf", Count: 1}, {Value: "text/calendar", Count: 1}}, Missing: 4}, qualityDimension(t, got, "media_type"))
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
			value := storetest.CompilerQuery(t, text)
			value.Filters = query.Filters{CollectionIDs: []string{run.ID()}}
			compiled, err := s.CompileQuery(t.Context(), value)
			require.NoError(t, err, text)
			ids := storetest.CompiledFixtureIDs(t, s.DB, compiled, "")
			require.Equal(t, want[text], ids, text)
			require.Equal(t, bucket.Count, int64(len(ids)), text)
		}
	}
}

// Ignoring current-version metadata, using per-fact membership, or scoping
// duplicates to this collection would change these hand-counted buckets.
func TestCollectionQualityCensusAndFreshFingerprint(t *testing.T) {
	t.Parallel()
	s, run, nodes, profile := storetest.CollectionCoverageFixture(t, 1)
	_, err := s.IngestFileExact(t.Context(), run, s.RootID(), "image.PDF", storetest.FakeHash("d7"), 0, "image/png", "image.PDF", "")
	require.NoError(t, err)
	_, err = s.IngestFileExact(t.Context(), run, s.RootID(), ".pdf", storetest.FakeHash("d8"), 1024, "", ".pdf", "")
	require.NoError(t, err)
	storetest.MustFile(t, s, s.RootID(), "outside.pdf", nodes[0].BlobHash, nodes[0].Size, nodes[0].MimeType)
	storetest.AddCollectionMembership(t, s, run, nodes[0].ID, "repeated fact", nil)
	selection := photostore.CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint}
	got, err := s.CollectionQuality(t.Context(), run.ID(), selection, []string{"extension", "duplicates", "size", "text_coverage"})
	require.NoError(t, err)
	require.Equal(t, int64(3), got.Collection.FileCount)
	require.Equal(t, int64(1), got.ZeroBytes)
	require.Equal(t, int64(1), got.Mismatches)
	require.Equal(t, int64(1), got.DuplicateDocuments)
	require.Equal(t, querystore.QualityDimension{Field: "extension", Values: []querystore.QualityBucket{{Value: "pdf", Count: 2}}, Missing: 1}, qualityDimension(t, got, "extension"))
	require.Equal(t, []querystore.QualityBucket{{Value: "unique", Count: 2}, {Value: "duplicate", Count: 1}}, qualityDimension(t, got, "duplicates").Values)
	require.Equal(t, []querystore.QualityBucket{{Value: "unprocessed", Count: 3}}, qualityDimension(t, got, "text_coverage").Values)
	require.Len(t, got.SourceFingerprint, 64)
	again, err := s.CollectionQuality(t.Context(), run.ID(), selection, []string{"size", "extension", "text_coverage", "duplicates"})
	require.NoError(t, err)
	require.Equal(t, got.SourceFingerprint, again.SourceFingerprint)
	storetest.MustMove(t, s, nodes[0].ID, s.RootID(), "changed.txt", nodes[0].Revision)
	changed, err := s.CollectionQuality(t.Context(), run.ID(), selection, []string{"extension"})
	require.NoError(t, err)
	require.NotEqual(t, got.SourceFingerprint, changed.SourceFingerprint)
}

func TestCollectionQualityCountsDuplicatesOutsideCollection(t *testing.T) {
	t.Parallel()
	s, run, _, _ := storetest.CollectionCoverageFixture(t, 0)
	for i, hash := range []string{storetest.FakeHash("a1"), storetest.FakeHash("b1"), storetest.FakeHash("c1")} {
		name := fmt.Sprintf("selected-%d.pdf", i)
		_, err := s.IngestFileExact(t.Context(), run, s.RootID(), name, hash, 8, "application/pdf", name, "")
		require.NoError(t, err)
	}
	live := storetest.MustFile(t, s, s.RootID(), "outside-live.pdf", storetest.FakeHash("a1"), 8, "application/pdf")
	historical := storetest.MustFile(t, s, s.RootID(), "outside-history.pdf", storetest.FakeHash("b1"), 8, "application/pdf")
	storetest.MustReplace(t, s, historical.ID, historical.Revision, storetest.FakeHash("d1"), 8, "application/pdf")
	trashed := storetest.MustFile(t, s, s.RootID(), "outside-trash.pdf", storetest.FakeHash("c1"), 8, "application/pdf")
	storetest.MustTrash(t, s, trashed.ID, trashed.Revision)
	storetest.MustFile(t, s, s.RootID(), "unrelated-duplicate.pdf", storetest.FakeHash("d1"), 8, "application/pdf")

	before, err := s.CollectionQuality(t.Context(), run.ID(), photostore.CoverageSelection{}, []string{"duplicates"})
	require.NoError(t, err)
	require.Equal(t, int64(3), before.Collection.FileCount)
	require.Equal(t, int64(1), before.DuplicateDocuments)
	require.Equal(t, []querystore.QualityBucket{{Value: "unique", Count: 2}, {Value: "duplicate", Count: 1}}, qualityDimension(t, before, "duplicates").Values)

	storetest.MustTrash(t, s, live.ID, live.Revision)
	after, err := s.CollectionQuality(t.Context(), run.ID(), photostore.CoverageSelection{}, []string{"duplicates"})
	require.NoError(t, err)
	require.Equal(t, int64(0), after.DuplicateDocuments)
	require.Equal(t, []querystore.QualityBucket{{Value: "unique", Count: 3}}, qualityDimension(t, after, "duplicates").Values)
	require.NotEqual(t, before.SourceFingerprint, after.SourceFingerprint)
}

func TestCollectionQualityTopFiftyAndConcentrations(t *testing.T) {
	t.Parallel()
	s, run, _, _ := storetest.CollectionCoverageFixture(t, 0)
	mediaType := "application/" + strings.Repeat("a", 1024)
	for i := range 52 {
		name := fmt.Sprintf("document.e%02d", i)
		_, err := s.IngestFileExact(t.Context(), run, s.RootID(), name, storetest.TestSHA256([]byte(name)), 10, mediaType, name, "")
		require.NoError(t, err)
	}
	got, err := s.CollectionQuality(t.Context(), run.ID(), photostore.CoverageSelection{}, []string{"extension", "media_type"})
	require.NoError(t, err)
	ext := qualityDimension(t, got, "extension")
	require.Len(t, ext.Values, 50)
	require.Equal(t, querystore.QualityBucket{Value: "e00", Count: 1}, ext.Values[0])
	require.Equal(t, querystore.QualityBucket{Value: "e49", Count: 1}, ext.Values[49])
	require.Equal(t, int64(2), ext.Other)
	require.Equal(t, []querystore.QualityBucket{{Value: mediaType, Count: 52}}, qualityDimension(t, got, "media_type").Values)
	require.Equal(t, []querystore.QualitySpike{{Field: "media_type", Value: mediaType, Count: 52}}, got.Spikes)
}

func TestCollectionQualityRejectsInvalidDimensionsAndCancellation(t *testing.T) {
	t.Parallel()
	s, run, _, _ := storetest.CollectionCoverageFixture(t, 1)
	for _, fields := range [][]string{{"unknown"}, {"extension", "extension"}} {
		_, err := s.CollectionQuality(t.Context(), run.ID(), photostore.CoverageSelection{}, fields)
		require.ErrorIs(t, err, querystore.ErrInvalidQualityFields)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := s.CollectionQuality(ctx, run.ID(), photostore.CoverageSelection{}, nil)
	require.ErrorIs(t, err, querystore.ErrQualityUnavailable)
	require.ErrorIs(t, err, context.Canceled)
}

func TestCollectionQualitySizeBoundariesAndUTCMonth(t *testing.T) {
	t.Parallel()
	s, run, _, _ := storetest.CollectionCoverageFixture(t, 0)
	sizes := []int64{0, 1, 1023, 1024, 1<<20 - 1, 1 << 20, 10<<20 - 1, 10 << 20, 100<<20 - 1, 100 << 20, 1<<30 - 1, 1 << 30}
	for i, size := range sizes {
		name := fmt.Sprintf("size-%d.pdf", i)
		node, err := s.IngestFileExact(t.Context(), run, s.RootID(), name, storetest.TestSHA256([]byte(name)), size, "application/octet-stream", name, "")
		require.NoError(t, err)
		storetest.MustExec(t, s.DB, `UPDATE nodes SET modified_at=? WHERE id=?`, "2026-03-01T00:30:00+02:00", node.ID)
	}
	got, err := s.CollectionQuality(t.Context(), run.ID(), photostore.CoverageSelection{}, []string{"size", "modified_month", "media_family", "text_coverage"})
	require.NoError(t, err)
	require.Equal(t, []querystore.QualityBucket{{Value: "2026-02", Count: 12}}, qualityDimension(t, got, "modified_month").Values)
	require.Equal(t, []querystore.QualityBucket{{Value: "(0,1KiB)", Count: 2}, {Value: "[100MiB,1GiB)", Count: 2}, {Value: "[10MiB,100MiB)", Count: 2}, {Value: "[1KiB,1MiB)", Count: 2}, {Value: "[1MiB,10MiB)", Count: 2}, {Value: ">=1GiB", Count: 1}, {Value: "zero", Count: 1}}, qualityDimension(t, got, "size").Values)
	require.Equal(t, []querystore.QualityBucket{{Value: "document", Count: 12}}, qualityDimension(t, got, "media_family").Values)
	require.Zero(t, got.Mismatches, "generic MIME is not a mismatch")
	require.Equal(t, int64(12), qualityDimension(t, got, "text_coverage").Missing)
	require.Equal(t, []querystore.QualitySpike{{Field: "media_family", Value: "document", Count: 12}, {Field: "modified_month", Value: "2026-02", Count: 12}}, got.Spikes)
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
			s, run, _, _ := storetest.CollectionCoverageFixture(t, 0)
			for i := range tc.total {
				name := fmt.Sprintf("document-%d", i)
				mediaType := ""
				if i < tc.matching {
					mediaType = "text/plain"
				}
				_, err := s.IngestFileExact(t.Context(), run, s.RootID(), name, storetest.TestSHA256([]byte(name)), 1, mediaType, name, "")
				require.NoError(t, err)
			}
			got, err := s.CollectionQuality(t.Context(), run.ID(), photostore.CoverageSelection{}, []string{"media_type"})
			require.NoError(t, err)
			if tc.spike {
				require.Equal(t, []querystore.QualitySpike{{Field: "media_type", Value: "text/plain", Count: 12}}, got.Spikes)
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
		err := querystore.ValidateCollectionQualityBounds(tc.members, tc.bytes)
		if tc.tooLarge {
			require.ErrorIs(t, err, querystore.ErrQualityTooLarge)
		} else {
			require.NoError(t, err)
		}
	}
	s, run, _, _ := storetest.CollectionCoverageFixture(t, 0)
	// The real store allows arbitrary UTF-8 MIME metadata. One oversized value
	// must be refused by the SQL projection preflight even for extension-only reads.
	_, err := s.IngestFileExact(t.Context(), run, s.RootID(), "oversized.pdf", storetest.FakeHash("cc"), 1,
		strings.Repeat("a", 64<<20), "oversized.pdf", "")
	require.NoError(t, err)
	got, err := s.CollectionQuality(t.Context(), run.ID(), photostore.CoverageSelection{}, []string{"extension"})
	require.ErrorIs(t, err, querystore.ErrQualityTooLarge)
	require.Empty(t, got.SourceFingerprint)
	require.Empty(t, got.Dimensions)
}

func TestCollectionQualityCensusKeepsMetadataCoverageAndGenerationInOneSnapshot(t *testing.T) {
	t.Parallel()
	s, run, nodes, profile := storetest.CollectionCoverageFixture(t, 1)
	selection := photostore.CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint}
	storetest.CollectionCoveragePublish(t, s, nodes[0], profile, "complete")
	before, err := s.CollectionQuality(t.Context(), run.ID(), selection, []string{"extension", "text_coverage"})
	require.NoError(t, err)
	var snapshot querystore.CollectionQuality
	err = s.WithLexicalGenerationRead(t.Context(), func(q corestore.MetadataQuerier, _ processingstore.LexicalGeneration) error {
		_, err := querystore.CollectionSummaryByID(t.Context(), q, run.ID(), false)
		if err != nil {
			return err
		}
		_, _, err = s.ReplaceContent(t.Context(), nodes[0].ID, nodes[0].Revision, storetest.FakeHash("bc"), 4, "text/plain")
		if err != nil {
			return err
		}
		census, err := querystore.CollectionQualityCensusTx(t.Context(), q, run.ID(), selection)
		if err != nil {
			return err
		}
		snapshot, err = querystore.AggregateCollectionQuality(t.Context(), census, []string{"extension", "text_coverage"})
		return err
	})
	require.NoError(t, err)
	require.Equal(t, before, snapshot)
	after, err := s.CollectionQuality(t.Context(), run.ID(), selection, []string{"extension", "text_coverage"})
	require.NoError(t, err)
	require.Equal(t, querystore.CoverageCounts{Unprocessed: 1}, *after.Collection.Coverage.Counts)
	require.Equal(t, int64(4), after.Collection.TotalBytes)
	require.NotEqual(t, before.SourceFingerprint, after.SourceFingerprint)
}

func qualityDimension(t *testing.T, quality querystore.CollectionQuality, field string) querystore.QualityDimension {
	t.Helper()
	for _, dimension := range quality.Dimensions {
		if dimension.Field == field {
			return dimension
		}
	}
	t.Fatalf("missing dimension %s", field)
	return querystore.QualityDimension{}
}

// BenchmarkCollectionQualityScale measures synthetic collection quality censuses
// up to 250001 real current versions. All files and text are synthetic.
func BenchmarkCollectionQualityScale(b *testing.B) {
	s, run, _, profile := storetest.CollectionCoverageFixture(b, 0)
	selection := photostore.CoverageSelection{Configuration: "configured", ProfileFingerprint: profile.Fingerprint}
	const sourceCount = 1024
	texts := make([]string, sourceCount)
	hashes := make([]string, sourceCount)
	for i := range texts {
		texts[i] = fmt.Sprintf("Synthetic census text source %04d. Shared native searchable evidence.", i)
		hashes[i] = storetest.TestSHA256([]byte(texts[i]))
	}
	seeded := 0
	for _, target := range []int{25000, 118000, 250001} {
		seedStarted := time.Now()
		for seeded < target {
			batchEnd := min(seeded+1000, target)
			require.NoError(b, s.WithStorageTx(b.Context(), func(tx *sql.Tx) error {
				if _, err := s.EnsureIngestRunTx(b.Context(), tx, run); err != nil {
					return err
				}
				for index := seeded; index < batchEnd; index++ {
					name := fmt.Sprintf("synthetic-census-%06d.txt", index)
					source := index % sourceCount
					node, _, err := s.CreateFileTx(b.Context(), tx, s.RootID(), name, hashes[source], int64(len(texts[source])), "text/plain")
					if err != nil {
						return err
					}
					fact := corestore.MetadataProvenance{Type: vaultrecord.MetadataProvenanceType, NodeID: node.ID, IngestID: run.ID(), OriginalPath: name}
					identity, err := corestore.ProvenanceIdentity(fact)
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
				require.NoError(b, s.RecordExtraction(b.Context(), peoplestore.ExtractionResult{BlobHash: hash, Extractor: "synthetic-scale-native", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: texts[i]}))
			}
		}
		b.Run(fmt.Sprintf("members=%d", target), func(b *testing.B) {
			for b.Loop() {
				got, err := s.CollectionQuality(b.Context(), run.ID(), selection, nil)
				if target > 250000 {
					require.ErrorIs(b, err, querystore.ErrQualityTooLarge)
					require.Empty(b, got.SourceFingerprint)
					continue
				}
				// A timed-out census returns ErrQualityUnavailable; timing that
				// refusal would report the timeout, not the census cost.
				require.NoError(b, err)
				require.Equal(b, int64(target), got.Collection.FileCount)
				require.Equal(b, querystore.CoverageCounts{Complete: int64(target)}, *got.Collection.Coverage.Counts)
				require.Equal(b, int64(target), got.DuplicateDocuments)
			}
		})
	}
}
