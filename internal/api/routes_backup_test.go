package api_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/backup"
	"go.kenn.io/kit/packstore"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/backupapp"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/store"
)

func decodeBackupEvents(t *testing.T, body string) []api.BackupCreateEvent {
	t.Helper()
	decoder := jsontext.NewDecoder(strings.NewReader(body))
	var events []api.BackupCreateEvent
	for {
		var event api.BackupCreateEvent
		err := json.UnmarshalDecode(decoder, &event)
		if errors.Is(err, io.EOF) {
			return events
		}
		require.NoError(t, err)
		events = append(events, event)
	}
}

func decodeBackupVerifyEvents(t *testing.T, body string) []api.BackupVerifyEvent {
	t.Helper()
	decoder := jsontext.NewDecoder(strings.NewReader(body))
	var events []api.BackupVerifyEvent
	for {
		var event api.BackupVerifyEvent
		err := json.UnmarshalDecode(decoder, &event)
		if errors.Is(err, io.EOF) {
			return events
		}
		require.NoError(t, err)
		events = append(events, event)
	}
}

func decodeBackupRestoreEvents(t *testing.T, body string) []api.BackupRestoreEvent {
	t.Helper()
	decoder := jsontext.NewDecoder(strings.NewReader(body))
	var events []api.BackupRestoreEvent
	for {
		var event api.BackupRestoreEvent
		err := json.UnmarshalDecode(decoder, &event)
		if errors.Is(err, io.EOF) {
			return events
		}
		require.NoError(t, err)
		events = append(events, event)
	}
}

func TestBackupSnapshots(t *testing.T) {
	t.Parallel()
	repoPath := filepath.Join(t.TempDir(), "repo")
	ts, s := newTestServer(t, func(d *api.Deps) { d.Cfg.Backup.Repo = repoPath })
	createFileWithContent(t, ts, s, "/contract.txt", "backup through the daemon")

	resp, body := do(t, ts, http.MethodPost, "/api/v1/backup/init", nil, map[string]any{})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var repository api.BackupRepository
	require.NoError(t, json.Unmarshal([]byte(body), &repository))
	assert.NotEmpty(t, repository.ID)
	assert.Equal(t, repoPath, repository.Path)

	resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/snapshots", nil,
		map[string]any{"tag": "first", "jobs": 1})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var snapshot api.BackupSnapshot
	require.NoError(t, json.Unmarshal([]byte(body), &snapshot))
	assert.NotEmpty(t, snapshot.ID)
	assert.Empty(t, snapshot.ParentID)
	assert.Equal(t, "first", snapshot.Tag)
	assert.Equal(t, backupapp.MetadataFormat, snapshot.MetadataFormat)
	assert.Equal(t, int64(1), snapshot.Files)
	assert.Equal(t, int64(1), snapshot.Blobs)
	require.NotNil(t, snapshot.Coverage)
	resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/snapshots", nil,
		map[string]any{"tag": "second", "jobs": 1})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var second api.BackupSnapshot
	require.NoError(t, json.Unmarshal([]byte(body), &second))
	assert.Equal(t, snapshot.ID, second.ParentID)

	repo, err := backup.Open(repoPath)
	require.NoError(t, err)
	resp, body = get(t, ts, "/api/v1/backup/snapshots", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var listed api.BackupSnapshotList
	require.NoError(t, json.Unmarshal([]byte(body), &listed))
	require.NotNil(t, listed.Repository)
	assert.Equal(t, repository, *listed.Repository)
	require.Len(t, listed.Items, 2)
	assert.Equal(t, snapshot.ID, listed.Items[0].ID)
	assert.Equal(t, snapshot.Coverage, listed.Items[0].Coverage)
	assert.Equal(t, second.ID, listed.Items[1].ID)

	verified, err := backup.Verify(t.Context(), repo, backupapp.New("test"), backup.VerifyOptions{})
	require.NoError(t, err)
	assert.Empty(t, verified.Problems)
}

