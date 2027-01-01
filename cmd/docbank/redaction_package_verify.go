package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/processing"
)

type recipientPackageVerification struct {
	Size          int64                              `json:"size"`
	SHA256        string                             `json:"sha256"`
	ReceiptSHA256 string                             `json:"receipt_sha256"`
	Verification  string                             `json:"verification"`
	Receipt       processing.RecipientPackageReceipt `json:"receipt"`
}

func newRedactionPackageVerifyCommand() *cobra.Command {
	var selectionPath string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "verify <recipient.zip>",
		Short: "Check a saved recipient ZIP offline",
		Long: "Check a recipient ZIP's inventory, hashes, DAT/OPT load files, and mapping\n" +
			"offline. Pass --selection with the saved review files to also verify PDF masks,\n" +
			"reviewed text, and visible Bates labels. Unmasked image content and producer\n" +
			"identity are not verified.",
		Example: "  docbank redaction package verify recipient.zip\n" +
			"  docbank redaction package verify recipient.zip --selection selection.json --json",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("selection") && selectionPath == "" {
				return usageError(errors.New("--selection must not be empty"))
			}
			result, err := verifyRecipientPackageFile(cmd.Context(), args[0], selectionPath)
			if err != nil {
				return fmt.Errorf("checking recipient package %q: %w", args[0], recipientCLIError(err))
			}
			if asJSON {
				return writeCLIJSON(cmd.OutOrStdout(), result)
			}
			return writeRecipientPackageVerification(cmd.OutOrStdout(), result)
		},
	}
	cmd.Flags().StringVar(&selectionPath, "selection", "", "selection JSON file with private review files for full PDF mask, text, and Bates label checks")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON verification receipt and archive identity")
	return cmd
}

func verifyRecipientPackageFile(ctx context.Context, path, selectionPath string) (result recipientPackageVerification, retErr error) {
	timeout := 10 * time.Minute
	var selection *daemonconn.RecipientSelection
	if selectionPath != "" {
		timeout = 30 * time.Minute
		read, err := daemonconn.ReadRecipientSelection(ctx, selectionPath)
		if err != nil {
			return result, err
		}
		selection = &read
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	info, err := os.Stat(path)
	if err != nil {
		return result, err
	}
	if !info.Mode().IsRegular() {
		return result, usageError(errors.New("recipient package must be a regular file"))
	}
	file, err := os.Open(path)
	if err != nil {
		return result, err
	}
	defer func() { retErr = errors.Join(retErr, file.Close()) }()
	info, err = file.Stat()
	if err != nil {
		return result, err
	}
	if !info.Mode().IsRegular() {
		return result, usageError(errors.New("recipient package must be a regular file"))
	}
	if info.Size() < 1 || info.Size() > processing.MaxRecipientPackageBytes {
		return result, processing.ErrRecipientPackageLimit
	}
	snapshot, err := snapshotRedactionArchive(ctx, file, info.Size())
	if err != nil {
		return result, err
	}
	defer func() { retErr = errors.Join(retErr, snapshot.Close()) }()
	verified, err := daemonconn.VerifyRecipientPackageArchive(ctx, snapshot.file, snapshot.size)
	if err != nil {
		return result, err
	}
	scope := "package_structure_and_hashes"
	if selection != nil {
		if err := daemonconn.VerifyRecipientPackageReviews(ctx, verified, *selection); err != nil {
			return result, err
		}
		scope = "masks_text_and_numbers"
	}
	return recipientPackageVerification{
		Size:          snapshot.size,
		SHA256:        snapshot.sha256,
		ReceiptSHA256: verified.ReceiptSHA256,
		Verification:  scope,
		Receipt:       verified.Receipt,
	}, ctx.Err()
}

func writeRecipientPackageVerification(output io.Writer, result recipientPackageVerification) error {
	claim := "Package structure, hashes, load files, and mapping match receipt.json."
	if result.Verification == "masks_text_and_numbers" {
		claim = "PDF masks and reviewed text match the supplied reviews; visible numbers and load files match receipt.json."
	}
	if _, err := fmt.Fprintf(output, "%s\n"+
		"Archive: %d bytes, SHA-256 %s\nReceipt SHA-256: %s\nDocuments: %d, Pages: %d\n",
		claim, result.Size, result.SHA256, result.ReceiptSHA256,
		result.Receipt.DocumentCount, result.Receipt.PageCount); err != nil {
		return fmt.Errorf("writing recipient package verification: %w", err)
	}
	for _, doc := range result.Receipt.Documents {
		first := doc.Labels[0]
		last := doc.Labels[len(doc.Labels)-1]
		labelRange := strconv.QuoteToASCII(first)
		if last != first {
			labelRange += "–" + strconv.QuoteToASCII(last)
		}
		unit := "pages"
		if doc.PageCount == 1 {
			unit = "page"
		}
		if _, err := fmt.Fprintf(output, "  %d. %s (%d %s, %s)\n", doc.Ordinal, labelRange, doc.PageCount, unit, doc.PDF.Path); err != nil {
			return fmt.Errorf("writing recipient package verification: %w", err)
		}
	}
	_, err := fmt.Fprintln(output, "Unmasked image content and producer identity were not verified. "+
		"Compare the archive SHA-256 with the delivery-time value.")
	if err != nil {
		return fmt.Errorf("writing recipient package verification: %w", err)
	}
	return nil
}
