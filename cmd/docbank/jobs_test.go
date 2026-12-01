package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/jobs"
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
		out, err := runCLI(t, append([]string{"jobs"}, step.args...)...)
		require.NoError(t, err)
		assert.Contains(t, out, step.want)
	}
	_, err := runCLI(t, "jobs", "concurrency", "derive:visual-previews", "0")
	require.ErrorContains(t, err, "validation")
}

func TestJobsDisplaysAllVectorSpaceErrorsOnOneRow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		supervisor := jobs.New(t.Context(), slog.New(slog.DiscardHandler))
		step := make(chan int)
		var ids []string
		var refusals []error
		for i := range 40 {
			id := fmt.Sprintf("%064x", i+1)
			ids = append(ids, id)
			refusals = append(refusals, fmt.Errorf("vector space %s: needs 600000000 bytes, over the 536870912 byte limit", id))
		}
		require.NoError(t, supervisor.StartWorker("process:vector-indexes", func(ctx context.Context) error {
			for n := range step {
				jobs.ReportErrors(ctx, refusals[n:])
			}
			return nil
		}))
		for _, recovered := range []int{0, 1} {
			step <- recovered
			synctest.Wait()
			snapshot := supervisor.Snapshot()[0]
			require.Equal(t, jobs.StatusRunning, snapshot.Status)
			var out bytes.Buffer
			require.NoError(t, writeJobs(&out, []api.Job{{Name: snapshot.Name, Status: string(snapshot.Status), Busy: snapshot.Busy, Error: snapshot.Error}}))
			lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
			require.Len(t, lines, 2)
			require.Greater(t, len(lines[1]), 4096)
			for _, id := range ids[recovered:] {
				require.Contains(t, lines[1], id)
			}
			if recovered > 0 {
				require.NotContains(t, lines[1], ids[0])
			}
		}
		close(step)
		require.NoError(t, supervisor.Shutdown(t.Context()))
	})
}