func TestBackupRoutesValidateRepositoryAndReportLock(t *testing.T) {
	t.Parallel()
	ts, _ := newTestServer(t, nil)
	resp, body := get(t, ts, "/api/v1/backup/snapshots", nil)
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body, `"code":"backup_repository"`)
	assert.Contains(t, body, "no backup repository configured; pass repo or set [backup] repo in config.toml")

	resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/init", nil,
		map[string]any{"repo": "relative/repo"})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body, `"code":"validation"`)

	repoPath := filepath.Join(t.TempDir(), "repo")
	resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/init", nil,
		map[string]any{"repo": repoPath})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	resp, body = get(t, ts, "/api/v1/backup/snapshots?repo="+url.QueryEscape(repoPath), nil)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var listed api.BackupSnapshotList
	require.NoError(t, json.Unmarshal([]byte(body), &listed))
	assert.Empty(t, listed.Items,
		"the explicit repo query must work without a configured backup repository")
	repo, err := backup.Open(repoPath)
	require.NoError(t, err)
	lock, err := repo.AcquireExclusiveLock("test", false)
	require.NoError(t, err)
	t.Cleanup(func() { _ = lock.Release() })

	resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/snapshots", nil,
		map[string]any{"repo": repoPath})
	assert.Equal(t, http.StatusConflict, resp.StatusCode)
	assert.Contains(t, body, `"code":"backup_locked"`)
	resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/prune", nil, map[string]any{"repo": repoPath})
	assert.Equal(t, http.StatusConflict, resp.StatusCode)
	var problem api.Error
	require.NoError(t, json.Unmarshal([]byte(body), &problem))
	assert.Equal(t, "backup_locked", problem.Code)
	assert.Nil(t, problem.BackupPrune)

	resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/snapshots/stream", nil,
		map[string]any{"repo": repoPath})
	assert.Equal(t, http.StatusOK, resp.StatusCode,
		"streaming errors are terminal events after response headers commit")
	events := decodeBackupEvents(t, body)
	require.Len(t, events, 1)
	require.NotNil(t, events[0].Error)
	assert.Equal(t, "error", events[0].Type)
	assert.Equal(t, "backup_locked", events[0].Error.Code)

	resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/verify", nil,
		map[string]any{"repo": repoPath})
	assert.Equal(t, http.StatusConflict, resp.StatusCode)
	assert.Contains(t, body, `"code":"backup_locked"`)
}

func TestBackupCreateProgressStreamEndsWithResult(t *testing.T) {
	t.Parallel()
	repoPath := filepath.Join(t.TempDir(), "repo")
	ts, s := newTestServer(t, func(d *api.Deps) { d.Cfg.Backup.Repo = repoPath })
	createFileWithContent(t, ts, s, "/stream.txt", "visible work")

	resp, body := do(t, ts, http.MethodPost, "/api/v1/backup/init", nil, map[string]any{})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/snapshots/stream", nil,
		map[string]any{"tag": "streamed", "jobs": 1})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	assert.Contains(t, resp.Header.Get("Content-Type"), "application/x-ndjson")
	assert.Equal(t, "no-store", resp.Header.Get("Cache-Control"))

	events := decodeBackupEvents(t, body)
	require.NotEmpty(t, events)
	finalStages := map[string]bool{}
	for i, event := range events[:len(events)-1] {
		assert.Equal(t, "progress", event.Type, "event %d", i)
		require.NotNil(t, event.Progress)
		if event.Progress.Final {
			finalStages[event.Progress.Stage] = true
		}
	}
	for _, stage := range []string{"freeze", "metadata", "attachments", "seal"} {
		assert.True(t, finalStages[stage], "stage %q emitted a final event", stage)
	}
	terminal := events[len(events)-1]
	assert.Equal(t, "result", terminal.Type)
	require.NotNil(t, terminal.Snapshot)
	assert.Equal(t, "streamed", terminal.Snapshot.Tag)
	assert.Equal(t, int64(1), terminal.Snapshot.Files)
}

