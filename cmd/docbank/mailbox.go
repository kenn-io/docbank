package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/store"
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
			if !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > store.MailboxContainerBytes {
				return store.ErrMailboxLimit
			}
			hash, err := hashMailboxSource(cmd.Context(), file, info.Size())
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
					if err := checkMailboxRepeat(cmd.Context(), c, id, hash, dialect, destinationID); err != nil {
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
			request := store.MailboxContainerRequest{ID: id, Format: format, SHA256: hash, Size: info.Size()}
			container, err := c.BeginMailboxContainer(cmd.Context(), request)
			if err != nil {
				return err
			}
			if err = uploadMailboxChunks(cmd.Context(), c, file, container, cmd.ErrOrStderr()); err != nil {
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
				return json.MarshalWrite(cmd.OutOrStdout(), struct {
					ContainerID string `json:"container_id"`
					SHA256      string `json:"sha256"`
					Preview     any    `json:"preview"`
				}{id, hash, sample})
			}
			job, err := startMailboxImport(cmd.Context(), c, jobID, store.MailboxJobRequest{ID: importID, ContainerID: id, ContainerSHA256: hash, Settings: store.MailboxSettings{Dialect: dialect, DestinationID: destinationID, LabelTags: labelTags}})
			if err != nil {
				return err
			}
			return json.MarshalWrite(cmd.OutOrStdout(), job)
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
		command := &cobra.Command{
			Use:     action + " <job-id>",
			Short:   shorts[action],
			Example: "  docbank email mailbox " + action + " <job-id>",
			Args:    cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				c, err := daemonconn.Ensure(cmd.Context())
				if err != nil {
					return err
				}
				if action == "cancel" {
					return c.CancelMailboxJob(cmd.Context(), args[0])
				}
				if action == "watch" {
					return c.WatchMailboxJob(cmd.Context(), args[0], func(j store.MailboxJob) error {
						if err := json.MarshalWrite(cmd.OutOrStdout(), j); err != nil {
							return err
						}
						_, err := fmt.Fprintln(cmd.OutOrStdout())
						if err != nil {
							return fmt.Errorf("write mailbox event: %w", err)
						}
						return nil
					})
				}
				if action == "receipts" {
					out, err := c.MailboxOccurrences(cmd.Context(), args[0], after, limit)
					if err != nil {
						return err
					}
					return json.MarshalWrite(cmd.OutOrStdout(), out)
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
				return json.MarshalWrite(cmd.OutOrStdout(), job)
			}}
		if action == "receipts" {
			command.Flags().Int64Var(&after, "after", 0, "return occurrences after this ordinal")
			command.Flags().IntVar(&limit, "limit", 100, "page size, at most 100")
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

func hashMailboxSource(ctx context.Context, source io.Reader, size int64) (string, error) {
	if size < 1 || size > store.MailboxContainerBytes {
		return "", store.ErrMailboxLimit
	}
	h := sha256.New()
	reader := newPutProgressReader(ctx, io.LimitReader(source, size+1), size, "hashing", nil, true)
	n, err := io.CopyBuffer(h, reader, make([]byte, 64<<10))
	if err != nil {
		return "", err
	}
	if n != size {
		return "", store.ErrMailboxConflict
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func uploadMailboxChunks(ctx context.Context, c *daemonconn.Connection, source io.ReaderAt, container store.MailboxContainer, progress io.Writer) error {
	saved := make(map[int]store.MailboxChunk, len(container.Chunks))
	for _, chunk := range container.Chunks {
		saved[chunk.Index] = chunk
	}
	for index, offset := 0, int64(0); offset < container.Size && container.State != "sealed"; index, offset = index+1, offset+store.MailboxChunkBytes {
		size := min(store.MailboxChunkBytes, container.Size-offset)
		chunkHash, err := hashMailboxSource(ctx, io.NewSectionReader(source, offset, size), size)
		if err != nil {
			return err
		}
		if chunk, ok := saved[index]; ok {
			if chunk.SHA256 != chunkHash || chunk.Size != size {
				return fmt.Errorf("saved chunk %d differs from source: %w", index, store.ErrMailboxConflict)
			}
			_, _ = fmt.Fprintf(progress, "Verified %d of %d saved bytes\n", offset+size, container.Size)
			continue
		}
		if err = c.UploadMailboxChunk(ctx, container.ID, index, chunkHash, size, io.NewSectionReader(source, offset, size)); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(progress, "Uploaded %d of %d bytes\n", offset+size, container.Size)
	}
	return nil
}

// mailboxRetryFlags omits a --job-id the user did not pass, since it skips the repeat check.
func mailboxRetryFlags(id, jobID string) string {
	if jobID == "" {
		return "--id " + id
	}
	return "--id " + id + " --job-id " + jobID
}

// startMailboxImport looks for a repeat again, since one can start during a long upload.
func startMailboxImport(ctx context.Context, c *daemonconn.Connection, newJobID string, r store.MailboxJobRequest) (store.MailboxJob, error) {
	if newJobID == "" {
		if err := checkMailboxRepeat(ctx, c, r.ID, r.ContainerSHA256, r.Settings.Dialect, r.Settings.DestinationID); err != nil {
			return store.MailboxJob{}, err
		}
	}
	return c.BeginMailboxJob(ctx, r)
}

func checkMailboxRepeat(ctx context.Context, c *daemonconn.Connection, id, hash, dialect string, destinationID int64) error {
	if id != "" {
		// Reusing an existing job ID is an idempotent retry.
		if _, err := c.MailboxJob(ctx, id); !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	const limit = 20
	for after := ""; ; {
		jobs, err := c.MailboxJobs(ctx, after, limit)
		if err != nil {
			return err
		}
		for _, job := range jobs {
			// A queued or running job has yet to add its messages.
			live := job.State == "queued" || job.State == "running"
			if (live || job.Imported > 0) && job.ContainerSHA256 == hash && job.Settings.Dialect == dialect && job.Settings.DestinationID == destinationID {
				return mailboxRepeatError(job)
			}
		}
		if len(jobs) < limit {
			return nil
		}
		after = jobs[len(jobs)-1].ID
	}
}

func mailboxRepeatError(job store.MailboxJob) error {
	found := "job " + job.ID + " already added messages from this mailbox to this folder"
	if job.State == "queued" || job.State == "running" {
		found = "job " + job.ID + ", which imports this mailbox into this folder, is still " + job.State
	}
	return errors.New(found + "; pass a new --job-id to import another copy")
}
