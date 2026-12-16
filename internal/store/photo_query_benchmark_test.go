package store

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/query"
)

func BenchmarkPhotoBrowse10K(b *testing.B) { benchmarkPhotoBrowse(b, 10000, 0) }

func BenchmarkPhotoBrowse100K(b *testing.B) { benchmarkPhotoBrowse(b, 100000, 0) }

// BenchmarkPhotoBrowseCopies100K gives every tenth photo a copy of the photo
// before it, so duplicate collapse has real sets to rank.
func BenchmarkPhotoBrowseCopies100K(b *testing.B) { benchmarkPhotoBrowse(b, 100000, 10) }

// benchmarkPhotoBrowse builds assetCount photos. With copyEvery above zero,
// every copyEvery-th photo is a second file sharing the previous photo's content.
func benchmarkPhotoBrowse(b *testing.B, assetCount, copyEvery int) {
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
		node, err := s.CreateFile(ctx, s.RootID(), name, browseHash(fmt.Sprintf("benchmark-source-%d", source)), 20, "image/jpeg")
		require.NoError(b, err)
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
		case "capture_range":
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
			continue
		}
		first, err := s.ListPhotoAssets(ctx, request, nil)
		require.NoError(b, err)
		require.Len(b, first.Items, 50)
		require.NotNil(b, first.Next)
		if tc.name != "capture_range" {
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

func benchmarkPhotoMixedFixture(b *testing.B, cameras, spreadYears bool) (*Store, string) {
	b.Helper()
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
			year := 2024
			if spreadYears {
				year += (i / 80) % 2
			}
			stamp := time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(i/4) * 10 * time.Second).Format(time.RFC3339)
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
			if cameras {
				metadata.Fields = append(metadata.Fields, photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString(fmt.Sprintf("Synthetic Camera %02d", (i/2)%40))))
			}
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
	return s, current
}

// BenchmarkPhotoStackMixed100K measures browsing, including freshness checks,
// with interleaved two-frame bursts in healthy and stale source folders.
func BenchmarkPhotoStackMixed100K(b *testing.B) {
	s, current := benchmarkPhotoMixedFixture(b, false, false)
	ctx := b.Context()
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

// BenchmarkPhotoSearchFollowUp measures follow-ups on a synthetic photo vault.
func BenchmarkPhotoSearchFollowUp(b *testing.B) {
	s, _ := benchmarkPhotoMixedFixture(b, true, false)
	value, err := query.Parse([]byte(`{"text":"frame","filters":{"cameras":["Synthetic Camera 01"]},"sort":{"field":"relevance","direction":"desc"}}`))
	require.NoError(b, err)
	counts := value
	counts.Sort.Field = "capture_time"
	year, err := query.Parse([]byte(`{"text":"frame","filters":{"capture_after":"2024-01-01","capture_before":"2025-01-01"},"sort":{"field":"relevance","direction":"desc"}}`))
	require.NoError(b, err)
	yearCounts := year
	yearCounts.Sort.Field = "capture_time"
	s.photoSearchTest = &photoSearchTestHooks{}
	first := value
	first.Filters.Cameras = nil
	b.Run("first_page", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			b.StopTimer()
			s.photoSearchMemo = photoSearchMemo{}
			b.StartTimer()
			_, err := s.ListPhotoAssets(b.Context(), PhotoBrowseRequest{Query: first, PageSize: 250}, nil)
			require.NoError(b, err)
		}
	})
	zero := 0
	for _, part := range []string{"page_camera", "page_year", "counts_camera", "counts_year", "timeline"} {
		for _, enabled := range []bool{false, true} {
			label := "uncached"
			if enabled {
				label = "cached"
				s.photoSearchTest.budget = nil
			} else {
				s.photoSearchTest.budget = &zero
			}
			b.Run(part+"/"+label, func(b *testing.B) {
				run := func() error {
					switch part {
					case "page_camera", "page_year":
						selected := value
						if part == "page_year" {
							selected = year
						}
						_, err := s.ListPhotoAssets(b.Context(), PhotoBrowseRequest{Query: selected, PageSize: 250}, nil)
						return err
					case "counts_camera", "counts_year":
						selected := counts
						if part == "counts_year" {
							selected = yearCounts
						}
						_, err := s.ListPhotoAssets(b.Context(), PhotoBrowseRequest{Query: selected, PageSize: 1, Facets: []string{"camera", "lens", "year", "location", "set", "rating", "flag", "label"}}, nil)
						return err
					default:
						_, err := s.MaterializeQuerySnapshot(b.Context(), SnapshotRequest{Query: value, FacetsOnly: true, Facets: []string{"capture_day"}})
						return err
					}
				}
				require.NoError(b, run())
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					require.NoError(b, run())
				}
			})
		}
	}
}

