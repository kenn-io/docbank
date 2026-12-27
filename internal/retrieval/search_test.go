package retrieval

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/vectorindex"
)

func TestSearcherEmbedsQueryOnlyForExplicitSemanticModes(t *testing.T) {
	t.Parallel()
	for _, mode := range []Mode{"", ModeAuto, ModeLexical, ModeSemantic, ModeHybrid} {
		t.Run(string(mode), func(t *testing.T) {
			searcher, backend, provider, descriptor := retrievalSearcherFixture(t, true, 1)
			backend.lexical = []store.ExplainedLexicalCandidate{{
				Node: store.Node{ID: 5, CurrentVersionID: "version-lexical", Name: "notes.pdf"},
				Path: "/notes.pdf", EvidenceKind: "node_name", Excerpt: "notes.pdf",
			}}
			report := mustSearch(t, searcher, Query{Text: "synthetic query", Mode: mode,
				ProcessingProfileFingerprint: strings.Repeat("a", 64), BindingID: "required",
				Authorization: retrievalAuthorization(descriptor)})
			if mode == ModeSemantic || mode == ModeHybrid {
				assert.Equal(t, 1, provider.calls)
				assert.Equal(t, descriptor.ModelInput.EncodeQuery("synthetic query"), provider.rendered)
				assert.Equal(t, mode, report.ActualMode)
			} else {
				assert.Zero(t, provider.calls)
				assert.Empty(t, provider.rendered)
				assert.True(t, backend.acquiredAt.IsZero(), "lexical requests must not acquire semantic authority")
				assert.Equal(t, ModeLexical, report.ActualMode)
				require.Len(t, report.Results, 1)
				assert.Equal(t, "/notes.pdf", report.Results[0].Path)
			}
		})
	}
}

func TestSearcherLexicalModePreservesStoreOrderAndStableEvidence(t *testing.T) {
	t.Parallel()
	backend := &retrievalBackendStub{vaultID: "vault", lexical: []store.ExplainedLexicalCandidate{
		{Node: store.Node{ID: 4, CurrentVersionID: "version-name", Name: "alpha.pdf"},
			Path: "/alpha.pdf", Match: store.SearchMatchName, EvidenceKind: "node_name", Excerpt: "alpha.pdf"},
		{Node: store.Node{ID: 2, CurrentVersionID: "version-content", Name: "notes.pdf"},
			Path: "/notes.pdf", Match: store.SearchMatchContent, EvidenceKind: "rendition_segment",
			BuildID: "build", SegmentID: "segment", Excerpt: "alpha excerpt"},
	}}
	searcher := mustSearcher(t, SearcherConfig{Backend: backend, Owner: "retrieval-test",
		LeaseDuration: time.Minute, Clock: time.Now})
	report := mustSearch(t, searcher, Query{Text: "alpha", Mode: ModeLexical, Limit: 10})
	assert.Equal(t, ModeLexical, report.ActualMode)
	require.Len(t, report.Results, 2)
	assert.Equal(t, int64(4), report.Results[0].Document.NodeID)
	assert.Equal(t, "alpha.pdf", report.Results[0].Excerpt)
	assert.Equal(t, "version-content", report.Results[1].Evidence[0].ContentVersionID)
	assert.Equal(t, "build", report.Results[1].Evidence[0].BuildID)
	assert.Equal(t, "segment", report.Results[1].Evidence[0].SegmentID)
	assert.Equal(t, "alpha excerpt", report.Results[1].Excerpt)
}

func TestSearcherSemanticUsesExactDescriptorAndExhaustsLeasedGeneration(t *testing.T) {
	t.Parallel()
	descriptor, generation := retrievalVectorFixture(t)
	backend := &retrievalBackendStub{vaultID: "vault", index: generation, authority: store.SemanticSearchAuthority{
		VectorSpace: store.EmbeddingVectorSpaceRecord{ID: generation.VectorSpaceID(), Descriptor: descriptor},
		Lease:       retrievalLease(generation, 4),
		InputKind:   document.EmbeddingInputOriginalFile, BindingRequired: true,
		ANNRows: retrievalANNRows(t, generation),
	}, semantic: []store.SemanticSearchCandidate{{VaultID: "vault", NodeID: 8,
		ContentVersionID: "version-semantic", Path: "/semantic.pdf",
		VectorSpaceID: generation.VectorSpaceID(), EmbeddingSetID: "set",
		InputGenerationID: "generation", InputID: "input",
		InputKind: document.EmbeddingInputOriginalFile, Score: 0.9}}}
	provider := &retrievalProvider{descriptor: descriptor, vector: []float32{1, 0}}
	resolver := &retrievalResolver{provider: provider}
	clockCalls := 0
	start := time.Date(2026, 8, 26, 13, 0, 0, 0, time.UTC)
	searcher := mustSearcher(t, SearcherConfig{Backend: backend, Encoders: resolver,
		Owner: "retrieval-test", LeaseDuration: time.Minute, Clock: func() time.Time {
			clockCalls++
			return start.Add(time.Duration(clockCalls) * time.Second)
		}})
	report := mustSearch(t, searcher, Query{Text: "semantic query", Mode: ModeSemantic,
		Limit: 1, ProcessingProfileFingerprint: strings.Repeat("a", 64), BindingID: "required",
		Authorization: retrievalAuthorization(descriptor)})
	assert.Equal(t, descriptor, resolver.requested)
	assert.Equal(t, descriptor.ModelInput.EncodeQuery("semantic query"), provider.rendered)
	assert.Equal(t, backend.authority.Lease.Generation.SourceManifestChecksum, backend.sourceManifest)
	assert.Equal(t, generation.RowCount(), backend.neighborCount)
	assert.True(t, backend.releasedAt.After(backend.acquiredAt))
	assert.Equal(t, ModeSemantic, report.ActualMode)
	require.Len(t, report.Results, 1)
	assert.Empty(t, report.Results[0].Excerpt)
	assert.Equal(t, document.EmbeddingInputOriginalFile, report.Results[0].Evidence[0].InputKind)
	backend.authority.WholeSpace, backend.authority.ANNRows = true, nil
	backend.neighborCount = 0
	mustSearch(t, searcher, Query{Text: "semantic query", Mode: ModeSemantic,
		Limit: 1, ProcessingProfileFingerprint: strings.Repeat("a", 64), BindingID: "required",
		Authorization: retrievalAuthorization(descriptor)})
	assert.Equal(t, generation.RowCount(), backend.neighborCount)
}

