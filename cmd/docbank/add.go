package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/kit/tui/termtext"
)

var (
	addDest      string
	addInclude   []string
	addExclude   []string
	addReplace   bool
	addPreflight bool
	addJSON      bool
	addProgress  string
)

var addCmd = &cobra.Command{
	Example: `  docbank document add ./scans --dest /cases/acme
  docbank document add https://example.com/filing.pdf --dest /inbox
  docbank document add ./mail --include '*.eml' --exclude drafts --preflight
  docbank document add report.pdf --dest /cases/acme --replace --json`,
	Long: `Copy local files, folders, or one URL into the vault under --dest
(default /inbox).
Missing destination directories are created. Re-adding the same content under
the same name is skipped. Other name collisions add a suffixed sibling unless
--replace adds a new version of the existing file instead.
Every format is stored and verified. The daemon indexes text/*, JSON, email
bodies, and PDF text layers for search in the background. Office files
and EPUB need "docbank processing" for text; scanned pages need OCR.
Output: progress on stderr; --json prints
{ingest_id, added, skipped, excluded, failed}.
Exit 1 if any file failed (each failure is listed).`,
	GroupID: groupDocuments,
	Use:     "add <path>...",
	Short:   "Import files, folders, or a URL into the vault",
	Args:    cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) (retErr error) {
		urlMode := false
		for _, arg := range args {
			if arg == "" {
				return usageError(errors.New("ingest source path must not be empty"))
			}
			urlMode = urlMode || isURLSource(arg)
		}
		if urlMode && (len(args) != 1 || len(addInclude) > 0 || len(addExclude) > 0 || addPreflight || addReplace) {
			return usageError(errors.New("URL import requires one URL and cannot use filters, --preflight, or --replace"))
		}
		if urlMode {
			if _, err := progressModeFromFlag("add", addProgress); err != nil {
				return err
			}
			rep, err := addURL(cmd, args[0])
			if err != nil {
				return err
			}
			return writeAddReport(cmd, rep, nil)
		}
		abs := make([]string, len(args))
		for i, a := range args {
			// Windows absolute-path resolution converts through UTF-16 and can
			// replace invalid source bytes with U+FFFD. Reject before any OS path
			// normalization so the CLI cannot silently target another filename.
			if !utf8.ValidString(a) {
				return usageError(fmt.Errorf(
					"ingest source path %s is not valid UTF-8", strconv.QuoteToASCII(a)))
			}
			p, err := home.AbsolutePath(a)
			if err != nil {
				return fmt.Errorf("resolving %q: %w", a, err)
			}
			abs[i] = p
		}
		if addPreflight && addReplace {
			return usageError(errors.New("--replace cannot be used with --preflight"))
		}
		var mode backupProgressMode
		if !addJSON && !addPreflight {
			var err error
			mode, err = progressModeFromFlag("add", addProgress)
			if err != nil {
				return err
			}
		}
		opts := daemonconn.IngestOptions{Include: addInclude, Exclude: addExclude, Replace: addReplace}
		c, err := ensureReadyVault(cmd.Context(), cmd)
		if err != nil {
			return err
		}
		if addPreflight {
			rep, err := c.API().PreflightIngest(cmd.Context(), &apiclient.PreflightIngestRequestOptions{Body: &apiclient.PreflightIngestBody{Paths: abs, Include: addInclude, Exclude: addExclude}})

			if err != nil {
				return err
			}
			if addJSON {
				enc := jsontext.NewEncoder(cmd.OutOrStdout(), jsontext.WithIndent("  "))
				if err := json.MarshalEncode(enc, rep); err != nil {
					return fmt.Errorf("encoding preflight report: %w", err)
				}
			} else {
				printIngestPreflight(cmd, *rep)
			}
			if rep.Errors > 0 || rep.Rejected.Files > 0 {
				return fmt.Errorf("preflight found %d error(s) and %d file(s) above the ingest limit",
					rep.Errors, rep.Rejected.Files)
			}
			return nil
		}
		defer func() {
			if !isClosedOutputPipe(retErr) {
				reportFailure(cmd, c, "add", retErr, false)
			}
		}()
		var rep api.IngestReport
		if addJSON {
			response, requestErr := c.API().Ingest(cmd.Context(), &apiclient.IngestRequestOptions{Body: &apiclient.IngestBody{Paths: abs, Dest: addDest, Include: opts.Include, Exclude: opts.Exclude, Replace: opts.Replace, CollectionLabel: opts.CollectionLabel}})
			err = requestErr
			if err == nil {
				rep = *response
			}

		} else {
			renderer := newIngestProgressRenderer(cmd.ErrOrStderr(), mode)
			defer renderer.finish()
			rep, err = c.IngestStream(cmd.Context(), abs, addDest, opts, renderer.handle)
		}
		if err != nil {
			return err
		}
		if rep.Added > 0 {
			reportAction(cmd, c, "document_added", "", "", false)
		}
		if len(rep.Failed) > 0 {
			retErr = withHint(fmt.Errorf("%d file(s) failed to import", len(rep.Failed)),
				`inspect the failed paths in the report, fix them and retry "docbank document add <local-path>"; identical content at the same name is skipped`)
		}
		return writeAddReport(cmd, rep, retErr)
	},
}

