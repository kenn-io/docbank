package openaicompat

import (
	"context"
	"crypto/x509"
	_ "embed"
	"encoding/json/v2"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/document/providerhttp"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedlocal"
)

//go:embed testdata/success-indexed.json
var successIndexedResponse []byte

//go:embed testdata/schema-drift.json
var schemaDriftResponse []byte

type capturedRequest struct {
	Input          []string `json:"input"`
	Model          string   `json:"model"`
	EncodingFormat string   `json:"encoding_format"`
}

func TestEmbedSplitsTimedOutBatch(t *testing.T) {
	contract := modelInput(t, document.ModelInputContractConfig{Profile: document.ModelInputProfileNomic})
	profile := testProfile(t, contract)
	var batches [][]string
	client := newTestClient(t, profile, nil, mediatest.RoundTripFunc(func(request *http.Request) (*http.Response, error) {
		var body capturedRequest
		require.NoError(t, json.UnmarshalRead(request.Body, &body))
		batches = append(batches, body.Input)
		if len(body.Input) > 1 {
			return nil, context.DeadlineExceeded
		}
		return jsonResponse(request, http.StatusOK, []byte(`{"object":"list","model":"synthetic-model","data":[{"object":"embedding","index":0,"embedding":[1,0,0]}]}`)), nil
	}))
	result, err := document.ExecuteEmbedding(t.Context(), client, testInputs(), testAuthorization(profile.Descriptor))
	require.NoError(t, err)
	require.Equal(t, [][]string{{"search_document: passage", "search_query: question"}, {"search_document: passage"}, {"search_query: question"}}, batches)
	require.Equal(t, "document-1", result.Vectors[0].Key)
	require.Equal(t, "query-1", result.Vectors[1].Key)
}

func TestEmbedSplitsHTTPClientTimeout(t *testing.T) {
	for _, phase := range []string{"headers", "body"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var mu sync.Mutex
				var sizes []int
				server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var body capturedRequest
					if !assert.NoError(t, json.UnmarshalRead(r.Body, &body)) {
						return
					}
					mu.Lock()
					sizes = append(sizes, len(body.Input))
					mu.Unlock()
					w.Header().Set("Content-Type", "application/json")
					if len(body.Input) > 1 {
						if phase == "body" {
							w.WriteHeader(http.StatusOK)
							if !assert.NoError(t, http.NewResponseController(w).Flush()) {
								return
							}
						}
						<-r.Context().Done()
						return
					}
					_, _ = w.Write([]byte(`{"object":"list","model":"synthetic-model","data":[{"object":"embedding","index":0,"embedding":[1,0,0]}]}`))
				}))
				profile := testProfile(t, modelInput(t, document.ModelInputContractConfig{Profile: document.ModelInputProfileNomic}))
				profile.Origin, profile.RequestTimeout = "http://example.com", time.Second
				profile.Descriptor = descriptorFor(t, profile)
				client, err := New(profile, nil, server.Client())
				require.NoError(t, err)
				result, err := document.ExecuteEmbedding(t.Context(), client, testInputs(), testAuthorization(profile.Descriptor))
				require.NoError(t, err)
				require.Len(t, result.Vectors, 2)
				mu.Lock()
				defer mu.Unlock()
				assert.Equal(t, []int{2, 1, 1}, sizes)
			})
		})
	}
}

func TestResponsePolicyPreservesContextDeadlineTimeout(t *testing.T) {
	for _, phase := range []string{"headers", "body"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if phase == "body" {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusOK)
						if !assert.NoError(t, http.NewResponseController(w).Flush()) {
							return
						}
					}
					<-r.Context().Done()
				}))
				profile := testProfile(t, modelInput(t, document.ModelInputContractConfig{Profile: document.ModelInputProfileNomic}))
				profile.Origin = "http://example.com"
				profile.Descriptor = descriptorFor(t, profile)
				client, err := New(profile, nil, server.Client())
				require.NoError(t, err)
				request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://example.com", nil)
				require.NoError(t, err)
				var policyErr error
				httpClient := &http.Client{Timeout: time.Second, Transport: mediatest.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
					response, err := (responsePolicy{client: client}).RoundTrip(r)
					policyErr = err
					return response, err
				})}
				response, err := httpClient.Do(request)
				if response != nil {
					defer func() { _ = response.Body.Close() }()
				}
				require.Error(t, err)
				timeout, ok := errors.AsType[net.Error](policyErr)
				require.True(t, ok)
				assert.True(t, timeout.Timeout())
			})
		})
	}
}

type expiredDeadlineContext struct{ context.Context }

func (ctx expiredDeadlineContext) Deadline() (time.Time, bool) { return time.Now(), true }

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("connection canceled") }

func TestResponsePolicyCancellationAtDeadline(t *testing.T) {
	cancel := make(chan struct{})
	close(cancel)
	request, err := http.NewRequestWithContext(expiredDeadlineContext{t.Context()}, http.MethodPost, "http://example.com", nil)
	require.NoError(t, err)
	request.Cancel = cancel //nolint:staticcheck // Reproduce net/http cancellation before the context deadline fires.
	profile := testProfile(t, modelInput(t, document.ModelInputContractConfig{Profile: document.ModelInputProfileNomic}))
	client := newTestClient(t, profile, nil, mediatest.RoundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("connection canceled")
	}))
	response, err := (responsePolicy{client: client}).RoundTrip(request)
	if response != nil {
		defer func() { _ = response.Body.Close() }()
	}
	require.ErrorIs(t, err, context.DeadlineExceeded)
	_, err = readBounded(request, failingReader{}, 100)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestResponsePolicyCancellation(t *testing.T) {
	for _, test := range []struct {
		name  string
		cause error
		want  error
	}{
		{"preserves cause", context.DeadlineExceeded, context.DeadlineExceeded},
		{"preserves cancellation", nil, context.Canceled},
	} {
		t.Run(test.name, func(t *testing.T) {
			var ctx context.Context
			if test.cause != nil {
				var cancel context.CancelCauseFunc
				ctx, cancel = context.WithCancelCause(t.Context())
				cancel(test.cause)
			} else {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(t.Context())
				cancel()
			}
			request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://example.com", nil)
			require.NoError(t, err)
			profile := testProfile(t, modelInput(t, document.ModelInputContractConfig{Profile: document.ModelInputProfileNomic}))
			client := newTestClient(t, profile, nil, mediatest.RoundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, context.Canceled
			}))
			response, err := (responsePolicy{client: client}).RoundTrip(request)
			if response != nil {
				defer func() { _ = response.Body.Close() }()
			}
			require.ErrorIs(t, err, test.want)
			_, err = readBounded(request, failingReader{}, 100)
			require.ErrorIs(t, err, test.want)
		})
	}
}

