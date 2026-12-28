package main

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/mcp"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/kit/tui/termtext"
)

const (
	defaultSearchLimit = 50
	maxSearchLimit     = 1000
)

var (
	searchLimit          int
	searchJSON           bool
	searchAgent          bool
	searchFuzzy          bool
	searchSourcePresent  bool
	searchPDFFilter      string
	searchTag            string
	searchMIME           string
	searchUnder          string
	searchSince          string
	searchBefore         string
	searchMode           string
	searchProfile        string
	searchBinding        string
	searchSourceVersions []string
	searchExplain        bool
	searchSimilarTo      string
	searchVersion        string
	searchRerank         bool
	searchAsOf           string
)

type documentSearchCLIOptions struct {
	AsOf              string
	Mode              string
	Profile           string
	BindingID         string
	ContentVersionIDs []string
	Limit             int
	Explain           bool
	Rerank            bool
	JSON              bool
	Agent             bool
}

var searchVault vaultFlags

var searchCmd = &cobra.Command{
	Example: `  docbank search invoice 2026 --agent
  docbank search merger plan --under /cases/acme --json
  docbank search --tag urgent
  docbank search invocie --fuzzy --modified-since 2026-01-01T00:00:00Z`,
	Long:    mcp.CLISearchHelp,
	GroupID: groupSearch,
	Use:     "search [<query>...]",
	Short:   "Find files and folders by name, text, tag, type, folder, or date",
	RunE: func(cmd *cobra.Command, args []string) (retErr error) {
		if cmd.Flags().Changed("under") && searchUnder == "" {
			return usageError(errors.New("--under must not be empty"))
		}
		if searchAgent && searchJSON {
			return usageError(errors.New("--agent and --json are mutually exclusive"))
		}
		if err := searchVault.validate(); err != nil {
			return err
		}
		if searchVault.provider != "" {
			for _, flag := range hostedSearchFlags {
				if cmd.Flags().Changed(flag) {
					return usageError(fmt.Errorf("--%s searches only the vault on this computer; remove it or --provider", flag))
				}
			}
		}
		if searchAsOf != "" {
			if err := document.ValidateDate(searchAsOf); err != nil {
				return usageError(fmt.Errorf("invalid --as-of date: %w", err))
			}
		}
		if searchFuzzy {
			for _, flag := range []string{
				"mode", "profile", "binding", "source-version", "explain", "rerank", "similar-to",
			} {
				if cmd.Flags().Changed(flag) {
					return usageError(fmt.Errorf("--fuzzy cannot be combined with --%s", flag))
				}
			}
			if strings.TrimSpace(strings.Join(args, " ")) == "" {
				return usageError(errors.New("--fuzzy requires query text"))
			}
		}
		if cmd.Flags().Changed("similar-to") {
			if len(args) != 0 {
				return usageError(errors.New("--similar-to does not accept query text"))
			}
			for _, flag := range []string{"mode", "explain", "rerank", "as-of", "tag", "mime-type", "under", "modified-since", "modified-before", "source-present", "pdf-filter"} {
				if cmd.Flags().Changed(flag) {
					return usageError(fmt.Errorf("--similar-to cannot be combined with --%s", flag))
				}
			}
			options := documentSearchCLIOptions{Mode: "semantic", Profile: searchProfile, BindingID: searchBinding, ContentVersionIDs: searchSourceVersions, Limit: searchLimit, JSON: searchJSON, Agent: searchAgent}
			if !cmd.Flags().Changed("limit") {
				options.Limit = 20
			}
			if err := validateDocumentSearchOptions("stored source", options); err != nil {
				return err
			}
			selector, err := parseNodeSelector(searchSimilarTo)
			if err != nil {
				return err
			}
			if searchVersion != "" && !daemonconn.IsCanonicalUUIDv4(searchVersion) {
				return usageError(errors.New("--version must be a canonical UUIDv4"))
			}
			c, err := ensureReadyVault(cmd.Context(), cmd)
			if err != nil {
				return err
			}
			return runSimilarSearch(cmd, c, selector, searchVersion, options)
		}
		if cmd.Flags().Changed("version") {
			return usageError(errors.New("--version requires --similar-to"))
		}
		if documentSearchFlagsChanged(cmd) {
			if cmd.Flags().Changed("pdf-filter") {
				return usageError(errors.New("--mode search cannot be combined with --pdf-filter"))
			}
			if cmd.Flags().Changed("source-present") {
				return usageError(errors.New("--mode search cannot be combined with --source-present"))
			}
			if searchTag != "" || searchMIME != "" || searchUnder != "" || searchSince != "" || searchBefore != "" {
				return usageError(errors.New("--mode search cannot be combined with tag, MIME, directory, or time filters"))
			}
			options := documentSearchCLIOptions{
				AsOf: searchAsOf,
				Mode: searchMode, Profile: searchProfile, BindingID: searchBinding,
				ContentVersionIDs: searchSourceVersions, Limit: searchLimit,
				Explain: searchExplain, Rerank: searchRerank, JSON: searchJSON, Agent: searchAgent,
			}
			if err := validateDocumentSearchOptions(strings.Join(args, " "), options); err != nil {
				return err
			}
			c, err := ensureReadyVault(cmd.Context(), cmd)
			if err != nil {
				return err
			}
			return runDocumentSearch(cmd, c, strings.Join(args, " "), options)
		}
		if searchLimit < 1 || searchLimit > maxSearchLimit {
			return usageError(fmt.Errorf("--limit must be between 1 and %d", maxSearchLimit))
		}
		mimeType, err := querystore.NormalizeSearchMIMEType(searchMIME)
		if err != nil {
			return usageError(err)
		}
		modifiedSince, modifiedBefore, err := querystore.NormalizeSearchTimeBounds(
			searchSince, searchBefore,
		)
		if err != nil {
			return usageError(err)
		}
		if searchTag == "" && querystore.SearchNeedsQuery(strings.Join(args, " "), querystore.SearchOptions{
			PDFFilter: searchPDFFilter, MIMEType: mimeType, ModifiedSince: modifiedSince, ModifiedBefore: modifiedBefore,
		}) {
			return withHint(usageError(querystore.ErrSearchQueryRequired), searchQueryHint)
		}
		var underSelector nodeSelector
		if searchUnder != "" {
			underSelector, err = parseNodeSelector(searchUnder)
			if err != nil {
				return err
			}
		}
		if searchVault.provider != "" {
			return runHostedSearch(cmd, strings.Join(args, " "), daemonconn.SearchOptions{
				PDFFilter: searchPDFFilter, SourcePresent: searchSourcePresent, Fuzzy: searchFuzzy,
				MIMEType: mimeType, ModifiedSince: modifiedSince, ModifiedBefore: modifiedBefore,
				UnderNodeID: underSelector.id, UnderPath: underSelector.path,
			})
		}
		c, err := ensureReadyVault(cmd.Context(), cmd)
		if err != nil {
			return err
		}
		defer func() {
			if !isClosedOutputPipe(retErr) {
				reportFailure(cmd, c, "search", retErr, searchAgent)
			}
		}()
		opts := daemonconn.SearchOptions{
			PDFFilter:     searchPDFFilter,
			SourcePresent: searchSourcePresent,
			Fuzzy:         searchFuzzy,
			MIMEType:      mimeType, ModifiedSince: modifiedSince, ModifiedBefore: modifiedBefore,
		}
		var tagName string
		if searchTag != "" {
			tag, resolveErr := resolveTag(cmd, c, searchTag)
			if resolveErr != nil {
				return resolveErr
			}
			opts.TagID = tag.ID
			tagName = tag.Name
		}
		var underPath string
		if searchUnder != "" {
			opts.UnderNodeID = underSelector.id
			opts.UnderPath = underSelector.path
			underPath = underSelector.path
		}
		query := strings.Join(args, " ")
		var automatic automaticSearchOutcome
		if !cmd.Flags().Changed("mode") {
			automatic, err = tryAutomaticSearch(cmd.Context(), c, query, searchLimit, opts, searchAsOf)
			if err != nil {
				return err
			}
		}
		if searchAsOf != "" && automatic.report == nil {
			if automatic.err != nil {
				return automatic.err
			}
			if automatic.reason != "" {
				return fmt.Errorf("automatic search failed: %s", automatic.reason)
			}
			return usageError(errors.New("--as-of requires automatic hybrid search or explicit processing search"))
		}
		// Lexical search runs after query embedding, so folder hits added to a
		// hybrid report are as current as its revalidated results.
		rep, err := c.SearchWithOptions(cmd.Context(), query, searchLimit, opts)
		if err != nil {
			return err
		}
		searchType := "text"
		if automatic.report != nil {
			searchType = automatic.report.ActualMode
		}
		empty := len(rep.Hits) == 0
		if automatic.report != nil {
			empty = len(automatic.report.Results) == 0 && !slices.ContainsFunc(rep.Hits, func(hit api.SearchHit) bool { return hit.Node.Kind == "dir" })
		}
		defer func() {
			if retErr == nil {
				reportSearch(cmd, c, searchType, empty, searchAgent)
				if empty {
					receipt := api.MissLogRequest{
						Query:         query,
						RequestedMode: "lexical",
						ActualMode:    "lexical",
						Filters: api.BuildMissLogFilters(api.MissLogFilters{
							TagID:          rep.TagID,
							MIMEType:       rep.MIMEType,
							UnderPath:      rep.UnderPath,
							UnderNodeID:    rep.UnderNodeID,
							ModifiedSince:  rep.ModifiedSince,
							ModifiedBefore: rep.ModifiedBefore,
							PDFFilter:      rep.PDFFilter,
							SourcePresent:  rep.SourcePresent,
							AsOf:           searchAsOf,
						}),
					}
					if rep.Fuzzy != nil {
						receipt.RequestedMode = "fuzzy"
						if rep.Fuzzy.Status != querystore.FuzzyStatusNotRun {
							receipt.ActualMode = "fuzzy"
						}
					}
					if automatic.report != nil {
						receipt.RequestedMode = automatic.report.RequestedMode
						receipt.ActualMode = automatic.report.ActualMode
						receipt.Profile = automatic.profile
					} else if automatic.reason != "" {
						receipt.RequestedMode = "hybrid"
						receipt.Profile = automatic.profile
					}
					c.RecordMiss(cmd.Context(), receipt)
				}
			}
		}()
		var hints []searchHint
		if empty && strings.TrimSpace(query) != "" {
			coverageOpts := opts
			if coverageOpts.UnderPath != "" {
				// Keep diagnostics on the directory selected by the search receipt.
				coverageOpts.UnderPath = ""
				coverageOpts.UnderNodeID = rep.UnderNodeID
			}
			coverage, coverageErr := c.SearchTextCoverage(cmd.Context(), coverageOpts)
			if coverageErr != nil {
				slog.DebugContext(cmd.Context(), "search text coverage unavailable", "error", coverageErr)
			}
			scoped := opts.SourcePresent || opts.PDFFilter != "" || opts.TagID != "" ||
				opts.MIMEType != "" || opts.UnderNodeID != 0 || opts.UnderPath != "" || opts.ModifiedSince != "" || opts.ModifiedBefore != ""
			fuzzyRan := opts.Fuzzy && (rep.Fuzzy == nil || rep.Fuzzy.Status != querystore.FuzzyStatusNotRun)
			hints = emptySearchHints(query, coverage, automatic.report == nil, scoped, fuzzyRan)
		}
		defer func() {
			if retErr == nil && !searchJSON {
				retErr = writeSearchHints(cmd, hints)
			}
		}()
		if automatic.report != nil {
			return writeAutomaticSearch(cmd, query, *automatic.report, rep, hints)
		}
		if err := writeSearchDegradation(cmd, automatic); err != nil {
			return err
		}
		if searchJSON {
			return writeCLIJSON(cmd.OutOrStdout(), lexicalSearchJSON{SearchReport: rep, Hints: hints})
		}
		if searchAgent {
			return writeLexicalSearchAgent(cmd, query, rep, automatic)
		}
		return writeSearchReport(cmd, rep, tagName, underPath)
	},
}

