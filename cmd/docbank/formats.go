package main

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/kit/tui/termtext"
)

var (
	formatsFamily    string
	formatsFormat    string
	formatsExtension string
	formatsJSON      bool
)

var formatsCmd = &cobra.Command{
	Example: `  docbank formats --extension pdf
  docbank formats --json`,
	Long: `Capabilities: detect, retain, metadata, expand, text (a rendition provider
returns Markdown; not the same as plain-text search), pages, transcript.
States: qualified, unqualified, unsupported, not_applicable.`,
	GroupID: groupSearch,
	Use:     "formats",
	Short:   "Report per-format capability coverage",
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if err := rejectBlankFilters(cmd, "family", "format", "extension"); err != nil {
			return err
		}
		if formatsFormat != "" && formatsExtension != "" {
			return usageError(errors.New("exactly one of --format or --extension may be set"))
		}
		c, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		response, err := c.FormatCapabilities(
			cmd.Context(), formatsFamily, formatsFormat, formatsExtension)
		if err != nil {
			return err
		}
		if formatsJSON {
			return writeCLIJSON(cmd.OutOrStdout(), response)
		}
		var rows [][]string
		if len(response.Formats) != 0 {
			rows = append(rows, []string{"FORMAT", "CAPABILITY", "STATE", "REASON"})
			for _, format := range response.Formats {
				for _, capability := range document.AllCapabilityKeys() {
					state := format.Capabilities[capability]
					reason := state.Note
					if reason == "" {
						reason = state.Evidence
					}
					if reason == "" {
						reason = "-"
					}
					rows = append(rows, []string{format.ID, string(capability), string(state.State), reason})
				}
			}
		}
		if len(response.Formats) == 0 && response.Lookup != nil {
			rows = append(rows, []string{"QUERY", "MATCH", "DETAIL"})
			lookup := response.Lookup
			switch lookup.Match {
			case document.FormatLookupFormat:
				detail := fmt.Sprintf("Matched %s.", lookup.Format.ID)
				if formatsFamily != "" && lookup.Format.QueryFamily != formatsFamily {
					detail = fmt.Sprintf("Matched %s in family %s; excluded by --family %s.",
						lookup.Format.ID, lookup.Format.QueryFamily, formatsFamily)
				}
				rows = append(rows, []string{lookup.Query, string(lookup.Match), detail})
			case document.FormatLookupPending:
				rows = append(rows, []string{lookup.Query, string(lookup.Match),
					lookup.Pending.Label + ": " + lookup.Pending.Note})
			case document.FormatLookupUnknown:
				rows = append(rows, []string{lookup.Query, string(lookup.Match), "No catalog or pending format matched."})
			}
		}
		return termtext.WriteTable(cmd.OutOrStdout(), rows)
	},
}

func init() {
	formatsCmd.Flags().StringVar(&formatsFamily, "family", "", "return only one query family")
	formatsCmd.Flags().StringVar(&formatsFormat, "format", "", "look up one format id")
	formatsCmd.Flags().StringVar(&formatsExtension, "extension", "", "look up one extension")
	formatsCmd.Flags().BoolVar(&formatsJSON, "json", false, "print JSON to stdout")
	rootCmd.AddCommand(formatsCmd)
}
