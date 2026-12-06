package retrieval

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/packstore"
)

func TestMediaTimeSpanPreservesZeroAndRejectsInventedTiming(t *testing.T) {
	span, err := MediaTimeSpanFromLocator(document.EvidenceLocatorV1{
		Kind:        document.EvidenceLocatorSegment,
		IndexOrigin: document.EvidenceIndexOriginZero,
		Start:       0,
		End:         1000,
	})
	require.NoError(t, err)
	raw, err := json.Marshal(span)
	require.NoError(t, err)
	require.JSONEq(t, `{"start_ms":0,"end_ms":1000}`, string(raw))

	span, err = MediaTimeSpanFromLocator(document.EvidenceLocatorV1{Kind: document.EvidenceLocatorGeneric})
	require.NoError(t, err)
	require.Nil(t, span)
}

func TestSearchSkipsUnavailableMediaEvidence(t *testing.T) {
	for _, test := range []struct {
		name  string
		blobs MediaEvidenceBlobReader
		next  int
	}{
		{"missing", missingMediaBlobs{}, 2},
		{"corrupt", &mediaBlobFixture{data: map[string][]byte{"missing": bytes.Repeat([]byte("x"), 100)}}, 2},
		{"shared neighbor", missingMediaBlobs{}, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			searcher, backend, _, descriptor := retrievalSearcherFixture(t, true, 2)
			searcher.mediaEvidence = NewMediaEvidenceResolver(test.blobs)
			broken := backend.semantic[0]
			broken.NodeID = 9
			broken.ContentVersionID = "unavailable-version"
			broken.InputKind = document.EmbeddingInputRenditionChunk
			broken.MediaEvidence = store.SearchMediaEvidence{BuildID: "build", GenerationBlobHash: "missing",
				GenerationEncodedSize: 100, GenerationChecksum: "checksum", EvidenceFingerprint: "evidence",
				EvidenceEncodedSize: 100, InputCount: 1}
			backend.semanticPages = []store.SemanticSearchResolution{
				{Candidates: []store.SemanticSearchCandidate{broken}, Truncated: true, NextNeighbor: test.next},
				{Candidates: backend.semantic, NextNeighbor: 1},
			}
			report, err := searcher.Search(t.Context(), Query{Text: "query", Mode: ModeSemantic, Limit: 1,
				ProcessingProfileFingerprint: strings.Repeat("a", 64), BindingID: "required",
				Authorization: retrievalAuthorization(descriptor)})
			require.NoError(t, err)
			require.Len(t, report.Results, 1)
			require.Equal(t, "version-semantic", report.Results[0].Document.ContentVersionID)
			require.Equal(t, 1, report.Results[0].Rank)
			require.True(t, report.Truncated)
			require.Empty(t, backend.semanticPages)
			require.Contains(t, backend.excludedNodes, broken.NodeID)
			require.Equal(t, 3-test.next, backend.neighborCount, "refill retains an unfinished shared neighbor")
		})
	}
	t.Run("same neighbor after unreadable membership", func(t *testing.T) {
		searcher, backend, _, descriptor := retrievalSearcherFixture(t, true, 1)
		broken := backend.semantic[0]
		broken.NodeID = 9
		broken.ContentVersionID = "unavailable-version"
		broken.InputKind = document.EmbeddingInputRenditionChunk
		broken.EmbeddingSetID = "broken-membership"
		broken.MediaEvidence = store.SearchMediaEvidence{BuildID: "build", GenerationBlobHash: "missing",
			GenerationEncodedSize: 100, GenerationChecksum: "checksum", EvidenceFingerprint: "evidence",
			EvidenceEncodedSize: 100, InputCount: 1}
		healthy := backend.semantic[0]
		healthy.InputKind = document.EmbeddingInputRenditionChunk
		healthy.EmbeddingSetID = "healthy-membership"
		healthy.MediaEvidence = store.SearchMediaEvidence{BuildID: "healthy-build", GenerationBlobHash: "healthy-generation",
			GenerationEncodedSize: 100, GenerationChecksum: "healthy-checksum", EvidenceFingerprint: "healthy-evidence",
			EvidenceEncodedSize: 100, InputCount: 1}
		backend.semantic[0] = healthy
		searcher.mediaEvidence = &MediaEvidenceResolver{blobs: missingMediaBlobs{}, cache: map[store.SearchMediaEvidence]map[string]mediaEvidenceInput{
			healthy.MediaEvidence: {healthy.InputID: {excerpt: "healthy evidence"}},
		}}
		backend.semanticPages = []store.SemanticSearchResolution{
			{Candidates: []store.SemanticSearchCandidate{broken}, Truncated: true, NextNeighbor: 0},
			{Candidates: []store.SemanticSearchCandidate{healthy}},
		}

		report, err := searcher.Search(t.Context(), Query{Text: "query", Mode: ModeSemantic, Limit: 1, VectorLimit: 1,
			ProcessingProfileFingerprint: strings.Repeat("a", 64), BindingID: "required",
			Scope: store.SearchOptions{SelectedBuilds: []store.SearchSelectedBuild{
				{ContentVersionID: broken.ContentVersionID, BuildID: broken.MediaEvidence.BuildID},
				{ContentVersionID: healthy.ContentVersionID, BuildID: healthy.MediaEvidence.BuildID},
			}},
			Authorization: retrievalAuthorization(descriptor)})

		require.NoError(t, err)
		require.Len(t, report.Results, 1)
		assert.Equal(t, "version-semantic", report.Results[0].Document.ContentVersionID)
		assert.Equal(t, "healthy evidence", report.Results[0].Excerpt)
		assert.True(t, report.Truncated, "unreadable shared membership remains a skipped semantic hit")
		assert.Contains(t, backend.excludedNodes, broken.NodeID, "retry excludes the unreadable membership")
		assert.Equal(t, 2, backend.vectorLimit, "retry expands the membership page")
		assert.Equal(t, backend.authority.Lease.Generation.RowCount, backend.neighborCount,
			"retry keeps the first neighbor in the candidate window")
		require.Empty(t, backend.semanticPages)
	})
}