func runHostedSearch(cmd *cobra.Command, query string, opts daemonconn.SearchOptions) error {
	c, err := searchVault.connect(cmd.Context())
	if err != nil {
		return err
	}
	return searchHostedVault(cmd, c, query, searchLimit, opts)
}

// searchHostedVault searches a hosted vault's names and text. The query stays out
// of this computer's record of searches that found nothing.
func searchHostedVault(cmd *cobra.Command, c *daemonconn.Connection, query string, limit int, opts daemonconn.SearchOptions) error {
	rep, err := c.SearchWithOptions(cmd.Context(), query, limit, opts)
	if err != nil {
		return err
	}
	if searchJSON {
		return writeCLIJSON(cmd.OutOrStdout(), lexicalSearchJSON{SearchReport: rep})
	}
	if searchAgent {
		return writeLexicalSearchAgent(cmd, query, rep, automaticSearchOutcome{})
	}
	return writeSearchReport(cmd, rep, "", opts.UnderPath)
}

func writeSearchReport(cmd *cobra.Command, rep api.SearchReport, tagName, underPath string) error {
	if rep.Fuzzy != nil && rep.Fuzzy.Status != querystore.FuzzyStatusComplete {
		advice := "use a more specific ASCII query or --under"
		if rep.Limit < maxSearchLimit {
			advice += "; increase --limit if ordinary hits filled the page"
		}
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "some filename matches may be missing (%s: %s); %s\n",
			rep.Fuzzy.Status, strings.Join(rep.Fuzzy.Reasons, ", "), advice)
		if err != nil {
			return fmt.Errorf("writing fuzzy coverage: %w", err)
		}
	}
	if len(rep.Hits) == 0 {
		var filters []string
		if tagName != "" {
			filters = append(filters, fmt.Sprintf("tag %q", tagName))
		}
		if rep.MIMEType != "" {
			filters = append(filters, fmt.Sprintf("media type %q", rep.MIMEType))
		}
		if underPath != "" {
			filters = append(filters, fmt.Sprintf("directory %q", underPath))
		} else if rep.UnderNodeID != 0 {
			filters = append(filters, "directory ID "+formatNodeSelector(rep.UnderNodeID))
		}
		if rep.ModifiedSince != "" {
			filters = append(filters, fmt.Sprintf("modified since %q", rep.ModifiedSince))
		}
		if rep.ModifiedBefore != "" {
			filters = append(filters, fmt.Sprintf("modified before %q", rep.ModifiedBefore))
		}
		if len(filters) == 0 {
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "no matches")
		} else {
			_, _ = fmt.Fprintln(cmd.OutOrStdout(),
				"no matches with "+strings.Join(filters, " and "))
		}
		return nil
	}
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 2, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "SELECTOR\tMATCH\tPATH")
	for _, h := range rep.Hits {
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\n",
			formatNodeSelector(h.Node.ID), h.Match, displayName(h.Path))
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("writing search results: %w", err)
	}
	if rep.Truncated {
		noun := "results"
		if rep.Limit == 1 {
			noun = "result"
		}
		advice := "increase --limit to see more"
		if rep.Limit >= maxSearchLimit {
			advice = "narrow the query to see the rest"
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(),
			"more than %d %s; showing the first %d (%s)\n",
			rep.Limit, noun, rep.Limit, advice)
	}
	return nil
}

