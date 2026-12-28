package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/daemonconn"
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
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 2, 4, 2, ' ', 0)
	_, _ = fmt.Fprintf(w, "Node:\t%s\n", formatNodeSelector(page.Node.ID))
	if page.Node.Path == "" {
		_, _ = fmt.Fprintln(w, "State:\ttrashed")
	} else {
		_, _ = fmt.Fprintf(w, "Path:\t%s\n", strconv.Quote(page.Node.Path))
	}
	if page.Total == 0 {
		_, _ = fmt.Fprintln(w, "Provenance:\tnone recorded")
	} else if len(page.Items) == 0 {
		_, _ = fmt.Fprintf(w, "Provenance:\tno facts at offset %d (%d total)\n",
			page.Offset, page.Total)
	} else {
		for i, fact := range page.Items {
			if i > 0 {
				_, _ = fmt.Fprintln(w)
			}
			state := "superseded"
			if fact.Active {
				state = "active"
			}
			_, _ = fmt.Fprintf(w, "Provenance:\t%s\n", fact.Identity)
			_, _ = fmt.Fprintf(w, "Status:\t%s\n", state)
			_, _ = fmt.Fprintf(w, "Ingest:\t%s at %s\n", fact.IngestID, fact.IngestStartedAt)
			if fact.URLFetch == nil {
				_, _ = fmt.Fprintf(w, "Source:\t%s / %s\n",
					strconv.Quote(fact.SourceKind), strconv.Quote(fact.SourceDescription))
			}
			_, _ = fmt.Fprintf(w, "Original path:\t%s\n", strconv.Quote(fact.OriginalPath))
			if f := fact.URLFetch; f != nil {
				_, _ = fmt.Fprintf(w, "Requested URL:\t%s\nFinal URL:\t%s\nFetch time:\t%s\n", strconv.Quote(f.RequestedURL), strconv.Quote(f.FinalURL), strconv.Quote(f.FetchedAt))
				if len(f.ETag) > 0 {
					_, _ = fmt.Fprintf(w, "ETag:\t%s\n", strconv.Quote(string(f.ETag)))
				}
				if len(f.LastModified) > 0 {
					_, _ = fmt.Fprintf(w, "Last-Modified:\t%s\n", strconv.Quote(string(f.LastModified)))
				}
			}
			if fact.OriginalMTime != nil {
				_, _ = fmt.Fprintf(w, "Original modified:\t%s\n", *fact.OriginalMTime)
			}
			if fact.Supersedes != nil {
				_, _ = fmt.Fprintf(w, "Supersedes:\t%s\n", *fact.Supersedes)
			}
		}
	}
	if err := w.Flush(); err != nil {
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
