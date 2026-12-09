package main

import (
	"context"
	"fmt"
	"strconv"

	"github.com/spf13/cobra"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
)

var rmJSON bool

var rmCmd = &cobra.Command{
	Aliases: []string{"delete"},
	Example: `  docbank document remove id:12
  docbank trash list
  docbank document restore id:12`,
	GroupID: groupDocuments,
	Use:     "rm <path-or-id>",
	Short:   "Move a node (and its subtree) to the trash",
	Long: `Move a node (and its subtree) to recoverable trash. document remove never
permanently deletes metadata or reclaims content; use trash empty, vault gc,
and storage repack as separate explicit maintenance steps.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		selector, err := parseNodeSelector(args[0])
		if err != nil {
			return err
		}
		return oneShot(func(ctx context.Context, c *daemonconn.Connection) error {
			var n *api.Node
			if selector.isID() {
				current, resolveErr := selector.resolve(ctx, c)
				if resolveErr != nil {
					return resolveErr
				}
				n, err = c.API().TrashNode(ctx, &apiclient.TrashNodeRequestOptions{PathParams: &apiclient.TrashNodePath{ID: current.ID}, Header: &apiclient.TrashNodeHeaders{IfMatch: strconv.Quote(strconv.FormatInt(current.Revision, 10))}})

			} else {
				n, err = c.API().TrashPath(ctx, &apiclient.TrashPathRequestOptions{Body: &apiclient.TrashPathBody{Path: selector.path}})

			}
			if err != nil {
				return err
			}
			if rmJSON {
				return writeCLIJSON(cmd.OutOrStdout(), n)
			}
			restore := "docbank document restore"
			if cmd.Annotations[legacyCommandReplacement] != "" {
				restore = "docbank restore"
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(),
				"trashed [%s] %s (restore with: %s %s)\n",
				formatNodeSelector(n.ID), n.Path, restore, formatNodeSelector(n.ID))
			return nil
		})(cmd, args)
	},
}

func init() {
	rmCmd.Flags().BoolVar(&rmJSON, "json", false, "print JSON to stdout")
	registerGroupedCommand(documentCmd, rmCmd, "remove")
}
