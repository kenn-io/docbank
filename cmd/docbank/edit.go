package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/filepublish"
)

var (
	editEditor    string
	editMIMEType  string
	editProgress  string
	editRecoverTo string
)

var editCmd = &cobra.Command{
	Example: `  docbank document edit /cases/acme/notes.md --editor vi`,
	GroupID: groupDocuments,
	Use:     "edit <path-or-id>",
	Short:   "Edit a file through a new immutable content version",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runEdit(cmd, args[0])
	},
}

func runEdit(cmd *cobra.Command, vaultPath string) (retErr error) {
	selector, err := parseNodeSelector(vaultPath)
	if err != nil {
		return err
	}
	editor, err := editorCommand(editEditor)
	if err != nil {
		if cmd.Flags().Changed("editor") {
			return usageError(err)
		}
		return err
	}
	mimeOverride, err := normalizedMIMEOverride(editMIMEType)
	if err != nil {
		return usageError(err)
	}
	progressMode, err := progressModeFromFlag("edit", editProgress)
	if err != nil {
		return err
	}
	var recoverPath string
	if cmd.Flags().Changed("recover-to") {
		if editRecoverTo == "" {
			return usageError(errors.New("recovery destination is empty"))
		}
		recoverPath, err = prepareNewDestination("recovery destination", editRecoverTo)
		if err != nil {
			return err
		}
	}
	renderer := newBackupProgressRenderer(cmd.ErrOrStderr(), progressMode)
	defer renderer.finish()

	c, err := daemonconn.Ensure(cmd.Context())
	if err != nil {
		return err
	}
	node, err := selector.resolve(cmd.Context(), c)
	if err != nil {
		return err
	}
	if node.Kind != "file" {
		return fmt.Errorf("%q: %w", vaultPath, corestore.ErrNotFile)
	}

	staging, err := makePrivateEditDir()
	if err != nil {
		return fmt.Errorf("creating private edit staging: %w", err)
	}
	stageRemoved := false
	changedBytes := false
	var stagePath string
	defer func() {
		if stageRemoved {
			return
		}
		conflict := changedBytes && errors.Is(retErr, corestore.ErrStaleRevision)
		if conflict && recoverPath != "" {
			published, err := saveRecovery(stagePath, recoverPath)
			if !published {
				retErr = errors.Join(retErr, staging.close())
				retErr = errors.Join(retErr, fmt.Errorf("saving local edits to %q: %w", recoverPath, err))
				retErr = withHint(retErr, fmt.Sprintf("Local edits could not be saved to %q. The full draft is at %q. Remove the directory %q after copying it.", recoverPath, stagePath, staging.path))
				return
			}
			if err != nil {
				retErr = errors.Join(retErr, fmt.Errorf("saving local edits to %q: %w", recoverPath, err))
			}
			retErr = withHint(retErr, fmt.Sprintf("Local edits were saved to %q. Reopen the current vault version and reapply them.", recoverPath))
		}
		if cleanupErr := staging.removeAll(); cleanupErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("removing private edit staging: %w", cleanupErr))
			return
		}
		if conflict && recoverPath == "" {
			retErr = withHint(retErr, "Local edits were discarded. Reopen the current vault version before editing again.")
		}
	}()
	stagePath, err = stageCurrentVersion(cmd.Context(), c, node, staging, renderer)
	if err != nil {
		return fmt.Errorf("staging %q: %w", vaultPath, err)
	}

	if err := runEditor(cmd, editor, stagePath, node.BlobHash); err != nil {
		return err
	}

	edited, editedPath, editedSize, err := openPutSource(stagePath)
	if err != nil {
		return fmt.Errorf("opening edited content: %w", err)
	}
	editedOpen := true
	defer func() {
		if editedOpen {
			_ = edited.Close()
		}
	}()
	hash := sha256.New()
	hashReader := newPutProgressReader(
		cmd.Context(), edited, editedSize, "hash", renderer, false,
	)
	read, err := io.Copy(hash, hashReader)
	if err != nil {
		return fmt.Errorf("hashing edited content: %w", err)
	}
	if read != editedSize {
		return fmt.Errorf("hashing edited content: size changed from %d to %d bytes", editedSize, read)
	}
	hashReader.finish()
	editedHash := hex.EncodeToString(hash.Sum(nil))
	changedBytes = editedHash != node.BlobHash || editedSize != node.Size
	editedMIME := node.MimeType
	if mimeOverride != "" {
		editedMIME = mimeOverride
	}

	// Editors may remain open much longer than the daemon idle timeout. Reacquire
	// a compatible daemon only after local hashing, then confirm the authority
	// originally staged before reporting a no-op or attempting replacement.
	c, err = daemonconn.Ensure(cmd.Context())
	if err != nil {
		return err
	}
	current, err := c.API().GetNode(cmd.Context(), &apiclient.GetNodeRequestOptions{PathParams: &apiclient.GetNodePath{ID: node.ID}})

	if err != nil {
		return fmt.Errorf("rechecking edited node %d: %w", node.ID, err)
	}
	if current.ID != node.ID {
		return fmt.Errorf("rechecking edited node %d returned node %d", node.ID, current.ID)
	}
	if current.Revision != node.Revision || current.CurrentVersionID != node.CurrentVersionID {
		return fmt.Errorf(
			"node %d changed from revision %d/version %s to revision %d/version %s: %w",
			node.ID, node.Revision, node.CurrentVersionID,
			current.Revision, current.CurrentVersionID, corestore.ErrStaleRevision,
		)
	}
	displayPath := current.Path
	if displayPath == "" {
		displayPath = vaultPath
	}
	if !changedBytes && editedMIME == node.MimeType {
		if err := edited.Close(); err != nil {
			return fmt.Errorf("closing unchanged edit: %w", err)
		}
		editedOpen = false
		if err := staging.removeAll(); err != nil {
			return fmt.Errorf("removing unchanged edit staging: %w", err)
		}
		stageRemoved = true
		if _, err = fmt.Fprintf(cmd.OutOrStdout(), "unchanged %s (version %s)\n",
			displayPath, node.CurrentVersionID); err != nil {
			return fmt.Errorf("writing unchanged edit result: %w", err)
		}
		return nil
	}
	if editedMIME == "" {
		editedMIME = "application/octet-stream"
	}
	if _, err := edited.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewinding %s: %w", editedPath, err)
	}

	uploadReader := newPutProgressReader(
		cmd.Context(), edited, editedSize, "upload", renderer, false,
	)
	receipt, err := c.ReplaceContent(cmd.Context(), node.ID, node.Revision, editedMIME,
		editedHash, editedSize, uploadReader)
	if err != nil {
		return fmt.Errorf("saving edits to %q: %w", vaultPath, err)
	}
	uploadReader.finish()
	_ = edited.Close()
	editedOpen = false
	cleanupErr := staging.removeAll()
	stageRemoved = true
	if cleanupErr != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
			"warning: content was updated, but private edit staging remains at %s: %v\n",
			staging.path, cleanupErr)
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(),
		"updated %s to version %s (revision %d, %s, sha256 %s)\n",
		displayPath, receipt.Version.ID, receipt.Node.Revision,
		formatBackupBytes(receipt.ComputedSize), receipt.ComputedHash)
	if err != nil {
		return fmt.Errorf("writing edit result: %w", err)
	}
	return nil
}

