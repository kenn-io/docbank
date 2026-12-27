package retrieval

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/embedding"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/vectorindex"
)

// ModelNotReadyError retains the cause of a failed local model download or startup.
type ModelNotReadyError struct{ Cause error }

func (e *ModelNotReadyError) Error() string {
	message := "The search by meaning model isn't ready"
	if e.Cause != nil {
		return message + ": " + e.Cause.Error()
	}
	return message + "."
}

func (e *ModelNotReadyError) Unwrap() error { return e.Cause }

// Summary is Error with a failed download cut to its host and last cause, without the URL chain.
func (e *ModelNotReadyError) Summary() string {
	if failure, ok := errors.AsType[*url.Error](e.Cause); ok {
		target, err := url.Parse(failure.URL)
		if err == nil && target.Scheme == "https" && target.Hostname() != "" && failure.Op != "Post" {
			root := failure.Err
			for next := errors.Unwrap(root); next != nil; next = errors.Unwrap(root) {
				root = next
			}
			return fmt.Sprintf("The model download from %s failed (%s)", target.Hostname(), root)
		}
		return failure.Err.Error()
	}
	return e.Error()
}

func (e *ModelNotReadyError) KeywordNote() Degradation {
	note := "The search by meaning model isn't ready. This search used keywords only."
	if e.Cause != nil {
		cause := strings.TrimPrefix(e.Summary(), "The search by meaning model isn't ready: ")
		cause, _, _ = strings.Cut(cause, "\n")
		note += " " + strings.TrimSuffix(cause, ".") + "."
	}
	return Degradation(boundedExcerpt(note, 1024))
}

type Backend interface {
	VaultID() string
	NormalizeSearchOptions(ctx context.Context, options store.SearchOptions) (store.SearchOptions, error)
	SearchExplainedLexicalCandidates(ctx context.Context, query string, limit int,
		options store.SearchOptions, contentFirst bool) ([]store.ExplainedLexicalCandidate, bool, error)
}

type CandidateRevalidationBackend interface {
	RevalidateSearchCandidates(ctx context.Context, candidates []store.SearchCandidateIdentity,
		options store.SearchOptions, semanticProfileFingerprint,
		semanticBindingID string) (store.SearchCandidateRevalidation, error)
}

var ErrExpandedSearchFailed = errors.New("expanded retrieval stage failed")

var ErrSelectedEmbeddingsUnavailable = errors.New("selected builds have no eligible embedding rows")

type SemanticBackend interface {
	AcquireSemanticSearchAuthority(ctx context.Context, profile, binding, owner string, at time.Time,
		duration time.Duration, options store.SearchOptions) (store.SemanticSearchAuthority, error)
	ResolveSemanticCandidates(ctx context.Context, profile, binding string, inputKind document.EmbeddingInputKind,
		vectorSpace, sourceManifest string, neighbors []vectorindex.Neighbor, limit int,
		options store.SearchOptions, excludedNodes map[int64]struct{}) (store.SemanticSearchResolution, error)
	ReleaseVectorIndexGeneration(ctx context.Context, leaseID string, fencingToken int64, at time.Time) error
}

type QueryEncoderResolver interface {
	ResolveQueryEncoder(ctx context.Context, descriptor document.EmbeddingDescriptor) (document.EmbeddingProvider, error)
}

type SearcherConfig struct {
	Backend       Backend
	Encoders      QueryEncoderResolver
	Owner         string
	LeaseDuration time.Duration
	Clock         func() time.Time
	Expansion     ExpansionConfig
	Reranking     RerankingConfig
	MediaEvidence *MediaEvidenceResolver
}

type Searcher struct {
	backend       Backend
	encoders      QueryEncoderResolver
	owner         string
	leaseDuration time.Duration
	clock         func() time.Time
	expansion     ExpansionConfig
	reranking     RerankingConfig
	mediaEvidence *MediaEvidenceResolver
}

