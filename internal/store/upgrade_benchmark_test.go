package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/pprof"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/sqlitetest"
	docsqlite "go.kenn.io/docbank/sqlite"
)

// BenchmarkReleasedUpgrade measures the complete upgrade of a released vault.
// Set DOCBANK_UPGRADE_BENCH_FILES to change the number of files. Set TMPDIR to
// a disk-backed directory when measuring sync costs.
func BenchmarkReleasedUpgrade(b *testing.B) {
	files := 10000
	if value := os.Getenv("DOCBANK_UPGRADE_BENCH_FILES"); value != "" {
		var err error
		files, err = strconv.Atoi(value)
		require.NoError(b, err)
		require.GreaterOrEqual(b, files, 3)
	}
	sqlitetest.DisableSync.Store(false)
	b.Cleanup(func() { sqlitetest.DisableSync.Store(true) })
	driver := DefaultSQLiteDriver()
	mode := os.Getenv("DOCBANK_UPGRADE_BENCH_MODE")
	if mode == "" {
		mode = "plain"
	}
	require.Contains(b, []string{"plain", "sampled"}, mode)
	for _, version := range []int{1, 41} {
		b.Run(fmt.Sprintf("schema=%d/files=%d/mode=%s", version, files, mode), func(b *testing.B) {
			fixture := filepath.Join(b.TempDir(), "fixture.db")
			var db *sql.DB
			var err error
			generatedFiles := files - 2 // The v0.9 fixture already contains two files.
			var emailView EmailMetadataView
			if version == 1 {
				createV090Fixture(b, fixture, driver)
				db, err = driver.Open(fixture, docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Immediate})
				require.NoError(b, err)
			} else {
				generatedFiles = files - 1 // The released email seed is one file.
				var legacy *Store
				db, legacy = newReleasedFixtureStore(b, fixture, driver, releasedSchemaFixtures[version], version)
				const source = "From: sender@example.test\r\nSubject: Synthetic email\r\nMIME-Version: 1.0\r\nContent-Type: application/octet-stream\r\n\r\nSynthetic attachment.\r\n"
				email := newEmailSourceFixture(b, legacy, "synthetic.eml", source)
				emailView, err = legacy.PublishEmailGeneration(b.Context(), email.publication)
				require.NoError(b, err)
				bodyRecipe, err := document.EmailBodyRecipeFingerprint(emailView.Evidence.Recipe)
				require.NoError(b, err)
				err = legacy.RecordEmailBodyUnavailable(b.Context(), emailView.Attachment.ID, bodyRecipe, nil, "no_supported_body")
				require.NoError(b, err)
			}
			// The oldest schema lacks an index for its self-referencing version
			// foreign key. Check the completed fixture once instead of scanning
			// its growing version table for each inserted row.
			db.SetMaxOpenConns(1)
			_, err = db.ExecContext(b.Context(), `PRAGMA foreign_keys=OFF`)
			require.NoError(b, err)
			tx, err := db.BeginTx(b.Context(), nil)
			require.NoError(b, err)
			_, err = tx.ExecContext(b.Context(), `PRAGMA defer_foreign_keys = ON`)
			require.NoError(b, err)
			emailSize := int64(1)
			if version == 41 {
				emailSize = emailView.Version.Size
			}
			for _, query := range []string{
				`WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<$1)
				 INSERT INTO blobs(hash,size,created_at) SELECT printf('%064x',i),CASE WHEN i%3=0 THEN $2 ELSE 1 END,'2026-01-01T00:00:00.000000000Z' FROM seq`,
				`WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<$1)
				 INSERT INTO nodes(id,parent_id,name,kind,current_version_id,revision,created_at,modified_at)
				 SELECT i+100,1,printf('file-%d.%s',i,CASE i%3 WHEN 0 THEN 'eml' WHEN 1 THEN 'jpg' ELSE 'txt' END),'file',
				 printf('00000000-0000-4000-8000-%012x',i),1,'2026-01-01T00:00:00.000000000Z','2026-01-01T00:00:00.000000000Z' FROM seq`,
				`WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<$1)
				 INSERT INTO content_versions(version_id,node_id,blob_hash,size,mime_type,recorded_at,node_revision,introduced_operation_id,transition_kind)
				 SELECT printf('00000000-0000-4000-8000-%012x',i),i+100,printf('%064x',i),CASE WHEN i%3=0 THEN $2 ELSE 1 END,
				 CASE i%3 WHEN 0 THEN 'message/rfc822' WHEN 1 THEN 'image/jpeg' ELSE 'text/plain' END,
				 '2026-01-01T00:00:00.000000000Z',1,printf('00000000-0000-4000-9000-%012x',i),'content_create' FROM seq`,
				`WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<$1)
				 INSERT INTO extracted_text(blob_hash,extractor,extractor_version,status,text,extracted_at)
				 SELECT printf('%064x',i),'plain-text',1,'ok','synthetic searchable text','2026-01-01T00:00:00.000000000Z' FROM seq WHERE i%3=2`,
			} {
				args := []any{generatedFiles}
				if strings.Contains(query, "$2") {
					args = append(args, emailSize)
				}
				_, err = tx.ExecContext(b.Context(), query, args...)
				require.NoError(b, err)
			}
			_, err = tx.ExecContext(b.Context(), `INSERT INTO tags(id,name,revision) VALUES('00000000-0000-4000-8000-000000000001','synthetic',1)`)
			require.NoError(b, err)
			_, err = tx.ExecContext(b.Context(), `WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<$1)
				INSERT INTO node_tags(node_id,tag_id) SELECT i+100,'00000000-0000-4000-8000-000000000001' FROM seq WHERE i%3=0`, generatedFiles)
			require.NoError(b, err)
			if version == 41 {
				for _, query := range []string{
					`WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<$1)
					 INSERT INTO photo_assets(asset_id,kind,revision,display_file_id,created_at,updated_at)
					 SELECT printf('10000000-0000-4000-8000-%012x',i),'photo',1,printf('20000000-0000-4000-8000-%012x',i),
					 '2026-01-01T00:00:00.000000000Z','2026-01-01T00:00:00.000000000Z' FROM seq WHERE i%3=1`,
					`WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<$1)
					 INSERT INTO photo_files(file_id,asset_id,node_id,role,created_at)
					 SELECT printf('20000000-0000-4000-8000-%012x',i),printf('10000000-0000-4000-8000-%012x',i),i+100,'image',
					 '2026-01-01T00:00:00.000000000Z' FROM seq WHERE i%3=1`,
				} {
					_, err = tx.ExecContext(b.Context(), query, generatedFiles)
					require.NoError(b, err)
				}
				seedEmailBenchmarkCatalog(b, tx, generatedFiles, emailView)
				canonical := photoCanonical(b, photoMetadataField("image.exif.orientation", "image.exif", "Orientation", photoInteger(1)))
				metadata, checksum, err := document.DecodeSourceMetadataV1(canonical)
				require.NoError(b, err)
				fingerprint := fakeHash("ee")
				generation, err := tx.PrepareContext(b.Context(), `INSERT INTO source_metadata_generations(generation_id,source_sha256,contract_version,extractor_fingerprint,canonical_json,checksum,created_at) VALUES(?,?,?,?,?,?,?)`)
				require.NoError(b, err)
				defer func() { _ = generation.Close() }()
				head, err := tx.PrepareContext(b.Context(), `INSERT INTO source_metadata_heads(source_sha256,generation_id,published_at) VALUES(?,?,?)`)
				require.NoError(b, err)
				defer func() { _ = head.Close() }()
				for i := 1; i <= generatedFiles; i += 3 {
					hash := fmt.Sprintf("%064x", i)
					id := sourceMetadataGenerationID(hash, metadata.ContractVersion, fingerprint, checksum)
					_, err = generation.ExecContext(b.Context(), id, hash, metadata.ContractVersion, fingerprint, canonical, checksum, "2026-01-01T00:00:00.000000000Z")
					require.NoError(b, err)
					_, err = head.ExecContext(b.Context(), hash, id, "2026-01-01T00:00:00.000000000Z")
					require.NoError(b, err)
				}
				require.NoError(b, generation.Close())
				require.NoError(b, head.Close())
			}
			var fileCount int
			require.NoError(b, tx.QueryRowContext(b.Context(), `SELECT COUNT(*) FROM nodes WHERE kind='file'`).Scan(&fileCount))
			require.Equal(b, files, fileCount)
			if version == 41 {
				var generations, attachments, heads, bodies, photos int
				require.NoError(b, tx.QueryRowContext(b.Context(), `SELECT
					(SELECT COUNT(*) FROM email_generations), (SELECT COUNT(*) FROM email_attachments),
					(SELECT COUNT(*) FROM email_heads), (SELECT COUNT(*) FROM email_body_results),
					(SELECT COUNT(*) FROM source_metadata_generations)`).Scan(&generations, &attachments, &heads, &bodies, &photos))
				require.Equal(b, generatedFiles/3+1, generations)
				require.Equal(b, generations, attachments)
				require.Equal(b, generations, heads)
				require.Equal(b, generations, bodies)
				require.Equal(b, (generatedFiles+2)/3, photos)
			}
			require.NoError(b, tx.Commit())
			rows, err := db.QueryContext(b.Context(), `PRAGMA foreign_key_check`)
			require.NoError(b, err)
			defer func() { _ = rows.Close() }()
			require.False(b, rows.Next(), "released fixture has a broken foreign key")
			require.NoError(b, rows.Err())
			require.NoError(b, rows.Close())
			_, err = db.ExecContext(b.Context(), `PRAGMA wal_checkpoint(TRUNCATE)`)
			require.NoError(b, err)
			require.NoError(b, db.Close())
			phaseTotals := make(map[string]time.Duration)
			phaseSamples := make(map[string]int)
			otherFrames := make(map[string]time.Duration)
			var openTotal time.Duration
			var recipeOpen time.Duration
			var samples, iterations int
			for b.Loop() {
				b.StopTimer()
				path := filepath.Join(b.TempDir(), "vault.db")
				src, err := os.Open(fixture)
				require.NoError(b, err)
				dst, err := os.Create(path)
				require.NoError(b, err)
				_, err = io.Copy(dst, src)
				require.NoError(b, err)
				require.NoError(b, dst.Close())
				require.NoError(b, src.Close())
				b.StartTimer()
				var s *Store
				var elapsed time.Duration
				if mode == "sampled" {
					var phases map[string]time.Duration
					var frames map[string]time.Duration
					var counts map[string]int
					var count int
					s, elapsed, phases, frames, counts, count, err = sampleBenchmarkOpen(b.Context(), path, driver)
					for name, duration := range phases {
						phaseTotals[name] += duration
					}
					for name, duration := range frames {
						otherFrames[name] += duration
					}
					for name, count := range counts {
						phaseSamples[name] += count
					}
					samples += count
				} else {
					started := time.Now()
					s, err = Open(b.Context(), path, driver)
					elapsed = time.Since(started)
				}
				b.StopTimer()
				require.NoError(b, err)
				require.NoError(b, s.Close())
				if version == 41 && iterations == 0 && os.Getenv("DOCBANK_UPGRADE_BENCH_OLD_RECIPE") == "1" {
					db, err := driver.Open(path, docsqlite.OpenOptions{Access: docsqlite.ReadWriteExisting, TransactionMode: docsqlite.Immediate})
					require.NoError(b, err)
					result, err := db.ExecContext(b.Context(), `UPDATE photo_technical_metadata_state SET projection_recipe='synthetic-old-recipe' WHERE singleton=1`)
					require.NoError(b, err)
					rows, err := result.RowsAffected()
					require.NoError(b, err)
					require.EqualValues(b, 1, rows)
					require.NoError(b, db.Close())
					start := time.Now()
					current, err := Open(b.Context(), path, driver)
					recipeOpen = time.Since(start)
					require.NoError(b, err)
					require.NoError(b, current.Close())
				}
				openTotal += elapsed
				iterations++
				b.StartTimer()
			}
			b.ReportMetric(float64(openTotal.Nanoseconds())/float64(iterations), "open-ns/op")
			if recipeOpen > 0 {
				b.ReportMetric(float64(recipeOpen.Nanoseconds()), "old-recipe-open-ns")
			}
			if mode == "sampled" {
				for name, duration := range phaseTotals {
					b.ReportMetric(float64(duration.Nanoseconds())/float64(iterations), name+"-ns/op")
					b.ReportMetric(float64(phaseSamples[name])/float64(iterations), name+"-samples/op")
					if phaseSamples[name] < 3*iterations {
						b.Logf("%s: under 150 ms per open", name)
					}
				}
				b.ReportMetric(float64(samples)/float64(iterations), "samples/op")
				b.ReportMetric(50, "boundary-ms")
				b.Log("sampling cadence: 50 ms; phase boundaries: ±50 ms")
				otherPercent := 100 * float64(phaseTotals["other"]) / float64(openTotal)
				b.ReportMetric(otherPercent, "other-percent")
				for frame, duration := range otherFrames {
					b.Logf("other: %s: %s", frame, duration)
				}
				if otherPercent > 2 {
					b.Fatalf("phase attribution invalid: other is %.2f%%", otherPercent)
				}
			}

			b.ReportMetric(float64(files), "files")
			if version == 41 {
				b.ReportMetric(float64(generatedFiles/3+1), "email-generations")
				b.ReportMetric(float64((generatedFiles+2)/3), "photo-generations")
			} else {
				b.ReportMetric(0, "email-generations")
				b.ReportMetric(0, "photo-generations")
			}
		})
	}
}

