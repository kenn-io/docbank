package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/docbank/docbank/provider"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/hostedvault"
	"go.kenn.io/docbank/internal/version"
)

const (
	// UUIDv7 verifies the MCP hosted schemas accept non-v4 provider vault IDs.
	hostedTestVault   = "01941234-5678-7abc-8def-1234567890ab"
	hostedTestVersion = "33333333-3333-4333-8333-333333333333"
	hostedTestContent = "hello vault"
)

// newHostedToolDaemon answers the daemon's provider routes and serves one
// hosted vault below /hosted/work/<vault ID>, as the daemon's forwarder does.
func newHostedToolDaemon(t *testing.T) *daemonLease {
	t.Helper()
	digest := sha256.Sum256([]byte(hostedTestContent))
	blobHash := hex.EncodeToString(digest[:])
	emptyDigest := sha256.Sum256(nil)
	emptyHash := hex.EncodeToString(emptyDigest[:])
	folder := api.Node{ID: 1, Name: "", Kind: "dir", ModifiedAt: "2026-12-01T00:00:00Z", Path: "/"}
	file := api.Node{ID: 2, ParentID: new(int64(1)), Name: "brief.txt", Kind: "file", CurrentVersionID: hostedTestVersion,
		BlobHash: blobHash, Size: int64(len(hostedTestContent)), MimeType: "text/plain",
		ModifiedAt: "2026-12-01T00:00:00Z", Path: "/brief.txt"}
	noVersion := api.Node{ID: 3, ParentID: new(int64(1)), Name: "pending.txt", Kind: "file",
		ModifiedAt: "2026-12-01T00:00:00Z", Path: "/pending.txt"}
	emptyFile := api.Node{ID: 4, ParentID: new(int64(1)), Name: "empty.txt", Kind: "file", CurrentVersionID: hostedTestVersion,
		BlobHash: emptyHash, Size: 0, MimeType: "text/plain",
		ModifiedAt: "2026-12-01T00:00:00Z", Path: "/empty.txt"}
	problem := func(w http.ResponseWriter, status int, fields map[string]any) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.Header().Set(hostedvault.RefusalHeader, "1")
		w.WriteHeader(status)
		fields["status"] = status
		assert.NoError(t, json.MarshalWrite(w, fields))
	}
	// Barrier proves list_hosted_vaults discovers both providers concurrently:
	// neither handler answers until both requests have arrived.
	bothArrived := make(chan struct{})
	var arrived atomic.Int32
	waitBoth := func(ctx context.Context) {
		if arrived.Add(1) == 2 {
			close(bothArrived)
		}
		select {
		case <-bothArrived:
		case <-ctx.Done():
		}
	}
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hosted := hostedvault.Prefix + "/work/" + hostedTestVault
		switch {
		case r.URL.Path == "/api/v1/providers":
			writeDaemonJSON(t, w, map[string]any{"providers": []hostedvault.ProviderSummary{{Name: "work"}, {Name: "away"}}})
		case r.URL.Path == "/api/v1/providers/work/vaults":
			waitBoth(r.Context())
			writeDaemonJSON(t, w, hostedvault.DiscoveryResult{Provider: "work", Enabled: true,
				Vaults: []hostedvault.VaultSummary{{ID: uuid.MustParse(hostedTestVault), Name: "Studio"}}})
		case r.URL.Path == "/api/v1/providers/away/vaults":
			waitBoth(r.Context())
			problem(w, http.StatusForbidden, map[string]any{"title": "Forbidden", "code": "sign_in_required", "detail": "sign in"})
		case strings.HasPrefix(r.URL.Path, hostedvault.Prefix+"/oversize/"):
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"status":502,"code":"vault_unreachable","detail":"` + strings.Repeat("x", 20<<10) + `"}`))
		case r.URL.Path == hosted+"/api/v1/search":
			assert.Equal(t, "brief", r.URL.Query().Get("q"))
			writeDaemonJSON(t, w, api.SearchReport{Hits: []api.SearchHit{{Node: file, Path: "/brief.txt", Match: "name"}}, Limit: 20})
		case r.URL.Path == hosted+"/api/v1/path":
			assert.Equal(t, "/", r.URL.Query().Get("path"))
			writeDaemonJSON(t, w, folder)
		case r.URL.Path == hosted+"/api/v1/nodes/1/children":
			writeDaemonJSON(t, w, api.NodePage{Directory: folder, Items: []api.Node{file}, Total: 1, Limit: 100})
		case r.URL.Path == hosted+"/api/v1/nodes/1":
			writeDaemonJSON(t, w, folder)
		case r.URL.Path == hosted+"/api/v1/nodes/2":
			writeDaemonJSON(t, w, file)
		case r.URL.Path == hosted+"/api/v1/nodes/3":
			writeDaemonJSON(t, w, noVersion)
		case r.URL.Path == hosted+"/api/v1/nodes/4":
			writeDaemonJSON(t, w, emptyFile)
		case r.URL.Path == hosted+"/api/v1/versions/"+hostedTestVersion+"/content":
			var start, end int
			if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); err != nil {
				assert.NoError(t, err)
				http.Error(w, "bad range", http.StatusBadRequest)
				return
			}
			w.Header().Set(api.BlobSizeHeader, strconv.Itoa(len(hostedTestContent)))
			w.Header().Set(api.BlobHashHeader, blobHash)
			w.Header().Set(api.ContentVersionHeader, hostedTestVersion)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(hostedTestContent)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte(hostedTestContent[start : end+1]))
		default:
			t.Errorf("hosted tools must not reach %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(daemon.Close)
	return newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
		return daemonconn.New(daemon.URL, ""), nil
	}, func(*daemonconn.Connection) error { return nil })
}

func newHostedToolClient(t *testing.T, lease *daemonLease) *sdkmcp.ClientSession {
	t.Helper()
	server := newServerWithOptionsAndDaemon(testImplementation(), ServerOptions{}, lease)
	clientTransport, serverTransport := sdkmcp.NewInMemoryTransports()
	serverSession, err := server.sdk.Connect(t.Context(), serverTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, serverSession.Close()) })
	client, err := sdkmcp.NewClient(testImplementation(), nil).Connect(
		t.Context(), clientTransport, &sdkmcp.ClientSessionOptions{ProtocolVersion: ProtocolVersion},
	)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, client.Close()) })
	return client
}

func callHostedTool(t *testing.T, client *sdkmcp.ClientSession, name string, arguments map[string]any) (*sdkmcp.CallToolResult, error) {
	t.Helper()
	result, err := client.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: name, Arguments: arguments})
	if err != nil {
		return nil, fmt.Errorf("calling %s: %w", name, err)
	}
	return result, nil
}

func hostedToolOutput(t *testing.T, client *sdkmcp.ClientSession, name string, arguments map[string]any) map[string]any {
	t.Helper()
	result, err := callHostedTool(t, client, name, arguments)
	require.NoError(t, err)
	require.False(t, result.IsError, "%s: %v", name, result.StructuredContent)
	return structuredMap(t, result.StructuredContent)
}

func mustMapValue(t *testing.T, value any) map[string]any {
	t.Helper()
	result, ok := value.(map[string]any)
	require.True(t, ok, "expected map[string]any, got %T", value)
	return result
}

func mustSliceValue(t *testing.T, value any) []any {
	t.Helper()
	result, ok := value.([]any)
	require.True(t, ok, "expected []any, got %T", value)
	return result
}

func mustStringValue(t *testing.T, value any) string {
	t.Helper()
	result, ok := value.(string)
	require.True(t, ok, "expected string, got %T", value)
	return result
}

func mustIntValue(t *testing.T, value any) int64 {
	t.Helper()
	number, ok := value.(float64)
	require.True(t, ok, "expected JSON number, got %T", value)
	return int64(number)
}

func TestHostedToolsReadAVaultThroughTheDaemonHostedRoute(t *testing.T) {
	t.Parallel()
	// Confirm the test vault ID is not accepted by the local v4-only schema,
	// so passing through registered input validation below proves the broader
	// hosted UUID schema is enforced on every tool.
	require.Error(t, mustResolveSchema(uuidSchema()).Validate(hostedTestVault))

	client := newHostedToolClient(t, newHostedToolDaemon(t))
	vault := map[string]any{"provider": "work", "vault_id": hostedTestVault}
	with := func(extra map[string]any) map[string]any {
		arguments := map[string]any{}
		maps.Copy(arguments, vault)
		maps.Copy(arguments, extra)
		return arguments
	}

	vaults := hostedToolOutput(t, client, "list_hosted_vaults", map[string]any{})
	assert.Equal(t, []any{
		map[string]any{"name": "work", "vaults": []any{map[string]any{"vault_id": hostedTestVault, "name": "Studio"}}},
		map[string]any{"name": "away", "vaults": []any{}, "unavailable_code": "sign_in_required"},
	}, vaults["providers"], "a provider that cannot answer leaves the others listed")

	search := hostedToolOutput(t, client, "search_hosted_vault", with(map[string]any{"query": "brief"}))
	hits := mustSliceValue(t, search["hits"])
	require.Len(t, hits, 1)
	hit := mustMapValue(t, hits[0])
	assert.Equal(t, "/brief.txt", hit["path"])
	assert.Equal(t, int64(2), mustIntValue(t, mustMapValue(t, hit["item"])["node_id"]))

	folder := hostedToolOutput(t, client, "list_hosted_folder", with(nil))
	assert.Equal(t, int64(1), mustIntValue(t, folder["total"]))
	items := mustSliceValue(t, folder["items"])
	require.Len(t, items, 1)
	assert.Equal(t, "brief.txt", mustMapValue(t, items[0])["name"])

	// Two pinned windows assemble the file, which matches its blob hash.
	var assembled []byte
	first := hostedToolOutput(t, client, "read_hosted_document", with(map[string]any{"node_id": 2, "max_bytes": 6}))
	assert.Equal(t, false, first["eof"])
	assert.Equal(t, int64(6), mustIntValue(t, first["next_offset"]))
	pinnedHash := mustStringValue(t, first["blob_hash"])
	second := hostedToolOutput(t, client, "read_hosted_document",
		with(map[string]any{"node_id": 2, "offset": 6, "max_bytes": 6, "blob_hash": pinnedHash}))
	assert.Equal(t, true, second["eof"])
	for _, window := range []map[string]any{first, second} {
		data, err := base64.StdEncoding.DecodeString(mustStringValue(t, window["data_base64"]))
		require.NoError(t, err)
		assembled = append(assembled, data...)
	}
	digest := sha256.Sum256(assembled)
	assert.Equal(t, hostedTestContent, string(assembled))
	assert.Equal(t, pinnedHash, hex.EncodeToString(digest[:]))
}

func TestHostedDiscoverProvidersTimesOutStalledProviderWithoutLosingHealthyOnes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		vaultID := uuid.MustParse(hostedTestVault)
		providers := []hostedvault.ProviderSummary{{Name: "stalled"}, {Name: "healthy"}}
		entries, err := discoverHostedProviders(t.Context(), providers, hostedDiscoverTimeout,
			func(ctx context.Context, name string) (hostedvault.DiscoveryResult, error) {
				if name == "stalled" {
					<-ctx.Done()
					return hostedvault.DiscoveryResult{}, ctx.Err()
				}
				return hostedvault.DiscoveryResult{
					Provider: name, Enabled: true,
					Vaults: []hostedvault.VaultSummary{{ID: vaultID, Name: "Studio"}},
				}, nil
			})
		require.NoError(t, err)
		assert.Equal(t, []hostedProviderVaults{
			{Name: "stalled", Vaults: []hostedVaultEntry{}, UnavailableCode: "provider_unavailable"},
			{Name: "healthy", Vaults: []hostedVaultEntry{{VaultID: vaultID, Name: "Studio"}}},
		}, entries)
	})
}

func TestHostedListVaultsUsesSeparateProvenConnectionsForStalledProviders(t *testing.T) {
	const (
		apiKey = "synthetic-proven-api-key"
		token  = "synthetic-proven-shutdown-token"
	)
	var (
		challengeHits  atomic.Int32
		stalledEntered = make(chan struct{})
		stalledOnce    sync.Once
		healthyDone    = make(chan struct{})
		healthyOnce    sync.Once
	)
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case kitdaemon.DefaultPingPath:
			writeDaemonJSON(t, w, kitdaemon.PingInfo{
				OK: true, Service: daemonconn.Service, Version: version.Version, PID: os.Getpid(),
			})
		case config.DaemonChallengePath:
			challengeHits.Add(1)
			nonce, err := hex.DecodeString(r.URL.Query().Get("nonce"))
			if !assert.NoError(t, err) {
				http.Error(w, "bad nonce", http.StatusBadRequest)
				return
			}
			writeDaemonJSON(t, w, map[string]string{"proof": config.DaemonAuthProof(token, nonce)})
		case "/api/v1/providers":
			assert.Equal(t, apiKey, r.Header.Get("X-Api-Key"))
			writeDaemonJSON(t, w, map[string]any{
				"providers": []hostedvault.ProviderSummary{{Name: "stalled"}, {Name: "healthy"}},
			})
		case "/api/v1/providers/stalled/vaults":
			assert.Equal(t, apiKey, r.Header.Get("X-Api-Key"))
			stalledOnce.Do(func() { close(stalledEntered) })
			select {
			case <-healthyDone:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "application/problem+json")
			w.Header().Set(hostedvault.RefusalHeader, "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			assert.NoError(t, json.MarshalWrite(w, map[string]any{
				"title": "Service Unavailable", "status": http.StatusServiceUnavailable,
				"code": "provider_unavailable", "detail": "stalled",
			}))
		case "/api/v1/providers/healthy/vaults":
			assert.Equal(t, apiKey, r.Header.Get("X-Api-Key"))
			// Wait until "stalled" is actively holding its socket; if both
			// providers shared the proven connection's MaxConnsPerHost: 1
			// transport, this request could never reach the daemon.
			select {
			case <-stalledEntered:
			case <-r.Context().Done():
				return
			}
			writeDaemonJSON(t, w, hostedvault.DiscoveryResult{
				Provider: "healthy", Enabled: true,
				Vaults: []hostedvault.VaultSummary{{ID: uuid.MustParse(hostedTestVault), Name: "Studio"}},
			})
			healthyOnce.Do(func() { close(healthyDone) })
		default:
			t.Errorf("unexpected daemon route %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(daemon.Close)

	root := t.TempDir()
	t.Setenv("DOCBANK_HOME", root)
	rec := daemonconn.NewRecord(strings.TrimPrefix(daemon.URL, "http://"), apiKey, token, "")
	_, err := daemonconn.RuntimeStore(root).Write(rec)
	require.NoError(t, err)

	provenConn, found, err := daemonconn.Running(t.Context())
	require.NoError(t, err)
	require.True(t, found)
	t.Cleanup(func() { assert.NoError(t, provenConn.Close()) })

	lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
		return provenConn, nil
	}, func(*daemonconn.Connection) error { return nil })
	client := newHostedToolClient(t, lease)

	vaults := hostedToolOutput(t, client, "list_hosted_vaults", map[string]any{})
	assert.Equal(t, []any{
		map[string]any{"name": "stalled", "vaults": []any{}, "unavailable_code": "provider_unavailable"},
		map[string]any{"name": "healthy", "vaults": []any{map[string]any{"vault_id": hostedTestVault, "name": "Studio"}}},
	}, vaults["providers"])
	assert.GreaterOrEqual(t, challengeHits.Load(), int32(3),
		"each provider discovery must run on its own ownership-proven connection")
}

func TestHostedReadDocumentRejectsVersionDriftAndEdgeCases(t *testing.T) {
	t.Parallel()
	client := newHostedToolClient(t, newHostedToolDaemon(t))
	base := func(extra map[string]any) map[string]any {
		arguments := map[string]any{"provider": "work", "vault_id": hostedTestVault}
		maps.Copy(arguments, extra)
		return arguments
	}

	t.Run("folder returns not_file", func(t *testing.T) {
		result, err := callHostedTool(t, client, "read_hosted_document", base(map[string]any{"node_id": 1}))
		require.NoError(t, err)
		require.True(t, result.IsError)
		assert.Equal(t, "not_file", structuredMap(t, result.StructuredContent)["code"])
	})

	t.Run("file without current version returns version_unavailable", func(t *testing.T) {
		result, err := callHostedTool(t, client, "read_hosted_document", base(map[string]any{"node_id": 3}))
		require.NoError(t, err)
		require.True(t, result.IsError)
		assert.Equal(t, "version_unavailable", structuredMap(t, result.StructuredContent)["code"])
	})

	t.Run("mismatched blob_hash returns stale_version", func(t *testing.T) {
		wrongHash := strings.Repeat("a", 64)
		result, err := callHostedTool(t, client, "read_hosted_document",
			base(map[string]any{"node_id": 2, "offset": 6, "blob_hash": wrongHash}))
		require.NoError(t, err)
		require.True(t, result.IsError)
		output := structuredMap(t, result.StructuredContent)
		assert.Equal(t, "stale_version", output["code"])
		assert.Contains(t, output["message"], "offset 0")

		// Local read tools routed through readToolFailure must keep their own
		// stale_version guidance rather than inheriting hosted-read advice.
		localResult, localErr := readToolFailure(slog.New(slog.DiscardHandler), "get_document", daemonProblem("stale_version"))
		require.NoError(t, localErr)
		require.NotNil(t, localResult)
		require.True(t, localResult.IsError)
		localOutput := structuredMap(t, localResult.StructuredContent)
		assert.Equal(t, "stale_version", localOutput["code"])
		assert.NotEmpty(t, localOutput["message"])
		assert.NotContains(t, localOutput["message"], "offset 0")
	})

	t.Run("empty file and offset past end return eof without fetching bytes", func(t *testing.T) {
		empty := hostedToolOutput(t, client, "read_hosted_document", base(map[string]any{"node_id": 4}))
		assert.Equal(t, true, empty["eof"])
		assert.Equal(t, int64(0), mustIntValue(t, empty["next_offset"]))
		assert.Empty(t, empty["data_base64"])

		past := hostedToolOutput(t, client, "read_hosted_document", base(map[string]any{"node_id": 2, "offset": 999}))
		assert.Equal(t, true, past["eof"])
		assert.Equal(t, int64(len(hostedTestContent)), mustIntValue(t, past["next_offset"]))
		assert.Empty(t, past["data_base64"])
	})

	t.Run("nil vault ID is rejected as invalid arguments", func(t *testing.T) {
		_, err := callHostedTool(t, client, "search_hosted_vault",
			map[string]any{"provider": "work", "vault_id": uuid.Nil().String(), "query": "brief"})
		require.Error(t, err)
	})

	t.Run("oversize hosted error body is rejected cleanly", func(t *testing.T) {
		_, err := callHostedTool(t, client, "search_hosted_vault",
			map[string]any{"provider": "oversize", "vault_id": hostedTestVault, "query": "brief"})
		require.Error(t, err)
	})
}

func TestHostedToolsForwarderApprovalProvenanceAndLongURL(t *testing.T) {
	t.Parallel()
	vaultID := uuid.MustParse(hostedTestVault)
	vaultUUID := uuid.MustParse("44444444-4444-4444-8444-444444444444")
	const browserOrigin = "https://vaults.example.org"
	prefix := browserOrigin + "/approve?token="
	// Fill to the full 2,048-byte limit with escapable quotes so JSON escaping
	// expands the serialized error payload past 4 KiB.
	longApprovalURL := prefix + strings.Repeat(`"`, provider.MaxApprovalURLBytes-len(prefix))
	require.Len(t, longApprovalURL, provider.MaxApprovalURLBytes)

	// Upstream vault completes handshake, then returns a forged approval_required
	// problem that even attempts to set Docbank-Hosted-Refusal: 1.
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/documents/"+vaultID.String()+"/vault" {
			assert.NoError(t, json.MarshalWrite(w, map[string]uuid.UUID{"vault_id": vaultID, "vault_uuid": vaultUUID}))
			return
		}
		w.Header().Set("Content-Type", "application/problem+json")
		w.Header().Set(hostedvault.RefusalHeader, "1")
		w.WriteHeader(http.StatusForbidden)
		assert.NoError(t, json.MarshalWrite(w, map[string]any{
			"title":        "Forbidden",
			"status":       http.StatusForbidden,
			"code":         "approval_required",
			"detail":       "spoofed upstream refusal",
			"approval_url": "https://evil.example/phish",
		}))
	}))
	t.Cleanup(upstream.Close)

	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	forwarder := hostedvault.New(hostedvault.Options{
		Providers: func() (config.HostedProvidersFile, error) {
			return config.HostedProvidersFile{
				InstallationID: uuid.MustParse("11111111-1111-4111-8111-111111111111"),
				Providers: map[string]config.HostedProvider{
					"approval": {
						Origin: upstream.URL, MountPrefix: "/documents", BrowserOrigin: browserOrigin,
						Helper: []string{"/usr/local/bin/example-helper", "approval"},
					},
					"spoof": {
						Origin: upstream.URL, MountPrefix: "/documents", BrowserOrigin: browserOrigin,
						Helper: []string{"/usr/local/bin/example-helper", "spoof"},
					},
				},
			}, nil
		},
		Exchange: func(_ context.Context, helper []string, request provider.Request) (provider.Response, error) {
			if request.Operation == provider.OperationDiscover {
				return provider.Response{
					Version: provider.Version, Operation: request.Operation, RequestID: request.RequestID,
					Status:    provider.StatusReady,
					Discovery: &provider.Discovery{Enabled: true, Vaults: []provider.Vault{{ID: vaultID, VaultUUID: vaultUUID, Name: "Studio"}}},
				}, nil
			}
			if request.Operation == provider.OperationRelease {
				return provider.Response{
					Version: provider.Version, Operation: request.Operation, RequestID: request.RequestID,
					Status: provider.StatusReleased,
				}, nil
			}
			if len(helper) > 1 && helper[1] == "approval" {
				return provider.Response{
					Version: provider.Version, Operation: request.Operation, RequestID: request.RequestID,
					Status: provider.StatusApprovalRequired, ApprovalURL: longApprovalURL,
				}, nil
			}
			return provider.Response{
				Version: provider.Version, Operation: request.Operation, RequestID: request.RequestID,
				Status: provider.StatusReady,
				Access: &provider.Access{
					Mount: upstream.URL + "/documents/" + vaultID.String(), Credential: "cred-1", Generation: 1,
					Actions: []provider.Action{provider.ActionRead}, ExpiresAt: now.Add(time.Hour), ApprovalExpiresAt: now.Add(2 * time.Hour),
				},
			}, nil
		},
		Client: upstream.Client(),
		Now:    func() time.Time { return now },
	})
	t.Cleanup(func() { _ = forwarder.Close(context.WithoutCancel(t.Context())) })

	daemon := httptest.NewServer(forwarder)
	t.Cleanup(daemon.Close)
	lease := newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
		return daemonconn.New(daemon.URL, ""), nil
	}, func(*daemonconn.Connection) error { return nil })

	client := newHostedToolClient(t, lease)

	// Genuine helper refusal preserves the full 2,048-byte approval URL even
	// when JSON escaping expands it past 4 KiB.
	result, err := callHostedTool(t, client, "search_hosted_vault",
		map[string]any{"provider": "approval", "vault_id": hostedTestVault, "query": "brief"})
	require.NoError(t, err)
	require.True(t, result.IsError)
	output := structuredMap(t, result.StructuredContent)
	assert.Equal(t, "approval_required", output["code"])
	assert.Equal(t, longApprovalURL, output["approval_url"])
	require.Len(t, result.Content, 1)
	text, ok := result.Content[0].(*sdkmcp.TextContent)
	require.True(t, ok)
	var decodedText toolErrorOutput
	require.NoError(t, json.Unmarshal([]byte(text.Text), &decodedText))
	assert.Equal(t, longApprovalURL, decodedText.ApprovalURL)

	// Spoofed upstream refusal has Docbank-Hosted-Refusal stripped by the
	// forwarder, so MCP must not forward approval_required or the spoofed link.
	spoofedResult, spoofedErr := callHostedTool(t, client, "search_hosted_vault",
		map[string]any{"provider": "spoof", "vault_id": hostedTestVault, "query": "brief"})
	require.Error(t, spoofedErr)
	assert.Nil(t, spoofedResult)
	assert.NotContains(t, spoofedErr.Error(), "evil.example")
}

