package processing

import (
	"bytes"
	"context"
	"errors"
	"strconv"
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

func TestLocalTextServerProbesMovedBinding(t *testing.T) {
	t.Parallel()
	descriptor := embeddingWorkerDescriptor(t)
	descriptor.ID, descriptor.Model, descriptor.Fingerprint = openaicompat.ProviderID, "model", ""
	descriptor, err := document.NewEmbeddingDescriptor(descriptor)
	require.NoError(t, err)
	retainedDescriptor := descriptor
	retainedDescriptor.ModelRevision, retainedDescriptor.Fingerprint = "retained", ""
	retainedDescriptor, err = document.NewEmbeddingDescriptor(retainedDescriptor)
	require.NoError(t, err)
	var movedCalls, retainedCalls atomic.Int64
	moved := localTextEmbeddingProvider{descriptor: descriptor, embed: func(context.Context) error {
		movedCalls.Add(1)
		return errors.New("synthetic target unavailable")
	}}
	retained := localTextEmbeddingProvider{descriptor: retainedDescriptor, embed: func(context.Context) error {
		retainedCalls.Add(1)
		return nil
	}}
	fixture, original := newLocalTextBackfillFixture(t, newWorkerProvider(t), moved)
	version, err := fixture.catalog.ContentVersionByID(t.Context(), fixture.versionID)
	require.NoError(t, err)
	node, err := fixture.catalog.NodeByID(t.Context(), version.NodeID)
	require.NoError(t, err)
	_, _, err = fixture.catalog.Trash(t.Context(), node.ID, node.Revision)
	require.NoError(t, err)
	target := LocalTextTarget{Server: "auto", EmbeddingServer: "http://server.example/v1", EmbeddingModel: "model", EmbeddingDimensions: 2}
	saved := false
	var consent []store.ProviderOperationAuthorizationRequest
	setup := &LocalTextSetup{Service: original.Service, Selected: "pdf"}
	setup.CandidateTarget = func(_ LocalTextTarget, name string) (*Service, []string, error) {
		profile := original.Service.profiles[name]
		portable := profile.portable
		portable.Embeddings = append(portable.Embeddings[:0:0], portable.Embeddings...)
		portable.Embeddings[0].AuthorizationFingerprint = store.LengthPrefixedSHA256(target.EmbeddingServer, target.EmbeddingModel, strconv.Itoa(target.EmbeddingDimensions))
		media := portable.Embeddings[0]
		media.Name, media.InputKind = "aaa-media", document.EmbeddingInputOriginalFile
		media.Descriptor.Fingerprint = retainedDescriptor.Fingerprint
		media.AuthorizationFingerprint = workerHash("retained-auth")
		media.Chunk, media.MaxInputTokens = nil, 0
		portable.Embeddings = append(portable.Embeddings, media)
		service, err := NewService(t.Context(), ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{name: {Profile: portable, RenditionProvider: profile.provider, EmbeddingProviders: map[string]document.EmbeddingProvider{"chunk": moved, "aaa-media": retained}, Tokenizers: profile.tokenizers}}})
		if err == nil {
			consent = service.profileConsentRequests(service.profiles[name])
		}
		return service, nil, err
	}
	setup.SaveTarget = func([]string, LocalTextTarget) error { saved = true; return nil }
	plan, err := setup.PlanTarget(t.Context(), target)
	require.NoError(t, err)
	require.Contains(t, plan.VectorEffect, "0 documents")
	_, err = setup.ApplyTarget(t.Context(), target, plan.Fingerprint)
	require.ErrorIs(t, err, ErrEmbeddingRuntimeUnavailable)
	require.EqualValues(t, 1, movedCalls.Load())
	require.Zero(t, retainedCalls.Load())
	require.False(t, saved)
	for _, request := range consent {
		_, err = fixture.catalog.AuthorizeProviderOperation(t.Context(), request)
		require.ErrorIs(t, err, store.ErrProcessingConsentRequired)
	}
}

func TestLocalTextServerRejectsRebuildFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		failure   error
		rendition bool
		probe     bool
		expected  string
	}{
		{"rendition", nil, true, false, ""},
		{"malformed", document.ErrEmbeddingInvalidResult, false, false, string(store.EmbeddingFailureInvalidResponse)},
		{"rejected", errors.New("synthetic document rejection"), false, false, string(store.EmbeddingFailureInputRejected)},
		{"probe", errors.New("synthetic probe failure"), false, true, ""},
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
					if calls.Add(1) > 1 || tc.probe {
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
				var consent []store.ProviderOperationAuthorizationRequest
				setup.CandidateTarget = func(target LocalTextTarget, name string) (*Service, []string, error) {
					profile := source.profiles["pdf"]
					portable := profile.portable
					portable.Embeddings = append(portable.Embeddings[:0:0], portable.Embeddings...)
					portable.Embeddings[0].AuthorizationFingerprint = store.LengthPrefixedSHA256(target.EmbeddingServer, target.EmbeddingModel, strconv.Itoa(target.EmbeddingDimensions))
					service, err := NewService(t.Context(), ServiceConfig{Catalog: fixture.catalog, Blobs: fixture.blobs, Gate: newWorkerTestGate(), SpoolDirectory: t.TempDir(), Profiles: map[string]ProfileConfig{name: {Profile: portable, RenditionProvider: profile.provider, EmbeddingProviders: profile.embedders, Tokenizers: profile.tokenizers, EmbeddingClassifiers: map[string]func(error) (EmbeddingProviderFailure, time.Duration){"chunk": func(error) (EmbeddingProviderFailure, time.Duration) { return EmbeddingProviderPermanent, 0 }}}}})
					if err == nil {
						consent = service.profileConsentRequests(service.profiles[name])
					}
					return service, nil, err
				}
				setup.SaveTarget = func([]string, LocalTextTarget) error { saved = true; return nil }
				target := LocalTextTarget{Server: "auto", EmbeddingServer: "http://server.example/v1", EmbeddingModel: "model", EmbeddingDimensions: 2}
				plan, err := setup.PlanTarget(t.Context(), target)
				require.NoError(t, err)
				if tc.probe {
					for _, request := range consent {
						_, err = fixture.catalog.AuthorizeProviderOperation(t.Context(), request)
						require.ErrorIs(t, err, store.ErrProcessingConsentRequired)
					}
				}
				_, err = setup.ApplyTarget(t.Context(), target, plan.Fingerprint)
				if tc.probe {
					require.ErrorIs(t, err, ErrEmbeddingRuntimeUnavailable)
					require.NotErrorIs(t, err, ErrConsentSaved)
					for _, request := range consent {
						_, consentErr := fixture.catalog.AuthorizeProviderOperation(t.Context(), request)
						require.ErrorIs(t, consentErr, store.ErrProcessingConsentRequired)
					}
				} else if tc.rendition {
					require.ErrorIs(t, err, ErrRenditionFailed)
				} else {
					require.ErrorContains(t, err, tc.expected)
					require.Greater(t, calls.Load(), int64(1))
				}
				if !tc.probe {
					require.ErrorIs(t, err, ErrConsentSaved)
				}
				require.False(t, saved)
			})
		})
	}
}

func TestLocalTextBackfillSharesAuthorizationHold(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var calls int
		provider := localTextEmbeddingProvider{descriptor: embeddingWorkerDescriptor(t), embed: func(context.Context) error {
			calls++
			return errors.New("synthetic authorization failure")
		}}
		fixture, setup := newLocalTextBackfillFixture(t, newWorkerProvider(t), provider)
		profile := setup.Service.profiles["pdf"]
		profile.embeddingRuntimes["chunk"].classify = func(error) (EmbeddingProviderFailure, time.Duration) { return EmbeddingProviderAuthorization, 0 }
		now := time.Now().UTC()
		setup.Service.clock = func() time.Time { return now }
		written, err := fixture.blobs.WriteDetailedContext(t.Context(), bytes.NewReader(mediatest.PDF()))
		require.NoError(t, err)
		for _, name := range []string{"one.pdf", "two.pdf"} {
			_, err = fixture.catalog.CreateFile(t.Context(), fixture.catalog.RootID(), name, written.Hash, written.Size, "application/pdf", processingBlobPhysical(t, written))
			require.NoError(t, err)
		}
		items, err := setup.targets(t.Context(), "", 50)
		require.NoError(t, err)
		require.Len(t, items, 3)
		selector := Selector{Profile: "pdf", NodeID: items[0].NodeID, ContentVersionID: items[0].ContentVersionID}
		plan, err := setup.Service.Plan(t.Context(), selector)
		require.NoError(t, err)
		_, _ = setup.Service.Start(t.Context(), StartRequest{Selector: selector, PlanFingerprint: plan.Fingerprint, Consent: true})
		_ = setup.process(t.Context(), items[1])
		require.Equal(t, 1, calls)
		now = now.Add(59 * time.Minute)
		_ = setup.process(t.Context(), items[0])
		require.Equal(t, 1, calls)
		now = now.Add(time.Minute)
		_ = setup.process(t.Context(), items[0])
		require.Equal(t, 2, calls)
	})
}
