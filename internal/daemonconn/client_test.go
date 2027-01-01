package daemonconn_test

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // Test coverage for explicitly auxiliary interoperability metadata.
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/backup"
	"go.kenn.io/kit/packstore"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/maintenance"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
)

func TestAPIKeyExclusionPolicyChecksDaemonKeyWithoutRetainingRawSecret(t *testing.T) {
	const daemonKey = "synthetic-daemon-key"
	policy := daemonconn.NewAPIKeyExclusionPolicy(daemonKey)

	assert.False(t, policy.Allows(daemonconn.New("http://127.0.0.1:1", daemonKey)))
	assert.True(t, policy.Allows(daemonconn.New("http://127.0.0.1:1", "independent-daemon-key")))
	assert.False(t, policy.Allows(daemonconn.New("http://127.0.0.1:1", "")))
	formatted := fmt.Sprintf("%#v", policy)
	assert.NotContains(t, formatted, daemonKey)
	keyHash := sha256.Sum256([]byte(daemonKey))
	assert.NotContains(t, formatted, hex.EncodeToString(keyHash[:]))
}

// serverKey is the fixed key every test server in this file is built with:
// production always has an effective key (see cmd/docbank/daemon.go and
// NewServer's refusal of an empty one), so the fake server must too.
const serverKey = "server-key"

type countedReader struct {
	reader io.Reader
	read   *atomic.Int64
}

func (r countedReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	r.read.Add(int64(n))
	return n, err
}

// newClient builds a real server keyed with serverKey and a client keyed
// with clientKey (which may differ from serverKey, to exercise the
// mismatched-key path — see TestWrongAPIKeyIsRejected).
func newClient(t *testing.T, clientKey string) (*daemonconn.Connection, *store.Store) {
	t.Helper()
	c, s, _ := newTrackedClient(t, clientKey, nil)
	return c, s
}

// serverRequests counts the API requests a test server is still handling.
type serverRequests struct {
	active                       sync.WaitGroup
	pauseNextStreamUntilCanceled atomic.Bool
}

type pauseAfterFlush struct {
	http.ResponseWriter

	done <-chan struct{}
}

func (w pauseAfterFlush) Flush() {
	_ = http.NewResponseController(w.ResponseWriter).Flush()
	<-w.done
}

// waitIdle blocks until every request the server has started has returned,
// including requests the client already abandoned.
func (r *serverRequests) waitIdle() { r.active.Wait() }

// newTrackedClient is newClient with a way to wait for the server to finish
// its requests. configure, when set, adjusts the server's dependencies.
func newTrackedClient(
	t *testing.T, clientKey string, configure func(*api.Deps),
) (*daemonconn.Connection, *store.Store, *serverRequests) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	s, err := store.Open(t.Context(), filepath.Join(dir, "docbank.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	cfg := config.Default()
	cfg.Server.APIKey = serverKey
	blobsDir := filepath.Join(dir, "blobs")
	require.NoError(t, os.MkdirAll(filepath.Join(blobsDir, "tmp"), 0o700))
	blobs, err := blob.New(store.NewPackCatalog(s), blobsDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = blobs.Close() })
	deps := api.Deps{
		Store: s, Blobs: blobs, VaultRoot: dir, Cfg: cfg,
		EnsureEmail: processing.EnsureEmailTarget, PublishEmailDocuments: processing.PublishEmailDocuments,
	}
	if configure != nil {
		configure(&deps)
	}
	srv := api.NewServer(deps)
	t.Cleanup(srv.Close)
	requests := &serverRequests{}
	handler := srv.Handler()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.active.Add(1)
		defer requests.active.Done()
		if requests.pauseNextStreamUntilCanceled.Swap(false) {
			w = pauseAfterFlush{w, r.Context().Done()}
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	return daemonconn.New(ts.URL, clientKey), s, requests
}

func TestRoundTrip(t *testing.T) {
	c, s := newClient(t, serverKey)
	ctx := t.Context()

	dir, err := c.API().CreateNode(ctx, &apiclient.CreateNodeRequestOptions{Body: &apiclient.CreateNodeBody{ParentID: s.RootID(), Name: "docs", Kind: "dir"}})

	require.NoError(t, err)
	assert.Equal(t, "/docs", dir.Path)
	createdByPath, err := c.MkdirPath(ctx, "/docs/2026/")
	require.NoError(t, err)
	assert.Equal(t, "/docs/2026", createdByPath.Path)
	assert.Equal(t, dir.ID, *createdByPath.ParentID)

	got, err := c.API().ResolvePath(ctx, &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/docs"}})

	require.NoError(t, err)
	assert.Equal(t, dir.ID, got.ID)

	renamed, err := c.API().MoveNode(ctx, &apiclient.MoveNodeRequestOptions{PathParams: &apiclient.MoveNodePath{ID: dir.ID}, Header: &apiclient.MoveNodeHeaders{IfMatch: strconv.Quote(strconv.FormatInt(got.Revision, 10))}, Body: &apiclient.MoveNodeBody{NewName: new("papers"), NewParentID: nil}})

	require.NoError(t, err)
	assert.Equal(t, "/papers", renamed.Path)

	moved, err := c.API().MovePath(ctx, &apiclient.MovePathRequestOptions{Body: &apiclient.MovePathBody{SrcPath: "/papers", DestPath: "/docs"}})

	require.NoError(t, err)
	assert.Equal(t, "/docs", moved.Path)

	movedAgain, err := c.MoveToPath(ctx, moved.ID, moved.Revision, "/filed")
	require.NoError(t, err)
	assert.Equal(t, "/filed", movedAgain.Path)

	kids, err := c.Children(ctx, s.RootID())
	require.NoError(t, err)
	assert.Len(t, kids, 1)

	trashed, err := c.API().TrashPath(ctx, &apiclient.TrashPathRequestOptions{Body: &apiclient.TrashPathBody{Path: "/filed"}})

	require.NoError(t, err)
	restored, err := c.API().RestoreNode(ctx, &apiclient.RestoreNodeRequestOptions{PathParams: &apiclient.RestoreNodePath{ID: dir.ID}, Header: &apiclient.RestoreNodeHeaders{IfMatch: strconv.Quote(strconv.FormatInt(trashed.Revision, 10))}})

	require.NoError(t, err)
	assert.Equal(t, "/filed", restored.Path)
}

func TestProvenanceReturnsStableOriginAuthority(t *testing.T) {
	c, s := newClient(t, serverKey)
	run, err := s.BeginIngest(t.Context(), "watch", "agent-sessions")
	require.NoError(t, err)
	node, added, err := s.IngestFile(t.Context(), run, s.RootID(), "session.jsonl",
		strings.Repeat("a", 64), 7, "application/x-ndjson", "closed/session.jsonl",
		"2026-07-21T13:14:15Z")
	require.NoError(t, err)
	require.True(t, added)

	page, err := c.Provenance(t.Context(), node.ID, 10, 0)
	require.NoError(t, err)
	assert.Equal(t, node.ID, page.Node.ID)
	assert.Equal(t, "/session.jsonl", page.Node.Path)
	assert.Equal(t, 1, page.Total)
	require.Len(t, page.Items, 1)
	assert.Equal(t, run.ID(), page.Items[0].IngestID)
	assert.Equal(t, "watch", page.Items[0].SourceKind)
	assert.Equal(t, "agent-sessions", page.Items[0].SourceDescription)
	assert.True(t, page.Items[0].Active)
}

func TestProvenanceRejectsMalformedAuthority(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.MarshalWrite(w, api.ProvenancePage{
			Node: api.Node{ID: 42, Kind: "file", Revision: 1, Path: "/session.jsonl"},
			Items: []api.ProvenanceFact{{
				Identity: "not-a-digest", NodeID: 42,
				IngestID:        "11111111-1111-4111-8111-111111111111",
				IngestStartedAt: "2026-07-21T13:14:15Z", SourceKind: "watch",
				SourceDescription: "agent-sessions", OriginalPath: "closed/session.jsonl",
			}},
			Total: 1, Limit: 10, Offset: 0,
		})
	}))
	t.Cleanup(ts.Close)

	_, err := daemonconn.New(ts.URL, "key").Provenance(t.Context(), 42, 10, 0)
	require.ErrorContains(t, err, "invalid authority")
}

func TestSearchWithOptionsUsesStableTagIdentity(t *testing.T) {
	c, s := newClient(t, serverKey)
	ctx := t.Context()
	tag, err := s.CreateTag(ctx, "renewal")
	require.NoError(t, err)
	directory, err := s.Mkdir(ctx, s.RootID(), "policies")
	require.NoError(t, err)
	tagged, err := s.CreateFile(
		ctx, directory.ID, "insurance-renewal.pdf", strings.Repeat("a", 64), 1, "application/pdf",
	)
	require.NoError(t, err)
	_, err = s.CreateFile(
		ctx, s.RootID(), "insurance-draft.pdf", strings.Repeat("b", 64), 1, "application/pdf",
	)
	require.NoError(t, err)
	_, err = s.AssignTag(ctx, tag.ID, tagged.ID, tagged.Revision)
	require.NoError(t, err)

	report, err := c.SearchWithOptions(
		ctx, "insurance", 10, daemonconn.SearchOptions{
			TagID: tag.ID, MIMEType: "APPLICATION/PDF", UnderNodeID: directory.ID,
			ModifiedSince: "2000-01-01T00:00:00-05:00", ModifiedBefore: "2100-01-01T00:00:00Z",
		},
	)
	require.NoError(t, err)
	assert.Equal(t, tag.ID, report.TagID)
	assert.Equal(t, "application/pdf", report.MIMEType)
	assert.Equal(t, directory.ID, report.UnderNodeID)
	assert.Equal(t, "2000-01-01T05:00:00.000000000Z", report.ModifiedSince)
	assert.Equal(t, "2100-01-01T00:00:00.000000000Z", report.ModifiedBefore)
	require.Len(t, report.Hits, 1)
	assert.Equal(t, tagged.ID, report.Hits[0].Node.ID)

	filterReport, err := c.SearchWithOptions(ctx, "", 10, daemonconn.SearchOptions{TagID: tag.ID})
	require.NoError(t, err)
	require.Len(t, filterReport.Hits, 1)
	assert.Equal(t, "filter", filterReport.Hits[0].Match)
	_, err = c.SearchWithOptions(ctx, "", 10, daemonconn.SearchOptions{})
	require.ErrorIs(t, err, querystore.ErrSearchQueryRequired)
	code, ok := daemonconn.ProblemCode(err)
	require.True(t, ok)
	assert.Equal(t, "search_query_required", code)

	_, err = c.SearchWithOptions(ctx, "insurance", 10, daemonconn.SearchOptions{TagID: "bad"})
	require.ErrorContains(t, err, "canonical UUIDv4")
	_, err = c.SearchWithOptions(ctx, "insurance", 10, daemonconn.SearchOptions{
		MIMEType: "application/pdf; version=1",
	})
	require.ErrorContains(t, err, "must not include parameters")
	_, err = c.SearchWithOptions(ctx, "insurance", 10, daemonconn.SearchOptions{UnderNodeID: -1})
	require.ErrorContains(t, err, "directory node ID must be positive")
	_, err = c.SearchWithOptions(ctx, "insurance", 10, daemonconn.SearchOptions{
		ModifiedSince: "2100-01-01T00:00:00Z", ModifiedBefore: "2000-01-01T00:00:00Z",
	})
	require.ErrorContains(t, err, "must be earlier")
}