func NewSearcher(config SearcherConfig) (*Searcher, error) {
	if config.Backend == nil {
		return nil, errors.New("retrieval backend is required")
	}
	if config.Owner == "" {
		return nil, errors.New("retrieval owner is required")
	}
	if config.LeaseDuration <= 0 {
		return nil, errors.New("retrieval vector lease duration must be positive")
	}
	if err := validateExpansionConfig(config.Expansion); err != nil {
		return nil, err
	}
	if err := validateRerankingConfig(config.Reranking); err != nil {
		return nil, err
	}
	if config.Clock == nil {
		config.Clock = store.Now
	}
	return &Searcher{backend: config.Backend, encoders: config.Encoders, owner: config.Owner,
		leaseDuration: config.LeaseDuration, clock: config.Clock, expansion: config.Expansion,
		reranking: config.Reranking, mediaEvidence: config.MediaEvidence}, nil
}

// SearchEmpty reports a semantic or hybrid scope already observed to be empty,
// without acquiring semantic authority or sending query text to a provider.
func (searcher *Searcher) SearchEmpty(ctx context.Context, mode Mode, bindingRequired bool) (Report, error) {
	if err := ctx.Err(); err != nil {
		return Report{}, err
	}
	coverage := Coverage{State: CoverageComplete, BindingRequired: bindingRequired}
	var report Report
	switch mode {
	case ModeSemantic:
		report = laneReport(mode, mode, coverage, nil, false)
	case ModeHybrid:
		var err error
		report, err = makeHybridReport(mode, coverage, nil, nil, false, DefaultCandidateLimit)
		if err != nil {
			return Report{}, err
		}
	default:
		return Report{}, errors.New("empty scope requires semantic or hybrid retrieval")
	}
	report, receipt, _, err := searcher.rerank(ctx, Query{}, report)
	if receipt != nil {
		report.Receipts = append(report.Receipts, *receipt)
	}
	return report, err
}

func (searcher *Searcher) Search(ctx context.Context, query Query) (Report, error) {
	query, err := normalizeQuery(query)
	if err != nil {
		return Report{}, err
	}
	query.Scope, err = searcher.backend.NormalizeSearchOptions(ctx, query.Scope)
	if err != nil {
		return Report{}, err
	}
	variants, expansionReceipt, expansionDegradation, err := searcher.expand(ctx, query)
	if err != nil {
		return Report{}, err
	}
	reports := make([]Report, 0, len(variants)+1)
	for _, text := range append([]string{query.Text}, variants...) {
		variant := query
		variant.Text = text
		report, err := searcher.searchBase(ctx, variant)
		if err != nil {
			if searcher.expansion.Enabled {
				if ctx.Err() != nil {
					return Report{}, ctx.Err()
				}
				return Report{}, ErrExpandedSearchFailed
			}
			return Report{}, err
		}
		reports = append(reports, report)
	}
	report, err := mergeVariantReports(reports, query.Limit)
	if err != nil {
		return Report{}, err
	}
	if expansionReceipt != nil {
		report.Receipts = append(report.Receipts, *expansionReceipt)
	}
	if expansionDegradation != DegradationNone {
		report.Degradations = append(report.Degradations, expansionDegradation)
	}
	// Query encoding leaves lexical candidates in flight while the catalog can
	// change. Fence the complete report, including its unembedded lexical hits.
	if searcher.expansion.Enabled || searcher.reranking.Enabled || report.ActualMode == ModeSemantic || query.Mode == ModeHybrid {
		revalidated, err := searcher.revalidateReport(ctx, query, report)
		if err != nil {
			if ctx.Err() != nil {
				return Report{}, ctx.Err()
			}
			if searcher.expansion.Enabled {
				return Report{}, ErrExpandedSearchFailed
			}
			if searcher.reranking.Enabled {
				return Report{}, ErrRerankingFailed
			}
			return Report{}, fmt.Errorf("revalidating semantic search results: %w", err)
		}
		report = revalidated
	}
	report, rerankingReceipt, rerankingDegradation, err := searcher.rerank(ctx, query, report)
	if err != nil {
		return Report{}, err
	}
	if rerankingReceipt != nil {
		report.Receipts = append(report.Receipts, *rerankingReceipt)
	}
	if rerankingDegradation != DegradationNone {
		report.Degradations = append(report.Degradations, rerankingDegradation)
	}
	for i := range report.Results {
		report.Results[i].Excerpt = document.StripUnsafeControlCharacters(report.Results[i].Excerpt)
		count := 0
		for offset := range report.Results[i].Excerpt {
			if count == 512 {
				report.Results[i].Excerpt = report.Results[i].Excerpt[:offset]
				break
			}
			count++
		}
	}
	return report, nil
}

