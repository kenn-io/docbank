package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strconv"

	"github.com/spf13/cobra"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/kit/tui/termtext"
)

const maxVersionsLimit = 1000

var (
	versionsLimit   int
	versionsOffset  int
	versionsJSON    bool
	versionJSON     bool
	pruneVersionIDs []string
	pruneKeepNewest int
	pruneOlderThan  string
	pruneAllPrior   bool
	pruneRun        bool
	pruneJSON       bool
)

var versionsCmd = &cobra.Command{
	Long: `Each put, revert, or edit that changes content adds an immutable content
version (UUID).
list shows them newest first; cat prints one; document revert makes an old
one current; prune releases history.`,
	GroupID:     groupDocuments,
	Use:         "versions",
	Short:       "Inspect and maintain immutable content versions",
	Args:        cobra.NoArgs,
	Annotations: map[string]string{helpOnlyAnnotation: helpOnlyMarker},
	RunE: func(cmd *cobra.Command, _ []string) error {
		return cmd.Help()
	},
}

var versionsListCmd = &cobra.Command{
	Example: `  docbank document versions list id:12
  docbank document versions list /cases/acme/invoice.pdf --json`,
	Use:   "list <path-or-id>",
	Short: "List a file's immutable content versions",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if versionsLimit < 1 || versionsLimit > maxVersionsLimit {
			return usageError(fmt.Errorf("--limit must be between 1 and %d", maxVersionsLimit))
		}
		if versionsOffset < 0 {
			return usageError(errors.New("--offset must not be negative"))
		}
		selector, err := parseNodeSelector(args[0])
		if err != nil {
			return err
		}
		c, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		node, err := selector.resolveIncludingTrash(cmd.Context(), c)
		if err != nil {
			return err
		}
		page, err := c.API().ListContentVersions(cmd.Context(), &apiclient.ListContentVersionsRequestOptions{PathParams: &apiclient.ListContentVersionsPath{ID: node.ID}, Query: &apiclient.ListContentVersionsQuery{Limit: new(int64(versionsLimit)), Offset: new(int64(versionsOffset))}})

		if err != nil {
			return err
		}
		if versionsJSON {
			return writeVersionJSON(cmd.OutOrStdout(), page)
		}
		rows := [][]string{{"VERSION", "NODE REV", "SIZE", "RECORDED", "KIND", "CURRENT"}}
		for _, version := range page.Items {
			current := ""
			if version.ID == node.CurrentVersionID {
				current = "yes"
			}
			rows = append(rows, []string{version.ID, strconv.FormatInt(version.NodeRevision, 10), strconv.FormatInt(version.Size, 10), version.RecordedAt, version.TransitionKind, current})
		}
		if err := termtext.WriteTable(cmd.OutOrStdout(), rows); err != nil {
			return fmt.Errorf("writing content versions: %w", err)
		}
		if versionsOffset+len(page.Items) < page.Total {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(),
				"showing %d-%d of %d (use --offset to continue)\n",
				versionsOffset+1, versionsOffset+len(page.Items), page.Total)
		}
		return nil
	},
}

var versionsShowCmd = &cobra.Command{
	Example: `  docbank document versions show <version-uuid> --json`,
	Use:     "show <version-uuid>",
	Short:   "Show one immutable content version",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := validateVersionID(args[0]); err != nil {
			return err
		}
		c, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		version, err := c.API().GetContentVersion(cmd.Context(), &apiclient.GetContentVersionRequestOptions{PathParams: &apiclient.GetContentVersionPath{VersionID: args[0]}})

		if err != nil {
			return err
		}
		if versionJSON {
			return writeVersionJSON(cmd.OutOrStdout(), version)
		}
		rows := [][]string{
			{"Version:", version.ID},
			{"Node:", strconv.FormatInt(version.NodeID, 10)},
			{"Node revision:", strconv.FormatInt(version.NodeRevision, 10)},
			{"Recorded:", version.RecordedAt},
			{"Kind:", version.TransitionKind},
			{"Blob:", version.BlobHash},
		}
		if version.MD5 != "" {
			rows = append(rows, []string{"MD5:", version.MD5})
		}
		rows = append(rows, []string{"Size:", strconv.FormatInt(version.Size, 10)})
		if version.MimeType != "" {
			rows = append(rows, []string{"Media type:", version.MimeType})
		}
		if version.SourceVersionID != nil {
			rows = append(rows, []string{"Source version:", *version.SourceVersionID})
		}
		return termtext.WriteTable(cmd.OutOrStdout(), rows)
	},
}

var versionsCatCmd = &cobra.Command{
	Example: `  docbank document versions cat <version-uuid> > old.pdf`,
	Use:     "cat <version-uuid>",
	Short:   "Write one immutable content version to stdout",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := validateVersionID(args[0]); err != nil {
			return err
		}
		c, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		stream, err := c.VersionContent(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		defer func() { _ = stream.Close() }()
		if _, err := stream.CopyVerified(cmd.OutOrStdout()); err != nil {
			return fmt.Errorf("streaming content version %s: %w", args[0], err)
		}
		return nil
	},
}

