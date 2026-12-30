package main

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"image/color"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/daemonservertest"
	"go.kenn.io/docbank/internal/photostore"
)

func TestPhotosCLIEnrollsAddedImage(t *testing.T) {
	_ = setupVaultHome(t)
	source := writeSourceFile(t, "synthetic-image.jpeg", string(mediatest.JPEG(2, 2, color.White)))
	mustCLI(t, "add", source, "--dest", "/inbox")
	c := daemonservertest.Client(t)
	node := daemonservertest.ResolveNode(t, c, "/inbox/synthetic-image.jpeg")
	assetFromNode, err := c.PhotoAssetForNode(t.Context(), node.ID)
	require.NoError(t, err)
	for _, selector := range []string{assetFromNode.ID, "id:" + strconv.FormatInt(node.ID, 10), "/inbox/synthetic-image.jpeg"} {
		out, err := runCLI(t, "photos", "assets", "inspect", selector)
		require.NoError(t, err, selector)
		asset := decodeJSON[api.PhotoAsset](t, out)
		assert.Equal(t, assetFromNode.ID, asset.ID, selector)
		assert.Equal(t, int64(1), asset.Revision)
		require.Len(t, asset.Files, 1)
		assert.Equal(t, node.ID, asset.Files[0].NodeID)
	}

	mustCLI(t, "rm", "/inbox/synthetic-image.jpeg")
	out := mustCLI(t, "photos", "assets", "inspect", "id:"+strconv.FormatInt(node.ID, 10))
	trashed := decodeJSON[api.PhotoAsset](t, out)
	assert.Equal(t, assetFromNode.ID, trashed.ID)
	_, err = runCLI(t, "photos", "assets", "inspect", "/inbox/synthetic-image.jpeg")
	require.Error(t, err)
}

func TestPhotosCLIWorkflow(t *testing.T) {
	_ = setupVaultHome(t)
	source := writeSourceFile(t, "workflow-image.jpeg", string(mediatest.JPEG(2, 2, color.White)))
	mustCLI(t, "add", source, "--dest", "/inbox")
	c := daemonservertest.Client(t)
	node := daemonservertest.ResolveNode(t, c, "/inbox/workflow-image.jpeg")
	asset, err := c.PhotoAssetForNode(t.Context(), node.ID)
	require.NoError(t, err)

	inspected := cliJSON[api.PhotoAsset](t, "photos", "assets", "inspect", asset.ID)
	assert.Equal(t, asset.ID, inspected.ID)

	displayed := cliJSON[api.PhotoAsset](t, "photos", "assets", "display", asset.ID)
	assert.Equal(t, asset.Revision, displayed.Revision)

	settings := cliJSON[api.PhotoSettings](t, "photos", "settings", "show")
	resetSettings := cliJSON[api.PhotoSettings](t, "photos", "settings", "reset")
	assert.Equal(t, settings.Revision, resetSettings.Revision)

	excluded := cliJSON[api.PhotoAsset](t, "photos", "assets", "exclude", asset.ID, "--revision", strconv.FormatInt(asset.Revision, 10))
	assert.NotNil(t, excluded.ExcludedAt)
	_, err = runCLI(t, "photos", "assets", "exclude", asset.ID, "--excluded=false", "--revision", strconv.FormatInt(asset.Revision, 10))
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	assert.Equal(t, exitStale, commandExitCode(err, true))
	promoted := cliJSON[api.PhotoAsset](t, "photos", "assets", "promote", "/inbox/workflow-image.jpeg")
	assert.Equal(t, asset.ID, promoted.ID)
	assert.Nil(t, promoted.ExcludedAt)
}