func documentSearchFlagsChanged(cmd *cobra.Command) bool {
	return (cmd.Flags().Changed("mode") && searchMode != "lexical") || cmd.Flags().Changed("profile") ||
		cmd.Flags().Changed("binding") || cmd.Flags().Changed("source-version") ||
		cmd.Flags().Changed("explain") || searchRerank
}

func runSimilarSearch(cmd *cobra.Command, c *daemonconn.Connection, selector nodeSelector, version string, options documentSearchCLIOptions) (retErr error) {
	defer func() {
		if !isClosedOutputPipe(retErr) {
			reportFailure(cmd, c, "search", retErr, searchAgent)
		}
	}()
	node, err := selector.resolve(cmd.Context(), c)
	if err != nil {
		return err
	}
	if version == "" {
		version = node.CurrentVersionID
	}
	if node.Kind != "file" || version != node.CurrentVersionID {
		return usageError(errors.New("similar source must be a current live file version"))
	}
	if !slices.Contains(options.ContentVersionIDs, version) {
		return usageError(errors.New("the selected version must occur in --source-version"))
	}
	profiles, err := c.API().ListDocumentProcessingProfiles(cmd.Context(), &apiclient.ListDocumentProcessingProfilesRequestOptions{})
	if err != nil {
		return err
	}
	profile, found := findProcessingProfile(*profiles, options.Profile)
	if !found {
		return usageError(errors.New("processing profile is unavailable"))
	}
	binding, err := selectDocumentSearchBinding("semantic", options.BindingID, profile.EmbeddingBindings)
	if options.BindingID == "" && len(profile.EmbeddingBindings) == 2 && len(profile.MediaFallbackBindings) == 1 {
		binding, err = "", nil
	}
	if err != nil {
		return usageError(err)
	}
	info, err := c.API().VaultIdentity(cmd.Context())
	if err != nil {
		return err
	}
	report, err := c.SimilarDocuments(cmd.Context(), api.DocumentSimilarRequest{
		Selector: api.ProcessingSelector{NodeID: node.ID, ContentVersionID: version, Profile: options.Profile}, BindingID: binding, Limit: options.Limit,
		Fence: api.DocumentSourceFence{VaultUID: info.VaultID, ContentVersionIDs: options.ContentVersionIDs}})
	if err != nil {
		return err
	}
	defer func() {
		if retErr == nil && report.State != "unavailable" {
			reportSearch(cmd, c, "semantic", len(report.Results) == 0, searchAgent)
		}
	}()
	if options.JSON {
		return writeCLIJSON(cmd.OutOrStdout(), report)
	}
	planCommand := fmt.Sprintf("docbank processing plan id:%d --profile %s", report.Source.NodeID, options.Profile)
	if options.Agent {
		return writeSimilarSearchAgent(cmd, report, planCommand)
	}
	return writeSimilarSearchReport(cmd, report, planCommand)
}

