package main

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"go.kenn.io/docbank/internal/api"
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
		return writeWatchedInboxes(cmd.OutOrStdout(), items.Items)
	},
}

func writeWatchedInboxes(w io.Writer, items []api.WatchedInbox) error {
	if len(items) == 0 {
		if _, err := fmt.Fprintln(w, "no watched inboxes configured"); err != nil {
			return fmt.Errorf("writing empty watched-inbox list: %w", err)
		}
		return nil
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintln(tw,
		"NAME\tSTATUS\tCAPTURE\tSOURCE\tDESTINATION\tTAGS\tSETTLE\tMINIMUM AGE\tSCAN\tEXCLUDES\tERROR\tPROCESSING"); err != nil {
		return fmt.Errorf("writing watched-inbox header: %w", err)
	}
	for _, item := range items {
		status, problem := "unavailable", "-"
		if item.Job != nil {
			status = item.Job.DisplayStatus()
			if item.Job.Error != "" {
				problem = strconv.QuoteToASCII(item.Job.Error)
			}
		}
		capture := "settled"
		if item.CaptureOnChange {
			capture = "prompt"
		}
		tags := fmt.Sprintf("%q", item.Tags)
		if item.TagError != "" && (item.Job == nil || !strings.Contains(item.Job.Error, item.TagError)) {
			tags += " (" + item.TagError + ")"
		}
		processing := "-"
		routes := item.ProcessingRoutes
		if item.Processing != nil {
			routes = append([]api.WatchProcessingStatus{*item.Processing}, routes...)
		}
		parts := make([]string, 0, len(routes))
		for _, route := range routes {
			part := route.Profile
			if route.MediaFamily != "" {
				part = route.MediaFamily + "=" + part
			}
			if route.Error != "" {
				part += " (" + route.Error + ")"
			} else if route.ConsentState != "active" {
				part += " (waiting on consent: " + route.ConsentState + ")"
			}
			parts = append(parts, part)
		}
		if len(parts) > 0 {
			processing = strings.Join(parts, ", ")
		}
		if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n",
			item.Name, status, capture, strconv.QuoteToASCII(item.Source),
			strconv.QuoteToASCII(item.Destination), tags, item.SettleTime,
			item.MinimumAge, item.ScanInterval, len(item.Exclude)+len(item.ExcludePatterns), problem, processing); err != nil {
			return fmt.Errorf("writing watched-inbox row: %w", err)
		}
	}
	if err := tw.Flush(); err != nil {
		return fmt.Errorf("writing watched-inbox list: %w", err)
	}
	return nil
}

func init() {
	watchListCmd.Flags().BoolVar(&watchListJSON, "json", false, "print JSON to stdout")
	watchCmd.AddCommand(watchListCmd)
	rootCmd.AddCommand(watchCmd)
}
