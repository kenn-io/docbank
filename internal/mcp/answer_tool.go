package mcp

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
)

// answerContentExcerpt admits only an excerpt from the lexical content lane.
// A name hit can be fused with embedding evidence, so an excerpt alone is not
// sufficient evidence that its text came from document content.
func answerContentExcerpt(result api.DocumentSearchResult) bool {
	if result.Excerpt == "" {
		return false
	}
	for _, evidence := range result.Evidence {
		if answerContentKind(evidence.Kind) {
			return true
		}
	}
	return false
}

func answerContentKind(kind string) bool {
	return kind == "rendition_segment" || kind == "content_blob"
}

type answerInput struct {
	Question          string                          `json:"question"`
	Terms             []string                        `json:"terms"`
	ContentVersionIDs []string                        `json:"content_version_ids"`
	Filters           *api.DocumentSourceFenceFilters `json:"filters"`
	Profile           string                          `json:"profile"`
	BindingID         string                          `json:"binding_id"`
	Limit             int                             `json:"limit"`
	Rerank            bool                            `json:"rerank"`
	MaxPassageBytes   int                             `json:"max_passage_bytes"`
}

type answerProfile struct {
	Name        string `json:"name"`
	Fingerprint string `json:"fingerprint"`
}
type answerCitation struct {
	NodeID           int64  `json:"node_id"`
	ContentVersionID string `json:"content_version_id"`
}
type answerReceipt struct {
	QuestionSHA256      string                              `json:"question_sha256"`
	ExecutedQuerySHA256 string                              `json:"executed_query_sha256,omitempty"`
	TermsSHA256         string                              `json:"terms_sha256,omitempty"`
	SearchExecuted      bool                                `json:"search_executed"`
	ObservedScopeCount  int                                 `json:"observed_scope_count"`
	VaultID             string                              `json:"vault_id,omitempty"`
	FenceFingerprint    string                              `json:"fence_fingerprint,omitempty"`
	Profile             *answerProfile                      `json:"profile,omitempty"`
	BindingID           string                              `json:"binding_id,omitempty"`
	VectorSpaceIDs      []string                            `json:"vector_space_ids"`
	RequestedMode       string                              `json:"requested_mode,omitempty"`
	ActualMode          string                              `json:"actual_mode,omitempty"`
	Degradations        []string                            `json:"degradations"`
	Coverage            *api.DocumentSearchCoverage         `json:"coverage,omitempty"`
	Reranking           *api.DocumentSearchRerankingReceipt `json:"reranking,omitempty"`
	CitedVersions       []answerCitation                    `json:"cited_versions"`
}
type answerPageGap struct {
	ContentVersionID string   `json:"content_version_id"`
	Pages            [][2]int `json:"pages"`
}

type answerOutput struct {
	privateCache

	PagesWithoutText        []answerPageGap `json:"pages_without_text,omitempty"`
	OmittedPageGapDocuments int             `json:"omitted_page_gap_documents"`

	Status           AnswerStatus    `json:"status"`
	CoverageComplete bool            `json:"coverage_complete"`
	CoverageReasons  []string        `json:"coverage_reasons"`
	SemanticFailure  string          `json:"semantic_failure,omitempty"`
	Passages         []AnswerPassage `json:"passages"`
	PassageBytes     int             `json:"passage_bytes"`
	OmittedPassages  int             `json:"omitted_passages"`
	Leads            []AnswerLead    `json:"leads"`
	OmittedLeads     int             `json:"omitted_leads"`
	OmittedLinks     int             `json:"omitted_links"`
	Receipt          answerReceipt   `json:"receipt"`
}

type answerClient interface {
	documentClient
	GetPDFPageCoverage(ctx context.Context, fence api.DocumentSourceFence) (api.CoverageReport, error)
}

type answerReadSession func(context.Context, func(context.Context, answerClient) error) error

func daemonAnswerSession(lease *daemonLease) answerReadSession {
	return daemonClientSession(lease, func(c *daemonconn.Connection) answerClient { return daemonDocumentClient{c} })
}

func (c daemonDocumentClient) GetPDFPageCoverage(ctx context.Context, fence api.DocumentSourceFence) (api.CoverageReport, error) {
	report, err := readProcessingCoverage(ctx, processing.PDFTextProfileName, fence, func(ctx context.Context, options *apiclient.GetDocumentProcessingCoverageRequestOptions) (*api.CoverageReport, error) {
		return c.API().GetDocumentProcessingCoverage(ctx, options)
	})
	if err != nil {
		return api.CoverageReport{}, err
	}
	return *report, nil
}

