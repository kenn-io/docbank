package main

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/kit/tui/termtext"
)

var statJSON bool

var statCmd = &cobra.Command{
	Example: `  docbank document stat /cases/acme/invoice.pdf
  docbank document stat id:12 --json`,
	Long: `Show a node's path, id, revision, current version UUID, sha256, size, MIME and
source metadata. The version UUID is what versions, rendition and processing
commands ask for (JSON field current_version_id).`,
	GroupID: groupDocuments,
	Use:     "stat <path-or-id>",
	Short:   "Inspect one document or directory",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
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
		if statJSON {
			return writeCLIJSON(cmd.OutOrStdout(), node)
		}
		return writeNodeStat(cmd, node)
	},
}

func writeNodeStat(cmd *cobra.Command, node api.Node) error {
	createdAt, err := formatHumanTimestamp(node.CreatedAt)
	if err != nil {
		return err
	}
	modifiedAt, err := formatHumanTimestamp(node.ModifiedAt)
	if err != nil {
		return err
	}

	rows := [][]string{
		{"selector:", formatNodeSelector(node.ID)},
		{"state:", nodeState(node)},
	}
	if node.Path != "" {
		rows = append(rows, []string{"path:", strconv.Quote(node.Path)})
	}
	rows = append(rows, []string{"name:", strconv.Quote(node.Name)})
	rows = append(rows, []string{"kind:", node.Kind})
	rows = append(rows, []string{"revision:", strconv.FormatInt(node.Revision, 10)})
	rows = append(rows, []string{"created:", createdAt})
	rows = append(rows, []string{"modified:", modifiedAt})
	if node.TrashedAt != "" {
		trashedAt, formatErr := formatHumanTimestamp(node.TrashedAt)
		if formatErr != nil {
			return formatErr
		}
		rows = append(rows, []string{"trashed:", trashedAt})
	}
	if node.Kind == "file" {
		rows = append(rows, []string{"version:", node.CurrentVersionID})
		rows = append(rows, []string{"sha256:", node.BlobHash})
		if node.MD5 != "" {
			rows = append(rows, []string{"md5:", node.MD5})
		}
		rows = append(rows, []string{"size:", strconv.FormatInt(node.Size, 10)})
		mimeType := "not recorded"
		if node.MimeType != "" {
			mimeType = strconv.Quote(node.MimeType)
		}
		rows = append(rows, []string{"mime:", mimeType})
		if node.SourceMetadata != nil {
			rows = append(rows, []string{"metadata:", fmt.Sprintf("%s (%d fields, %d warnings)", node.SourceMetadata.ContractVersion, len(node.SourceMetadata.Fields), len(node.SourceMetadata.Warnings))})
			for _, field := range node.SourceMetadata.Fields {
				value := sourceMetadataDisplayValue(field.Value)
				if field.Sensitive {
					value += " [sensitive]"
				}
				rows = append(rows, []string{"  " + field.Key + ":", value})
			}
		}
	}
	if err := termtext.WriteTable(cmd.OutOrStdout(), rows); err != nil {
		return fmt.Errorf("writing node details: %w", err)
	}
	return nil
}

func sourceMetadataDisplayValue(value document.SourceMetadataValueV1) string {
	switch value.Kind {
	case document.SourceMetadataString:
		if value.String != nil {
			return strconv.Quote(*value.String)
		}
	case document.SourceMetadataStringList:
		if value.Strings != nil {
			return strconv.Quote(strings.Join(value.Strings, "; "))
		}
	case document.SourceMetadataInteger:
		if value.Integer != nil {
			return strconv.FormatInt(*value.Integer, 10)
		}
	case document.SourceMetadataNumber:
		if value.Number != nil {
			return strconv.FormatFloat(*value.Number, 'g', -1, 64)
		}
	case document.SourceMetadataBoolean:
		if value.Boolean != nil {
			return strconv.FormatBool(*value.Boolean)
		}
	case document.SourceMetadataTimestamp:
		if value.Timestamp != nil {
			return strconv.Quote(value.Timestamp.Raw)
		}
	}
	return "not recorded"
}

func nodeState(node api.Node) string {
	if node.TrashedAt != "" {
		return "trashed"
	}
	return "live"
}

func init() {
	statCmd.Flags().BoolVar(&statJSON, "json", false, "print JSON to stdout")
	registerGroupedCommand(documentCmd, statCmd, "stat")
}
