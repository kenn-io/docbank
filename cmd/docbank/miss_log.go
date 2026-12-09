package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/filepublish"
)

var missLogExportPageSize = 100

type missLogExportRecord struct {
	SourceRecordID string                       `json:"source_record_id"`
	Question       string                       `json:"question"`
	Verdict        string                       `json:"verdict"`
	Expected       *api.MissLogExpectedDocument `json:"expected,omitempty"`
}

func newMissLogCmd() *cobra.Command {
	command := &cobra.Command{
		Use:     "miss-log",
		Short:   "Manage private search misses through the daemon",
		GroupID: groupSearch,
		Long: `Record empty searches only after opting in with [miss_log] enabled = true.
The daemon reads [miss_log] at startup: run 'docbank daemon restart' after
changing it, or a running daemon keeps its earlier setting.
The log contains private query text.
Management uses the master daemon credential even when recording is off.`,
	}

	var limit int
	var before string
	list := &cobra.Command{
		Use:     "list",
		Short:   "List private miss receipts as JSON",
		Args:    cobra.NoArgs,
		Example: "  docbank miss-log list --limit 20",
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := daemonconn.Ensure(cmd.Context())
			if err != nil {
				return err
			}
			query := &apiclient.ListMissLogQuery{Limit: new(int64(limit))}
			if before != "" {
				query.Before = &before
			}
			page, err := c.API().ListMissLog(cmd.Context(), &apiclient.ListMissLogRequestOptions{Query: query})
			if err != nil {
				return err
			}
			return writeCLIJSON(cmd.OutOrStdout(), page)
		},
	}
	list.Flags().IntVar(&limit, "limit", 20, "maximum receipts (1–100)")
	list.Flags().StringVar(&before, "before", "", "next_before cursor from the previous page")

	var verdict string
	var expected int64
	label := &cobra.Command{
		Use:   "label <record-id>",
		Short: "Record whether a private miss had an answer in the vault",
		Args:  cobra.ExactArgs(1),
		Long: `Replace the label of one retained miss. Use --verdict missing with
--expected <node-id> when the vault holds a live file the search should have
found; the daemon pins its current version. Use --verdict none_in_vault when
the vault has no answer. Prints the stored label as JSON.`,
		Example: "  docbank miss-log label <record-id> --verdict missing --expected 42\n  docbank miss-log label <record-id> --verdict none_in_vault",
		RunE: func(cmd *cobra.Command, args []string) error {
			body := apiclient.MissLogLabelRequest{Verdict: verdict}
			if cmd.Flags().Changed("expected") {
				body.ExpectedNodeID = &expected
			}
			c, err := daemonconn.Ensure(cmd.Context())
			if err != nil {
				return err
			}
			stored, err := c.API().LabelMissLogRecord(cmd.Context(), &apiclient.LabelMissLogRecordRequestOptions{
				PathParams: &apiclient.LabelMissLogRecordPath{ID: args[0]},
				Body:       &body,
			})
			if err != nil {
				return err
			}
			return writeCLIJSON(cmd.OutOrStdout(), stored)
		},
	}
	label.Flags().StringVar(&verdict, "verdict", "", "missing or none_in_vault")
	label.Flags().Int64Var(&expected, "expected", 0, "node ID of the live file the search should have found (required for missing)")
	_ = label.MarkFlagRequired("verdict")

	exportCmd := &cobra.Command{
		Use:     "export <local-file>",
		Short:   "Save reviewed private misses as JSONL",
		Args:    cobra.ExactArgs(1),
		Example: "  docbank miss-log export ./reviewed-misses.jsonl",
		Long: `Write labeled misses as JSONL to a new owner-only local file for evaluation
or answer-card intake. Never overwrites an existing file and prints only counts.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return exportMissLogJSONL(cmd, args[0])
		},
	}

	remove := &cobra.Command{
		Use:     "delete <record-id>",
		Short:   "Delete one private miss receipt",
		Args:    cobra.ExactArgs(1),
		Example: "  docbank miss-log delete <record-id>",
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := daemonconn.Ensure(cmd.Context())
			if err != nil {
				return err
			}
			_, err = c.API().DeleteMissLogRecord(cmd.Context(), &apiclient.DeleteMissLogRecordRequestOptions{
				PathParams: &apiclient.DeleteMissLogRecordPath{ID: args[0]},
			})
			return err
		},
	}

	purge := &cobra.Command{
		Use:     "purge",
		Short:   "Delete all private miss receipts",
		Args:    cobra.NoArgs,
		Example: "  docbank miss-log purge",
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := daemonconn.Ensure(cmd.Context())
			if err != nil {
				return err
			}
			_, err = c.API().DeleteMissLog(cmd.Context())
			return err
		},
	}

	command.AddCommand(list, label, exportCmd, remove, purge)
	return command
}

// exportMissLogJSONL pages through retained receipts by cursor, writes labeled
// examples to a private stage, and publishes only after every page succeeds.
func exportMissLogJSONL(cmd *cobra.Command, raw string) (retErr error) {
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	destination, err := prepareNewDestination("miss log export destination", raw)
	if err != nil {
		return err
	}
	c, err := daemonconn.Ensure(ctx)
	if err != nil {
		return err
	}
	stage, err := filepublish.CreateStage(filepath.Dir(destination), "docbank-miss-log-export-")
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, stage.Cleanup()) }()
	exported, skipped, err := writeReviewedMissesJSONL(ctx, c, stage.File)
	if err != nil {
		return err
	}
	if err := errors.Join(stage.File.Sync(), stage.File.Close(), ctx.Err()); err != nil {
		return err
	}
	if _, err := filepublish.Publish(stage.Path(), destination, false); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "exported: %d\nskipped: %d\n", exported, skipped)
	return nil
}

func writeReviewedMissesJSONL(ctx context.Context, c *daemonconn.Connection, w io.Writer) (int, int, error) {
	exported, skipped := 0, 0
	before := ""
	for {
		page, err := c.API().ListMissLog(ctx, &apiclient.ListMissLogRequestOptions{
			Query: &apiclient.ListMissLogQuery{Limit: new(int64(missLogExportPageSize)), Before: &before},
		})
		if err != nil {
			return 0, 0, err
		}
		for _, receipt := range page.Items {
			if receipt.Label == nil || strings.TrimSpace(receipt.Query) == "" {
				skipped++
				continue
			}
			record := missLogExportRecord{
				SourceRecordID: receipt.ID,
				Question:       receipt.Query,
				Verdict:        receipt.Label.Verdict,
				Expected:       receipt.Label.Expected,
			}
			if err := json.MarshalWrite(w, record); err != nil {
				return 0, 0, err
			}
			if _, err := io.WriteString(w, "\n"); err != nil {
				return 0, 0, err
			}
			exported++
		}
		if page.NextBefore == "" {
			return exported, skipped, nil
		}
		before = page.NextBefore
	}
}

func init() { rootCmd.AddCommand(newMissLogCmd()) }