func TestEmbedReportsTimeout(t *testing.T) {
	contract := modelInput(t, document.ModelInputContractConfig{Profile: document.ModelInputProfileNomic})
	profile := testProfile(t, contract)
	client := newTestClient(t, profile, nil, mediatest.RoundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, context.DeadlineExceeded
	}))
	_, err := document.ExecuteEmbedding(t.Context(), client, testInputs()[:1], testAuthorization(profile.Descriptor))
	require.ErrorContains(t, err, "embed request timed out")
}

func TestEmbedAppliesExplicitModelInputProfilesAndRestoresResponseIndices(t *testing.T) {
	tests := []struct {
		name     string
		config   document.ModelInputContractConfig
		expected []string
	}{
		{name: "nomic", config: document.ModelInputContractConfig{Profile: document.ModelInputProfileNomic}, expected: []string{"search_document: passage", "search_query: question"}},
		{name: "e5", config: document.ModelInputContractConfig{Profile: document.ModelInputProfileE5}, expected: []string{"passage: passage", "query: question"}},
		{name: "bge-m3", config: document.ModelInputContractConfig{Profile: document.ModelInputProfileBGEM3}, expected: []string{"passage", "question"}},
		{name: "gte", config: document.ModelInputContractConfig{Profile: document.ModelInputProfileGTE}, expected: []string{"passage", "question"}},
		{name: "qwen3 prefix free", config: document.ModelInputContractConfig{Profile: document.ModelInputProfileQwen3}, expected: []string{"passage", "question"}},
		{name: "qwen3 instruction", config: document.ModelInputContractConfig{Profile: document.ModelInputProfileQwen3, QueryInstruction: "Retrieve supporting passages"}, expected: []string{"passage", "Instruct: Retrieve supporting passages\nQuery:question"}},
		{name: "query-only instruction", config: document.ModelInputContractConfig{Profile: document.ModelInputProfileQueryInstruction, QueryInstruction: "Find exact evidence"}, expected: []string{"passage", "Instruct: Find exact evidence\nQuery:question"}},
		{name: "complete custom", config: document.ModelInputContractConfig{Profile: document.ModelInputProfileCustom, CompatibilityID: "synthetic/custom-v1", Document: document.ModelInputEncoder{Mode: document.ModelInputModeText, Template: "doc[{{content}}]"}, Query: document.ModelInputEncoder{Mode: document.ModelInputModeText, Template: "query[{{content}}]"}}, expected: []string{"doc[passage]", "query[question]"}},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			contract, err := document.NewModelInputContract(testCase.config)
			require.NoError(t, err)
			profile := testProfile(t, contract)
			var seen capturedRequest
			client := newTestClient(t, profile, nil, mediatest.RoundTripFunc(func(request *http.Request) (*http.Response, error) {
				require.Equal(t, http.MethodPost, request.Method)
				assert.Equal(t, "/v1/embeddings", request.URL.Path)
				assert.Empty(t, request.URL.RawQuery)
				assert.Equal(t, "application/json", request.Header.Get("Content-Type"))
				assert.Equal(t, "application/json", request.Header.Get("Accept"))
				require.NoError(t, json.UnmarshalRead(request.Body, &seen, json.RejectUnknownMembers(true)))
				return jsonResponse(request, http.StatusOK, successIndexedResponse), nil
			}))

			result, err := document.ExecuteEmbedding(t.Context(), client, testInputs(), testAuthorization(profile.Descriptor))
			require.NoError(t, err)
			assert.Equal(t, testCase.expected, seen.Input)
			assert.Equal(t, "synthetic-model", seen.Model)
			assert.Equal(t, "float", seen.EncodingFormat)
			require.Len(t, result.Vectors, 2)
			assert.Equal(t, "document-1", result.Vectors[0].Key)
			assert.Equal(t, []float32{1, 0, 0}, result.Vectors[0].Values)
			assert.Nil(t, result.Vectors[0].Index)
			assert.Equal(t, "query-1", result.Vectors[1].Key)
			assert.Equal(t, []float32{0, 1, 0}, result.Vectors[1].Values)
			assert.Nil(t, result.Vectors[1].Index)
		})
	}
}

func TestNewRequiresCanonicalProfileAndStableRevisionIdentity(t *testing.T) {
	contract := modelInput(t, document.ModelInputContractConfig{Profile: document.ModelInputProfileNomic})
	base := testProfile(t, contract)

	for name, mutate := range map[string]func(Profile) Profile{
		"credentials in origin":         func(profile Profile) Profile { profile.Origin = "http://user@127.0.0.1:11434"; return profile },
		"query in origin":               func(profile Profile) Profile { profile.Origin += "?model=private"; return profile },
		"fragment in origin":            func(profile Profile) Profile { profile.Origin += "#fragment"; return profile },
		"non-root base path":            func(profile Profile) Profile { profile.Origin += "/api"; return profile },
		"unsupported scheme":            func(profile Profile) Profile { profile.Origin = "file:///tmp/provider"; return profile },
		"missing revision authority":    func(profile Profile) Profile { profile.DeploymentEpoch = ""; return profile },
		"two revision authorities":      func(profile Profile) Profile { profile.ProviderRevisionHeader = "X-Model-Revision"; return profile },
		"epoch differs from descriptor": func(profile Profile) Profile { profile.DeploymentEpoch = "epoch-other"; return profile },
		"non-canonical revision header": func(profile Profile) Profile {
			profile.DeploymentEpoch = ""
			profile.ProviderRevisionHeader = "x-model-revision"
			return profile
		},
		"unsafe revision header": func(profile Profile) Profile {
			profile.DeploymentEpoch = ""
			profile.ProviderRevisionHeader = "Authorization"
			return profile
		},
		"different explicit input contract": func(profile Profile) Profile {
			profile.ModelInput = modelInput(t, document.ModelInputContractConfig{Profile: document.ModelInputProfileE5})
			return profile
		},
		"non-canonical descriptor": func(profile Profile) Profile {
			profile.Descriptor.Fingerprint = strings.Repeat("0", 64)
			return profile
		},
		"wrong trust boundary": func(profile Profile) Profile {
			profile.Descriptor = canonicalMutatedDescriptor(t, profile.Descriptor, func(descriptor *document.EmbeddingDescriptor) {
				descriptor.TrustBoundary = document.EmbeddingTrustHostedProvider
			})
			return profile
		},
		"direct-file capability": func(profile Profile) Profile {
			profile.Descriptor = canonicalMutatedDescriptor(t, profile.Descriptor, func(descriptor *document.EmbeddingDescriptor) {
				descriptor.InputKinds = append(descriptor.InputKinds, document.EmbeddingInputOriginalFile)
			})
			return profile
		},
		"missing text query": func(profile Profile) Profile {
			profile.Descriptor = canonicalMutatedDescriptor(t, profile.Descriptor, func(descriptor *document.EmbeddingDescriptor) { descriptor.SupportsTextQuery = false })
			return profile
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := New(mutate(base), nil, &http.Client{Transport: staticSuccessTransport()})
			require.Error(t, err)
		})
	}

	for _, unsupported := range []document.ModelInputProfile{
		document.ModelInputProfileOpenAICompatible, document.ModelInputProfileMistral,
	} {
		t.Run("unsupported input profile "+string(unsupported), func(t *testing.T) {
			profile := base
			profile.ModelInput = modelInput(t, document.ModelInputContractConfig{Profile: unsupported})
			profile.Descriptor = canonicalMutatedDescriptor(t, profile.Descriptor, func(descriptor *document.EmbeddingDescriptor) {
				descriptor.ModelInput = profile.ModelInput
				descriptor.CompatibilityID = profile.ModelInput.CompatibilityID
			})
			_, err := New(profile, nil, &http.Client{Transport: staticSuccessTransport()})
			require.ErrorContains(t, err, "model-input")
		})
	}

	t.Run("empty input profile", func(t *testing.T) {
		profile := base
		profile.ModelInput = modelInput(t, document.ModelInputContractConfig{})
		_, err := New(profile, nil, &http.Client{Transport: staticSuccessTransport()})
		require.ErrorContains(t, err, "model-input")
	})

	t.Run("voyage request modes", func(t *testing.T) {
		profile := base
		profile.ModelInput = modelInput(t, document.ModelInputContractConfig{Profile: document.ModelInputProfileVoyage})
		profile.Descriptor = canonicalMutatedDescriptor(t, profile.Descriptor, func(descriptor *document.EmbeddingDescriptor) {
			descriptor.ModelInput = profile.ModelInput
			descriptor.CompatibilityID = profile.ModelInput.CompatibilityID
			descriptor.SupportedRequestModes = []document.ModelInputMode{document.ModelInputModeDocument, document.ModelInputModeQuery}
		})
		_, err := New(profile, nil, &http.Client{Transport: staticSuccessTransport()})
		require.ErrorContains(t, err, "text-only")
	})

	_, err := New(base, nil, nil)
	require.ErrorContains(t, err, "HTTP client")
}

