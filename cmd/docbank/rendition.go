package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"go.kenn.io/docbank/internal/daemonconn"
)

var renditionMaxBytes int64

var renditionCmd = &cobra.Command{
	Long: `A rendition is Markdown text derived from one document version by a processing
profile (see docbank processing). window reads a bounded slice and prints the
next-page command; get prints a whole verified rendition by attachment ID
(from window --json).
PDF text is indexed locally by the built-in docbank-pdf-text profile.
Office text and OCR need a configured processing profile.
List available profiles with "docbank processing profiles".`,
	GroupID:     groupSearch,
	Use:         "rendition",
	Short:       "Read retained document renditions",
	Args:        cobra.NoArgs,
	Annotations: map[string]string{helpOnlyAnnotation: helpOnlyMarker},
	RunE: func(cmd *cobra.Command, _ []string) error {
		return cmd.Help()
	},
}

var renditionGetCmd = &cobra.Command{
	Example: `  docbank rendition get <attachment-sha256> > doc.md`,
	Use:     "get <attachment-sha256>",
	Short:   "Write one verified self-describing Markdown rendition to stdout",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if renditionMaxBytes < 1 || renditionMaxBytes > 64<<20 {
			return usageError(errors.New("--max-bytes must be between 1 and 67108864"))
		}
		if !canonicalSHA256(args[0]) {
			return usageError(errors.New("attachment ID must be lowercase SHA-256"))
		}
		return oneShot(func(_ context.Context, c *daemonconn.Connection) error {
			return runRenditionGet(cmd, c, args[0], renditionMaxBytes)
		})(cmd, args)
	},
}

func runRenditionGet(cmd *cobra.Command, c *daemonconn.Connection, attachmentID string, maxBytes int64) error {
	stream, err := c.Rendition(cmd.Context(), attachmentID, maxBytes)
	if err != nil {
		return err
	}
	_, copyErr := stream.CopyVerified(cmd.OutOrStdout())
	closeErr := stream.Close()
	if copyErr != nil {
		return fmt.Errorf("reading rendition %s: %w", attachmentID, copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("closing rendition %s: %w", attachmentID, closeErr)
	}
	return nil
}

func init() {
	renditionCmd.AddCommand(newRenditionWindowCommand())
	renditionGetCmd.Flags().Int64Var(&renditionMaxBytes, "max-bytes", 64<<20,
		"maximum complete rendition bytes to accept (1-67108864)")
	renditionCmd.AddCommand(renditionGetCmd)
	rootCmd.AddCommand(renditionCmd)
}
