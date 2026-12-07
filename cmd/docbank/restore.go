package main

import (
	"context"
	"fmt"
	"strconv"

	"github.com/spf13/cobra"

	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
)

var restoreJSON bool

var restoreCmd = &cobra.Command{
	Example: `  docbank document restore id:12`,
	Long:    `Accepts id:N from docbank trash list (bare N still works).`,
	GroupID: groupDocuments,
	Use:     "restore <id:N>",
	Short:   "Restore a trashed node to its original location",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		id, err := parseRestoreNodeID(args[0])
		if err != nil {
			return err
		}
		return oneShot(func(ctx context.Context, c *daemonconn.Connection) error {
			n, err := c.API().GetNode(ctx, &apiclient.GetNodeRequestOptions{PathParams: &apiclient.GetNodePath{ID: id}})

			if err != nil {
				return err
			}
			restored, err := c.API().RestoreNode(ctx, &apiclient.RestoreNodeRequestOptions{PathParams: &apiclient.RestoreNodePath{ID: id}, Header: &apiclient.RestoreNodeHeaders{IfMatch: strconv.Quote(strconv.FormatInt(n.Revision, 10))}})

			if err != nil {
				return err
			}
			if restoreJSON {
				return writeCLIJSON(cmd.OutOrStdout(), restored)
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "restored [%s] %s\n",
				formatNodeSelector(restored.ID), restored.Path)
			return nil
		})(cmd, args)
	},
}

func init() {
	restoreCmd.Flags().BoolVar(&restoreJSON, "json", false,
		"print JSON to stdout")
	registerGroupedCommand(documentCmd, restoreCmd, "restore")
}
