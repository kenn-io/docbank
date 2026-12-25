package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"uuid"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/cliflag"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/loadfile"
)

var (
	packagePreflightProfile        string
	packagePreflightPageMapProfile string
	packagePreflightEncoding       string
	packagePreflightMap            string
	packagePreflightJSON           bool
	packageImportInto              string
	packageImportName              string
	packageImportParty             string
	packageImportOperation         string
	packageImportPartial           bool
	packageImportSuppliedText      bool
	packageImportJSON              bool
	packageListDirection           string
	packageListAfter               string
	packageReadLimit               int
	packageReadAfterOrdinal        int
	packageReadAfterRowID          string
	packageReadJSON                bool
	packageExportProfile           string
	packageExportSourcePackage     string
	packageExportBatesAllocation   string
	packageExportOverwrite         bool
)

var packageCmd = &cobra.Command{
	Long: `A load-file package is a litigation production (DAT/OPT/LFP).
Received: preflight <local-dir> --profile P --encoding E ->
import <preflight-id> --name N --into /folder -> import status <operation-id>.
Produced: export <snapshot-id> out.zip --profile P.
<snapshot-id> must be a sealed collection snapshot UUID. A package import
creates one; read snapshot_id with docbank package list --json or
docbank package show <package-id> --json. The CLI does not create a sealed
snapshot from an arbitrary document selection; workspace query snapshots are
temporary and cannot be used.
Package and row IDs come from list, show, members and receipts.`,
	GroupID: groupProductions,
	Use:     "package",
	Short:   "Inspect and exchange load-file packages",
}

var packagePreflightCmd = &cobra.Command{
	Example: `  docbank package preflight ./received --profile dat-concordance-v1 --encoding utf-8 --json`,
	Use:     "preflight <local-dir>",
	Short:   "Validate a received load-file package without importing it",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if packagePreflightProfile == "" {
			return usageError(errors.New("--profile is required"))
		}
		if packagePreflightEncoding == "" {
			return usageError(errors.New("--encoding is required"))
		}
		var mapping []byte
		if packagePreflightMap != "" {
			var err error
			mapping, err = os.ReadFile(packagePreflightMap)
			if err != nil {
				return fmt.Errorf("reading package mapping: %w", err)
			}
		}
		request := api.PackagePreflightRequest{Profile: packagePreflightProfile, PageMapProfile: packagePreflightPageMapProfile, Encoding: packagePreflightEncoding, Mapping: mapping}
		reference, err := packagePreflightSource(args[0])
		if err != nil {
			return err
		}
		request.SourceKind, request.SourceRef = "root", reference
		c, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		result, err := c.API().CreatePackagePreflight(cmd.Context(), &apiclient.CreatePackagePreflightRequestOptions{Body: &request})
		if err != nil {
			return err
		}
		if packagePreflightJSON {
			return writeCLIJSON(cmd.OutOrStdout(), result)
		}
		if _, err = fmt.Fprintf(cmd.OutOrStdout(), "preflight %s: %d records, %d pages, blocking=%t\n", result.PreflightID, result.Records, result.Pages, result.Blocking); err != nil {
			return fmt.Errorf("writing package preflight: %w", err)
		}
		for _, diagnostic := range result.Diagnostics {
			if diagnostic.Severity == "warning" {
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "warning: %s\n", diagnostic.Detail); err != nil {
					return fmt.Errorf("writing package warning: %w", err)
				}
			}
		}
		if remaining := result.DiagnosticCount - len(result.Diagnostics); remaining > 0 {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%d more diagnostics not shown\n", remaining); err != nil {
				return fmt.Errorf("writing package diagnostic count: %w", err)
			}
		}
		return nil
	},
}