var answerErrorMessages = map[string]string{
	"processing_unavailable":         "The requested processing profile is unavailable.",
	"processing_profile_unavailable": "The requested processing profile is unavailable.",
	"reranking_unavailable":          "The processing profile has no configured reranking provider; ask the operator to configure it.",
	"reranking_failed":               "Document reranking failed; check the daemon log before retrying.",
	"stale_index":                    "The selected index needs rebuilding.",
	"index_unavailable":              "The selected index needs building.",
	"vector_backend_unavailable":     "Semantic search requires pgvector 0.8.0 or later in PostgreSQL; install pgvector, grant the application login USAGE on the pgvector extension schema if it is in a custom schema, and rerun owner setup and runtime grants.",
}

func selectAnswerSearch(profiles []api.ProcessingProfileSummary, input answerInput) (api.ProcessingProfileSummary, []daemonconn.SearchCandidate, error) {
	if input.Profile == "" && len(profiles) > 1 {
		configured := slices.DeleteFunc(slices.Clone(profiles), func(p api.ProcessingProfileSummary) bool { return p.Name == processing.PDFTextProfileName })
		if len(configured) > 0 {
			profiles = configured
		}
	}
	if len(profiles) == 0 {
		return api.ProcessingProfileSummary{}, nil, api.NewError(http.StatusServiceUnavailable, "processing_unavailable", "no processing profiles available")
	}
	if input.Profile == "" && input.Rerank {
		profiles = slices.DeleteFunc(slices.Clone(profiles), func(p api.ProcessingProfileSummary) bool { return !p.RerankingAvailable })
		if len(profiles) == 0 {
			return api.ProcessingProfileSummary{}, nil, api.NewError(http.StatusServiceUnavailable, "reranking_unavailable", "no reranking profiles available")
		}
	}
	selected := profiles[0]
	candidates := daemonconn.AutomaticSearchCandidates(profiles)
	if input.Profile != "" {
		found := false
		for _, p := range profiles {
			if p.Name == input.Profile {
				selected = p
				found = true
				break
			}
		}
		if !found {
			return selected, nil, api.NewError(http.StatusUnprocessableEntity, "processing_profile_unavailable", "processing profile is not configured")
		}
		if input.BindingID != "" {
			candidates = []daemonconn.SearchCandidate{{Profile: input.Profile, Binding: input.BindingID}}
		} else {
			candidates = slices.DeleteFunc(candidates, func(candidate daemonconn.SearchCandidate) bool {
				return candidate.Profile != selected.Name
			})
			if len(candidates) > 1 {
				candidates = candidates[:1]
			}
		}
	}
	return selected, candidates, nil
}

