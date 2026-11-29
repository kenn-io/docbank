package processing

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/document/openaicompat"
	"go.kenn.io/docbank/internal/store"
)

func TestLocalTextMoveWithPendingProviderFailure(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var failing atomic.Bool
		var attempts atomic.Int64
		provider := &localTextEmbeddingProvider{descriptor: embeddingWorkerDescriptor(t), embed: func(context.Context) error {
			if failing.Load() {
				attempts.Add(1)
				return errors.New("synthetic pending-document provider outage")
			}
			return nil
		}}
		fixture, original := newLocalTextBackfillFixture(t, newWorkerProvider(t), provider)
		source := original.Service
		written, err := fixture.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(mediatest.PDF()))
		require.NoError(t, err)
		indexed, err := fixture.catalog.CreateFile(t.Context(), fixture.catalog.RootID(), "indexed.pdf", written.Hash, written.Size, "application/pdf", processingBlobPhysical(t, written))
		require.NoError(t, err)
		selector := Selector{Profile: "pdf", NodeID: indexed.ID, ContentVersionID: indexed.CurrentVersionID}
		plan, err := source.Plan(t.Context(), selector)
		require.NoError(t, err)
		_, err = source.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
		require.NoError(t, err)
		request := SearchRequest{Profile: "pdf", Query: "synthetic", Mode: "semantic", Limit: 10, AllLive: &store.SearchOptions{}}
		before, err := source.Search(t.Context(), request)
		require.NoError(t, err)
		require.Len(t, before.Results, 1)
		saved := "previous-profile"
		setup := newLocalTextMoveSetup(t, source, &saved)
		move, err := setup.Plan(t.Context(), "local")
		require.NoError(t, err)
		require.Contains(t, move.VectorEffect, "processes 2 documents before setup returns")
		_, err = fixture.catalog.CreateFile(t.Context(), fixture.catalog.RootID(), "pending.pdf", written.Hash, written.Size, "application/pdf", processingBlobPhysical(t, written))
		require.NoError(t, err)
		failing.Store(true)
		_, err = setup.Apply(t.Context(), "local", move.Fingerprint)
		require.ErrorIs(t, err, ErrConsentSaved)
		require.ErrorContains(t, err, string(store.EmbeddingFailureProviderUnavailable))
		require.Equal(t, "previous-profile", saved)
		require.Positive(t, attempts.Load())
		failing.Store(false)
		after, err := source.Search(t.Context(), request)
		require.NoError(t, err)
		require.Len(t, after.Results, 1)
		require.Equal(t, before.Results[0].Document, after.Results[0].Document)
	})
}

func TestLocalTextServerRejectsRebuildFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		failure   error
		rendition bool
		expected  string
	}{
		{"rendition", nil, true, ""},
		{"malformed", document.ErrEmbeddingInvalidResult, false, string(store.EmbeddingFailureInvalidResponse)},
		{"rejected", errors.New("synthetic document rejection"), false, string(store.EmbeddingFailureInputRejected)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				renderer := newWorkerProvider(t)
				if tc.rendition {
					renderer.renderErr = workerProviderError(t, document.RenditionErrorAuthentication)
				}
				descriptor := embeddingWorkerDescriptor(t)
				descriptor.ID, descriptor.Model, descriptor.Fingerprint = openaicompat.ProviderID, "model", ""
				descriptor, err := document.NewEmbeddingDescriptor(descriptor)
				require.NoError(t, err)
				var calls atomic.Int64
				provider := localTextEmbeddingProvider{descriptor: descriptor, embed: func(context.Context) error {
					if calls.Add(1) > 1 {
						return tc.failure
					}
					return nil
				}}
				fixture, original := newLocalTextBackfillFixture(t, renderer, provider)
				written, err := fixture.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(mediatest.PDF()))
				require.NoError(t, err)
				version, err := fixture.catalog.ContentVersionByID(t.Context(), fixture.versionID)
				require.NoError(t, err)
				node, err := fixture.catalog.NodeByID(t.Context(), version.NodeID)
				require.NoError(t, err)
				_, _, err = fixture.catalog.ReplaceContent(t.Context(), node.ID, node.Revision, written.Hash, written.Size, "application/pdf", processingBlobPhysical(t, written))
				require.NoError(t, err)
				source := original.Service
				saved := false
				setup := &LocalTextSetup{Service: source, Selected: "pdf"}
				setup.CandidateTarget = func(_ LocalTextTarget, name string) (*Service, []string, error) {
					profile := source.profiles["pdf"]
					service, err := NewService(t.Context(), ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{name: {Profile: profile.portable, RenditionProvider: profile.provider, EmbeddingProviders: profile.embedders, Tokenizers: profile.tokenizers, EmbeddingClassifiers: map[string]func(error) (EmbeddingProviderFailure, time.Duration){"chunk": func(error) (EmbeddingProviderFailure, time.Duration) { return EmbeddingProviderPermanent, 0 }}}}})
					return service, nil, err
				}
				setup.SaveTarget = func([]string, LocalTextTarget) error { saved = true; return nil }
				target := LocalTextTarget{Server: "auto", EmbeddingServer: "http://server.example/v1", EmbeddingModel: "model", EmbeddingDimensions: 2}
				plan, err := setup.PlanTarget(t.Context(), target)
				require.NoError(t, err)
				_, err = setup.ApplyTarget(t.Context(), target, plan.Fingerprint)
				if tc.rendition {
					require.ErrorIs(t, err, ErrRenditionFailed)
				} else {
					require.ErrorContains(t, err, tc.expected)
					require.Greater(t, calls.Load(), int64(1))
				}
				require.ErrorIs(t, err, ErrConsentSaved)
				require.False(t, saved)
			})
		})
	}
}

func TestLocalTextServerProbeFailureLeavesConsentUnchanged(t *testing.T) {
	t.Parallel()
	descriptor := embeddingWorkerDescriptor(t)
	descriptor.ID, descriptor.Model, descriptor.Fingerprint = openaicompat.ProviderID, "model", ""
	descriptor, err := document.NewEmbeddingDescriptor(descriptor)
	require.NoError(t, err)
	provider := localTextEmbeddingProvider{descriptor: descriptor, embed: func(context.Context) error { return errors.New("synthetic probe failure") }}
	fixture, original := newLocalTextBackfillFixture(t, newWorkerProvider(t), provider)
	source := original.Service
	setup := &LocalTextSetup{Service: source, Selected: "pdf"}
	var consent []store.ProviderOperationAuthorizationRequest
	setup.CandidateTarget = func(_ LocalTextTarget, name string) (*Service, []string, error) {
		profile := source.profiles["pdf"]
		portable := profile.portable
		portable.Embeddings = append(portable.Embeddings[:0:0], portable.Embeddings...)
		portable.Embeddings[0].AuthorizationFingerprint = workerHash("candidate-auth")
		service, err := NewService(t.Context(), ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{name: {Profile: portable, RenditionProvider: profile.provider, EmbeddingProviders: profile.embedders, Tokenizers: profile.tokenizers}}})
		if err == nil {
			consent = service.profileConsentRequests(service.profiles[name])
		}
		return service, nil, err
	}
	saved := false
	setup.SaveTarget = func([]string, LocalTextTarget) error { saved = true; return nil }
	target := LocalTextTarget{Server: "auto", EmbeddingServer: "http://server.example/v1", EmbeddingModel: "model", EmbeddingDimensions: 2}
	plan, err := setup.PlanTarget(t.Context(), target)
	require.NoError(t, err)
	for _, request := range consent {
		_, err = fixture.catalog.AuthorizeProviderOperation(t.Context(), request)
		require.ErrorIs(t, err, store.ErrProcessingConsentRequired)
	}
	_, err = setup.ApplyTarget(t.Context(), target, plan.Fingerprint)
	require.ErrorIs(t, err, ErrEmbeddingRuntimeUnavailable)
	require.NotErrorIs(t, err, ErrConsentSaved)
	require.False(t, saved)
	for _, request := range consent {
		_, err = fixture.catalog.AuthorizeProviderOperation(t.Context(), request)
		require.ErrorIs(t, err, store.ErrProcessingConsentRequired)
	}
}
