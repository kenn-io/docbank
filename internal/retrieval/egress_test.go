package retrieval

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
)

func TestProviderStagesHoldConsentThroughExecution(t *testing.T) {
	t.Parallel()
	for _, stage := range []ProviderStage{ProviderStageExpansion, ProviderStageReranking} {
		for _, outcome := range []string{"success", "failure", "canceled", "revoked", "revoked with fallback"} {
			t.Run(string(stage)+"/"+outcome, func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					catalog, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "consent.db"))
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, catalog.Close()) })
					request := processingstore.ProviderOperationAuthorizationRequest{
						Principal: "search-user", Scope: "search", ProfileFingerprint: strings.Repeat("b", 64),
						DisclosureFingerprint: strings.Repeat("c", 64), InputClasses: []string{"query_text"},
					}
					if stage == ProviderStageReranking {
						request.InputClasses = []string{"query_text_and_excerpt"}
					}
					_, err = catalog.GrantConsent(t.Context(), processingstore.ProcessingConsentGrantRequest{
						Principal: request.Principal, Scope: request.Scope, ProfileFingerprint: request.ProfileFingerprint,
						DisclosureFingerprint: request.DisclosureFingerprint, InputClasses: request.InputClasses,
					})
					require.NoError(t, err)
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					authorized, proceed := make(chan struct{}), make(chan struct{})
					started, finish := make(chan struct{}), make(chan struct{})
					authorizer := &consentStageAuthorizer{catalog: catalog, request: request,
						afterAuthorize: func() {
							close(authorized)
							select {
							case <-proceed:
							case <-ctx.Done():
							}
						}}
					provider := &blockingStageProvider{started: started, finish: finish}
					if outcome == "failure" {
						provider.err = errors.New("provider failed")
					}
					policy := ProviderFailureFailClosed
					if outcome == "revoked with fallback" {
						policy = ProviderFailureDegrade
					}
					config := SearcherConfig{Backend: &stageBackend{}, Owner: "search-test", LeaseDuration: time.Minute}
					if stage == ProviderStageExpansion {
						config.Expansion = ExpansionConfig{Enabled: true, Profile: ExpansionProfile{ID: "expansion", MaxVariants: 1},
							Provider: provider, Authorizer: authorizer, Deadline: time.Second, FailurePolicy: policy}
					} else {
						config.Reranking = RerankingConfig{Enabled: true, Profile: RerankingProfile{ID: "reranking", MaxCandidates: 1},
							Provider: provider, Authorizer: authorizer, Deadline: time.Second, FailurePolicy: policy}
					}
					searcher := mustSearcher(t, config)
					done := make(chan error, 1)
					var report Report
					go func() {
						var searchErr error
						report, searchErr = searcher.Search(ctx, Query{Text: "needle", Mode: ModeLexical})
						done <- searchErr
					}()
					<-authorized
					close(proceed)
					<-started
					_, err = catalog.RevokeConsent(t.Context(), processingstore.ProcessingConsentRevocationRequest{
						Principal: request.Principal, Scope: "unrelated",
					})
					require.NoError(t, err)
					synctest.Wait()
					require.Empty(t, done, "unrelated withdrawal interrupted the search")
					if outcome == "canceled" {
						cancel()
					} else if outcome != "revoked" && outcome != "revoked with fallback" {
						close(finish)
					}
					synctest.Wait()
					revoked := make(chan error, 1)
					go func() {
						_, err := catalog.RevokeConsent(t.Context(), processingstore.ProcessingConsentRevocationRequest{Principal: request.Principal, Scope: request.Scope})
						revoked <- err
					}()
					synctest.Wait()
					if len(done) == 0 {
						cancel()
						t.Error("withdrawal did not interrupt the provider")
					}
					searchErr := <-done
					switch outcome {
					case "success":
						require.NoError(t, searchErr)
					case "revoked with fallback":
						require.NoError(t, searchErr)
						require.Len(t, report.Receipts, 1)
						require.Equal(t, ProviderOutcomeAuthorizationDenied, report.Receipts[0].Outcome)
					case "canceled":
						require.ErrorIs(t, searchErr, context.Canceled)
					case "failure", "revoked":
						require.Error(t, searchErr)
					}
					require.NoError(t, <-revoked)
					authorizer.afterAuthorize = nil
					next, err := searcher.Search(t.Context(), Query{Text: "needle", Mode: ModeLexical})
					if outcome == "revoked with fallback" {
						require.NoError(t, err)
						require.Len(t, next.Receipts, 1)
						require.Equal(t, ProviderOutcomeAuthorizationDenied, next.Receipts[0].Outcome)
					} else {
						require.Error(t, err, "revoked consent must reject the next provider call")
					}
				})
			})
		}
	}
}

type consentStageAuthorizer struct {
	catalog        *store.Store
	request        processingstore.ProviderOperationAuthorizationRequest
	afterAuthorize func()
}

func (authorizer *consentStageAuthorizer) AuthorizeExpansion(ctx context.Context, _ ProviderOperation) (ProviderEgressLease, error) {
	_, fence, err := authorizer.catalog.BeginProviderEgress(ctx, authorizer.request)
	if err == nil && authorizer.afterAuthorize != nil {
		authorizer.afterAuthorize()
	}
	if err != nil {
		return nil, err
	}
	return fence, nil
}

func (authorizer *consentStageAuthorizer) AuthorizeReranking(ctx context.Context, operation ProviderOperation) (ProviderEgressLease, error) {
	return authorizer.AuthorizeExpansion(ctx, operation)
}

type blockingStageProvider struct {
	started, finish chan struct{}
	err             error
}

func (provider *blockingStageProvider) Expand(ctx context.Context, _ ExpansionRequest) ([]string, error) {
	close(provider.started)
	select {
	case <-provider.finish:
		return nil, provider.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (provider *blockingStageProvider) Rerank(ctx context.Context, request RerankingRequest) ([]RerankScore, error) {
	close(provider.started)
	select {
	case <-provider.finish:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if provider.err != nil {
		return nil, provider.err
	}
	return []RerankScore{{Document: request.Candidates[0].Document, Score: 1}}, nil
}
