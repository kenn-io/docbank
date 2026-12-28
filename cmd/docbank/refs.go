package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/packstore"

	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/kit/tui/termtext"
)

const maxReferencesLimit = 1000

var (
	referencesLimit  int
	referencesOffset int
	referencesJSON   bool
)

var referencesCmd = &cobra.Command{
	Example: `  docbank document stat id:12 --json # blob_hash
  docbank document refs <sha256> --json`,
	GroupID: groupDocuments,
	Use:     "refs <sha256>",
	Short:   "Find document versions that retain a content hash",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if _, err := packstore.ParseHash(args[0]); err != nil {
			return usageError(errors.New("content hash must be canonical lowercase SHA-256"))
		}
		if referencesLimit < 1 || referencesLimit > maxReferencesLimit {
			return usageError(fmt.Errorf("--limit must be between 1 and %d", maxReferencesLimit))
		}
		if referencesOffset < 0 {
			return usageError(errors.New("--offset must not be negative"))
		}
		c, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		page, err := c.ContentReferences(
			cmd.Context(), args[0], referencesLimit, referencesOffset, processingstore.ContentReferenceOptions{},
		)
		if err != nil {
			return err
		}
		if referencesJSON {
			enc := jsontext.NewEncoder(cmd.OutOrStdout())
			if err := json.MarshalEncode(enc, page); err != nil {
				return fmt.Errorf("writing content-reference JSON: %w", err)
			}
			return nil
		}
		if len(page.Items) == 0 {
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "no document versions found for this content hash on this page")
			return nil
		}
		rows := [][]string{{"VERSION", "NODE SELECTOR", "NODE REV", "CURRENT", "STATE", "SIZE", "RECORDED", "PATH"}}
		for _, ref := range page.Items {
			current := "no"
			if ref.IsCurrent {
				current = "yes"
			}
			state, path := "live", ref.Path
			if ref.Node.TrashedAt != "" {
				state, path = "trashed", "-"
			}
			rows = append(rows, []string{ref.Version.ID, formatNodeSelector(ref.Node.ID), strconv.FormatInt(ref.Version.NodeRevision, 10), current, state, strconv.FormatInt(ref.Version.Size, 10), ref.Version.RecordedAt, displayName(path)})
		}
		if err := termtext.WriteTable(cmd.OutOrStdout(), rows); err != nil {
			return fmt.Errorf("writing content references: %w", err)
		}
		if referencesOffset+len(page.Items) < page.Total {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(),
				"showing %d-%d of %d (use --offset to continue)\n",
				referencesOffset+1, referencesOffset+len(page.Items), page.Total)
		}
		return nil
	},
}

func init() {
	referencesCmd.Flags().IntVar(&referencesLimit, "limit", 100,
		"maximum references to return (1-1000)")
	referencesCmd.Flags().IntVar(&referencesOffset, "offset", 0,
		"number of references to skip")
	referencesCmd.Flags().BoolVar(&referencesJSON, "json", false,
		"print JSON to stdout")
	registerGroupedCommand(documentCmd, referencesCmd, "refs")
}