func TestSearcherRejectsChangedQueryModelInputBeforeProviderOrIndex(t *testing.T) {
	t.Parallel()
	persisted, generation := retrievalVectorFixture(t)
	changedContract, err := document.NewModelInputContract(document.ModelInputContractConfig{
		Profile: document.ModelInputProfileCustom, CompatibilityID: persisted.CompatibilityID,
		Document: persisted.ModelInput.Document,
		Query:    document.ModelInputEncoder{Mode: document.ModelInputModeText, Template: "changed: {{content}}"},
	})
	require.NoError(t, err)
	changed := persisted
	changed.ModelInput, changed.Fingerprint = changedContract, ""
	changed, err = document.NewEmbeddingDescriptor(changed)
	require.NoError(t, err)
	backend := &retrievalBackendStub{vaultID: "vault", index: generation, authority: store.SemanticSearchAuthority{
		VectorSpace: store.EmbeddingVectorSpaceRecord{ID: generation.VectorSpaceID(), Descriptor: persisted},
		Lease:       retrievalLease(generation, 1),
		ANNRows:     retrievalANNRows(t, generation)}}
	provider := &retrievalProvider{descriptor: changed, vector: []float32{1, 0}}
	searcher := mustSearcher(t, SearcherConfig{Backend: backend,
		Encoders: &retrievalResolver{provider: provider}, Owner: "retrieval-test",
		LeaseDuration: time.Minute, Clock: time.Now})
	_, err = searcher.Search(t.Context(), Query{Text: "query", Mode: ModeSemantic, Limit: 1,
		ProcessingProfileFingerprint: strings.Repeat("a", 64), BindingID: "required",
		Authorization: retrievalAuthorization(persisted)})
	require.ErrorContains(t, err, "does not reproduce")
	assert.Zero(t, provider.calls)
	assert.Zero(t, backend.neighborCount)
}

func TestSearcherHybridUsesRRFWithoutComparingRawScores(t *testing.T) {
	t.Parallel()
	searcher, backend, _, descriptor := retrievalSearcherFixture(t, true, 1)
	backend.lexical = []store.ExplainedLexicalCandidate{{Node: store.Node{ID: 8,
		CurrentVersionID: "version-semantic", Name: "semantic.pdf"}, Path: "/semantic.pdf",
		Match: store.SearchMatchName, EvidenceKind: "node_name", Excerpt: "semantic.pdf"}}
	report := mustSearch(t, searcher, Query{Text: "query", Mode: ModeHybrid, Limit: 3,
		ProcessingProfileFingerprint: strings.Repeat("a", 64), BindingID: "required",
		Authorization: retrievalAuthorization(descriptor)})
	assert.Equal(t, ModeHybrid, report.ActualMode)
	require.Len(t, report.Results, 1)
	assert.Equal(t, 1, report.Results[0].LexicalRank)
	assert.Equal(t, 1, report.Results[0].SemanticRank)
	assert.InDelta(t, 2.0/61.0, report.Results[0].Score, 1e-12)
}

func TestModelNotReadySummaryNamesTheFailedDownloadHost(t *testing.T) {
	t.Parallel()
	failed := &ModelNotReadyError{Cause: fmt.Errorf("download helper: %w", &url.Error{
		Op: "Get", URL: "https://example.test/releases/helper.tar.gz",
		Err: fmt.Errorf("proxyconnect: %w", errors.New("connection refused")),
	})}
	require.Equal(t, "The model download from example.test failed (connection refused)", failed.Summary())
	ping := &ModelNotReadyError{Cause: &url.Error{Op: "Get", URL: "http://127.0.0.1:4567/api/ping", Err: errors.New("connection refused")}}
	require.Equal(t, "connection refused", ping.Summary())
	other := &ModelNotReadyError{Cause: errors.New("disk full")}
	require.Equal(t, "Docbank couldn't download or start the model.", other.Summary())
}

func TestModelFailureFitsSearchReport(t *testing.T) {
	failure := &ModelNotReadyError{Cause: &url.Error{Op: "Get", URL: "https://example.test/model", Err: errors.New(strings.Repeat("界", 500))}}
	note := string(failure.KeywordNote())
	require.LessOrEqual(t, len(note), 1024)
	require.True(t, utf8.ValidString(note))
}

func TestHybridModelFailureRechecksKeywordHits(t *testing.T) {
	searcher, backend, provider, descriptor := retrievalSearcherFixture(t, true, 1)
	backend.lexical = []store.ExplainedLexicalCandidate{{Node: store.Node{ID: 5, CurrentVersionID: "version-lexical", Name: "lexical.pdf"}, Path: "/lexical.pdf", Match: store.SearchMatchName, EvidenceKind: "node_name", Excerpt: "lexical.pdf"}}
	query := Query{Text: "query", Mode: ModeHybrid, Limit: 3, ProcessingProfileFingerprint: strings.Repeat("a", 64), BindingID: "required", Authorization: retrievalAuthorization(descriptor)}
	provider.err = &ModelNotReadyError{Cause: errors.New("model file missing\ndownload failed: offline")}
	provider.onEmbed = func() { backend.lexical = nil }
	report := mustSearch(t, searcher, query)
	require.Equal(t, 1, backend.lexicalCalls)
	require.Len(t, backend.revalidated, 1)
	require.Empty(t, report.Results)
	require.Equal(t, ModeLexical, report.ActualMode)
	require.Equal(t, "The search by meaning model isn't ready. This search used keywords only. Docbank couldn't download or start the model.", string(report.Degradations[0]))
	provider.err = errors.New("other failure")
	_, err := searcher.Search(t.Context(), query)
	require.ErrorIs(t, err, provider.err)
}

