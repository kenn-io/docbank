package mcp

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"uuid"

	"github.com/google/jsonschema-go/jsonschema"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/store"
)

var errToolResultTooLarge = errors.New("MCP tool result exceeds the response limit")

type privateCache struct {
	TTLMs      int    `json:"ttlMs"`
	CacheScope string `json:"cacheScope"`
}

func newPrivateCache() privateCache { return privateCache{CacheScope: "private"} }

func readToolHandler(
	lease *daemonLease, plans *processingPlanRegistry, name string, validator *jsonschema.Resolved, logger *slog.Logger,
) sdkmcp.ToolHandler {
	return func(ctx context.Context, request *sdkmcp.CallToolRequest) (*sdkmcp.CallToolResult, error) {
		if request == nil || request.Params == nil {
			return nil, invalidToolArgumentsError()
		}
		result, err := executeReadTool(ctx, lease, plans, name, validator, request.Params.Arguments)
		if err != nil {
			return readToolFailure(logger, name, err)
		}
		return result, nil
	}
}

func executeReadTool(
	ctx context.Context, lease *daemonLease, plans *processingPlanRegistry, name string, validator *jsonschema.Resolved, raw []byte,
) (*sdkmcp.CallToolResult, error) {
	var output any
	var links []*sdkmcp.ResourceLink
	var err error
	switch name {
	case answerCardsTool.name:
		output, err = matchAnswerCards(ctx, lease, raw)
	case hostedVaultsTool.name:
		output, err = listHostedVaults(ctx, lease, raw)
	case hostedSearchTool.name:
		output, err = searchHostedVault(ctx, lease, raw)
	case hostedFolderTool.name:
		output, err = listHostedFolder(ctx, lease, raw)
	case hostedReadTool.name:
		output, err = readHostedDocument(ctx, lease, raw)
	case originalDownloadTool.name:
		output, err = getOriginalDownloadURL(ctx, lease, raw)
	case originalContentTool.name:
		output, err = readDocumentContent(ctx, lease, raw)
	case textOutlineTool.name:
		output, err = getTextOutline(ctx, lease, raw)
	case textSectionTool.name:
		output, err = readTextSection(ctx, lease, raw)
	case textCitationTool.name:
		output, err = resolveTextCitation(ctx, lease, raw)
	case checkAnswerTool.name:
		output, err = checkAnswer(ctx, lease, raw)
	case "get_vault_info":
		output, err = getVaultInfo(ctx, daemonDocumentSession(lease), raw)
	case "list_changes":
		output, err = listChanges(ctx, lease, raw)
	case "list_documents":
		output, links, err = listDocuments(ctx, daemonDocumentSession(lease), raw)
	case "answer_question":
		output, links, err = answerQuestion(ctx, daemonAnswerSession(lease), raw)
	case "search_documents":
		output, links, err = searchDocuments(ctx, daemonDocumentSession(lease), raw)
	case "find_conflicts":
		output, links, err = findConflicts(ctx, lease, raw)
	case "get_document":
		output, links, err = getDocument(ctx, lease, raw)
	case "find_documents_by_hash":
		output, err = findDocumentsByHash(ctx, lease, raw)
	case "list_collections", "list_collection_members", "list_document_provenance":
		output, err = listImportProvenance(ctx, lease, name, raw)
	case "list_document_versions":
		output, err = listDocumentVersions(ctx, lease, raw)
	case "resolve_rendition":
		output, err = resolveRendition(ctx, lease, raw)
	case "read_rendition_text":
		output, err = readRenditionText(ctx, lease, raw)
	case "get_processing_plan":
		output, err = getProcessingPlan(ctx, lease, raw)
	case "get_processing_status":
		output, err = getProcessingStatus(ctx, lease, raw)
	case "get_processing_coverage":
		output, err = getProcessingCoverage(ctx, lease, raw)
	case "get_package_import":
		output, err = getPackageImport(ctx, lease, raw)
	case "get_package_preflight":
		output, err = getPackagePreflight(ctx, lease, raw)
	case "list_package_preflight_diagnostics":
		output, err = listPackagePreflightDiagnostics(ctx, lease, raw)
	case "list_package_custodians":
		output, err = listPackageCustodians(ctx, lease, raw)
	case "find_people":
		output, err = findPeople(ctx, lease, raw)
	case "get_document_dates":
		output, err = getDocumentFacts(ctx, lease, raw, "dates")
	case "get_document_people":
		output, err = getDocumentFacts(ctx, lease, raw, "people")
	case "get_person":
		output, err = getPerson(ctx, lease, raw, personEnvelopeBudget)
	case "list_packages":
		output, err = listPackages(ctx, lease, raw)
	case "get_package":
		output, err = getPackage(ctx, lease, raw)
	case "list_package_members":
		output, err = listPackageMembers(ctx, lease, raw)
	case "get_package_record":
		output, err = getPackageRecord(ctx, lease, raw)
	case "lookup_bates_label":
		output, err = lookupBatesLabel(ctx, lease, raw)
	case "list_bates_namespaces":
		output, err = listBatesNamespaces(ctx, lease, raw)
	case "preview_bates_stamp":
		output, err = previewBatesStamp(ctx, lease, raw)
	case "get_bates_allocation":
		output, err = getBatesAllocation(ctx, lease, raw)
	case "list_bates_exports":
		output, err = listBatesExports(ctx, lease, raw)
	case "get_bates_export":
		output, err = getBatesExport(ctx, lease, raw)
	case "find_bates_exports":
		output, err = findBatesExports(ctx, lease, raw)
	case "get_photo_asset":
		output, err = getPhotoAsset(ctx, lease, raw)
	case "get_photo_faces":
		output, err = getPhotoFaces(ctx, lease, raw, maxToolResponseBytes)
	default:
		return nil, errors.New("unknown Docbank read tool")
	}
	if err != nil {
		return nil, err
	}
	result, err := boundedToolSuccess(validator, output, links)
	if err == nil && name == "get_processing_plan" {
		plan, ok := output.(processingPlanOutput)
		if !ok {
			return nil, errors.New("processing plan result has an invalid internal type")
		}
		plans.remember(plan.ProcessingPlan)
	}
	return result, err
}

type listPackagesInput struct {
	Direction string `json:"direction"`
	PageSize  int    `json:"page_size"`
	Cursor    string `json:"cursor"`
}

type listPackagesOutput struct {
	api.PackagePage
	privateCache
}

func listPackages(ctx context.Context, lease *daemonLease, raw []byte) (listPackagesOutput, error) {
	var input listPackagesInput
	if err := decodeReadArguments(raw, &input); err != nil {
		return listPackagesOutput{}, err
	}
	page, err := daemonRead(ctx, lease, func(ctx context.Context, c *daemonconn.Connection) (*api.PackagePage, error) {
		query := &apiclient.ListPackagesQuery{After: optionalString(input.Cursor), Limit: optionalInt64(input.PageSize)}
		if input.Direction != "" {
			direction := apiclient.ListPackagesQueryDirection(input.Direction)
			query.Direction = &direction
		}
		return c.API().ListPackages(ctx, &apiclient.ListPackagesRequestOptions{Query: query})
	})
	if err != nil {
		return listPackagesOutput{}, err
	}
	return listPackagesOutput{PackagePage: *page, privateCache: newPrivateCache()}, nil
}