func TestMoveToPathValidatesRequestBeforeTransport(t *testing.T) {
	c := daemonconn.New("http://127.0.0.1:1", serverKey)

	_, err := c.MoveToPath(t.Context(), 0, 1, "/filed")
	require.ErrorContains(t, err, "node ID must be positive")
	_, err = c.MoveToPath(t.Context(), 1, 0, "/filed")
	require.ErrorContains(t, err, "revision must be positive")
	_, err = c.MoveToPath(t.Context(), 1, 1, "filed")
	require.ErrorContains(t, err, "destination path must be absolute")
}

func TestAuditStatusBindsOnlyScopeTargetToEnrollmentBaseline(t *testing.T) {
	const (
		vaultID     = "11111111-1111-4111-8111-111111111111"
		lineageID   = "22222222-2222-4222-8222-222222222222"
		scopeID     = "33333333-3333-4333-8333-333333333333"
		operationID = "44444444-4444-4444-8444-444444444444"
	)
	enrollmentDigest := strings.Repeat("a", 64)
	inheritedDigest := strings.Repeat("b", 64)
	base := api.AuditStatus{
		Enabled: true, VaultID: vaultID, LineageID: lineageID,
		OperationSequenceHighWater: 2, AllocationEntryCount: 2,
		AllocationHead: strings.Repeat("c", 64),
		Scopes: []api.AuditScopeStatus{{
			ID: scopeID, TargetNodeID: 7, TargetPath: "/Taxes",
			EnableOperationID: operationID, BaselineDigest: enrollmentDigest,
			MemberCount: 2, EntryCount: 2, ChainHead: strings.Repeat("d", 64),
		}},
	}
	tests := []struct {
		name    string
		nodeID  int64
		path    string
		digest  string
		wantErr bool
	}{
		{name: "scope target", nodeID: 7, path: "/Taxes", digest: enrollmentDigest},
		{name: "inherited node", nodeID: 8, path: "/Taxes/2027", digest: inheritedDigest},
		{name: "mismatched scope target", nodeID: 7, path: "/Taxes", digest: inheritedDigest, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			status := base
			status.Membership = &api.AuditMembershipStatus{
				NodeID: test.nodeID, Path: test.path, Protected: true,
				ScopeIDs: []string{scopeID}, BaselineDigests: []string{test.digest},
			}
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.MarshalWrite(w, status)
			}))
			t.Cleanup(ts.Close)
			_, err := daemonconn.New(ts.URL, "key").AuditStatus(t.Context(), "", test.nodeID)
			if test.wantErr {
				require.ErrorContains(t, err, "invalid node membership binding")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestEnableAuditRequiresEnabledScopeIdentity(t *testing.T) {
	status := api.AuditStatus{
		Enabled:                    true,
		VaultID:                    "11111111-1111-4111-8111-111111111111",
		LineageID:                  "22222222-2222-4222-8222-222222222222",
		OperationSequenceHighWater: 1,
		AllocationEntryCount:       1,
		AllocationHead:             strings.Repeat("a", 64),
		Scopes: []api.AuditScopeStatus{{
			ID: "33333333-3333-4333-8333-333333333333", TargetNodeID: 7,
			TargetPath:        "/Taxes",
			EnableOperationID: "44444444-4444-4444-8444-444444444444",
			BaselineDigest:    strings.Repeat("b", 64), MemberCount: 1,
			EntryCount: 1, ChainHead: strings.Repeat("c", 64),
		}},
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.MarshalWrite(w, status)
	}))
	t.Cleanup(ts.Close)

	_, err := daemonconn.New(ts.URL, "key").EnableAudit(t.Context(), "preview-token", true)
	require.ErrorContains(t, err, "lacks enabled scope identity")
}

func TestTagRoundTrip(t *testing.T) {
	c, s := newClient(t, serverKey)
	ctx := t.Context()
	node, err := c.API().CreateNode(ctx, &apiclient.CreateNodeRequestOptions{Body: &apiclient.CreateNodeBody{ParentID: s.RootID(), Name: "records", Kind: "dir"}})

	require.NoError(t, err)

	tag, err := c.CreateTag(ctx, " cafe\u0301 ")
	require.NoError(t, err)
	assert.Equal(t, "café", tag.Name)
	assert.Equal(t, int64(1), tag.Revision)
	assert.Zero(t, tag.AssignmentCount)
	byName, err := c.TagByName(ctx, "café")
	require.NoError(t, err)
	assert.Equal(t, tag, byName)
	byID, err := c.Tag(ctx, tag.ID)
	require.NoError(t, err)
	assert.Equal(t, tag, byID)
	_, err = c.AssignTag(ctx, tag.ID, node.ID, 0)
	require.ErrorContains(t, err, "revision must be positive")

	receipt, err := c.AssignTagPath(ctx, tag.ID, "/records")
	require.NoError(t, err)
	assert.True(t, receipt.Changed)
	assert.Equal(t, node.Revision+1, receipt.Node.Revision)
	assert.Equal(t, 1, receipt.Tag.AssignmentCount)
	assert.Equal(t, int64(2), receipt.Tag.Revision)

	receipt, err = c.AssignTag(ctx, tag.ID, node.ID, receipt.Node.Revision)
	require.NoError(t, err)
	assert.False(t, receipt.Changed)
	assert.Equal(t, int64(2), receipt.Node.Revision)

	page, err := c.Tags(ctx, 10, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, page.Total)
	require.Len(t, page.Items, 1)
	assert.Equal(t, tag.ID, page.Items[0].ID)
	page, err = c.NodeTags(ctx, node.ID, 10, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, page.Total)

	nodes, err := c.TaggedNodes(ctx, tag.ID, 10, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, nodes.Total)
	require.Len(t, nodes.Items, 1)
	assert.Equal(t, "/records", nodes.Items[0].Path)

	tag, err = c.RenameTag(ctx, tag.ID, receipt.Tag.Revision, " archive ")
	require.NoError(t, err)
	assert.Equal(t, "archive", tag.Name)
	assert.Equal(t, int64(3), tag.Revision)
	node, err = c.API().ResolvePath(ctx, &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/records"}})

	require.NoError(t, err)
	assert.Equal(t, int64(3), node.Revision)

	receipt, err = c.UnassignTagPath(ctx, tag.ID, "/records")
	require.NoError(t, err)
	assert.True(t, receipt.Changed)
	assert.Zero(t, receipt.Tag.AssignmentCount)
	assert.Equal(t, int64(4), receipt.Tag.Revision)
	deleted, err := c.DeleteTag(ctx, tag.ID, receipt.Tag.Revision)
	require.NoError(t, err)
	assert.Zero(t, deleted.RemovedAssignments)
	_, err = c.Tag(ctx, tag.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestErrorMapping(t *testing.T) {
	c, s := newClient(t, serverKey)
	ctx := t.Context()

	_, err := c.API().ResolvePath(ctx, &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/missing"}})

	require.ErrorIs(t, err, corestore.ErrNotFound)

	d, err := c.API().CreateNode(ctx, &apiclient.CreateNodeRequestOptions{Body: &apiclient.CreateNodeBody{ParentID: s.RootID(), Name: "dup", Kind: "dir"}})

	require.NoError(t, err)
	_, err = c.API().CreateNode(ctx, &apiclient.CreateNodeRequestOptions{Body: &apiclient.CreateNodeBody{ParentID: s.RootID(), Name: "dup", Kind: "dir"}})

	require.ErrorIs(t, err, corestore.ErrExists)

	_, err = c.API().MoveNode(ctx, &apiclient.MoveNodeRequestOptions{PathParams: &apiclient.MoveNodePath{ID: d.ID}, Header: &apiclient.MoveNodeHeaders{IfMatch: strconv.Quote(strconv.FormatInt(d.Revision+99, 10))}, Body: &apiclient.MoveNodeBody{NewName: new("x"), NewParentID: nil}})

	require.ErrorIs(t, err, corestore.ErrStaleRevision)
}

func TestDeferredRetirementProblemKeepsTypedClientError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusServiceUnavailable)
		if err := json.MarshalWrite(w, api.Error{
			Title: http.StatusText(http.StatusServiceUnavailable), Status: http.StatusServiceUnavailable,
			Code: "pack_retirement_deferred", Detail: "replacement committed; run storage pack",
		}); err != nil {
			t.Errorf("encoding problem response: %v", err)
		}
	}))
	t.Cleanup(ts.Close)
	c := daemonconn.New(ts.URL, "key")
	_, err := c.API().StorageRepack(t.Context(), &apiclient.StorageRepackRequestOptions{Body: &apiclient.StorageRepackBody{MaxBytes: new(int64(0)), MinAge: new(time.Duration(0).String()), MinDeadBytes: new(int64(0))}})

	require.ErrorIs(t, err, packstore.ErrPackRetirementDeferred)
}

func TestAPIKeySent(t *testing.T) {
	c, _ := newClient(t, serverKey)
	_, healthErr := c.API().Health(t.Context())
	require.NoError(t, healthErr)
	_, err := c.API().ListTrash(t.Context(), &apiclient.ListTrashRequestOptions{})

	// authed route succeeds only with the key
	require.NoError(t, err)
}

func TestStoragePackRoundTrip(t *testing.T) {
	c, _ := newClient(t, serverKey)
	src := filepath.Join(t.TempDir(), "pack.txt")
	require.NoError(t, os.WriteFile(src, []byte("pack me"), 0o600))
	ingested, err := c.API().Ingest(t.Context(), &apiclient.IngestRequestOptions{Body: &apiclient.IngestBody{Paths: []string{src}, Dest: "/inbox"}})

	require.NoError(t, err)
	require.Equal(t, 1, ingested.Added)

	report, err := c.API().StoragePack(t.Context(), &apiclient.StoragePackRequestOptions{Body: &apiclient.StoragePackBody{MaxBytes: new(int64(1))}})

	require.NoError(t, err)
	assert.Equal(t, 1, report.BlobsPacked)
	assert.True(t, report.BudgetExhausted)
}

func TestIngestStreamRoundTrip(t *testing.T) {
	c, _ := newClient(t, serverKey)
	src := filepath.Join(t.TempDir(), "stream.txt")
	content := []byte("stream this ingest")
	require.NoError(t, os.WriteFile(src, content, 0o600))

	var events []api.IngestProgress
	report, err := c.IngestStream(t.Context(), []string{src}, "/inbox", daemonconn.IngestOptions{},
		func(event api.IngestProgress) { events = append(events, event) })
	require.NoError(t, err)
	assert.Equal(t, 1, report.Added)
	assert.Empty(t, report.Failed)
	require.NotEmpty(t, events)

	finalStages := map[string]api.IngestProgress{}
	for _, event := range events {
		if event.Final {
			finalStages[event.Stage] = event
		}
	}
	require.Contains(t, finalStages, "scan")
	require.Contains(t, finalStages, "ingest")
	assert.Equal(t, int64(1), finalStages["ingest"].Done)
	assert.Equal(t, int64(len(content)), finalStages["ingest"].BytesDone)
}