func TestProfilePolicyFingerprintCoversEndpointIdentityAndBounds(t *testing.T) {
	base := testProfile(t, modelInput(t, document.ModelInputContractConfig{Profile: document.ModelInputProfileNomic}))
	want, err := PolicyFingerprint(base)
	require.NoError(t, err)
	assert.Equal(t, want, base.Descriptor.PolicyFingerprint)

	mutations := map[string]func(*Profile){
		"origin": func(profile *Profile) { profile.Origin = "http://127.0.0.1:11435" },
		"deployment epoch": func(profile *Profile) {
			profile.DeploymentEpoch = "epoch-other"
			profile.Descriptor.ModelRevision = "epoch-other"
		},
		"credential binding": func(profile *Profile) { profile.SecretBinding = "other-secret" },
		"batch capacity":     func(profile *Profile) { profile.MaxBatchItems++ },
		"input capacity":     func(profile *Profile) { profile.MaxInputBytes++ },
		"request bound":      func(profile *Profile) { profile.MaxRequestBytes++ },
		"response bound":     func(profile *Profile) { profile.MaxResponseBytes++ },
		"timeout":            func(profile *Profile) { profile.RequestTimeout++ },
		"model":              func(profile *Profile) { profile.Descriptor.Model = "different-model" },
		"dimension":          func(profile *Profile) { profile.Descriptor.Dimension++ },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			changed := base
			mutate(&changed)
			fingerprint, err := PolicyFingerprint(changed)
			require.NoError(t, err)
			assert.NotEqual(t, want, fingerprint)
			changed.Descriptor = canonicalMutatedDescriptor(t, changed.Descriptor, func(*document.EmbeddingDescriptor) {})
			_, err = New(changed, nil, &http.Client{Transport: staticSuccessTransport()})
			require.ErrorContains(t, err, "policy fingerprint")
		})
	}
}

func TestProfilePolicyFingerprintCoversExactEgressAuthority(t *testing.T) {
	base := testProfile(t, modelInput(t, document.ModelInputContractConfig{Profile: document.ModelInputProfileNomic}))
	base.EgressPolicy = providerhttp.EgressPolicy{
		Scheme: "http", Host: "127.0.0.1", Port: 11434,
		AllowedCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")},
		ProxyMode:    providerhttp.ProxyDisabled,
	}
	want, err := PolicyFingerprint(base)
	require.NoError(t, err)
	changed := base
	changed.EgressPolicy.AllowedCIDRs = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}
	got, err := PolicyFingerprint(changed)
	require.NoError(t, err)
	assert.NotEqual(t, want, got)

	mismatched := base
	mismatched.EgressPolicy.Port++
	_, err = PolicyFingerprint(mismatched)
	require.ErrorContains(t, err, "origin")
}

func TestProfileRejectsCustomTrustRoots(t *testing.T) {
	profile := testProfile(t, modelInput(t, document.ModelInputContractConfig{Profile: document.ModelInputProfileNomic}))
	profile.Origin = "https://embedding.example:443"
	profile.EgressPolicy = providerhttp.EgressPolicy{
		Scheme: "https", Host: "embedding.example", Port: 443,
		AllowedCIDRs: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")},
		ProxyMode:    providerhttp.ProxyDisabled,
	}
	_, err := PolicyFingerprint(profile)
	require.NoError(t, err)
	profile.EgressPolicy.TLS.RootCAs = x509.NewCertPool()
	_, err = PolicyFingerprint(profile)
	require.ErrorContains(t, err, "custom trust roots")
}

func TestEmbedReturnsClassifiedProviderFailures(t *testing.T) {
	profile := testProfile(t, modelInput(t, document.ModelInputContractConfig{Profile: document.ModelInputProfileNomic}))
	tests := []struct {
		name      string
		status    int
		want      error
		retry     string
		wantDelay time.Duration
	}{
		{name: "unauthorized", status: http.StatusUnauthorized, want: ErrUnauthorized},
		{name: "forbidden", status: http.StatusForbidden, want: ErrUnauthorized},
		{name: "capacity", status: http.StatusRequestEntityTooLarge, want: ErrCapacityResponse},
		{name: "permanent", status: http.StatusBadRequest, want: ErrPermanentResponse},
		{name: "not found", status: http.StatusNotFound, want: ErrTransientResponse},
		{name: "transient", status: http.StatusServiceUnavailable, want: ErrTransientResponse},
		{name: "request timeout", status: http.StatusRequestTimeout, want: ErrTransientResponse, retry: "1", wantDelay: time.Second},
		{name: "retry after", status: http.StatusTooManyRequests, want: ErrTransientResponse, retry: "2", wantDelay: 2 * time.Second},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			client := newTestClient(t, profile, nil, mediatest.RoundTripFunc(func(request *http.Request) (*http.Response, error) {
				response := jsonResponse(request, testCase.status, []byte(`{"error":"synthetic"}`))
				if testCase.retry != "" {
					response.Header.Set("Retry-After", testCase.retry)
				}
				return response, nil
			}))
			_, err := client.Embed(t.Context(), testInputs()[:1], testAuthorization(profile.Descriptor))
			require.ErrorIs(t, err, testCase.want)
			delay, set := RetryAfter(err)
			assert.Equal(t, testCase.retry != "", set)
			assert.Equal(t, testCase.wantDelay, delay)
		})
	}
}