func writeSimilarSearchReport(cmd *cobra.Command, report api.DocumentSimilarReport, planCommand string) error {
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "similar to: id:%d (version %s)\nbinding: %s\n", report.Source.NodeID, report.Source.ContentVersionID, report.BindingID)
	if report.State == "unavailable" {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "unavailable: no current embedding for binding %q on version %s\n", report.BindingID, report.Source.ContentVersionID)
		if _, err := fmt.Fprintln(cmd.OutOrStdout(), "next:", planCommand); err != nil {
			return fmt.Errorf("writing processing plan command: %w", err)
		}
		return nil
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "coverage: %s (%d/%d source documents complete)\n", report.Coverage.State, report.Coverage.CompleteDocuments, report.Coverage.ScopedDocuments)
	if len(report.Results) == 0 {
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "no similar documents among the selected document versions")
		return nil
	}
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 2, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "RANK\tSCORE\tSELECTOR\tVERSION\tDUPLICATES\tPATH")
	for _, result := range report.Results {
		_, _ = fmt.Fprintf(w, "%d\t%.6g\tid:%d\t%s\t%d\t%s\n", result.Rank, result.Score, result.NodeID, result.ContentVersionID, result.DuplicateCount, displayName(result.Path))
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("writing similar results: %w", err)
	}
	if report.Truncated {
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "results truncated at the requested limit")
	}
	return nil
}