var versionsPruneCmd = &cobra.Command{
	Example: `  docbank document versions prune id:12 --keep-newest 3
  docbank document versions prune id:12 --keep-newest 3 --run`,
	Use:   "prune <path-or-id>",
	Short: "Preview or release selected version history",
	Long: `Release selected immutable history while retaining the current content. This
changes logical reachability only: run vault gc for loose bytes and
storage repack for dead packed space. The default is a dry run.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		request := api.VersionPruneRequest{
			VersionIDs: pruneVersionIDs, KeepNewest: pruneKeepNewest,
			AllPrior: pruneAllPrior, Run: pruneRun,
		}
		if cmd.Flags().Changed("older-than") {
			request.OlderThan = new(pruneOlderThan)
		}
		if cmd.Flags().Changed("keep-newest") && pruneKeepNewest < 1 {
			return usageError(errors.New("--keep-newest must be at least 1"))
		}
		if _, err := api.ParseVersionPruneRequest(request); err != nil {
			return usageError(err)
		}
		selector, err := parseNodeSelector(args[0])
		if err != nil {
			return err
		}
		c, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		node, err := selector.resolve(cmd.Context(), c)
		if err != nil {
			return err
		}
		report, err := c.PruneContentVersions(
			cmd.Context(), node.ID, node.Revision, request,
		)
		if err != nil {
			return fmt.Errorf("pruning versions of %q: %w", args[0], err)
		}
		if pruneJSON {
			return writeVersionJSON(cmd.OutOrStdout(), report)
		}
		writeVersionPruneReport(cmd, report)
		return nil
	},
}

const prunePreviewIDLimit = 100

func writeVersionPruneReport(cmd *cobra.Command, report api.VersionPruneReport) {
	_, _ = fmt.Fprintf(cmd.OutOrStdout(),
		"%d version(s) selected, %d logical byte(s), %d unique affected blob(s)\n",
		len(report.Candidates), report.LogicalBytes, report.UniqueBlobs)
	if report.Cutoff != "" {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "age cutoff: %s\n", report.Cutoff)
	}
	if len(report.DependencyRetained) > 0 {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(),
			"retained %d selected source version(s) required by remaining reverts\n",
			len(report.DependencyRetained))
	}
	if report.CheckpointRequired {
		_, _ = fmt.Fprintln(cmd.OutOrStdout(),
			"the current revert will be replaced by a same-byte checkpoint before pruning")
	}
	if report.ReleasableBlobs > 0 {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(),
			"%d blob(s), %d byte(s) become eligible for later physical maintenance\n",
			report.ReleasableBlobs, report.ReleasableBytes)
	}
	if report.LooseBlobsPendingGC > 0 {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%d loose blob(s), %d byte(s) pending gc\n",
			report.LooseBlobsPendingGC, report.LooseBytesPendingGC)
	}
	if report.PackedBlobsPendingRepack > 0 {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%d packed blob(s), %d stored byte(s) pending gc then repack\n",
			report.PackedBlobsPendingRepack, report.PackedBytesPendingRepack)
	}
	if report.MixedBlobsPendingMaintenance > 0 {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(),
			"%d blob(s) have both loose copies pending gc and packed copies pending repack\n",
			report.MixedBlobsPendingMaintenance)
	}
	if !report.Run {
		if len(report.Candidates) > 0 {
			shown := report.Candidates[:min(len(report.Candidates), prunePreviewIDLimit)]
			for _, version := range shown {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "version: %s\n", version.ID)
			}
			if omitted := len(report.Candidates) - len(shown); omitted > 0 {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%d more; use --json for every version ID\n", omitted)
			}
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "dry run — pass --run to prune")
		}
		return
	}
	if report.Changed {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "pruned %d version(s); node revision is now %d\n",
			report.DeletedVersions, report.Node.Revision)
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "pruning leaves files on disk; run 'docbank vault gc --run' to remove unused loose files")
		return
	}
	_, _ = fmt.Fprintln(cmd.OutOrStdout(), "pruned 0 version(s); nothing to do")
}

func writeVersionJSON(w io.Writer, value any) error {
	enc := jsontext.NewEncoder(w)
	if err := json.MarshalEncode(enc, value); err != nil {
		return fmt.Errorf("writing content-version JSON: %w", err)
	}
	return nil
}

func validateVersionID(id string) error {
	if daemonconn.IsCanonicalUUIDv4(id) {
		return nil
	}
	return usageError(fmt.Errorf("version ID %q must be a canonical UUIDv4", id))
}

func init() {
	versionsListCmd.Flags().IntVar(&versionsLimit, "limit", 100, "maximum versions to return (1-1000)")
	versionsListCmd.Flags().IntVar(&versionsOffset, "offset", 0, "number of newest versions to skip")
	versionsListCmd.Flags().BoolVar(&versionsJSON, "json", false, "print JSON to stdout")
	versionsShowCmd.Flags().BoolVar(&versionJSON, "json", false, "print JSON to stdout")
	versionsPruneCmd.Flags().StringArrayVar(&pruneVersionIDs, "version", nil,
		"select one version UUID (repeatable; commas are literal)")
	versionsPruneCmd.Flags().IntVar(&pruneKeepNewest, "keep-newest", 0,
		"retain at least this many newest versions")
	versionsPruneCmd.Flags().StringVar(&pruneOlderThan, "older-than", "",
		"select versions at least this old (e.g. 90d or 12h)")
	versionsPruneCmd.Flags().BoolVar(&pruneAllPrior, "all-prior", false,
		"remove the complete prior history while retaining current content")
	versionsPruneCmd.Flags().BoolVar(&pruneRun, "run", false,
		"apply the change (default is a dry run)")
	versionsPruneCmd.Flags().BoolVar(&pruneJSON, "json", false, "print JSON to stdout")
	versionsCmd.AddCommand(versionsListCmd, versionsShowCmd, versionsCatCmd, versionsPruneCmd)
	registerGroupedCommand(documentCmd, versionsCmd, "versions")
}