// runEditor runs the editor on the staged draft. When it fails after changing
// the draft, the hint says the draft is discarded.
func runEditor(cmd *cobra.Command, editor []string, stagePath, originalHash string) error {
	// The editor command is deliberately selected by the local operator through
	// a flag or environment; no remote or vault content reaches the executable.
	process := exec.CommandContext( //nolint:gosec // executing the user's configured editor is this command's purpose
		cmd.Context(), editor[0], append(editor[1:], stagePath)...,
	)
	process.Stdin = cmd.InOrStdin()
	process.Stdout = cmd.OutOrStdout()
	process.Stderr = editorStderrWriter(cmd.ErrOrStderr())
	err := process.Run()
	if err == nil {
		return nil
	}
	err = fmt.Errorf("editor %q failed: %w", editor[0], err)
	if hash, hashErr := hashFile(stagePath); hashErr == nil && hash != originalHash {
		err = withHint(err, "The editor failed after changing the draft. Local edits were discarded. Rerun the edit and save again.")
	}
	return err
}

// hashFile returns the hex SHA-256 of the file, reading it in bounded chunks.
func hashFile(path string) (hash string, retErr error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { retErr = errors.Join(retErr, file.Close()) }()
	digest := sha256.New()
	if _, err = io.Copy(digest, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

func saveRecovery(stagePath, recoverPath string) (published bool, retErr error) {
	source, err := os.Open(stagePath)
	if err != nil {
		return false, err
	}
	defer func() { retErr = errors.Join(retErr, source.Close()) }()
	stage, err := filepublish.CreateStage(filepath.Dir(recoverPath), "docbank-recovery-")
	if err != nil {
		return false, err
	}
	defer func() { retErr = errors.Join(retErr, stage.Cleanup()) }()
	if _, err = io.Copy(stage.File, source); err != nil {
		return false, err
	}
	if err = stage.File.Sync(); err != nil {
		return false, err
	}
	if err = stage.File.Close(); err != nil {
		return false, err
	}
	return filepublish.Publish(stage.Path(), recoverPath, false)
}

func editorStderrWriter(stderr io.Writer) io.Writer {
	diagnostics, ok := stderr.(*cliDiagnosticWriter)
	if !ok {
		return stderr
	}
	file, ok := diagnostics.Writer.(*os.File)
	if !ok {
		return stderr
	}
	// A non-file writer makes os/exec copy through a pipe. An editor child may
	// inherit that pipe and keep Run waiting after the configured editor exits.
	return file
}

func editorCommand(override string) ([]string, error) {
	raw := strings.TrimSpace(override)
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("VISUAL"))
	}
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("EDITOR"))
	}
	if raw == "" {
		raw = defaultEditorCommand()
	}
	parts, err := splitEditorCommand(raw)
	if err != nil {
		return nil, fmt.Errorf("parsing editor command %q: %w", raw, err)
	}
	if len(parts) == 0 {
		return nil, errors.New("editor command is empty")
	}
	return parts, nil
}