func TestSearcherRevalidatesTheNameItMatched(t *testing.T) {
	t.Parallel()
	searcher, backend, _, descriptor := retrievalSearcherFixture(t, true, 1)
	// The store reads names and paths separately, so a rename between the
	// reads pairs the old matched name with the new path.
	backend.lexical = []store.ExplainedLexicalCandidate{{Node: store.Node{ID: 8,
		CurrentVersionID: "version-semantic", Name: "semantic.pdf"}, Path: "/renamed.pdf",
		Match: store.SearchMatchName, EvidenceKind: "node_name", Excerpt: "semantic.pdf"}}
	mustSearch(t, searcher, Query{Text: "semantic", Mode: ModeHybrid, Limit: 3,
		ProcessingProfileFingerprint: strings.Repeat("a", 64), BindingID: "required",
		Authorization: retrievalAuthorization(descriptor)})
	require.Len(t, backend.revalidated, 1)
	require.NotEmpty(t, backend.revalidated[0].Evidence)
	assert.Equal(t, store.SearchEvidenceIdentity{NodeID: 8, ContentVersionID: "version-semantic", Kind: "node_name", NodeName: "semantic.pdf"},
		backend.revalidated[0].Evidence[0])
}

func TestSearcherAppliesIndependentLaneAndResponseLimits(t *testing.T) {
	for _, mode := range []Mode{ModeAuto, ModeLexical, ModeSemantic, ModeHybrid} {
		for _, limit := range []int{1, 10} {
			t.Run(fmt.Sprintf("%s/%d", mode, limit), func(t *testing.T) {
				searcher, backend, _, descriptor := retrievalSearcherFixture(t, true, 1)
				backend.lexical = []store.ExplainedLexicalCandidate{
					{Node: store.Node{ID: 5, CurrentVersionID: "lexical-first"}},
					{Node: store.Node{ID: 6, CurrentVersionID: "lexical-second"}},
				}
				for index := range 2 {
					candidate := backend.semantic[0]
					candidate.NodeID = int64(9 + index)
					candidate.ContentVersionID = fmt.Sprintf("semantic-%d", index)
					backend.semantic = append(backend.semantic, candidate)
				}
				report := mustSearch(t, searcher, Query{Text: "query", Mode: mode, Limit: limit,
					LexicalLimit: 1, VectorLimit: 2, Authorization: retrievalAuthorization(descriptor)})
				want := 1
				if mode == ModeSemantic {
					want = 2
				}
				if mode == ModeHybrid {
					want = 3
				}
				require.Len(t, report.Results, min(limit, want))
				require.True(t, report.Truncated)
				if mode != ModeSemantic {
					require.Equal(t, 1, backend.lexicalLimit)
				}
				if mode == ModeSemantic || mode == ModeHybrid {
					require.Equal(t, 2, backend.vectorLimit)
				}
			})
		}
	}
}

func TestSearcherExplicitSemanticModesReportProviderFailureAndCoverage(t *testing.T) {
	t.Parallel()
	t.Run("provider outage", func(t *testing.T) {
		searcher, backend, provider, descriptor := retrievalSearcherFixture(t, true, 1)
		provider.err = errors.New("synthetic outage")
		backend.lexical = []store.ExplainedLexicalCandidate{{Node: store.Node{ID: 5,
			CurrentVersionID: "version-lexical", Name: "lexical.pdf"}, Path: "/lexical.pdf",
			Match: store.SearchMatchName, EvidenceKind: "node_name", Excerpt: "lexical.pdf"}}
		_, err := searcher.Search(t.Context(), Query{Text: "query", Mode: ModeSemantic, Limit: 3,
			ProcessingProfileFingerprint: strings.Repeat("a", 64), BindingID: "required",
			Authorization: retrievalAuthorization(descriptor)})
		require.ErrorIs(t, err, provider.err)
	})
	t.Run("optional incomplete", func(t *testing.T) {
		searcher, _, provider, descriptor := retrievalSearcherFixture(t, false, 2)
		report := mustSearch(t, searcher, Query{Text: "query", Mode: ModeHybrid, Limit: 3,
			ProcessingProfileFingerprint: strings.Repeat("a", 64), BindingID: "optional",
			Authorization: retrievalAuthorization(descriptor)})
		assert.Equal(t, ModeHybrid, report.ActualMode)
		assert.Equal(t, CoverageIncomplete, report.Coverage.State)
		assert.Equal(t, 1, provider.calls)
	})
}

func TestSearcherSemanticPropagatesLeaseReleaseFailure(t *testing.T) {
	t.Parallel()
	searcher, backend, provider, descriptor := retrievalSearcherFixture(t, true, 1)
	provider.err = errors.New("synthetic provider outage")
	backend.releaseErr = errors.New("synthetic lease release failure")
	backend.lexical = []store.ExplainedLexicalCandidate{{Node: store.Node{ID: 5,
		CurrentVersionID: "version-lexical", Name: "lexical.pdf"}, Path: "/lexical.pdf",
		Match: store.SearchMatchName, EvidenceKind: "node_name", Excerpt: "lexical.pdf"}}

	_, err := searcher.Search(t.Context(), Query{Text: "query", Mode: ModeSemantic, Limit: 3,
		ProcessingProfileFingerprint: strings.Repeat("a", 64), BindingID: "required",
		Authorization: retrievalAuthorization(descriptor)})

	require.ErrorContains(t, err, "lease release failure")
	assert.Zero(t, backend.lexicalCalls, "a lease failure must not be hidden by lexical degradation")
}

func TestSearcherReleasesLeaseAfterCallerCancellation(t *testing.T) {
	t.Parallel()
	searcher, backend, _, descriptor := retrievalSearcherFixture(t, true, 1)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := searcher.Search(ctx, Query{Text: "query", Mode: ModeSemantic, Limit: 3,
		ProcessingProfileFingerprint: strings.Repeat("a", 64), BindingID: "required",
		Authorization: retrievalAuthorization(descriptor)})

	require.ErrorIs(t, err, context.Canceled)
	assert.NoError(t, backend.releaseContextErr)
}

