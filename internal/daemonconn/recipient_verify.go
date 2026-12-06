package daemonconn

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"

	"go.kenn.io/docbank/document/redaction"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/pdfproduction"
	"go.kenn.io/docbank/internal/processing"
)

// VerifiedRecipientArchive holds the checked receipt and direct PDF section
// readers into the caller-owned stable recipient ZIP snapshot.
type VerifiedRecipientArchive struct {
	Receipt       processing.RecipientPackageReceipt
	ReceiptSHA256 string
	PDFs          []*io.SectionReader
}

// VerifyRecipientPackageArchive checks a saved recipient ZIP's inventory,
// stored entries, checksums, DAT/OPT load files, and mapping offline.
// The caller owns reader and must keep its bytes stable until verification ends.
func VerifyRecipientPackageArchive(ctx context.Context, reader io.ReaderAt, size int64) (VerifiedRecipientArchive, error) {
	if size < 1 || size > processing.MaxRecipientPackageBytes {
		return VerifiedRecipientArchive{}, processing.ErrRecipientPackageLimit
	}
	if err := ctx.Err(); err != nil {
		return VerifiedRecipientArchive{}, err
	}
	archive, err := zip.NewReader(reader, size)
	if err != nil {
		return VerifiedRecipientArchive{}, recipientArchiveError(err)
	}
	if archive.Comment != "" || len(archive.File) < 6 {
		return VerifiedRecipientArchive{}, fmt.Errorf("%w: recipient archive inventory differs", processing.ErrRecipientPackageIntegrity)
	}
	receiptEntry := archive.File[len(archive.File)-1]
	if receiptEntry.Name != "receipt.json" || !canonical.ZipStoredFile(receiptEntry) || receiptEntry.UncompressedSize64 > processing.MaxRecipientPackageMetadataBytes {
		return VerifiedRecipientArchive{}, fmt.Errorf("%w: recipient receipt entry is invalid", processing.ErrRecipientPackageIntegrity)
	}
	opened, err := receiptEntry.Open()
	if err != nil {
		return VerifiedRecipientArchive{}, recipientArchiveError(err)
	}
	rawReceipt, readErr := io.ReadAll(&recipientContextReader{
		ctx:    ctx,
		reader: io.LimitReader(opened, processing.MaxRecipientPackageMetadataBytes+1),
	})
	if err := errors.Join(readErr, opened.Close()); err != nil {
		return VerifiedRecipientArchive{}, recipientArchiveError(err)
	}
	if len(rawReceipt) > processing.MaxRecipientPackageMetadataBytes {
		return VerifiedRecipientArchive{}, processing.ErrRecipientPackageLimit
	}
	receipt, err := canonical.Decode[processing.RecipientPackageReceipt](rawReceipt)
	if err != nil {
		return VerifiedRecipientArchive{}, fmt.Errorf("%w: %w", processing.ErrRecipientPackageIntegrity, err)
	}
	if err := processing.VerifyRecipientPackage(ctx, reader, size, receipt); err != nil {
		return VerifiedRecipientArchive{}, err
	}
	pdfs := make([]*io.SectionReader, len(receipt.Documents))
	for i, doc := range receipt.Documents {
		entry := archive.File[2*i]
		offset, err := entry.DataOffset()
		if err != nil {
			return VerifiedRecipientArchive{}, recipientArchiveError(err)
		}
		if offset < 0 || offset > size || doc.PDF.Size > size-offset {
			return VerifiedRecipientArchive{}, fmt.Errorf("%w: document %d PDF exceeds archive bounds", processing.ErrRecipientPackageIntegrity, i+1)
		}
		pdfs[i] = io.NewSectionReader(reader, offset, doc.PDF.Size)
	}
	receiptHash := sha256.Sum256(rawReceipt)
	return VerifiedRecipientArchive{
		Receipt:       receipt,
		ReceiptSHA256: hex.EncodeToString(receiptHash[:]),
		PDFs:          pdfs,
	}, nil
}

// VerifyRecipientPackageReviews checks every PDF in a structurally verified
// recipient archive against its private review files and visible Bates labels.
// It fails closed without falling back to structural verification.
func VerifyRecipientPackageReviews(ctx context.Context, verified VerifiedRecipientArchive, selection RecipientSelection) error {
	docs := verified.Receipt.Documents
	if len(docs) == 0 || len(verified.PDFs) != len(docs) {
		return fmt.Errorf("%w: recipient archive documents do not match PDFs", processing.ErrRecipientPackageIntegrity)
	}
	if len(selection.Documents) != len(docs) {
		return fmt.Errorf("selection lists %d documents, archive contains %d: %w", len(selection.Documents), len(docs), processing.ErrRedactionReviewChanged)
	}
	reviews := make([]processing.RedactionReview, len(docs))
	presentations := make([][]pdfproduction.PagePresentation, len(docs))
	// Complete all cheap local admission and version checks before invoking PDFium.
	for i, input := range selection.Documents {
		if err := ctx.Err(); err != nil {
			return err
		}
		doc := docs[i]
		if input.AllocationID != doc.AllocationID {
			return fmt.Errorf("document %d allocation %s does not match archive allocation %s: %w",
				i+1, input.AllocationID, doc.AllocationID, processing.ErrRedactionReviewChanged)
		}
		review, err := readRecipientReview(ctx, input)
		if err != nil {
			return fmt.Errorf("allocation %s: %w", input.AllocationID, err)
		}
		if review.SHA256 != doc.ReviewSHA256 || review.Resolved.PageCount != doc.PageCount {
			return fmt.Errorf("allocation %s: %w", input.AllocationID, processing.ErrRedactionReviewChanged)
		}
		expectedText, err := redaction.Text(review.Resolved)
		if err != nil {
			return fmt.Errorf("allocation %s: %w", input.AllocationID, err)
		}
		textHash := sha256.Sum256(expectedText)
		if int64(len(expectedText)) != doc.Text.Size || hex.EncodeToString(textHash[:]) != doc.Text.SHA256 {
			return fmt.Errorf("allocation %s: reviewed text disagrees with archive: %w", input.AllocationID, processing.ErrRecipientPackageIntegrity)
		}
		if review.Recipe.DPI != 300 {
			return fmt.Errorf("allocation %s: %w", input.AllocationID, pdfproduction.ErrVerifierVersion)
		}
		if err := pdfproduction.QualifyRecipe(review.Recipe); err != nil {
			return fmt.Errorf("allocation %s: %w", input.AllocationID, err)
		}
		footer := pdfproduction.QualifiedNumberedFooter(review.Recipe)
		presentation, err := pdfproduction.NumberedPresentation(review.Resolved.Pages, doc.Labels, footer)
		if err != nil {
			return fmt.Errorf("allocation %s: %w", input.AllocationID, err)
		}
		if err := pdfproduction.PreflightPresentation(presentation, review.Recipe); err != nil {
			return fmt.Errorf("allocation %s: %w", input.AllocationID, err)
		}
		reviews[i] = review
		presentations[i] = presentation
	}
	for i := range docs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := pdfproduction.VerifySaved(ctx, verified.PDFs[i], verified.PDFs[i].Size(), reviews[i].Resolved, reviews[i].Recipe, presentations[i]); err != nil {
			return fmt.Errorf("document %d (%s): %w", i+1, docs[i].DocumentID, err)
		}
	}
	return ctx.Err()
}

func recipientArchiveError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, zip.ErrFormat) || errors.Is(err, zip.ErrChecksum) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("%w: %w", processing.ErrRecipientPackageIntegrity, err)
	}
	return err
}