// BenchmarkPhotoSearchFirstVisit measures first searches with an empty search memo.
func BenchmarkPhotoSearchFirstVisit(b *testing.B) {
	s, _ := benchmarkPhotoMixedFixture(b, true, true)
	value, err := query.Parse([]byte(`{"text":"frame","filters":{"cameras":["Synthetic Camera 01"]},"sort":{"field":"relevance","direction":"desc"}}`))
	require.NoError(b, err)
	year, err := query.Parse([]byte(`{"text":"frame","filters":{"capture_after":"2024-01-01","capture_before":"2025-01-01"},"sort":{"field":"relevance","direction":"desc"}}`))
	require.NoError(b, err)
	yearCounts := year
	yearCounts.Sort.Field = "capture_time"
	s.photoSearchTest = &photoSearchTestHooks{}
	b.Run("camera_switch", func(b *testing.B) {
		second := value
		second.Filters.Cameras = []string{"Synthetic Camera 02"}
		b.ReportAllocs()
		for range b.N {
			b.StopTimer()
			s.photoSearchMemo = photoSearchMemo{}
			b.StartTimer()
			_, err := s.ListPhotoAssets(b.Context(), PhotoBrowseRequest{Query: value, PageSize: 250}, nil)
			require.NoError(b, err)
			_, err = s.ListPhotoAssets(b.Context(), PhotoBrowseRequest{Query: second, PageSize: 250}, nil)
			require.NoError(b, err)
		}
	})
	b.Run("empty_memo_first_visit", func(b *testing.B) {
		pageRequest := PhotoBrowseRequest{Query: year, PageSize: 250}
		countsRequest := PhotoBrowseRequest{Query: yearCounts, PageSize: 1, Facets: []string{"camera", "lens", "year", "location", "set", "rating", "flag", "label"}}
		timelineRequest := SnapshotRequest{Query: year, FacetsOnly: true, Facets: []string{"capture_day"}}
		zero := 0
		s.photoSearchTest.budget = &zero
		wantPage, err := s.ListPhotoAssets(b.Context(), pageRequest, nil)
		require.NoError(b, err)
		wantCounts, err := s.ListPhotoAssets(b.Context(), countsRequest, nil)
		require.NoError(b, err)
		wantTimeline, err := s.MaterializeQuerySnapshot(b.Context(), timelineRequest)
		require.NoError(b, err)
		s.photoSearchTest.budget = nil
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			b.StopTimer()
			s.photoSearchMemo = photoSearchMemo{}
			b.StartTimer()
			var page PhotoBrowsePage
			var counts PhotoBrowsePage
			var timeline SnapshotProjection
			var errs [3]error
			var wg sync.WaitGroup
			wg.Add(3)
			go func() { defer wg.Done(); page, errs[0] = s.ListPhotoAssets(b.Context(), pageRequest, nil) }()
			go func() { defer wg.Done(); counts, errs[1] = s.ListPhotoAssets(b.Context(), countsRequest, nil) }()
			go func() { defer wg.Done(); timeline, errs[2] = s.MaterializeQuerySnapshot(b.Context(), timelineRequest) }()
			wg.Wait()
			b.StopTimer()
			for _, err := range errs {
				require.NoError(b, err)
			}
			require.Equal(b, wantPage, page)
			require.Equal(b, wantCounts, counts)
			require.Equal(b, wantTimeline.Facets, timeline.Facets)
			b.StartTimer()
		}
	})
}