func writeAddReport(cmd *cobra.Command, rep api.IngestReport, retErr error) error {
	if addJSON {
		enc := jsontext.NewEncoder(cmd.OutOrStdout(), jsontext.WithIndent("  "))
		if err := json.MarshalEncode(enc, rep); err != nil && retErr == nil {
			return fmt.Errorf("encoding ingest report: %w", err)
		}
	} else {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "added: %d  skipped: %d  excluded: %d  failed: %d\n",
			rep.Added, rep.Skipped, rep.Excluded, len(rep.Failed))
		for _, f := range rep.Failed {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "failed: %s: %s\n", f.Path, f.Error)
		}
	}
	return retErr
}

func init() {
	addCmd.Flags().BoolVar(&addAllowHTTP, "allow-http", false, "allow HTTP downloads and redirects")
	addCmd.Flags().Int64Var(&addMaxBytes, "max-bytes", 100_000_000, "maximum URL download size in bytes")
	addCmd.Flags().StringVar(&addDest, "dest", "/inbox", "virtual destination directory")
	addCmd.Flags().StringArrayVar(&addInclude, "include", nil,
		"include files matching a basename or source-relative path pattern (repeatable)")
	addCmd.Flags().StringArrayVar(&addExclude, "exclude", nil,
		"exclude files or directories matching a basename or source-relative path pattern (repeatable)")
	addCmd.Flags().BoolVar(&addReplace, "replace", false,
		"version the file already at each destination path instead of adding a suffixed sibling")
	addCmd.Flags().BoolVar(&addPreflight, "preflight", false,
		"inventory sources without opening content or changing the vault")
	addCmd.Flags().BoolVar(&addJSON, "json", false,
		"print JSON to stdout (progress suppressed)")
	addCmd.Flags().StringVar(&addProgress, "progress", "auto",
		"progress output mode: auto, bar, or plain (suppressed by --json)")
	registerGroupedCommand(documentCmd, addCmd, "add")
}

type ingestProgressRenderer struct {
	base *backupProgressRenderer
}

func newIngestProgressRenderer(out io.Writer, mode backupProgressMode) *ingestProgressRenderer {
	return &ingestProgressRenderer{base: newBackupProgressRenderer(out, mode)}
}

func (r *ingestProgressRenderer) handle(event api.IngestProgress) {
	r.base.handle(api.BackupProgress{
		Stage: event.Stage, Done: event.Done, Total: event.Total,
		BytesDone: event.BytesDone, BytesTotal: event.BytesTotal, Final: event.Final,
	})
}

func (r *ingestProgressRenderer) finish() {
	r.base.finish()
}

func printIngestPreflight(cmd *cobra.Command, rep api.IngestPreflightReport) {
	out := cmd.OutOrStdout()
	_, _ = fmt.Fprintf(out, "files: %d  directories: %d  logical size: %s\n",
		rep.Files, rep.Directories, formatBackupBytes(rep.LogicalBytes))
	_, _ = fmt.Fprintf(out, "pack eligible: %d file(s), %s\n",
		rep.PackEligible.Files, formatBackupBytes(rep.PackEligible.Bytes))
	_, _ = fmt.Fprintf(out, "loose only: %d file(s), %s\n",
		rep.LooseOnly.Files, formatBackupBytes(rep.LooseOnly.Bytes))
	_, _ = fmt.Fprintf(out, "rejected: %d file(s), %s\n",
		rep.Rejected.Files, formatBackupBytes(rep.Rejected.Bytes))
	if rep.CloudPlaceholders.Files > 0 {
		_, _ = fmt.Fprintf(out, "cloud placeholders (not present locally): %d file(s), %s — "+
			"ingest downloads these through the provider, or fails those it will not serve to the daemon\n",
			rep.CloudPlaceholders.Files, formatBackupBytes(rep.CloudPlaceholders.Bytes))
	}
	_, _ = fmt.Fprintf(out, "excluded: %d  skipped non-regular: %d  errors: %d\n",
		rep.Excluded, rep.Skipped, rep.Errors)

	if len(rep.FileTypes) > 0 {
		_, _ = fmt.Fprintln(out, "largest file types:")
		limit := min(len(rep.FileTypes), 12)
		for _, fileType := range rep.FileTypes[:limit] {
			name := fileType.Extension
			if name == "" {
				name = "(no extension)"
			}
			pad := strings.Repeat(" ", max(16-termtext.DisplayWidth(name), 0))
			_, _ = fmt.Fprintf(out, "  %s%s %8d file(s)  %s\n",
				name, pad, fileType.Files, formatBackupBytes(fileType.Bytes))
		}
		if len(rep.FileTypes) > limit || rep.FileTypesTruncated {
			_, _ = fmt.Fprintln(out, "  ... use --json for the full bounded summary")
		}
	}
	for _, finding := range rep.Findings {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "%s: %s: %s\n",
			finding.Kind, finding.Path, finding.Detail)
	}
	if rep.FindingsTruncated {
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "additional findings omitted; counts above are complete")
	}
}