var packageImportCmd = &cobra.Command{
	Example: `  docbank package import <preflight-id> --name acme-production --into /cases/acme --json`,
	Long: `Requires: successful package preflight ID, --name, and an existing
destination folder (--into).
Returns an operation ID; use import status <operation-id> until terminal,
or import cancel <operation-id> to request cancellation.`,
	Use:   "import <preflight-id>",
	Short: "Start a durable load-file import from a successful preflight",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if packageImportName == "" {
			return usageError(errors.New("--name is required"))
		}
		operation := packageImportOperation
		if operation == "" {
			operation = uuid.New().String()
		}
		client, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		result, err := client.API().CreatePackageImport(cmd.Context(), &apiclient.CreatePackageImportRequestOptions{Body: &api.PackageImportRequest{
			PreflightID: args[0], Into: packageImportInto, Name: packageImportName,
			Party: packageImportParty, OperationID: operation,
			AcceptPartial: packageImportPartial, IndexSuppliedText: packageImportSuppliedText,
		}})
		if err != nil {
			return err
		}
		return writePackageImport(cmd, result)
	},
}

var packageImportStatusCmd = &cobra.Command{
	Example: `  docbank package import status <operation-id> --json`,
	Use:     "status <operation-id>",
	Short:   "Read load-file import progress",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		operation, err := uuid.Parse(args[0])
		if err != nil {
			return usageError(errors.New("operation ID must be a UUID"))
		}
		client, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		result, err := client.API().ReadPackageImport(cmd.Context(), &apiclient.ReadPackageImportRequestOptions{
			PathParams: &apiclient.ReadPackageImportPath{OperationID: operation},
		})
		if err != nil {
			return err
		}
		return writePackageImport(cmd, result)
	},
}

var packageImportCancelCmd = &cobra.Command{
	Example: `  docbank package import cancel <operation-id>`,
	Use:     "cancel <operation-id>",
	Short:   "Cancel a queued or running load-file import",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		operation, err := uuid.Parse(args[0])
		if err != nil {
			return usageError(errors.New("operation ID must be a UUID"))
		}
		client, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		result, err := client.API().CancelPackageImport(cmd.Context(), &apiclient.CancelPackageImportRequestOptions{
			PathParams: &apiclient.CancelPackageImportPath{OperationID: operation},
		})
		if err != nil {
			return err
		}
		return writePackageImport(cmd, result)
	},
}

var packageExportCmd = &cobra.Command{
	Example: `  docbank package export <snapshot-id> ./produced.zip --profile export-dat-pdf-v1`,
	Use:     "export <snapshot-id> <local-file>",
	Short:   "Build and download a verified load-file export",
	Args:    cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) (retErr error) {
		if packageExportProfile == "" {
			return usageError(errors.New("--profile is required"))
		}
		snapshot, err := uuid.Parse(args[0])
		if err != nil {
			return usageError(errors.New("snapshot ID must be a UUID"))
		}
		destination, err := prepareGetDestination(args[1], packageExportOverwrite)
		if err != nil {
			return err
		}
		layout, err := home.Resolve()
		if err != nil {
			return err
		}
		inside, err := layout.ContainsDirectory(filepath.Dir(destination))
		if err != nil {
			return err
		}
		if inside {
			return usageError(errors.New("export destination must be outside the Docbank data directory"))
		}
		connection, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		staging, err := makePrivateStagingDirAt(filepath.Dir(destination), "docbank-package-export-")
		if err != nil {
			return err
		}
		defer func() { retErr = errors.Join(retErr, staging.removeAll()) }()
		file, stagedPath, err := staging.createFile(filepath.Base(destination))
		if err != nil {
			return err
		}
		receipt, exportErr := connection.CreatePackageExport(cmd.Context(), api.PackageExportRequest{
			SnapshotID: snapshot.String(), ProfileID: packageExportProfile,
			SourcePackageID: packageExportSourcePackage, BatesAllocationID: packageExportBatesAllocation,
		}, file)
		if err := errors.Join(exportErr, file.Sync(), file.Close()); err != nil {
			return err
		}
		if err := publishGetFile(stagedPath, destination, packageExportOverwrite); err != nil {
			return err
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s · %d records · %d pages · SHA-256 %s\n",
			destination, receipt.Records, receipt.Pages, receipt.ArchiveSHA256)
		if err != nil {
			return fmt.Errorf("writing package export receipt: %w", err)
		}
		return nil
	},
}