func runDocumentSearch(cmd *cobra.Command, c *daemonconn.Connection, query string, options documentSearchCLIOptions) (retErr error) {
	defer func() {
		if !isClosedOutputPipe(retErr) {
			reportFailure(cmd, c, "search", retErr, searchAgent)
		}
	}()
	if err := validateDocumentSearchOptions(query, options); err != nil {
		return err
	}

	profiles, err := c.API().ListDocumentProcessingProfiles(cmd.Context(), &apiclient.ListDocumentProcessingProfilesRequestOptions{})

	if err != nil {
		return err
	}
	profile, found := findProcessingProfile(*profiles, options.Profile)
	if !found {
		return usageError(fmt.Errorf("processing profile %q is not executable on this daemon", options.Profile))
	}
	bindingID, err := selectDocumentSearchBinding(options.Mode, options.BindingID, documentSearchBindings(profile, options))
	if err != nil {
		return usageError(err)
	}
	info, err := c.API().VaultIdentity(cmd.Context())

	if err != nil {
		return err
	}
	report, err := c.SearchDocuments(cmd.Context(), api.DocumentSearchRequest{
		AsOf:  options.AsOf,
		Query: query, Mode: options.Mode, Limit: options.Limit, Profile: options.Profile,
		BindingID: bindingID, Explain: options.Explain, Rerank: options.Rerank,
		Fence: api.DocumentSourceFence{VaultUID: info.VaultID, ContentVersionIDs: options.ContentVersionIDs},
	})
	if err != nil {
		return err
	}
	defer func() {
		if retErr == nil {
			reportSearch(cmd, c, report.ActualMode, len(report.Results) == 0, searchAgent)
			if len(report.Results) == 0 {
				var fingerprint string
				if len(options.ContentVersionIDs) > 0 {
					fingerprint, _ = processing.SourceFenceFingerprint(processing.SourceFence{
						VaultUID: info.VaultID, ContentVersionIDs: options.ContentVersionIDs,
					})
				}
				c.RecordMiss(cmd.Context(), api.MissLogRequest{
					Query:            query,
					RequestedMode:    report.RequestedMode,
					ActualMode:       report.ActualMode,
					Profile:          options.Profile,
					FenceFingerprint: fingerprint,
					Filters:          api.BuildMissLogFilters(api.MissLogFilters{AsOf: options.AsOf}),
				})
			}
		}
	}()
	if options.JSON {
		return writeCLIJSON(cmd.OutOrStdout(), report)
	}
	if options.Agent {
		return writeDocumentSearchAgent(cmd, query, report, nil)
	}
	return writeDocumentSearchReport(cmd, report, options.Explain, true, nil)
}

