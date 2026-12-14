package main

import (
	"bytes"
	"encoding/json/v2"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/api"
)

func TestSearchFuzzyCLI(t *testing.T) {
	setupVaultHome(t)
	source := writeSourceFile(t, "invoice.txt", "synthetic accounts")
	_, err := runCLI(t, "add", source, "--dest", "/cases/acme")
	require.NoError(t, err)
	out, err := runCLI(t, "search", "invocie")
	require.NoError(t, err)
	require.NotContains(t, out, "invoice.txt")
	for _, query := range []string{"invocie", "cases/acme/invocie", "/cases/acme/invoice"} {
		out, err = runCLI(t, "search", query, "--fuzzy", "--under", "/cases", "--json")
		require.NoError(t, err, out)
		var report api.SearchReport
		require.NoError(t, json.Unmarshal([]byte(out), &report))
		require.Len(t, report.Hits, 1)
		require.Equal(t, "/cases/acme/invoice.txt", report.Hits[0].Path)
		require.NotNil(t, report.Fuzzy)
		require.NotNil(t, report.Fuzzy.Reasons)
		require.Equal(t, "complete", report.Fuzzy.Status)
	}
	out, err = runCLI(t, "search", "invoice", "--json")
	require.NoError(t, err)
	require.NotContains(t, out, `"fuzzy"`)
}

func TestSearchFuzzyRejectsProcessingFlags(t *testing.T) {
	t.Setenv("DOCBANK_HOME", t.TempDir()) // Validation must precede daemon startup.
	for _, flags := range [][]string{{"--mode", "lexical"}, {"--profile", ""}, {"--binding", ""}, {"--source-version", ""}, {"--explain=false"}, {"--rerank=false"}, {"--similar-to", "id:1"}} {
		args := append([]string{"search", "invocie", "--fuzzy"}, flags...)
		_, err := runCLI(t, args...)
		require.ErrorContains(t, err, "--fuzzy cannot be combined")
	}
	for _, flags := range [][]string{{}, {"--tag", "urgent"}, {"--modified-since", "2026-01-01T00:00:00Z"}} {
		_, err := runCLI(t, append([]string{"search", "--fuzzy"}, flags...)...)
		require.ErrorContains(t, err, "query")
	}
}

func TestSearchFuzzyEmptyLimitedOutput(t *testing.T) {
	for _, receipt := range []*api.FuzzyReceipt{nil, {Status: "complete", Reasons: []string{}}, {Status: "limited", Reasons: []string{"candidate_limit"}}, {Status: "not_run", Reasons: []string{"query_ineligible"}}} {
		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&out)
		report := api.SearchReport{Hits: []api.SearchHit{}, Limit: 10, Fuzzy: receipt}
		require.NoError(t, writeSearchReport(cmd, report, "", ""))
		require.Contains(t, out.String(), "no matches")
		if receipt != nil && receipt.Status != "complete" {
			require.Contains(t, out.String(), "some filename matches may be missing")
			require.Contains(t, out.String(), "--under")
		} else {
			require.NotContains(t, out.String(), "some filename matches may be missing")
		}
	}
}

func TestSearchUnderPathHumanSummary(t *testing.T) {
	for _, tc := range []struct{ path, want string }{
		{"/cases", `directory "/cases"`},
		{"", "directory ID id:42"},
	} {
		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&out)
		require.NoError(t, writeSearchReport(cmd, api.SearchReport{UnderNodeID: 42}, "", tc.path))
		require.Contains(t, out.String(), tc.want)
	}
}

func TestSearchEmptyUnder(t *testing.T) {
	setupVaultHome(t)
	source := writeSourceFile(t, "invoice.txt", "synthetic invoice")
	for _, dir := range []string{"/cases/alpha", "/cases/beta"} {
		_, err := runCLI(t, "add", source, "--dest", dir)
		require.NoError(t, err)
	}

	for _, format := range []string{"--json", "--agent"} {
		out, err := runCLI(t, "search", "invoice", format)
		require.NoError(t, err)
		require.Contains(t, out, "/cases/alpha/invoice.txt")
		require.Contains(t, out, "/cases/beta/invoice.txt")
		out, err = runCLI(t, "search", "invoice", "--under", "/cases/alpha", format)
		require.NoError(t, err)
		require.Contains(t, out, "/cases/alpha/invoice.txt")
		require.NotContains(t, out, "/cases/beta/invoice.txt")
	}

	for _, flags := range [][]string{
		{"--json"}, {"--agent"}, {"--fuzzy"}, {"--mode", "lexical"},
		{"--mode", "semantic"}, {"--mode", "hybrid"}, {"--mode", "auto"}, {"--similar-to", "id:1"},
	} {
		t.Run(flags[0]+flags[len(flags)-1], func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			resetFlags(rootCmd)
			args := append([]string{"search", "invoice", "--under", ""}, flags...)
			if flags[0] == "--similar-to" {
				args = append([]string{"search", "--under", ""}, flags...)
			}
			require.Equal(t, exitUsage, runProcess(args, &stdout, &stderr), stderr.String())
			require.Contains(t, stderr.String(), "--under")
			require.Empty(t, stdout.String())
		})
	}
}