func TestWithPhotoRevisionRetriesOnceOnlyWhenInferred(t *testing.T) {
	stale := fmt.Errorf("asset moved on: %w", corestore.ErrStaleRevision)
	run := func(args []string, failures int) (reads int, writes []int64, err error) {
		cmd := &cobra.Command{RunE: func(cmd *cobra.Command, _ []string) error {
			current := func() (*int64, error) {
				reads++
				revision := int64(10 + reads)
				return &revision, nil
			}
			_, err := withPhotoRevision(cmd, current, func(revision *int64) (struct{}, error) {
				writes = append(writes, *revision)
				if len(writes) <= failures {
					return struct{}{}, stale
				}
				return struct{}{}, nil
			})
			return err
		}}
		cmd.Flags().Int64Var(&photoRevision, "revision", 0, "")
		cmd.SetArgs(args)
		t.Cleanup(func() { photoRevision = 0 })
		return reads, writes, cmd.Execute()
	}

	reads, writes, err := run(nil, 1)
	require.NoError(t, err)
	assert.Equal(t, 2, reads)
	assert.Equal(t, []int64{11, 12}, writes)

	reads, writes, err = run(nil, 2)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	assert.Equal(t, 2, reads)
	assert.Equal(t, []int64{11, 12}, writes)

	reads, writes, err = run([]string{"--revision", "7"}, 1)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	assert.Zero(t, reads)
	assert.Equal(t, []int64{7}, writes)
}

func TestPhotoImportRejectsEmptySource(t *testing.T) {
	t.Setenv("DOCBANK_HOME", t.TempDir())
	_, err := runCLI(t, "photos", "import", "")
	require.Error(t, err)
	assert.Equal(t, exitUsage, commandExitCode(err, true))
}

func TestPhotoImportOutputPointsToJobs(t *testing.T) {
	previousJSON := photoImportJSON
	t.Cleanup(func() { photoImportJSON = previousJSON })
	operation := api.StorageOperation{ID: "00000000-0000-4000-8000-000000000021", Kind: "photo_import", State: "queued"}
	var output bytes.Buffer
	command := &cobra.Command{}
	command.SetOut(&output)
	photoImportJSON = false
	require.NoError(t, writePhotoImportOutput(command, operation))
	assert.Contains(t, output.String(), "docbank jobs show "+operation.ID+" --json")
	assert.Contains(t, output.String(), "docbank jobs cancel "+operation.ID)
	photoImportJSON = true
	output.Reset()
	require.NoError(t, writePhotoImportOutput(command, operation))
	var accepted api.StorageOperation
	require.NoError(t, json.Unmarshal(output.Bytes(), &accepted))
	assert.Equal(t, operation, accepted)
}

func TestPhotoImportAmbiguitiesReachJobsShow(t *testing.T) {
	_ = setupVaultHome(t)
	source := t.TempDir()
	for name, body := range map[string]string{"IMG_0001.ARW": "raw-one", "IMG_0001.DNG": "raw-two", "IMG_0001.JPG": "jpeg"} {
		require.NoError(t, os.WriteFile(filepath.Join(source, name), []byte(body), 0o600))
	}
	accepted := cliJSON[api.StorageOperation](t, "photos", "import", source, "/photos", "--json")
	daemonservertest.Settle(t)
	completed := cliJSON[api.StorageOperation](t, "jobs", "show", accepted.ID, "--json")
	require.Equal(t, "completed", completed.State)
	receiptJSON, err := json.Marshal(completed.Receipt)
	require.NoError(t, err)
	var receipt photostore.PhotoImportReceipt
	require.NoError(t, json.Unmarshal(receiptJSON, &receipt))
	assert.Equal(t, int64(1), receipt.Ambiguous)
	require.Len(t, receipt.Ambiguities, 1)
	assert.Equal(t, photostore.PhotoImportMultipleRAW, receipt.Ambiguities[0].Reason)
	assert.Len(t, receipt.Ambiguities[0].Files, 3)
}

func TestPhotosCLIBurstGap(t *testing.T) {
	_ = setupVaultHome(t)
	settings := cliJSON[api.PhotoSettings](t, "photos", "settings", "set", "image", "--burst-gap-seconds", "5")
	require.Equal(t, 5, settings.BurstGapSeconds)
	require.NotNil(t, settings.Preference)
	require.Equal(t, "image", *settings.Preference)

	_, err := runCLI(t, "photos", "settings", "set", "--burst-gap-seconds", "31")
	require.Error(t, err)
	require.Equal(t, exitUsage, commandExitCode(err, true))
	require.ErrorContains(t, err, "burst gap must be 1 to 30 seconds")
}

