package qmdbridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document/providerhttp"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/retrieval"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/packstore"
)

func TestSearchMapsOnlyCurrentManifestResultsThroughLiveAuthority(t *testing.T) {
	root, source, receipt := exportFixture(t)
	normalizedScope := querystore.SearchOptions{MIMEType: "application/pdf"}
	authority := &authorityStub{normalized: &normalizedScope, live: []processingstore.QMDExportLiveCandidate{{InScope: true, NodeID: 7, NodeRevision: 4,
		ContentVersionID: source.ContentVersionID, Path: "/live/document.pdf"}}}
	authorizer := &authorizerStub{}
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests++
		assert.Equal(t, "Bearer synthetic-secret", request.Header.Get("Authorization"))
		assert.Equal(t, "/query", request.URL.Path)
		var payload wireRequest
		if !assert.NoError(t, json.UnmarshalRead(request.Body, &payload, json.RejectUnknownMembers(true))) {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		assert.Equal(t, []string{"docbank"}, payload.Collections)
		assert.NotContains(t, string(mustJSON(t, payload)), "Searchable")
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"results":[{"docid":"#abc123","file":"` + receipt.Manifest.Entries[0].URI + `","title":"Result","score":0.75,"context":null,"snippet":"1: bounded match"}]}`))
	}))
	t.Cleanup(server.Close)
	client := newTestClient(t, server, root, authorizer, authority, 1<<20)

	report, err := client.Search(t.Context(), Request{Searches: []Search{{Type: SearchLexical, Query: "private terms"}},
		Intent: "find the relevant document", Limit: 5})
	require.NoError(t, err)
	results := report.Results
	require.Len(t, results, 1)
	assert.Equal(t, 1, requests)
	assert.Equal(t, int64(7), results[0].Document.NodeID)
	assert.Equal(t, source.ContentVersionID, results[0].Document.ContentVersionID)
	assert.Equal(t, "/live/document.pdf", results[0].Path)
	assert.Equal(t, receipt.Manifest.Entries[0].URI, results[0].QMDURI)
	assert.Equal(t, receipt.GenerationID, results[0].GenerationID)
	assert.Equal(t, receipt.Manifest.Checksum, results[0].ManifestChecksum)
	assert.Equal(t, "1: bounded match", results[0].Excerpt)
	require.Len(t, authority.got, 1)
	assert.Equal(t, source, authority.got[0])
	assert.Equal(t, receipt.GenerationID, authorizer.operation.GenerationID)
	assert.Equal(t, normalizedScope, authorizer.operation.Scope)
	assert.Equal(t, normalizedScope, authority.scope)
	assert.Equal(t, len("private terms")+len("find the relevant document"), authorizer.operation.DisclosedBytes)
}

func TestSearchAuthorizesImmediatelyBeforeEgress(t *testing.T) {
	root, _, _ := exportFixture(t)
	authorizer := &authorizerStub{err: errors.New("denied")}
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests++ }))
	t.Cleanup(server.Close)
	client := newTestClient(t, server, root, authorizer, &authorityStub{}, 1<<20)

	_, err := client.Search(t.Context(), Request{Searches: []Search{{Type: SearchLexical, Query: "private"}}, Limit: 5})
	require.ErrorContains(t, err, "authorize")
	assert.Zero(t, requests)
}

func TestSearchRejectsInvalidScopeBeforeEgress(t *testing.T) {
	root, _, _ := exportFixture(t)
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests++ }))
	t.Cleanup(server.Close)
	client := newTestClient(t, server, root, &authorizerStub{}, &authorityStub{normalizeErr: errors.New("invalid scope")}, 1<<20)

	_, err := client.Search(t.Context(), Request{Searches: []Search{{Type: SearchLexical, Query: "private"}},
		Limit: 5, Scope: querystore.SearchOptions{UnderNodeID: -1}})
	require.ErrorContains(t, err, "scope")
	assert.Zero(t, requests)
}

func TestSearchPreservesResponseBodyDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root, _, _ := exportFixture(t)
		server := httptest.NewTestServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			writer.Header().Set("Content-Type", "application/json")
			writer.WriteHeader(http.StatusOK)
			if flusher, ok := writer.(http.Flusher); ok {
				flusher.Flush()
			}
			<-request.Context().Done()
		}))
		client := newTestClientAt(t, 80, root, &authorizerStub{}, &authorityStub{}, 1<<20)
		// The in-memory network carries the request, so the deadline runs on the bubble's clock.
		client.http.Transport = server.Client().Transport
		client.profile.RequestTimeout = time.Minute

		started := time.Now()
		_, err := client.Search(t.Context(), Request{Searches: []Search{{Type: SearchLexical, Query: "private"}}, Limit: 5})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, time.Minute, time.Since(started), "only the request deadline ends the open body")
	})
}

func TestSearchRejectsUnknownDuplicateOversizedAndStaleResults(t *testing.T) {
	t.Run("unknown URI", func(t *testing.T) {
		root, _, _ := exportFixture(t)
		server := qmdServer(t, `{"results":[{"docid":"#abc","file":"qmd://docbank/documents/ff/unknown.md","title":"x","score":0.5,"context":null,"snippet":"x"}]}`, nil)
		client := newTestClient(t, server, root, &authorizerStub{}, &authorityStub{}, 1<<20)
		_, err := client.Search(t.Context(), Request{Searches: []Search{{Type: SearchVector, Query: "private"}}, Limit: 5})
		require.ErrorIs(t, err, ErrInvalidResponse)
	})

	t.Run("duplicate URI", func(t *testing.T) {
		root, _, receipt := exportFixture(t)
		item := `{"docid":"#abc","file":"` + receipt.Manifest.Entries[0].URI + `","title":"x","score":0.5,"context":null,"snippet":"x"}`
		server := qmdServer(t, `{"results":[`+item+`,`+item+`]}`, nil)
		client := newTestClient(t, server, root, &authorizerStub{}, &authorityStub{}, 1<<20)
		_, err := client.Search(t.Context(), Request{Searches: []Search{{Type: SearchVector, Query: "private"}}, Limit: 5})
		require.ErrorIs(t, err, ErrInvalidResponse)
	})

	t.Run("bounded response", func(t *testing.T) {
		root, _, _ := exportFixture(t)
		server := qmdServer(t, `{"results":[],"padding":"`+strings.Repeat("x", 2048)+`"}`, nil)
		client := newTestClient(t, server, root, &authorizerStub{}, &authorityStub{}, 512)
		_, err := client.Search(t.Context(), Request{Searches: []Search{{Type: SearchVector, Query: "private"}}, Limit: 5})
		require.ErrorIs(t, err, ErrResponseBound)
	})

	t.Run("generation changes during query", func(t *testing.T) {
		root, _, receipt := exportFixture(t)
		server := qmdServer(t, `{"results":[{"docid":"#abc","file":"`+receipt.Manifest.Entries[0].URI+`","title":"x","score":0.5,"context":null,"snippet":"x"}]}`, func() {
			other, body := qmdSource(8, "# Different\n")
			_, err := Publish(t.Context(), root, "docbank", []processingstore.QMDExportSource{other}, blobReader{other.BlobSHA256: body}, Options{})
			require.NoError(t, err)
		})
		client := newTestClient(t, server, root, &authorizerStub{}, &authorityStub{}, 1<<20)
		_, err := client.Search(t.Context(), Request{Searches: []Search{{Type: SearchVector, Query: "private"}}, Limit: 5})
		require.ErrorIs(t, err, ErrStaleGeneration)
	})

	t.Run("generation changes during live fence", func(t *testing.T) {
		root, source, receipt := exportFixture(t)
		server := qmdServer(t, `{"results":[{"docid":"#abc","file":"`+receipt.Manifest.Entries[0].URI+`","title":"x","score":0.5,"context":null,"snippet":"x"}]}`, nil)
		authority := &authorityStub{live: []processingstore.QMDExportLiveCandidate{{InScope: true, NodeID: 7, NodeRevision: 4,
			ContentVersionID: source.ContentVersionID, Path: "/live/document.pdf"}}, before: func() {
			other, body := qmdSource(8, "# Different\n")
			_, err := Publish(t.Context(), root, "docbank", []processingstore.QMDExportSource{other}, blobReader{other.BlobSHA256: body}, Options{})
			require.NoError(t, err)
		}}
		client := newTestClient(t, server, root, &authorizerStub{}, authority, 1<<20)
		_, err := client.Search(t.Context(), Request{Searches: []Search{{Type: SearchVector, Query: "private"}}, Limit: 5})
		require.ErrorIs(t, err, ErrStaleGeneration)
	})
}

func newTestClient(t *testing.T, server *httptest.Server, root string, authorizer Authorizer, authority Authority, responseBytes int64) *Client {
	t.Helper()
	_, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)
	return newTestClientAt(t, port, root, authorizer, authority, responseBytes)
}

func newTestClientAt(t *testing.T, port int, root string, authorizer Authorizer, authority Authority, responseBytes int64) *Client {
	t.Helper()
	client, err := New(Profile{ID: "qmd-test", CompatibilityEpoch: "qmd-current", SecretBinding: "secret:qmd",
		EndpointPath: "/query", MaxResponseBytes: responseBytes,
		EgressPolicy: providerhttp.EgressPolicy{Scheme: "http", Host: "qmd.test", Port: uint16(port),
			AllowedCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}, ProxyMode: providerhttp.ProxyDisabled}},
		secretStub{}, authorizer, authority, root, resolverStub{}, &http.Client{})
	require.NoError(t, err)
	return client
}

func qmdServer(t *testing.T, response string, beforeResponse func()) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		if beforeResponse != nil {
			beforeResponse()
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(response))
	}))
	t.Cleanup(server.Close)
	return server
}

type secretStub struct{}

func (secretStub) ResolveSecret(context.Context, string) (string, error) {
	return "synthetic-secret", nil
}

type authorizerStub struct {
	operation Operation
	err       error
}

func (stub *authorizerStub) AuthorizeQMDQuery(_ context.Context, operation Operation) (retrieval.ProviderEgressLease, error) {
	stub.operation = operation
	if stub.err != nil {
		return nil, stub.err
	}
	return stub, nil
}

func (*authorizerStub) Close() {}

type authorityStub struct {
	got          []processingstore.QMDExportSource
	live         []processingstore.QMDExportLiveCandidate
	err          error
	before       func()
	normalized   *querystore.SearchOptions
	normalizeErr error
	scope        querystore.SearchOptions
}

func (stub *authorityStub) NormalizeSearchOptions(_ context.Context, scope querystore.SearchOptions) (querystore.SearchOptions, error) {
	if stub.normalized != nil {
		return *stub.normalized, stub.normalizeErr
	}
	return scope, stub.normalizeErr
}

func (stub *authorityStub) RevalidateQMDExportCandidates(_ context.Context, candidates []processingstore.QMDExportSource, scope querystore.SearchOptions) ([]processingstore.QMDExportLiveCandidate, error) {
	stub.got = append([]processingstore.QMDExportSource(nil), candidates...)
	stub.scope = scope
	if stub.before != nil {
		stub.before()
	}
	return append([]processingstore.QMDExportLiveCandidate(nil), stub.live...), stub.err
}

type resolverStub struct{}

func (resolverStub) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
}

type blobReader map[string][]byte

func (reader blobReader) OpenStreamContext(_ context.Context, hash string) (packstore.VerifiedReadCloser, int64, error) {
	content, ok := reader[hash]
	if !ok {
		return nil, 0, os.ErrNotExist
	}
	return &verifiedReader{Reader: bytes.NewReader(content)}, int64(len(content)), nil
}

type verifiedReader struct{ *bytes.Reader }

func (*verifiedReader) Close() error   { return nil }
func (*verifiedReader) Verify() error  { return nil }
func (*verifiedReader) Verified() bool { return true }

func exportFixture(t *testing.T) (string, processingstore.QMDExportSource, Receipt) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "qmd")
	source, body := qmdSource(7, "# Searchable\n")
	receipt, err := Publish(t.Context(), root, "docbank", []processingstore.QMDExportSource{source}, blobReader{source.BlobSHA256: body}, Options{})
	require.NoError(t, err)
	return root, source, receipt
}

func qmdSource(nodeID int64, markdown string) (processingstore.QMDExportSource, []byte) {
	digest := sha256.Sum256([]byte(markdown))
	checksum := hex.EncodeToString(digest[:])
	version := "00000000-0000-4000-8000-" + fmtNode(nodeID)
	return processingstore.QMDExportSource{VaultUID: "00000000-0000-4000-8000-000000000001", NodeID: nodeID,
		ContentVersionID: version, ProcessingProfileFingerprint: strings.Repeat("a", 64),
		AttachmentID: "attachment-" + version, BuildID: strings.Repeat("b", 64), ArtifactID: "markdown",
		BlobSHA256: checksum, BlobSize: int64(len(markdown)), ArtifactChecksum: checksum, MarkdownChecksum: checksum}, []byte(markdown)
}

func fmtNode(nodeID int64) string {
	return strings.Repeat("0", 12-len(strconv.FormatInt(nodeID, 10))) + strconv.FormatInt(nodeID, 10)
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	encoded, err := json.Marshal(value, json.Deterministic(true))
	require.NoError(t, err)
	return encoded
}

var _ providerhttp.Resolver = resolverStub{}

func TestFilesystemRootIsVolumeAware(t *testing.T) {
	volumeRoot := filepath.VolumeName(t.TempDir()) + string(filepath.Separator)
	assert.True(t, filesystemRoot(volumeRoot))
}

func TestSearchAcceptsDistinctActiveProfiles(t *testing.T) {
	root, source, _ := exportFixture(t)
	alternate := source
	alternate.ProcessingProfileFingerprint = strings.Repeat("c", 64)
	alternate.AttachmentID += "-alternate"
	receipt, err := Publish(t.Context(), root, "docbank", []processingstore.QMDExportSource{source, alternate},
		blobReader{source.BlobSHA256: []byte("# Searchable\n")}, Options{})
	require.NoError(t, err)
	items := []wireResult{
		{DocID: "first", File: receipt.Manifest.Entries[0].URI, Score: 0.9},
		{DocID: "second", File: receipt.Manifest.Entries[1].URI, Score: 0.8},
	}
	server := qmdServer(t, string(mustJSON(t, wireResponse{Results: items})), nil)
	authority := &authorityStub{live: []processingstore.QMDExportLiveCandidate{{InScope: true, NodeID: source.NodeID,
		ContentVersionID: source.ContentVersionID, Path: "/live/document.pdf"}}}
	client := newTestClient(t, server, root, &authorizerStub{}, authority, 1<<20)
	report, err := client.Search(t.Context(), Request{Searches: []Search{{Type: SearchLexical, Query: "searchable"}}, Limit: 1})
	require.NoError(t, err, "two active profiles must not invalidate a document")
	require.Len(t, report.Results, 1)
	assert.Equal(t, items[0].File, report.Results[0].QMDURI)
	assert.False(t, report.Truncated)
	require.Len(t, authority.got, 1)
	assert.Equal(t, receipt.Manifest.Entries[0].AttachmentID, authority.got[0].AttachmentID)
}

func TestSearchHoldsConsentThroughEgress(t *testing.T) {
	for _, outcome := range []string{"success", "invalid response", "canceled"} {
		t.Run(outcome, func(t *testing.T) {
			// The fence's waiters block on channels and the endpoint uses the
			// in-memory network, so synctest.Wait returns while a revocation waits.
			synctest.Test(t, func(t *testing.T) {
				root, _, _ := exportFixture(t)
				catalog, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "consent.db"))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, catalog.Close()) })
				authorizer := &consentAuthorizer{catalog: catalog, request: processingstore.ProviderOperationAuthorizationRequest{
					Principal: "search-user", Scope: "search", ProfileFingerprint: strings.Repeat("b", 64),
					DisclosureFingerprint: strings.Repeat("c", 64), InputClasses: []string{"query_text"},
				}, authorized: make(chan struct{}), proceed: make(chan struct{})}
				_, err = catalog.GrantConsent(t.Context(), processingstore.ProcessingConsentGrantRequest{
					Principal: authorizer.request.Principal, Scope: authorizer.request.Scope,
					ProfileFingerprint: authorizer.request.ProfileFingerprint, DisclosureFingerprint: authorizer.request.DisclosureFingerprint,
					InputClasses: authorizer.request.InputClasses,
				})
				require.NoError(t, err)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				started, finish := make(chan struct{}), make(chan struct{})
				server := httptest.NewTestServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
					writer.Header().Set("Content-Type", "application/json")
					writer.WriteHeader(http.StatusOK)
					_ = http.NewResponseController(writer).Flush()
					close(started)
					select {
					case <-finish:
						if outcome == "invalid response" {
							_, _ = writer.Write([]byte(`invalid`))
						} else {
							_, _ = writer.Write([]byte(`{"results":[]}`))
						}
					case <-request.Context().Done():
					}
				}))
				client := newTestClientAt(t, 80, root, authorizer, &authorityStub{}, 1<<20)
				client.http.Transport = server.Client().Transport
				done := make(chan error, 1)
				query := Request{Searches: []Search{{Type: SearchLexical, Query: "private"}}, Limit: 5}
				go func() { _, err := client.Search(ctx, query); done <- err }()
				<-authorizer.authorized
				revoked := make(chan error, 1)
				go func() {
					_, err := catalog.RevokeConsent(t.Context(), processingstore.ProcessingConsentRevocationRequest{Principal: "search-user", Scope: "search"})
					revoked <- err
				}()
				synctest.Wait()
				requireStillWaiting(t, revoked, "revocation completed before the authorized HTTP request")
				close(authorizer.proceed)
				<-started
				synctest.Wait()
				requireStillWaiting(t, revoked, "revocation completed while reading the response")
				if outcome == "canceled" {
					cancel()
				} else {
					close(finish)
				}
				searchErr := <-done
				switch outcome {
				case "success":
					require.NoError(t, searchErr)
				case "invalid response":
					require.ErrorIs(t, searchErr, ErrInvalidResponse)
				case "canceled":
					require.ErrorIs(t, searchErr, context.Canceled)
				}
				require.NoError(t, <-revoked, "search must release its consent lease")
				_, err = client.Search(t.Context(), query)
				require.ErrorIs(t, err, processingstore.ErrProcessingConsentRevoked)
			})
		})
	}
}

type consentAuthorizer struct {
	catalog             *store.Store
	request             processingstore.ProviderOperationAuthorizationRequest
	authorized, proceed chan struct{}
}

func (authorizer *consentAuthorizer) AuthorizeQMDQuery(ctx context.Context, _ Operation) (retrieval.ProviderEgressLease, error) {
	_, fence, err := authorizer.catalog.BeginProviderEgress(ctx, authorizer.request)
	if err == nil {
		close(authorizer.authorized)
		select {
		case <-authorizer.proceed:
		case <-ctx.Done():
		}
	}
	if err != nil {
		return nil, err
	}
	return fence, nil
}

func TestSearchFiltersScopeAndReportsTruncation(t *testing.T) {
	root, first, _ := exportFixture(t)
	second, body := qmdSource(8, "# Another\n")
	receipt, err := Publish(t.Context(), root, "docbank", []processingstore.QMDExportSource{first, second},
		blobReader{first.BlobSHA256: []byte("# Searchable\n"), second.BlobSHA256: body}, Options{})
	require.NoError(t, err)
	uris := make(map[int64]string)
	for _, entry := range receipt.Manifest.Entries {
		uris[entry.NodeID] = entry.URI
	}
	for _, test := range []struct {
		name      string
		cap       int
		inScope   bool
		truncated bool
	}{
		{name: "complete", cap: 3, inScope: true},
		{name: "candidate cap", cap: 2, inScope: true, truncated: true},
		{name: "candidate cap without scoped matches", cap: 2, truncated: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			payload := wireResponse{Results: []wireResult{
				{DocID: "outside", File: uris[first.NodeID], Score: 0.9},
				{DocID: "inside", File: uris[second.NodeID], Score: 0.8},
			}}
			encoded := mustJSON(t, payload)
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				var query wireRequest
				if !assert.NoError(t, json.UnmarshalRead(request.Body, &query)) {
					return
				}
				assert.Equal(t, test.cap, query.Limit)
				writer.Header().Set("Content-Type", "application/json")
				_, _ = writer.Write(encoded)
			}))
			t.Cleanup(server.Close)
			authority := &authorityStub{live: []processingstore.QMDExportLiveCandidate{
				{NodeID: first.NodeID, ContentVersionID: first.ContentVersionID},
				{NodeID: second.NodeID, ContentVersionID: second.ContentVersionID, InScope: test.inScope},
			}}
			authorizer := &authorizerStub{}
			client := newTestClient(t, server, root, authorizer, authority, 1<<20)
			client.profile.MaxCandidates = test.cap
			report, err := client.Search(t.Context(), Request{Searches: []Search{{Type: SearchLexical, Query: "text"}},
				Limit: 1, Scope: querystore.SearchOptions{MIMEType: "application/pdf"}})
			require.NoError(t, err)
			assert.Equal(t, test.cap, authorizer.operation.CandidateLimit)
			assert.Equal(t, test.truncated, report.Truncated)
			if test.inScope {
				require.Len(t, report.Results, 1)
				assert.Equal(t, second.NodeID, report.Results[0].Document.NodeID)
			} else {
				assert.Empty(t, report.Results)
			}
		})
	}
}

func TestSearchRejectsInvalidRequestsBeforeEgress(t *testing.T) {
	root, _, _ := exportFixture(t)
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests++ }))
	t.Cleanup(server.Close)
	client := newTestClient(t, server, root, &authorizerStub{}, &authorityStub{}, 1<<20)
	client.profile.MaxQueryBytes = 16
	lexical := []Search{{Type: SearchLexical, Query: "private"}}
	for name, request := range map[string]Request{
		"no searches":          {Limit: 1},
		"unknown search type":  {Searches: []Search{{Type: "fuzzy", Query: "private"}}, Limit: 1},
		"blank query":          {Searches: []Search{{Type: SearchLexical, Query: " \t"}}, Limit: 1},
		"zero limit":           {Searches: lexical},
		"limit above cap":      {Searches: lexical, Limit: client.profile.MaxCandidates + 1},
		"score outside unit":   {Searches: lexical, Limit: 1, MinScore: 1.5},
		"query and intent sum": {Searches: lexical, Intent: strings.Repeat("i", 10), Limit: 1},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := client.Search(t.Context(), request)
			require.ErrorContains(t, err, "invalid")
		})
	}
	assert.Zero(t, requests)
}

func TestSearchRejectsNonJSONOrFailedResponses(t *testing.T) {
	for name, handler := range map[string]http.HandlerFunc{
		"error status": func(writer http.ResponseWriter, _ *http.Request) {
			writer.Header().Set("Content-Type", "application/json")
			writer.WriteHeader(http.StatusInternalServerError)
			_, _ = writer.Write([]byte(`{"results":[]}`))
		},
		"html body": func(writer http.ResponseWriter, _ *http.Request) {
			writer.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = writer.Write([]byte(`{"results":[]}`))
		},
	} {
		t.Run(name, func(t *testing.T) {
			root, _, _ := exportFixture(t)
			server := httptest.NewServer(handler)
			t.Cleanup(server.Close)
			client := newTestClient(t, server, root, &authorizerStub{}, &authorityStub{}, 1<<20)
			_, err := client.Search(t.Context(), Request{Searches: []Search{{Type: SearchLexical, Query: "private"}}, Limit: 1})
			require.ErrorIs(t, err, ErrInvalidResponse)
		})
	}
}

// requireStillWaiting fails if done has delivered. Call it after
// synctest.Wait, when every goroutine in the bubble is blocked.
func requireStillWaiting(t *testing.T, done <-chan error, crossed string) {
	t.Helper()
	select {
	case err := <-done:
		require.FailNow(t, crossed, "returned: %v", err)
	default:
	}
}