func validateDocumentSearchOptions(query string, options documentSearchCLIOptions) error {
	if !validDocumentSearchMode(options.Mode) {
		if options.Mode == "" {
			return usageError(errors.New("--mode is required with processing search options"))
		}
		return withHint(usageError(errors.New("--mode must be lexical, semantic, hybrid, or auto")),
			`modes: lexical, semantic, hybrid, auto; plain "docbank search <words>" needs no mode flag`)
	}
	if options.Profile == "" {
		return usageError(errors.New("--profile is required for processing search; list profiles with \"docbank processing profiles\""))
	}
	if options.Limit < 1 || options.Limit > 100 {
		return usageError(errors.New("--limit must be between 1 and 100 for processing search"))
	}
	if strings.TrimSpace(query) == "" {
		return usageError(errors.New("search query must not be empty"))
	}
	if len(options.ContentVersionIDs) == 0 {
		return usageError(errors.New("at least one --source-version is required; use current_version_id from \"docbank document stat <path-or-id> --json\""))
	}
	if len(options.ContentVersionIDs) > 4096 {
		return usageError(errors.New("at most 4096 --source-version values are allowed"))
	}
	seen := make(map[string]struct{}, len(options.ContentVersionIDs))
	for _, versionID := range options.ContentVersionIDs {
		if !daemonconn.IsCanonicalUUIDv4(versionID) {
			return usageError(fmt.Errorf("source version %q must be a canonical UUIDv4", versionID))
		}
		if _, exists := seen[versionID]; exists {
			return usageError(fmt.Errorf("source version %q is duplicated", versionID))
		}
		seen[versionID] = struct{}{}
	}
	return nil
}