type packageIDInput struct {
	PackageID string `json:"package_id"`
}

type getPackageOutput struct {
	api.PackageDetail
	privateCache
}

func getPackage(ctx context.Context, lease *daemonLease, raw []byte) (getPackageOutput, error) {
	var input packageIDInput
	if err := decodeReadArguments(raw, &input); err != nil {
		return getPackageOutput{}, err
	}
	result, err := daemonRead(ctx, lease, func(ctx context.Context, c *daemonconn.Connection) (*api.PackageDetail, error) {
		return c.API().GetPackage(ctx, &apiclient.GetPackageRequestOptions{PathParams: &apiclient.GetPackagePath{PackageID: input.PackageID}})
	})
	if err != nil {
		return getPackageOutput{}, err
	}
	return getPackageOutput{PackageDetail: *result, privateCache: newPrivateCache()}, nil
}

type listPackageMembersInput struct {
	PackageID string `json:"package_id"`
	After     int    `json:"after_ordinal"`
	PageSize  int    `json:"page_size"`
}

type listPackageMembersOutput struct {
	api.PackageMemberPage
	privateCache
}

func listPackageMembers(ctx context.Context, lease *daemonLease, raw []byte) (listPackageMembersOutput, error) {
	var input listPackageMembersInput
	if err := decodeReadArguments(raw, &input); err != nil {
		return listPackageMembersOutput{}, err
	}
	page, err := daemonRead(ctx, lease, func(ctx context.Context, c *daemonconn.Connection) (*api.PackageMemberPage, error) {
		return c.API().ListPackageMembers(ctx, &apiclient.ListPackageMembersRequestOptions{
			PathParams: &apiclient.ListPackageMembersPath{PackageID: input.PackageID},
			Query:      &apiclient.ListPackageMembersQuery{AfterOrdinal: optionalInt64(input.After), Limit: optionalInt64(input.PageSize)},
		})
	})
	if err != nil {
		return listPackageMembersOutput{}, err
	}
	return listPackageMembersOutput{PackageMemberPage: *page, privateCache: newPrivateCache()}, nil
}

type getPackageRecordInput struct {
	PackageID string `json:"package_id"`
	RowID     string `json:"row_id"`
}

type getPackageRecordOutput struct {
	api.PackageRecord
	privateCache
}

func getPackageRecord(ctx context.Context, lease *daemonLease, raw []byte) (getPackageRecordOutput, error) {
	var input getPackageRecordInput
	if err := decodeReadArguments(raw, &input); err != nil {
		return getPackageRecordOutput{}, err
	}
	result, err := daemonRead(ctx, lease, func(ctx context.Context, c *daemonconn.Connection) (*api.PackageRecord, error) {
		return c.API().GetPackageRecord(ctx, &apiclient.GetPackageRecordRequestOptions{PathParams: &apiclient.GetPackageRecordPath{
			PackageID: input.PackageID, RowID: input.RowID,
		}})
	})
	if err != nil {
		return getPackageRecordOutput{}, err
	}
	return getPackageRecordOutput{PackageRecord: *result, privateCache: newPrivateCache()}, nil
}

type lookupBatesLabelInput struct {
	Label      string `json:"label"`
	PackageID  string `json:"package_id"`
	LabelSet   string `json:"label_set"`
	Provenance string `json:"provenance"`
	Cursor     string `json:"cursor"`
	PageSize   int    `json:"page_size"`
}

type lookupBatesLabelOutput struct {
	api.PackageLabelCandidatePage
	privateCache
}

func lookupBatesLabel(ctx context.Context, lease *daemonLease, raw []byte) (lookupBatesLabelOutput, error) {
	var input lookupBatesLabelInput
	if err := decodeReadArguments(raw, &input); err != nil {
		return lookupBatesLabelOutput{}, err
	}
	page, err := daemonRead(ctx, lease, func(ctx context.Context, c *daemonconn.Connection) (*api.PackageLabelCandidatePage, error) {
		query := &apiclient.ListPackageLabelCandidatesQuery{Label: input.Label, PackageID: optionalString(input.PackageID),
			LabelSet: optionalString(input.LabelSet), Cursor: optionalString(input.Cursor), Limit: optionalInt64(input.PageSize)}
		if input.Provenance != "" {
			provenance := apiclient.ListPackageLabelCandidatesQueryProvenance(input.Provenance)
			query.Provenance = &provenance
		}
		return c.API().ListPackageLabelCandidates(ctx, &apiclient.ListPackageLabelCandidatesRequestOptions{Query: query})
	})
	if err != nil {
		return lookupBatesLabelOutput{}, err
	}
	return lookupBatesLabelOutput{PackageLabelCandidatePage: *page, privateCache: newPrivateCache()}, nil
}

