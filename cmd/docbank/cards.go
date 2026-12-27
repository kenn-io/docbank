package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/docbank/internal/answercard"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/kit/cliflag"
	"go.kenn.io/kit/tui/termtext"
)

var (
	cardsRoot       string
	cardsMatchLimit int
	cardsDeep       bool
	cardsJSON       bool
	cardsRun        bool
	cardsYes        bool
	cardsRebind     bool
)

var cardsCmd = &cobra.Command{
	Use:     "cards",
	Short:   "Manage cards",
	Long:    "Inspect, approve, and match answer cards against their cited sources.",
	GroupID: groupDocuments,
}

var cardsCheckCmd = &cobra.Command{
	Use:     "check",
	Short:   "Report answer card states",
	Args:    cobra.NoArgs,
	Example: "  docbank cards check --root /answer-cards --json",
	RunE: func(cmd *cobra.Command, _ []string) error {
		if cardsRun {
			if err := cliflag.RejectBlank(cmd, "root"); err != nil {
				return usageError(err)
			}
		}
		c, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		var report answercard.Report
		if cardsRun {
			report, err = answercard.CheckRun(cmd.Context(), c, cardsRoot, cardsDeep)
		} else {
			report, err = answercard.Check(cmd.Context(), c, cardsRoot, cardsDeep)
		}
		if err != nil {
			return err
		}
		if cardsJSON {
			return writeCLIJSON(cmd.OutOrStdout(), report)
		}
		return writeCardsTable(cmd.OutOrStdout(), report.Items)
	},
}

func writeCardsTable(out io.Writer, items []answercard.ReportItem) error {
	rows := [][]string{{"STATE", "REASON", "PATH"}}
	for _, row := range items {
		rowReason := strings.Join(strings.Fields(row.Reason), " ")
		displayReason := rowReason
		if row.Citation != nil && rowReason != "" {
			displayReason = fmt.Sprintf("citation %d: %s", *row.Citation, rowReason)
		}
		rows = append(rows, []string{row.State, displayReason, displayName(row.Path)})
		for _, issue := range row.CitationIssues {
			issueReason := strings.Join(strings.Fields(issue.Reason), " ")
			if row.Citation != nil && issue.Citation == *row.Citation && issueReason == rowReason {
				continue
			}
			rows = append(rows, []string{fmt.Sprintf("  citation %d", issue.Citation), issueReason})
		}
	}
	if err := termtext.WriteTable(out, rows); err != nil {
		return fmt.Errorf("writing card states: %w", err)
	}
	return nil
}

var cardsApproveCmd = &cobra.Command{
	Use:     "approve <path-or-id>",
	Short:   "Approve an answer card after checking its sources",
	Args:    cobra.ExactArgs(1),
	Example: "  docbank cards approve /answer-cards/policy.md",
	RunE: func(cmd *cobra.Command, args []string) error {
		selector, err := parseNodeSelector(args[0])
		if err != nil {
			return err
		}
		c, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		node, err := selector.resolve(cmd.Context(), c)
		if err != nil {
			return err
		}
		root, err := answercard.NormalizeRoot(cardsRoot)
		if err != nil {
			return fmt.Errorf("invalid_card: invalid root: %w", err)
		}
		if !answercard.UnderRoot(node.Path, root) {
			return fmt.Errorf("invalid_card: card is outside root %s", root)
		}
		err = answercard.Approve(cmd.Context(), c, node, cardsRebind, func(card answercard.Card, paths []string) (bool, error) {
			w := cmd.OutOrStdout()
			if _, err := fmt.Fprintf(w, "Question: %s\n", card.Question); err != nil {
				return false, fmt.Errorf("writing approval preview: %w", err)
			}
			for _, a := range card.Alternates {
				if _, err := fmt.Fprintf(w, "Alternate: %s\n", a); err != nil {
					return false, fmt.Errorf("writing approval preview: %w", err)
				}
			}
			if _, err := fmt.Fprintf(w, "Answer: %s\n", card.Answer); err != nil {
				return false, fmt.Errorf("writing approval preview: %w", err)
			}
			for i, cite := range card.Citations {
				if _, err := fmt.Fprintf(w, "[%d] %s: %s\n", i+1, paths[i], cite.Quote); err != nil {
					return false, fmt.Errorf("writing approval preview: %w", err)
				}
			}
			if cardsYes {
				return true, nil
			}
			if _, err := fmt.Fprint(w, "Approve this card? [y/N] "); err != nil {
				return false, fmt.Errorf("writing approval preview: %w", err)
			}
			line, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
			if err != nil && (!errors.Is(err, io.EOF) || len(line) == 0) {
				return false, fmt.Errorf("reading approval confirmation: %w", err)
			}
			line = strings.TrimSpace(line)
			return strings.EqualFold(line, "y") || strings.EqualFold(line, "yes"), nil
		})
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintln(cmd.OutOrStdout(), "Card approved."); err != nil {
			return fmt.Errorf("writing approval result: %w", err)
		}
		return nil
	},
}