func (searcher *Searcher) revalidateReport(ctx context.Context, query Query, report Report) (Report, error) {
	backend, ok := searcher.backend.(CandidateRevalidationBackend)
	if !ok {
		return Report{}, errors.New("retrieval candidate revalidation is unavailable")
	}
	requested := make([]store.SearchCandidateIdentity, len(report.Results))
	for i, result := range report.Results {
		requested[i] = searchCandidateIdentity(result)
	}
	semanticProfile, semanticBinding := "", ""
	if report.ActualMode == ModeSemantic || report.ActualMode == ModeHybrid {
		semanticProfile, semanticBinding = query.ProcessingProfileFingerprint, query.BindingID
	}
	revalidation, err := backend.RevalidateSearchCandidates(ctx, requested, query.Scope,
		semanticProfile, semanticBinding)
	if err != nil {
		return Report{}, err
	}
	if revalidation.Coverage != nil {
		report.Coverage.CompleteContentVersionIDs = revalidation.Coverage.CompleteContentVersionIDs
		report.Coverage.ScopedDocuments = revalidation.Coverage.ScopedDocuments
		report.Coverage.CompleteDocuments = revalidation.Coverage.CompleteDocuments
		report.Coverage.State = CoverageComplete
		if report.Coverage.ScopedDocuments != report.Coverage.CompleteDocuments {
			report.Coverage.State = CoverageIncomplete
		}
	}
	type documentKey struct {
		nodeID         int64
		version, build string
	}
	set := make(map[documentKey]string, len(revalidation.Candidates))
	for _, candidate := range revalidation.Candidates {
		set[documentKey{nodeID: candidate.NodeID, version: candidate.ContentVersionID, build: candidate.BuildID}] = candidate.Path
	}
	results := report.Results[:0]
	for _, result := range report.Results {
		if currentPath, ok := set[documentKey{nodeID: result.Document.NodeID,
			version: result.Document.ContentVersionID, build: result.Document.BuildID}]; ok {
			result.Path = currentPath
			results = append(results, result)
		}
	}
	if len(results) != len(report.Results) {
		report.Truncated = true
	}
	for i := range results {
		results[i].Rank = i + 1
	}
	report.Results = results
	return report, nil
}

func searchCandidateIdentity(result Result) store.SearchCandidateIdentity {
	evidence := make([]store.SearchEvidenceIdentity, len(result.Evidence))
	for i, reference := range result.Evidence {
		evidence[i] = store.SearchEvidenceIdentity{NodeID: reference.NodeID, ContentVersionID: reference.ContentVersionID,
			Kind: reference.Kind, NodeName: reference.NodeName, VectorSpaceID: reference.VectorSpaceID,
			EmbeddingSetID: reference.EmbeddingSetID, InputGenerationID: reference.InputGenerationID,
			InputID: reference.InputID, InputKind: reference.InputKind, BuildID: reference.BuildID,
			SegmentID: reference.SegmentID, BlobHash: reference.BlobHash,
			SourceManifestChecksum: reference.SourceManifestChecksum}
	}
	return store.SearchCandidateIdentity{NodeID: result.Document.NodeID, BuildID: result.Document.BuildID,
		ContentVersionID: result.Document.ContentVersionID, Evidence: evidence}
}

func photoFusionBlob(scope store.SearchOptions, hash string) string {
	if scope.CollapsesPhotoDuplicates() {
		return hash
	}
	return ""
}

