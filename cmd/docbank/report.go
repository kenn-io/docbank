package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/report"
)

const reportFileLimit int64 = 512 << 20

func writeReportCoverage(output io.Writer, summary report.Summary) error {
	if summary.ImportsOnly {
		if _, err := fmt.Fprintln(output, "email attachments aren't included"); err != nil {
			return fmt.Errorf("writing report scope: %w", err)
		}
	}
	if summary.State == "needs_review" {
		if _, err := fmt.Fprintln(output, "Review the document dates before the report can show counts"); err != nil {
			return fmt.Errorf("writing pending report coverage: %w", err)
		}
		return nil
	}
	coverage := summary.Coverage
	if _, err := fmt.Fprintf(output, "documents in date ranges: %d; searchable: %d; missing text: %d; incomplete related-file information: %d; dates from import or recorded time: %d\n",
		coverage.Scoped, coverage.Searchable, coverage.MissingText, coverage.IncompleteFamilies, coverage.FallbackDates); err != nil {
		return fmt.Errorf("writing report coverage: %w", err)
	}
	if coverage.MissingText > 0 || coverage.IncompleteFamilies > 0 {
		if _, err := fmt.Fprintln(output, "warning: counts exclude unavailable text and related-file information"); err != nil {
			return fmt.Errorf("writing report coverage limit: %w", err)
		}
	}
	for index, row := range summary.RowCoverage {
		if index >= len(summary.Terms) {
			break
		}
		if _, err := fmt.Fprintf(output, "term %d: %d searchable, %d missing text, %d with incomplete related-file information, import or recorded dates: %d\n",
			summary.Terms[index].Number, row.Searchable, row.MissingText, row.IncompleteFamilies, row.FallbackDates); err != nil {
			return fmt.Errorf("writing term coverage: %w", err)
		}
	}
	for _, warning := range coverage.Warnings {
		if _, err := fmt.Fprintf(output, "warning: %s\n", warning); err != nil {
			return fmt.Errorf("writing report warning: %w", err)
		}
	}
	return nil
}

func readReportJSON(path string, output any) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	bytes, err := io.ReadAll(io.LimitReader(file, 8<<20+1))
	if err != nil {
		return err
	}
	if len(bytes) > 8<<20 {
		return errors.New("report JSON exceeds 8 MiB")
	}
	return json.Unmarshal(bytes, output, json.RejectUnknownMembers(true))
}

func verifyReportFile(ctx context.Context, path string) (report.Verification, error) {
	file, err := os.Open(path)
	if err != nil {
		return report.Verification{}, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return report.Verification{}, err
	}
	budget := report.NewBudget(report.DefaultBudgetBytes)
	defer func() { _ = budget.Close() }()
	result, err := report.VerifyBundle(ctx, budget, file, info.Size())
	return result, reportPacketError(err)
}

// reportPacketError classifies a saved packet whose content fails verification.
func reportPacketError(err error) error {
	if errors.Is(err, report.ErrInvalidPacket) {
		return withHint(integrityError(err),
			`do not use this packet; save it again with "docbank report download <report-id>"`)
	}
	return err
}

func publishReportOutput(rawOutput string, overwrite bool, write func(*os.File) error) (retErr error) {
	destination, err := prepareGetDestination(rawOutput, overwrite)
	if err != nil {
		return err
	}
	staging, err := makePrivateStagingDirAt(filepath.Dir(destination), "docbank-report-")
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, staging.removeAll()) }()
	file, stagedPath, err := staging.createFile(filepath.Base(destination))
	if err != nil {
		return err
	}
	writeErr := write(file)
	closeErr := errors.Join(file.Sync(), file.Close())
	if err := errors.Join(writeErr, closeErr); err != nil {
		return err
	}
	return publishGetFile(stagedPath, destination, overwrite)
}

func downloadReportPacket(ctx context.Context, connection *daemonconn.Connection,
	id, output string, overwrite bool,
) error {
	return publishReportOutput(output, overwrite, func(file *os.File) error {
		budget := report.NewBudget(report.DefaultBudgetBytes)
		defer func() { _ = budget.Close() }()
		_, err := connection.DownloadTermReportTo(ctx, id, file, budget)
		return err
	})
}