func TestIngestClientCarriesSelectionRulesToEveryRoute(t *testing.T) {
	var bodies []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		bodies = append(bodies, string(body))
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/ingest/stream" {
			w.Header().Set("Content-Type", "application/x-ndjson")
			_ = json.MarshalWrite(w, api.IngestEvent{Type: "result", Report: &api.IngestReport{}})
			return
		}
		_ = json.MarshalWrite(w, map[string]any{})
	}))
	t.Cleanup(ts.Close)
	c := daemonconn.New(ts.URL, "key")
	include := []string{"*.txt"}
	exclude := []string{"skip.txt"}
	_, err := c.API().PreflightIngest(t.Context(), &apiclient.PreflightIngestRequestOptions{Body: &apiclient.PreflightIngestBody{Paths: []string{"/source"}, Include: include, Exclude: exclude}})

	require.NoError(t, err)
	_, err = c.API().Ingest(t.Context(), &apiclient.IngestRequestOptions{Body: &apiclient.IngestBody{Paths: []string{"/source"}, Dest: "/inbox", Include: include, Exclude: exclude, Replace: false, CollectionLabel: nil}})

	require.NoError(t, err)
	_, err = c.IngestStream(t.Context(), []string{"/source"}, "/inbox", daemonconn.IngestOptions{Include: include, Exclude: exclude}, nil)
	require.NoError(t, err)
	require.Len(t, bodies, 3)
	for _, body := range bodies {
		assert.Contains(t, body, `"include":["*.txt"]`)
		assert.Contains(t, body, `"exclude":["skip.txt"]`)
	}
}

func TestIngestOptionsSendReplaceToJSONAndStream(t *testing.T) {
	var bodies []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		bodies = append(bodies, string(body))
		if r.URL.Path == "/api/v1/ingest/stream" {
			w.Header().Set("Content-Type", "application/x-ndjson")
			_ = json.MarshalWrite(w, api.IngestEvent{
				Type: "result", Report: &api.IngestReport{IngestID: "stream-run"},
			})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.MarshalWrite(w, api.IngestReport{IngestID: "json-run"})
	}))
	t.Cleanup(ts.Close)

	c := daemonconn.New(ts.URL, serverKey)
	label := "Review set"
	opts := daemonconn.IngestOptions{
		Exclude: []string{"cache"}, Replace: true, CollectionLabel: &label,
	}
	jsonReport, err := c.API().Ingest(t.Context(), &apiclient.IngestRequestOptions{Body: &apiclient.IngestBody{Paths: []string{"/source"}, Dest: "/inbox", Include: opts.Include, Exclude: opts.Exclude, Replace: opts.Replace, CollectionLabel: opts.CollectionLabel}})

	require.NoError(t, err)
	assert.Equal(t, "json-run", jsonReport.IngestID)
	streamReport, err := c.IngestStream(t.Context(), []string{"/source"}, "/inbox", opts, nil)
	require.NoError(t, err)
	assert.Equal(t, "stream-run", streamReport.IngestID)
	require.Len(t, bodies, 2)
	for _, body := range bodies {
		assert.Contains(t, body, `"replace":true`)
		assert.Contains(t, body, `"exclude":["cache"]`)
		assert.Contains(t, body, `"collection_label":"Review set"`)
	}
}

func TestProgressStreamPreservesProblemCode(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		_ = json.MarshalWrite(w, api.IngestEvent{Type: "error", Error: &api.Error{
			Title: "Validation failed", Status: http.StatusUnprocessableEntity,
			Code: "validation", Detail: "invalid ingest request",
		}})
	}))
	t.Cleanup(ts.Close)

	_, err := daemonconn.New(ts.URL, "key").IngestStream(
		t.Context(), []string{"/source"}, "/inbox", daemonconn.IngestOptions{}, nil)
	require.Error(t, err)
	code, ok := daemonconn.ProblemCode(err)
	assert.True(t, ok)
	assert.Equal(t, "validation", code)
}

func TestMaintenanceBusyProblemIsRetryableAndTyped(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.MarshalWrite(w, api.Error{
			Title: "Service Unavailable", Status: http.StatusServiceUnavailable,
			Code: "maintenance_busy", Detail: "vault maintenance is running",
		})
	}))
	t.Cleanup(ts.Close)

	_, err := daemonconn.New(ts.URL, "key").API().VaultInfo(t.Context())

	require.ErrorIs(t, err, daemonconn.ErrMaintenanceBusy)
	code, ok := daemonconn.ProblemCode(err)
	assert.True(t, ok)
	assert.Equal(t, "maintenance_busy", code)
}

func TestJSONMethodsRejectInvalidUTF8BeforeRequest(t *testing.T) {
	var requests atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(ts.Close)
	c := daemonconn.New(ts.URL, "key")
	invalidPath := string([]byte{'/', 'b', 'a', 'd', 0xff})

	tests := []struct {
		name string
		call func() error
	}{
		{name: "ordinary", call: func() error {
			_, err := c.API().Ingest(t.Context(), &apiclient.IngestRequestOptions{Body: &apiclient.IngestBody{Paths: []string{invalidPath}, Dest: "/inbox", Include: nil, Exclude: nil, Replace: false, CollectionLabel: nil}})

			return err
		}},
		{name: "stream", call: func() error {
			_, err := c.IngestStream(t.Context(), []string{invalidPath}, "/inbox", daemonconn.IngestOptions{}, nil)
			return err
		}},
		{name: "preflight", call: func() error {
			_, err := c.API().PreflightIngest(t.Context(), &apiclient.PreflightIngestRequestOptions{Body: &apiclient.PreflightIngestBody{Paths: []string{invalidPath}, Include: nil, Exclude: nil}})

			return err
		}},
		{name: "mkdir name", call: func() error {
			_, err := c.API().CreateNode(t.Context(), &apiclient.CreateNodeRequestOptions{Body: &apiclient.CreateNodeBody{ParentID: 1, Name: invalidPath, Kind: "dir"}})

			return err
		}},
		{name: "mkdir path", call: func() error {
			_, err := c.MkdirPath(t.Context(), invalidPath)
			return err
		}},
		{name: "move name", call: func() error {
			_, err := c.API().MoveNode(t.Context(), &apiclient.MoveNodeRequestOptions{PathParams: &apiclient.MoveNodePath{ID: 2}, Header: &apiclient.MoveNodeHeaders{IfMatch: strconv.Quote(strconv.FormatInt(1, 10))}, Body: &apiclient.MoveNodeBody{NewName: new(invalidPath), NewParentID: nil}})

			return err
		}},
		{name: "move source path", call: func() error {
			_, err := c.API().MovePath(t.Context(), &apiclient.MovePathRequestOptions{Body: &apiclient.MovePathBody{SrcPath: invalidPath, DestPath: "/dest"}})

			return err
		}},
		{name: "move destination path", call: func() error {
			_, err := c.API().MovePath(t.Context(), &apiclient.MovePathRequestOptions{Body: &apiclient.MovePathBody{SrcPath: "/source", DestPath: invalidPath}})

			return err
		}},
		{name: "trash path", call: func() error {
			_, err := c.API().TrashPath(t.Context(), &apiclient.TrashPathRequestOptions{Body: &apiclient.TrashPathBody{Path: invalidPath}})

			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := requests.Load()
			err := tt.call()
			require.Error(t, err)
			assert.Equal(t, before, requests.Load(), "invalid text must not reach JSON or HTTP")
		})
	}
}