var cardsMatchCmd = &cobra.Command{
	Use:     "match <question...>",
	Short:   "Find freshly verified approved answers",
	Args:    cobra.MinimumNArgs(1),
	Example: "  docbank cards match when does the policy renew --json",
	RunE: func(cmd *cobra.Command, args []string) error {
		if cardsMatchLimit < 1 || cardsMatchLimit > 10 {
			return usageError(errors.New("limit must be between 1 and 10"))
		}
		c, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		result, err := answercard.Match(cmd.Context(), c, strings.Join(args, " "), cardsRoot, cardsMatchLimit)
		if err != nil {
			return err
		}
		if cardsJSON {
			return writeCLIJSON(cmd.OutOrStdout(), result)
		}
		w := cmd.OutOrStdout()
		if result.Status == "no_match" {
			if _, err := fmt.Fprintln(w, "No matching approved answer."); err != nil {
				return fmt.Errorf("writing no-match result: %w", err)
			}
		}
		for _, match := range result.Matches {
			if _, err := fmt.Fprintf(w, "%s (%.2f)\n%s\n%s\n", match.Card.Path, match.Score, match.Question, match.Answer); err != nil {
				return fmt.Errorf("writing answer card match: %w", err)
			}
			for i, cite := range match.Citations {
				if _, err := fmt.Fprintf(w, "[%d] node %d: %s\n", i+1, cite.NodeID, cite.Quote); err != nil {
					return fmt.Errorf("writing answer card citation: %w", err)
				}
			}
		}
		for _, card := range result.StaleCards {
			if _, err := fmt.Fprintf(w, "Stale: %s (%s)\n", card.Path, card.Reason); err != nil {
				return fmt.Errorf("writing stale card notice: %w", err)
			}
		}
		return nil
	},
}

func init() {
	cardsCheckCmd.Flags().StringVar(&cardsRoot, "root", "/answer-cards", "card folder")
	cardsCheckCmd.Flags().BoolVar(&cardsDeep, "deep", false, "resolve cited quotations")
	cardsCheckCmd.Flags().BoolVar(&cardsRun, "run", false, "record newly stale cards")
	cardsCheckCmd.Flags().BoolVar(&cardsJSON, "json", false, "print JSON to stdout")
	cardsApproveCmd.Flags().StringVar(&cardsRoot, "root", "/answer-cards", "card folder")
	cardsApproveCmd.Flags().BoolVar(&cardsRebind, "rebind", false, "find saved quotes uniquely in current renditions before approval")
	cardsApproveCmd.Flags().BoolVar(&cardsYes, "yes", false, "approve without prompting")
	cardsMatchCmd.Flags().StringVar(&cardsRoot, "root", "/answer-cards", "card folder")
	cardsMatchCmd.Flags().IntVar(&cardsMatchLimit, "limit", 3, "maximum matches (1–10)")
	cardsMatchCmd.Flags().BoolVar(&cardsJSON, "json", false, "print JSON to stdout")
	cardsCmd.AddCommand(cardsCheckCmd, cardsApproveCmd, cardsMatchCmd)
	rootCmd.AddCommand(cardsCmd)
}