var packageListCmd = &cobra.Command{
	Example: `  docbank package list --json`,
	Use:     "list",
	Short:   "List received and produced load-file packages",
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if err := cliflag.RejectBlank(cmd, "direction"); err != nil {
			return usageError(err)
		}
		if err := validatePackageReadLimit(packageReadLimit); err != nil {
			return usageError(err)
		}
		connection, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		query := &apiclient.ListPackagesQuery{Limit: new(int64(packageReadLimit))}
		if packageListDirection != "" {
			direction := apiclient.ListPackagesQueryDirection(packageListDirection)
			query.Direction = &direction
		}
		if packageListAfter != "" {
			query.After = &packageListAfter
		}
		page, err := connection.API().ListPackages(cmd.Context(), &apiclient.ListPackagesRequestOptions{Query: query})
		if err != nil {
			return err
		}
		if packageReadJSON {
			return writeCLIJSON(cmd.OutOrStdout(), page)
		}
		for _, item := range page.Items {
			if _, err = fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\t%s\t%d documents\t%d pages\n",
				item.PackageID, item.Direction, item.State, item.PackageName, item.MemberCount, item.PageCount); err != nil {
				return fmt.Errorf("writing package list: %w", err)
			}
		}
		return nil
	},
}

var packageShowCmd = &cobra.Command{
	Example: `  docbank package show <package-id> --json`,
	Use:     "show <package-id>",
	Short:   "Show one load-file package",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if _, err := uuid.Parse(args[0]); err != nil {
			return usageError(errors.New("package ID must be a UUID"))
		}
		connection, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		result, err := connection.API().GetPackage(cmd.Context(), &apiclient.GetPackageRequestOptions{
			PathParams: &apiclient.GetPackagePath{PackageID: args[0]},
		})
		if err != nil {
			return err
		}
		if packageReadJSON {
			return writeCLIJSON(cmd.OutOrStdout(), result)
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s · %s · %s · %d documents · %d pages\n",
			result.PackageName, result.Direction, result.State, result.MemberCount, result.PageCount)
		if err != nil {
			return fmt.Errorf("writing package: %w", err)
		}
		return nil
	},
}

var packageMembersCmd = &cobra.Command{
	Example: `  docbank package members <package-id> --json`,
	Use:     "members <package-id>",
	Short:   "List document occurrences in a sealed package snapshot",
	Long: `List document occurrences in a sealed package snapshot.
Without a snapshot, use docbank package receipts to list committed rows.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if _, err := uuid.Parse(args[0]); err != nil {
			return usageError(errors.New("package ID must be a UUID"))
		}
		if err := validatePackageReadLimit(packageReadLimit); err != nil {
			return usageError(err)
		}
		connection, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		page, err := connection.API().ListPackageMembers(cmd.Context(), &apiclient.ListPackageMembersRequestOptions{
			PathParams: &apiclient.ListPackageMembersPath{PackageID: args[0]},
			Query:      &apiclient.ListPackageMembersQuery{AfterOrdinal: new(int64(packageReadAfterOrdinal)), Limit: new(int64(packageReadLimit))},
		})
		if err != nil {
			return err
		}
		if packageReadJSON {
			return writeCLIJSON(cmd.OutOrStdout(), page)
		}
		for _, item := range page.Items {
			if _, err = fmt.Fprintf(cmd.OutOrStdout(), "%d\t%s\t%s\t%s\n", item.Ordinal, item.RowID, item.DocumentKind, strconv.QuoteToASCII(item.DisplayName)); err != nil {
				return fmt.Errorf("writing package members: %w", err)
			}
		}
		return nil
	},
}

var packageReceiptsCmd = &cobra.Command{
	Example: `  docbank package receipts <package-id> --json`,
	Use:     "receipts <package-id>",
	Short:   "List committed import rows and their retained content versions",
	Long: `List committed import rows in row ID order, including rows kept after a failed
or cancelled import.
Row IDs are hashes, so rows saved during an import can sort before your cursor
and be skipped.
Page after the import stops, or start over without --after-row-id if you began
during it.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if _, err := uuid.Parse(args[0]); err != nil {
			return usageError(errors.New("package ID must be a UUID"))
		}
		if err := validatePackageReadLimit(packageReadLimit); err != nil {
			return usageError(err)
		}
		connection, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		query := &apiclient.ListPackageImportReceiptsQuery{Limit: new(int64(packageReadLimit))}
		if packageReadAfterRowID != "" {
			query.AfterRowID = &packageReadAfterRowID
		}
		page, err := connection.API().ListPackageImportReceipts(cmd.Context(), &apiclient.ListPackageImportReceiptsRequestOptions{
			PathParams: &apiclient.ListPackageImportReceiptsPath{PackageID: args[0]},
			Query:      query,
		})
		if err != nil {
			return err
		}
		if packageReadJSON {
			return writeCLIJSON(cmd.OutOrStdout(), page)
		}
		for _, item := range page.Items {
			if _, err = fmt.Fprintf(cmd.OutOrStdout(), "%d\t%s\t%s\t%s\n",
				item.RowOrdinal, item.RowID, item.ContentVersionID, strconv.QuoteToASCII(item.LoadFile)); err != nil {
				return fmt.Errorf("writing package receipts: %w", err)
			}
		}
		if page.NextAfterRowID != "" {
			if _, err = fmt.Fprintf(cmd.OutOrStdout(), "next_after_row_id: %s\n", page.NextAfterRowID); err != nil {
				return fmt.Errorf("writing package receipts cursor: %w", err)
			}
		}
		return nil
	},
}