func TestSearcherRejectsLeaseForAnotherGenerationBeforeSearch(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*store.VectorIndexGenerationRecord){
		"generation": func(g *store.VectorIndexGenerationRecord) { g.ID = strings.Repeat("d", 64) },
		"row count":  func(g *store.VectorIndexGenerationRecord) { g.RowCount++ },
	} {
		t.Run(name, func(t *testing.T) {
			searcher, backend, _, descriptor := retrievalSearcherFixture(t, true, 1)
			change(&backend.authority.Lease.Generation)

			_, err := searcher.Search(t.Context(), Query{Text: "query", Mode: ModeSemantic, Limit: 3,
				ProcessingProfileFingerprint: strings.Repeat("a", 64), BindingID: "required",
				Authorization: retrievalAuthorization(descriptor)})

			require.ErrorContains(t, err, "leased vector generation is incompatible")
			assert.Zero(t, backend.neighborCount)
			assert.Empty(t, backend.index.searchLimits)
		})
	}
}

func TestSearcherSemanticReportsAbsentAuthority(t *testing.T) {
	t.Parallel()
	searcher, backend, _, descriptor := retrievalSearcherFixture(t, true, 1)
	backend.acquireErr = store.ErrNotFound
	backend.lexical = []store.ExplainedLexicalCandidate{{Node: store.Node{ID: 5,
		CurrentVersionID: "version-lexical", Name: "lexical.pdf"}, Path: "/lexical.pdf",
		Match: store.SearchMatchName, EvidenceKind: "node_name", Excerpt: "lexical.pdf"}}

	_, err := searcher.Search(t.Context(), Query{Text: "query", Mode: ModeSemantic, Limit: 3,
		ProcessingProfileFingerprint: strings.Repeat("a", 64), BindingID: "required",
		Authorization: retrievalAuthorization(descriptor)})

	require.ErrorIs(t, err, store.ErrNotFound)
	assert.Zero(t, backend.lexicalCalls)
}

func retrievalSearcherFixture(t *testing.T, required bool, scoped int) (
	*Searcher, *retrievalBackendStub, *retrievalProvider, document.EmbeddingDescriptor,
) {
	t.Helper()
	descriptor, generation := retrievalVectorFixture(t)
	backend := &retrievalBackendStub{vaultID: "vault", index: generation, authority: store.SemanticSearchAuthority{
		VectorSpace:     store.EmbeddingVectorSpaceRecord{ID: generation.VectorSpaceID(), Descriptor: descriptor},
		Lease:           retrievalLease(generation, 1),
		BindingRequired: required,
		ANNRows:         retrievalANNRows(t, generation),
	}, revalidationCoverage: &store.SearchCoverageSnapshot{ScopedDocuments: scoped, CompleteDocuments: 1},
		semantic: []store.SemanticSearchCandidate{{VaultID: "vault", NodeID: 8,
			ContentVersionID: "version-semantic", Path: "/semantic.pdf",
			VectorSpaceID: generation.VectorSpaceID(), EmbeddingSetID: "set",
			InputGenerationID: "generation", InputID: "input",
			InputKind: document.EmbeddingInputOriginalFile, Score: 999}}}
	provider := &retrievalProvider{descriptor: descriptor, vector: []float32{1, 0}}
	searcher := mustSearcher(t, SearcherConfig{Backend: backend,
		Encoders: &retrievalResolver{provider: provider}, Owner: "retrieval-test",
		LeaseDuration: time.Minute, Clock: time.Now})
	return searcher, backend, provider, descriptor
}

func TestSearcherRejectsMissingSourceFenceBeforeEmbedding(t *testing.T) {
	searcher, backend, provider, descriptor := retrievalSearcherFixture(t, true, 1)
	backend.authority.ANNRows = nil
	_, err := searcher.Search(t.Context(), Query{Text: "query", Mode: ModeSemantic,
		Authorization: retrievalAuthorization(descriptor)})
	require.ErrorContains(t, err, "source-fenced ANN rows")
	assert.Zero(t, provider.calls)
	assert.False(t, backend.releasedAt.IsZero())
}

func retrievalANNRows(t *testing.T, generation *memoryIndex) []vectorindex.RowIdentity {
	t.Helper()
	return slices.Clone(generation.rows)
}

// retrievalLease leases generation with a fixed source manifest.
func retrievalLease(generation *memoryIndex, token int64) store.VectorIndexReaderLease {
	return store.VectorIndexReaderLease{ID: "lease", FencingToken: token,
		Generation: store.VectorIndexGenerationRecord{ID: generation.GenerationID(),
			VectorSpaceID: generation.VectorSpaceID(), SourceManifestChecksum: strings.Repeat("c", 64),
			RowCount: generation.RowCount()}}
}

func TestSearcherDetectsSelectedEmbeddingsRemovedBeforeEncoding(t *testing.T) {
	searcher, backend, provider, descriptor := retrievalSearcherFixture(t, true, 1)
	backend.authority.ANNRows = []vectorindex.RowIdentity{}
	_, err := searcher.Search(t.Context(), Query{Text: "query", Mode: ModeSemantic,
		Scope:         store.SearchOptions{SelectedBuilds: []store.SearchSelectedBuild{{ContentVersionID: "version", BuildID: "build"}}},
		Authorization: retrievalAuthorization(descriptor)})
	require.ErrorIs(t, err, ErrSelectedEmbeddingsUnavailable)
	assert.Zero(t, provider.calls)
	assert.False(t, backend.releasedAt.IsZero())
}

type retrievalBackendStub struct {
	index                *memoryIndex
	resolve              func(neighbors []vectorindex.Neighbor, limit int) store.SemanticSearchResolution
	resolvedNeighbors    [][]vectorindex.Neighbor
	revalidated          []store.SearchCandidateIdentity
	lexicalTruncated     bool
	semanticTruncated    bool
	vaultID              string
	lexical              []store.ExplainedLexicalCandidate
	authority            store.SemanticSearchAuthority
	semantic             []store.SemanticSearchCandidate
	semanticPages        []store.SemanticSearchResolution
	excludedNodes        map[int64]struct{}
	acquireErr           error
	neighborCount        int
	sourceManifest       string
	acquiredAt           time.Time
	releasedAt           time.Time
	lexicalCalls         int
	lexicalLimit         int
	vectorLimit          int
	releaseErr           error
	releaseContextErr    error
	revalidationCoverage *store.SearchCoverageSnapshot
}