func normalizedMIMEOverride(value string) (string, error) {
	if value == "" {
		return "", nil
	}
	mediaType, params, err := mime.ParseMediaType(value)
	if err != nil {
		return "", fmt.Errorf("invalid --mime-type %q: %w", value, err)
	}
	return mime.FormatMediaType(mediaType, params), nil
}

func stageCurrentVersion(
	ctx context.Context, c *daemonconn.Connection, node api.Node, staging *privateStaging,
	renderer *backupProgressRenderer,
) (path string, retErr error) {
	stream, err := c.VersionContent(ctx, node.CurrentVersionID)
	if err != nil {
		return "", err
	}
	defer func() {
		if closeErr := stream.Close(); closeErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("closing content stream: %w", closeErr))
		}
	}()
	if err := validateEditStreamAuthority(stream, node); err != nil {
		return "", err
	}

	file, path, err := staging.createFile(node.Name)
	if err != nil {
		return "", err
	}
	defer func() {
		if file != nil {
			if closeErr := file.Close(); closeErr != nil {
				retErr = errors.Join(retErr, fmt.Errorf("closing staged file: %w", closeErr))
			}
		}
	}()
	progress := newEditProgressWriter(ctx, file, node.Size, renderer)
	if _, err := stream.CopyVerified(progress); err != nil {
		return "", err
	}
	progress.finish()
	if err := file.Sync(); err != nil {
		return "", fmt.Errorf("syncing staged file: %w", err)
	}
	if err := file.Close(); err != nil {
		return "", fmt.Errorf("closing staged file before editor: %w", err)
	}
	file = nil
	return path, nil
}

func validateEditStreamAuthority(stream *daemonconn.ContentStream, node api.Node) error {
	if stream.BlobHash == node.BlobHash && stream.Size == node.Size {
		return nil
	}
	return integrityError(fmt.Errorf(
		"version authority %s/%d disagrees with node authority %s/%d",
		stream.BlobHash, stream.Size, node.BlobHash, node.Size,
	))
}

func editStagePattern(name string) string {
	const maxExtensionBytes = 16
	extension := filepath.Ext(name)
	if len(extension) < 2 || len(extension)-1 > maxExtensionBytes {
		return "document-*"
	}
	for _, char := range extension[1:] {
		if (char < 'a' || char > 'z') && (char < 'A' || char > 'Z') &&
			(char < '0' || char > '9') && char != '-' && char != '_' {
			return "document-*"
		}
	}
	return "document-*" + extension
}

type editProgressWriter struct {
	ctx          context.Context
	writer       io.Writer
	total        int64
	renderer     *backupProgressRenderer
	done         int64
	lastRendered int64
	lastAt       time.Time
}

func newEditProgressWriter(
	ctx context.Context, writer io.Writer, total int64, renderer *backupProgressRenderer,
) *editProgressWriter {
	w := &editProgressWriter{ctx: ctx, writer: writer, total: total, renderer: renderer}
	w.render(false)
	return w
}

func (w *editProgressWriter) Write(buf []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := w.writer.Write(buf)
	w.done += int64(n)
	if w.done-w.lastRendered >= putProgressByteInterval ||
		(!w.lastAt.IsZero() && time.Since(w.lastAt) >= time.Second) {
		w.render(false)
	}
	if err == nil {
		err = w.ctx.Err()
	}
	return n, err
}

func (w *editProgressWriter) finish() { w.render(true) }

func (w *editProgressWriter) render(final bool) {
	done := int64(0)
	if final {
		done = 1
	}
	w.renderer.handle(api.BackupProgress{
		Stage: "download", Done: done, Total: 1,
		BytesDone: w.done, BytesTotal: w.total, Final: final,
	})
	w.lastRendered = w.done
	w.lastAt = time.Now()
}

func init() {
	editCmd.Flags().StringVar(&editEditor, "editor", "",
		"blocking editor command (default: VISUAL, EDITOR, then platform editor)")
	editCmd.Flags().StringVar(&editMIMEType, "mime-type", "",
		"set the media type on the new version instead of preserving the current type")
	editCmd.Flags().StringVar(&editProgress, "progress", "auto",
		"progress output mode: auto, bar, or plain")
	editCmd.Flags().StringVar(&editRecoverTo, "recover-to", "",
		"save changed edits here if the document changes while editing; the file must not exist")
	registerGroupedCommand(documentCmd, editCmd, "edit")
}
