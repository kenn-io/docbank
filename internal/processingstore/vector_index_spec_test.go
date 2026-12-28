package processingstore_test

import (
	"bytes"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/store/pgschema"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vectorindex"
)

const requireEverystateEnv = "DOCBANK_REQUIRE_EVERYSTATE"

func lookupEverystate(tb testing.TB) (string, bool) {
	tb.Helper()
	path, err := exec.LookPath("everystate")
	if err == nil {
		return path, true
	}
	if os.Getenv(requireEverystateEnv) != "" {
		require.FailNowf(tb, "everystate is required but not on PATH", "run mise install: %v", err)
	}
	return "", false
}

func runEverystate(tb testing.TB, dir string, args ...string) (int, string) {
	tb.Helper()
	path, ok := lookupEverystate(tb)
	if !ok {
		tb.Skip("everystate is not on PATH; run mise install to check TLA+ specs")
	}
	return execEverystate(tb, path, dir, args...)
}

func execEverystate(tb testing.TB, path, dir string, args ...string) (int, string) {
	tb.Helper()
	cmd := exec.CommandContext(tb.Context(), path, args...)
	cmd.Dir = dir
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return exit.ExitCode(), out.String()
	}
	require.NoError(tb, err, "run everystate")
	return 0, out.String()
}

// TestVectorIndexLifecycleSpec model-checks VectorIndexLifecycle.tla with
// everystate: the production protocol must pass all invariants, and removing
// any one guard (generation-scoped sets, revision fencing, or reclaim
// reservation) must fail on the named safety invariant.
func TestVectorIndexLifecycleSpec(t *testing.T) {
	t.Parallel()
	const specDir = "testdata/spec"
	const spec = "VectorIndexLifecycle.tla"

	t.Run("production protocol", func(t *testing.T) {
		t.Parallel()
		code, out := runEverystate(t, specDir, "-config", "VectorIndexLifecycle.cfg", spec)
		assert.Equal(t, 0, code, "production protocol violated an invariant:\n%s", out)
	})
	for _, tc := range []struct {
		name      string
		config    string
		invariant string
	}{
		{"per-space sets corrupt leased generation", "VectorIndexLifecyclePerSpaceSets.cfg", "NoCorruptRead"},
		{"missing revision fence allows ABA read", "VectorIndexLifecycleNoRevisionFence.cfg", "NoCorruptRead"},
		{"missing reclaim reserve races publish", "VectorIndexLifecycleNoReclaimReserve.cfg", "HeadIntact"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			code, out := runEverystate(t, specDir, "-config", tc.config, spec)
			assert.Equal(t, 12, code, "expected invariant violation for %s:\n%s", tc.config, out)
			assert.Contains(t, out, tc.invariant, "expected %s violation:\n%s", tc.invariant, out)
		})
	}
}

type everystateTrace struct {
	lines []map[string]any
}

func (tr *everystateTrace) observe(action string, state map[string]any) {
	line := map[string]any{"state": state}
	if action != "" {
		line["action"] = action
	}
	tr.lines = append(tr.lines, line)
}

func (tr *everystateTrace) conform(tb testing.TB, config string, hidden int) {
	tb.Helper()
	path, ok := lookupEverystate(tb)
	if !ok {
		return
	}
	var buf bytes.Buffer
	for _, line := range tr.lines {
		encoded, err := json.Marshal(line)
		require.NoError(tb, err)
		buf.Write(encoded)
		buf.WriteByte('\n')
	}
	file := filepath.Join(tb.TempDir(), "trace.jsonl")
	require.NoError(tb, os.WriteFile(file, buf.Bytes(), 0o600))
	code, out := execEverystate(tb, path, "testdata/spec", "conform", "-hidden", strconv.Itoa(hidden), "-config", config, "-trace", file, "VectorIndexLifecycle.tla")
	assert.Equal(tb, 0, code, "store execution diverged from VectorIndexLifecycle.tla:\n%s\n%s", buf.String(), out)
}