func (backend *retrievalBackendStub) AcquireSemanticSearchAuthority(_ context.Context, _, _, _ string,
	at time.Time, _ time.Duration, _ store.SearchOptions,
) (store.SemanticSearchAuthority, error) {
	backend.acquiredAt = at
	return backend.authority, backend.acquireErr
}

func (backend *retrievalBackendStub) LeasedSemanticIndex(store.SemanticSearchAuthority) SemanticIndex {
	if backend.index == nil {
		return nil
	}
	return backend.index
}

func (backend *retrievalBackendStub) ResolveSemanticCandidates(_ context.Context, _, _ string,
	_ document.EmbeddingInputKind, _, sourceManifest string, neighbors []vectorindex.Neighbor,
	limit int, _ store.SearchOptions, excludedNodes map[int64]struct{},
) (store.SemanticSearchResolution, error) {
	backend.vectorLimit = limit
	backend.excludedNodes = maps.Clone(excludedNodes)
	backend.neighborCount = len(neighbors)
	backend.sourceManifest = sourceManifest
	backend.resolvedNeighbors = append(backend.resolvedNeighbors, slices.Clone(neighbors))
	if backend.resolve != nil {
		resolution := backend.resolve(neighbors, limit)
		resolution.SourceManifestChecksum = sourceManifest
		return resolution, nil
	}
	if len(backend.semanticPages) != 0 {
		page := backend.semanticPages[0]
		backend.semanticPages = backend.semanticPages[1:]
		page.SourceManifestChecksum = sourceManifest
		return page, nil
	}
	return store.SemanticSearchResolution{
		Truncated:              backend.semanticTruncated,
		SourceManifestChecksum: sourceManifest,
		Candidates:             append([]store.SemanticSearchCandidate(nil), backend.semantic...),
	}, nil
}

func (backend *retrievalBackendStub) ReleaseVectorIndexGeneration(ctx context.Context, _ string,
	_ int64, at time.Time,
) error {
	backend.releasedAt = at
	backend.releaseContextErr = ctx.Err()
	return backend.releaseErr
}

func (backend *retrievalBackendStub) RevalidateSearchCandidates(_ context.Context,
	requested []store.SearchCandidateIdentity, scope store.SearchOptions, _, _ string,
) (store.SearchCandidateRevalidation, error) {
	backend.revalidated = requested
	candidates := make([]store.RevalidatedSearchCandidate, 0, len(backend.semantic))
	for _, candidate := range backend.lexical {
		buildID := ""
		if len(scope.SelectedBuilds) != 0 {
			buildID = candidate.BuildID
		}
		candidates = append(candidates, store.RevalidatedSearchCandidate{
			NodeID: candidate.Node.ID, ContentVersionID: candidate.Node.CurrentVersionID, BuildID: buildID,
			Path: candidate.Path,
		})
	}
	for _, candidate := range backend.semantic {
		buildID := ""
		if len(scope.SelectedBuilds) != 0 {
			buildID = candidate.MediaEvidence.BuildID
		}
		candidates = append(candidates, store.RevalidatedSearchCandidate{
			NodeID: candidate.NodeID, ContentVersionID: candidate.ContentVersionID, BuildID: buildID,
			Path: candidate.Path,
		})
	}
	return store.SearchCandidateRevalidation{Candidates: candidates, Coverage: backend.revalidationCoverage}, nil
}

type retrievalResolver struct {
	provider  document.EmbeddingProvider
	err       error
	requested document.EmbeddingDescriptor
}

func (resolver *retrievalResolver) ResolveQueryEncoder(_ context.Context,
	descriptor document.EmbeddingDescriptor,
) (document.EmbeddingProvider, error) {
	resolver.requested = descriptor
	return resolver.provider, resolver.err
}

type retrievalProvider struct {
	onEmbed    func()
	descriptor document.EmbeddingDescriptor
	vector     []float32
	err        error
	calls      int
	rendered   string
}

func (provider *retrievalProvider) Descriptor() document.EmbeddingDescriptor {
	return provider.descriptor
}

func (provider *retrievalProvider) Embed(_ context.Context, inputs []document.EmbeddingInput,
	_ document.EmbeddingAuthorization,
) (document.EmbeddingResult, error) {
	provider.calls++
	if provider.onEmbed != nil {
		provider.onEmbed()
	}
	provider.rendered = provider.descriptor.ModelInput.EncodeQuery(inputs[0].Text)
	if provider.err != nil {
		return document.EmbeddingResult{}, provider.err
	}
	return document.EmbeddingResult{Vectors: []document.EmbeddingVector{{
		Key: inputs[0].Key, Values: append([]float32(nil), provider.vector...),
	}}}, nil
}

func retrievalAuthorization(descriptor document.EmbeddingDescriptor) document.EmbeddingAuthorization {
	return document.EmbeddingAuthorization{ProviderID: descriptor.ID,
		DescriptorFingerprint: descriptor.Fingerprint, PolicyFingerprint: descriptor.PolicyFingerprint,
		MaxBatchItems: 1, MaxInputBytes: 1 << 20, MaxResponseBytes: 1 << 20}
}