// seedEmailBenchmarkCatalog keeps the seed's decoded MIME evidence and part
// blobs while giving each generated email its own source and catalog identity.
func seedEmailBenchmarkCatalog(b *testing.B, tx *sql.Tx, files int, seed EmailMetadataView) {
	b.Helper()
	ctx := b.Context()
	queries := []string{
		`INSERT INTO email_generations(generation_id,source_sha256,source_size,recipe_fingerprint,canonical_json,checksum,created_at) VALUES(?,?,?,?,?,?,?)`,
		`INSERT INTO email_part_artifacts(generation_id,part_path,role,blob_hash,size) SELECT ?,part_path,role,blob_hash,size FROM email_part_artifacts WHERE generation_id=?`,
		`INSERT INTO email_attachments(attachment_id,content_version_id,generation_id,attached_at) VALUES(?,?,?,?)`,
		`INSERT INTO email_heads(content_version_id,attachment_id,published_at) VALUES(?,?,?)`,
		`INSERT INTO email_body_results(email_attachment_id,body_recipe_fingerprint,state,part_path,rendition_attachment_id,reason) SELECT ?,body_recipe_fingerprint,state,part_path,rendition_attachment_id,reason FROM email_body_results WHERE email_attachment_id=?`,
	}
	statements := make([]*sql.Stmt, len(queries))
	for i, query := range queries {
		statement, err := tx.PrepareContext(ctx, query)
		require.NoError(b, err)
		defer func() { _ = statement.Close() }()
		statements[i] = statement
	}
	const at = "2026-01-01T00:00:00.000000000Z"
	evidence := seed.Evidence
	for i := 3; i <= files; i += 3 {
		evidence.Source.SHA256 = fmt.Sprintf("%064x", i)
		canonical, checksum, err := document.MarshalEmailV1(evidence)
		require.NoError(b, err)
		generationID, err := document.EmailGenerationID(evidence, checksum)
		require.NoError(b, err)
		versionID := fmt.Sprintf("00000000-0000-4000-8000-%012x", i)
		attachmentID, err := document.EmailAttachmentID(versionID, generationID)
		require.NoError(b, err)
		for position, args := range [][]any{
			{generationID, evidence.Source.SHA256, evidence.Source.Size, seed.Generation.RecipeFingerprint, canonical, checksum, at},
			{generationID, seed.Generation.ID},
			{attachmentID, versionID, generationID, at},
			{versionID, attachmentID, at},
			{attachmentID, seed.Attachment.ID},
		} {
			_, err := statements[position].ExecContext(ctx, args...)
			require.NoError(b, err)
		}
	}
	for _, statement := range statements {
		require.NoError(b, statement.Close())
	}
}