var packageRecordCmd = &cobra.Command{
	Example: `  docbank package record <package-id> <row-id> --json`,
	Use:     "record <package-id> <row-id>",
	Short:   "Read one immutable sender row",
	Args:    cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		if _, err := uuid.Parse(args[0]); err != nil {
			return usageError(errors.New("package ID must be a UUID"))
		}
		connection, err := daemonconn.Ensure(cmd.Context())
		if err != nil {
			return err
		}
		result, err := connection.API().GetPackageRecord(cmd.Context(), &apiclient.GetPackageRecordRequestOptions{
			PathParams: &apiclient.GetPackageRecordPath{PackageID: args[0], RowID: args[1]},
		})
		if err != nil {
			return err
		}
		if packageReadJSON {
			return writeCLIJSON(cmd.OutOrStdout(), result)
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s row %d · %s\n%s\n", strconv.QuoteToASCII(result.LoadFile), result.RowOrdinal, result.RowID, strconv.QuoteToASCII(string(result.RawJSON)))
		if err != nil {
			return fmt.Errorf("writing package record: %w", err)
		}
		return nil
	},
}

func validatePackageReadLimit(limit int) error {
	if limit != 50 && limit != 100 && limit != 250 {
		return errors.New("--limit must be 50, 100, or 250")
	}
	return nil
}

func writePackageImport(cmd *cobra.Command, result *api.PackageImportJob) error {
	if packageImportJSON {
		return writeCLIJSON(cmd.OutOrStdout(), result)
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "import %s: %s (%d/%d, gaps=%d)\n",
		result.OperationID, result.State, result.Committed, result.Total, result.GapCount)
	if err == nil && result.FailureCode != "" {
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "reason: %s\nhint: %s\n", result.FailureCode, result.FailureHint)
	}
	for _, gap := range result.Gaps {
		if err == nil {
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "gap: %s\n", strconv.QuoteToASCII(gap))
		}
	}
	if err != nil {
		return fmt.Errorf("writing package import status: %w", err)
	}
	return nil
}

func packagePreflightSource(source string) (string, error) {
	info, err := os.Stat(source)
	if err != nil {
		return "", fmt.Errorf("open package directory: %w", err)
	}
	if !info.IsDir() {
		return "", errors.New("package source must be a directory")
	}
	return filepath.Abs(source)
}