func (searcher *Searcher) searchBase(ctx context.Context, query Query) (Report, error) {
	requested := query.Mode
	switch requested {
	case ModeLexical, ModeAuto:
		return searcher.lexical(ctx, query, requested, Coverage{State: CoverageUnknown})
	case ModeSemantic:
		semantic, coverage, truncated, err := searcher.semantic(ctx, query)
		if err != nil {
			return Report{}, err
		}
		return laneReport(requested, ModeSemantic, coverage, semantic, truncated), nil
	case ModeHybrid:
		return searcher.hybrid(ctx, query, requested)
	}
	return Report{}, errors.New("unreachable retrieval mode")
}

func mergeVariantReports(reports []Report, limit int) (Report, error) {
	if len(reports) == 0 {
		return Report{}, errors.New("retrieval requires one query report")
	}
	if len(reports) == 1 {
		report := reports[0]
		if len(report.Results) > limit {
			report.Results = report.Results[:limit]
			report.Truncated = true
		}
		return report, nil
	}
	merged := reports[0]
	merged.Coverage = conservativeCoverage(reports)
	byDocument := make(map[DocumentIdentity]*Result)
	for _, report := range reports {
		if report.RequestedMode != merged.RequestedMode || report.ActualMode != merged.ActualMode {
			return Report{}, errors.New("query variants returned inconsistent retrieval modes")
		}
		if !slices.Equal(report.Degradations, merged.Degradations) {
			return Report{}, errors.New("query variants returned incompatible degradations")
		}
		merged.Truncated = merged.Truncated || report.Truncated
		for _, result := range report.Results {
			current := byDocument[result.Document]
			if current == nil {
				mergedResult := result
				mergedResult.Explanation = slices.Clone(result.Explanation)
				mergedResult.Evidence = slices.Clone(result.Evidence)
				byDocument[result.Document] = &mergedResult
				continue
			}
			current.Score += result.Score
			current.Explanation = append(current.Explanation, result.Explanation...)
			// ponytail: two lanes and eight variants bound this scan; use a set if those limits grow.
			for _, reference := range result.Evidence {
				if !slices.ContainsFunc(current.Evidence, func(existing EvidenceReference) bool {
					return reflect.DeepEqual(existing, reference)
				}) {
					current.Evidence = append(current.Evidence, reference)
				}
			}
		}
	}
	merged.Results = make([]Result, 0, len(byDocument))
	for _, result := range byDocument {
		merged.Results = append(merged.Results, *result)
	}
	slices.SortFunc(merged.Results, compareResults)
	if len(merged.Results) > limit {
		merged.Results = merged.Results[:limit]
		merged.Truncated = true
	}
	for index := range merged.Results {
		merged.Results[index].Rank = index + 1
	}
	return merged, nil
}

func compareResults(left, right Result) int {
	return cmp.Or(cmp.Compare(right.Score, left.Score),
		cmp.Compare(left.Document.VaultID, right.Document.VaultID),
		cmp.Compare(left.Document.NodeID, right.Document.NodeID),
		cmp.Compare(left.Document.ContentVersionID, right.Document.ContentVersionID), cmp.Compare(left.Document.BuildID, right.Document.BuildID))
}

func conservativeCoverage(reports []Report) Coverage {
	coverage := reports[0].Coverage
	complete := coverage.CompleteDocuments
	unknown, incomplete := coverage.State == CoverageUnknown, coverage.State == CoverageIncomplete
	for _, report := range reports[1:] {
		coverage.BindingRequired = coverage.BindingRequired || report.Coverage.BindingRequired
		coverage.ScopedDocuments = max(coverage.ScopedDocuments, report.Coverage.ScopedDocuments)
		complete = min(complete, report.Coverage.CompleteDocuments)
		unknown = unknown || report.Coverage.State == CoverageUnknown
		incomplete = incomplete || report.Coverage.State == CoverageIncomplete
	}
	if unknown {
		coverage.ScopedDocuments = 0
		coverage.CompleteDocuments = 0
		coverage.State = CoverageUnknown
		return coverage
	}
	coverage.CompleteDocuments = complete
	if incomplete || coverage.CompleteDocuments != coverage.ScopedDocuments {
		coverage.State = CoverageIncomplete
		return coverage
	}
	coverage.State = CoverageComplete
	return coverage
}