func TestEmbedEnforcesProfileAuthorizationAndTextOnlyBoundsBeforeNetwork(t *testing.T) {
	profile := testProfile(t, modelInput(t, document.ModelInputContractConfig{Profile: document.ModelInputProfileNomic}))
	profile.MaxBatchItems = 2
	profile.MaxInputBytes = 64
	profile.MaxRequestBytes = 256
	profile.MaxResponseBytes = 4096
	profile.Descriptor = descriptorFor(t, profile)
	var requests atomic.Int64
	client := newTestClient(t, profile, nil, mediatest.RoundTripFunc(func(request *http.Request) (*http.Response, error) {
		requests.Add(1)
		return jsonResponse(request, http.StatusOK, successIndexedResponse), nil
	}))

	tests := []struct {
		name          string
		inputs        []document.EmbeddingInput
		authorization document.EmbeddingAuthorization
	}{
		{name: "batch authority above profile", inputs: testInputs(), authorization: mutateAuthorization(testAuthorization(profile.Descriptor), func(value *document.EmbeddingAuthorization) { value.MaxBatchItems = 3 })},
		{name: "input authority above profile", inputs: testInputs(), authorization: mutateAuthorization(testAuthorization(profile.Descriptor), func(value *document.EmbeddingAuthorization) { value.MaxInputBytes = 65 })},
		{name: "response authority above profile", inputs: testInputs(), authorization: mutateAuthorization(testAuthorization(profile.Descriptor), func(value *document.EmbeddingAuthorization) { value.MaxResponseBytes = 4097 })},
		{name: "direct file", inputs: []document.EmbeddingInput{{Key: "file", Role: document.EmbeddingRoleDocument, Kind: document.EmbeddingInputOriginalFile}}, authorization: testAuthorization(profile.Descriptor)},
		{name: "too many items", inputs: append(testInputs(), document.EmbeddingInput{Key: "extra", Role: document.EmbeddingRoleDocument, Kind: document.EmbeddingInputRenditionChunk, Text: "extra"}), authorization: testAuthorization(profile.Descriptor)},
		{name: "rendered text too large", inputs: []document.EmbeddingInput{{Key: "large", Role: document.EmbeddingRoleDocument, Kind: document.EmbeddingInputRenditionChunk, Text: strings.Repeat("x", 64)}}, authorization: testAuthorization(profile.Descriptor)},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := client.Embed(t.Context(), testCase.inputs, testCase.authorization)
			require.Error(t, err)
		})
	}
	assert.Zero(t, requests.Load())
}

func TestEmbedUsesOptionalNamedBearerSecretWithoutAmbientCookies(t *testing.T) {
	profile := testProfile(t, modelInput(t, document.ModelInputContractConfig{Profile: document.ModelInputProfileGTE}))
	profile.SecretBinding = "local-embedding-key"
	profile.Descriptor = descriptorFor(t, profile)
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	var seenAuthorization string
	base := &http.Client{Jar: jar, Timeout: time.Hour, CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}
	base.Transport = mediatest.RoundTripFunc(func(request *http.Request) (*http.Response, error) {
		seenAuthorization = request.Header.Get("Authorization")
		return jsonResponse(request, http.StatusOK, successIndexedResponse), nil
	})
	client, err := New(profile, mediatest.Secrets{"local-embedding-key": "synthetic-secret"}, base)
	require.NoError(t, err)
	assert.Nil(t, client.http.Jar)
	assert.Zero(t, client.http.Timeout)
	_, err = client.Embed(t.Context(), testInputs(), testAuthorization(profile.Descriptor))
	require.NoError(t, err)
	assert.Equal(t, "Bearer synthetic-secret", seenAuthorization)

	_, err = New(profile, nil, base)
	require.ErrorContains(t, err, "resolver")
	withoutBinding := profile
	withoutBinding.SecretBinding = ""
	withoutBinding.Descriptor = descriptorFor(t, withoutBinding)
	_, err = New(withoutBinding, mediatest.Secrets{}, base)
	require.ErrorContains(t, err, "binding")

	for name, secret := range map[string]string{
		"line break":        "bad\r\nvalue",
		"space":             "bad value",
		"tab":               "bad\tvalue",
		"non-ASCII":         "bad-välue",
		"unsupported colon": "bad:value",
		"padding in middle": "bad=value",
		"padding only":      "==",
	} {
		t.Run(name, func(t *testing.T) {
			client = newTestClient(t, profile, mediatest.Secrets{"local-embedding-key": secret}, base.Transport)
			_, err = client.Embed(t.Context(), testInputs(), testAuthorization(profile.Descriptor))
			require.ErrorIs(t, err, ErrUnauthorized)
			assert.NotContains(t, err.Error(), "bad")
		})
	}

	for name, secret := range map[string]string{
		"minimal":                   "a",
		"full alphabet and padding": "aZ09-._~+/==",
	} {
		t.Run(name, func(t *testing.T) {
			client = newTestClient(t, profile, mediatest.Secrets{"local-embedding-key": secret}, base.Transport)
			_, err = client.Embed(t.Context(), testInputs(), testAuthorization(profile.Descriptor))
			require.NoError(t, err)
		})
	}
}

func TestEmbedAcceptsJSONUTF8ContentType(t *testing.T) {
	profile := testProfile(t, modelInput(t, document.ModelInputContractConfig{Profile: document.ModelInputProfileGTE}))
	for _, contentType := range []string{"application/json; charset=utf-8", "application/json; charset=Utf-8"} {
		t.Run(contentType, func(t *testing.T) {
			client := newTestClient(t, profile, nil, mediatest.RoundTripFunc(func(request *http.Request) (*http.Response, error) {
				response := jsonResponse(request, http.StatusOK, singleVectorResponse("synthetic-model", []float32{1, 0, 0}))
				response.Header.Set("Content-Type", contentType)
				return response, nil
			}))
			_, err := client.Embed(t.Context(), testInputs()[:1], testAuthorization(profile.Descriptor))
			require.NoError(t, err)
		})
	}

	for _, contentType := range []string{
		"application/json; charset=iso-8859-1",
		"application/json; profile=embedding",
		"application/json; charset=utf-8; profile=embedding",
	} {
		t.Run(contentType, func(t *testing.T) {
			client := newTestClient(t, profile, nil, mediatest.RoundTripFunc(func(request *http.Request) (*http.Response, error) {
				response := jsonResponse(request, http.StatusOK, singleVectorResponse("synthetic-model", []float32{1, 0, 0}))
				response.Header.Set("Content-Type", contentType)
				return response, nil
			}))
			_, err := client.Embed(t.Context(), testInputs()[:1], testAuthorization(profile.Descriptor))
			require.ErrorContains(t, err, "content type")
		})
	}
}