func init() {
	packagePreflightCmd.Flags().StringVar(&packagePreflightProfile, "profile", "", "declared load-file profile")
	packagePreflightCmd.Flags().StringVar(&packagePreflightPageMapProfile, "page-map-profile", "", "page-map profile: opt-standard-v1 (OPT default), opt-pagecount5-v1, or lfp-ipro-v1 (LFP default)")
	packagePreflightCmd.Flags().StringVar(&packagePreflightEncoding, "encoding", "", "declared source encoding")
	packagePreflightCmd.Flags().StringVar(&packagePreflightMap, "map", "", "loadfile-mapping/v1 JSON file")
	packagePreflightCmd.Flags().BoolVar(&packagePreflightJSON, "json", false, "print JSON to stdout")
	packageImportCmd.Flags().StringVar(&packageImportInto, "into", "/", "existing destination folder")
	packageImportCmd.Flags().StringVar(&packageImportName, "name", "", "stable package name")
	packageImportCmd.Flags().StringVar(&packageImportParty, "party", "", "sending party label")
	packageImportCmd.Flags().StringVar(&packageImportOperation, "operation-id", "", "version-4 UUID for idempotent retry")
	packageImportCmd.Flags().BoolVar(&packageImportPartial, "accept-partial", false, "retain supported records and report gaps")
	packageImportCmd.Flags().BoolVar(&packageImportSuppliedText, "index-supplied-text", false, "index package-supplied text")
	packageImportCmd.Flags().BoolVar(&packageImportJSON, "json", false, "print JSON to stdout")
	packageImportStatusCmd.Flags().BoolVar(&packageImportJSON, "json", false, "print JSON to stdout")
	packageImportCancelCmd.Flags().BoolVar(&packageImportJSON, "json", false, "print JSON to stdout")
	packageListCmd.Flags().StringVar(&packageListDirection, "direction", "", "filter by received or produced direction")
	packageListCmd.Flags().StringVar(&packageListAfter, "after", "", "continue after the returned package UUID")
	packageListCmd.Flags().IntVar(&packageReadLimit, "limit", 100, "page size: 50, 100, or 250")
	packageListCmd.Flags().BoolVar(&packageReadJSON, "json", false, "print JSON to stdout")
	packageShowCmd.Flags().BoolVar(&packageReadJSON, "json", false, "print JSON to stdout")
	packageMembersCmd.Flags().IntVar(&packageReadAfterOrdinal, "after-ordinal", 0, "continue after this member ordinal")
	packageMembersCmd.Flags().IntVar(&packageReadLimit, "limit", 100, "page size: 50, 100, or 250")
	packageMembersCmd.Flags().BoolVar(&packageReadJSON, "json", false, "print JSON to stdout")
	packageReceiptsCmd.Flags().StringVar(&packageReadAfterRowID, "after-row-id", "", "continue after this receipt row ID")
	packageReceiptsCmd.Flags().IntVar(&packageReadLimit, "limit", 100, "page size: 50, 100, or 250")
	packageReceiptsCmd.Flags().BoolVar(&packageReadJSON, "json", false, "print JSON to stdout")
	packageRecordCmd.Flags().BoolVar(&packageReadJSON, "json", false, "print JSON to stdout")
	packageExportCmd.Flags().StringVar(&packageExportProfile, "profile", "", "export profile: "+loadfile.ExportProfileIDs())
	packageExportCmd.Flags().StringVar(&packageExportSourcePackage, "source-package", "", "source package UUID for received labels")
	packageExportCmd.Flags().StringVar(&packageExportBatesAllocation, "bates-allocation", "", "committed Bates allocation UUID to reuse")
	packageExportCmd.Flags().BoolVar(&packageExportOverwrite, "overwrite", false, "replace an existing destination")
	packageCmd.AddCommand(packagePreflightCmd, packageListCmd, packageShowCmd, packageMembersCmd, packageReceiptsCmd, packageRecordCmd)
	packageImportCmd.AddCommand(packageImportStatusCmd, packageImportCancelCmd)
	packageCmd.AddCommand(packageImportCmd, packageExportCmd)
	rootCmd.AddCommand(packageCmd)
}