func TestLexicalTimingDoesNotNeedArtifactReadsOrRevalidation(t *testing.T) {
	searcher, backend := stageSearcher(t, func(config *SearcherConfig) {
		config.MediaEvidence = NewMediaEvidenceResolver(missingMediaBlobs{})
	})
	backend.hits = []store.ExplainedLexicalCandidate{{
		Node: store.Node{ID: 1, CurrentVersionID: "version-1"}, EvidenceKind: "rendition_segment",
		Locator: document.EvidenceLocatorV1{Kind: document.EvidenceLocatorSegment,
			IndexOrigin: document.EvidenceIndexOriginZero, Start: 0, End: 1000},
	}}
	report, err := searcher.Search(t.Context(), Query{Text: "query", Mode: ModeLexical, Limit: 10})
	require.NoError(t, err)
	require.Equal(t, &MediaTimeSpan{StartMS: 0, EndMS: 1000}, report.Results[0].Evidence[0].TimeSpan)
	require.Zero(t, backend.revalidationCalls)
}

type missingMediaBlobs struct{}

func (missingMediaBlobs) OpenStreamContext(context.Context, string) (packstore.VerifiedReadCloser, int64, error) {
	return nil, 0, os.ErrNotExist
}

func TestMediaEvidenceReusesVerifiedGenerationAcrossLookups(t *testing.T) {
	policy, err := document.NewEvidencePolicy(4096)
	require.NoError(t, err)
	evidence, err := document.NormalizeEvidenceV1(document.SourceEvidenceV1{
		ContractVersion: document.SourceEvidenceContractV1, Family: "audio",
		Completeness: document.EvidenceComplete, UnitKind: document.EvidenceUnitSegment,
		Units: []document.SourceEvidenceUnitV1{
			{Order: 0, Text: "first cue", Locator: document.SourceEvidenceLocatorV1{
				Kind: document.EvidenceLocatorSegment, IndexOrigin: document.EvidenceIndexOriginZero, Start: 0, End: 1000}},
			{Order: 1, Text: "second cue", Locator: document.SourceEvidenceLocatorV1{
				Kind: document.EvidenceLocatorSegment, IndexOrigin: document.EvidenceIndexOriginZero, Start: 7000, End: 9500}},
		},
	}, policy)
	require.NoError(t, err)
	contract, err := document.NewModelInputContract(document.ModelInputContractConfig{
		Profile: document.ModelInputProfileCustom, CompatibilityID: "synthetic-space",
		Document: document.ModelInputEncoder{Mode: document.ModelInputModeText, Template: "document: {{content}}"},
		Query:    document.ModelInputEncoder{Mode: document.ModelInputModeText, Template: "query: {{content}}"},
	})
	require.NoError(t, err)
	generation, err := document.BuildEmbeddingInputs(evidence, document.InputPolicy{
		Chunk: document.EmbeddingChunkPolicyV1{ContextFingerprint: strings.Repeat("b", 64),
			Formatter: "evidence-text/v1", MaxTokens: 128, Tokenizer: "synthetic-whole",
			TokenizerRevision: "v1", TruncationPolicy: document.TruncationPolicyReject},
		Tokenizer: mediaTokenizer{}, ModelInput: contract, LexicalEvidenceFingerprint: strings.Repeat("a", 64),
		MaxInputTokens: 256, MaxInputBytes: 4096,
	}, document.GenerationLimits{MaxInputs: 128, MaxTotalContentTokens: 4096, MaxTotalRenderedTokens: 8192,
		MaxTotalContentBytes: 1 << 20, MaxTotalRenderedBytes: 2 << 20,
		MaxFittingWorkTokens: 1 << 20, MaxFittingWorkBytes: 8 << 20})
	require.NoError(t, err)
	generationBytes, err := document.MarshalEmbeddingInputGeneration(generation)
	require.NoError(t, err)
	evidenceBytes, evidenceHash, err := document.MarshalNormalizedEvidenceV1(evidence)
	require.NoError(t, err)
	digest := sha256.Sum256(generationBytes)
	artifacts := store.SearchMediaEvidence{BuildID: "synthetic-build",
		GenerationBlobHash: hex.EncodeToString(digest[:]), GenerationEncodedSize: int64(len(generationBytes)),
		GenerationChecksum: generation.Checksum, EvidenceFingerprint: evidenceHash,
		EvidenceEncodedSize: int64(len(evidenceBytes)), InputCount: len(generation.Inputs)}
	blobs := &mediaBlobFixture{data: map[string][]byte{
		artifacts.GenerationBlobHash: generationBytes, evidenceHash: evidenceBytes,
	}}
	resolver := NewMediaEvidenceResolver(blobs)
	for range 2 {
		for index, want := range []MediaTimeSpan{{StartMS: 0, EndMS: 1000}, {StartMS: 7000, EndMS: 9500}} {
			input, resolveErr := resolver.resolveInput(t.Context(), artifacts, generation.Inputs[index].Key)
			require.NoError(t, resolveErr)
			require.Equal(t, &want, input.span)
			require.Equal(t, []string{"first cue", "second cue"}[index], input.excerpt)
			input.span.EndMS = -1 // A caller cannot change a cached interval.
		}
	}
	t.Run("concurrent cached lookups", func(t *testing.T) {
		for range 4 {
			t.Run("lookup", func(t *testing.T) {
				t.Parallel()
				input, resolveErr := resolver.resolveInput(t.Context(), artifacts, generation.Inputs[0].Key)
				require.NoError(t, resolveErr)
				require.Equal(t, &MediaTimeSpan{StartMS: 0, EndMS: 1000}, input.span)
			})
		}
	})
	require.Equal(t, 2, blobs.opens, "each immutable artifact is read once across all input lookups")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = resolver.resolveInput(ctx, artifacts, generation.Inputs[0].Key)
	require.ErrorIs(t, err, context.Canceled)
	changed := artifacts
	changed.GenerationChecksum = strings.Repeat("f", 64)
	_, err = resolver.resolveInput(t.Context(), changed, generation.Inputs[0].Key)
	require.Error(t, err, "cache entries must match all catalog authority")
}

