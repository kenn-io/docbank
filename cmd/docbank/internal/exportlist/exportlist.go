// Package exportlist provides the `docbank export list` command.
package exportlist

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"strconv"

	"github.com/spf13/cobra"
	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/kit/tui/termtext"
)

// NewCommand returns the command. It prints JSON when asJSON is set.
func NewCommand(asJSON *bool) *cobra.Command {
	return &cobra.Command{
		Example: `  docbank export list`,
		Use:     "list",
		Short:   "List your retained export jobs and when they expire",
		Long: `List the export jobs that take up your slots, oldest first.
CLI calls and other API-key clients share the same jobs, so the list can
include one that another client started.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			connection, err := daemonconn.Ensure(cmd.Context())
			if err != nil {
				return err
			}
			jobs, err := connection.API().ListExportJobs(cmd.Context())
			if err != nil {
				return err
			}
			if *asJSON {
				if err := json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), jobs); err != nil {
					return fmt.Errorf("writing JSON output: %w", err)
				}
				return nil
			}
			return write(cmd.OutOrStdout(), jobs.Items)
		},
	}
}

func write(w io.Writer, jobs []bundle.Job) error {
	if len(jobs) == 0 {
		if _, err := fmt.Fprintln(w, "no retained export jobs"); err != nil {
			return fmt.Errorf("writing export jobs: %w", err)
		}
		return nil
	}
	rows := [][]string{{"JOB", "STATE", "CREATED", "EXPIRES", "BYTES"}}
	for _, job := range jobs {
		rows = append(rows, []string{job.ID, string(job.State), job.CreatedAt, job.ExpiresAt, strconv.FormatInt(job.CompletedBytes, 10)})
	}
	if err := termtext.WriteTable(w, rows); err != nil {
		return fmt.Errorf("writing export jobs: %w", err)
	}
	return nil
}