func answerQuestion(ctx context.Context, session answerReadSession, raw []byte) (answerOutput, []*sdkmcp.ResourceLink, error) {
	var input answerInput
	if err := decodeReadArguments(raw, &input); err != nil {
		return answerOutput{}, nil, err
	}
	if input.Limit == 0 {
		input.Limit = 20
	}
	if input.MaxPassageBytes == 0 {
		input.MaxPassageBytes = 12288
	}
	hash := sha256.Sum256([]byte(input.Question))
	out := answerOutput{privateCache: newPrivateCache(), CoverageReasons: []string{}, Passages: []AnswerPassage{}, Leads: []AnswerLead{}, Receipt: answerReceipt{QuestionSHA256: hex.EncodeToString(hash[:]), VectorSpaceIDs: []string{}, Degradations: []string{}, CitedVersions: []answerCitation{}}}
	type response struct {
		fence        api.DocumentSourceFenceResolution
		profile      api.ProcessingProfileSummary
		binding      string
		report       api.DocumentSearchReport
		hits         []api.DocumentSearchResult
		failure      string
		executed     bool
		truncated    bool
		documents    []api.DocumentSummary
		pageCoverage api.CoverageReport
	}
	var daemon daemonDocumentClient
	result, err := documentRead(ctx, session, func(ctx context.Context, c answerClient) (response, error) {
		filters := input.Filters
		if filters == nil && len(input.ContentVersionIDs) == 0 {
			filters = &api.DocumentSourceFenceFilters{}
		}
		fence, err := c.ResolveDocumentSourceFence(ctx, api.DocumentSourceFenceResolveRequest{ContentVersionIDs: input.ContentVersionIDs, Filters: filters})
		if err != nil {
			return response{}, err
		}
		profiles, err := c.ListDocumentProcessingProfiles(ctx)
		if err != nil {
			return response{}, err
		}
		selected, candidates, err := selectAnswerSearch(profiles, input)
		if err != nil {
			return response{}, err
		}
		run := func(query, profile, binding, mode string, rerank bool) (api.DocumentSearchReport, error) {
			return searchResolvedDocuments(ctx, c, api.DocumentSearchRequest{Query: query, Mode: mode, Profile: profile, BindingID: binding, Limit: input.Limit, Rerank: rerank, ContentFirst: true, Fence: api.DocumentSourceFence{VaultUID: fence.Fence.VaultUID, ContentVersionIDs: fence.Fence.ContentVersionIDs}})
		}
		attempt, err := tryProfileSearch(ctx, profiles, selected, candidates, func(code string) bool {
			return input.Profile == "" && daemonconn.BindingSearchFailure(code)
		}, keywordReport, func(profile, binding string) (api.DocumentSearchReport, error) {
			return run(input.Question, profile, binding, "hybrid", input.Rerank)
		})
		if err != nil {
			code := searchFailureCode(err)
			if input.Profile != "" {
				return response{}, err
			}
			if code == "vector_backend_unavailable" {
				attempt.failure = code
			} else if !daemonconn.BindingSearchFailure(code) {
				return response{}, err
			}
		}
		report, selected, binding, failure := attempt.value, attempt.profile, attempt.binding, attempt.failure
		if binding == "" {
			report, err = run(input.Question, selected.Name, "", "lexical", input.Rerank)
			if err != nil {
				return response{}, err
			}
		}
		hits := report.Results
		truncated := report.Truncated
		if len(input.Terms) > 0 {
			reports := make([]api.DocumentSearchReport, 0, len(input.Terms))
			for _, term := range input.Terms {
				termsReport, termsErr := run(term, selected.Name, "", "lexical", false)
				if termsErr != nil {
					return response{}, termsErr
				}
				reports = append(reports, termsReport)
				truncated = truncated || termsReport.Truncated
			}
			var mergeTruncated bool
			hits, mergeTruncated = mergeAnswerSearchResults(hits, reports, input.Limit)
			truncated = truncated || mergeTruncated
		}
		uniqueResults := make([]api.DocumentSearchResult, 0, len(hits))
		seenDocuments := make(map[api.DocumentIdentity]struct{}, len(hits))
		for _, item := range hits {
			identity := api.DocumentIdentity{NodeID: item.NodeID, ContentVersionID: item.ContentVersionID, Path: item.Path}
			if _, exists := seenDocuments[identity]; exists {
				continue
			}
			seenDocuments[identity] = struct{}{}
			uniqueResults = append(uniqueResults, item)
		}
		docs, err := resolveSearchSummaries(ctx, c, uniqueResults)
		if err != nil {
			return response{}, err
		}
		var pageCoverage api.CoverageReport
		if len(fence.Fence.ContentVersionIDs) > 0 {
			pageCoverage, err = c.GetPDFPageCoverage(ctx, api.DocumentSourceFence{VaultUID: fence.Fence.VaultUID, ContentVersionIDs: fence.Fence.ContentVersionIDs})
			if err != nil {
				if canceled := contextCancellation(ctx, err); canceled != nil {
					return response{}, canceled
				}
				pageCoverage.PageCoverageUnavailable = true
			}
		}
		daemon, _ = c.(daemonDocumentClient)
		if len(fence.Fence.ContentVersionIDs) > 0 {
			selected = attempt.reportedProfile(len(profiles), input.Profile, input.Rerank, &report)
		}
		return response{fence: fence, profile: selected, binding: binding, report: report, hits: hits, failure: failure, executed: len(fence.Fence.ContentVersionIDs) > 0, truncated: truncated, documents: docs, pageCoverage: pageCoverage}, nil
	})
	if err != nil {
		if code, count := stableDomainError(err); code == "scope_too_large" {
			out.Status = AnswerStatusIncompleteCoverage
			out.CoverageReasons = append(out.CoverageReasons, "scope_too_large")
			out.Receipt.ObservedScopeCount = count
			return out, nil, nil
		}
		return answerOutput{}, nil, err
	}
	for _, gap := range result.pageCoverage.PagesWithoutText {
		item := answerPageGap{ContentVersionID: gap.ContentVersionID}
		for _, page := range gap.Pages {
			if len(item.Pages) > 0 && item.Pages[len(item.Pages)-1][1]+1 == page {
				item.Pages[len(item.Pages)-1][1] = page
			} else {
				item.Pages = append(item.Pages, [2]int{page, page})
			}
		}
		out.PagesWithoutText = append(out.PagesWithoutText, item)
	}
	out.Receipt.ObservedScopeCount = result.fence.ObservedScopeCount
	out.Receipt.VaultID = result.fence.Fence.VaultUID
	out.Receipt.FenceFingerprint = result.fence.FenceFingerprint
	out.Receipt.BindingID = result.binding
	out.Receipt.SearchExecuted = result.executed
	if result.executed {
		executedHash := sha256.Sum256([]byte(strings.TrimSpace(input.Question)))
		out.Receipt.ExecutedQuerySHA256 = hex.EncodeToString(executedHash[:])
		if len(input.Terms) > 0 {
			termsHashInput, err := json.Marshal(input.Terms)
			if err != nil {
				return answerOutput{}, nil, err
			}
			termsHash := sha256.Sum256(termsHashInput)
			out.Receipt.TermsSHA256 = hex.EncodeToString(termsHash[:])
		}
	}
	out.Receipt.RequestedMode = result.report.RequestedMode
	out.Receipt.ActualMode = result.report.ActualMode
	out.Receipt.Degradations = result.report.Degradations
	if out.Receipt.Degradations == nil {
		out.Receipt.Degradations = []string{}
	}
	coverage := result.report.Coverage
	if result.profile.Name != "" {
		out.Receipt.Profile = &answerProfile{Name: result.profile.Name, Fingerprint: result.profile.Fingerprint}
		out.Receipt.Coverage = &coverage
	}
	out.Receipt.Reranking = result.report.Reranking
	out.CoverageComplete = (result.report.ActualMode == "semantic" || result.report.ActualMode == "hybrid") && coverage.State == "complete"
	if result.binding == "" || (result.report.ActualMode != "semantic" && result.report.ActualMode != "hybrid") {
		if result.executed {
			out.CoverageReasons = append(out.CoverageReasons, "semantic_unavailable")
			out.SemanticFailure = result.failure
			if result.failure == "vector_backend_unavailable" {
				out.Receipt.Degradations = append(out.Receipt.Degradations, result.failure)
			}
		}
	}
	// An empty resolved scope was validated without searching. There are no
	// documents whose embeddings could be missing, even without a binding.
	if !result.executed {
		out.CoverageComplete = true
	}
	if out.Receipt.Coverage != nil && coverage.State != "complete" {
		out.CoverageReasons = append(out.CoverageReasons, "embeddings_incomplete")
	}
	if len(out.PagesWithoutText) > 0 {
		out.CoverageComplete = false
		out.CoverageReasons = append(out.CoverageReasons, "pages_without_text")
	}
	if result.pageCoverage.PageCoverageUnavailable {
		out.CoverageComplete = false
		out.CoverageReasons = append(out.CoverageReasons, "page_coverage_unavailable")
	}
	if result.pageCoverage.PageCoverage == "partial" {
		out.CoverageComplete = false
		out.CoverageReasons = append(out.CoverageReasons, "page_coverage_incomplete")
	}
	if result.truncated {
		out.CoverageReasons = append(out.CoverageReasons, "retrieval_truncated")
	}
	for _, item := range result.hits {
		ids, err := encodeSearchEvidenceIDs(item.Evidence)
		if err != nil {
			return answerOutput{}, nil, err
		}
		if answerContentExcerpt(item) {
			out.Passages = append(out.Passages, AnswerPassage{NodeID: item.NodeID, ContentVersionID: item.ContentVersionID, Path: item.Path, Rank: item.Rank, Text: item.Excerpt, TextBytes: len(item.Excerpt), EvidenceIDs: ids, Relevance: item.RerankRelevance})
		} else {
			out.Leads = append(out.Leads, AnswerLead{NodeID: item.NodeID, ContentVersionID: item.ContentVersionID, Path: item.Path, Rank: item.Rank, EvidenceIDs: ids, Relevance: item.RerankRelevance})
		}
	}
	out.Passages, out.PassageBytes, out.OmittedPassages = BudgetAnswerPassages(out.Passages, input.MaxPassageBytes)
	if len(out.Leads) > 20 {
		out.OmittedLeads = len(out.Leads) - 20
		out.Leads = out.Leads[:20]
	}
	if len(out.Leads) > 0 || out.OmittedLeads > 0 {
		out.CoverageReasons = append(out.CoverageReasons, "passage_text_unavailable")
	}
	linksFor := func(retained map[answerCitation]bool) []*sdkmcp.ResourceLink {
		docs := make([]api.DocumentSummary, 0, len(retained))
		for _, d := range result.documents {
			if retained[answerCitation{d.NodeID, d.ContentVersionID}] {
				docs = append(docs, d)
			}
		}
		return documentResourceLinks(result.fence.Fence.VaultUID, docs)
	}
	linkLimit := -1
	for {
		if (out.OmittedPassages > 0 || out.OmittedLeads > 0) && !slices.Contains(out.CoverageReasons, "retrieval_truncated") {
			out.CoverageReasons = append(out.CoverageReasons, "retrieval_truncated")
		}
		out.Receipt.VectorSpaceIDs = out.Receipt.VectorSpaceIDs[:0]
		spaces := map[string]bool{}
		retained := map[answerCitation]bool{}
		for _, p := range out.Passages {
			retained[answerCitation{p.NodeID, p.ContentVersionID}] = true
		}
		for _, l := range out.Leads {
			retained[answerCitation{l.NodeID, l.ContentVersionID}] = true
		}
		for _, item := range result.hits {
			if !slices.ContainsFunc(out.Passages, func(p AnswerPassage) bool { return p.Rank == item.Rank }) && !slices.ContainsFunc(out.Leads, func(l AnswerLead) bool { return l.Rank == item.Rank }) {
				continue
			}
			for _, evidence := range item.Evidence {
				if evidence.VectorSpaceID != "" {
					spaces[evidence.VectorSpaceID] = true
				}
			}
		}
		for space := range spaces {
			out.Receipt.VectorSpaceIDs = append(out.Receipt.VectorSpaceIDs, space)
		}
		slices.Sort(out.Receipt.VectorSpaceIDs)
		out.Receipt.CitedVersions = out.Receipt.CitedVersions[:0]
		for _, p := range out.Passages {
			out.Receipt.CitedVersions = append(out.Receipt.CitedVersions, answerCitation{p.NodeID, p.ContentVersionID})
		}
		slices.SortFunc(out.Receipt.CitedVersions, func(a, b answerCitation) int {
			if n := cmp.Compare(a.NodeID, b.NodeID); n != 0 {
				return n
			}
			return cmp.Compare(a.ContentVersionID, b.ContentVersionID)
		})
		out.Receipt.CitedVersions = slices.Compact(out.Receipt.CitedVersions)
		omitted := out.OmittedPassages > 0 || out.OmittedLeads > 0 || result.truncated
		out.Status = ClassifyAnswer(AnswerEvidence{Passages: out.Passages, Leads: out.Leads}, out.CoverageComplete, omitted)
		links := linksFor(retained)
		if linkLimit < 0 {
			linkLimit = len(links)
		}
		if linkLimit < len(links) {
			out.OmittedLinks = len(links) - linkLimit
			links = links[:linkLimit]
		} else {
			out.OmittedLinks = 0
		}
		envelope, err := toolEnvelopeBytes(out, links)
		if err != nil {
			return answerOutput{}, nil, err
		}
		if envelope <= maxToolResponseBytes-(4<<10) {
			if daemon.Connection != nil && len(result.hits) == 0 {
				requestedMode := result.report.RequestedMode
				if result.failure != "" {
					requestedMode = "hybrid"
				}
				daemon.RecordMiss(ctx, api.MissLogRequest{
					Query:            input.Question,
					RequestedMode:    requestedMode,
					ActualMode:       result.report.ActualMode,
					Profile:          result.profile.Name,
					FenceFingerprint: result.fence.FenceFingerprint,
					Filters:          missLogFiltersFromDocumentSearch(input.Filters, ""),
				})
			}
			return out, links, nil
		}
		if len(out.PagesWithoutText) > 0 {
			out.PagesWithoutText = out.PagesWithoutText[:len(out.PagesWithoutText)-1]
			out.OmittedPageGapDocuments++
			if !slices.Contains(out.CoverageReasons, "page_coverage_incomplete") {
				out.CoverageReasons = append(out.CoverageReasons, "page_coverage_incomplete")
			}
			continue
		}
		if len(links) > 0 {
			linkLimit = len(links) / 2
			continue
		}
		if len(out.Leads) > 0 {
			out.Leads = out.Leads[:len(out.Leads)-1]
			out.OmittedLeads++
			linkLimit = -1
			continue
		}
		if len(out.Passages) > 0 {
			p := out.Passages[len(out.Passages)-1]
			out.PassageBytes -= len(p.Text)
			out.Passages = out.Passages[:len(out.Passages)-1]
			out.OmittedPassages++
			linkLimit = -1
			continue
		}
		return answerOutput{}, nil, fmt.Errorf("%w: answer receipt", errToolResultTooLarge)
	}
}

