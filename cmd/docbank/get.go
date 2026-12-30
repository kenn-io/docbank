package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
)

var (
	getJSON      bool
	getOverwrite bool
	getProgress  string
)

type getReceipt struct {
	NodeID    int64  `json:"node_id"`
	VersionID string `json:"version_id"`
	BlobHash  string `json:"blob_hash"`
	Size      int64  `json:"size"`
	Output    string `json:"output"`
}

var getVault vaultFlags

var getCmd = &cobra.Command{
	Example: `  docbank document get id:12 ./invoice.pdf
  docbank document get /cases/acme/invoice.pdf ./invoice.pdf --overwrite --json`,
	Long: `Download the current version to <local-file>, verifying size and sha256 before
the file is kept. Refuses to overwrite unless --overwrite.
Output: --json prints the receipt
(node_id, version_id, blob_hash, size, output).`,
	GroupID: groupDocuments,
	Use:     "get <path-or-id> <local-file>",
	Short:   "Download one file with end-to-end verification",
	Args:    cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runGet(cmd, args[0], args[1])
	},
}

func runGet(cmd *cobra.Command, rawSelector, rawOutput string) (retErr error) {
	selector, err := parseNodeSelector(rawSelector)
	if err != nil {
		return err
	}
	outputPath, err := prepareGetDestination(rawOutput, getOverwrite)
	if err != nil {
		return err
	}
	mode := backupProgressAuto
	if !getJSON {
		mode, err = progressModeFromFlag("get", getProgress)
		if err != nil {
			return err
		}
	}
	c, err := getVault.connect(cmd.Context())
	if err != nil {
		return err
	}
	published := false
	defer func() {
		if !published && !errors.Is(retErr, os.ErrExist) {
			reportFailure(cmd, c, "open", retErr, false)
		}
	}()
	progressOutput := cmd.ErrOrStderr()
	if getJSON {
		progressOutput = io.Discard
	}
	renderer := newBackupProgressRenderer(progressOutput, mode)
	defer renderer.finish()

	staging, err := makePrivateStagingDirAt(filepath.Dir(outputPath), "docbank-get-")
	if err != nil {
		return fmt.Errorf("creating private download staging: %w", err)
	}
	defer func() {
		if cleanupErr := staging.removeAll(); cleanupErr != nil {
			if published {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
					"warning: downloaded file is complete, but staging cleanup failed: %v\n",
					cleanupErr)
				return
			}
			retErr = errors.Join(retErr,
				fmt.Errorf("removing private download staging: %w", cleanupErr))
		}
	}()

	node, err := selector.resolveIncludingTrash(cmd.Context(), c)
	if err != nil {
		return err
	}
	if node.Kind != "file" {
		return fmt.Errorf("%q: %w", rawSelector, corestore.ErrNotFile)
	}
	stream, err := c.VersionContent(cmd.Context(), node.CurrentVersionID)
	if err != nil {
		return err
	}
	if err := validateGetStreamAuthority(stream, node); err != nil {
		_ = stream.Close()
		return err
	}
	written, err := stageAndPublishGet(cmd.Context(), staging, stream, node.Size,
		outputPath, getOverwrite, renderer)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("destination %s already exists; pass --overwrite to replace it: %w",
				strconv.Quote(outputPath), os.ErrExist)
		}
		if errors.Is(err, daemonconn.ErrIntegrity) {
			return integrityError(fmt.Errorf("downloading %q: %w", rawSelector, err))
		}
		return err
	}
	reportAction(cmd, c, "document_opened", "", "", false)
	published = true

	receipt := getReceipt{
		NodeID: node.ID, VersionID: node.CurrentVersionID, BlobHash: node.BlobHash,
		Size: written, Output: outputPath,
	}
	if getJSON {
		return writeCLIJSON(cmd.OutOrStdout(), receipt)
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "downloaded %s version %s to %s (%s, sha256 %s)\n",
		formatNodeSelector(node.ID), node.CurrentVersionID, strconv.Quote(outputPath),
		formatBackupBytes(written), node.BlobHash)
	if err != nil {
		return fmt.Errorf("writing download receipt: %w", err)
	}
	return nil
}