func TestBackupVerifySelectionAndProgressStream(t *testing.T) { //nolint:paralleltest // locks the per-user target-lock registry that every docbank process shares
	repoPath := filepath.Join(t.TempDir(), "repo")
	ts, s := newTestServer(t, func(d *api.Deps) { d.Cfg.Backup.Repo = repoPath })
	createFileWithContent(t, ts, s, "/verified.txt", "read every byte")

	resp, body := do(t, ts, http.MethodPost, "/api/v1/backup/init", nil, map[string]any{})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/snapshots", nil,
		map[string]any{"tag": "first", "jobs": 1})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var first api.BackupSnapshot
	require.NoError(t, json.Unmarshal([]byte(body), &first))
	resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/snapshots", nil,
		map[string]any{"tag": "second", "jobs": 1})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)

	resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/verify", nil,
		map[string]any{"snapshot_id": first.ID, "jobs": 1})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var report api.BackupVerifyReport
	require.NoError(t, json.Unmarshal([]byte(body), &report))
	assert.Equal(t, []string{first.ID}, report.Snapshots)
	assert.Positive(t, report.BlobsChecked)
	assert.Positive(t, report.BytesRead)
	assert.Empty(t, report.Problems)

	resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/verify/stream", nil,
		map[string]any{"all": true, "quick": true})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	assert.Contains(t, resp.Header.Get("Content-Type"), "application/x-ndjson")
	assert.Equal(t, "no-store", resp.Header.Get("Cache-Control"))
	events := decodeBackupVerifyEvents(t, body)
	require.GreaterOrEqual(t, len(events), 2)
	terminal := events[len(events)-1]
	assert.Equal(t, "result", terminal.Type)
	require.NotNil(t, terminal.Report)
	assert.Len(t, terminal.Report.Snapshots, 2)
	assert.Positive(t, terminal.Report.BytesRead,
		"quick verification still reads the authoritative metadata object")
	assert.Empty(t, terminal.Report.Problems)
	require.NotNil(t, events[len(events)-2].Progress)
	assert.True(t, events[len(events)-2].Progress.Final)
	assert.Equal(t, "verify", events[len(events)-2].Progress.Stage)

	resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/verify", nil,
		map[string]any{"all": true, "snapshot_id": first.ID})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body, `"code":"validation"`)

	repo, err := backup.Open(repoPath)
	require.NoError(t, err)
	manifest, err := repo.LoadManifest(first.ID)
	require.NoError(t, err)
	futureManifest := *manifest
	futureManifest.Stats = jsontext.Value(`{"coverage":{"version":2}}`)
	futureID, err := repo.WriteManifest(&futureManifest)
	require.NoError(t, err)
	resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/verify", nil,
		map[string]any{"snapshot_id": futureID, "quick": true})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	require.NoError(t, json.Unmarshal([]byte(body), &report))
	assert.Equal(t, []string{futureID}, report.Snapshots)
	require.NotEmpty(t, report.Problems)
	assert.Equal(t, futureID, report.Problems[0].SnapshotID)
	require.NotEmpty(t, manifest.NewPacks)
	packID := manifest.NewPacks[0]
	packPath := repo.Path("packs", packID[:2], packID+packstore.PackExt)
	packBytes, err := os.ReadFile(packPath)
	require.NoError(t, err)
	packBytes[len(packBytes)/3] ^= 1
	require.NoError(t, os.WriteFile(packPath, packBytes, 0o600))

	resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/verify", nil,
		map[string]any{"snapshot_id": first.ID, "jobs": 1})
	require.Equal(t, http.StatusOK, resp.StatusCode, body,
		"integrity findings belong in the complete report")
	require.NoError(t, json.Unmarshal([]byte(body), &report))
	assert.NotEmpty(t, report.Problems)
	assert.Equal(t, first.ID, report.Problems[0].SnapshotID)

	corruptTarget := filepath.Join(t.TempDir(), "corrupt-restore")
	resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/restore/stream", nil,
		map[string]any{"target": corruptTarget, "snapshot_id": first.ID, "jobs": 1})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	restoreEvents := decodeBackupRestoreEvents(t, body)
	require.NotEmpty(t, restoreEvents)
	terminalRestore := restoreEvents[len(restoreEvents)-1]
	assert.Equal(t, "error", terminalRestore.Type)
	require.NotNil(t, terminalRestore.Error)
	_, err = os.Stat(filepath.Join(corruptTarget, "docbank.db"))
	require.ErrorIs(t, err, os.ErrNotExist,
		"corrupt source must not publish a restored database")
}