func TestSearcherReranksFullRenditionAndCapsPublicExcerpt(t *testing.T) {
	full := strings.Repeat("é", 600)
	policy, err := document.NewEvidencePolicy(4096)
	require.NoError(t, err)
	evidence, err := document.NormalizeEvidenceV1(document.SourceEvidenceV1{
		ContractVersion: document.SourceEvidenceContractV1, Family: "audio",
		Completeness: document.EvidenceComplete, UnitKind: document.EvidenceUnitSegment,
		Units: []document.SourceEvidenceUnitV1{
			{Order: 0, Text: "first cue", Locator: document.SourceEvidenceLocatorV1{
				Kind: document.EvidenceLocatorSegment, IndexOrigin: document.EvidenceIndexOriginZero, Start: 0, End: 1000}},
			{Order: 1, Text: full, Locator: document.SourceEvidenceLocatorV1{
				Kind: document.EvidenceLocatorSegment, IndexOrigin: document.EvidenceIndexOriginZero, Start: 7000, End: 9500}},
		},
	}, policy)
	require.NoError(t, err)
	contract, err := document.NewModelInputContract(document.ModelInputContractConfig{
		Profile: document.ModelInputProfileCustom, CompatibilityID: "synthetic-space",
		Document: document.ModelInputEncoder{Mode: document.ModelInputModeText, Template: "document: {{content}}"},
		Query:    document.ModelInputEncoder{Mode: document.ModelInputModeText, Template: "query: {{content}}"},
	})
	require.NoError(t, err)
	generation, err := document.BuildEmbeddingInputs(evidence, document.InputPolicy{
		Chunk: document.EmbeddingChunkPolicyV1{ContextFingerprint: strings.Repeat("b", 64),
			Formatter: "evidence-text/v1", MaxTokens: 128, Tokenizer: "synthetic-whole",
			TokenizerRevision: "v1", TruncationPolicy: document.TruncationPolicyReject},
		Tokenizer: mediaTokenizer{}, ModelInput: contract, LexicalEvidenceFingerprint: strings.Repeat("a", 64),
		MaxInputTokens: 256, MaxInputBytes: 4096,
	}, document.GenerationLimits{MaxInputs: 128, MaxTotalContentTokens: 4096, MaxTotalRenderedTokens: 8192,
		MaxTotalContentBytes: 1 << 20, MaxTotalRenderedBytes: 2 << 20,
		MaxFittingWorkTokens: 1 << 20, MaxFittingWorkBytes: 8 << 20})
	require.NoError(t, err)
	generationBytes, err := document.MarshalEmbeddingInputGeneration(generation)
	require.NoError(t, err)
	evidenceBytes, evidenceHash, err := document.MarshalNormalizedEvidenceV1(evidence)
	require.NoError(t, err)
	digest := sha256.Sum256(generationBytes)
	artifacts := store.SearchMediaEvidence{BuildID: "synthetic-build",
		GenerationBlobHash: hex.EncodeToString(digest[:]), GenerationEncodedSize: int64(len(generationBytes)),
		GenerationChecksum: generation.Checksum, EvidenceFingerprint: evidenceHash,
		EvidenceEncodedSize: int64(len(evidenceBytes)), InputCount: len(generation.Inputs)}
	blobs := &mediaBlobFixture{data: map[string][]byte{
		artifacts.GenerationBlobHash: generationBytes, evidenceHash: evidenceBytes,
	}}
	for _, mode := range []Mode{ModeSemantic, ModeHybrid} {
		t.Run(string(mode), func(t *testing.T) {
			searcher, backend, _, descriptor := retrievalSearcherFixture(t, true, 1)
			backend.semantic[0].InputKind = document.EmbeddingInputRenditionChunk
			backend.semantic[0].InputID = generation.Inputs[1].Key
			backend.semantic[0].MediaEvidence = artifacts
			searcher.mediaEvidence = NewMediaEvidenceResolver(blobs)
			reranker := &stageReranker{}
			searcher.reranking = RerankingConfig{Enabled: true,
				Profile: RerankingProfile{ID: "reranking", MaxCandidates: 1}, Provider: reranker,
				Authorizer: &stageAuthorizer{}, Deadline: time.Second, FailurePolicy: ProviderFailureDegrade}

			report, err := searcher.Search(t.Context(), Query{Text: "query", Mode: mode, Limit: 1,
				ProcessingProfileFingerprint: "profile", BindingID: "required",
				Authorization: retrievalAuthorization(descriptor)})
			require.NoError(t, err)
			require.Len(t, reranker.candidates, 1)
			require.Equal(t, full, reranker.candidates[0].Excerpt)
			require.Len(t, report.Results, 1)
			require.Equal(t, strings.Repeat("é", 512), report.Results[0].Excerpt)
		})
	}
}

type mediaTokenizer struct{}

func (mediaTokenizer) Identity() document.TokenizerIdentity {
	return document.TokenizerIdentity{Name: "synthetic-whole", Revision: "v1"}
}
func (mediaTokenizer) PrefixTokenCountsMonotonic() bool { return true }
func (mediaTokenizer) Tokenize(text string, _ int) ([]document.TokenBoundary, error) {
	return []document.TokenBoundary{{Start: 0, End: utf8.RuneCountInString(text)}}, nil
}

type mediaBlobFixture struct {
	data  map[string][]byte
	opens int
}

func (blobs *mediaBlobFixture) OpenStreamContext(_ context.Context, hash string) (packstore.VerifiedReadCloser, int64, error) {
	blobs.opens++
	data, ok := blobs.data[hash]
	if !ok {
		return nil, 0, os.ErrNotExist
	}
	return mediaFixtureStream{io.NopCloser(bytes.NewReader(data))}, int64(len(data)), nil
}

type mediaFixtureStream struct{ io.ReadCloser }

func (mediaFixtureStream) Verify() error  { return nil }
func (mediaFixtureStream) Verified() bool { return true }