type benchmarkOpenResult struct {
	store *Store
	end   time.Time
	err   error
}

//go:noinline
func benchmarkOpen(ctx context.Context, path string, driver docsqlite.Driver, started chan<- time.Time, done chan<- benchmarkOpenResult) {
	started <- time.Now()
	store, err := Open(ctx, path, driver)
	end := time.Now()
	done <- benchmarkOpenResult{store: store, end: end, err: err}
}

func sampleBenchmarkOpen(ctx context.Context, path string, driver docsqlite.Driver) (*Store, time.Duration, map[string]time.Duration, map[string]time.Duration, map[string]int, int, error) {
	started := make(chan time.Time)
	done := make(chan benchmarkOpenResult, 1)
	go benchmarkOpen(ctx, path, driver, started, done)
	start := <-started
	last := start
	phase := ""
	frame := ""
	phases := make(map[string]time.Duration)
	other := make(map[string]time.Duration)
	phaseSamples := make(map[string]int)
	count := 0
	add := func(until time.Time) {
		elapsed := until.Sub(last)
		phases[phase] += elapsed
		if phase == "other" {
			other[frame] += elapsed
		}
		last = until
	}
	finish := func(result benchmarkOpenResult) (*Store, time.Duration, map[string]time.Duration, map[string]time.Duration, map[string]int, int, error) {
		if count == 0 {
			if result.store != nil {
				_ = result.store.Close()
			}
			if result.err != nil {
				return nil, 0, nil, nil, nil, 0, fmt.Errorf("sampler did not observe Open: %w", result.err)
			}
			return nil, 0, nil, nil, nil, 0, errors.New("sampler did not observe Open")
		}
		add(result.end)
		return result.store, result.end.Sub(start), phases, other, phaseSamples, count, result.err
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case result := <-done:
			return finish(result)
		case <-ticker.C:
			var stacks bytes.Buffer
			if err := pprof.Lookup("goroutine").WriteTo(&stacks, 2); err != nil {
				result := <-done
				if result.store != nil {
					_ = result.store.Close()
				}
				return nil, 0, nil, nil, nil, 0, fmt.Errorf("write goroutine profile: %w", err)
			}
			now := time.Now()
			select {
			case result := <-done:
				return finish(result)
			default:
			}
			current, top := benchmarkOpenPhase(stacks.String())
			if current == "" {
				continue
			}
			if count == 0 {
				// Attribute from Open's entry, including the first sampling interval.
				phase, frame = current, top
			}
			add(now)
			phase, frame = current, top
			phaseSamples[current]++
			count++
		}
	}
}