// Follow the invoked spelling so legacy successful text remains compatible.
func reportCommandPath(cmd *cobra.Command) string {
	for parent := cmd.Parent(); parent != nil; parent = parent.Parent() {
		if parent.Name() == "report" || parent.Name() == "search-export" {
			return parent.CommandPath()
		}
	}
	return "docbank report"
}

func init() {
	root := &cobra.Command{
		Long: `Export per-term hit counts for a date range as an evidence ZIP.
Typical flow: create --input req.json --output out.zip; csv and verify work
offline on that ZIP. create returns a report ID for show, dates and revise;
history lists recorded runs; download saves a retained report.`,
		GroupID: groupSearch,
		Use:     "search-export",
		Short:   "Export search counts and review saved evidence"}
	terms := &cobra.Command{
		Example: `  docbank report create --input req.json --output out.zip`,
		Use:     "create",
		Short:   "Export search counts from the current vault",
		Args:    cobra.NoArgs}
	var input, output string
	var overwrite bool
	terms.Flags().StringVar(&input, "input", "", "versioned report request JSON file (required)")
	terms.Flags().StringVar(&output, "output", "", "destination for the evidence packet (required)")
	terms.Flags().BoolVar(&overwrite, "overwrite", false, "replace an existing destination")
	terms.RunE = func(cmd *cobra.Command, _ []string) error {
		if input == "" || output == "" {
			return usageError(fmt.Errorf("%s create requires --input and --output", reportCommandPath(cmd)))
		}
		if _, err := prepareGetDestination(output, overwrite); err != nil {
			return err
		}
		var request report.Request
		if err := readReportJSON(input, &request); err != nil {
			return err
		}
		connection, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		summary, err := connection.CreateTermReport(cmd.Context(), request)
		if err != nil {
			return err
		}
		if err := writeReportCoverage(cmd.OutOrStdout(), summary); err != nil {
			return fmt.Errorf("report %s; inspect with docbank report show %s: %w",
				summary.ID, summary.ID, err)
		}
		if summary.State == "needs_review" {
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "export %s needs date review; run %s dates %s, then %s revise %s --choices choices.json --output %s\n",
				summary.ID, reportCommandPath(cmd), summary.ID, reportCommandPath(cmd), summary.ID, output)
			if err != nil {
				return fmt.Errorf("report %s; run docbank report dates %s; "+
					"writing review instructions: %w", summary.ID, summary.ID, err)
			}
			return nil
		}
		if err := downloadReportPacket(cmd.Context(), connection, summary.ID, output, overwrite); err != nil {
			return reportDeliveryError(summary.ID, output, err)
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s · export %s · internally verified; source evidence not checked offline\n", output, summary.ID)
		if err != nil {
			return fmt.Errorf("report %s verified file is saved at %q; writing report output: %w",
				summary.ID, output, err)
		}
		return nil
	}

	verify := &cobra.Command{
		Example: `  docbank report verify out.zip`,
		Use:     "verify <report.zip>",
		Short:   "Check a report packet without opening a vault",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := verifyReportFile(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "internally consistent: %t; source verified: %t\n", result.InternallyConsistent, result.SourceVerified)
			if err != nil {
				return fmt.Errorf("writing report verification: %w", err)
			}
			return nil
		}}

	csv := &cobra.Command{
		Example: `  docbank report csv out.zip --output counts.csv`,
		Use:     "csv <report.zip>",
		Short:   "Extract verified report counts without opening a vault",
		Args:    cobra.ExactArgs(1)}
	var csvOutput string
	var csvOverwrite bool
	csv.Flags().StringVar(&csvOutput, "output", "", "destination for search-export.csv")
	csv.Flags().BoolVar(&csvOverwrite, "overwrite", false, "replace an existing destination")
	csv.RunE = func(cmd *cobra.Command, args []string) error {
		if csvOutput == "" {
			return usageError(fmt.Errorf("%s csv requires --output", reportCommandPath(cmd)))
		}
		return publishReportOutput(csvOutput, csvOverwrite, func(file *os.File) error {
			packet, err := os.Open(args[0])
			if err != nil {
				return err
			}
			defer func() { _ = packet.Close() }()
			info, err := packet.Stat()
			if err != nil {
				return err
			}
			if info.Size() > reportFileLimit {
				return report.ErrInvalidPacket
			}
			budget := report.NewBudget(report.DefaultBudgetBytes)
			defer func() { _ = budget.Close() }()
			content, err := report.ExtractVerifiedCSV(cmd.Context(), budget, packet, info.Size())
			if err != nil {
				return reportPacketError(err)
			}
			_, err = file.Write(content)
			return err
		})
	}

	dates := &cobra.Command{
		Example: `  docbank report dates <report-id>`,
		Use:     "dates <report-id>",
		Short:   "Inspect frozen date candidates",
		Args:    cobra.ExactArgs(1)}
	var cursor string
	var limit int
	dates.Flags().StringVar(&cursor, "cursor", "", "continue from a date-page cursor")
	dates.Flags().IntVar(&limit, "limit", 50, "maximum members on this page (1–100)")
	dates.RunE = func(cmd *cobra.Command, args []string) error {
		connection, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		page, err := connection.TermReportDates(cmd.Context(), args[0], report.DatePageRequest{Cursor: cursor, Limit: limit})
		if err != nil {
			return err
		}
		return writeCLIJSON(cmd.OutOrStdout(), page)
	}

	revise := &cobra.Command{
		Example: `  docbank report revise <report-id> --choices choices.json --output revised.zip`,
		Use:     "revise <report-id>",
		Short:   "Apply reviewed dates to a frozen report",
		Args:    cobra.ExactArgs(1)}
	var choicesPath, revisionOutput string
	var revisionOverwrite bool
	revise.Flags().StringVar(&choicesPath, "choices", "", "JSON array of evidence-bound date choices")
	revise.Flags().StringVar(&revisionOutput, "output", "", "destination for the revised evidence packet")
	revise.Flags().BoolVar(&revisionOverwrite, "overwrite", false, "replace an existing destination")
	revise.RunE = func(cmd *cobra.Command, args []string) error {
		if choicesPath == "" || revisionOutput == "" {
			return usageError(fmt.Errorf("%s revise requires --choices and --output", reportCommandPath(cmd)))
		}
		if _, err := prepareGetDestination(revisionOutput, revisionOverwrite); err != nil {
			return err
		}
		var choices []report.DateChoice
		if err := readReportJSON(choicesPath, &choices); err != nil {
			return err
		}
		connection, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		summary, err := connection.ReviseTermReport(cmd.Context(), args[0], choices)
		if err != nil {
			return err
		}
		if err := writeReportCoverage(cmd.OutOrStdout(), summary); err != nil {
			return fmt.Errorf("report %s; inspect with docbank report show %s: %w",
				summary.ID, summary.ID, err)
		}
		if summary.State == "needs_review" {
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "export %s still needs date review; run %s dates %s\n", summary.ID, reportCommandPath(cmd), summary.ID)
			if err != nil {
				return fmt.Errorf("report %s; run docbank report dates %s; "+
					"writing revision status: %w", summary.ID, summary.ID, err)
			}
			return nil
		}
		if err := downloadReportPacket(cmd.Context(), connection, summary.ID, revisionOutput, revisionOverwrite); err != nil {
			return reportDeliveryError(summary.ID, revisionOutput, err)
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s · export %s · internally verified; source evidence not checked offline\n", revisionOutput, summary.ID)
		if err != nil {
			return fmt.Errorf("report %s verified file is saved at %q; writing revision status: %w",
				summary.ID, revisionOutput, err)
		}
		return nil
	}
	root.AddCommand(terms, verify, csv, dates, revise)
	root.AddCommand(newReportShowCommand(), newReportHistoryCommand())
	root.AddCommand(newReportDownloadCommand(), newReportReleaseCommand())
	registerGroupedCommand(rootCmd, root, "report")
}
