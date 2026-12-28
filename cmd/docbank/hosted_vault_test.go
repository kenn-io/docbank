package main

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/daemonconn"
)

const (
	testHostedVault  = "22222222-2222-4222-8222-222222222222"
	testHostedPrefix = "/hosted/work/" + testHostedVault
)

// hostedDaemon is a daemon with one provider. It records the requests it gets
// beyond listing providers and vaults, and answers them with answer.
func hostedDaemon(t *testing.T, vaults []map[string]string, answer http.HandlerFunc) (*daemonconn.Connection, *[]string) {
	t.Helper()
	requests := &[]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/providers":
			assert.NoError(t, json.MarshalWrite(w, map[string]any{"providers": []map[string]string{{
				"name": "work", "origin": "https://vaults.example.test", "browser_origin": "https://vaults.example.test",
				"config_revision": strings.Repeat("a", 64),
			}}}))
		case "/api/v1/providers/work/vaults":
			assert.NoError(t, json.MarshalWrite(w, map[string]any{
				"provider": "work", "config_revision": strings.Repeat("a", 64), "enabled": true, "can_create": false, "vaults": vaults,
			}))
		default:
			*requests = append(*requests, r.Method+" "+r.URL.Path)
			answer(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return daemonconn.New(server.URL, "private key"), requests
}

func TestVaultFlagsChooseOneHostedVault(t *testing.T) {
	studio := map[string]string{"id": testHostedVault, "name": "Studio documents"}
	archive := map[string]string{"id": "11111111-1111-4111-8111-111111111111", "name": "Archive"}
	root := func(w http.ResponseWriter, _ *http.Request) {
		assert.NoError(t, json.MarshalWrite(w, map[string]any{"id": 1, "kind": "dir", "name": "", "path": "/", "revision": 1}))
	}
	for name, flags := range map[string]vaultFlags{
		"by name":            {provider: "work", vault: "Studio documents"},
		"by ID":              {provider: "work", vault: testHostedVault},
		"the provider's one": {provider: "work"},
	} {
		t.Run(name, func(t *testing.T) {
			vaults := []map[string]string{studio}
			if flags.vault != "" {
				vaults = append(vaults, archive)
			}
			c, requests := hostedDaemon(t, vaults, root)
			chosen, err := flags.choose(t.Context(), c)
			require.NoError(t, err)
			_, err = nodeSelector{path: "/"}.resolve(t.Context(), chosen)
			require.NoError(t, err)
			assert.Equal(t, []string{"GET " + testHostedPrefix + "/api/v1/path"}, *requests)
		})
	}

	c, requests := hostedDaemon(t, []map[string]string{studio, archive}, root)
	_, err := (&vaultFlags{provider: "work"}).choose(t.Context(), c)
	require.EqualError(t, err, `provider work hosts 2 vaults; name one with --vault: "Studio documents" (ID `+testHostedVault+
		`), "Archive" (ID 11111111-1111-4111-8111-111111111111)`)
	assert.Equal(t, exitUsage, commandExitCode(err, true))
	assert.Empty(t, *requests)

	// Without the flags a command keeps to the vault on this computer.
	local, err := (&vaultFlags{}).choose(t.Context(), c)
	require.NoError(t, err)
	_, err = nodeSelector{path: "/"}.resolve(t.Context(), local)
	require.NoError(t, err)
	assert.Equal(t, []string{"GET /api/v1/path"}, *requests)
}

func TestHostedVaultRefusalTellsThePersonWhereToApprove(t *testing.T) {
	c, _ := hostedDaemon(t, []map[string]string{{"id": testHostedVault, "name": "Studio documents"}}, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.Header().Set("Docbank-Hosted-Refusal", "1")
		w.WriteHeader(http.StatusForbidden)
		assert.NoError(t, json.MarshalWrite(w, map[string]any{
			"status": 403, "code": "approval_required", "detail": "Approve this computer at provider work, then try again",
			"approval_url": "https://vaults.example.test/approve/1",
		}))
	})
	chosen, err := (&vaultFlags{provider: "work"}).choose(t.Context(), c)
	require.NoError(t, err)
	_, err = nodeSelector{path: "/"}.resolve(t.Context(), chosen)
	require.ErrorContains(t, err, "Approve this computer at provider work")
	assert.Equal(t, "hint: approve this computer at https://vaults.example.test/approve/1, then run the command again",
		commandErrorHint(lsCmd, err, commandExitCode(err, true), true))
}

// Tags, processing profiles, and the search model belong to the vault on this
// computer, so a hosted search refuses them instead of ignoring them.
func TestHostedSearchRefusesWhatOnlyThisComputerHas(t *testing.T) {
	setupVaultHome(t)
	for _, args := range [][]string{
		{"--tag", "urgent"}, {"--mode", "hybrid"}, {"--as-of", "2026-01-01"}, {"--similar-to", "id:3"},
	} {
		_, err := runCLI(t, append([]string{"search", "invoice", "--provider", "work"}, args...)...)
		require.EqualError(t, err, args[0]+" searches only the vault on this computer; remove it or --provider")
		assert.Equal(t, exitUsage, commandExitCode(err, true))
	}
	_, err := runCLI(t, "search", "invoice", "--vault", "Studio documents")
	require.EqualError(t, err, "--vault requires --provider")
}

// A search that finds nothing is recorded for the vault on this computer. One in
// a hosted vault is neither recorded nor reported to the hosting service.
func TestHostedSearchSendsOnlyTheSearch(t *testing.T) {
	t.Setenv("DOCBANK_TELEMETRY_ENABLED", "1")
	c, requests := hostedDaemon(t, []map[string]string{{"id": testHostedVault, "name": "Studio documents"}}, func(w http.ResponseWriter, _ *http.Request) {
		assert.NoError(t, json.MarshalWrite(w, map[string]any{"hits": []any{}, "limit": 50, "truncated": false}))
	})
	hosted, err := (&vaultFlags{provider: "work"}).choose(t.Context(), c)
	require.NoError(t, err)
	var out strings.Builder
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	cmd.SetContext(t.Context())
	require.NoError(t, searchHostedVault(cmd, hosted, "merger", 50, daemonconn.SearchOptions{}))
	assert.Equal(t, "no matches\n", out.String())
	assert.Equal(t, []string{"GET " + testHostedPrefix + "/api/v1/search"}, *requests)
}