// benchmarkOpenPhase finds the sampled Open goroutine and its innermost
// recognized phase. Other stacks are kept by top frame for the coverage gate.
func benchmarkOpenPhase(stacks string) (string, string) {
	for stack := range strings.SplitSeq(stacks, "\n\n") {
		if !strings.Contains(stack, "/internal/store.benchmarkOpen(") {
			continue
		}
		lines := strings.Split(stack, "\n")
		top := "unknown"
		if len(lines) > 1 {
			top = strings.TrimSpace(lines[1])
		}
		contains := func(name string) bool { return strings.Contains(stack, name+"(") }
		switch {
		case contains("importUpgradeJSONL"):
			for _, phase := range []struct{ name, bucket string }{
				{"importMetadataLines", "import-records"},
				{"backfillPhotoSourcesTx", "import-photo-backfill"},
				{"refreshPhotoTechnicalMetadataTx", "import-photo-projection"},
				{"validateMetadataState", "import-validation"},
				{"rebuildImportedTextExtractionStateTx", "import-text-state"},
				{"markImportedSupersededLexicalGenerationsTx", "import-lexical-state"},
			} {
				if contains(phase.name) {
					return phase.bucket, top
				}
			}
			return "import-other", top
		case contains("writeUpgradeJSONL"):
			if contains("validateMetadataStateWithVaultIdentity") {
				return "export-validation", top
			}
			return "export", top
		case contains("restoreV090PhysicalCatalog"), contains("restoreV41SourceState"):
			return "restore", top
		case contains("MigrateLegacyPlainText") && contains("cutoverReleasedDatabase"):
			return "stage-text", top
		case contains("ValidateMetadata"):
			return "validation", top
		case contains("publishReleasedUpgrade"):
			return "publish", top
		case contains("classifyDatabaseSchema"), contains("openReleasedSource"):
			return "detect", top
		case contains("openCurrentStore"):
			if contains("cutoverReleasedDatabase") {
				return "stage-create", top
			}
			return "post-open", top
		case contains("MigrateLegacyPlainText"), contains("refreshPhotoTechnicalMetadata"):
			return "post-open", top
		case contains("Checkpoint"), contains("syncRegularFile"), contains("syncUpgradeDirectory"), contains("removeUpgradeFileSetSidecars"):
			return "checkpoint-sync", top
		default:
			return "other", top
		}
	}
	return "", ""
}
