package main

import (
	"cmp"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/productionstore"
)

func init() { registerGroupedCommand(emailCmd, newMailboxCommand(), "mailbox") }
func newMailboxCommand() *cobra.Command {
	root := &cobra.Command{
		Long: `Import MBOX or Takeout ZIP asynchronously. import prints a job ID; follow with
status or watch (NDJSON until terminal). resume restarts an interrupted job;
continue advances a partially imported source. discard deletes an unfinished
upload. After --preview, rerun import without --preview, reusing its --id.
EML uses register and then transfer.
Output: JSON receipts; watch streams NDJSON; cancel and discard print nothing.`,
		GroupID: groupSources,
		Use:     "mailbox",
		Short:   "Import verified MBOX, Takeout ZIP, or explicitly identified EML"}
	var dest, dialect, id, jobID string
	var preview bool
	var labelTags map[string]string
	upload := &cobra.Command{
		Example: `  docbank email mailbox import ./mail.mbox --dest /cases/acme
  docbank email mailbox import ./takeout.zip --preview --id acme-mail`,
		Use:   "import <mbox-or-zip>",
		Short: "Stream an archive to the daemon and start a resumable import",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if dialect != "" && dialect != "mboxrd" && dialect != "mboxo" {
				return usageError(fmt.Errorf("unknown --dialect %q: use mboxrd or mboxo", dialect))
			}
			c, err := daemonconn.Ensure(cmd.Context())
			if err != nil {
				return err
			}
			file, err := os.Open(args[0])
			if err != nil {
				return err
			}
			defer func() { _ = file.Close() }()
			info, err := file.Stat()
			if err != nil {
				return err
			}
			switch {
			case info.IsDir():
				return fmt.Errorf("%s is a folder: choose an .mbox file or a .zip archive", args[0])
			case !info.Mode().IsRegular():
				return fmt.Errorf("%s is not a regular file", args[0])
			case info.Size() == 0:
				return fmt.Errorf("%s is empty", args[0])
			case info.Size() > productionstore.MailboxContainerBytes:
				return fmt.Errorf("%s is larger than %d GiB: %w", args[0], productionstore.MailboxContainerBytes>>30, productionstore.ErrMailboxLimit)
			case strings.EqualFold(filepath.Ext(args[0]), ".eml"):
				return fmt.Errorf("%s is a single .eml message, not an .mbox archive; use docbank document add (or docbank email mailbox transfer for tracked transfers)", args[0])
			case strings.EqualFold(filepath.Ext(args[0]), ".pst"):
				return fmt.Errorf("%s is an Outlook .pst archive, which is not supported; export the mailbox as .mbox first", args[0])
			}
			hash, err := daemonconn.HashMailboxSource(cmd.Context(), file, info.Size())
			if err != nil {
				return err
			}
			var destinationID int64
			if !preview {
				dir, err := c.MailboxDestination(cmd.Context(), dest, cmp.Or(jobID, id))
				if err != nil {
					return err
				}
				destinationID = dir.ID
				if jobID == "" {
					// The server stores an empty dialect as mboxrd.
					dialect = cmp.Or(dialect, "mboxrd")
					if err := c.CheckMailboxRepeat(cmd.Context(), id, hash, dialect, destinationID); err != nil {
						return err
					}
				}
			}
			if id == "" {
				id = rand.Text()
			}
			importID := cmp.Or(jobID, id)
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Mailbox source: %s; import: %s\n", id, importID)
			format := "mbox"
			if strings.EqualFold(filepath.Ext(args[0]), ".zip") {
				format = "zip"
			}
			request := productionstore.MailboxContainerRequest{ID: id, Format: format, SHA256: hash, Size: info.Size()}
			container, err := c.BeginMailboxContainer(cmd.Context(), request)
			if err != nil {
				return err
			}
			if err = c.UploadMailboxChunks(cmd.Context(), file, container, cmd.ErrOrStderr()); err != nil {
				return fmt.Errorf("upload interrupted; retry with %s: %w", mailboxRetryFlags(id, jobID), err)
			}
			if _, err = c.SealMailboxContainer(cmd.Context(), id); err != nil {
				return err
			}
			sample, err := c.PreviewMailbox(cmd.Context(), id, dialect)
			if err != nil {
				return err
			}
			if preview {
				return writeCLIJSON(cmd.OutOrStdout(), struct {
					ContainerID string `json:"container_id"`
					SHA256      string `json:"sha256"`
					Preview     any    `json:"preview"`
				}{id, hash, sample})
			}
			job, err := c.StartMailboxImport(cmd.Context(), jobID, productionstore.MailboxJobRequest{ID: importID, ContainerID: id, ContainerSHA256: hash, Settings: productionstore.MailboxSettings{Dialect: dialect, DestinationID: destinationID, LabelTags: labelTags}})
			if err != nil {
				return err
			}
			return writeCLIJSON(cmd.OutOrStdout(), job)
		}}
	upload.Flags().StringVar(&dest, "dest", "/", "destination virtual directory, created if missing")
	upload.Flags().StringVar(&dialect, "dialect", "mboxrd", "explicit mailbox dialect: mboxrd or mboxo")
	upload.Flags().StringVar(&id, "id", "", "stable source upload identity for retries")
	upload.Flags().StringVar(&jobID, "job-id", "", "import job ID (defaults to --id); pass a new one to import the same mailbox again")
	upload.Flags().BoolVar(&preview, "preview", false, "retain the verified container and print a preview without importing messages")
	upload.Flags().StringToStringVar(&labelTags, "label-tag", nil, "explicit source-label=existing-tag-ID mapping (repeatable)")
	root.AddCommand(upload)
	shorts := map[string]string{
		"status":   "Show a mailbox import job's state",
		"watch":    "Stream a mailbox import's progress as NDJSON until it finishes",
		"resume":   "Resume an interrupted mailbox import",
		"continue": "Advance a partially imported mailbox source",
		"cancel":   "Cancel a mailbox import job",
		"receipts": "List per-message receipts for a mailbox import",
	}
	for _, action := range []string{"status", "watch", "resume", "continue", "cancel", "receipts"} {
		var after int64
		var limit int
		var outcome string
		command := &cobra.Command{
			Use:     action + " <job-id>",
			Short:   shorts[action],
			Example: "  docbank email mailbox " + action + " <job-id>",
			Args:    cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				if action == "receipts" && outcome != "" {
					switch outcome {
					case "imported", "rejected", "pending", "canceled":
					default:
						return usageError(fmt.Errorf("unknown --outcome %q: use imported, rejected, pending, or canceled", outcome))
					}
				}
				c, err := daemonconn.Ensure(cmd.Context())
				if err != nil {
					return err
				}
				if action == "cancel" {
					return c.CancelMailboxJob(cmd.Context(), args[0])
				}
				if action == "watch" {
					return c.WatchMailboxJob(cmd.Context(), args[0], func(j productionstore.MailboxJob) error {
						return writeCLIJSON(cmd.OutOrStdout(), j)
					})
				}
				if action == "receipts" {
					out, err := c.MailboxOccurrencesWithOutcome(cmd.Context(), args[0], after, limit, outcome)
					if err != nil {
						return err
					}
					return writeCLIJSON(cmd.OutOrStdout(), out)
				}
				job, err := c.MailboxJob(cmd.Context(), args[0])
				if err != nil {
					return err
				}
				if action == "resume" || action == "continue" {
					job, err = c.ResumeMailboxJob(cmd.Context(), job.MailboxJobRequest, action == "continue")
					if err != nil {
						return err
					}
				}
				return writeCLIJSON(cmd.OutOrStdout(), job)
			}}
		if action == "receipts" {
			command.Flags().Int64Var(&after, "after", 0, "return occurrences after this ordinal")
			command.Flags().IntVar(&limit, "limit", 100, "page size, at most 100")
			command.Flags().StringVar(&outcome, "outcome", "", "filter by outcome: imported, rejected, pending, or canceled")
		}
		root.AddCommand(command)
	}
	root.AddCommand(&cobra.Command{
		Use:     "discard <upload-id>",
		Short:   "Discard an unfinished mailbox upload",
		Example: "  docbank email mailbox discard <upload-id>",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := daemonconn.Ensure(cmd.Context())
			if err != nil {
				return err
			}
			return c.AbortMailboxContainer(cmd.Context(), args[0])
		}})
	root.AddCommand(newMailboxArchiveCommand(), newMailboxTransferCommand())
	return root
}

// mailboxRetryFlags omits a --job-id the user did not pass, since it skips the repeat check.
func mailboxRetryFlags(id, jobID string) string {
	if jobID == "" {
		return "--id " + id
	}
	return "--id " + id + " --job-id " + jobID
}