func TestEmbedRequiresModelAndProviderRevisionEcho(t *testing.T) {
	profile := testProfile(t, modelInput(t, document.ModelInputContractConfig{Profile: document.ModelInputProfileBGEM3}))
	profile.DeploymentEpoch = ""
	profile.ProviderRevisionHeader = "X-Model-Revision"
	profile.Descriptor = descriptorFor(t, profile)

	for name, testCase := range map[string]struct {
		body      []byte
		revisions []string
	}{
		"missing revision":   {body: singleVectorResponse("synthetic-model", []float32{1, 0, 0})},
		"wrong revision":     {body: singleVectorResponse("synthetic-model", []float32{1, 0, 0}), revisions: []string{"revision-other"}},
		"multiple revisions": {body: singleVectorResponse("synthetic-model", []float32{1, 0, 0}), revisions: []string{"epoch-2026-08-26", "epoch-2026-08-26"}},
		"wrong model":        {body: singleVectorResponse("alias-drift", []float32{1, 0, 0}), revisions: []string{"epoch-2026-08-26"}},
	} {
		t.Run(name, func(t *testing.T) {
			client := newTestClient(t, profile, nil, mediatest.RoundTripFunc(func(request *http.Request) (*http.Response, error) {
				response := jsonResponse(request, http.StatusOK, testCase.body)
				if testCase.revisions != nil {
					response.Header["X-Model-Revision"] = testCase.revisions
				}
				return response, nil
			}))
			_, err := client.Embed(t.Context(), testInputs()[:1], testAuthorization(profile.Descriptor))
			require.ErrorIs(t, err, ErrMalformedResponse)
		})
	}

	client := newTestClient(t, profile, nil, mediatest.RoundTripFunc(func(request *http.Request) (*http.Response, error) {
		response := jsonResponse(request, http.StatusOK, singleVectorResponse("synthetic-model", []float32{1, 0, 0}))
		response.Header.Set("X-Model-Revision", "  epoch-2026-08-26  ")
		return response, nil
	}))
	_, err := client.Embed(t.Context(), testInputs()[:1], testAuthorization(profile.Descriptor))
	require.NoError(t, err)
}

func TestEmbedRejectsSchemaVectorAndTransportDriftWithoutLeakingBodies(t *testing.T) {
	profile := testProfile(t, modelInput(t, document.ModelInputContractConfig{Profile: document.ModelInputProfileNomic}))
	one := testInputs()[:1]
	tests := []struct {
		name        string
		status      int
		contentType string
		body        []byte
	}{
		{name: "unknown response member", status: http.StatusOK, contentType: "application/json", body: schemaDriftResponse},
		{name: "wrong media type", status: http.StatusOK, contentType: "text/plain", body: singleVectorResponse("synthetic-model", []float32{1, 0, 0})},
		{name: "provider error body", status: http.StatusTooManyRequests, contentType: "application/json", body: []byte(`{"error":"private request text and vector [9,8,7]"}`)},
		{name: "wrong list object", status: http.StatusOK, contentType: "application/json", body: []byte(`{"object":"embedding","data":[{"object":"embedding","embedding":[1,0,0],"index":0}],"model":"synthetic-model"}`)},
		{name: "wrong item object", status: http.StatusOK, contentType: "application/json", body: []byte(`{"object":"list","data":[{"object":"vector","embedding":[1,0,0],"index":0}],"model":"synthetic-model"}`)},
		{name: "duplicate index", status: http.StatusOK, contentType: "application/json", body: []byte(`{"object":"list","data":[{"object":"embedding","embedding":[1,0,0],"index":0},{"object":"embedding","embedding":[0,1,0],"index":0}],"model":"synthetic-model"}`)},
		{name: "missing vector", status: http.StatusOK, contentType: "application/json", body: []byte(`{"object":"list","data":[],"model":"synthetic-model"}`)},
		{name: "index outside batch", status: http.StatusOK, contentType: "application/json", body: []byte(`{"object":"list","data":[{"object":"embedding","embedding":[1,0,0],"index":2}],"model":"synthetic-model"}`)},
		{name: "dimension drift", status: http.StatusOK, contentType: "application/json", body: singleVectorResponse("synthetic-model", []float32{1, 0})},
		{name: "non-finite scalar", status: http.StatusOK, contentType: "application/json", body: []byte(`{"object":"list","data":[{"object":"embedding","embedding":[1e1000,0,0],"index":0}],"model":"synthetic-model"}`)},
		{name: "zero vector", status: http.StatusOK, contentType: "application/json", body: singleVectorResponse("synthetic-model", []float32{0, 0, 0})},
		{name: "normalization drift", status: http.StatusOK, contentType: "application/json", body: singleVectorResponse("synthetic-model", []float32{2, 0, 0})},
		{name: "negative usage", status: http.StatusOK, contentType: "application/json", body: []byte(`{"object":"list","data":[{"object":"embedding","embedding":[1,0,0],"index":0}],"model":"synthetic-model","usage":{"prompt_tokens":-1,"total_tokens":-1}}`)},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			client := newTestClient(t, profile, nil, mediatest.RoundTripFunc(func(request *http.Request) (*http.Response, error) {
				response := jsonResponse(request, testCase.status, testCase.body)
				response.Header.Set("Content-Type", testCase.contentType)
				return response, nil
			}))
			inputs := one
			if testCase.name == "duplicate index" {
				inputs = testInputs()
			}
			_, err := client.Embed(t.Context(), inputs, testAuthorization(profile.Descriptor))
			if testCase.status == http.StatusOK {
				require.ErrorIs(t, err, ErrMalformedResponse)
			} else {
				require.NotErrorIs(t, err, ErrMalformedResponse)
				require.Error(t, err)
			}
			assert.NotContains(t, err.Error(), "private request text")
			assert.NotContains(t, err.Error(), "[9,8,7]")
		})
	}

	bounded := profile
	bounded.MaxResponseBytes = 64
	bounded.Descriptor = descriptorFor(t, bounded)
	client := newTestClient(t, bounded, nil, mediatest.RoundTripFunc(func(request *http.Request) (*http.Response, error) {
		return jsonResponse(request, http.StatusOK, []byte(strings.Repeat("x", 65))), nil
	}))
	_, err := client.Embed(t.Context(), one, mutateAuthorization(testAuthorization(bounded.Descriptor), func(value *document.EmbeddingAuthorization) { value.MaxResponseBytes = 64 }))
	require.ErrorContains(t, err, "response byte")
	require.ErrorIs(t, err, ErrMalformedResponse)
}