type semanticReleaseError struct {
	operation error
	release   error
}

func (failure *semanticReleaseError) Error() string {
	return fmt.Sprintf("%v; releasing semantic generation: %v", failure.operation, failure.release)
}

func (failure *semanticReleaseError) Unwrap() error { return failure.release }

func (searcher *Searcher) hybrid(ctx context.Context, query Query, requested Mode) (Report, error) {
	lexical, lexicalTruncated, err := searcher.collectLexical(ctx, query)
	if err != nil {
		return Report{}, err
	}
	semantic, coverage, semanticTruncated, err := searcher.semantic(ctx, query)
	if failure, ok := errors.AsType[*ModelNotReadyError](err); ok && ctx.Err() == nil {
		report := laneReport(requested, ModeLexical, Coverage{State: CoverageUnknown}, lexical, lexicalTruncated)
		report.Degradations = []Degradation{failure.KeywordNote()}
		return report, nil
	}
	if err != nil {
		return Report{}, err
	}
	return makeHybridReport(requested, coverage, lexical, semantic,
		lexicalTruncated || semanticTruncated, query.Limit)
}

func (searcher *Searcher) semantic(ctx context.Context, query Query) (_ []Candidate, coverage Coverage, truncated bool, retErr error) {
	backend, ok := searcher.backend.(SemanticBackend)
	if !ok || searcher.encoders == nil {
		return nil, Coverage{State: CoverageUnknown}, false, errors.New("semantic retrieval is not configured")
	}
	authority, err := backend.AcquireSemanticSearchAuthority(ctx,
		query.ProcessingProfileFingerprint, query.BindingID, searcher.owner,
		searcher.clock().UTC(), searcher.leaseDuration, query.Scope)
	if err != nil {
		return nil, Coverage{State: CoverageUnknown}, false, err
	}
	defer func() {
		if releaseErr := backend.ReleaseVectorIndexGeneration(context.WithoutCancel(ctx), authority.Lease.ID,
			authority.Lease.FencingToken, searcher.clock().UTC()); releaseErr != nil {
			if retErr == nil {
				retErr = releaseErr
			} else {
				retErr = &semanticReleaseError{operation: retErr, release: releaseErr}
			}
		}
	}()
	// Search reports coverage from final candidate revalidation.
	coverage = Coverage{BindingRequired: authority.BindingRequired, State: CoverageUnknown}
	if authority.ANNRows == nil && !authority.WholeSpace {
		return nil, coverage, false, errors.New("semantic search authority lacks source-fenced ANN rows")
	}
	if len(query.Scope.SelectedBuilds) != 0 && !authority.WholeSpace && len(authority.ANNRows) == 0 {
		return nil, coverage, false, ErrSelectedEmbeddingsUnavailable
	}
	provider, err := searcher.encoders.ResolveQueryEncoder(ctx, authority.VectorSpace.Descriptor)
	if err != nil {
		return nil, coverage, false, err
	}
	if provider == nil {
		return nil, coverage, false, errors.New("query encoder runtime is unavailable")
	}
	if !reflect.DeepEqual(provider.Descriptor(), authority.VectorSpace.Descriptor) {
		return nil, coverage, false, errors.New("query encoder does not reproduce the active vector-space descriptor")
	}
	if err := document.ValidateEmbeddingQueryCompatibility(authority.VectorSpace.Descriptor,
		provider.Descriptor()); err != nil {
		return nil, coverage, false, err
	}
	inputs := []document.EmbeddingInput{{Key: "query", Role: document.EmbeddingRoleQuery,
		Kind: document.EmbeddingInputQueryText, Text: query.Text}}
	if err := document.ValidateEmbeddingProviderRequest(provider, inputs, query.Authorization); err != nil {
		return nil, coverage, false, err
	}
	embedded, err := document.ExecuteEmbedding(ctx, provider, inputs, query.Authorization)
	if err != nil {
		return nil, coverage, false, err
	}
	stored := authority.Lease.Generation
	generation := leasedSemanticIndex(backend, authority)
	if generation == nil {
		return nil, coverage, false, errors.New("semantic authority lacks opened generation")
	}
	descriptor := authority.VectorSpace.Descriptor
	if generation.VectorSpaceID() != authority.VectorSpace.ID || generation.GenerationID() != stored.ID ||
		generation.Metric() != descriptor.Metric || generation.RowCount() != stored.RowCount {
		return nil, coverage, false, errors.New("leased vector generation is incompatible with active query authority")
	}
	if query.MinVectorScore != nil && descriptor.Metric == document.VectorMetricL2 {
		return nil, coverage, false, errors.New("minimum vector score requires cosine or dot_product metric")
	}
	queryVector := embedded.Vectors[0].Values
	// aboveMinimum drops the tail below the minimum score. It reports whether
	// it dropped anything: no later neighbor can then qualify either.
	aboveMinimum := func(neighbors []vectorindex.Neighbor) ([]vectorindex.Neighbor, bool) {
		if query.MinVectorScore == nil {
			return neighbors, false
		}
		kept := sort.Search(len(neighbors), func(i int) bool { return neighbors[i].Score < *query.MinVectorScore })
		return neighbors[:kept], kept < len(neighbors)
	}
	// A whole-space search reads a window of the nearest rows and widens it
	// only when resolution needs more, up to the most rows one search can
	// return. A source-fenced search scores every allowed row at once.
	var neighbors []vectorindex.Neighbor
	exhausted := true
	window := 0
	windowFor := func(want int) int {
		want = min(generation.RowCount(), want)
		if limit := generation.SearchLimit(); limit > 0 {
			want = min(want, limit)
		}
		return want
	}
	if authority.WholeSpace {
		window = windowFor(max(4*query.VectorLimit, 64))
		exhausted = window >= generation.RowCount()
		if window > 0 {
			neighbors, err = generation.Search(ctx, queryVector, window)
			if err == nil && len(neighbors) < window {
				exhausted = true
			}
		}
	} else {
		neighbors, err = generation.SearchRows(ctx, queryVector, authority.ANNRows)
	}
	if err != nil {
		return nil, coverage, false, err
	}
	var trimmed bool
	neighbors, trimmed = aboveMinimum(neighbors)
	exhausted = exhausted || trimmed
	candidates := make([]Candidate, 0, min(query.VectorLimit, len(neighbors)))
	seen := make(map[int64]struct{})
	passed := make(map[vectorindex.RowIdentity]struct{})
	pageLimit := query.VectorLimit
	for {
		seenBefore := len(seen)
		resolveLimit := pageLimit
		if len(candidates) == query.VectorLimit {
			// Candidates are full, but unread neighbors remain beyond the
			// current window: probe for a single additional eligible document
			// so truncated is accurate.
			resolveLimit = 1
		}
		resolution, err := backend.ResolveSemanticCandidates(ctx, query.ProcessingProfileFingerprint,
			query.BindingID, authority.InputKind, authority.VectorSpace.ID, stored.SourceManifestChecksum,
			neighbors, resolveLimit, query.Scope, seen)
		if err != nil {
			return nil, coverage, false, err
		}
		if resolution.SourceManifestChecksum != stored.SourceManifestChecksum {
			return nil, coverage, false, store.ErrVectorIndexSourceStale
		}
		truncated = truncated || resolution.Truncated
		for _, item := range resolution.Candidates {
			if len(candidates) == query.VectorLimit {
				truncated = true
				break
			}
			if _, duplicate := seen[item.NodeID]; duplicate {
				continue
			}
			seen[item.NodeID] = struct{}{}
			if item.VectorSpaceID != authority.VectorSpace.ID {
				return nil, coverage, false, errors.New("semantic result escaped the active vector space")
			}
			reference := EvidenceReference{Kind: "embedding", VaultID: item.VaultID,
				NodeID: item.NodeID, NodeRevision: item.NodeRevision, ContentVersionID: item.ContentVersionID,
				VectorSpaceID: item.VectorSpaceID, EmbeddingSetID: item.EmbeddingSetID,
				InputGenerationID: item.InputGenerationID, InputID: item.InputID,
				InputKind: item.InputKind, BuildID: item.MediaEvidence.BuildID,
				SourceManifestChecksum: resolution.SourceManifestChecksum}
			if item.InputKind == document.EmbeddingInputRenditionChunk && searcher.mediaEvidence != nil {
				input, err := searcher.mediaEvidence.resolveInput(ctx, item.MediaEvidence, item.InputID)
				if err != nil {
					if ctx.Err() != nil {
						return nil, coverage, false, ctx.Err()
					}
					// A damaged artifact invalidates this hit, not the other documents.
					truncated = true
					continue
				}
				item.Excerpt = input.excerpt
				reference.TimeSpan = input.span
			}
			identity := DocumentIdentity{VaultID: item.VaultID, NodeID: item.NodeID, ContentVersionID: item.ContentVersionID}
			if len(query.Scope.SelectedBuilds) != 0 {
				identity.BuildID = item.MediaEvidence.BuildID
			}
			candidates = append(candidates, Candidate{Document: identity, Lane: LaneSemantic,
				Rank: len(candidates) + 1, Score: item.Score, Path: item.Path, VectorSpaceID: item.VectorSpaceID,
				Excerpt: item.Excerpt, Evidence: []EvidenceReference{reference}, photoBlobHash: photoFusionBlob(query.Scope, item.BlobHash)})
		}
		if len(candidates) == query.VectorLimit && (truncated || exhausted) {
			break
		}
		if resolution.Truncated {
			if resolution.NextNeighbor < 0 || resolution.NextNeighbor >= len(neighbors) ||
				(resolution.NextNeighbor == 0 && len(seen) == seenBefore) {
				return nil, coverage, false, errors.New("semantic candidate page did not advance through neighbors")
			}
			for _, neighbor := range neighbors[:resolution.NextNeighbor] {
				passed[neighbor.RowIdentity] = struct{}{}
			}
			neighbors = neighbors[resolution.NextNeighbor:]
			pageLimit = min(pageLimit*2, document.MaxRetrievalCandidateLimit)
			continue
		}
		if exhausted {
			break
		}
		next := windowFor(window * 2)
		if next == window {
			// The index returns no more rows per search. Farther rows may
			// still match, so the result is truncated rather than complete.
			truncated = true
			break
		}
		// Resolution used the whole window without exhausting eligible rows:
		// widen it and continue past the rows already resolved.
		for _, neighbor := range neighbors {
			passed[neighbor.RowIdentity] = struct{}{}
		}
		window = next
		exhausted = window >= generation.RowCount()
		widened, err := generation.Search(ctx, queryVector, window)
		if err != nil {
			return nil, coverage, false, err
		}
		if len(widened) < window {
			exhausted = true
		}
		widened, trimmed := aboveMinimum(widened)
		exhausted = exhausted || trimmed
		neighbors = neighbors[:0]
		for _, neighbor := range widened {
			if _, done := passed[neighbor.RowIdentity]; !done {
				neighbors = append(neighbors, neighbor)
			}
		}
		if len(neighbors) == 0 && exhausted {
			break
		}
	}
	return candidates, coverage, truncated, nil
}