func stageAndPublishGet(
	ctx context.Context,
	staging *privateStaging,
	stream *daemonconn.ContentStream,
	total int64,
	outputPath string,
	overwrite bool,
	renderer *backupProgressRenderer,
) (written int64, retErr error) {
	streamOpen := true
	defer func() {
		if streamOpen {
			retErr = errors.Join(retErr, stream.Close())
		}
	}()
	file, stagedPath, err := staging.createFile(filepath.Base(outputPath))
	if err != nil {
		return 0, err
	}
	fileOpen := true
	defer func() {
		if fileOpen {
			retErr = errors.Join(retErr, file.Close())
		}
	}()
	progress := newEditProgressWriter(ctx, file, total, renderer)
	written, err = stream.CopyVerified(progress)
	if err != nil {
		return written, err
	}
	progress.finish()
	if err := file.Sync(); err != nil {
		return written, fmt.Errorf("syncing downloaded file: %w", err)
	}
	closeErr := file.Close()
	fileOpen = false
	if closeErr != nil {
		return written, fmt.Errorf("closing downloaded file: %w", closeErr)
	}
	closeErr = stream.Close()
	streamOpen = false
	if closeErr != nil {
		return written, fmt.Errorf("closing verified download: %w", closeErr)
	}
	if err := publishGetFile(stagedPath, outputPath, overwrite); err != nil {
		return written, fmt.Errorf("publishing downloaded file: %w", err)
	}
	return written, nil
}

func prepareGetDestination(raw string, overwrite bool) (string, error) {
	return prepareOutputDestination("download destination", raw, overwrite)
}

func prepareOutputDestination(label, raw string, overwrite bool) (string, error) {
	return prepareDestination(label, raw, overwrite, "pass --overwrite to replace it")
}

// prepareNewDestination checks a destination for a command that never
// replaces an existing file, so its refusal must not suggest --overwrite.
func prepareNewDestination(label, raw string) (string, error) {
	return prepareDestination(label, raw, false, "choose a path that does not exist")
}

func prepareDestination(label, raw string, overwrite bool, existsHint string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", usageError(fmt.Errorf("%s %s is not valid UTF-8",
			label, strconv.QuoteToASCII(raw)))
	}
	// Abs cleans trailing separators and "/.", which can turn a directory
	// request into a file creation or an unintended overwrite.
	if _, name := filepath.Split(raw); name == "" || name == "." || name == ".." {
		return "", usageError(fmt.Errorf("%s %s must include a filename",
			label, strconv.Quote(raw)))
	}
	abs, err := home.AbsolutePath(raw)
	if err != nil {
		return "", fmt.Errorf("resolving %s %q: %w", label, raw, err)
	}
	info, err := os.Lstat(abs)
	if err == nil {
		if info.IsDir() {
			return "", usageError(fmt.Errorf("%s %s is a directory",
				label, strconv.Quote(abs)))
		}
		if !overwrite {
			return "", usageError(fmt.Errorf(
				"%s %s already exists; %s",
				label, strconv.Quote(abs), existsHint))
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("checking %s %s: %w", label, strconv.Quote(abs), err)
	}
	parent, err := os.Stat(filepath.Dir(abs))
	if err != nil {
		return "", fmt.Errorf("checking %s directory: %w", label, err)
	}
	if !parent.IsDir() {
		return "", usageError(fmt.Errorf("%s parent is not a directory: %s",
			label, strconv.Quote(filepath.Dir(abs))))
	}
	return abs, nil
}

func validateGetStreamAuthority(stream *daemonconn.ContentStream, node api.Node) error {
	if stream.VersionID == node.CurrentVersionID && stream.BlobHash == node.BlobHash &&
		stream.Size == node.Size {
		return nil
	}
	return integrityError(fmt.Errorf(
		"version authority %s/%s/%d disagrees with node authority %s/%s/%d",
		stream.VersionID, stream.BlobHash, stream.Size,
		node.CurrentVersionID, node.BlobHash, node.Size,
	))
}

func init() {
	getCmd.Flags().BoolVar(&getOverwrite, "overwrite", false,
		"replace an existing local file after the download verifies")
	getCmd.Flags().BoolVar(&getJSON, "json", false,
		"print JSON to stdout (progress suppressed)")
	getCmd.Flags().StringVar(&getProgress, "progress", "auto",
		"progress output mode: auto, bar, or plain (suppressed by --json)")
	getVault.register(getCmd)
	registerGroupedCommand(documentCmd, getCmd, "get")
}
