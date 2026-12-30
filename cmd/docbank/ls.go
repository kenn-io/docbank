package main

import (
	"strconv"

	"github.com/spf13/cobra"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/kit/tui/termtext"
)

var lsJSON bool

type directoryListing struct {
	Directory api.Node   `json:"directory"`
	Items     []api.Node `json:"items"`
}

var lsVault vaultFlags

var lsCmd = &cobra.Command{
	Example: `  docbank document list
  docbank document list /cases/acme --json`,
	GroupID: groupDocuments,
	Use:     "ls [path-or-id]",
	Short:   "List one virtual directory (default /)",
	Args:    cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		raw := "/"
		if len(args) == 1 {
			raw = args[0]
		}
		selector, err := parseNodeSelector(raw)
		if err != nil {
			return err
		}
		c, err := lsVault.connect(cmd.Context())
		if err != nil {
			return err
		}
		dir, err := selector.resolve(cmd.Context(), c)
		if err != nil {
			return err
		}
		kids, err := c.Children(cmd.Context(), dir.ID)
		if err != nil {
			return err
		}
		if lsJSON {
			return writeCLIJSON(cmd.OutOrStdout(), directoryListing{
				Directory: dir,
				Items:     kids,
			})
		}
		rows := [][]string{{"SELECTOR", "KIND", "SIZE", "MODIFIED", "NAME"}}
		for _, k := range kids {
			modifiedAt, err := formatHumanTimestamp(k.ModifiedAt)
			if err != nil {
				return err
			}
			rows = append(rows, []string{formatNodeSelector(k.ID), k.Kind, strconv.FormatInt(k.Size, 10), modifiedAt, displayName(k.Name)})
		}
		return termtext.WriteTable(cmd.OutOrStdout(), rows)
	},
}

func init() {
	lsCmd.Flags().BoolVar(&lsJSON, "json", false, "print JSON to stdout")
	lsVault.register(lsCmd)
	registerGroupedCommand(documentCmd, lsCmd, "list")
}