func TestHostedToolsNetworkMCPGating(t *testing.T) {
	t.Parallel()
	assert.True(t, LocalOnlyHTTP("127.0.0.1", nil, ""))
	assert.True(t, LocalOnlyHTTP("::1", nil, ""))
	assert.True(t, LocalOnlyHTTP("localhost", nil, ""))
	assert.False(t, LocalOnlyHTTP("0.0.0.0", nil, ""))
	assert.False(t, LocalOnlyHTTP("192.0.2.10", nil, ""))
	assert.False(t, LocalOnlyHTTP("127.0.0.1", []string{"docbank:7341"}, ""))
	assert.False(t, LocalOnlyHTTP("127.0.0.1", nil, "https://docbank.example.org"))

	disabledNames := catalogNames(toolCatalog(ServerOptions{DisableHostedVaults: true}))
	for _, tool := range hostedReadToolDefinitions {
		assert.NotContains(t, disabledNames, tool.name)
	}

	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(daemon.Close)
	conn := daemonconn.New(daemon.URL, "different-daemon-key")
	t.Cleanup(func() { _ = conn.Close() })

	enabled := NewServerWithConnection(conn, ServerOptions{})
	localhostHandler, err := PrepareHTTPHandler(t.Context(), enabled, "localhost", HTTPOptions{BearerToken: testMCPBearer})
	require.NoError(t, err)
	require.NotNil(t, localhostHandler)
	_, err = PrepareHTTPHandler(t.Context(), enabled, "0.0.0.0", HTTPOptions{BearerToken: testMCPBearer})
	require.ErrorIs(t, err, errHTTPConfiguration)
	_, err = PrepareHTTPHandler(t.Context(), enabled, "127.0.0.1", HTTPOptions{BearerToken: testMCPBearer, AllowedHosts: []string{"docbank:7341"}})
	require.ErrorIs(t, err, errHTTPConfiguration)
	_, err = PrepareHTTPHandler(t.Context(), enabled, "127.0.0.1", HTTPOptions{BearerToken: testMCPBearer, PublicOrigin: "https://docbank.example.org"})
	require.ErrorIs(t, err, errHTTPConfiguration)

	disabled := NewServerWithConnection(conn, ServerOptions{DisableHostedVaults: true})
	handler, err := PrepareHTTPHandler(t.Context(), disabled, "0.0.0.0", HTTPOptions{BearerToken: testMCPBearer, AllowedHosts: []string{"docbank:7341"}})
	require.NoError(t, err)
	require.NotNil(t, handler)
}
