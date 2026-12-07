package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/filepublish"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/processing"
)

type recipientCoverSheetResult struct {
	Destination string `json:"destination"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
}

type recipientPackageResult struct {
	State         string                             `json:"state"`
	Destination   string                             `json:"destination"`
	Size          int64                              `json:"size"`
	SHA256        string                             `json:"sha256"`
	ReceiptSHA256 string                             `json:"receipt_sha256"`
	Verification  string                             `json:"verification"`
	Receipt       processing.RecipientPackageReceipt `json:"receipt"`
	CoverSheet    *recipientCoverSheetResult         `json:"cover_sheet,omitzero"`
}

func newRedactionPackageCommand() *cobra.Command {
	var coverSheetPath string
	var asJSON bool
	cmd := &cobra.Command{Use: "package <selection.json> <recipient.zip>", Short: "Package reviewed numbered PDFs for recipient import",
		Long: "Bundle completed numbered redactions from selection.json into one verified\n" +
			"recipient ZIP for delivery. Check a saved recipient ZIP offline with verify.",
		Args:    cobra.ExactArgs(2),
		Example: "  docbank redaction package selection.json recipient.zip --json",
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("cover-sheet") && coverSheetPath == "" {
				return usageError(errors.New("--cover-sheet must not be empty"))
			}
			selection, err := daemonconn.ReadRecipientSelection(cmd.Context(), args[0])
			if err != nil {
				return recipientCLIError(err)
			}
			destination, err := prepareNewDestination("recipient destination", args[1])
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
				return usageError(errors.New("recipient destination must be outside the Docbank data directory"))
			}
			var coverDestination string
			if coverSheetPath != "" {
				coverDestination, err = prepareNewDestination("cover sheet destination", coverSheetPath)
				if err != nil {
					return err
				}
				coverInside, err := layout.ContainsDirectory(filepath.Dir(coverDestination))
				if err != nil {
					return err
				}
				if coverInside {
					return usageError(errors.New("cover sheet destination must be outside the Docbank data directory"))
				}
				if filepublish.SameDestination(coverDestination, destination) {
					return usageError(errors.New("cover sheet destination must differ from the recipient ZIP path"))
				}
				if err := processing.ValidateRecipientCoverSheetArchiveName(filepath.Base(destination)); err != nil {
					return recipientCLIError(err)
				}
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Minute)
			defer cancel()
			c, err := daemonconn.Ensure(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = c.Close() }()
			checked, err := daemonconn.PreflightRecipientPackage(ctx, c, selection)
			if err != nil {
				return recipientCLIError(err)
			}
			return recipientCLIError(publishRecipientPackage(ctx, cmd, destination, coverDestination, asJSON, c, checked))
		}}
	cmd.Flags().StringVar(&coverSheetPath, "cover-sheet", "", "save a recipient-safe Markdown delivery cover sheet beside the ZIP")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON package receipt and saved archive identity")
	cmd.AddCommand(newRedactionPackageVerifyCommand())
	return cmd
}

func publishRecipientPackage(ctx context.Context, cmd *cobra.Command, destination, coverDestination string, asJSON bool, c *daemonconn.Connection, checked daemonconn.RecipientPackagePlan) (retErr error) {
	stage, err := filepublish.CreateStage(filepath.Dir(destination), "docbank-recipient-")
	if err != nil {
		return err
	}
	published := false
	defer func() {
		retErr = errors.Join(retErr, stage.Cleanup())
		if retErr != nil && published {
			retErr = fmt.Errorf("verified recipient package is already saved at %q: %w", destination, retErr)
		}
	}()
	archive, err := daemonconn.BuildRecipientPackage(ctx, c, checked, stage.File)
	if err != nil {
		return err
	}
	var coverStage *filepublish.Stage
	var coverResult *recipientCoverSheetResult
	if coverDestination != "" {
		coverBytes, err := processing.FormatRecipientCoverSheet(processing.RecipientCoverSheetInput{
			ArchiveName:   filepath.Base(destination),
			ArchiveSize:   archive.Size,
			ArchiveSHA256: archive.SHA256,
			ReceiptSHA256: archive.ReceiptSHA256,
			Receipt:       archive.Receipt,
		})
		if err != nil {
			return err
		}
		coverStage, err = filepublish.CreateStage(filepath.Dir(coverDestination), "docbank-cover-sheet-")
		if err != nil {
			return err
		}
		defer func() { retErr = errors.Join(retErr, coverStage.Cleanup()) }()
		if _, err = coverStage.File.Write(coverBytes); err != nil {
			return err
		}
		if err = errors.Join(coverStage.File.Sync(), coverStage.File.Close()); err != nil {
			return err
		}
		coverSum := sha256.Sum256(coverBytes)
		coverResult = &recipientCoverSheetResult{
			Destination: coverDestination,
			Size:        int64(len(coverBytes)),
			SHA256:      hex.EncodeToString(coverSum[:]),
		}
	}
	result := recipientPackageResult{State: "published", Destination: destination, Size: archive.Size,
		SHA256: archive.SHA256, ReceiptSHA256: archive.ReceiptSHA256,
		Verification: "masks_text_and_numbers", Receipt: archive.Receipt, CoverSheet: coverResult}
	if err = errors.Join(stage.File.Sync(), stage.File.Close()); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	published, err = filepublish.Publish(stage.Path(), destination, false)
	if err != nil {
		return err
	}
	if err = stage.Cleanup(); err != nil {
		return err
	}
	if coverStage != nil {
		if _, err = filepublish.Publish(coverStage.Path(), coverDestination, false); err != nil {
			return fmt.Errorf("publishing delivery cover sheet %q: %w", coverDestination, err)
		}
		if err = coverStage.Cleanup(); err != nil {
			return err
		}
	}
	if asJSON {
		return writeCLIJSON(cmd.OutOrStdout(), result)
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "Recipient package saved to %s\n%d documents, %d pages; %d bytes; SHA-256 %s\n",
		destination, result.Receipt.DocumentCount, result.Receipt.PageCount, result.Size, result.SHA256)
	if err == nil && coverResult != nil {
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Cover sheet saved to %s (%d bytes; SHA-256 %s)\n",
			coverResult.Destination, coverResult.Size, coverResult.SHA256)
	}
	if err == nil {
		_, err = fmt.Fprint(cmd.OutOrStdout(),
			"PDF masks, text and numbers match the supplied reviews. Unmasked pixels and producer identity are not proven.\n"+
				"Extract the ZIP before running package preflight; mapping.json supplies the field mapping.\n")
	}
	if err != nil {
		return fmt.Errorf("writing recipient receipt: %w", err)
	}
	return nil
}

func recipientCLIError(err error) error {
	if errors.Is(err, daemonconn.ErrInvalidRedactionInput) {
		return usageError(err)
	}
	if errors.Is(err, processing.ErrRecipientPackageInvalid) || errors.Is(err, processing.ErrRecipientPackageLimit) {
		return usageError(err)
	}
	if errors.Is(err, processing.ErrRecipientPackageIntegrity) {
		return integrityError(err)
	}
	return redactionCLIError(err)
}