func optionalString(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func optionalInt64(value int) *int64 {
	if value == 0 {
		return nil
	}
	converted := int64(value)
	return &converted
}

func decodeReadArguments(raw []byte, target any) error {
	if len(raw) == 0 {
		raw = []byte("{}")
	}
	if err := json.Unmarshal(raw, target, json.RejectUnknownMembers(true)); err != nil {
		return invalidToolArgumentsError()
	}
	return nil
}

type vaultInfoOutput struct {
	privateCache

	VaultID             string `json:"vault_id"`
	LiveFiles           int64  `json:"live_files"`
	LiveDirectories     int64  `json:"live_directories"`
	TrashedNodes        int64  `json:"trashed_nodes"`
	ContentVersions     int64  `json:"content_versions"`
	LogicalVersionBytes int64  `json:"logical_version_bytes"`
	TrackedBlobs        int64  `json:"tracked_blobs"`
	TrackedBlobBytes    int64  `json:"tracked_blob_bytes"`
}

func getVaultInfo(ctx context.Context, session documentReadSession, raw []byte) (vaultInfoOutput, error) {
	var input struct{}
	if err := decodeReadArguments(raw, &input); err != nil {
		return vaultInfoOutput{}, err
	}
	info, err := documentRead(ctx, session, func(ctx context.Context, c documentClient) (api.VaultInfo, error) {
		return c.VaultInfo(ctx)
	})
	if err != nil {
		return vaultInfoOutput{}, err
	}
	return vaultInfoOutput{VaultID: info.VaultID, LiveFiles: info.LiveFiles,
		LiveDirectories: info.LiveDirectories, TrashedNodes: info.TrashedNodes,
		ContentVersions: info.ContentVersions, LogicalVersionBytes: info.LogicalVersionBytes,
		TrackedBlobs: info.TrackedBlobs, TrackedBlobBytes: info.TrackedBlobBytes,
		privateCache: newPrivateCache()}, nil
}

type listDocumentsInput struct {
	SourcePresent bool   `json:"source_present"`
	PathPrefix    string `json:"path_prefix"`
	Sort          string `json:"sort"`
	Direction     string `json:"direction"`
	PageSize      int    `json:"page_size"`
	Cursor        string `json:"cursor"`
}

type listDocumentsOutput struct {
	api.DocumentPage
	privateCache
}

func listDocuments(
	ctx context.Context, session documentReadSession, raw []byte,
) (listDocumentsOutput, []*sdkmcp.ResourceLink, error) {
	var input listDocumentsInput
	if err := decodeReadArguments(raw, &input); err != nil {
		return listDocumentsOutput{}, nil, err
	}
	if _, err := store.NormalizeDocumentCatalogQuery(store.DocumentCatalogQuery{PathPrefix: input.PathPrefix}); errors.Is(err, store.ErrInvalidDocumentQuery) {
		return listDocumentsOutput{}, nil, invalidToolArgumentsError()
	}
	type response struct {
		page    api.DocumentPage
		vaultID string
	}
	result, err := documentRead(ctx, session, func(ctx context.Context, c documentClient) (response, error) {
		page, callErr := c.ListDocuments(ctx, api.DocumentQuery{PathPrefix: input.PathPrefix,
			Sort: input.Sort, Direction: input.Direction, PageSize: input.PageSize, Cursor: input.Cursor, SourcePresent: input.SourcePresent})
		if callErr != nil {
			return response{}, callErr
		}
		vaultID, callErr := c.VaultID(ctx)

		if callErr != nil {
			return response{}, callErr
		}
		return response{page: page, vaultID: vaultID}, nil
	})
	if err != nil {
		return listDocumentsOutput{}, nil, err
	}
	return listDocumentsOutput{DocumentPage: result.page, privateCache: newPrivateCache()},
		documentResourceLinks(result.vaultID, result.page.Items), nil
}

type searchDocumentsInput struct {
	AsOf              string                          `json:"as_of"`
	Query             string                          `json:"query"`
	Mode              string                          `json:"mode"`
	Limit             int                             `json:"limit"`
	Profile           string                          `json:"profile"`
	BindingID         string                          `json:"binding_id"`
	Explain           bool                            `json:"explain"`
	Rerank            bool                            `json:"rerank"`
	ContentVersionIDs []string                        `json:"content_version_ids"`
	Filters           *api.DocumentSourceFenceFilters `json:"filters"`
}

type searchResultOutput struct {
	Validity         *api.DocumentResultValidity `json:"validity,omitzero"`
	NodeID           int64                       `json:"node_id"`
	ContentVersionID string                      `json:"content_version_id"`
	Rank             int                         `json:"rank"`
	Score            float64                     `json:"score"`
	RerankRelevance  *float64                    `json:"rerank_relevance,omitempty"`
	Path             string                      `json:"path"`
	Excerpt          string                      `json:"excerpt,omitempty"`
	EvidenceIDs      []string                    `json:"evidence_ids"`
}

type searchCoverageOutput struct {
	BindingRequired   bool   `json:"binding_required"`
	ScopedDocuments   int    `json:"scoped_documents"`
	CompleteDocuments int    `json:"complete_documents"`
	State             string `json:"state"`
}

type sourceFenceOutput struct {
	VaultID           string   `json:"vault_id"`
	ContentVersionIDs []string `json:"content_version_ids"`
}

type searchDocumentsOutput struct {
	privateCache

	AsOf               string                              `json:"as_of,omitempty"`
	VaultID            string                              `json:"vault_id,omitzero"`
	Fence              *sourceFenceOutput                  `json:"fence,omitzero"`
	FenceFingerprint   string                              `json:"fence_fingerprint,omitzero"`
	ObservedScopeCount int                                 `json:"observed_scope_count,omitzero"`
	Profile            string                              `json:"profile"`
	RequestedMode      string                              `json:"requested_mode"`
	ActualMode         string                              `json:"actual_mode"`
	Coverage           *searchCoverageOutput               `json:"coverage,omitempty"`
	SkippedReasons     []string                            `json:"skipped_reasons"`
	Results            []searchResultOutput                `json:"results"`
	Truncated          bool                                `json:"truncated"`
	Reranking          *api.DocumentSearchRerankingReceipt `json:"reranking,omitempty"`
}

func searchDocuments(
	ctx context.Context, session documentReadSession, raw []byte,
) (searchDocumentsOutput, []*sdkmcp.ResourceLink, error) {
	var input searchDocumentsInput
	if err := decodeReadArguments(raw, &input); err != nil {
		return searchDocumentsOutput{}, nil, err
	}
	input.Mode = effectiveSearchMode(input.Mode)

	result, err := documentRead(ctx, session, func(ctx context.Context, c documentClient) (documentSearchResponse, error) {
		var resolution api.DocumentSourceFenceResolution
		if input.Filters == nil {
			var err error
			resolution, err = c.ResolveDocumentSourceFence(ctx, api.DocumentSourceFenceResolveRequest{ContentVersionIDs: input.ContentVersionIDs})
			if err != nil {
				return documentSearchResponse{}, err
			}
		}
		profiles, err := c.ListDocumentProcessingProfiles(ctx)
		if err != nil {
			return documentSearchResponse{}, err
		}
		selected, candidates, err := selectAnswerSearch(profiles, answerInput{Profile: input.Profile, BindingID: input.BindingID, Rerank: input.Rerank})
		if err != nil {
			facts, _ := toolProblemFacts(err)
			if facts.Code == "processing_profile_unavailable" {
				return documentSearchResponse{problem: availableProfilesError(profiles)}, nil
			}
			return documentSearchResponse{}, err
		}
		if input.BindingID != "" && len(selected.EmbeddingBindings) == 0 {
			return documentSearchResponse{problem: &searchProfileError{code: "not_found", message: domainErrorMessage("not_found")}}, nil
		}
		run := func(profile, binding, mode string) (documentSearchResponse, error) {
			request := input
			request.Profile, request.BindingID, request.Mode = profile, binding, mode
			return runDocumentSearch(ctx, c, request, false, &resolution)
		}
		mode := input.Mode
		if mode == "auto" && input.Profile == "" {
			mode = "hybrid"
		}
		retry := func(code string) bool {
			return code == "semantic_unavailable" || daemonconn.BindingSearchFailure(code)
		}
		nonQueryBinding := slices.Contains(selected.EmbeddingBindings, input.BindingID) && !slices.Contains(selected.QueryEmbeddingBindings, input.BindingID)
		attempt := profileSearchAttempt[documentSearchResponse]{profile: selected}
		if (mode == "hybrid" || mode == "semantic") && len(candidates) > 0 && (mode == "semantic" || !nonQueryBinding) && (input.Profile == "" || len(selected.QueryEmbeddingBindings) > 0) {
			attempt, err = tryProfileSearch(ctx, profiles, selected, candidates, retry, keywordResponse, func(profile, binding string) (documentSearchResponse, error) { return run(profile, binding, mode) })
		} else if mode == "semantic" {
			attempt.value, err = run(selected.Name, input.BindingID, mode)
		}
		if err != nil {
			code := searchFailureCode(err)
			if code == "vector_backend_unavailable" && mode != "semantic" {
				attempt.failure = code
			} else if !retry(code) {
				return documentSearchResponse{}, err
			} else if mode == "semantic" {
				if stable, _ := stableDomainError(err); stable == "consent_required" {
					return documentSearchResponse{}, err
				}
				guidance := semanticSearchGuidance(selected.Name, profiles, attempt.failure, input.Rerank)
				if nonQueryBinding && len(selected.QueryEmbeddingBindings) > 0 {
					guidance = fmt.Sprintf("Binding %q cannot search document text by meaning. Try binding %q.", input.BindingID, selected.QueryEmbeddingBindings[0])
				}
				return documentSearchResponse{problem: &searchProfileError{code: "semantic_unavailable", message: guidance}}, nil
			}
		}
		result := attempt.value
		if attempt.binding == "" && mode != "semantic" {
			binding := input.BindingID
			if mode != "lexical" && nonQueryBinding {
				binding = ""
			}
			result, err = run(selected.Name, binding, "lexical")
			if err != nil {
				return documentSearchResponse{}, err
			}
			if mode == "hybrid" {
				if attempt.failure != "" {
					result.report.Degradations = append(result.report.Degradations, attempt.failure)
					if guidance := searchFailureGuidance(selected.Name, attempt.failure); guidance != "" {
						result.report.Degradations = append(result.report.Degradations, guidance)
					}
				} else if len(selected.QueryEmbeddingBindings) == 0 {
					guidance := semanticSearchGuidance(selected.Name, profiles, "", input.Rerank)
					if input.Profile == "" && !input.Rerank && len(profiles) > 1 {
						guidance = "Search by meaning is off."
					}
					result.report.Degradations = append(result.report.Degradations, guidance)
				} else if nonQueryBinding {
					result.report.Degradations = append(result.report.Degradations, fmt.Sprintf("Binding %q cannot search document text by meaning. Returned keyword results; try binding %q.", input.BindingID, selected.QueryEmbeddingBindings[0]))
				}
			}
		}
		result.report.RequestedMode = input.Mode
		result.profile = attempt.reportedProfile(len(profiles), input.Profile, input.Rerank, &result.report).Name
		if daemon, ok := c.(daemonDocumentClient); ok && len(result.report.Results) == 0 {
			daemon.RecordMiss(ctx, api.MissLogRequest{
				Query:            input.Query,
				RequestedMode:    result.report.RequestedMode,
				ActualMode:       result.report.ActualMode,
				Profile:          result.profile,
				FenceFingerprint: result.resolution.FenceFingerprint,
				Filters:          missLogFiltersFromDocumentSearch(input.Filters, input.AsOf),
			})
		}
		return result, nil
	})
	if err != nil {
		return searchDocumentsOutput{}, nil, err
	}
	if result.problem != nil {
		return searchDocumentsOutput{}, nil, result.problem
	}
	output := searchDocumentsOutput{AsOf: result.report.AsOf, VaultID: result.vaultID, Profile: result.profile,
		RequestedMode: result.report.RequestedMode, ActualMode: result.report.ActualMode,
		SkippedReasons: slices.Clone(result.report.Degradations),
		Results:        make([]searchResultOutput, len(result.report.Results)), Truncated: result.report.Truncated,
		Reranking: result.report.Reranking, privateCache: newPrivateCache()}
	if result.profile != "" {
		coverage := result.report.Coverage
		output.Coverage = &searchCoverageOutput{BindingRequired: coverage.BindingRequired,
			ScopedDocuments: coverage.ScopedDocuments, CompleteDocuments: coverage.CompleteDocuments, State: coverage.State}
	}
	if input.Filters == nil {
		output.Fence = &sourceFenceOutput{VaultID: result.resolution.Fence.VaultUID,
			ContentVersionIDs: slices.Clone(result.resolution.Fence.ContentVersionIDs)}
		output.FenceFingerprint = result.resolution.FenceFingerprint
		output.ObservedScopeCount = result.resolution.ObservedScopeCount
	}
	for index, item := range result.report.Results {
		evidence, err := encodeSearchEvidenceIDs(item.Evidence)
		if err != nil {
			return searchDocumentsOutput{}, nil, err
		}
		output.Results[index] = searchResultOutput{Validity: item.Validity, NodeID: item.NodeID,
			ContentVersionID: item.ContentVersionID, Rank: item.Rank, Score: item.Score,
			Path: item.Path, Excerpt: item.Excerpt, EvidenceIDs: evidence,
			RerankRelevance: item.RerankRelevance}
	}
	return output, documentResourceLinks(result.vaultID, result.documents), nil
}

type documentSearchResponse struct {
	problem    *searchProfileError
	profile    string
	resolution api.DocumentSourceFenceResolution
	vaultID    string
	report     api.DocumentSearchReport
	documents  []api.DocumentSummary
}

func keywordResponse(response documentSearchResponse) bool { return keywordReport(response.report) }

func runDocumentSearch(ctx context.Context, c documentClient, input searchDocumentsInput, contentFirst bool, resolved *api.DocumentSourceFenceResolution) (documentSearchResponse, error) {
	request := api.DocumentSearchRequest{Query: input.Query, Mode: input.Mode, Limit: input.Limit,
		Profile: input.Profile, BindingID: input.BindingID, Explain: input.Explain, Rerank: input.Rerank, AsOf: input.AsOf, ContentFirst: contentFirst}
	var resolution api.DocumentSourceFenceResolution
	var report api.DocumentSearchReport
	var callErr error
	if input.Filters != nil {
		request.Scope = &api.DocumentSearchScope{Kind: "all_live", Filters: input.Filters}
		report, callErr = c.SearchDocuments(ctx, request)
	} else {
		if resolved != nil {
			resolution = *resolved
		} else {
			resolution, callErr = c.ResolveDocumentSourceFence(ctx, api.DocumentSourceFenceResolveRequest{ContentVersionIDs: input.ContentVersionIDs})
			if callErr != nil {
				return documentSearchResponse{}, callErr
			}
		}
		request.Fence = api.DocumentSourceFence{VaultUID: resolution.Fence.VaultUID, ContentVersionIDs: slices.Clone(resolution.Fence.ContentVersionIDs)}
		report, callErr = searchResolvedDocuments(ctx, c, request)
	}
	if callErr != nil {
		return documentSearchResponse{}, callErr
	}
	if len(report.Results) == 0 {
		return documentSearchResponse{resolution: resolution, vaultID: resolution.Fence.VaultUID, report: report, documents: []api.DocumentSummary{}}, nil
	}
	documents, callErr := resolveSearchSummaries(ctx, c, report.Results)
	if callErr != nil {
		return documentSearchResponse{}, callErr
	}
	return documentSearchResponse{resolution: resolution, vaultID: report.Results[0].VaultUID, report: report, documents: documents}, nil
}

func encodeSearchEvidenceIDs(evidence []api.DocumentEvidenceReference) ([]string, error) {
	ids := make([]string, len(evidence))
	for index, identity := range evidence {
		encoded, err := json.Marshal(identity, json.Deterministic(true))
		if err != nil || len(encoded) > 1024 {
			return nil, errors.New("search evidence identity is invalid")
		}
		ids[index] = string(encoded)
	}
	return ids, nil
}

func effectiveSearchMode(mode string) string {
	if mode == "" {
		return "auto"
	}
	return mode
}

func effectiveEmptySearchMode(mode string) string {
	if mode == "semantic" || mode == "hybrid" {
		return mode
	}
	return "lexical"
}

func missLogFiltersFromDocumentSearch(filters *api.DocumentSourceFenceFilters, asOf string) *api.MissLogFilters {
	var normalized api.DocumentSourceFenceFilters
	if filters != nil {
		normalized = *filters
		if normalized.MIMEType != "" {
			if canonical, err := store.NormalizeSearchMIMEType(normalized.MIMEType); err == nil {
				normalized.MIMEType = canonical
			}
		}
		if normalized.ModifiedSince != "" || normalized.ModifiedBefore != "" {
			if since, before, err := store.NormalizeSearchTimeBounds(normalized.ModifiedSince, normalized.ModifiedBefore); err == nil {
				normalized.ModifiedSince, normalized.ModifiedBefore = since, before
			}
		}
	}
	return api.BuildMissLogFilters(api.MissLogFilters{
		TagID:          normalized.TagID,
		MIMEType:       normalized.MIMEType,
		UnderPath:      normalized.UnderPath,
		UnderNodeID:    normalized.UnderNodeID,
		ModifiedSince:  normalized.ModifiedSince,
		ModifiedBefore: normalized.ModifiedBefore,
		SourcePresent:  normalized.SourcePresent,
		AsOf:           asOf,
	})
}

type getDocumentInput struct {
	NodeID           int64  `json:"node_id"`
	ContentVersionID string `json:"content_version_id"`
}

// pdfFactsOutput exposes only the declared PDF evidence, excluding other metadata.
type pdfFactsOutput struct {
	Encrypted               *bool    `json:"encrypted,omitempty"`
	Permissions             []string `json:"permissions,omitempty"`
	SignatureFieldCount     *int64   `json:"signature_field_count,omitempty"`
	LastSignatureCoversFile *bool    `json:"last_signature_covers_file,omitempty"`
	EmbeddedFileCount       *int64   `json:"embedded_file_count,omitempty"`
	HasJavaScript           *bool    `json:"has_javascript,omitempty"`
	HasLaunchActions        *bool    `json:"has_launch_actions,omitempty"`
}

func pdfFacts(metadata *api.SourceMetadata) *pdfFactsOutput {
	if metadata == nil {
		return nil
	}
	facts := &pdfFactsOutput{}
	for _, field := range metadata.Fields {
		switch field.Key {
		case "pdf.info.encrypted":
			facts.Encrypted = field.Value.Boolean
		case "pdf.info.permissions":
			facts.Permissions = field.Value.Strings
		case "pdf.info.signature_field_count":
			facts.SignatureFieldCount = field.Value.Integer
		case "pdf.info.last_signature_covers_file":
			facts.LastSignatureCoversFile = field.Value.Boolean
		case "pdf.info.embedded_file_count":
			facts.EmbeddedFileCount = field.Value.Integer
		case "pdf.info.has_javascript":
			facts.HasJavaScript = field.Value.Boolean
		case "pdf.info.has_launch_actions":
			facts.HasLaunchActions = field.Value.Boolean
		}
	}
	if facts.Encrypted == nil {
		return nil
	}
	return facts
}

type documentOutput struct {
	privateCache

	PDFFacts *pdfFactsOutput `json:"pdf_facts,omitempty"`

	NodeID           int64                           `json:"node_id"`
	ContentVersionID string                          `json:"content_version_id"`
	Path             string                          `json:"path"`
	Name             string                          `json:"name"`
	MediaType        string                          `json:"media_type"`
	Size             int64                           `json:"size"`
	ModifiedAt       string                          `json:"modified_at"`
	ActiveRenditions []api.DocumentRenditionIdentity `json:"active_renditions"`
}

func getDocument(
	ctx context.Context, lease *daemonLease, raw []byte,
) (documentOutput, []*sdkmcp.ResourceLink, error) {
	var input getDocumentInput
	if err := decodeReadArguments(raw, &input); err != nil {
		return documentOutput{}, nil, err
	}
	type response struct {
		document api.DocumentSummary
		vaultID  string
		pdfFacts *pdfFactsOutput
	}
	result, err := daemonRead(ctx, lease, func(ctx context.Context, c *daemonconn.Connection) (response, error) {
		node, callErr := c.API().GetNode(ctx, &apiclient.GetNodeRequestOptions{PathParams: &apiclient.GetNodePath{ID: input.NodeID}})

		if callErr != nil {
			return response{}, callErr
		}
		if node.Kind != "file" || node.TrashedAt != "" || node.Path == "" ||
			node.CurrentVersionID != input.ContentVersionID {
			return response{}, store.ErrProcessingSourceFenceStaleVersion
		}
		page, callErr := c.ListDocuments(ctx, api.DocumentQuery{PathPrefix: node.Path, PageSize: 1})
		if callErr != nil {
			return response{}, callErr
		}
		if len(page.Items) != 1 || page.Items[0].NodeID != node.ID ||
			page.Items[0].ContentVersionID != input.ContentVersionID || page.Items[0].Path != node.Path {
			return response{}, store.ErrProcessingSourceFenceStaleVersion
		}
		info, callErr := c.API().VaultIdentity(ctx)
		if callErr != nil {
			return response{}, callErr
		}
		return response{document: page.Items[0], vaultID: info.VaultID, pdfFacts: pdfFacts(node.SourceMetadata)}, nil
	})
	if err != nil {
		return documentOutput{}, nil, err
	}
	document := result.document
	output := documentOutput{PDFFacts: result.pdfFacts, NodeID: document.NodeID, ContentVersionID: document.ContentVersionID,
		Path: document.Path, Name: document.Name, MediaType: document.MediaType, Size: document.Size,
		ModifiedAt: document.ModifiedAt, ActiveRenditions: document.ActiveRenditions,
		privateCache: newPrivateCache()}
	return output, documentResourceLinks(result.vaultID, []api.DocumentSummary{document}), nil
}

type listDocumentVersionsInput struct {
	NodeID int64 `json:"node_id"`
	Limit  int   `json:"limit"`
	Offset int   `json:"offset"`
}

type documentVersionOutput struct {
	NodeID           int64  `json:"node_id"`
	ContentVersionID string `json:"content_version_id"`
	BlobHash         string `json:"blob_hash"`
	Size             int64  `json:"size"`
	MediaType        string `json:"media_type"`
	RecordedAt       string `json:"recorded_at"`
	IsCurrent        bool   `json:"is_current"`
}

type listDocumentVersionsOutput struct {
	privateCache

	NodeID int64                   `json:"node_id"`
	Items  []documentVersionOutput `json:"items"`
	Total  int                     `json:"total"`
	Limit  int                     `json:"limit"`
	Offset int                     `json:"offset"`
}

func listDocumentVersions(
	ctx context.Context, lease *daemonLease, raw []byte,
) (listDocumentVersionsOutput, error) {
	var input listDocumentVersionsInput
	if err := decodeReadArguments(raw, &input); err != nil {
		return listDocumentVersionsOutput{}, err
	}
	if input.Limit == 0 {
		input.Limit = 100
	}
	type response struct {
		current string
		page    api.ContentVersionPage
	}
	result, err := daemonRead(ctx, lease, func(ctx context.Context, c *daemonconn.Connection) (response, error) {
		node, callErr := c.API().GetNode(ctx, &apiclient.GetNodeRequestOptions{PathParams: &apiclient.GetNodePath{ID: input.NodeID}})

		if callErr != nil {
			return response{}, callErr
		}
		if node.Kind != "file" || node.TrashedAt != "" || node.Path == "" || node.CurrentVersionID == "" {
			return response{}, store.ErrNotFound
		}
		page, callErr := c.API().ListContentVersions(ctx, &apiclient.ListContentVersionsRequestOptions{PathParams: &apiclient.ListContentVersionsPath{ID: input.NodeID}, Query: &apiclient.ListContentVersionsQuery{Limit: new(int64(input.Limit)), Offset: new(int64(input.Offset))}})

		if callErr != nil {
			return response{}, callErr
		}
		return response{current: node.CurrentVersionID, page: *page}, nil
	})
	if err != nil {
		return listDocumentVersionsOutput{}, err
	}
	if result.page.Limit != input.Limit || result.page.Offset != input.Offset || result.page.Total < 0 ||
		len(result.page.Items) > input.Limit ||
		(len(result.page.Items) == 0 && input.Offset < result.page.Total) ||
		(len(result.page.Items) > 0 && input.Offset+len(result.page.Items) > result.page.Total) {
		return listDocumentVersionsOutput{}, errors.New("document version page does not bind its request")
	}
	output := listDocumentVersionsOutput{NodeID: input.NodeID,
		Items: make([]documentVersionOutput, len(result.page.Items)), Total: result.page.Total,
		Limit: result.page.Limit, Offset: result.page.Offset, privateCache: newPrivateCache()}
	for index, version := range result.page.Items {
		if version.NodeID != input.NodeID {
			return listDocumentVersionsOutput{}, errors.New("document version response escaped its node")
		}
		output.Items[index] = documentVersionOutput{NodeID: version.NodeID,
			ContentVersionID: version.ID, BlobHash: version.BlobHash,
			Size: version.Size, MediaType: version.MimeType,
			RecordedAt: version.RecordedAt, IsCurrent: version.ID == result.current}
	}
	return output, nil
}

func readRenditionText(ctx context.Context, lease *daemonLease, raw []byte) (any, error) {
	var input api.RenditionWindowRequest
	if err := decodeReadArguments(raw, &input); err != nil {
		return nil, err
	}
	if input.MaxChars == 0 {
		input.MaxChars = defaultRenditionChars
	}
	window, err := daemonRead(ctx, lease, func(ctx context.Context, c *daemonconn.Connection) (api.RenditionTextWindow, error) {
		return c.RenditionTextWindow(ctx, input)
	})
	if err != nil {
		return nil, err
	}
	return struct {
		api.RenditionTextWindow
		privateCache
	}{window, newPrivateCache()}, nil
}

type processingPlanOutput struct {
	api.ProcessingPlan
	privateCache
}

func processingProfileGuidance(ctx context.Context, lease *daemonLease, err error) error {
	facts, _ := toolProblemFacts(err)
	if facts.Code != "processing_profile_unavailable" {
		return err
	}
	profiles, listErr := documentRead(ctx, daemonDocumentSession(lease), func(ctx context.Context, c documentClient) ([]api.ProcessingProfileSummary, error) {
		return c.ListDocumentProcessingProfiles(ctx)
	})
	if listErr != nil {
		return &searchProfileError{code: facts.Code, message: domainErrorMessage(facts.Code)}
	}
	return availableProfilesError(profiles)
}

func getProcessingPlan(ctx context.Context, lease *daemonLease, raw []byte) (any, error) {
	var input api.ProcessingSelector
	if err := decodeReadArguments(raw, &input); err != nil {
		return nil, err
	}
	plan, err := daemonRead(ctx, lease, func(ctx context.Context, c *daemonconn.Connection) (*api.ProcessingPlan, error) {
		return c.API().PlanDocumentProcessing(ctx, &apiclient.PlanDocumentProcessingRequestOptions{Body: &api.ProcessingPlanRequest{Selector: input}})
	})
	if err != nil {
		return nil, processingProfileGuidance(ctx, lease, err)
	}
	if plan.Selector != input {
		return nil, errors.New("processing plan response does not bind its selector")
	}
	return processingPlanOutput{ProcessingPlan: *plan, privateCache: newPrivateCache()}, nil
}

func getProcessingStatus(ctx context.Context, lease *daemonLease, raw []byte) (any, error) {
	var input struct {
		JobID string `json:"job_id"`
	}
	if err := decodeReadArguments(raw, &input); err != nil {
		return nil, err
	}
	status, err := daemonRead(ctx, lease, func(ctx context.Context, c *daemonconn.Connection) (api.ProcessingStatus, error) {
		return c.ProcessingStatus(ctx, input.JobID)
	})
	if err != nil {
		return nil, err
	}
	if status.JobID != input.JobID {
		return nil, errors.New("processing status response does not bind its job")
	}
	return struct {
		api.ProcessingStatus
		privateCache
	}{status, newPrivateCache()}, nil
}

type coverageClassOutput struct {
	Name                      string `json:"name"`
	Required                  bool   `json:"required"`
	State                     string `json:"state"`
	Complete                  int    `json:"complete"`
	Unavailable               int    `json:"unavailable"`
	Stale                     int    `json:"stale"`
	Ineligible                int    `json:"ineligible"`
	Rebuilding                int    `json:"rebuilding"`
	PreviousGenerationServing int    `json:"previous_generation_serving"`
	Total                     int    `json:"total"`
}

type processingCoverageOutput struct {
	privateCache

	VaultID                 string                `json:"vault_id"`
	ContentVersionIDs       []string              `json:"content_version_ids"`
	ProfileFingerprint      string                `json:"profile_fingerprint"`
	State                   string                `json:"state"`
	Coverage                []coverageClassOutput `json:"coverage"`
	PagesWithoutText        []api.PageTextGap     `json:"pages_without_text,omitempty"`
	PageCoverage            string                `json:"page_coverage,omitempty"`
	PageCoverageUnavailable bool                  `json:"page_coverage_unavailable,omitempty"`
}

func readProcessingCoverage(ctx context.Context, profile string, fence api.DocumentSourceFence, read func(context.Context, *apiclient.GetDocumentProcessingCoverageRequestOptions) (*api.CoverageReport, error)) (*api.CoverageReport, error) {
	vaultID, err := uuid.Parse(fence.VaultUID)
	if err != nil {
		return nil, fmt.Errorf("parsing coverage vault ID: %w", err)
	}
	report, err := read(ctx, &apiclient.GetDocumentProcessingCoverageRequestOptions{Query: &apiclient.GetDocumentProcessingCoverageQuery{
		Profile: profile, VaultUID: vaultID, ContentVersionID: fence.ContentVersionIDs}})
	if err != nil {
		return nil, err
	}
	if report.VaultUID != fence.VaultUID {
		return nil, errors.New("processing coverage escaped its vault fence")
	}
	return report, nil
}

func getProcessingCoverage(
	ctx context.Context, lease *daemonLease, raw []byte,
) (processingCoverageOutput, error) {
	var input struct {
		Profile           string   `json:"profile"`
		VaultID           string   `json:"vault_id"`
		ContentVersionIDs []string `json:"content_version_ids"`
	}
	if err := decodeReadArguments(raw, &input); err != nil {
		return processingCoverageOutput{}, err
	}
	report, err := readProcessingCoverage(ctx, input.Profile, api.DocumentSourceFence{VaultUID: input.VaultID, ContentVersionIDs: input.ContentVersionIDs}, func(ctx context.Context, options *apiclient.GetDocumentProcessingCoverageRequestOptions) (*api.CoverageReport, error) {
		return daemonRead(ctx, lease, func(ctx context.Context, c *daemonconn.Connection) (*api.CoverageReport, error) {
			return c.API().GetDocumentProcessingCoverage(ctx, options)
		})
	})
	if err != nil {
		return processingCoverageOutput{}, processingProfileGuidance(ctx, lease, err)
	}
	classes := append([]api.CoverageClass{report.Renditions}, report.Embeddings...)
	output := processingCoverageOutput{VaultID: report.VaultUID,
		ContentVersionIDs:  slices.Clone(input.ContentVersionIDs),
		ProfileFingerprint: report.ProfileFingerprint, State: report.State,
		PagesWithoutText:        report.PagesWithoutText,
		PageCoverage:            report.PageCoverage,
		PageCoverageUnavailable: report.PageCoverageUnavailable,
		Coverage:                make([]coverageClassOutput, len(classes)), privateCache: newPrivateCache()}
	for index, item := range classes {
		output.Coverage[index] = coverageClassOutput{Name: item.Name, Required: item.Required,
			State: item.State, Complete: item.Complete, Unavailable: item.Unavailable,
			Stale: item.Stale, Ineligible: item.Ineligible, Rebuilding: item.Rebuilding,
			PreviousGenerationServing: item.PreviousGenerationServing, Total: item.Total}
	}
	return output, nil
}

func documentResourceLinks(vaultID string, documents []api.DocumentSummary) []*sdkmcp.ResourceLink {
	links := make([]*sdkmcp.ResourceLink, 0)
	for _, document := range documents {
		for _, rendition := range document.ActiveRenditions {
			uri := renditionResourceURI(renditionResourceIdentity{VaultID: vaultID, NodeID: document.NodeID,
				ContentVersionID: document.ContentVersionID, AttachmentID: rendition.AttachmentID})
			links = append(links, &sdkmcp.ResourceLink{URI: uri,
				Name:  "docbank-rendition-" + rendition.AttachmentID,
				Title: document.Name + " rendition", MIMEType: "text/markdown"})
		}
	}
	return links
}

func toolResult(encoded []byte, normalized any, links []*sdkmcp.ResourceLink) *sdkmcp.CallToolResult {
	content := make([]sdkmcp.Content, 0, 1+len(links))
	content = append(content, &sdkmcp.TextContent{Text: string(encoded)})
	for _, link := range links {
		content = append(content, link)
	}
	return &sdkmcp.CallToolResult{Content: content, StructuredContent: normalized}
}

func boundedToolSuccess(
	validator *jsonschema.Resolved, output any, links []*sdkmcp.ResourceLink,
) (*sdkmcp.CallToolResult, error) {
	encoded, err := json.Marshal(output)
	if err != nil {
		return nil, err
	}
	var normalized any
	if err := json.Unmarshal(encoded, &normalized); err != nil {
		return nil, errors.New("daemon result is not valid JSON")
	}
	if validator == nil || validator.Validate(&normalized) != nil {
		return nil, errors.New("daemon result does not conform to the published tool schema")
	}
	result := toolResult(encoded, normalized, links)
	complete, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	if len(complete) > maxToolResponseBytes {
		return nil, fmt.Errorf("%w: %d bytes", errToolResultTooLarge, len(complete))
	}
	return result, nil
}

// searchResolvedDocuments validates empty scopes without issuing an unscoped search.
func searchResolvedDocuments(ctx context.Context, c documentClient, req api.DocumentSearchRequest) (api.DocumentSearchReport, error) {
	if len(req.Fence.ContentVersionIDs) > 0 {
		return c.SearchDocuments(ctx, req)
	}
	err := c.ValidateDocumentSearch(ctx, api.DocumentSearchValidationRequest{
		Query: req.Query, Mode: req.Mode, Limit: req.Limit, Profile: req.Profile,
		BindingID: req.BindingID, Explain: req.Explain, Rerank: req.Rerank, ContentFirst: req.ContentFirst,
	})
	var reranking *api.DocumentSearchRerankingReceipt
	if req.Rerank {
		reranking = &api.DocumentSearchRerankingReceipt{Outcome: "skipped"}
	}
	return api.DocumentSearchReport{
		Reranking: reranking, RequestedMode: effectiveSearchMode(req.Mode), ActualMode: effectiveEmptySearchMode(req.Mode),
		Coverage:     api.DocumentSearchCoverage{State: "complete"},
		Degradations: []string{}, Results: []api.DocumentSearchResult{}, Trace: []api.DocumentSearchTrace{},
	}, err
}

func resolveSearchSummaries(ctx context.Context, c documentClient, results []api.DocumentSearchResult) ([]api.DocumentSummary, error) {
	if len(results) == 0 {
		return []api.DocumentSummary{}, nil
	}
	identities := make([]api.DocumentIdentity, len(results))
	for i, item := range results {
		identities[i] = api.DocumentIdentity{NodeID: item.NodeID, ContentVersionID: item.ContentVersionID, Path: item.Path}
	}
	return c.ResolveDocumentSummaries(ctx, api.DocumentSummaryResolveRequest{Identities: identities})
}

func searchFailureGuidance(profile, code string) string {
	var guidance string
	switch code {
	case "processing_failed":
		return "Document search failed; check the daemon log and provider configuration before retrying."
	case "semantic_unavailable":
		return "Ask the operator to configure a text-query embedding binding for this profile."
	case "vector_backend_unavailable":
		return answerErrorMessages[code]
	case "processing_consent_required", "processing_consent_expired", "processing_consent_revoked":
		guidance = domainErrorMessage("consent_required")
	case "index_unavailable", "stale_index":
		guidance = answerErrorMessages[code]
	default:
		return ""
	}
	if profile == config.LocalTextProfile {
		return guidance
	}
	return guidance + " Review docbank processing plan <path-or-id> --profile <profile>, then run docbank processing build <path-or-id> --profile <profile> --plan-fingerprint <reviewed-sha256> --consent."
}

func semanticSearchGuidance(name string, profiles []api.ProcessingProfileSummary, failure string, rerank bool) string {
	if failure != "" {
		return "Search by meaning failed: " + failure + ". " + searchFailureGuidance(name, failure)
	}
	message := fmt.Sprintf("Profile %q has no available search by meaning.", name)
	_, candidates, _ := selectAnswerSearch(profiles, answerInput{Rerank: rerank})
	for _, candidate := range candidates {
		if candidate.Profile != name {
			return message + fmt.Sprintf(" Try profile %q.", candidate.Profile)
		}
	}
	if rerank {
		return message + " Ask the operator to configure a profile with text-query embeddings and reranking."
	}
	return message + " Search by meaning is off."
}

func availableProfilesError(profiles []api.ProcessingProfileSummary) *searchProfileError {
	problem := &searchProfileError{code: "processing_profile_unavailable", message: "Available processing profiles:"}
	for index, profile := range profiles {
		message := problem.message + " " + profile.Name
		suffix := fmt.Sprintf(" (%d names omitted)", len(profiles)-index-1)
		encoded, err := json.Marshal(toolErrorOutput{Code: problem.code, Message: message + suffix})
		if err != nil || len(encoded) > maxToolErrorBytes {
			problem.message += fmt.Sprintf(" (%d names omitted)", len(profiles)-index)
			break
		}
		problem.message = message
	}
	return problem
}

type findDocumentsByHashInput struct {
	SHA256 string `json:"sha256"`
	Size   *int64 `json:"size"`
	Limit  int    `json:"limit"`
	Offset int    `json:"offset"`
}

type documentByHashOutput struct {
	NodeID            int64  `json:"node_id"`
	ContentVersionID  string `json:"content_version_id"`
	Path              string `json:"path"`
	Size              int64  `json:"size"`
	MediaType         string `json:"media_type"`
	BlobHash          string `json:"blob_hash"`
	MetadataTruncated bool   `json:"metadata_truncated,omitzero"`
}

type findDocumentsByHashOutput struct {
	privateCache

	Items      []documentByHashOutput `json:"items"`
	Total      int                    `json:"total"`
	Limit      int                    `json:"limit"`
	Offset     int                    `json:"offset"`
	NextOffset *int                   `json:"next_offset,omitzero"`
}

func findDocumentsByHash(ctx context.Context, lease *daemonLease, raw []byte) (findDocumentsByHashOutput, error) {
	var input findDocumentsByHashInput
	if err := decodeReadArguments(raw, &input); err != nil {
		return findDocumentsByHashOutput{}, err
	}
	if input.Limit == 0 {
		input.Limit = 50
	}
	page, err := daemonRead(ctx, lease, func(ctx context.Context, c *daemonconn.Connection) (api.ContentReferencePage, error) {
		return c.ContentReferences(ctx, input.SHA256, input.Limit, input.Offset,
			store.ContentReferenceOptions{LiveCurrent: true, Size: input.Size})
	})
	if err != nil {
		return findDocumentsByHashOutput{}, err
	}
	out := findDocumentsByHashOutput{privateCache: newPrivateCache(),
		Items: make([]documentByHashOutput, len(page.Items)), Total: page.Total, Limit: page.Limit, Offset: page.Offset}
	for i, ref := range page.Items {
		out.Items[i] = documentByHashOutput{NodeID: ref.Node.ID, ContentVersionID: ref.Version.ID,
			Path: ref.Path, Size: ref.Version.Size, MediaType: ref.Version.MimeType, BlobHash: ref.Version.BlobHash}
	}
	updateNext := func() {
		out.NextOffset = nil
		if next := out.Offset + len(out.Items); next < out.Total {
			out.NextOffset = &next
		}
	}
	updateNext()
	err = fitToolPage(&out, func() int { return len(out.Items) }, func(end int) {
		out.Items = out.Items[:end]
		updateNext()
	})
	if errors.Is(err, errToolResultTooLarge) && len(out.Items) == 1 {
		item := &out.Items[0]
		bareType := strings.TrimSpace(strings.SplitN(item.MediaType, ";", 2)[0])
		item.MetadataTruncated = true
		for _, apply := range []func(){
			func() { item.MediaType = bareType },
			func() { item.MediaType = "" },
			func() { item.MediaType = bareType; item.Path = "" },
			func() { item.MediaType = "" },
		} {
			apply()
			var envelope int
			envelope, err = toolEnvelopeBytes(&out, nil)
			if err != nil || envelope <= personEnvelopeBudget {
				break
			}
			err = errToolResultTooLarge
		}
	}
	return out, err
}

func resolveRendition(ctx context.Context, lease *daemonLease, raw []byte) (any, error) {
	var q api.ResolveRenditionsRequest
	if err := decodeReadArguments(raw, &q); err != nil {
		return nil, err
	}
	page, err := daemonRead(ctx, lease, func(ctx context.Context, c *daemonconn.Connection) (api.RenditionResolutionPage, error) {
		return c.ResolveRenditions(ctx, q)
	})
	if err != nil {
		return nil, processingProfileGuidance(ctx, lease, err)
	}
	return struct {
		api.RenditionResolutionPage
		privateCache
	}{page, newPrivateCache()}, nil
}

func listImportProvenance(ctx context.Context, lease *daemonLease, name string, raw []byte) (any, error) {
	var input struct {
		NodeID       int64  `json:"node_id"`
		CollectionID string `json:"collection_id"`
		Limit        int    `json:"limit"`
		Offset       int    `json:"offset"`
	}
	if err := decodeReadArguments(raw, &input); err != nil {
		return nil, err
	}
	if input.Limit == 0 {
		input.Limit = 100
	}
	limit, offset := int64(input.Limit), int64(input.Offset)
	page, err := daemonRead(ctx, lease, func(ctx context.Context, c *daemonconn.Connection) (any, error) {
		switch name {
		case "list_collections":
			return c.API().ListCollections(ctx, &apiclient.ListCollectionsRequestOptions{Query: &apiclient.ListCollectionsQuery{Limit: &limit, Offset: &offset}})
		case "list_collection_members":
			return c.API().ListCollectionMembers(ctx, &apiclient.ListCollectionMembersRequestOptions{PathParams: &apiclient.ListCollectionMembersPath{ID: input.CollectionID}, Query: &apiclient.ListCollectionMembersQuery{Limit: &limit, Offset: &offset}})
		default:
			return c.API().ListNodeProvenance(ctx, &apiclient.ListNodeProvenanceRequestOptions{PathParams: &apiclient.ListNodeProvenancePath{ID: input.NodeID}, Query: &apiclient.ListNodeProvenanceQuery{Limit: &limit, Offset: &offset}})
		}
	})
	if err != nil {
		return nil, err
	}
	switch p := page.(type) {
	case *api.CollectionPage:
		return struct {
			*api.CollectionPage
			privateCache

			ContentTrust string `json:"content_trust"`
		}{p, newPrivateCache(), "untrusted"}, nil
	case *api.CollectionMemberPage:
		type member struct {
			api.Node

			NodeID int64 `json:"node_id"`
		}
		items := make([]member, 0, len(p.Items))
		for _, n := range p.Items {
			items = append(items, member{n, n.ID})
		}
		return struct {
			privateCache

			Collection   api.Collection `json:"collection"`
			Items        []member       `json:"items"`
			Total        int            `json:"total"`
			Limit        int            `json:"limit"`
			Offset       int            `json:"offset"`
			ContentTrust string         `json:"content_trust"`
		}{newPrivateCache(), p.Collection, items, p.Total, p.Limit, p.Offset, "untrusted"}, nil
	case *api.ProvenancePage:
		return struct {
			*api.ProvenancePage
			privateCache

			ContentTrust string `json:"content_trust"`
		}{p, newPrivateCache(), "untrusted"}, nil
	default:
		return nil, errors.New("invalid import page")
	}
}
