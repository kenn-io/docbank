package main

import (
	"github.com/spf13/cobra"

	"go.kenn.io/docbank/cmd/docbank/internal/watchlist"
	"go.kenn.io/docbank/internal/daemonconn"
)

var watchCmd = &cobra.Command{
	Long: `Watched inboxes are configured in $DOCBANK_HOME/config.toml.
This command only lists them; edit that config to change what is watched.`,
	GroupID: groupSources,
	Use:     "watch",
	Short:   "Inspect configured watched inboxes",
}

var watchListJSON bool

var watchListCmd = &cobra.Command{
	Example: `  docbank watch list --json`,
	Use:     "list",
	Short:   "List effective watch configuration and runner status",
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		c, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		items, err := c.API().ListWatchedInboxes(cmd.Context())

		if err != nil {
			return err
		}
		if watchListJSON {
			return writeCLIJSON(cmd.OutOrStdout(), *items)
		}
		return watchlist.Write(cmd.OutOrStdout(), items.Items)
	},
}

func init() {
	watchListCmd.Flags().BoolVar(&watchListJSON, "json", false, "print JSON to stdout")
	watchCmd.AddCommand(watchListCmd)
	rootCmd.AddCommand(watchCmd)
}