type profileSearchAttempt[T any] struct {
	value            T
	profile          api.ProcessingProfileSummary
	binding, failure string
}

// reportedProfile keeps the daemon's execution profile separate from the
// provenance of lexical hits. An automatic keyword search can read text
// across profiles; the first profile's embedding coverage does not describe it.
func (a profileSearchAttempt[T]) reportedProfile(count int, requested string, rerank bool, report *api.DocumentSearchReport) api.ProcessingProfileSummary {
	if count > 1 && requested == "" && !rerank && a.binding == "" && report.ActualMode == "lexical" {
		report.Degradations = append(report.Degradations, "keyword_only_across_profiles")
		return api.ProcessingProfileSummary{}
	}
	return a.profile
}

func searchFailureCode(err error) string {
	facts, _ := toolProblemFacts(err)
	if facts.Code != "" {
		return facts.Code
	}
	if errors.Is(err, store.ErrVectorIndexBackendUnavailable) {
		return "vector_backend_unavailable"
	}
	return ""
}

// tryProfileSearch shares candidate order while callers decide retry and fallback policy.
func tryProfileSearch[T any](ctx context.Context, profiles []api.ProcessingProfileSummary, selected api.ProcessingProfileSummary, candidates []daemonconn.SearchCandidate, retry func(string) bool, keywordOnly func(T) bool, run func(string, string) (T, error)) (profileSearchAttempt[T], error) {
	attempt := profileSearchAttempt[T]{profile: selected}
	var held *profileSearchAttempt[T]
	var err, firstErr error
	for _, candidate := range candidates {
		attempt.value, err = run(candidate.Profile, candidate.Binding)
		if err == nil {
			found := attempt.answeredBy(profiles, candidate)
			if !keywordOnly(attempt.value) {
				return found, nil
			}
			held = cmp.Or(held, &found)
			continue
		}
		if ctx.Err() != nil {
			return attempt, ctx.Err()
		}
		facts, _ := toolProblemFacts(err)
		if !retry(facts.Code) {
			return attempt.orHeld(held, err)
		}
		if attempt.failure == "" {
			attempt.failure, firstErr = facts.Code, err
		}
	}
	return attempt.orHeld(held, firstErr)
}

// answeredBy records which candidate produced the value.
func (a profileSearchAttempt[T]) answeredBy(profiles []api.ProcessingProfileSummary, candidate daemonconn.SearchCandidate) profileSearchAttempt[T] {
	for _, profile := range profiles {
		if profile.Name == candidate.Profile {
			a.profile = profile
			break
		}
	}
	a.binding = candidate.Binding
	return a
}

// orHeld prefers a held keyword answer to a later failure, except a rejected
// credential.
func (a profileSearchAttempt[T]) orHeld(held *profileSearchAttempt[T], err error) (profileSearchAttempt[T], error) {
	if facts, _ := toolProblemFacts(err); held != nil && facts.Code != "unauthorized" {
		return *held, nil
	}
	return a, err
}

// keywordReport identifies a hybrid request the daemon answered with keywords alone.
func keywordReport(report api.DocumentSearchReport) bool { return report.ActualMode == "lexical" }