func TestMkdirPathValidatesRequestAndReceipt(t *testing.T) {
	var requests atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"1"`)
		w.WriteHeader(http.StatusCreated)
		_ = json.MarshalWrite(w, api.Node{
			ID: 9, ParentID: new(int64(1)), Name: "other", Kind: "dir",
			Revision: 1, Path: "/wrong",
		})
	}))
	t.Cleanup(ts.Close)
	c := daemonconn.New(ts.URL, "key")

	_, err := c.MkdirPath(t.Context(), "relative")
	require.ErrorContains(t, err, "must be absolute")
	_, err = c.MkdirPath(t.Context(), "/")
	require.ErrorContains(t, err, "must not be the vault root")
	assert.Zero(t, requests.Load())

	_, err = c.MkdirPath(t.Context(), "/expected")
	require.ErrorContains(t, err, "inconsistent directory authority")
	assert.Equal(t, int64(1), requests.Load())
}

func TestBackupCreateStreamRoundTripAndTypedError(t *testing.T) {
	c, _, requests := newTrackedClient(t, serverKey, nil)
	repoPath := filepath.Join(t.TempDir(), "repo")
	_, err := c.API().InitBackupRepository(t.Context(), &apiclient.InitBackupRepositoryRequestOptions{Body: &apiclient.InitBackupRepositoryBody{Repo: new(repoPath)}})

	require.NoError(t, err)
	src := filepath.Join(t.TempDir(), "backup.txt")
	require.NoError(t, os.WriteFile(src, []byte("stream this backup"), 0o600))
	_, err = c.API().Ingest(t.Context(), &apiclient.IngestRequestOptions{Body: &apiclient.IngestBody{Paths: []string{src}, Dest: "/inbox"}})

	require.NoError(t, err)

	var events []api.BackupProgress
	snapshot, err := c.BackupCreateStream(t.Context(), daemonconn.BackupCreateOptions{
		Repo: repoPath, Tag: "client", Jobs: 1,
	}, func(event api.BackupProgress) { events = append(events, event) })
	require.NoError(t, err)
	assert.Equal(t, "client", snapshot.Tag)
	assert.Equal(t, int64(1), snapshot.Files)
	finalStages := map[string]bool{}
	for _, event := range events {
		if event.Final {
			finalStages[event.Stage] = true
		}
	}
	for _, stage := range []string{"freeze", "metadata", "attachments", "seal"} {
		assert.True(t, finalStages[stage], "stage %q emitted a final event", stage)
	}

	cancelCtx, cancel := context.WithCancel(t.Context())
	_, err = c.BackupCreateStream(cancelCtx, daemonconn.BackupCreateOptions{Repo: repoPath},
		func(api.BackupProgress) { cancel() })
	require.Error(t, err)

	repo, err := backup.Open(repoPath)
	require.NoError(t, err)
	// The cancelled backup has unwound once its handler returns.
	requests.waitIdle()
	lock, err := repo.AcquireExclusiveLock("test", false)
	require.NoError(t, err, "server-side cancellation must release the repository lock")
	t.Cleanup(func() { _ = lock.Release() })
	// The daemon may finish before it receives the client's cancellation.
	// Check lock release above; use the known snapshot for later round trips.
	_, err = c.BackupCreateStream(t.Context(), daemonconn.BackupCreateOptions{Repo: repoPath}, nil)
	require.ErrorIs(t, err, backup.ErrRepoLocked)
	require.NoError(t, lock.Release())

	var verifyEvents []api.BackupProgress
	verified, err := c.BackupVerifyStream(t.Context(), daemonconn.BackupVerifyOptions{
		Repo: repoPath, SnapshotID: snapshot.ID, Jobs: 1,
	}, func(event api.BackupProgress) { verifyEvents = append(verifyEvents, event) })
	require.NoError(t, err)
	assert.Equal(t, []string{snapshot.ID}, verified.Snapshots)
	assert.Positive(t, verified.BlobsChecked)
	assert.Positive(t, verified.BytesRead)
	assert.Empty(t, verified.Problems)
	require.NotEmpty(t, verifyEvents)
	assert.Equal(t, "verify", verifyEvents[len(verifyEvents)-1].Stage)
	assert.True(t, verifyEvents[len(verifyEvents)-1].Final)

	quick, err := c.API().VerifyBackupRepository(t.Context(), &apiclient.VerifyBackupRepositoryRequestOptions{Body: &apiclient.VerifyBackupRepositoryBody{Repo: new(repoPath), SnapshotID: new(snapshot.ID), All: new(false), Quick: new(true), Jobs: new(int64(0)), ForceUnlock: new(false)}})

	require.NoError(t, err)
	assert.Equal(t, []string{snapshot.ID}, quick.Snapshots)
	assert.Positive(t, quick.BytesRead, "quick verification still reads metadata")

	cancelledTarget := filepath.Join(t.TempDir(), "cancelled-restore")
	restoreCtx, cancelRestore := context.WithCancel(t.Context())
	defer cancelRestore()
	// Flushing progress doesn't mean the client has read it. Hold the restore
	// at its first progress event until the server sees the client disconnect.
	requests.pauseNextStreamUntilCanceled.Store(true)
	_, err = c.BackupRestoreStream(restoreCtx, daemonconn.BackupRestoreOptions{
		Repo: repoPath, Target: cancelledTarget, SnapshotID: snapshot.ID, Jobs: 1,
	}, func(api.BackupProgress) { cancelRestore() })
	require.ErrorIs(t, err, context.Canceled)
	requests.waitIdle()
	_, err = os.Stat(filepath.Join(cancelledTarget, "docbank.db"))
	require.ErrorIs(t, err, os.ErrNotExist, "cancelled restore must not publish its database")
	lock, err = repo.AcquireExclusiveLock("restore-cancel-test", false)
	require.NoError(t, err, "server-side cancellation must release the restore repository lock")
	require.NoError(t, lock.Release())

	completedTarget := filepath.Join(t.TempDir(), "completed-restore")
	lateCtx, cancelLate := context.WithCancel(t.Context())
	defer cancelLate()
	_, err = c.BackupRestoreStream(lateCtx, daemonconn.BackupRestoreOptions{
		Repo: repoPath, Target: completedTarget, SnapshotID: snapshot.ID, Jobs: 1,
	}, func(api.BackupProgress) {
		// Let the daemon finish while this small response is buffered.
		requests.waitIdle()
		cancelLate()
	})
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "check the target before retrying")
	require.FileExists(t, filepath.Join(completedTarget, "docbank.db"), "client cancellation cannot undo a completed restore")

	var restoreEvents []api.BackupProgress
	restored, err := c.BackupRestoreStream(t.Context(), daemonconn.BackupRestoreOptions{
		Repo: repoPath, Target: filepath.Join(t.TempDir(), "stream-restore"),
		SnapshotID: snapshot.ID, Jobs: 1,
	}, func(event api.BackupProgress) { restoreEvents = append(restoreEvents, event) })
	require.NoError(t, err)
	assert.Equal(t, snapshot.ID, restored.SnapshotID)
	assert.Equal(t, int64(1), restored.DocumentBlobs)
	assert.Equal(t, int64(1), restored.PackedBlobs)
	assert.True(t, restored.Proof.ContentVerified)
	require.NotEmpty(t, restoreEvents)
	assert.Equal(t, "restore_stats", restoreEvents[len(restoreEvents)-1].Stage)
	assert.True(t, restoreEvents[len(restoreEvents)-1].Final)

	response, requestErr := c.API().RestoreBackupSnapshot(t.Context(),
		&apiclient.RestoreBackupSnapshotRequestOptions{Body: &apiclient.BackupRestoreRequest{
			Repo: new(repoPath), Target: filepath.Join(t.TempDir(), "json-restore"),
			SnapshotID: new(snapshot.ID), Jobs: new(int64(1)),
		}})

	err = requestErr

	if err == nil {
		restored = *response
	}

	require.NoError(t, err)
	assert.Equal(t, snapshot.ID, restored.SnapshotID)
	assert.True(t, restored.Proof.SQLiteIntegrity)
}

func TestContentIdentityAndVerificationRoundTrip(t *testing.T) {
	c, _ := newClient(t, serverKey)
	content := []byte("remote writer evidence")
	src := filepath.Join(t.TempDir(), "evidence.txt")
	require.NoError(t, os.WriteFile(src, content, 0o600))
	report, err := c.API().Ingest(t.Context(), &apiclient.IngestRequestOptions{Body: &apiclient.IngestBody{Paths: []string{src}, Dest: "/inbox"}})

	require.NoError(t, err)
	require.Equal(t, 1, report.Added)

	node, err := c.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: "/inbox/evidence.txt"}})

	require.NoError(t, err)
	sum := sha256.Sum256(content)
	wantHash := hex.EncodeToString(sum[:])
	assert.Equal(t, wantHash, node.BlobHash)
	auxiliary := md5.Sum(content) //nolint:gosec // Explicit auxiliary MD5 assertion.
	wantMD5 := hex.EncodeToString(auxiliary[:])
	assert.Equal(t, wantMD5, node.MD5)
	require.NotEmpty(t, node.CurrentVersionID)

	page, err := c.API().ListContentVersions(t.Context(), &apiclient.ListContentVersionsRequestOptions{PathParams: &apiclient.ListContentVersionsPath{ID: node.ID}, Query: &apiclient.ListContentVersionsQuery{Limit: new(int64(10)), Offset: new(int64(0))}})

	require.NoError(t, err)
	assert.Equal(t, 1, page.Total)
	require.Len(t, page.Items, 1)
	assert.Equal(t, node.CurrentVersionID, page.Items[0].ID)
	assert.Equal(t, wantMD5, page.Items[0].MD5)
	version, err := c.API().GetContentVersion(t.Context(), &apiclient.GetContentVersionRequestOptions{PathParams: &apiclient.GetContentVersionPath{VersionID: node.CurrentVersionID}})

	require.NoError(t, err)
	assert.Equal(t, page.Items[0], *version)
	looseRefs, err := c.ContentReferences(t.Context(), wantHash, 10, 0, processingstore.ContentReferenceOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, looseRefs.Total)
	require.Len(t, looseRefs.Items, 1)
	assert.Equal(t, node.ID, looseRefs.Items[0].Node.ID)
	assert.Equal(t, node.CurrentVersionID, looseRefs.Items[0].Version.ID)
	assert.True(t, looseRefs.Items[0].IsCurrent)
	assert.Equal(t, "/inbox/evidence.txt", looseRefs.Items[0].Path)
	exhaustedRefs, err := c.ContentReferences(t.Context(), wantHash, 1, 10, processingstore.ContentReferenceOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, exhaustedRefs.Total)
	assert.Empty(t, exhaustedRefs.Items)

	stream, err := c.Content(t.Context(), node.ID)
	require.NoError(t, err)
	assert.Equal(t, node.CurrentVersionID, stream.VersionID)
	assert.Equal(t, wantHash, stream.BlobHash)
	assert.Equal(t, int64(len(content)), stream.Size)
	var got bytes.Buffer
	_, err = stream.CopyVerified(&got)
	require.NoError(t, err)
	require.NoError(t, stream.Close())
	assert.Equal(t, content, got.Bytes())
	assert.Equal(t, "sha-256=:"+base64.StdEncoding.EncodeToString(sum[:])+":", stream.ContentDigest())

	verified, err := c.API().VerifyNodeContent(t.Context(), &apiclient.VerifyNodeContentRequestOptions{PathParams: &apiclient.VerifyNodeContentPath{ID: node.ID}, Header: &apiclient.VerifyNodeContentHeaders{IfMatch: strconv.Quote(strconv.FormatInt(node.Revision, 10))}})

	require.NoError(t, err)
	assert.True(t, verified.Verified)
	assert.Equal(t, wantHash, verified.ComputedHash)

	packed, err := c.API().StoragePack(t.Context(), &apiclient.StoragePackRequestOptions{Body: &apiclient.StoragePackBody{MaxBytes: new(int64(0))}})

	require.NoError(t, err)
	require.Equal(t, 1, packed.BlobsPacked)
	packedRefs, err := c.ContentReferences(t.Context(), wantHash, 10, 0, processingstore.ContentReferenceOptions{})
	require.NoError(t, err)
	assert.Equal(t, looseRefs, packedRefs)
	versionStream, err := c.VersionContent(t.Context(), node.CurrentVersionID)
	require.NoError(t, err)
	assert.Equal(t, node.CurrentVersionID, versionStream.VersionID)
	var packedBytes bytes.Buffer
	_, err = versionStream.CopyVerified(&packedBytes)
	require.NoError(t, err)
	require.NoError(t, versionStream.Close())
	assert.Equal(t, content, packedBytes.Bytes())
	assert.Equal(t, "sha-256=:"+base64.StdEncoding.EncodeToString(sum[:])+":",
		versionStream.ContentDigest())
	verified, err = c.API().VerifyNodeContent(t.Context(), &apiclient.VerifyNodeContentRequestOptions{PathParams: &apiclient.VerifyNodeContentPath{ID: node.ID}, Header: &apiclient.VerifyNodeContentHeaders{IfMatch: strconv.Quote(strconv.FormatInt(node.Revision, 10))}})

	require.NoError(t, err)
	assert.True(t, verified.Verified, "the same evidence contract reads packed authority")
	assert.Equal(t, wantHash, verified.ComputedHash)
	_, err = c.ContentReferences(t.Context(), "ABC", 10, 0, processingstore.ContentReferenceOptions{})
	require.ErrorContains(t, err, "canonical lowercase SHA-256")
	_, err = c.ContentReferences(t.Context(), wantHash, 0, 0, processingstore.ContentReferenceOptions{})
	require.ErrorContains(t, err, "between 1 and 1000")
	_, err = c.ContentReferences(t.Context(), wantHash, 1, -1, processingstore.ContentReferenceOptions{})
	require.ErrorContains(t, err, "must not be negative")
}

func TestContentReferencesRejectsInconsistentResponses(t *testing.T) {
	const (
		versionID   = "11111111-1111-4111-8111-111111111111"
		operationID = "22222222-2222-4222-8222-222222222222"
	)
	hash := strings.Repeat("a", 64)
	base := api.ContentReferencePage{
		Items: []api.ContentReference{{
			Version: api.ContentVersion{ID: versionID, NodeID: 7, BlobHash: hash,
				Size: 3, MimeType: "text/plain", NodeRevision: 1,
				IntroducedOperationID: operationID, TransitionKind: "content_create"},
			Node: api.Node{ID: 7, Name: "doc.txt", Kind: "file", CurrentVersionID: versionID,
				BlobHash: hash, Size: 3, MimeType: "text/plain", Revision: 1},
			Path: "/doc.txt", IsCurrent: true,
		}},
		Total: 1, Limit: 10, Offset: 0,
	}
	tests := map[string]func(*api.ContentReferencePage){
		"historical row": func(page *api.ContentReferencePage) {
			page.Items[0].Node.CurrentVersionID = "33333333-3333-4333-8333-333333333333"
			page.Items[0].IsCurrent = false
		},
		"trashed row": func(page *api.ContentReferencePage) {
			page.Items[0].Node.TrashedAt = "2026-07-15T12:00:00.000000000Z"
			page.Items[0].Path = ""
		},
		"size filter": func(page *api.ContentReferencePage) {
			page.Items[0].Version.Size = 4
			page.Items[0].Node.Size = 4
		},
		"requested hash": func(page *api.ContentReferencePage) {
			page.Items[0].Version.BlobHash = strings.Repeat("b", 64)
		},
		"node identity":     func(page *api.ContentReferencePage) { page.Items[0].Node.ID++ },
		"current state":     func(page *api.ContentReferencePage) { page.Items[0].IsCurrent = false },
		"current authority": func(page *api.ContentReferencePage) { page.Items[0].Node.Size++ },
		"path state":        func(page *api.ContentReferencePage) { page.Items[0].Path = "" },
		"trashed path": func(page *api.ContentReferencePage) {
			page.Items[0].Node.TrashedAt = "2026-07-15T12:00:00.000000000Z"
			page.Items[0].Path = "doc.txt"
		},
		"pagination": func(page *api.ContentReferencePage) { page.Total = 0 },
		"missing page": func(page *api.ContentReferencePage) {
			page.Total = 2
			page.Items = nil
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			page := base
			page.Items = append([]api.ContentReference(nil), base.Items...)
			mutate(&page)
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if err := json.MarshalWrite(w, page); err != nil {
					t.Errorf("encoding response: %v", err)
				}
			}))
			t.Cleanup(ts.Close)
			options := processingstore.ContentReferenceOptions{}
			switch name {
			case "historical row", "trashed row", "size filter":
				options = processingstore.ContentReferenceOptions{LiveCurrent: true, Size: new(int64(3))}
			}
			_, err := daemonconn.New(ts.URL, "").ContentReferences(t.Context(), hash, 10, 0, options)
			switch name {
			case "historical row", "trashed row", "size filter":
				require.ErrorContains(t, err, "escaped its filter")
			default:
				require.ErrorContains(t, err, "content-reference response")
			}
		})
	}
}

func TestVersionContentRejectsUnprovenResponses(t *testing.T) {
	const (
		requestedVersion = "11111111-1111-4111-8111-111111111111"
		otherVersion     = "22222222-2222-4222-8222-222222222222"
	)
	content := []byte("version bytes")
	sum := sha256.Sum256(content)
	hash := hex.EncodeToString(sum[:])
	digest := "sha-256=:" + base64.StdEncoding.EncodeToString(sum[:]) + ":"
	tests := []struct {
		name      string
		versionID string
		size      int64
		hash      string
		digest    string
		wantError string
	}{
		{name: "different version", versionID: otherVersion, size: int64(len(content)), hash: hash,
			digest: digest, wantError: "returned version identity"},
		{name: "wrong size", versionID: requestedVersion, size: int64(len(content) + 1), hash: hash,
			digest: digest, wantError: "received 13 bytes, expected 14"},
		{name: "wrong hash", versionID: requestedVersion, size: int64(len(content)), hash: strings.Repeat("0", 64),
			digest: digest, wantError: "computed SHA-256"},
		{name: "missing digest", versionID: requestedVersion, size: int64(len(content)), hash: hash,
			wantError: "lacks terminal Content-Digest"},
		{name: "wrong digest", versionID: requestedVersion, size: int64(len(content)), hash: hash,
			digest:    "sha-256=:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=:",
			wantError: "terminal Content-Digest"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set(api.ContentVersionHeader, tt.versionID)
				w.Header().Set(api.BlobHashHeader, tt.hash)
				w.Header().Set(api.BlobSizeHeader, strconv.FormatInt(tt.size, 10))
				w.Header().Set("Trailer", "Content-Digest")
				_, _ = w.Write(content)
				if tt.digest != "" {
					w.Header().Set("Content-Digest", tt.digest)
				}
			}))
			t.Cleanup(ts.Close)
			stream, err := daemonconn.New(ts.URL, "key").VersionContent(t.Context(), requestedVersion)
			if err != nil {
				require.ErrorContains(t, err, tt.wantError)
				assert.ErrorIs(t, err, daemonconn.ErrIntegrity)
				return
			}
			defer func() { _ = stream.Close() }()
			_, err = stream.CopyVerified(io.Discard)
			require.ErrorContains(t, err, tt.wantError)
			assert.ErrorIs(t, err, daemonconn.ErrIntegrity)
		})
	}
}

func TestVersionContentRange(t *testing.T) {
	const version = "07d32257-e1e6-4ac7-a858-05c21db179b3"
	for _, tc := range []struct {
		name, contentRange, versionID string
		status                        int
		valid                         bool
	}{
		{"window", "bytes 3-5/10", version, http.StatusPartialContent, true},
		{"whole response", "bytes 3-5/10", version, http.StatusOK, false},
		{"wrong offset", "bytes 2-4/10", version, http.StatusPartialContent, false},
		{"wrong total", "bytes 3-5/11", version, http.StatusPartialContent, false},
		{"wrong version", "bytes 3-5/10", "d7f37fa1-e987-41b3-9218-e862fb863862", http.StatusPartialContent, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/api/v1/versions/"+version+"/content", r.URL.Path)
				assert.Equal(t, "bytes=3-5", r.Header.Get("Range"))
				w.Header().Set(api.ContentVersionHeader, tc.versionID)
				w.Header().Set(api.BlobHashHeader, strings.Repeat("a", 64))
				w.Header().Set(api.BlobSizeHeader, "10")
				w.Header().Set("Content-Range", tc.contentRange)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, "def")
			}))
			t.Cleanup(ts.Close)
			stream, err := daemonconn.New(ts.URL, "key").VersionContentRange(t.Context(), version, 3, 6)
			if !tc.valid {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			defer func() { _ = stream.Close() }()
			data, err := io.ReadAll(stream)
			require.NoError(t, err)
			require.Equal(t, "def", string(data))
		})
	}
}

func TestDigestCheckedUploadRoundTrip(t *testing.T) {
	c, s := newClient(t, serverKey)
	content := "client upload"
	sum := sha256.Sum256([]byte(content))
	hash := hex.EncodeToString(sum[:])

	added, err := c.Upload(t.Context(), s.RootID(), "upload.txt", "text/plain",
		hash, int64(len(content)), strings.NewReader(content))
	require.NoError(t, err)
	assert.Equal(t, "added", added.Status)
	assert.Equal(t, hash, added.ComputedHash)
	assert.Equal(t, hash, added.Node.BlobHash)

	skipped, err := c.Upload(t.Context(), s.RootID(), "upload.txt", "text/plain",
		hash, int64(len(content)), strings.NewReader(content))
	require.NoError(t, err)
	assert.Equal(t, "skipped", skipped.Status)
	assert.Equal(t, added.Node.ID, skipped.Node.ID)

	wrong := sha256.Sum256([]byte("wrong"))
	_, err = c.Upload(t.Context(), s.RootID(), "rejected.txt", "text/plain",
		hex.EncodeToString(wrong[:]), int64(len(content)), strings.NewReader(content))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "digest_mismatch")
}

func TestUploadDetectsMediaTypeWhenOmitted(t *testing.T) {
	c, s := newClient(t, serverKey)
	largeText := strings.Repeat("zebra census paragraph ", 40)
	require.Greater(t, len(largeText), 512)

	cases := []struct {
		name           string
		filename       string
		mimeType       string
		body           []byte
		wantPrefix     string
		wantSearchable bool
	}{
		{
			name: "markdown", filename: "notes.md", body: []byte("# Census\n\nzebra\n"),
			wantPrefix: "text/markdown", wantSearchable: true,
		},
		{
			name: "yaml", filename: "config.yaml", body: []byte("animal: zebra\n"),
			wantPrefix: "application/yaml", wantSearchable: true,
		},
		{
			name: "large plain text beyond sniff window", filename: "README", body: []byte(largeText),
			wantPrefix: "text/plain", wantSearchable: true,
		},
		{
			name: "empty text file", filename: "empty.txt", body: nil,
			wantPrefix: "text/plain", wantSearchable: true,
		},
		{
			name: "misnamed png stays binary", filename: "fake.txt",
			body:       []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"),
			wantPrefix: "image/png", wantSearchable: false,
		},
		{
			name: "explicit octet-stream is preserved", filename: "raw.txt",
			mimeType: "application/octet-stream", body: []byte("explicit binary"),
			wantPrefix: "application/octet-stream", wantSearchable: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sum := sha256.Sum256(tc.body)
			hash := hex.EncodeToString(sum[:])
			receipt, err := c.Upload(t.Context(), s.RootID(), tc.filename, tc.mimeType,
				hash, int64(len(tc.body)), bytes.NewReader(tc.body))
			require.NoError(t, err)
			assert.Equal(t, "added", receipt.Status)
			assert.Equal(t, hash, receipt.ComputedHash)
			assert.Equal(t, int64(len(tc.body)), receipt.ComputedSize)
			assert.True(t, strings.HasPrefix(receipt.Node.MimeType, tc.wantPrefix),
				"got %q, want prefix %q", receipt.Node.MimeType, tc.wantPrefix)
			pending, err := s.PendingTextExtractions(t.Context(), 32)
			require.NoError(t, err)
			candidate := peoplestore.ExtractionCandidate{BlobHash: hash, Size: int64(len(tc.body))}
			if tc.wantSearchable {
				assert.Contains(t, pending, candidate)
			} else {
				assert.NotContains(t, pending, candidate)
			}
		})
	}
}

func TestContentReplacementRoundTrip(t *testing.T) {
	c, s := newClient(t, serverKey)
	initial := "initial content"
	initialSum := sha256.Sum256([]byte(initial))
	created, err := c.Upload(t.Context(), s.RootID(), "versioned.txt", "text/plain",
		hex.EncodeToString(initialSum[:]), int64(len(initial)), strings.NewReader(initial))
	require.NoError(t, err)

	replacement := []byte{0x00, 0xff, 'n', 'e', 'w'}
	replacementSum := sha256.Sum256(replacement)
	receipt, err := c.ReplaceContent(t.Context(), created.Node.ID, created.Node.Revision,
		"application/octet-stream", hex.EncodeToString(replacementSum[:]),
		int64(len(replacement)), bytes.NewReader(replacement))
	require.NoError(t, err)
	assert.Equal(t, created.Node.Revision+1, receipt.Node.Revision)
	assert.Equal(t, receipt.Version.ID, receipt.Node.CurrentVersionID)
	assert.Equal(t, "content_replace", receipt.Version.TransitionKind)
	assert.Equal(t, hex.EncodeToString(replacementSum[:]), receipt.ComputedHash)

	var staleBytesRead atomic.Int64
	_, err = c.ReplaceContent(t.Context(), created.Node.ID, created.Node.Revision,
		"application/octet-stream", hex.EncodeToString(replacementSum[:]),
		int64(len(replacement)), countedReader{
			reader: bytes.NewReader(replacement), read: &staleBytesRead,
		})
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	assert.Zero(t, staleBytesRead.Load(), "Expect: 100-continue must avoid sending a known-stale body")
	versions, err := c.API().ListContentVersions(t.Context(), &apiclient.ListContentVersionsRequestOptions{PathParams: &apiclient.ListContentVersionsPath{ID: created.Node.ID}, Query: &apiclient.ListContentVersionsQuery{Limit: new(int64(10)), Offset: new(int64(0))}})

	require.NoError(t, err)
	assert.Equal(t, 2, versions.Total)
}

func TestSavedQueryClientRoundTrip(t *testing.T) {
	c, _ := newClient(t, serverKey)
	created, err := c.CreateSavedQuery(t.Context(), api.SavedQueryCreateRequest{
		Name: "Client search", Description: "Synthetic client fixture", Kind: "query",
		Payload: api.SavedQueryPayload(`{"text":"status:open AND owner:team","syntax":"advanced"}`),
	})
	require.NoError(t, err)
	assert.EqualValues(t, 1, created.Revision)
	assert.Equal(t, "status:open AND owner:team", savedQueryPayloadText(t, created.Payload))

	page, err := c.SavedQueries(t.Context(), "query", 10, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, page.Total)
	require.Len(t, page.Items, 1)
	assert.Equal(t, created, page.Items[0])

	fetched, err := c.SavedQuery(t.Context(), created.ID)
	require.NoError(t, err)
	assert.Equal(t, created, fetched)

	description := "Updated through client"
	payload := api.SavedQueryPayload(`{"text":"tag:urgent OR tag:review","syntax":"advanced"}`)
	updated, err := c.UpdateSavedQuery(t.Context(), created.ID, created.Revision,
		api.SavedQueryPatch{Description: &description, Payload: &payload})
	require.NoError(t, err)
	assert.EqualValues(t, 2, updated.Revision)
	assert.Equal(t, description, updated.Description)
	assert.Equal(t, "tag:urgent OR tag:review", savedQueryPayloadText(t, updated.Payload))

	_, err = c.UpdateSavedQuery(t.Context(), created.ID, created.Revision,
		api.SavedQueryPatch{Name: new("stale")})
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	deleted, err := c.DeleteSavedQuery(t.Context(), created.ID, updated.Revision)
	require.NoError(t, err)
	assert.Equal(t, updated, deleted)
	_, err = c.SavedQuery(t.Context(), created.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestSavedQueryClientPreservesEmptyPatchValues(t *testing.T) {
	for _, test := range []struct {
		name            string
		patch           api.SavedQueryPatch
		wantDescription string
		wantText        string
	}{
		{name: "clear description", patch: api.SavedQueryPatch{Description: new("")}, wantText: "invoice"},
		{name: "reset payload", patch: api.SavedQueryPatch{Payload: new(api.SavedQueryPayload(`{}`))}, wantDescription: "Original"},
		{name: "clear with rename", patch: api.SavedQueryPatch{
			Name: new("Renamed"), Description: new(""), Payload: new(api.SavedQueryPayload(`{}`)),
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			c, _ := newClient(t, serverKey)
			created, err := c.CreateSavedQuery(t.Context(), api.SavedQueryCreateRequest{
				Name: "Saved search", Description: "Original", Kind: "query",
				Payload: api.SavedQueryPayload(`{"text":"invoice"}`),
			})
			require.NoError(t, err)
			updated, err := c.UpdateSavedQuery(t.Context(), created.ID, created.Revision, test.patch)
			require.NoError(t, err)
			assert.Equal(t, test.wantDescription, updated.Description)
			assert.Equal(t, test.wantText, savedQueryPayloadText(t, updated.Payload))
			fetched, err := c.SavedQuery(t.Context(), created.ID)
			require.NoError(t, err)
			assert.Equal(t, updated, fetched)
		})
	}
}

func savedQueryPayloadText(t *testing.T, payload []byte) string {
	t.Helper()
	var query struct {
		Text string `json:"text"`
	}
	require.NoError(t, json.Unmarshal(payload, &query))
	return query.Text
}

func savedQueryClientFixture() api.SavedQuery {
	return api.SavedQuery{
		ID: "11111111-1111-4111-8111-111111111111", Name: "Synthetic response",
		Kind: "query",
		Payload: api.SavedQueryPayload(
			`{"filters":{},"mode":"lexical","sort":{"direction":"asc","field":"name"},"syntax":"simple","text":"","v":1}`,
		),
		Fingerprint: "sha256:5e60ffa8c5c733830f8dddba716f9bfce8a17121b5f8eb4de97cf23cf2fbe460",
		Revision:    1, CreatedAt: "2026-09-09T20:00:00Z", UpdatedAt: "2026-09-09T20:00:00Z",
	}
}

func TestSavedQueryClientRequiresExactETagForEveryItemResponse(t *testing.T) {
	for _, responseETag := range []struct {
		name  string
		value string
	}{
		{"missing", ""},
		{"wrong revision", `"2"`},
	} {
		for _, operation := range []struct {
			name string
			call func(*daemonconn.Connection) error
		}{
			{"create", func(c *daemonconn.Connection) error {
				_, err := c.CreateSavedQuery(t.Context(), api.SavedQueryCreateRequest{
					Name: "Synthetic response", Kind: "query", Payload: api.SavedQueryPayload(`{}`),
				})
				return err
			}},
			{"get", func(c *daemonconn.Connection) error {
				_, err := c.SavedQuery(t.Context(), savedQueryClientFixture().ID)
				return err
			}},
			{"update", func(c *daemonconn.Connection) error {
				_, err := c.UpdateSavedQuery(t.Context(), savedQueryClientFixture().ID, 1,
					api.SavedQueryPatch{Name: new("Synthetic response")})
				return err
			}},
			{"delete", func(c *daemonconn.Connection) error {
				_, err := c.DeleteSavedQuery(t.Context(), savedQueryClientFixture().ID, 1)
				return err
			}},
		} {
			t.Run(responseETag.name+" "+operation.name, func(t *testing.T) {
				ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					if responseETag.value != "" {
						w.Header().Set("ETag", responseETag.value)
					}
					if operation.name == "create" {
						w.WriteHeader(http.StatusCreated)
					}
					_ = json.MarshalWrite(w, savedQueryClientFixture())
				}))
				t.Cleanup(ts.Close)
				err := operation.call(daemonconn.New(ts.URL, serverKey))
				require.ErrorContains(t, err, "ETag")
			})
		}
	}
}

func TestSavedQueryClientValidatesOffsetAwarePageCardinality(t *testing.T) {
	first := savedQueryClientFixture()
	second := first
	second.ID = "22222222-2222-4222-8222-222222222222"
	second.Name = "Synthetic response 2"

	for _, test := range []struct {
		name    string
		page    api.SavedQueryPage
		wantErr bool
	}{
		{"short page", api.SavedQueryPage{Items: []api.SavedQuery{first}, Total: 3, Limit: 2, Offset: 0}, true},
		{"empty page before total", api.SavedQueryPage{Items: []api.SavedQuery{}, Total: 1, Limit: 1, Offset: 0}, true},
		{"nonempty page beyond total", api.SavedQueryPage{Items: []api.SavedQuery{first}, Total: 1, Limit: 1, Offset: 100}, true},
		{"complete page", api.SavedQueryPage{Items: []api.SavedQuery{first, second}, Total: 3, Limit: 2, Offset: 0}, false},
		{"empty page beyond total", api.SavedQueryPage{Items: []api.SavedQuery{}, Total: 1, Limit: 1, Offset: 100}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.MarshalWrite(w, test.page)
			}))
			t.Cleanup(ts.Close)
			_, err := daemonconn.New(ts.URL, serverKey).SavedQueries(
				t.Context(), "", test.page.Limit, test.page.Offset,
			)
			if test.wantErr {
				require.ErrorContains(t, err, "inconsistent bounds")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestProvenanceAppendRoundTrip(t *testing.T) {
	c, s := newClient(t, serverKey)
	content := []byte("provenance client")
	hash := sha256.Sum256(content)
	created, err := c.Upload(t.Context(), s.RootID(), "provenance.txt", "text/plain",
		hex.EncodeToString(hash[:]), int64(len(content)), bytes.NewReader(content))
	require.NoError(t, err)
	request := api.ProvenanceAppendRequest{
		SourceKind: "agent", SourceDescription: "triage", OriginalPath: "opaque://client/source",
	}
	receipt, err := c.AppendProvenance(t.Context(), created.Node.ID, created.Node.Revision, request)
	require.NoError(t, err)
	assert.Equal(t, created.Node.ID, receipt.Node.ID)
	assert.Equal(t, created.Node.Revision+1, receipt.Node.Revision)
	assert.Equal(t, "/provenance.txt", receipt.Path)
	assert.Equal(t, request.OriginalPath, receipt.Fact.OriginalPath)
	assert.Equal(t, receipt.Fact.NodeID, receipt.Node.ID)
	_, err = c.AppendProvenance(t.Context(), created.Node.ID, 0, request)
	assert.ErrorContains(t, err, "revision must be positive")
}

func TestProvenanceAppendKeepsCallerURLExact(t *testing.T) {
	c, s := newClient(t, serverKey)
	ctx := t.Context()
	node, err := s.CreateFile(ctx, s.RootID(), "report.txt", fmt.Sprintf("%x", sha256.Sum256([]byte("report"))), 6, "text/plain")
	require.NoError(t, err)
	request := api.ProvenanceAppendRequest{
		SourceKind: "url", OriginalPath: "https://example.org/report?part=2#row",
		SourceDescription: `{"version":1, "requested_url":"https://example.org/report?part=2","final_url":"https://example.org/file","fetched_at":"2026-10-01T12:34:56Z"}`,
	}
	receipt, err := c.AppendProvenance(ctx, node.ID, node.Revision, request)
	require.NoError(t, err)
	page, err := c.Provenance(ctx, node.ID, 10, 0)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, node.Revision+1, page.Node.Revision)
	assert.Equal(t, receipt.Fact, page.Items[0])
	assert.Equal(t, request.SourceKind, page.Items[0].SourceKind)
	assert.Equal(t, request.OriginalPath, page.Items[0].OriginalPath)
	assert.Equal(t, request.SourceDescription, page.Items[0].SourceDescription)
	assert.Nil(t, page.Items[0].URLFetch)
}

func TestProvenanceAppendMapsInvalidTimeError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_ = json.MarshalWrite(w, api.Error{Status: http.StatusUnprocessableEntity,
			Code: "invalid_provenance_time", Detail: "invalid provenance original_mtime"})
	}))
	t.Cleanup(ts.Close)
	_, err := daemonconn.New(ts.URL, serverKey).AppendProvenance(t.Context(), 7, 3,
		api.ProvenanceAppendRequest{SourceKind: "agent", SourceDescription: "triage", OriginalPath: "opaque://source"})
	require.ErrorIs(t, err, corestore.ErrInvalidProvenanceTime)
}

func TestProvenanceAppendMapsMismatchError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusConflict)
		_ = json.MarshalWrite(w, api.Error{Status: http.StatusConflict,
			Code: "provenance_mismatch", Detail: "provenance predecessor was not found"})
	}))
	t.Cleanup(ts.Close)
	_, err := daemonconn.New(ts.URL, serverKey).AppendProvenance(t.Context(), 7, 3,
		api.ProvenanceAppendRequest{SourceKind: "agent", SourceDescription: "triage", OriginalPath: "opaque://source"})
	require.ErrorIs(t, err, corestore.ErrProvenanceMismatch)
}

func TestProvenanceAppendRejectsUnboundReceipt(t *testing.T) {
	mtime := "2026-08-26T12:00:00Z"
	request := api.ProvenanceAppendRequest{
		SourceKind: "agent", SourceDescription: "triage", OriginalPath: "opaque://client/source",
		OriginalMTime: &mtime,
	}
	goodFact := api.ProvenanceFact{
		Identity: strings.Repeat("ab", 32), NodeID: 7,
		IngestID: "0e5edbcd-3a0e-4fbe-9a3c-0d1a4a7e21aa", IngestStartedAt: "2026-09-05T00:00:00Z",
		SourceKind: "agent", SourceDescription: "triage",
		OriginalPath: "opaque://client/source", OriginalMTime: &mtime, Active: true,
	}
	cases := []struct {
		name    string
		mutate  func(receipt *api.ProvenanceAppendReceipt, etag *string)
		wantErr string
	}{
		{"wrong node id", func(r *api.ProvenanceAppendReceipt, _ *string) {
			r.Node.ID = 8
		}, "does not bind its node"},
		{"wrong fact node id", func(r *api.ProvenanceAppendReceipt, _ *string) {
			r.Fact.NodeID = 8
		}, "does not bind its node"},
		{"unadvanced revision", func(r *api.ProvenanceAppendReceipt, e *string) {
			r.Node.Revision = 3
			*e = `"3"`
		}, "node revision 3, expected 4"},
		{"missing etag", func(_ *api.ProvenanceAppendReceipt, e *string) {
			*e = ""
		}, "ETag"},
		{"etag revision mismatch", func(_ *api.ProvenanceAppendReceipt, e *string) {
			*e = `"9"`
		}, "disagrees with node revision"},
		{"foreign fact", func(r *api.ProvenanceAppendReceipt, _ *string) {
			r.Fact.OriginalPath = "opaque://other/source"
		}, "does not bind its request"},
		{"changed mtime", func(r *api.ProvenanceAppendReceipt, _ *string) {
			other := "2026-08-27T12:00:00Z"
			r.Fact.OriginalMTime = &other
		}, "does not bind its request"},
		{"dropped mtime", func(r *api.ProvenanceAppendReceipt, _ *string) {
			r.Fact.OriginalMTime = nil
		}, "does not bind its request"},
		{"inactive fact", func(r *api.ProvenanceAppendReceipt, _ *string) {
			r.Fact.Active = false
		}, "not active"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			receipt := api.ProvenanceAppendReceipt{
				Node: api.Node{ID: 7, Name: "provenance.txt", Kind: "file", Revision: 4},
				Path: "/provenance.txt", Fact: goodFact,
			}
			etag := `"4"`
			tc.mutate(&receipt, &etag)
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if etag != "" {
					w.Header().Set("ETag", etag)
				}
				w.WriteHeader(http.StatusCreated)
				_ = json.MarshalWrite(w, receipt)
			}))
			t.Cleanup(ts.Close)
			_, err := daemonconn.New(ts.URL, serverKey).AppendProvenance(t.Context(), 7, 3, request)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestContentReplacementRejectsUnprovenReceipt(t *testing.T) {
	content := []byte("replacement")
	hash := sha256.Sum256(content)
	expectedHash := hex.EncodeToString(hash[:])
	base := api.ContentReplacementReceipt{
		Node: api.Node{ID: 7, Revision: 4, CurrentVersionID: "11111111-1111-4111-8111-111111111111",
			BlobHash: expectedHash, Size: int64(len(content)), MimeType: "text/plain"},
		Version: api.ContentVersion{ID: "11111111-1111-4111-8111-111111111111", NodeID: 7,
			NodeRevision: 4, BlobHash: expectedHash, Size: int64(len(content)), MimeType: "text/plain",
			TransitionKind: "content_replace"},
		ComputedHash: expectedHash, ComputedSize: int64(len(content)),
	}
	tests := map[string]func(*api.ContentReplacementReceipt){
		"computed hash": func(r *api.ContentReplacementReceipt) { r.ComputedHash = strings.Repeat("0", 64) },
		"node":          func(r *api.ContentReplacementReceipt) { r.Node.ID++ },
		"version":       func(r *api.ContentReplacementReceipt) { r.Node.CurrentVersionID = "other" },
		"authority":     func(r *api.ContentReplacementReceipt) { r.Version.Size++ },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			receipt := base
			mutate(&receipt)
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("ETag", `"4"`)
				_ = json.MarshalWrite(w, receipt)
			}))
			t.Cleanup(ts.Close)
			_, err := daemonconn.New(ts.URL, "key").ReplaceContent(t.Context(), 7, 3, "text/plain",
				expectedHash, int64(len(content)), bytes.NewReader(content))
			require.Error(t, err)
		})
	}
}

func TestContentReversionRoundTrip(t *testing.T) {
	c, s := newClient(t, serverKey)
	initial := "initial content"
	initialSum := sha256.Sum256([]byte(initial))
	created, err := c.Upload(t.Context(), s.RootID(), "versioned.txt", "text/plain",
		hex.EncodeToString(initialSum[:]), int64(len(initial)), strings.NewReader(initial))
	require.NoError(t, err)
	replacement := "replacement"
	replacementSum := sha256.Sum256([]byte(replacement))
	replaced, err := c.ReplaceContent(t.Context(), created.Node.ID, created.Node.Revision,
		"text/markdown", hex.EncodeToString(replacementSum[:]), int64(len(replacement)),
		strings.NewReader(replacement))
	require.NoError(t, err)

	receipt, err := c.RevertContent(t.Context(), created.Node.ID, replaced.Node.Revision,
		created.Node.CurrentVersionID)
	require.NoError(t, err)
	assert.Equal(t, created.Node.CurrentVersionID, receipt.SourceVersion.ID)
	assert.Equal(t, "content_revert", receipt.Version.TransitionKind)
	assert.Equal(t, created.Node.BlobHash, receipt.Node.BlobHash)
	assert.Equal(t, "text/plain", receipt.Node.MimeType)

	_, err = c.RevertContent(t.Context(), created.Node.ID, replaced.Node.Revision,
		created.Node.CurrentVersionID)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
	_, err = c.RevertContent(t.Context(), created.Node.ID, receipt.Node.Revision, receipt.Version.ID)
	require.ErrorIs(t, err, corestore.ErrVersionAlreadyCurrent)
	other := "other content"
	otherSum := sha256.Sum256([]byte(other))
	otherNode, err := c.Upload(t.Context(), s.RootID(), "other.txt", "text/plain",
		hex.EncodeToString(otherSum[:]), int64(len(other)), strings.NewReader(other))
	require.NoError(t, err)
	_, err = c.RevertContent(t.Context(), created.Node.ID, receipt.Node.Revision,
		otherNode.Node.CurrentVersionID)
	require.ErrorIs(t, err, corestore.ErrVersionNodeMismatch)
}

func TestContentReversionRejectsUnprovenReceipt(t *testing.T) {
	const (
		sourceID = "11111111-1111-4111-8111-111111111111"
		newID    = "22222222-2222-4222-8222-222222222222"
	)
	hash := strings.Repeat("a", 64)
	base := api.ContentReversionReceipt{
		Node: api.Node{ID: 7, Revision: 4, CurrentVersionID: newID,
			BlobHash: hash, Size: 12, MimeType: "text/plain"},
		Version: api.ContentVersion{ID: newID, NodeID: 7, NodeRevision: 4,
			BlobHash: hash, Size: 12, MimeType: "text/plain", TransitionKind: "content_revert",
			SourceVersionID: new(string)},
		SourceVersion: api.ContentVersion{ID: sourceID, NodeID: 7, NodeRevision: 1,
			BlobHash: hash, Size: 12, MimeType: "text/plain", TransitionKind: "content_create"},
	}
	*base.Version.SourceVersionID = sourceID
	tests := map[string]func(*api.ContentReversionReceipt){
		"node":       func(r *api.ContentReversionReceipt) { r.Node.ID++ },
		"revision":   func(r *api.ContentReversionReceipt) { r.Version.NodeRevision++ },
		"new head":   func(r *api.ContentReversionReceipt) { r.Node.CurrentVersionID = sourceID },
		"source":     func(r *api.ContentReversionReceipt) { r.SourceVersion.ID = newID },
		"transition": func(r *api.ContentReversionReceipt) { r.Version.TransitionKind = "content_replace" },
		"binding": func(r *api.ContentReversionReceipt) {
			other := newID
			r.Version.SourceVersionID = &other
		},
		"authority": func(r *api.ContentReversionReceipt) { r.Version.Size++ },
		"etag":      func(_ *api.ContentReversionReceipt) {},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			receipt := base
			source := sourceID
			receipt.Version.SourceVersionID = &source
			mutate(&receipt)
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if name != "etag" {
					w.Header().Set("ETag", `"4"`)
				}
				_ = json.MarshalWrite(w, receipt)
			}))
			t.Cleanup(ts.Close)
			_, err := daemonconn.New(ts.URL, "key").RevertContent(t.Context(), 7, 3, sourceID)
			require.Error(t, err)
		})
	}
}

func TestContentVersionPruneRoundTrip(t *testing.T) {
	c, s := newClient(t, serverKey)
	initial := "initial content"
	initialSum := sha256.Sum256([]byte(initial))
	created, err := c.Upload(t.Context(), s.RootID(), "versioned.txt", "text/plain",
		hex.EncodeToString(initialSum[:]), int64(len(initial)), strings.NewReader(initial))
	require.NoError(t, err)
	replacement := "replacement content"
	replacementSum := sha256.Sum256([]byte(replacement))
	replaced, err := c.ReplaceContent(t.Context(), created.Node.ID, created.Node.Revision,
		"text/plain", hex.EncodeToString(replacementSum[:]), int64(len(replacement)),
		strings.NewReader(replacement))
	require.NoError(t, err)

	request := api.VersionPruneRequest{KeepNewest: 1}
	preview, err := c.PruneContentVersions(
		t.Context(), created.Node.ID, replaced.Node.Revision, request,
	)
	require.NoError(t, err)
	assert.False(t, preview.Changed)
	require.Len(t, preview.Candidates, 1)
	assert.Equal(t, created.Node.CurrentVersionID, preview.Candidates[0].ID)

	request.Run = true
	receipt, err := c.PruneContentVersions(
		t.Context(), created.Node.ID, replaced.Node.Revision, request,
	)
	require.NoError(t, err)
	assert.True(t, receipt.Changed)
	assert.Equal(t, 1, receipt.DeletedVersions)
	assert.Equal(t, replaced.Node.Revision+1, receipt.Node.Revision)
	versions, err := c.API().ListContentVersions(t.Context(), &apiclient.ListContentVersionsRequestOptions{PathParams: &apiclient.ListContentVersionsPath{ID: created.Node.ID}, Query: &apiclient.ListContentVersionsQuery{Limit: new(int64(10)), Offset: new(int64(0))}})

	require.NoError(t, err)
	assert.Equal(t, 1, versions.Total)
	_, err = c.PruneContentVersions(t.Context(), created.Node.ID, replaced.Node.Revision, request)
	require.ErrorIs(t, err, corestore.ErrStaleRevision)
}

func TestContentVersionPruneAllPriorCheckpointsCurrentRevert(t *testing.T) {
	c, s := newClient(t, serverKey)
	initial := "initial content"
	initialSum := sha256.Sum256([]byte(initial))
	created, err := c.Upload(t.Context(), s.RootID(), "reverted.txt", "text/plain",
		hex.EncodeToString(initialSum[:]), int64(len(initial)), strings.NewReader(initial))
	require.NoError(t, err)
	replacement := "replacement content"
	replacementSum := sha256.Sum256([]byte(replacement))
	replaced, err := c.ReplaceContent(t.Context(), created.Node.ID, created.Node.Revision,
		"text/plain", hex.EncodeToString(replacementSum[:]), int64(len(replacement)),
		strings.NewReader(replacement))
	require.NoError(t, err)
	reverted, err := c.RevertContent(t.Context(), created.Node.ID, replaced.Node.Revision,
		created.Node.CurrentVersionID)
	require.NoError(t, err)

	request := api.VersionPruneRequest{AllPrior: true}
	preview, err := c.PruneContentVersions(
		t.Context(), created.Node.ID, reverted.Node.Revision, request,
	)
	require.NoError(t, err)
	assert.True(t, preview.CheckpointRequired)
	assert.Nil(t, preview.Checkpoint)
	require.Len(t, preview.Candidates, 3)

	request.Run = true
	receipt, err := c.PruneContentVersions(
		t.Context(), created.Node.ID, reverted.Node.Revision, request,
	)
	require.NoError(t, err)
	require.NotNil(t, receipt.Checkpoint)
	assert.Equal(t, "content_replace", receipt.Checkpoint.TransitionKind)
	assert.Nil(t, receipt.Checkpoint.SourceVersionID)
	assert.Equal(t, receipt.Checkpoint.ID, receipt.Node.CurrentVersionID)
	assert.Equal(t, created.Node.BlobHash, receipt.Node.BlobHash)
	versions, err := c.API().ListContentVersions(t.Context(), &apiclient.ListContentVersionsRequestOptions{PathParams: &apiclient.ListContentVersionsPath{ID: created.Node.ID}, Query: &apiclient.ListContentVersionsQuery{Limit: new(int64(10)), Offset: new(int64(0))}})

	require.NoError(t, err)
	require.Len(t, versions.Items, 1)
	assert.Equal(t, receipt.Checkpoint.ID, versions.Items[0].ID)
}

func TestContentVersionPruneValidatesReceipt(t *testing.T) {
	const (
		currentID = "11111111-1111-4111-8111-111111111111"
		oldID     = "22222222-2222-4222-8222-222222222222"
	)
	base := api.VersionPruneReport{
		Node: api.Node{ID: 7, Revision: 4, CurrentVersionID: currentID},
		Candidates: []api.ContentVersion{{
			ID: oldID, NodeID: 7, BlobHash: strings.Repeat("a", 64), Size: 12,
			NodeRevision: 2, IntroducedOperationID: "33333333-3333-4333-8333-333333333333",
			TransitionKind: "content_replace",
		}},
		DependencyRetained: []api.ContentVersion{},
		LogicalBytes:       12, UniqueBlobs: 1, ReleasableBlobs: 1,
		ReleasableBytes: 12, LooseBlobsPendingGC: 1, LooseBytesPendingGC: 12,
	}
	t.Run("visual preview outputs", func(t *testing.T) {
		report := base
		report.UniqueBlobs = 2
		report.ReleasableBlobs = 2
		report.ReleasableBytes = 20
		report.LooseBlobsPendingGC = 2
		report.LooseBytesPendingGC = 20
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("ETag", `"4"`)
			_ = json.MarshalWrite(w, report)
		}))
		t.Cleanup(ts.Close)
		_, err := daemonconn.New(ts.URL, "key").PruneContentVersions(
			t.Context(), 7, 4, api.VersionPruneRequest{AllPrior: true},
		)
		require.NoError(t, err)
	})
	tests := map[string]func(*api.VersionPruneReport){
		"node":     func(r *api.VersionPruneReport) { r.Node.ID++ },
		"revision": func(r *api.VersionPruneReport) { r.Node.Revision++ },
		"current":  func(r *api.VersionPruneReport) { r.Node.CurrentVersionID = oldID },
		"logical":  func(r *api.VersionPruneReport) { r.LogicalBytes++ },
		"unique":   func(r *api.VersionPruneReport) { r.UniqueBlobs++ },
		"negative": func(r *api.VersionPruneReport) { r.ReleasableBytes = -1 },
		"negative mixed": func(r *api.VersionPruneReport) {
			r.MixedBlobsPendingMaintenance = -1
		},
		"impossible mixed": func(r *api.VersionPruneReport) {
			r.MixedBlobsPendingMaintenance = 1
		},
		"duplicate": func(r *api.VersionPruneReport) { r.DependencyRetained = r.Candidates },
		"etag":      func(_ *api.VersionPruneReport) {},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			report := base
			report.Candidates = append([]api.ContentVersion(nil), base.Candidates...)
			mutate(&report)
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if name != "etag" {
					w.Header().Set("ETag", `"4"`)
				}
				_ = json.MarshalWrite(w, report)
			}))
			t.Cleanup(ts.Close)
			_, err := daemonconn.New(ts.URL, "key").PruneContentVersions(
				t.Context(), 7, 4, api.VersionPruneRequest{AllPrior: true},
			)
			require.Error(t, err)
		})
	}
}

func TestStorageRepackRoundTrip(t *testing.T) {
	// The repack measures pack ages a second after the real time, so the new
	// pack is old enough for min_age without the test waiting.
	c, _, _ := newTrackedClient(t, serverKey, func(deps *api.Deps) {
		deps.RepackPage = func(ctx context.Context, s *store.Store, blobs *blob.Store,
			opts maintenance.RepackOptions,
		) (maintenance.RepackReport, error) {
			opts.Now = time.Now().Add(time.Second)
			return maintenance.Repack(ctx, s, blobs, opts)
		}
	})
	for name, content := range map[string]string{
		"keep.txt": "keep", "drop-a.txt": "drop a", "drop-b.txt": "drop b",
	} {
		src := filepath.Join(t.TempDir(), name)
		require.NoError(t, os.WriteFile(src, []byte(content), 0o600))
		ingested, err := c.API().Ingest(t.Context(), &apiclient.IngestRequestOptions{Body: &apiclient.IngestBody{Paths: []string{src}, Dest: "/inbox"}})

		require.NoError(t, err)
		require.Equal(t, 1, ingested.Added)
	}
	_, err := c.API().StoragePack(t.Context(), &apiclient.StoragePackRequestOptions{Body: &apiclient.StoragePackBody{MaxBytes: new(int64(0))}})

	require.NoError(t, err)
	for _, path := range []string{"/inbox/drop-a.txt", "/inbox/drop-b.txt"} {
		drop, statErr := c.API().ResolvePath(t.Context(), &apiclient.ResolvePathRequestOptions{Query: &apiclient.ResolvePathQuery{Path: path}})

		require.NoError(t, statErr)
		_, err = c.API().TrashNode(t.Context(), &apiclient.TrashNodeRequestOptions{PathParams: &apiclient.TrashNodePath{ID: drop.ID}, Header: &apiclient.TrashNodeHeaders{IfMatch: strconv.Quote(strconv.FormatInt(drop.Revision, 10))}})

		require.NoError(t, err)
	}
	_, err = c.API().EmptyTrash(t.Context(), &apiclient.EmptyTrashRequestOptions{Body: &apiclient.EmptyTrashBody{Run: new(true)}})

	require.NoError(t, err)
	_, err = c.API().Gc(t.Context(), &apiclient.GcRequestOptions{Body: &apiclient.GcBody{Run: true}})

	require.NoError(t, err)

	report, err := c.API().StorageRepack(t.Context(), &apiclient.StorageRepackRequestOptions{Body: &apiclient.StorageRepackBody{MaxBytes: new(int64(0)), MinAge: new(time.Nanosecond.String()), MinDeadBytes: new(int64(1))}})
	require.NoError(t, err)
	assert.Equal(t, 1, report.PacksRewritten)
	assert.Equal(t, 1, report.PacksRemoved)
}

// TestWrongAPIKeyIsRejected is the client-side half of the keyless-loopback
// regression: a client holding the wrong key must get a clearly readable
// 401, never silent success and never an opaque envelope dump.
func TestWrongAPIKeyIsRejected(t *testing.T) {
	c, _ := newClient(t, "wrong-key")
	_, err := c.API().ListTrash(t.Context(), &apiclient.ListTrashRequestOptions{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "401")
	assert.Contains(t, err.Error(), "unauthorized")
	code, ok := daemonconn.ProblemCode(err)
	assert.True(t, ok)
	assert.Equal(t, "unauthorized", code)
}

func TestRestoreTargetContentionRemainsTyped(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusConflict)
		_ = json.MarshalWrite(w, api.Error{
			Title: "Conflict", Status: http.StatusConflict,
			Code: "backup_restore_target_active", Detail: "restore target is active",
		})
	}))
	t.Cleanup(ts.Close)

	_, err := daemonconn.New(ts.URL, "key").API().ListTrash(t.Context(), &apiclient.ListTrashRequestOptions{})

	require.Error(t, err)
	require.ErrorIs(t, err, home.ErrVaultLocked)
	code, ok := daemonconn.ProblemCode(err)
	assert.True(t, ok)
	assert.Equal(t, "backup_restore_target_active", code)
}

func TestSearchFuzzyRequiresReceipt(t *testing.T) {
	for _, tc := range []struct {
		name, receipt string
		fuzzy, valid  bool
	}{
		{"missing", "", true, false}, {"opted-out", "", false, true},
		{"complete", `,"fuzzy":{"status":"complete","reasons":[]}`, true, true},
		{"nil-reasons", `,"fuzzy":{"status":"complete","reasons":null}`, true, false},
		{"unknown-status", `,"fuzzy":{"status":"unknown","reasons":[]}`, true, false},
		{"unsorted-reasons", `,"fuzzy":{"status":"limited","reasons":["time_budget","candidate_limit"]}`, true, false},
		{"unknown-reason", `,"fuzzy":{"status":"limited","reasons":["unknown"]}`, true, false},
		{"contradictory", `,"fuzzy":{"status":"complete","reasons":["candidate_limit"]}`, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.fuzzy {
					assert.Equal(t, "true", r.URL.Query().Get("fuzzy"))
				} else {
					assert.Empty(t, r.URL.Query().Get("fuzzy"))
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"hits":[],"limit":10,"truncated":false`+tc.receipt+`}`)
			}))
			defer server.Close()
			_, err := daemonconn.New(server.URL, "").SearchWithOptions(t.Context(), "invocie", 10, daemonconn.SearchOptions{Fuzzy: tc.fuzzy})
			if tc.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestSearchFuzzyRoundTrip(t *testing.T) {
	c, s := newClient(t, serverKey)
	target, err := s.CreateFile(t.Context(), s.RootID(), "invoice.pdf", strings.Repeat("a", 64), 3, "application/pdf")
	require.NoError(t, err)
	report, err := c.SearchWithOptions(t.Context(), "invocie", 10, daemonconn.SearchOptions{Fuzzy: true, MIMEType: "application/pdf"})
	require.NoError(t, err)
	require.NotNil(t, report.Fuzzy)
	require.Equal(t, "complete", report.Fuzzy.Status)
	require.NotNil(t, report.Fuzzy.Reasons)
	require.Len(t, report.Hits, 1)
	require.Equal(t, target.ID, report.Hits[0].Node.ID)
}