func TestBackupRestoreProgressProofAndConfinement(t *testing.T) { //nolint:paralleltest // locks the per-user target-lock registry that every docbank process shares
	repoPath := filepath.Join(t.TempDir(), "repo")
	ts, live := newTestServer(t, func(d *api.Deps) { d.Cfg.Backup.Repo = repoPath })
	createFileWithContent(t, ts, live, "/restored.txt", "packed recovery proof")

	resp, body := do(t, ts, http.MethodPost, "/api/v1/backup/init", nil, map[string]any{})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/snapshots", nil,
		map[string]any{"tag": "recover", "jobs": 1})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var snapshot api.BackupSnapshot
	require.NoError(t, json.Unmarshal([]byte(body), &snapshot))

	target := filepath.Join(t.TempDir(), "restored")
	resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/restore/stream", nil,
		map[string]any{"target": target, "snapshot_id": snapshot.ID, "jobs": 1})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	events := decodeBackupRestoreEvents(t, body)
	require.NotEmpty(t, events)
	finalStages := map[string]bool{}
	for _, event := range events[:len(events)-1] {
		if event.Progress != nil && event.Progress.Final {
			finalStages[event.Progress.Stage] = true
		}
	}
	for _, stage := range []string{
		"metadata", "attachments", "integrity_check", "restore_stats",
	} {
		assert.True(t, finalStages[stage], "stage %q emitted a final event", stage)
	}
	terminal := events[len(events)-1]
	assert.Equal(t, "result", terminal.Type)
	require.NotNil(t, terminal.Report)
	report := terminal.Report
	assert.Equal(t, snapshot.ID, report.SnapshotID)
	targetInfo, err := os.Stat(target)
	require.NoError(t, err)
	reportedTargetInfo, err := os.Stat(report.Target)
	require.NoError(t, err)
	assert.True(t, os.SameFile(targetInfo, reportedTargetInfo),
		"report target must identify the requested directory")
	assert.Equal(t, int64(1), report.DocumentBlobs)
	assert.Equal(t, int64(1), report.PackedBlobs)
	assert.Zero(t, report.LooseBlobs)
	assert.Positive(t, report.Packs)
	assert.True(t, report.Proof.ContentVerified)
	assert.True(t, report.Proof.SQLiteIntegrity)
	assert.True(t, report.Proof.ManifestStats)

	restoredStore, err := store.Open(t.Context(), filepath.Join(target, "docbank.db"))
	require.NoError(t, err)
	restoredBlobs, err := blob.New(store.NewPackCatalog(restoredStore), filepath.Join(target, "blobs"))
	require.NoError(t, err)
	node, err := restoredStore.NodeByPath(t.Context(), "/restored.txt")
	require.NoError(t, err)
	reader, err := restoredBlobs.OpenContext(t.Context(), node.BlobHash)
	require.NoError(t, err)
	content, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	assert.Equal(t, "packed recovery proof", string(content))
	require.NoError(t, restoredBlobs.Close())
	require.NoError(t, restoredStore.Close())

	emptyTarget := filepath.Join(t.TempDir(), "empty-target")
	require.NoError(t, os.MkdirAll(emptyTarget, 0o700))
	resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/restore", nil,
		map[string]any{"target": emptyTarget, "snapshot_id": snapshot.ID, "jobs": 1})
	require.Equal(t, http.StatusOK, resp.StatusCode, body,
		"an existing empty target must not require overwrite")

	nonEmptyTarget := filepath.Join(t.TempDir(), "non-empty-target")
	require.NoError(t, os.MkdirAll(nonEmptyTarget, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(nonEmptyTarget, "keep"), []byte("keep"), 0o600))
	resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/restore", nil,
		map[string]any{"target": nonEmptyTarget, "snapshot_id": snapshot.ID})
	assert.Equal(t, http.StatusConflict, resp.StatusCode, body)
	assert.Contains(t, body, `"code":"backup_restore_target_not_empty"`)

	liveRoot := filepath.Dir(live.BlobsDir)
	for _, unsafe := range []string{
		liveRoot,
		filepath.Join(liveRoot, "nested-restore"),
		repoPath,
		filepath.Join(repoPath, "nested-restore"),
		filepath.Dir(repoPath),
	} {
		resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/restore", nil,
			map[string]any{"target": unsafe, "overwrite": true})
		assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
		assert.Contains(t, body, `"code":"validation"`)
	}

	resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/restore", nil,
		map[string]any{"target": "relative-target"})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body, `"code":"validation"`)

	resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/restore", nil,
		map[string]any{
			"target": target, "snapshot_id": snapshot.ID,
			"overwrite": true, "store_map": "relative-map.toml",
		})
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body, `"code":"restore_store_map_invalid"`)

	repo, err := backup.Open(repoPath)
	require.NoError(t, err)
	t.Run("unsupported-coverage-restore", func(t *testing.T) {
		manifest, err := repo.LoadManifest(snapshot.ID)
		require.NoError(t, err)
		var stats map[string]any
		require.NoError(t, json.Unmarshal(manifest.Stats, &stats))
		stats["coverage"] = map[string]any{"version": 2, "included": []string{"future-shape"}}
		manifest.Stats, err = json.Marshal(stats)
		require.NoError(t, err)
		futureID, err := repo.WriteManifest(manifest)
		require.NoError(t, err)
		target := filepath.Join(t.TempDir(), "unsupported-restore")
		resp, body := do(t, ts, http.MethodPost, "/api/v1/backup/restore", nil, map[string]any{"snapshot_id": futureID, "target": target})
		require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
		var problem api.Error
		require.NoError(t, json.Unmarshal([]byte(body), &problem))
		assert.Equal(t, "backup_coverage_unsupported", problem.Code)
	})
}

