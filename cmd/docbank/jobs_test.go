package main

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
)

func TestJobsDisplaysLaneControlState(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, writeJobs(&out, []api.Job{
		{Name: "derive:visual-previews", Lane: "derive:visual-previews", Status: "running", Busy: true, Controllable: true, Paused: true, Concurrency: 3, CanSetConcurrency: true},
		{Name: "derive:renditions", Status: "running"},
		{Name: "storage:operation", Status: "queued", Kind: "photo_checkout_commit", Lane: "photo_checkout", Controllable: true},
	}))
	assert.Regexp(t, `derive:visual-previews\s+running\s`, out.String())
	assert.Regexp(t, `derive:renditions\s+idle\s`, out.String())
	assert.Contains(t, out.String(), "paused limit=3")
	assert.NotContains(t, out.String(), "lane=derive:visual-previews")
	assert.Contains(t, out.String(), "read-only")
	assert.Contains(t, out.String(), "active lane=photo_checkout")
	assert.NotContains(t, out.String(), "lane=photo_checkout_commit")
}

func TestJobsLinesUpWideNames(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, writeJobs(&out, []api.Job{
		{Name: "写真の取込", Status: "queued"},
		{Name: "export", Status: "failed", Error: "\x1b[31mfailed\x1b[0m\nretry"},
	}))
	require.Equal(t, displayColumn(t, out.String(), "STATUS"), displayColumn(t, out.String(), "queued"))
	require.Equal(t, displayColumn(t, out.String(), "queued"), displayColumn(t, out.String(), "failed"))
	require.NotContains(t, out.String(), "\x1b")
	require.Equal(t, 3, bytes.Count(out.Bytes(), []byte("\n")))
}

func TestJobsRejectsNonIntegerConcurrencyBeforeConnecting(t *testing.T) {
	for _, value := range []string{"many", "1.5", "999999999999999999999"} {
		cmd := jobsControlCommand("concurrency")
		err := cmd.RunE(cmd, []string{"derive:visual-previews", value})
		require.ErrorContains(t, err, "concurrency must be an integer")
	}
}

func TestJobsPauseResumeAndConcurrency(t *testing.T) {
	setupVaultHome(t)
	for _, step := range []struct {
		args []string
		want string
	}{
		{[]string{"pause", "derive:visual-previews"}, "paused=true concurrency=1"},
		{[]string{"concurrency", "derive:visual-previews", "3"}, "paused=true concurrency=3"},
		{[]string{"resume", "derive:visual-previews"}, "paused=false concurrency=3"},
		{[]string{"concurrency", "photo_import", "1"}, "paused=false concurrency=1"},
	} {
		out := mustCLI(t, append([]string{"jobs"}, step.args...)...)
		assert.Contains(t, out, step.want)
	}
	_, err := runCLI(t, "jobs", "concurrency", "derive:visual-previews", "0")
	require.ErrorContains(t, err, "validation")
}
