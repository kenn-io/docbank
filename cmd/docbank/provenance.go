package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"

	"github.com/spf13/cobra"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/kit/tui/termtext"
)

var (
	provenanceLimit  int
	provenanceOffset int
	provenanceJSON   bool
)

var provenanceCmd = &cobra.Command{
	Example: `  docbank document provenance id:12 --json`,
	GroupID: groupDocuments,
	Use:     "provenance <path-or-id>",
	Short:   "Show where a document came from",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if provenanceLimit < 1 || provenanceLimit > corestore.MaxProvenancePageSize {
			return usageError(fmt.Errorf(
				"--limit must be between 1 and %d", corestore.MaxProvenancePageSize,
			))
		}
		if provenanceOffset < 0 {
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
		page, err := c.Provenance(cmd.Context(), node.ID, provenanceLimit, provenanceOffset)
		if err != nil {
			return err
		}
		if provenanceJSON {
			return writeProvenanceJSON(cmd, page)
		}
		return writeProvenance(cmd, page)
	},
}

func writeProvenanceJSON(cmd *cobra.Command, page api.ProvenancePage) error {
	enc := jsontext.NewEncoder(cmd.OutOrStdout())
	if err := json.MarshalEncode(enc, page); err != nil {
		return fmt.Errorf("writing provenance JSON: %w", err)
	}
	return nil
}

func writeProvenance(cmd *cobra.Command, page api.ProvenancePage) error {
	rows := [][]string{{"Node:", formatNodeSelector(page.Node.ID)}}
	if page.Node.Path == "" {
		rows = append(rows, []string{"State:", "trashed"})
	} else {
		rows = append(rows, []string{"Path:", strconv.Quote(page.Node.Path)})
	}
	if page.Total == 0 {
		rows = append(rows, []string{"Provenance:", "none recorded"})
	} else if len(page.Items) == 0 {
		rows = append(rows, []string{"Provenance:", fmt.Sprintf("no facts at offset %d (%d total)", page.Offset, page.Total)})
	} else {
		for i, fact := range page.Items {
			if i > 0 {
				rows = append(rows, nil)
			}
			state := "superseded"
			if fact.Active {
				state = "active"
			}
			rows = append(rows, []string{"Provenance:", fact.Identity})
			rows = append(rows, []string{"Status:", state})
			rows = append(rows, []string{"Ingest:", fmt.Sprintf("%s at %s", fact.IngestID, fact.IngestStartedAt)})
			if fact.URLFetch == nil {
				rows = append(rows, []string{"Source:", fmt.Sprintf("%s / %s", strconv.Quote(fact.SourceKind), strconv.Quote(fact.SourceDescription))})
			}
			rows = append(rows, []string{"Original path:", strconv.Quote(fact.OriginalPath)})
			if f := fact.URLFetch; f != nil {
				rows = append(rows, []string{"Requested URL:", strconv.Quote(f.RequestedURL)})
				rows = append(rows, []string{"Final URL:", strconv.Quote(f.FinalURL)})
				rows = append(rows, []string{"Fetch time:", strconv.Quote(f.FetchedAt)})
				if len(f.ETag) > 0 {
					rows = append(rows, []string{"ETag:", strconv.Quote(string(f.ETag))})
				}
				if len(f.LastModified) > 0 {
					rows = append(rows, []string{"Last-Modified:", strconv.Quote(string(f.LastModified))})
				}
			}
			if fact.OriginalMTime != nil {
				rows = append(rows, []string{"Original modified:", *fact.OriginalMTime})
			}
			if fact.Supersedes != nil {
				rows = append(rows, []string{"Supersedes:", *fact.Supersedes})
			}
		}
	}
	if err := termtext.WriteTable(cmd.OutOrStdout(), rows); err != nil {
		return fmt.Errorf("writing provenance: %w", err)
	}
	if page.Offset+len(page.Items) < page.Total {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(),
			"showing %d-%d of %d (use --offset to continue)\n",
			page.Offset+1, page.Offset+len(page.Items), page.Total)
	}
	return nil
}

func init() {
	provenanceCmd.Flags().IntVar(&provenanceLimit, "limit", 100,
		"maximum provenance records to return (1-1000)")
	provenanceCmd.Flags().IntVar(&provenanceOffset, "offset", 0,
		"number of provenance records to skip")
	provenanceCmd.Flags().BoolVar(&provenanceJSON, "json", false,
		"print JSON to stdout")
	registerGroupedCommand(documentCmd, provenanceCmd, "provenance")
}
