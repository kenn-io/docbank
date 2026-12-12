package store

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/query"
)

func BenchmarkPhotoBrowse10K(b *testing.B) { benchmarkPhotoBrowse(b, 10000) }

func BenchmarkPhotoBrowse100K(b *testing.B) { benchmarkPhotoBrowse(b, 100000) }

func benchmarkPhotoBrowse(b *testing.B, assetCount int) {
	b.Helper()
	b.StopTimer()
	s, err := Open(b.Context(), filepath.Join(b.TempDir(), "docbank.db"))
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, s.Close()) })
	ctx := b.Context()
	for i := range assetCount {
		node, err := s.CreateFile(ctx, s.RootID(), fmt.Sprintf("capture-%05d.jpg", i), browseHash(fmt.Sprintf("benchmark-source-%d", i)), 20, "image/jpeg")
		require.NoError(b, err)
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
	require.Equal(b, assetCount, heads)
	require.Equal(b, assetCount, projected)
	require.Equal(b, assetCount*9/10, captured)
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
		{"capture_range", `{"sort":{"field":"capture_time","direction":"asc"},"filters":{"capture_after":"2024-03-01","capture_before":"2024-04-01"}}`},
	} {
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
			require.Equal(b, int64(assetCount), first.Total)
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

func benchmarkPhotoMixedFixture(b *testing.B) (*Store, string) {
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
			metadata := document.SourceMetadataV1{ContractVersion: document.SourceMetadataContractV1, Fields: []document.SourceMetadataFieldV1{photoMetadataField("created", "image.exif", "DateTimeOriginal", photoTimestamp(stamp, stamp, document.SourceMetadataPrecisionSecond, document.SourceMetadataTimezoneUTC, "")), photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString(fmt.Sprintf("Synthetic Camera %02d", (i/2)%40)))}}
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
	s, current := benchmarkPhotoMixedFixture(b)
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
	s, _ := benchmarkPhotoMixedFixture(b)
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