func retrievalVectorFixture(t *testing.T) (document.EmbeddingDescriptor, *memoryIndex) {
	t.Helper()
	contract, err := document.NewModelInputContract(document.ModelInputContractConfig{
		Profile: document.ModelInputProfileCustom, CompatibilityID: "retrieval-test-space",
		Document: document.ModelInputEncoder{Mode: document.ModelInputModeText, Template: "document: {{content}}"},
		Query:    document.ModelInputEncoder{Mode: document.ModelInputModeText, Template: "query: {{content}}"},
	})
	require.NoError(t, err)
	descriptor, err := document.NewEmbeddingDescriptor(document.EmbeddingDescriptor{
		ID: "retrieval-test", ContractVersion: document.EmbeddingProviderContractVersion,
		PolicyFingerprint: strings.Repeat("a", 64), TrustBoundary: document.EmbeddingTrustLocalProcess,
		Model: "synthetic", ModelRevision: "v1", Dimension: 2, Metric: document.VectorMetricCosine,
		Normalization: document.VectorNormalizationUnitLength, ScalarEncoding: "float32",
		DocumentFormatter: "document/v1", QueryFormatter: "query/v1",
		InputKinds:      []document.EmbeddingInputKind{document.EmbeddingInputOriginalFile},
		CompatibilityID: contract.CompatibilityID, SupportsTextQuery: true, ModelInput: contract,
		SupportedRequestModes: []document.ModelInputMode{document.ModelInputModeText},
	})
	require.NoError(t, err)
	space := strings.Repeat("b", 64)
	set := document.VectorSetV1{VectorSpaceFingerprint: space, Metric: descriptor.Metric,
		Normalization: descriptor.Normalization, Dimension: 2,
		InputKeys:      []string{"one", "two", "three"},
		InputChecksums: []string{strings.Repeat("1", 64), strings.Repeat("2", 64), strings.Repeat("3", 64)},
		Vectors:        [][]float32{{1, 0}, {0, 1}, {-1, 0}}}
	return descriptor, newMemoryIndex(space, strings.Repeat("5", 64), set)
}

func (backend *retrievalBackendStub) VaultID() string { return backend.vaultID }

func (backend *retrievalBackendStub) SearchExplainedLexicalCandidates(_ context.Context, _ string, limit int,
	_ store.SearchOptions, _ bool,
) ([]store.ExplainedLexicalCandidate, bool, error) {
	backend.lexicalCalls++
	backend.lexicalLimit = limit
	return append([]store.ExplainedLexicalCandidate(nil), backend.lexical...), backend.lexicalTruncated, nil
}

func TestSearcherHybridReportsLaneAndFusionTruncation(t *testing.T) {
	for _, test := range []struct {
		name              string
		lexical, semantic bool
		limit             int
	}{
		{"lexical lane", true, false, 3},
		{"semantic lane", false, true, 3},
		{"fused union", false, false, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			searcher, backend, _, descriptor := retrievalSearcherFixture(t, true, 1)
			backend.lexicalTruncated, backend.semanticTruncated = test.lexical, test.semantic
			backend.lexical = []store.ExplainedLexicalCandidate{{
				Node: store.Node{ID: 5, CurrentVersionID: "version-lexical"}, Path: "/notes.pdf",
			}}
			report := mustSearch(t, searcher, Query{Text: "query", Mode: ModeHybrid,
				Limit: test.limit, VectorLimit: 1, Authorization: retrievalAuthorization(descriptor)})
			assert.True(t, report.Truncated)
			assert.Len(t, report.Results, min(test.limit, 2))
		})
	}
}

func TestFuseReciprocalRankTruncatesAfterNumericIdentityTieBreak(t *testing.T) {
	results, truncated, err := FuseReciprocalRank([]Candidate{{
		Document: DocumentIdentity{VaultID: "vault", NodeID: 10, ContentVersionID: "version-a"},
		Lane:     LaneLexical, Rank: 1,
	}}, []Candidate{{
		Document: DocumentIdentity{VaultID: "vault", NodeID: 2, ContentVersionID: "version-b"},
		Lane:     LaneSemantic, Rank: 1, VectorSpaceID: "space",
	}}, 1)
	require.NoError(t, err)
	assert.True(t, truncated)
	require.Len(t, results, 1)
	assert.Equal(t, int64(2), results[0].Document.NodeID)
}

func TestFuseReciprocalRankPreservesExactLaneContributions(t *testing.T) {
	t.Parallel()

	shared := DocumentIdentity{VaultID: "vault", NodeID: 7, ContentVersionID: "version-a"}
	lexicalOnly := DocumentIdentity{VaultID: "vault", NodeID: 13, ContentVersionID: "version-b"}
	semanticOnly := DocumentIdentity{VaultID: "vault", NodeID: 9, ContentVersionID: "version-c"}
	results, truncated, err := FuseReciprocalRank([]Candidate{
		{Document: shared, Lane: LaneLexical, Rank: 1},
		{Document: lexicalOnly, Lane: LaneLexical, Rank: 2},
	}, []Candidate{
		{Document: semanticOnly, Lane: LaneSemantic, Rank: 1, VectorSpaceID: "space"},
		{Document: shared, Lane: LaneSemantic, Rank: 2, VectorSpaceID: "space"},
	}, 3)
	require.NoError(t, err)
	assert.False(t, truncated)
	require.Len(t, results, 3)
	assert.Equal(t, shared, results[0].Document)
	assert.Equal(t, 1, results[0].LexicalRank)
	assert.Equal(t, 2, results[0].SemanticRank)
	assert.InDelta(t, 1.0/61.0, results[0].Explanation[0].Contribution, 1e-12)
	assert.InDelta(t, 1.0/62.0, results[0].Explanation[1].Contribution, 1e-12)
	assert.Equal(t, semanticOnly, results[1].Document,
		"equal RRF scores use stable document identity, never raw lane score")
}