func normalizeQuery(query Query) (Query, error) {
	query.Text = strings.TrimSpace(query.Text)
	if query.Text == "" {
		return Query{}, errors.New("retrieval query text is required")
	}
	options, err := embedding.NormalizeSearchOptions(embedding.SearchOptions{
		Mode: embedding.SearchMode(query.Mode), CandidateLimit: query.Limit,
	})
	if err != nil {
		return Query{}, err
	}
	if query.Mode == "" {
		query.Mode = ModeAuto
	}
	query.Limit = options.CandidateLimit
	if query.LexicalLimit == 0 {
		query.LexicalLimit = query.Limit
	}
	if query.VectorLimit == 0 {
		query.VectorLimit = query.Limit
	}
	if query.LexicalLimit < 1 || query.LexicalLimit > document.MaxRetrievalCandidateLimit ||
		query.VectorLimit < 1 || query.VectorLimit > document.MaxRetrievalCandidateLimit {
		return Query{}, fmt.Errorf("retrieval lane limits must be between 1 and %d", document.MaxRetrievalCandidateLimit)
	}

	return query, nil
}

func (searcher *Searcher) collectLexical(ctx context.Context, query Query) ([]Candidate, bool, error) {
	hits, truncated, err := searcher.backend.SearchExplainedLexicalCandidates(ctx, query.Text, query.LexicalLimit, query.Scope, query.ContentFirst)
	if err != nil {
		return nil, false, err
	}
	if len(hits) > query.LexicalLimit {
		hits = hits[:query.LexicalLimit]
		truncated = true
	}
	candidates := make([]Candidate, len(hits))
	for index, hit := range hits {
		reference := EvidenceReference{Kind: hit.EvidenceKind, VaultID: searcher.backend.VaultID(),
			NodeID: hit.Node.ID, NodeRevision: hit.Node.Revision, ContentVersionID: hit.Node.CurrentVersionID,
			BuildID: hit.BuildID, SegmentID: hit.SegmentID, BlobHash: hit.BlobHash}
		if hit.EvidenceKind == "node_name" {
			reference.NodeName = hit.Node.Name
		}
		span, err := MediaTimeSpanFromLocator(hit.Locator)
		if err != nil {
			return nil, false, err
		}
		reference.TimeSpan = span
		candidates[index] = Candidate{Document: DocumentIdentity{VaultID: searcher.backend.VaultID(),
			NodeID: hit.Node.ID, ContentVersionID: hit.Node.CurrentVersionID}, Lane: LaneLexical,
			Rank: index + 1, Path: hit.Path, Excerpt: hit.Excerpt, photoBlobHash: photoFusionBlob(query.Scope, hit.Node.BlobHash),
			Evidence: []EvidenceReference{reference}}
		if len(query.Scope.SelectedBuilds) != 0 {
			candidates[index].Document.BuildID = hit.BuildID
		}
	}
	return candidates, truncated, nil
}

