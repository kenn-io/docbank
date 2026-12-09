package main

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/spf13/cobra"
	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/filepublish"
	"go.kenn.io/docbank/internal/store"
)

var missLogExportPageSize = 100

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

	var limit, offset int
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
			page, err := c.API().ListMissLog(cmd.Context(), &apiclient.ListMissLogRequestOptions{
				Query: &apiclient.ListMissLogQuery{Limit: new(int64(limit)), Offset: new(int64(offset))},
			})
			if err != nil {
				return err
			}
			return writeCLIJSON(cmd.OutOrStdout(), page)
		},
	}
	list.Flags().IntVar(&limit, "limit", 20, "maximum receipts (1–100)")
	list.Flags().IntVar(&offset, "offset", 0, "number of receipts to skip")

	var verdict string
	var expected int64
	label := &cobra.Command{
		Use:   "label <record-id>",
		Short: "Record whether a private miss had an answer in the vault",
		Args:  cobra.ExactArgs(1),
		Long: `Replace the label of one retained miss. Use --verdict missing when the vault
holds a document the search should have found, optionally naming that file
with --expected; the daemon pins its current version. Use --verdict
none_in_vault when the vault has no answer. Prints the stored label as JSON.`,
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
	label.Flags().Int64Var(&expected, "expected", 0, "node ID of the file the search should have found (missing only)")
	_ = label.MarkFlagRequired("verdict")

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

	command.AddCommand(list, label, remove, purge, newMissLogExportCmd())
	return command
}

func newMissLogExportCmd() *cobra.Command {
	command := &cobra.Command{
		Use:   "export",
		Short: "Save reviewed private misses to a new local file",
		Long: `Write labeled misses for human review in evaluation or answer-card intake.
The file is created on this computer, owner-only, and never replaces an
existing file. It contains private query text and stays after the receipts
are deleted. The command prints only counts.`,
	}
	eval := &cobra.Command{
		Use:     "eval <local-file>",
		Short:   "Save reviewed examples as CSV",
		Args:    cobra.ExactArgs(1),
		Example: "  docbank miss-log export eval ./reviewed-misses.csv",
		RunE: func(cmd *cobra.Command, args []string) error {
			return exportMissLog(cmd, args[0], func(w io.Writer) (func([]api.MissLogReviewedExample) error, error) {
				out := csv.NewWriter(w)
				if err := out.Write(api.MissLogEvalCSVHeader); err != nil {
					return nil, err
				}
				return func(examples []api.MissLogReviewedExample) error { return api.WriteMissLogEvalCSV(out, examples) }, nil
			})
		},
	}
	cards := &cobra.Command{
		Use:     "cards <local-file>",
		Short:   "Save reviewed examples as answer-card intake JSONL",
		Args:    cobra.ExactArgs(1),
		Example: "  docbank miss-log export cards ./card-intake.jsonl",
		RunE: func(cmd *cobra.Command, args []string) error {
			return exportMissLog(cmd, args[0], func(w io.Writer) (func([]api.MissLogReviewedExample) error, error) {
				return func(examples []api.MissLogReviewedExample) error { return api.WriteMissLogCardsJSONL(w, examples) }, nil
			})
		},
	}
	command.AddCommand(eval, cards)
	return command
}

// exportMissLog pages through retained receipts, writes the reviewed ones to
// a private stage, and publishes it only after every page succeeds.
func exportMissLog(cmd *cobra.Command, raw string, begin func(io.Writer) (func([]api.MissLogReviewedExample) error, error)) (retErr error) {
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
	write, err := begin(stage.File)
	if err != nil {
		return err
	}
	exported, skipped, err := writeReviewedMisses(ctx, c, write)
	if err != nil {
		return err
	}
	if err := errors.Join(stage.File.Sync(), stage.File.Close(), ctx.Err()); err != nil {
		return err
	}
	if _, err := filepublish.Publish(stage.Path(), destination, false); err != nil {
		return err
	}
	// The file is already published, so the summary is best effort.
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "exported: %d\n", exported)
	for _, reason := range slices.Sorted(maps.Keys(skipped)) {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "skipped %s: %d\n", reason, skipped[reason])
	}
	return nil
}

// writeReviewedMisses follows list pages to the end. Each page continues from
// the previous page's cursor, so deletions during the export never shift a
// later receipt out of view.
func writeReviewedMisses(ctx context.Context, c *daemonconn.Connection, write func([]api.MissLogReviewedExample) error) (int, map[string]int, error) {
	skipped := map[string]int{}
	targets := map[int64]string{} // Node ID to current version, or "" when unavailable.
	exported := 0
	before := ""
	for {
		page, err := c.API().ListMissLog(ctx, &apiclient.ListMissLogRequestOptions{
			Query: &apiclient.ListMissLogQuery{Limit: new(int64(missLogExportPageSize)), Before: &before},
		})
		if err != nil {
			return 0, nil, err
		}
		examples := []api.MissLogReviewedExample{}
		for _, receipt := range page.Items {
			example, reason := api.MissLogReviewedExampleFor(receipt)
			if reason == "" && example.Expected != nil {
				reason, err = expectedTargetSkip(ctx, c, targets, *example.Expected)
				if err != nil {
					return 0, nil, err
				}
			}
			if reason != "" {
				skipped[reason]++
				continue
			}
			examples = append(examples, example)
		}
		if err := write(examples); err != nil {
			return 0, nil, err
		}
		exported += len(examples)
		if page.NextBefore == "" {
			return exported, skipped, nil
		}
		before = page.NextBefore
	}
}

// expectedTargetSkip checks that the pinned file is still live and current.
// A newer version is never substituted.
func expectedTargetSkip(ctx context.Context, c *daemonconn.Connection, targets map[int64]string, expected api.MissLogExpectedDocument) (string, error) {
	current, ok := targets[expected.NodeID]
	if !ok {
		node, err := c.API().GetNode(ctx, &apiclient.GetNodeRequestOptions{PathParams: &apiclient.GetNodePath{ID: expected.NodeID}})
		switch {
		case errors.Is(err, store.ErrNotFound):
		case err != nil:
			return "", err
		case node.Path != "": // Live; folders have no current version.
			current = node.CurrentVersionID
		}
		targets[expected.NodeID] = current
	}
	switch current {
	case "":
		return api.MissLogSkipExpectedUnavailable, nil
	case expected.ContentVersionID:
		return "", nil
	}
	return api.MissLogSkipExpectedChanged, nil
}

func init() { rootCmd.AddCommand(newMissLogCmd()) }