func TestEmbedRefusesRedirectsAndHonorsCancellation(t *testing.T) {
	contract := modelInput(t, document.ModelInputContractConfig{Profile: document.ModelInputProfileGTE})
	var redirected atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/elsewhere" {
			redirected.Add(1)
		}
		http.Redirect(response, request, "/elsewhere", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(server.Close)
	profile := testProfile(t, contract)
	profile.Origin = server.URL
	profile.Descriptor = descriptorFor(t, profile)
	client, err := New(profile, nil, server.Client())
	require.NoError(t, err)
	_, err = client.Embed(t.Context(), testInputs(), testAuthorization(profile.Descriptor))
	require.ErrorContains(t, err, "redirect")
	assert.Zero(t, redirected.Load())

	started := make(chan struct{})
	canceledProfile := testProfile(t, contract)
	canceledClient := newTestClient(t, canceledProfile, nil, mediatest.RoundTripFunc(func(request *http.Request) (*http.Response, error) {
		close(started)
		<-request.Context().Done()
		return nil, request.Context().Err()
	}))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, embedErr := canceledClient.Embed(ctx, testInputs(), testAuthorization(canceledProfile.Descriptor))
		done <- embedErr
	}()
	<-started
	cancel()
	err = <-done
	require.ErrorIs(t, err, context.Canceled)
}

func TestEmbedBoundsRequestBodyAndPreservesDescriptorSnapshot(t *testing.T) {
	profile := testProfile(t, modelInput(t, document.ModelInputContractConfig{Profile: document.ModelInputProfileE5}))
	profile.MaxRequestBytes = 128
	profile.Descriptor = descriptorFor(t, profile)
	var requests atomic.Int64
	client := newTestClient(t, profile, nil, mediatest.RoundTripFunc(func(request *http.Request) (*http.Response, error) {
		requests.Add(1)
		return jsonResponse(request, http.StatusOK, singleVectorResponse("synthetic-model", []float32{1, 0, 0})), nil
	}))
	input := []document.EmbeddingInput{{Key: "large", Role: document.EmbeddingRoleDocument, Kind: document.EmbeddingInputRenditionChunk, Text: strings.Repeat("x", 100)}}
	authorization := mutateAuthorization(testAuthorization(profile.Descriptor), func(value *document.EmbeddingAuthorization) { value.MaxInputBytes = 200 })
	_, err := client.Embed(t.Context(), input, authorization)
	require.ErrorIs(t, err, ErrCapacityResponse)
	require.ErrorContains(t, err, "request byte")
	assert.Zero(t, requests.Load())

	descriptor := client.Descriptor()
	descriptor.InputKinds[0] = document.EmbeddingInputOriginalFile
	descriptor.SupportedRequestModes[0] = document.ModelInputModeQuery
	assert.Equal(t, []document.EmbeddingInputKind{document.EmbeddingInputRenditionChunk}, client.Descriptor().InputKinds)
	assert.Equal(t, []document.ModelInputMode{document.ModelInputModeText}, client.Descriptor().SupportedRequestModes)
}

func testProfile(t *testing.T, contract document.ModelInputContract) Profile {
	t.Helper()
	profile := Profile{
		Origin: "http://127.0.0.1:11434", ModelInput: contract, DeploymentEpoch: "epoch-2026-08-26",
		RequestTimeout: time.Second, MaxBatchItems: 8, MaxInputBytes: 4096,
		MaxRequestBytes: 8192, MaxResponseBytes: 16384,
		Descriptor: document.EmbeddingDescriptor{
			ID: ProviderID, ContractVersion: document.EmbeddingProviderContractVersion,
			TrustBoundary: document.EmbeddingTrustOperatorNetwork, Model: "synthetic-model",
			ModelRevision: "epoch-2026-08-26", Dimension: 3, Metric: document.VectorMetricCosine,
			Normalization: document.VectorNormalizationUnitLength, ScalarEncoding: ScalarEncodingFloat32,
			DocumentFormatter: DocumentFormatterV1, QueryFormatter: QueryFormatterV1,
			InputKinds:      []document.EmbeddingInputKind{document.EmbeddingInputRenditionChunk},
			CompatibilityID: contract.CompatibilityID, SupportsTextQuery: true, ModelInput: contract,
			SupportedRequestModes: []document.ModelInputMode{document.ModelInputModeText},
		},
	}
	profile.Descriptor = descriptorFor(t, profile)
	return profile
}

func descriptorFor(t *testing.T, profile Profile) document.EmbeddingDescriptor {
	t.Helper()
	profile.Descriptor.PolicyFingerprint = ""
	profile.Descriptor.Fingerprint = ""
	fingerprint, err := PolicyFingerprint(profile)
	require.NoError(t, err)
	profile.Descriptor.PolicyFingerprint = fingerprint
	descriptor, err := document.NewEmbeddingDescriptor(profile.Descriptor)
	require.NoError(t, err)
	return descriptor
}

func canonicalMutatedDescriptor(t *testing.T, descriptor document.EmbeddingDescriptor, mutate func(*document.EmbeddingDescriptor)) document.EmbeddingDescriptor {
	t.Helper()
	descriptor.Fingerprint = ""
	mutate(&descriptor)
	canonical, err := document.NewEmbeddingDescriptor(descriptor)
	require.NoError(t, err)
	return canonical
}

func modelInput(t *testing.T, config document.ModelInputContractConfig) document.ModelInputContract {
	t.Helper()
	contract, err := document.NewModelInputContract(config)
	require.NoError(t, err)
	return contract
}

func testInputs() []document.EmbeddingInput {
	return []document.EmbeddingInput{
		{Key: "document-1", Role: document.EmbeddingRoleDocument, Kind: document.EmbeddingInputRenditionChunk, Text: "passage"},
		{Key: "query-1", Role: document.EmbeddingRoleQuery, Kind: document.EmbeddingInputQueryText, Text: "question"},
	}
}

func testAuthorization(descriptor document.EmbeddingDescriptor) document.EmbeddingAuthorization {
	return document.EmbeddingAuthorization{ProviderID: descriptor.ID, DescriptorFingerprint: descriptor.Fingerprint,
		PolicyFingerprint: descriptor.PolicyFingerprint, MaxBatchItems: 2, MaxInputBytes: 64, MaxResponseBytes: 4096}
}

func mutateAuthorization(value document.EmbeddingAuthorization, mutate func(*document.EmbeddingAuthorization)) document.EmbeddingAuthorization {
	mutate(&value)
	return value
}

func newTestClient(t *testing.T, profile Profile, secrets SecretResolver, transport http.RoundTripper) *Client {
	t.Helper()
	client, err := New(profile, secrets, &http.Client{Transport: transport})
	require.NoError(t, err)
	return client
}