func laneReport(requested, actual Mode, coverage Coverage,
	candidates []Candidate, truncated bool,
) Report {
	results := make([]Result, len(candidates))
	for index, candidate := range candidates {
		contribution := 1 / float64(ReciprocalRankK+candidate.Rank)
		result := Result{Document: candidate.Document, Rank: index + 1, Score: contribution,
			Path: candidate.Path, Excerpt: candidate.Excerpt, Evidence: candidate.Evidence, rerankExcerpt: candidate.Excerpt,
			Explanation: []Contribution{{Lane: candidate.Lane, Rank: candidate.Rank,
				Contribution: contribution}}}
		if candidate.Lane == LaneLexical {
			result.LexicalRank = candidate.Rank
		} else {
			result.SemanticRank = candidate.Rank
		}
		results[index] = result
	}
	traceCode := TraceLexicalCandidates
	if actual == ModeSemantic {
		traceCode = TraceSemanticCandidates
	}
	return Report{RequestedMode: requested, ActualMode: actual, Coverage: coverage,
		Results: results, Truncated: truncated,
		Trace: []TraceEvent{{Code: traceCode, Count: len(results)}}}
}

func makeHybridReport(requested Mode, coverage Coverage, lexical, semantic []Candidate,
	upstreamTruncated bool, limit int,
) (Report, error) {
	results, fusedTruncated, err := FuseReciprocalRank(lexical, semantic, limit)
	if err != nil {
		return Report{}, err
	}
	return Report{RequestedMode: requested, ActualMode: ModeHybrid, Coverage: coverage,
		Results: results, Truncated: upstreamTruncated || fusedTruncated,
		Trace: []TraceEvent{{Code: TraceLexicalCandidates, Count: len(lexical)},
			{Code: TraceSemanticCandidates, Count: len(semantic)},
			{Code: TraceFusedCandidates, Count: len(results)}}}, nil
}

func (searcher *Searcher) lexical(ctx context.Context, query Query, requested Mode,
	coverage Coverage,
) (Report, error) {
	candidates, truncated, err := searcher.collectLexical(ctx, query)
	if err != nil {
		return Report{}, err
	}
	return laneReport(requested, ModeLexical, coverage, candidates, truncated), nil
}
