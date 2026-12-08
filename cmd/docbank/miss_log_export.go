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
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/filepublish"
	"go.kenn.io/docbank/internal/misslog"
	"go.kenn.io/docbank/internal/store"
)

const missLogExportPageSize = 100

func newMissLogExportCmd() *cobra.Command {
	command := &cobra.Command{Use: "export", Short: "Save reviewed private misses to a new local file",
		Long: `Write labeled misses for human review in evaluation or answer-card intake.
The file is created on this computer, owner-only, and never replaces an
existing file. It contains private query text and stays after the receipts
are deleted. The command prints only counts.`}
	eval := &cobra.Command{Use: "eval <local-file>", Short: "Save reviewed examples as CSV", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return exportMissLog(cmd, args[0], func(w io.Writer) (func([]misslog.ReviewedExample) error, error) {
				out := csv.NewWriter(w)
				if err := out.Write(misslog.EvalCSVHeader); err != nil {
					return nil, err
				}
				return func(examples []misslog.ReviewedExample) error { return misslog.WriteEvalCSV(out, examples) }, nil
			})
		}}
	cards := &cobra.Command{Use: "cards <local-file>", Short: "Save reviewed examples as answer-card intake JSONL", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return exportMissLog(cmd, args[0], func(w io.Writer) (func([]misslog.ReviewedExample) error, error) {
				return func(examples []misslog.ReviewedExample) error { return misslog.WriteCardsJSONL(w, examples) }, nil
			})
		}}
	eval.Example = "  docbank miss-log export eval ./reviewed-misses.csv"
	cards.Example = "  docbank miss-log export cards ./card-intake.jsonl"
	command.AddCommand(eval, cards)
	return command
}

// exportMissLog pages through retained receipts, writes the reviewed ones to
// a private stage, and publishes it only after every page succeeds.
func exportMissLog(cmd *cobra.Command, raw string, begin func(io.Writer) (func([]misslog.ReviewedExample) error, error)) (retErr error) {
	// An interrupt cancels the export and still removes the private stage.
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
func writeReviewedMisses(ctx context.Context, c *daemonconn.Connection, write func([]misslog.ReviewedExample) error) (int, map[string]int, error) {
	skipped := map[string]int{}
	targets := map[int64]string{} // Node ID to current version, or "" when unavailable.
	exported := 0
	before := ""
	for {
		page, err := c.API().ListMissLog(ctx, &apiclient.ListMissLogRequestOptions{Query: &apiclient.ListMissLogQuery{
			Limit: new(int64(missLogExportPageSize)), Before: &before}})
		if err != nil {
			return 0, nil, err
		}
		examples := []misslog.ReviewedExample{}
		for _, receipt := range page.Items {
			example, reason := misslog.ReviewedExampleFor(receipt)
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
func expectedTargetSkip(ctx context.Context, c *daemonconn.Connection, targets map[int64]string, expected misslog.ExpectedDocument) (string, error) {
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
		return misslog.SkipExpectedUnavailable, nil
	case expected.ContentVersionID:
		return "", nil
	}
	return misslog.SkipExpectedChanged, nil
}