func staticSuccessTransport() http.RoundTripper {
	return mediatest.RoundTripFunc(func(request *http.Request) (*http.Response, error) {
		return jsonResponse(request, http.StatusOK, successIndexedResponse), nil
	})
}

func jsonResponse(request *http.Request, status int, body []byte) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(string(body))), Request: request}
}

func singleVectorResponse(model string, vector []float32) []byte {
	body, err := json.Marshal(map[string]any{"object": "list", "data": []map[string]any{{"object": "embedding", "embedding": vector, "index": 0}}, "model": model})
	if err != nil {
		panic(err)
	}
	return body
}

func TestNewEnforcesConfiguredEgress(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(singleVectorResponse("synthetic-model", []float32{1, 0, 0}))
	}))
	t.Cleanup(server.Close)
	address, err := netip.ParseAddrPort(strings.TrimPrefix(server.URL, "http://"))
	require.NoError(t, err)
	for _, allowed := range []bool{true, false} {
		profile := testProfile(t, modelInput(t, document.ModelInputContractConfig{Profile: document.ModelInputProfileGTE}))
		cidr := "192.0.2.0/24"
		if allowed {
			cidr = "127.0.0.0/8"
		}
		profile.Origin = server.URL
		profile.EgressPolicy = providerhttp.EgressPolicy{Scheme: "http", Host: address.Addr().String(), Port: address.Port(), AllowedCIDRs: []netip.Prefix{netip.MustParsePrefix(cidr)}, ProxyMode: providerhttp.ProxyDisabled}
		profile.Descriptor = descriptorFor(t, profile)
		before := requests.Load()
		client, err := New(profile, nil, server.Client())
		require.NoError(t, err)
		_, err = client.Embed(t.Context(), testInputs()[:1], testAuthorization(profile.Descriptor))
		if allowed {
			require.NoError(t, err)
			require.Equal(t, before+1, requests.Load())
		} else {
			require.Error(t, err)
			require.Equal(t, before, requests.Load(), "denied destination must receive no request")
		}
	}
}

func TestEmbedClassifiesTruncatedHTTPResponseAsTransient(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "1000")
		_, _ = io.WriteString(w, `{"object":"list"`)
	}))
	t.Cleanup(server.Close)
	profile := testProfile(t, modelInput(t, document.ModelInputContractConfig{Profile: document.ModelInputProfileNomic}))
	profile.Origin = server.URL
	profile.Descriptor = descriptorFor(t, profile)
	client, err := New(profile, nil, server.Client())
	require.NoError(t, err)
	_, err = client.Embed(t.Context(), testInputs()[:1], testAuthorization(profile.Descriptor))
	require.ErrorIs(t, err, ErrTransientResponse)
	require.NotErrorIs(t, err, ErrMalformedResponse)
}

func TestSharedTextTransportPreservesPreparedBytesAndDoesNotRetry(t *testing.T) {
	for _, family := range []document.ModelInputProfile{document.ModelInputProfileNomic, document.ModelInputProfileE5,
		document.ModelInputProfileBGEM3, document.ModelInputProfileGTE, document.ModelInputProfileQwen3} {
		t.Run(string(family), func(t *testing.T) {
			contract := modelInput(t, document.ModelInputContractConfig{Profile: family})
			var calls atomic.Int64
			var reject atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				assert.Equal(t, "/v1/embeddings", r.URL.Path)
				var request capturedRequest
				if !assert.NoError(t, json.UnmarshalRead(r.Body, &request, json.RejectUnknownMembers(true))) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				assert.Equal(t, []string{contract.EncodeDocument(" café\n文 "), contract.EncodeQuery(" question\t")}, request.Input)
				if reject.Load() {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(successIndexedResponse)
			}))
			t.Cleanup(server.Close)
			profile := testProfile(t, contract)
			profile.Origin = server.URL
			profile.Descriptor = descriptorFor(t, profile)
			client, err := New(profile, nil, server.Client())
			require.NoError(t, err)
			inputs := testInputs()
			inputs[0].Text, inputs[1].Text = " café\n文 ", " question\t"
			result, err := client.Embed(t.Context(), inputs, testAuthorization(profile.Descriptor))
			require.NoError(t, err)
			assert.Equal(t, int64(1), calls.Load())
			assert.Equal(t, []float32{1, 0, 0}, result.Vectors[0].Values)
			assert.Equal(t, []float32{0, 1, 0}, result.Vectors[1].Values)
			reject.Store(true)
			_, err = client.Embed(t.Context(), inputs, testAuthorization(profile.Descriptor))
			require.ErrorIs(t, err, ErrTransientResponse)
			delay, set := RetryAfter(err)
			assert.True(t, set)
			assert.Zero(t, delay)
			assert.Equal(t, int64(2), calls.Load(), "retry remains owned by the worker")
		})
	}
}

func TestSharedTransportKeepsPreMigrationFingerprints(t *testing.T) {
	for _, test := range []struct {
		family             document.ModelInputProfile
		descriptor, policy string
	}{
		{document.ModelInputProfileNomic, "a065b6e6b328e956e69ab52739820f6b3466d8e7eb4f20a5ea7dbf69f111ad5e", "8c5ca6d380549ccb86894384cd006d136481968ea3b84a5a762d3054c1d46848"},
		{document.ModelInputProfileE5, "3a3903c8d5630c5ea7d7111722f4165b59f455e40c1c4818706494c56562935e", "e9787bf380645aebd2b93c9275b01fc8fd41643c542ee2631c3c4138733aec6e"},
		{document.ModelInputProfileBGEM3, "9e2517205e926d6971d5af691ff7f0aa90da61a90e40cab1be56a0d62d9d474c", "d2e813bbedab28109cb3457a05cd3160fcc86581a38f8e6ecf930e264a6cae33"},
		{document.ModelInputProfileGTE, "6171f1fe940bf6fae56b56a74e75528fac74dc1d3164aa0d9aed4ada97129b10", "b26614bac64226207295fdc69fb92f04f7f3a1888d0c749998aaedfc7cc2bdb0"},
		{document.ModelInputProfileQwen3, "1af9dfe7d7e8af2840d88aa09978ea16a9e3452814552eab18300c16fcf357b9", "43cb3106eef26a9b86d0d7ba5d5c38782775894fab077671bfc89a35977dec73"},
	} {
		profile := testProfile(t, modelInput(t, document.ModelInputContractConfig{Profile: test.family}))
		assert.Equal(t, test.descriptor, profile.Descriptor.Fingerprint)
		assert.Equal(t, test.policy, profile.Descriptor.PolicyFingerprint)
	}
}