func validDocumentSearchMode(mode string) bool {
	switch mode {
	case "lexical", "semantic", "hybrid", "auto":
		return true
	default:
		return false
	}
}

func findProcessingProfile(profiles []api.ProcessingProfileSummary, name string) (api.ProcessingProfileSummary, bool) {
	for _, profile := range profiles {
		if profile.Name == name {
			return profile, true
		}
	}
	return api.ProcessingProfileSummary{}, false
}

func documentSearchBindings(profile api.ProcessingProfileSummary, options documentSearchCLIOptions) []string {
	if options.BindingID == "" && (options.Mode == "semantic" || options.Mode == "hybrid") && len(profile.QueryEmbeddingBindings) == 1 {
		return profile.QueryEmbeddingBindings
	}
	return profile.EmbeddingBindings
}

func selectDocumentSearchBinding(mode, requested string, bindings []string) (string, error) {
	if mode == "lexical" || mode == "auto" {
		if requested != "" {
			return "", errors.New("--binding is only used by semantic or hybrid search")
		}
		return "", nil
	}
	if requested != "" {
		if slices.Contains(bindings, requested) {
			return requested, nil
		}
		return "", fmt.Errorf("--binding %q is not available in this profile", requested)
	}
	if len(bindings) == 1 {
		return bindings[0], nil
	}
	if len(bindings) > 1 {
		return "", errors.New("--binding is required because this profile has multiple embedding bindings")
	}
	if mode == "semantic" || mode == "hybrid" {
		return "", errors.New("search by meaning is off or not set up for this profile")
	}
	return "", nil
}

// writeDocumentSearchReport prints a processing report. Automatic search
// passes the folder name hits it adds; explicit processing search passes nil.
func writeDocumentSearchReport(cmd *cobra.Command, report api.DocumentSearchReport, explain, fenced bool,
	folders []api.SearchHit,
) error {
	writeDocumentSearchHeader(cmd, report)
	out := cmd.OutOrStdout()
	if len(report.Results) == 0 && len(folders) == 0 {
		message := "no matches in the search scope"
		if fenced {
			message = "no matches among the selected document versions"
		}
		if _, err := fmt.Fprintln(out, message); err != nil {
			return fmt.Errorf("writing empty document search result: %w", err)
		}
	}
	if len(report.Results) > 0 {
		rows := [][]string{{"RANK", "SCORE", "SELECTOR", "VERSION", "PATH", "EXCERPT"}}
		for _, result := range report.Results {
			// An excerpt keeps its own tabs and lines; no other value may add a column.
			excerpt := strings.Split(strings.ReplaceAll(result.Excerpt, "\f", "\n"), "\n")
			rows = append(rows, append([]string{
				strconv.Itoa(result.Rank), fmt.Sprintf("%.6g", result.Score), formatNodeSelector(result.NodeID),
				result.ContentVersionID, displayName(result.Path) + documentValidityReason(result),
			}, strings.Split(excerpt[0], "\t")...))
			for _, line := range excerpt[1:] {
				rows = append(rows, strings.Split(line, "\t"))
			}
		}
		if err := termtext.WriteTable(out, rows); err != nil {
			return fmt.Errorf("writing document search results: %w", err)
		}
	}
	if err := writeFolderSearchHits(cmd, folders, len(report.Results) > 0); err != nil {
		return err
	}
	if explain {
		for _, event := range report.Trace {
			_, _ = fmt.Fprintf(out, "trace: %s=%d\n", event.Code, event.Count)
		}
	}
	if report.Truncated {
		_, _ = fmt.Fprintln(out, "results truncated at the requested limit")
	}
	return nil
}

func documentValidityReason(result api.DocumentSearchResult) string {
	if reason := result.Validity.Reason(); reason != "" {
		return " (" + searchAgentText(reason) + ")"
	}
	return ""
}