func TestFuseReciprocalRankCollapsesCopiesOfOneDisplayedPhotoWithinLane(t *testing.T) {
	t.Parallel()

	scope := store.SearchOptions{PhotoScope: &store.PhotoBrowseRequest{},
		PhotoLexicalQuery: &query.Query{Filters: query.Filters{CollapseDuplicates: true}}}
	displayHash := photoFusionBlob(scope, strings.Repeat("a", 64))
	original := DocumentIdentity{VaultID: "vault", NodeID: 7, ContentVersionID: "version-raw"}
	duplicate := DocumentIdentity{VaultID: "vault", NodeID: 8, ContentVersionID: "version-dng"}
	semanticOnly := DocumentIdentity{VaultID: "vault", NodeID: 9, ContentVersionID: "version-semantic"}
	results, truncated, err := FuseReciprocalRank([]Candidate{
		{Document: original, Lane: LaneLexical, Rank: 1, Path: "/original/photo.jpg", photoBlobHash: displayHash,
			Evidence: []EvidenceReference{{Kind: "node_name", NodeID: 7}}},
		{Document: duplicate, Lane: LaneLexical, Rank: 2, Path: "/copy/photo.jpg", photoBlobHash: displayHash,
			Evidence: []EvidenceReference{{Kind: "node_name", NodeID: 8}}},
	}, []Candidate{
		{Document: semanticOnly, Lane: LaneSemantic, Rank: 1, VectorSpaceID: "space",
			photoBlobHash: photoFusionBlob(scope, strings.Repeat("b", 64))},
		{Document: duplicate, Lane: LaneSemantic, Rank: 2, VectorSpaceID: "space", photoBlobHash: displayHash,
			Evidence: []EvidenceReference{{Kind: "embedding", NodeID: 8, VectorSpaceID: "space"}}},
		{Document: original, Lane: LaneSemantic, Rank: 3, VectorSpaceID: "space", photoBlobHash: displayHash,
			Evidence: []EvidenceReference{{Kind: "embedding", NodeID: 7, VectorSpaceID: "space"}}},
	}, 2)
	require.NoError(t, err)
	assert.False(t, truncated)
	require.Len(t, results, 2)
	assert.Equal(t, original, results[0].Document)
	assert.Equal(t, "/original/photo.jpg", results[0].Path)
	assert.Equal(t, 1, results[0].LexicalRank)
	assert.Equal(t, 2, results[0].SemanticRank)
	assert.InDelta(t, 1.0/61.0+1.0/62.0, results[0].Score, 1e-12)
	assert.Equal(t, []EvidenceReference{
		{Kind: "node_name", NodeID: 7},
		{Kind: "embedding", NodeID: 8, VectorSpaceID: "space"},
	}, results[0].Evidence)
	assert.Equal(t, semanticOnly, results[1].Document)
	assert.Equal(t, 1, results[1].SemanticRank)
}

func TestFuseReciprocalRankKeepsLexicalPathAfterConcurrentMove(t *testing.T) {
	t.Parallel()

	shared := DocumentIdentity{VaultID: "vault", NodeID: 7, ContentVersionID: "version-a"}
	results, _, err := FuseReciprocalRank(
		[]Candidate{{Document: shared, Lane: LaneLexical, Rank: 1, Path: "/before/report.pdf"}},
		[]Candidate{{Document: shared, Lane: LaneSemantic, Rank: 1, VectorSpaceID: "space", Path: "/after/renamed.pdf"}}, 1)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "/before/report.pdf", results[0].Path)
}

func TestFuseReciprocalRankRejectsMixedSemanticVectorSpaces(t *testing.T) {
	t.Parallel()

	_, _, err := FuseReciprocalRank(nil, []Candidate{
		{Document: DocumentIdentity{VaultID: "vault", NodeID: 1, ContentVersionID: "version-a"},
			Lane: LaneSemantic, Rank: 1, VectorSpaceID: "space-a",
			Evidence: []EvidenceReference{{Kind: "embedding", VectorSpaceID: "space-a"}}},
		{Document: DocumentIdentity{VaultID: "vault", NodeID: 2, ContentVersionID: "version-b"},
			Lane: LaneSemantic, Rank: 2, VectorSpaceID: "space-b",
			Evidence: []EvidenceReference{{Kind: "embedding", VectorSpaceID: "space-b"}}},
	}, 2)
	require.ErrorContains(t, err, "one active vector space")
}

func (backend *retrievalBackendStub) NormalizeSearchOptions(_ context.Context, options store.SearchOptions) (store.SearchOptions, error) {
	return options, nil
}

// widenedSearchFixture indexes 100 unit rows. Row i sits i/100 radians from
// the query (1, 0), so row i is the (i+1)th nearest neighbor.
func widenedSearchFixture(t *testing.T) (*Searcher, *retrievalBackendStub, document.EmbeddingDescriptor) {
	t.Helper()
	searcher, backend, _, descriptor := retrievalSearcherFixture(t, true, 1)
	set := document.VectorSetV1{VectorSpaceFingerprint: backend.index.VectorSpaceID(), Metric: descriptor.Metric,
		Normalization: descriptor.Normalization, Dimension: 2}
	for i := range 100 {
		angle := float64(i) / 100
		set.InputKeys = append(set.InputKeys, fmt.Sprintf("row-%03d", i))
		set.InputChecksums = append(set.InputChecksums, strings.Repeat(fmt.Sprintf("%02x", i), 32))
		set.Vectors = append(set.Vectors, []float32{float32(math.Cos(angle)), float32(math.Sin(angle))})
	}
	backend.index = newMemoryIndex(backend.index.VectorSpaceID(), backend.index.GenerationID(), set)
	backend.authority.Lease = retrievalLease(backend.index, 1)
	backend.authority.ANNRows, backend.authority.WholeSpace = nil, true
	return searcher, backend, descriptor
}

func TestSearcherWholeSpaceWidensPastFilteredNeighbors(t *testing.T) {
	t.Parallel()
	searcher, backend, descriptor := widenedSearchFixture(t)
	// Scope filtering leaves only row 70 eligible, beyond the first window.
	backend.resolve = func(neighbors []vectorindex.Neighbor, _ int) store.SemanticSearchResolution {
		resolution := store.SemanticSearchResolution{NextNeighbor: len(neighbors)}
		for _, neighbor := range neighbors {
			if neighbor.InputKey == "row-070" {
				candidate := backend.semantic[0]
				candidate.InputID = neighbor.InputKey
				resolution.Candidates = append(resolution.Candidates, candidate)
			}
		}
		return resolution
	}

	report := mustSearch(t, searcher, Query{Text: "query", Mode: ModeSemantic, Limit: 1, VectorLimit: 1,
		ProcessingProfileFingerprint: strings.Repeat("a", 64), BindingID: "required",
		Authorization: retrievalAuthorization(descriptor)})
	assert.Equal(t, []int{64, 100}, backend.index.searchLimits, "the first window holds max(4×limit, 64) rows and then doubles, capped at the row count")
	require.Len(t, backend.resolvedNeighbors, 2)
	require.Len(t, backend.resolvedNeighbors[1], 36, "the widened page skips the rows already resolved")
	assert.Equal(t, "row-064", backend.resolvedNeighbors[1][0].InputKey)
	require.Len(t, report.Results, 1)
	assert.Equal(t, "row-070", report.Results[0].Evidence[0].InputID)
}