// checkVectorIndexLifecycleConform drives real SQLite and PostgreSQL stores
// through lease + full rebuild + reclaim + in-place stale read and validates
// the observed database state against VectorIndexLifecycle.tla with everystate
// conform.
func checkVectorIndexLifecycleConform(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	ctx := t.Context()
	now := time.Now().UTC()
	d := storetest.NewVectorIndexDocuments(t, open, 2)
	s1ID, s2ID := d.Rows[0].SetID, d.Rows[1].SetID
	// Find node ID for the second document so we can trash/restore s2 cleanly.
	var node2ID int64
	require.NoError(t, d.S.DB.QueryRowContext(ctx, `SELECT n.id FROM nodes n
		JOIN embedding_sets e ON e.content_version_id=n.current_version_id
		WHERE e.vector_set_id=$1`, s2ID).Scan(&node2ID))
	vecs := map[string][][]float32{
		s1ID: {storetest.VectorIndexQuery(1, 0)},
		s2ID: {storetest.VectorIndexQuery(0, 1)},
	}
	g1 := storetest.PublishVectorIndexForTest(t, d.S, d.Space, now, storetest.VectorIndexPublish{Vectors: vecs})
	genNames := map[string]string{g1.ID: "g1"}
	setNames := map[string]string{s1ID: "s1", s2ID: "s2"}
	// Remember (generation -> set_key -> set alias) before deletion so we can
	// observe Kit's physical chunk/stamp tables even after vector_index_sets
	// rows are removed.
	knownSetKeys := map[string]map[int64]string{}

	observe := func(leasedGen string, readOutcome string) map[string]any {
		var headID, headSum string
		err := d.S.DB.QueryRowContext(ctx, `SELECT generation_id, source_manifest_checksum FROM vector_index_heads WHERE vector_space_id=$1`, d.Space).Scan(&headID, &headSum)
		require.NoError(t, err)
		genExists := map[string]bool{"g1": false, "g2": false}
		reclaiming := map[string]bool{"g1": false, "g2": false}
		kitData := map[string][]string{"g1": {}, "g2": {}}
		rows, err := d.S.DB.QueryContext(ctx, `SELECT generation_id, reclaiming FROM vector_index_generations WHERE vector_space_id=$1`, d.Space)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var gid string
			var rec int64
			require.NoError(t, rows.Scan(&gid, &rec))
			if alias, ok := genNames[gid]; ok {
				genExists[alias] = true
				reclaiming[alias] = rec != 0
			}
		}
		require.NoError(t, rows.Err())
		srows, err := d.S.DB.QueryContext(ctx, `SELECT generation_id, vector_set_id, set_key FROM vector_index_sets WHERE vector_space_id=$1`, d.Space)
		require.NoError(t, err)
		defer func() { _ = srows.Close() }()
		for srows.Next() {
			var gid, sid string
			var setKey int64
			require.NoError(t, srows.Scan(&gid, &sid, &setKey))
			if ga, ok := genNames[gid]; ok {
				if sa, ok2 := setNames[sid]; ok2 {
					if knownSetKeys[ga] == nil {
						knownSetKeys[ga] = map[int64]string{}
					}
					knownSetKeys[ga][setKey] = sa
				}
			}
		}
		require.NoError(t, srows.Err())
		for gid, ga := range genNames {
			stamped := map[string]bool{}
			chunked := map[string]bool{}
			addTo := func(dst map[string]bool, docKey int64) {
				if sa, ok := knownSetKeys[ga][docKey]; ok {
					dst[sa] = true
				} else {
					dst[fmt.Sprintf("unknown_%d", docKey)] = true
				}
			}
			if d.S.PostgresSchema != "" {
				var kitID int64
				err := d.S.DB.QueryRowContext(ctx, `SELECT id FROM vector_store_generations WHERE gen_key=$1`, gid).Scan(&kitID)
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				require.NoError(t, err)
				require.NoError(t, corestore.QueryRows(ctx, d.S.DB, `SELECT DISTINCT doc_key FROM vector_store_stamps WHERE generation_id=$1`, []any{kitID}, func(r *sql.Rows) error {
					var key int64
					if err := r.Scan(&key); err != nil {
						return err
					}
					addTo(stamped, key)
					return nil
				}))
				chunkTable := pgx.Identifier{pgschema.VectorSchema(d.S.PostgresSchema), fmt.Sprintf("vector_store_chunks_g%d", kitID)}.Sanitize()
				var exists bool
				require.NoError(t, d.S.DB.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, chunkTable).Scan(&exists))
				if exists {
					require.NoError(t, corestore.QueryRows(ctx, d.S.DB, `SELECT DISTINCT doc_key FROM `+chunkTable, nil, func(r *sql.Rows) error {
						var key int64
						if err := r.Scan(&key); err != nil {
							return err
						}
						addTo(chunked, key)
						return nil
					}))
				}
			} else {
				var ord int64
				err := d.S.DB.QueryRowContext(ctx, `SELECT ordinal FROM vector_store_generations WHERE gen_key=$1`, gid).Scan(&ord)
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				require.NoError(t, err)
				require.NoError(t, corestore.QueryRows(ctx, d.S.DB, `SELECT DISTINCT doc_key FROM vector_store_stamps WHERE ordinal=$1`, []any{ord}, func(r *sql.Rows) error {
					var key int64
					if err := r.Scan(&key); err != nil {
						return err
					}
					addTo(stamped, key)
					return nil
				}))
				require.NoError(t, corestore.QueryRows(ctx, d.S.DB, `SELECT DISTINCT doc_key FROM vector_store_chunks WHERE ordinal=$1`, []any{ord}, func(r *sql.Rows) error {
					var key int64
					if err := r.Scan(&key); err != nil {
						return err
					}
					addTo(chunked, key)
					return nil
				}))
				var vecTable string
				vecName := fmt.Sprintf("vector_store_v%d", ord)
				err = d.S.DB.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE name=$1`, vecName).Scan(&vecTable)
				if err == nil {
					var vecRows int
					require.NoError(t, d.S.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+vecName).Scan(&vecRows))
					if vecRows > 0 && len(stamped) == 0 && len(chunked) == 0 {
						chunked["orphan_vec"] = true
					}
				} else {
					require.ErrorIs(t, err, sql.ErrNoRows)
				}
			}
			// Stamps and physical chunk rows must agree on which sets are stored.
			assert.Equal(t, stamped, chunked, "Kit stamps and chunks diverged for generation %s", ga)
			for sa := range stamped {
				kitData[ga] = append(kitData[ga], sa)
			}
			slices.Sort(kitData[ga])
		}
		return map[string]any{
			"head":         genNames[headID],
			"headUpdating": headSum == "",
			"genExists":    genExists,
			"reclaiming":   reclaiming,
			"kitData":      kitData,
			"leasedGen":    leasedGen,
			"readOutcome":  readOutcome,
		}
	}

	var trace everystateTrace
	trace.observe("", observe("none", "none"))

	// 1. Lease g1, trash s2, full-rebuild g2 step by step, verify g1 still reads s2 cleanly.
	lease1, err := d.S.AcquireVectorIndexGeneration(ctx, d.Space, "reader", now.Add(time.Second), time.Hour)
	require.NoError(t, err)
	trace.observe("AcquireLease", observe("g1", "none"))
	view1, err := d.S.OpenVectorIndexView(ctx, lease1.Generation)
	require.NoError(t, err)

	storetest.MustTrash(t, d.S, node2ID, corestore.UnconditionalRev)
	source1, err := d.S.CaptureVectorIndexSource(ctx, d.Space)
	require.NoError(t, err)
	claim1, acquired, err := d.S.ClaimVectorIndexBuild(ctx, d.Space, source1.ManifestChecksum, "builder-1", now.Add(2*time.Second), time.Hour)
	require.NoError(t, err)
	require.True(t, acquired)
	update1, err := d.S.PrepareVectorIndexUpdate(ctx, claim1, source1, true, now.Add(2*time.Second))
	require.NoError(t, err)
	genNames[update1.GenerationID] = "g2"
	trace.observe("PrepareRebuild", observe("g1", "none"))
	require.NoError(t, d.S.SaveVectorIndexSets(ctx, claim1, update1.GenerationID, []processingstore.IndexedVectorSet{
		{VectorSetID: s1ID, Set: document.VectorSetV1{VectorSpaceFingerprint: d.Space, Vectors: vecs[s1ID]}},
	}, now.Add(2*time.Second)))
	trace.observe("SaveSet", observe("g1", "none"))
	_, err = d.S.PublishVectorIndexGeneration(ctx, claim1, update1.GenerationID, now.Add(2*time.Second))
	require.NoError(t, err)
	trace.observe("Publish", observe("g1", "none"))

	hits, err := view1.SearchRows(ctx, storetest.VectorIndexQuery(0, 1), []vectorindex.RowIdentity{d.Rows[1]})
	require.NoError(t, err)
	require.Len(t, hits, 1)
	trace.observe("ReadLeased", observe("g1", "ok"))

	require.NoError(t, d.S.ReleaseVectorIndexGeneration(ctx, lease1.ID, lease1.FencingToken, now.Add(3*time.Second)))
	trace.observe("ReleaseLease", observe("none", "none"))

	removed, err := d.S.ReclaimVectorIndexGenerations(ctx, now.Add(4*time.Second))
	require.NoError(t, err)
	require.Equal(t, 1, removed)
	trace.observe("DeleteReclaimedMeta", observe("none", "none"))

	// 2. Lease g2, restore s2, update g2 in place step by step, verify leased view gets stale_index.
	lease2, err := d.S.AcquireVectorIndexGeneration(ctx, d.Space, "reader-2", now.Add(5*time.Second), time.Hour)
	require.NoError(t, err)
	trace.observe("AcquireLease", observe("g2", "none"))
	view2, err := d.S.OpenVectorIndexView(ctx, lease2.Generation)
	require.NoError(t, err)

	_, _, err = d.S.Restore(ctx, node2ID, corestore.UnconditionalRev)
	require.NoError(t, err)
	source2, err := d.S.CaptureVectorIndexSource(ctx, d.Space)
	require.NoError(t, err)
	claim2, acquired, err := d.S.ClaimVectorIndexBuild(ctx, d.Space, source2.ManifestChecksum, "builder-2", now.Add(6*time.Second), time.Hour)
	require.NoError(t, err)
	require.True(t, acquired)
	update2, err := d.S.PrepareVectorIndexUpdate(ctx, claim2, source2, false, now.Add(6*time.Second))
	require.NoError(t, err)
	trace.observe("PrepareInPlace", observe("g2", "none"))
	require.NoError(t, d.S.SaveVectorIndexSets(ctx, claim2, update2.GenerationID, []processingstore.IndexedVectorSet{
		{VectorSetID: s2ID, Set: document.VectorSetV1{VectorSpaceFingerprint: d.Space, Vectors: vecs[s2ID]}},
	}, now.Add(6*time.Second)))
	trace.observe("SaveSet", observe("g2", "none"))
	_, err = d.S.PublishVectorIndexGeneration(ctx, claim2, update2.GenerationID, now.Add(6*time.Second))
	require.NoError(t, err)
	trace.observe("Publish", observe("g2", "none"))

	_, err = view2.SearchRows(ctx, storetest.VectorIndexQuery(1, 0), []vectorindex.RowIdentity{d.Rows[0]})
	require.ErrorIs(t, err, processingstore.ErrVectorIndexSourceStale)
	trace.observe("ReadLeased", observe("g2", "stale"))

	require.NoError(t, d.S.ReleaseVectorIndexGeneration(ctx, lease2.ID, lease2.FencingToken, now.Add(7*time.Second)))
	trace.observe("ReleaseLease", observe("none", "none"))

	trace.conform(t, "VectorIndexLifecycle.cfg", 2)
}
