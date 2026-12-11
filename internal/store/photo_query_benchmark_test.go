package store

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/query"
)

func BenchmarkPhotoBrowse10K(b *testing.B) { benchmarkPhotoBrowse(b, 10000, 0, 0, false) }

func BenchmarkPhotoBrowse100K(b *testing.B) { benchmarkPhotoBrowse(b, 100000, 0, 0, false) }

// BenchmarkPhotoBrowseCopies100K gives every tenth photo a copy of the photo
// before it, so duplicate collapse has real sets to rank.
func BenchmarkPhotoBrowseCopies100K(b *testing.B) { benchmarkPhotoBrowse(b, 100000, 10, 0, false) }

// BenchmarkPhotoBrowseHistory100K gives every second photo two edited versions
// before its current one, so versions outnumber live files.
func BenchmarkPhotoBrowseHistory100K(b *testing.B) { benchmarkPhotoBrowse(b, 100000, 0, 2, false) }

// BenchmarkPhotoBrowseReverted100K reverts those edits, so each photo's older
// versions include one with its own current content.
func BenchmarkPhotoBrowseReverted100K(b *testing.B) { benchmarkPhotoBrowse(b, 100000, 0, 2, true) }

// benchmarkPhotoBrowse builds assetCount photos. With copyEvery above zero,
// every copyEvery-th photo is a second file sharing the previous photo's content.
// With historyEvery above zero, every historyEvery-th photo gains two older
// versions with other content.
func benchmarkPhotoBrowse(b *testing.B, assetCount, copyEvery, historyEvery int, reverted bool) {
	b.Helper()
	b.StopTimer()
	s, err := Open(b.Context(), filepath.Join(b.TempDir(), "docbank.db"))
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, s.Close()) })
	ctx := b.Context()
	copies, distinctCaptured := 0, 0
	for i := range assetCount {
		source, name := i, fmt.Sprintf("capture-%05d.jpg", i)
		isCopy := copyEvery > 0 && i%copyEvery == copyEvery-1
		if isCopy {
			source, name = i-1, fmt.Sprintf("copy-%05d.jpg", i)
			copies++
		}
		hash := browseHash(fmt.Sprintf("benchmark-source-%d", source))
		history := historyEvery > 0 && i%historyEvery == 0
		created := hash
		if history && !reverted {
			created = browseHash(fmt.Sprintf("benchmark-edit-%d-0", i))
		}
		node, err := s.CreateFile(ctx, s.RootID(), name, created, 20, "image/jpeg")
		require.NoError(b, err)
		if history {
			// Each edit changes the content, as a real edit does; the live version ends on the photo's own hash.
			for _, next := range []string{browseHash(fmt.Sprintf("benchmark-edit-%d-1", i)), hash} {
				node, _, err = s.ReplaceContent(ctx, node.ID, UnconditionalRev, next, 20, "image/jpeg")
				require.NoError(b, err)
			}
		}
		if isCopy {
			continue
		}
		if i < assetCount*9/10 {
			distinctCaptured++
		}
		fields := []document.SourceMetadataFieldV1{photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("Synthetic Camera"))}
		if i < assetCount*9/10 {
			stamp := time.Date(2024, 1, 1, 3, 4, 5, 0, time.UTC).Add(time.Duration(i/2) * time.Hour).Format("2006-01-02T15:04:05")
			precision, zone, offset := document.SourceMetadataPrecisionSecond, document.SourceMetadataTimezoneOmitted, ""
			switch (i / 2) % 4 {
			case 1:
				stamp += "Z"
				zone = document.SourceMetadataTimezoneUTC
			case 2:
				stamp += "+02:00"
				zone, offset = document.SourceMetadataTimezoneOffset, "+02:00"
			case 3:
				stamp += ".123456789"
				precision = document.SourceMetadataPrecisionFraction
			}
			fields = append(fields, photoMetadataField("created", "image.exif", "DateTimeOriginal", photoTimestamp(stamp, stamp, precision, zone, offset)))
		}
		canonical, _, err := document.MarshalSourceMetadataV1(document.SourceMetadataV1{ContractVersion: document.SourceMetadataContractV1, Fields: fields})
		require.NoError(b, err)
		_, err = s.PublishSourceMetadata(ctx, node.BlobHash, browseHash("benchmark-metadata"), canonical)
		require.NoError(b, err)
	}
	var assets, heads, projected, captured int
	require.NoError(b, s.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM photo_assets), (SELECT count(*) FROM source_metadata_heads), (SELECT count(*) FROM photo_technical_metadata), (SELECT count(*) FROM photo_technical_metadata WHERE capture_time IS NOT NULL)`).Scan(&assets, &heads, &projected, &captured))
	require.Equal(b, assetCount, assets)
	distinct := assetCount - copies
	require.Equal(b, distinct, heads)
	require.Equal(b, distinct, projected)
	require.Equal(b, distinctCaptured, captured)
	b.Logf("go=%s driver=%s assets=%d active_heads=%d projected=%d captured=%d missing=%d page_size=50 capture_mix=omitted_UTC_offset_fraction repeated_keys=pairs later_boundary=after_first_50", runtime.Version(), DefaultSQLiteDriver().Name(), assets, heads, projected, captured, assetCount-captured)
	recipes := map[string]string{}
	for size, edge := range map[string]int{"grid": 512, "fit": 2560, "large": 4096} {
		recipe := visualPreviewRecipe()
		recipe.MaxEdgePixels = edge
		_, fingerprint, err := document.MarshalVisualPreviewRecipeV1(recipe)
		require.NoError(b, err)
		recipes[size] = fingerprint
	}
	for _, tc := range []struct{ name, raw string }{
		{"ranked", `{"text":"Synthetic","sort":{"field":"relevance","direction":"desc"}}`},
		{"capture_asc", `{"sort":{"field":"capture_time","direction":"asc"}}`},
		{"capture_desc", `{"sort":{"field":"capture_time","direction":"desc"}}`},
		{"import", `{"sort":{"field":"import_time","direction":"desc"}}`},
		{"duplicates", `{"sort":{"field":"import_time","direction":"desc"},"filters":{"collapse_duplicates":true}}`},
		{"duplicates_capture", `{"sort":{"field":"capture_time","direction":"asc"},"filters":{"collapse_duplicates":true}}`},
		// Only copy files match, so each is its own representative.
		{"copies_filtered", `{"syntax":"advanced","text":"name:copy","sort":{"field":"capture_time","direction":"asc"},"filters":{"collapse_duplicates":true}}`},
		{"capture_range", `{"sort":{"field":"capture_time","direction":"asc"},"filters":{"capture_after":"2024-03-01","capture_before":"2024-04-01"}}`},
		{"capture_range_collapsed", `{"sort":{"field":"capture_time","direction":"asc"},"filters":{"capture_after":"2024-03-01","capture_before":"2024-04-01","collapse_duplicates":true}}`},
	} {
		wantTotal := int64(assetCount)
		switch tc.name {
		case "duplicates", "duplicates_capture":
			wantTotal = int64(distinct)
		case "copies_filtered":
			if copyEvery == 0 {
				continue
			}
			wantTotal = int64(copies)
		case "capture_range", "capture_range_collapsed":
			if copyEvery > 0 {
				continue
			}
		}
		value, err := query.Parse([]byte(tc.raw))
		require.NoError(b, err)
		request := PhotoBrowseRequest{Query: value, PageSize: 50, Recipes: recipes}
		if tc.name == "ranked" {
			counts := request
			counts.Query.Sort = query.Sort{Field: "capture_time", Direction: "desc"}
			counts.PageSize = 1
			counts.Facets = []string{"camera", "lens", "year", "location", "set"}
			b.Run("ranked/counts", func(b *testing.B) {
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					page, err := s.ListPhotoAssets(ctx, counts, nil)
					require.NoError(b, err)
					require.Len(b, page.Facets, 5)
					var available int
					for _, facet := range page.Facets {
						if facet.Available {
							available++
						}
					}
					b.ReportMetric(float64(available), "available-facets")
				}
			})
			for _, selected := range []struct {
				name    string
				filters query.Filters
			}{
				{"year", query.Filters{CaptureAfter: "2024-01-01", CaptureBefore: "2025-01-01"}},
				{"camera", query.Filters{Cameras: []string{"Synthetic Camera"}}},
				{"kinds_camera", query.Filters{Kinds: []string{"photo"}, Cameras: []string{"Synthetic Camera"}}},
			} {
				filtered := counts
				filtered.Query.Filters = selected.filters
				b.Run("ranked/counts/selected_"+selected.name, func(b *testing.B) {
					b.ReportAllocs()
					for range b.N {
						page, err := s.ListPhotoAssets(ctx, filtered, nil)
						require.NoError(b, err)
						require.Len(b, page.Facets, 5)
						for _, facet := range page.Facets {
							require.True(b, facet.Available, facet.Dimension)
						}
					}
				})
			}
			facets := []string{"camera", "lens", "year", "location", "set"}
			for _, dimension := range facets {
				alone := counts
				alone.Facets = []string{dimension}
				b.Run("ranked/counts/"+dimension, func(b *testing.B) {
					b.ReportAllocs()
					for range b.N {
						page, err := s.ListPhotoAssets(ctx, alone, nil)
						require.NoError(b, err)
						require.Len(b, page.Facets, 1)
						require.True(b, page.Facets[0].Available)
					}
				})
			}
			b.Run("ranked/first", func(b *testing.B) {
				first := request
				first.PageSize, first.Stacks = 250, true
				b.ReportAllocs()
				for range b.N {
					page, err := s.ListPhotoAssets(ctx, first, nil)
					require.NoError(b, err)
					require.Len(b, page.Items, 250)
					require.Equal(b, int64(assetCount), page.Total)
					require.Empty(b, page.Facets)
					require.Nil(b, page.Next)
				}
			})
			collapsed := request
			collapsed.Query.Filters.CollapseDuplicates = true
			b.Run("ranked/duplicates", func(b *testing.B) {
				first := collapsed
				first.PageSize, first.Stacks = 250, true
				b.ReportAllocs()
				for range b.N {
					page, err := s.ListPhotoAssets(ctx, first, nil)
					require.NoError(b, err)
					require.Len(b, page.Items, 250)
					require.Equal(b, int64(distinct), page.Total)
				}
			})
			continue
		}
		first, err := s.ListPhotoAssets(ctx, request, nil)
		require.NoError(b, err)
		require.Len(b, first.Items, 50)
		require.NotNil(b, first.Next)
		if tc.name != "capture_range" && tc.name != "capture_range_collapsed" {
			require.Equal(b, wantTotal, first.Total)
		} else {
			require.Equal(b, int64(1488), first.Total)
		}
		for _, page := range []struct {
			name     string
			boundary *PhotoBrowsePosition
		}{{"first", nil}, {"later", first.Next}} {
			check, err := s.ListPhotoAssets(ctx, request, page.boundary)
			require.NoError(b, err)
			require.Len(b, check.Items, 50)
			require.Len(b, check.Items[0].Previews, 3)
			b.Run(tc.name+"/"+page.name, func(b *testing.B) {
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					if _, err := s.ListPhotoAssets(ctx, request, page.boundary); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
	value, err := query.Parse([]byte(`{"sort":{"field":"capture_time","direction":"desc"}}`))
	require.NoError(b, err)
	// A narrow search matches a handful of photos; collapse must not cost the whole library.
	terms := make([]string, 10)
	for i := range terms {
		terms[i] = fmt.Sprintf("name:capture-%05d.jpg", 10+i)
	}
	narrow := `{"syntax":"advanced","text":"` + strings.Join(terms, " OR ") + `","sort":{"field":"capture_time","direction":"asc"}`
	var narrowTotal int64
	for _, collapse := range []bool{false, true} {
		raw := narrow + `,"filters":{"collapse_duplicates":` + fmt.Sprint(collapse) + `}}`
		request := PhotoBrowseRequest{Query: snapshotTestQuery(b, raw), PageSize: 50, Facets: []string{"camera", "year"}}
		page, err := s.ListPhotoAssets(ctx, request, nil)
		require.NoError(b, err)
		require.NotZero(b, page.Total)
		if !collapse {
			narrowTotal = page.Total
		}
		require.Equal(b, narrowTotal, page.Total)
		b.Run(fmt.Sprintf("narrow/collapse_%t", collapse), func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				_, err := s.ListPhotoAssets(ctx, request, nil)
				require.NoError(b, err)
			}
		})
	}
	// A visit loads the first page, the filter counts, and the timeline together.
	for _, collapse := range []bool{false, true} {
		visit := value
		visit.Filters.CollapseDuplicates = collapse
		b.Run(fmt.Sprintf("visit/collapse_%t", collapse), func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				var wg sync.WaitGroup
				errs := make([]error, 3)
				calls := []func() error{
					func() error {
						_, err := s.ListPhotoAssets(ctx, PhotoBrowseRequest{Query: visit, PageSize: 50, Recipes: recipes}, nil)
						return err
					},
					func() error {
						_, err := s.ListPhotoAssets(ctx, PhotoBrowseRequest{Query: visit, PageSize: 1, Facets: []string{"camera", "lens", "year", "location", "set"}}, nil)
						return err
					},
					func() error {
						_, err := s.MaterializeQuerySnapshot(ctx, SnapshotRequest{FacetsOnly: true, Query: visit, Facets: []string{"capture_day"}})
						return err
					},
				}
				for i, call := range calls {
					wg.Go(func() { errs[i] = call() })
				}
				wg.Wait()
				require.NoError(b, errors.Join(errs...))
			}
		})
	}
	b.Run("timeline", func(b *testing.B) {
		request := SnapshotRequest{FacetsOnly: true, Query: value, Facets: []string{"capture_day"}}
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			projection, err := s.MaterializeQuerySnapshot(ctx, request)
			require.NoError(b, err)
			require.Len(b, projection.Facets, 1)
			require.NotNil(b, projection.Facets[0].Total)
			require.Equal(b, int64(assetCount), *projection.Facets[0].Total)
		}
	})
}

// BenchmarkPhotoStackMixed100K measures browsing, including freshness checks,
// with interleaved two-frame bursts in healthy and stale source folders.
func BenchmarkPhotoStackMixed100K(b *testing.B) {
	b.StopTimer()
	s, err := Open(b.Context(), filepath.Join(b.TempDir(), "docbank.db"))
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, s.Close()) })
	ctx := b.Context()
	run, err := s.BeginIngest(ctx, "cli", "synthetic mixed freshness")
	require.NoError(b, err)
	current, stale := browseHash("current-extractor"), browseHash("stale-extractor")
	require.NoError(b, s.withStorageTx(ctx, func(tx *sql.Tx) error {
		for i := range 100_000 {
			name := fmt.Sprintf("frame-%06d.jpg", i)
			hash := browseHash(fmt.Sprintf("mixed-source-%d", i/2))
			stamp := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(i/4) * 10 * time.Second).Format(time.RFC3339)
			folder, fingerprint := "healthy", current
			if i%4 >= 2 {
				folder, fingerprint = "stale", stale
			}
			_, _, _, err := s.ingestFileTx(ctx, tx, run, s.RootID(), name, hash, 128, "image/jpeg", fmt.Sprintf("/%s/%06d/%s", folder, i/4, name), stamp, ingestFileOptions{exact: true})
			if err != nil {
				return err
			}
			if i%2 != 0 {
				continue
			}
			metadata := document.SourceMetadataV1{ContractVersion: document.SourceMetadataContractV1, Fields: []document.SourceMetadataFieldV1{photoMetadataField("created", "image.exif", "DateTimeOriginal", photoTimestamp(stamp, stamp, document.SourceMetadataPrecisionSecond, document.SourceMetadataTimezoneUTC, ""))}}
			canonical, checksum, err := document.MarshalSourceMetadataV1(metadata)
			if err != nil {
				return err
			}
			generation := sourceMetadataGenerationID(hash, metadata.ContractVersion, fingerprint, checksum)
			if _, err := tx.ExecContext(ctx, `INSERT INTO source_metadata_generations(generation_id,source_sha256,contract_version,extractor_fingerprint,canonical_json,checksum,created_at) VALUES(?,?,?,?,?,?,?)`, generation, hash, metadata.ContractVersion, fingerprint, canonical, checksum, stamp); err != nil {
				return err
			}
			fields, err := photoTechnicalFieldsForMetadata(metadata)
			if err != nil {
				return err
			}
			if _, err := s.insertPhotoTechnicalMetadataTx(ctx, tx, generation, fields); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO source_metadata_heads(source_sha256,generation_id,published_at) VALUES(?,?,?)`, hash, generation, stamp); err != nil {
				return err
			}
		}
		return nil
	}))
	value, err := query.Parse([]byte(`{"sort":{"field":"capture_time","direction":"asc"}}`))
	require.NoError(b, err)
	request := PhotoBrowseRequest{Stacks: true, SourceMetadataFingerprint: current, Query: value, PageSize: 250}
	first, err := s.ListPhotoAssets(ctx, request, nil)
	require.NoError(b, err)
	require.EqualValues(b, 100_000, first.Total)
	require.NotNil(b, first.Next)
	require.True(b, first.GroupingIncomplete)
	require.NotEmpty(b, first.Stacks)
	b.Logf("go=%s driver=%s assets=100000 healthy=50000 stale=50000 folders=50000 page_size=250 two_frame_bursts interleaved_capture_keys", runtime.Version(), DefaultSQLiteDriver().Name())
	for _, page := range []struct {
		name     string
		boundary *PhotoBrowsePosition
	}{{"first", nil}, {"continuation", first.Next}} {
		b.Run(page.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				got, err := s.ListPhotoAssets(ctx, request, page.boundary)
				if err != nil {
					b.Fatal(err)
				}
				if len(got.Items) != 250 || len(got.Stacks) == 0 || !got.GroupingIncomplete {
					b.Fatalf("unexpected mixed page: items=%d stacks=%d incomplete=%t", len(got.Items), len(got.Stacks), got.GroupingIncomplete)
				}
			}
		})
	}
}