func TestSearcherWholeSpaceStopsWideningBelowMinimumScore(t *testing.T) {
	t.Parallel()
	searcher, backend, descriptor := widenedSearchFixture(t)
	backend.resolve = func(neighbors []vectorindex.Neighbor, _ int) store.SemanticSearchResolution {
		return store.SemanticSearchResolution{NextNeighbor: len(neighbors)}
	}
	minimum := math.Cos(0.505)

	report := mustSearch(t, searcher, Query{Text: "query", Mode: ModeSemantic, Limit: 1, VectorLimit: 1,
		MinVectorScore: &minimum, ProcessingProfileFingerprint: strings.Repeat("a", 64), BindingID: "required",
		Authorization: retrievalAuthorization(descriptor)})
	assert.Equal(t, []int{64}, backend.index.searchLimits, "rows below the minimum end the search without widening")
	require.Len(t, backend.resolvedNeighbors, 1)
	assert.Len(t, backend.resolvedNeighbors[0], 51, "only rows 0 through 50 reach the minimum score")
	assert.Empty(t, report.Results)
}

func TestSearcherWholeSpaceReportsTruncationAtSearchLimit(t *testing.T) {
	t.Parallel()
	searcher, backend, descriptor := widenedSearchFixture(t)
	// The index returns at most 70 rows per search, and resolution never
	// finds an eligible row.
	backend.index.maxSearch = 70
	backend.resolve = func(neighbors []vectorindex.Neighbor, _ int) store.SemanticSearchResolution {
		return store.SemanticSearchResolution{NextNeighbor: len(neighbors)}
	}

	report := mustSearch(t, searcher, Query{Text: "query", Mode: ModeSemantic, Limit: 1, VectorLimit: 1,
		ProcessingProfileFingerprint: strings.Repeat("a", 64), BindingID: "required",
		Authorization: retrievalAuthorization(descriptor)})
	assert.Equal(t, []int{64, 70}, backend.index.searchLimits, "widening stops at the index's search limit")
	require.Len(t, backend.resolvedNeighbors, 2)
	assert.Len(t, backend.resolvedNeighbors[1], 6, "the capped window still skips resolved rows")
	assert.Empty(t, report.Results)
	assert.True(t, report.Truncated, "rows past the search limit were never scored")
}

func TestSearcherWholeSpaceReportsTruncationWhenOneDocumentFillsFirstWindow(t *testing.T) {
	t.Parallel()
	t.Run("another eligible document sits past the first window", func(t *testing.T) {
		t.Parallel()
		searcher, backend, descriptor := widenedSearchFixture(t)
		doc1 := backend.semantic[0]
		doc2 := doc1
		doc2.NodeID = doc1.NodeID + 1
		doc2.ContentVersionID = "ver-doc-2"
		doc2.Path = "/doc-2.txt"
		// Rows 0..63 all belong to doc1; row 64 belongs to doc2.
		backend.resolve = func(neighbors []vectorindex.Neighbor, limit int) store.SemanticSearchResolution {
			resolution := store.SemanticSearchResolution{NextNeighbor: len(neighbors)}
			seen := make(map[int64]bool)
			for _, neighbor := range neighbors {
				candidate := doc1
				if neighbor.InputKey >= "row-064" {
					candidate = doc2
				}
				candidate.InputID = neighbor.InputKey
				candidate.Score = neighbor.Score
				if seen[candidate.NodeID] {
					continue
				}
				seen[candidate.NodeID] = true
				resolution.Candidates = append(resolution.Candidates, candidate)
				if len(resolution.Candidates) > limit {
					resolution.Candidates = resolution.Candidates[:limit]
					resolution.Truncated = true
					break
				}
			}
			return resolution
		}

		report := mustSearch(t, searcher, Query{Text: "query", Mode: ModeSemantic, Limit: 1, VectorLimit: 1,
			ProcessingProfileFingerprint: strings.Repeat("a", 64), BindingID: "required",
			Authorization: retrievalAuthorization(descriptor)})
		require.Len(t, report.Results, 1)
		assert.Equal(t, doc1.NodeID, report.Results[0].Document.NodeID)
		assert.True(t, report.Truncated, "doc2 at row 64 must mark the 1-document page truncated")
	})

	t.Run("no other document exists past the first window", func(t *testing.T) {
		t.Parallel()
		searcher, backend, descriptor := widenedSearchFixture(t)
		doc1 := backend.semantic[0]
		// All 100 rows belong to doc1, so the 1-document page is complete.
		backend.resolve = func(neighbors []vectorindex.Neighbor, _ int) store.SemanticSearchResolution {
			resolution := store.SemanticSearchResolution{NextNeighbor: len(neighbors)}
			if len(neighbors) > 0 && neighbors[0].InputKey == "row-000" {
				candidate := doc1
				candidate.InputID = neighbors[0].InputKey
				candidate.Score = neighbors[0].Score
				resolution.Candidates = []store.SemanticSearchCandidate{candidate}
			}
			return resolution
		}

		report := mustSearch(t, searcher, Query{Text: "query", Mode: ModeSemantic, Limit: 1, VectorLimit: 1,
			ProcessingProfileFingerprint: strings.Repeat("a", 64), BindingID: "required",
			Authorization: retrievalAuthorization(descriptor)})
		require.Len(t, report.Results, 1)
		assert.Equal(t, doc1.NodeID, report.Results[0].Document.NodeID)
		assert.False(t, report.Truncated, "exhausting all rows for the only document must report complete")
	})
}
