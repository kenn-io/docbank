package main

import (
	"fmt"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
)

var trashListJSON bool

type trashListing struct {
	Items []api.Node `json:"items"`
}

var trashCmd = &cobra.Command{
	Long: `rm moves nodes to the trash; list prints selectors you can pass to restore.
empty previews or permanently removes eligible trashed metadata. Content is
reclaimed separately by gc and storage repack.`,
	GroupID: groupDocuments,
	Use:     "trash",
	Short:   "Inspect and empty the trash",
}

var trashListCmd = &cobra.Command{
	Example: `  docbank trash list --json`,
	Use:     "list",
	Short:   "List restorable trashed nodes",
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		c, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		roots, err := c.API().ListTrash(cmd.Context(), &apiclient.ListTrashRequestOptions{})

		if err != nil {
			return err
		}
		if trashListJSON {
			return writeCLIJSON(cmd.OutOrStdout(), trashListing{Items: roots.Items})
		}
		if len(roots.Items) == 0 {
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "trash is empty")
			return nil
		}
		w := tabwriter.NewWriter(cmd.OutOrStdout(), 2, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(w, "SELECTOR\tTRASHED AT\tNAME")
		for _, n := range roots.Items {
			trashedAt, err := formatHumanTimestamp(n.TrashedAt)
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\n",
				formatNodeSelector(n.ID), trashedAt, displayName(n.Name))
		}
		return w.Flush()
	},
}

var (
	trashOlderThan string
	trashRun       bool
	trashEmptyJSON bool
)

var trashEmptyCmd = &cobra.Command{
	Example: `  docbank trash empty --older-than 30d
  docbank trash empty --older-than 30d --run`,
	Use:   "empty",
	Short: "Report or permanently delete trashed nodes",
	Long: `Report or permanently delete trashed tree metadata. Content bytes remain until
they are unreachable and an explicit gc run removes their authority; packed
space then requires repack.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		var olderThan *string
		if cmd.Flags().Changed("older-than") {
			olderThan = new(trashOlderThan)
		}
		if _, err := api.ParseOptionalAge(olderThan); err != nil {
			return usageError(err)
		}
		c, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		rep, err := c.API().EmptyTrash(cmd.Context(), &apiclient.EmptyTrashRequestOptions{Body: &apiclient.EmptyTrashBody{OlderThan: olderThan, Run: new(trashRun)}})

		if err != nil {
			return err
		}
		if trashEmptyJSON {
			return writeCLIJSON(cmd.OutOrStdout(), rep)
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%d trashed root(s) eligible for permanent deletion\n",
			rep.CandidateRoots)
		if rep.RetainedRoots > 0 {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(),
				"retained %d trashed root(s) still needed by recordings, imported packages, email records, photo checkouts, or exports\n"+
					"recordings and imported packages cannot be deleted; exported documents can be, about 10 minutes after `docbank export release`\n",
				rep.RetainedRoots)
		}
		if rep.HeldRoots > 0 {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(),
				"held %d trashed root(s) whose photo companions are live, newer, or retained\n", rep.HeldRoots)
		}
		if !rep.Run {
			if rep.CandidateRoots > 0 {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), "dry run — pass --run to delete")
			}
			return nil
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "deleted %d trashed root(s)\n", rep.Deleted)
		return nil
	},
}

func init() {
	trashListCmd.Flags().BoolVar(&trashListJSON, "json", false,
		"print JSON to stdout")
	trashEmptyCmd.Flags().StringVar(&trashOlderThan, "older-than", "",
		"select only items trashed at least this long ago (e.g. 30d)")
	trashEmptyCmd.Flags().BoolVar(&trashRun, "run", false,
		"apply the change (default is a dry run)")
	trashEmptyCmd.Flags().BoolVar(&trashEmptyJSON, "json", false,
		"print JSON to stdout")
	trashCmd.AddCommand(trashListCmd, trashEmptyCmd)
	rootCmd.AddCommand(trashCmd)
}
