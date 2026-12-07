package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/store"
)

func init() {
	var paper string
	var overwrite bool
	command := &cobra.Command{
		Example: `  docbank document stat /cases/acme/message.eml --json
  docbank email pdf <version-uuid> ./message.pdf`,
		Long: `Render one exact EML content version as a PDF. Get <version-uuid> from
stat --json on the stored EML (current_version_id).
Output: path, page count and SHA-256.`,
		GroupID: groupSources,
		Use:     "email-pdf <version-uuid> <local-file>",
		Short:   "Render and download one exact email version as a verified PDF",
		Args:    cobra.ExactArgs(2)}
	command.Flags().StringVar(&paper, "paper", "A4", "portrait paper: A4 or Letter")
	command.Flags().BoolVar(&overwrite, "overwrite", false, "replace an existing destination")
	command.RunE = func(cmd *cobra.Command, args []string) error {
		if paper != "A4" && paper != "Letter" {
			return errors.New("email PDF paper must be A4 or Letter")
		}
		destination, err := prepareGetDestination(args[1], overwrite)
		if err != nil {
			return err
		}
		return oneShot(func(ctx context.Context, c *daemonconn.Connection) (retErr error) {
			job, err := c.RequestEmailPDF(ctx, document.EmailPDFRequest{VersionID: args[0], Paper: paper})
			if err != nil {
				return err
			}
			ticker := time.NewTicker(250 * time.Millisecond)
			defer ticker.Stop()
			for store.RenditionJobState(job.State) != store.RenditionJobCompleted {
				switch store.RenditionJobState(job.State) {
				case store.RenditionJobFailed, store.RenditionJobOperatorRequired:
					return fmt.Errorf("email PDF job %s ended %s; inspect processing jobs", job.JobID, job.State)
				case store.RenditionJobQueued, store.RenditionJobRunning, store.RenditionJobRetryWait, store.RenditionJobCompleted:
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-ticker.C:
				}
				job.State, err = c.EmailPDFJobState(ctx, job.JobID)
				if err != nil {
					return err
				}
			}
			receipt, err := c.EmailPDFReceipt(ctx, job.VersionID, job.ProfileFingerprint)
			if err != nil {
				return err
			}
			b, err := c.DownloadEmailPDF(ctx, receipt)
			if err != nil {
				return err
			}
			staging, err := makePrivateStagingDirAt(filepath.Dir(destination), "docbank-email-pdf-")
			if err != nil {
				return err
			}
			defer func() { retErr = errors.Join(retErr, staging.removeAll()) }()
			f, path, err := staging.createFile(filepath.Base(destination))
			if err != nil {
				return err
			}
			_, writeErr := f.Write(b)
			err = errors.Join(writeErr, f.Sync(), f.Close())
			if err != nil {
				return err
			}
			if err = publishGetFile(path, destination, overwrite); err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s · %d pages · SHA-256 %s\n", destination, receipt.Output.Pages, receipt.Output.PDFSHA256)
			if err != nil {
				return fmt.Errorf("writing PDF download receipt: %w", err)
			}
			return nil
		})(cmd, args)
	}
	registerGroupedCommand(emailCmd, command, "pdf")
}