func TestBackupCleanupReportsAndConflicts(t *testing.T) {
	t.Parallel()
	repoPath := filepath.Join(t.TempDir(), "repo")
	ts, live := newTestServer(t, func(d *api.Deps) { d.Cfg.Backup.Repo = repoPath })
	resp, body := do(t, ts, http.MethodPost, "/api/v1/backup/init", nil, map[string]any{})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	for _, selection := range []map[string]any{{}, {"snapshot_ids": nil}, {"snapshot_ids": []string{}}} {
		resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/forget", nil, selection)
		require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
	}
	request := map[string]any{"snapshot_ids": []string{"20260101T000000Z-11111111111111111111111111111111"}}
	resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/forget", nil, request)
	require.Equal(t, http.StatusNotFound, resp.StatusCode, body)
	assert.Contains(t, body, `"code":"backup_snapshot_not_found"`)
	var problem api.Error
	require.NoError(t, json.Unmarshal([]byte(body), &problem))
	assert.Nil(t, problem.BackupForget)
	require.NoError(t, os.Remove(filepath.Join(repoPath, "snapshots")))
	resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/forget", nil, request)
	require.Equal(t, http.StatusInternalServerError, resp.StatusCode, body)
	assert.Contains(t, body, `"code":"backup_failed"`)
	require.NoError(t, os.Mkdir(filepath.Join(repoPath, "snapshots"), 0o700))
	resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/snapshots", nil, map[string]any{})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var snapshot api.BackupSnapshot
	require.NoError(t, json.Unmarshal([]byte(body), &snapshot))
	resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/forget", nil, map[string]any{"snapshot_ids": []string{snapshot.ID}})
	require.Equal(t, http.StatusConflict, resp.StatusCode, body)
	problem = api.Error{}
	require.NoError(t, json.Unmarshal([]byte(body), &problem))
	assert.Equal(t, "backup_last_snapshot", problem.Code)
	assert.Nil(t, problem.BackupForget)

	resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/forget", nil, map[string]any{"snapshot_ids": []string{snapshot.ID}, "allow_empty": true, "dry_run": true})
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var forget api.BackupForgetReport
	require.NoError(t, json.Unmarshal([]byte(body), &forget))
	assert.Equal(t, []string{snapshot.ID}, forget.Selected)
	assert.Empty(t, forget.Forgotten)

	repo, err := backup.Open(repoPath)
	require.NoError(t, err)
	opts := backup.CreateOptions{DBPath: live.DBPath, SQLiteOpener: backupapp.SQLiteOpener(live.SQLiteDriver())}
	parent, err := backup.Create(t.Context(), repo, backupapp.New("test"), opts)
	require.NoError(t, err)
	_, err = live.Mkdir(t.Context(), live.RootID(), "after-first")
	require.NoError(t, err)
	child, err := backup.Create(t.Context(), repo, backupapp.New("test"), opts)
	require.NoError(t, err)
	require.Positive(t, child.DB.MapChainDepth)
	resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/forget", nil, map[string]any{"snapshot_ids": []string{parent.SnapshotID}})
	require.Equal(t, http.StatusConflict, resp.StatusCode, body)
	assert.Contains(t, body, `"code":"backup_snapshot_required"`)
}