func TestPhotosCLISettingsRejectsInvalidArguments(t *testing.T) {
	t.Setenv("DOCBANK_HOME", t.TempDir())
	for _, tc := range []struct {
		name    string
		args    []string
		wantErr []string
	}{
		{"raw", []string{"set", "raw", "5"}, []string{`unexpected argument "5" after preference "raw"`}},
		{"image", []string{"set", "image", "5"}, []string{`unexpected argument "5" after preference "image"`}},
		{"unknown key", []string{"reset", "foo"}, []string{`unknown setting "foo"`, "docbank backup schedule"}},
		{"backup key", []string{"set", "backup.interval", "1h"}, []string{`unknown setting "backup.interval"`, "docbank backup schedule"}},
		{"fractional lifetime", []string{"set", "hidden_unlock_lifetime", "1.5s"}, []string{"whole-second duration"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := runCLI(t, append([]string{"photos", "settings"}, tc.args...)...)
			for _, wantErr := range tc.wantErr {
				require.ErrorContains(t, err, wantErr)
			}
			require.Equal(t, exitUsage, commandExitCode(err, true))
		})
	}
}

func TestPhotosCLIHiddenUnlockLifetime(t *testing.T) {
	setupSettingsHome(t)
	mustCLI(t, "photos", "settings", "set", "image")
	out := mustCLI(t, "photos", "settings", "set", "hidden_unlock_lifetime", "15m")
	settings := decodeJSON[api.PhotoSettings](t, out)
	require.Equal(t, new(int64(900)), settings.HiddenUnlockLifetimeSeconds)
	require.Equal(t, new("image"), settings.Preference, "a lifetime change keeps the display preference")
	out = mustCLI(t, "photos", "settings", "reset", "hidden_unlock_lifetime")
	settings = api.PhotoSettings{}
	require.NoError(t, json.Unmarshal([]byte(out), &settings))
	require.Nil(t, settings.HiddenUnlockLifetimeSeconds)
	require.Equal(t, new("image"), settings.Preference)
}

func TestBackupScheduleCLIOverrides(t *testing.T) {
	setupSettingsHome(t)
	mustCLI(t, "photos", "settings", "set", "image")
	client := daemonservertest.Client(t)
	for _, step := range []struct {
		args              []string
		interval          *int64
		keep              *int
		effectiveInterval int64
		effectiveKeep     int
		wantErr           string
	}{
		{args: []string{"show"}, effectiveKeep: 5},
		{args: []string{"set", "keep_last", "2"}, keep: new(2), effectiveKeep: 2},
		{args: []string{"set", "interval", "1h"}, interval: new(int64(3600)), keep: new(2), effectiveInterval: 3600, effectiveKeep: 2},
		{args: []string{"set", "interval", "1.5s"}, wantErr: "whole-second duration"},
		{args: []string{"set", "keep_last", "0"}, wantErr: "positive integer"},
		{args: []string{"set", "repo", "/tmp"}, wantErr: "set the repository in config.toml"},
		{args: []string{"set", "interval", "0"}, interval: new(int64(0)), keep: new(2), effectiveKeep: 2},
		{args: []string{"reset", "interval"}, keep: new(2), effectiveKeep: 2},
		{args: []string{"reset", "keep_last"}, effectiveKeep: 5},
	} {
		t.Run(fmt.Sprint(step.args), func(t *testing.T) {
			out, err := runCLI(t, append([]string{"backup", "schedule"}, step.args...)...)
			if step.wantErr != "" {
				// The CLI rejects the input before any daemon call, so the daemon state cannot change.
				require.ErrorContains(t, err, step.wantErr)
				require.Equal(t, exitUsage, commandExitCode(err, true))
				return
			}
			require.NoError(t, err)
			schedule := decodeJSON[api.BackupSchedule](t, out)
			require.Equal(t, step.interval, schedule.IntervalSeconds)
			require.Equal(t, step.keep, schedule.KeepLast)
			require.Equal(t, step.effectiveInterval, schedule.EffectiveIntervalSeconds)
			require.Equal(t, step.effectiveKeep, schedule.EffectiveKeepLast)
			settings, err := client.PhotoSettings(t.Context())
			require.NoError(t, err)
			require.Equal(t, new("image"), settings.Preference, "schedule changes keep the display preference")
		})
	}
}

func setupSettingsHome(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("DOCBANK_HOME", home)
	config := fmt.Sprintf("[backup]\nrepo = %q\nkeep_last = 5\n", filepath.ToSlash(filepath.Join(t.TempDir(), "repo")))
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0o600))
	startTestDaemon(t, home)
}