func TestSharedAdmissionRejectsBeforeTransport(t *testing.T) {
	var calls atomic.Int64
	transport := mediatest.RoundTripFunc(func(request *http.Request) (*http.Response, error) {
		calls.Add(1)
		return jsonResponse(request, http.StatusOK, successIndexedResponse), nil
	})
	profile := testProfile(t, modelInput(t, document.ModelInputContractConfig{Profile: document.ModelInputProfileBGEM3}))
	profile.Origin = "http://192.0.2.1:8080"
	profile.Descriptor = descriptorFor(t, profile)
	_, err := New(profile, nil, &http.Client{Transport: transport})
	require.Error(t, err)
	assert.Zero(t, calls.Load())

	profile.Origin = "http://127.0.0.1:11434"
	profile.Descriptor = descriptorFor(t, profile)
	client := newTestClient(t, profile, nil, transport)
	for _, text := range []string{" \t\n", "\u200b"} {
		inputs := testInputs()
		inputs[0].Text = text
		_, err = client.Embed(t.Context(), inputs, testAuthorization(profile.Descriptor))
		require.ErrorIs(t, err, ErrPermanentResponse)
		require.NotErrorIs(t, err, ErrMalformedResponse)
	}
	assert.Zero(t, calls.Load())
}

func TestEmbeddingEndpoint(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, origin, want string
		api                embedconfig.API
	}{
		{"openai", "http://127.0.0.1:11434", "http://127.0.0.1:11434/v1", ""},
		{"kit", "http://127.0.0.1:11434/api/v1/servers/example", "http://127.0.0.1:11434/api/v1/servers/example", embedconfig.APIKit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			profile := testProfile(t, modelInput(t, document.ModelInputContractConfig{Profile: document.ModelInputProfileNomic}))
			profile.API, profile.Origin = tc.api, tc.origin
			profile.Descriptor = descriptorFor(t, profile)
			client := newTestClient(t, profile, nil, staticSuccessTransport())
			require.Equal(t, tc.want, client.EmbeddingEndpoint(t.Context()))
		})
	}
}

func TestManagedEmbeddingEndpointUnavailable(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	client := &Client{profile: Profile{ManagedService: "kit-embed", SelectionMode: "local"}}
	require.Empty(t, client.EmbeddingEndpoint(t.Context()))
	_, err := os.Stat(filepath.Join(home, ".kenn"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestManagedEmbeddingEndpointDiscovery(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir := filepath.Join(home, ".kenn", "embeddings")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	client := &Client{profile: Profile{ManagedService: embedlocal.Service, SelectionMode: "local"}}
	require.Empty(t, client.EmbeddingEndpoint(t.Context()))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{Service: embedlocal.Service, Version: embedlocal.Version}))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	endpoint, err := daemon.ParseEndpoint(server.URL, daemon.ParseEndpointOptions{TCPPolicy: daemon.RequireLoopback})
	require.NoError(t, err)
	_, err = (daemon.RuntimeStore{Dir: dir, Prefix: embedlocal.Service}).Write(daemon.NewRuntimeRecord(embedlocal.Service, embedlocal.Version, endpoint))
	require.NoError(t, err)
	require.Equal(t, server.URL+"/v1", client.EmbeddingEndpoint(t.Context()))
	server.Close()
	require.Empty(t, client.EmbeddingEndpoint(t.Context()))
}

func TestManagedServiceMovesPortsWithoutChangingVectors(t *testing.T) {
	t.Parallel()
	var firstCalls, secondCalls atomic.Int64
	handler := func(calls *atomic.Int64) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			assert.Equal(t, "/v1/embeddings", r.URL.Path)
			assert.Empty(t, r.Header.Get("Authorization"))
			var body capturedRequest
			assert.NoError(t, json.UnmarshalRead(r.Body, &body))
			assert.Equal(t, []string{"search_document: passage", "search_query: question"}, body.Input)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(successIndexedResponse)
		})
	}
	first := httptest.NewServer(handler(&firstCalls))
	defer first.Close()
	second := httptest.NewServer(handler(&secondCalls))
	defer second.Close()
	origin := first.URL
	p := testProfile(t, modelInput(t, document.ModelInputContractConfig{Profile: document.ModelInputProfileNomic}))
	explicit := newTestClient(t, p, nil, staticSuccessTransport())
	oldIdentity, err := explicit.VectorIdentity()
	require.NoError(t, err)
	p.Origin, p.ManagedService, p.SelectionMode = "", "kit-embed", "local"
	p.ResolveOrigin = func(context.Context) (string, error) { return origin, nil }
	p.Descriptor = descriptorFor(t, p)
	client, err := New(p, nil, &http.Client{})
	require.NoError(t, err)
	for _, endpoint := range []string{first.URL, second.URL} {
		origin = endpoint
		_, err := document.ExecuteEmbedding(t.Context(), client, testInputs(), testAuthorization(p.Descriptor))
		require.NoError(t, err)
	}
	require.Equal(t, int64(1), firstCalls.Load())
	require.Equal(t, int64(1), secondCalls.Load())
	identity, err := client.VectorIdentity()
	require.NoError(t, err)
	assert.Equal(t, oldIdentity, identity)
}

func TestManagedServiceRejectsInvalidBinding(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		service, mode string
		resolver      bool
	}{
		{"unknown", "local", true}, {"kit-embed", "invalid", true}, {"kit-embed", "local", false},
	} {
		t.Run(tc.service+tc.mode, func(t *testing.T) {
			p := testProfile(t, modelInput(t, document.ModelInputContractConfig{Profile: document.ModelInputProfileNomic}))
			p.ManagedService, p.SelectionMode = tc.service, tc.mode
			if tc.resolver {
				p.ResolveOrigin = func(context.Context) (string, error) { return "http://127.0.0.1:1234", nil }
			}
			_, err := New(p, nil, nil)
			require.ErrorContains(t, err, "managed embeddings require")
		})
	}
}

func TestManagedServiceOriginFailureIsTransientAndCanRetry(t *testing.T) {
	t.Parallel()
	failure := errors.New("synthetic server startup failure")
	p := testProfile(t, modelInput(t, document.ModelInputContractConfig{Profile: document.ModelInputProfileNomic}))
	p.Origin, p.ManagedService, p.SelectionMode = "", "kit-embed", "local"
	attempts := 0
	p.ResolveOrigin = func(context.Context) (string, error) {
		attempts++
		if attempts == 1 {
			return "", failure
		}
		return "http://127.0.0.1:1234", nil
	}
	p.Descriptor = descriptorFor(t, p)
	client, err := New(p, nil, &http.Client{Transport: staticSuccessTransport()})
	require.NoError(t, err)
	_, err = document.ExecuteEmbedding(t.Context(), client, testInputs(), testAuthorization(p.Descriptor))
	require.ErrorIs(t, err, ErrTransientResponse)
	require.ErrorIs(t, err, failure)
	_, err = document.ExecuteEmbedding(t.Context(), client, testInputs(), testAuthorization(p.Descriptor))
	require.NoError(t, err)
}

// roundTripFunc is the shared fake under the name kit_test.go uses.
type roundTripFunc = mediatest.RoundTripFunc