func TestBackupStreamsReportAStoppedDaemon(t *testing.T) { //nolint:paralleltest // a restore locks the per-user target-lock registry that every docbank process shares
	for _, tt := range []struct {
		name, path string
		body       func(snapshotID, target string) map[string]any
	}{
		{name: "create", path: "/api/v1/backup/snapshots/stream", body: func(string, string) map[string]any {
			return map[string]any{"tag": "streamed", "jobs": 1}
		}},
		{name: "verify", path: "/api/v1/backup/verify/stream", body: func(string, string) map[string]any {
			return map[string]any{"all": true, "quick": true}
		}},
		{name: "restore", path: "/api/v1/backup/restore/stream", body: func(snapshotID, target string) map[string]any {
			return map[string]any{"target": target, "snapshot_id": snapshotID, "jobs": 1}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			repoPath := filepath.Join(t.TempDir(), "repo")
			ts, s := newTestServer(t, func(d *api.Deps) { d.Cfg.Backup.Repo = repoPath })
			createFileWithContent(t, ts, s, "/stream.txt", "visible work")
			resp, body := do(t, ts, http.MethodPost, "/api/v1/backup/init", nil, map[string]any{})
			require.Equal(t, http.StatusOK, resp.StatusCode, body)
			resp, body = do(t, ts, http.MethodPost, "/api/v1/backup/snapshots", nil, map[string]any{"tag": "first", "jobs": 1})
			require.Equal(t, http.StatusOK, resp.StatusCode, body)
			var snapshot api.BackupSnapshot
			require.NoError(t, json.Unmarshal([]byte(body), &snapshot))
			require.NoError(t, s.Server.Shutdown(t.Context()))

			resp, body = do(t, ts, http.MethodPost, tt.path, nil, tt.body(snapshot.ID, filepath.Join(t.TempDir(), "restored")))
			require.Equal(t, http.StatusOK, resp.StatusCode, body)
			lines := strings.Split(strings.TrimSpace(body), "\n")
			var terminal struct {
				Type  string     `json:"type"`
				Error *api.Error `json:"error"`
			}
			require.NoError(t, json.Unmarshal([]byte(lines[len(lines)-1]), &terminal))
			require.Equal(t, "error", terminal.Type, body)
			require.NotNil(t, terminal.Error)
			assert.Equal(t, "unavailable", terminal.Error.Code, "work the shutdown ended must not read as work that failed")
		})
	}
}