func writeDocumentSearchHeader(cmd *cobra.Command, report api.DocumentSearchReport) {
	out := cmd.OutOrStdout()
	_, _ = fmt.Fprintf(out, "mode: %s", report.ActualMode)
	if report.RequestedMode != report.ActualMode {
		_, _ = fmt.Fprintf(out, " (requested %s)", report.RequestedMode)
	}
	_, _ = fmt.Fprintf(out, "\ncoverage: %s (%d/%d source document(s) complete)\n",
		report.Coverage.State, report.Coverage.CompleteDocuments, report.Coverage.ScopedDocuments)
	for _, degradation := range report.Degradations {
		_, _ = fmt.Fprintf(out, "degraded: %s\n", degradation)
	}
	if r := report.Reranking; r != nil {
		if r.Cause == "" {
			_, _ = fmt.Fprintf(out, "reranking: %s (%d candidates)\n", r.Outcome, r.CandidateCount)
		} else {
			_, _ = fmt.Fprintf(out, "reranking: %s (%s, %d candidates)\n", r.Outcome, r.Cause, r.CandidateCount)
		}
	}
}

func writeFolderSearchHits(cmd *cobra.Command, folders []api.SearchHit, separate bool) error {
	if len(folders) == 0 {
		return nil
	}
	if separate {
		_, _ = fmt.Fprintln(cmd.OutOrStdout())
	}
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 2, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "SELECTOR\tMATCH\tPATH")
	for _, hit := range folders {
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\n", formatNodeSelector(hit.Node.ID), hit.Match, displayName(hit.Path))
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("writing folder search results: %w", err)
	}
	return nil
}

func init() {
	searchVault.register(searchCmd)
	searchCmd.Flags().StringVar(&searchPDFFilter, "pdf-filter", "", "e.g. pdf_has_javascript:true")
	searchCmd.Flags().BoolVar(&searchSourcePresent, "source-present", false, "exclude files whose watched source is missing")
	searchCmd.Flags().StringVar(&searchAsOf, "as-of", "", "evaluate validity on YYYY-MM-DD")
	searchCmd.Flags().StringVar(&searchSimilarTo, "similar-to", "", "find files similar to id:N or /path")
	searchCmd.Flags().StringVar(&searchVersion, "version", "", "source version for --similar-to")
	searchCmd.Flags().IntVar(&searchLimit, "limit", defaultSearchLimit,
		"maximum results (1-1000)")
	searchCmd.Flags().StringVar(&searchTag, "tag", "",
		"filter by tag name or stable ID")
	searchCmd.Flags().StringVar(&searchMIME, "mime-type", "",
		"filter by current media type")
	searchCmd.Flags().StringVar(&searchUnder, "under", "",
		"descendants of a live directory path or id:N")
	searchCmd.Flags().StringVar(&searchSince, "modified-since", "",
		"modified at or after RFC3339 timestamp")
	searchCmd.Flags().StringVar(&searchBefore, "modified-before", "",
		"modified before RFC3339 timestamp")
	searchCmd.Flags().StringVar(&searchMode, "mode", "",
		"lexical, semantic, hybrid, or auto")
	searchCmd.Flags().StringVar(&searchProfile, "profile", "",
		"processing profile for --mode search")
	searchCmd.Flags().StringVar(&searchBinding, "binding", "",
		"embedding binding for semantic or hybrid search")
	searchCmd.Flags().StringSliceVar(&searchSourceVersions, "source-version", nil,
		"search only these version UUIDs (repeatable)")
	searchCmd.Flags().BoolVar(&searchExplain, "explain", false,
		"show bounded retrieval stages")
	searchCmd.Flags().BoolVar(&searchRerank, "rerank", false,
		"rerank processing search results")
	searchCmd.Flags().BoolVar(&searchAgent, "agent", false, "print agent-readable text")
	searchCmd.Flags().BoolVar(&searchFuzzy, "fuzzy", false, "append ASCII name/path typo matches (max 1 typo)")
	searchCmd.Flags().BoolVar(&searchJSON, "json", false, "print JSON to stdout")
	rootCmd.AddCommand(searchCmd)
}
