package processing

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// RecipientCoverSheetInput holds strictly public delivery metadata for a
// verified recipient ZIP. It contains no source paths, masks, or review payloads.
type RecipientCoverSheetInput struct {
	ArchiveName   string
	ArchiveSize   int64
	ArchiveSHA256 string
	ReceiptSHA256 string
	Receipt       RecipientPackageReceipt
}

// ValidateRecipientCoverSheetArchiveName verifies that an archive file name is
// a safe, single-line basename suitable for a delivery cover sheet.
func ValidateRecipientCoverSheetArchiveName(name string) error {
	if !validCoverSheetArchiveName(name) {
		return fmt.Errorf("%w: invalid archive name for cover sheet", ErrRecipientPackageInvalid)
	}
	return nil
}

// FormatRecipientCoverSheet renders a deterministic, recipient-safe Markdown
// delivery cover sheet from verified public package metadata.
func FormatRecipientCoverSheet(in RecipientCoverSheetInput) ([]byte, error) {
	if err := ValidateRecipientCoverSheetArchiveName(in.ArchiveName); err != nil {
		return nil, err
	}
	if in.ArchiveSize < 1 || in.ArchiveSize > MaxRecipientPackageBytes {
		return nil, ErrRecipientPackageLimit
	}
	if !recipientSHA256(in.ArchiveSHA256) || !recipientSHA256(in.ReceiptSHA256) {
		return nil, fmt.Errorf("%w: invalid archive or receipt SHA-256", ErrRecipientPackageInvalid)
	}
	receipt := in.Receipt
	if receipt.Contract != recipientPackageContract || receipt.DocumentCount != len(receipt.Documents) {
		return nil, fmt.Errorf("%w: invalid recipient receipt contract", ErrRecipientPackageInvalid)
	}
	if err := ValidateRecipientDocuments(receipt.Documents); err != nil {
		return nil, err
	}
	pages := 0
	for _, d := range receipt.Documents {
		if d.Text.Size < 1 || d.Text.Size > MaxRecipientPackageTextBytes || !recipientSHA256(d.Text.SHA256) ||
			d.Text.Path != fmt.Sprintf("VOL001/TEXT/%06d.txt", d.Ordinal) {
			return nil, fmt.Errorf("%w: invalid document text metadata", ErrRecipientPackageInvalid)
		}
		pages += d.PageCount
	}
	if receipt.PageCount != pages {
		return nil, fmt.Errorf("%w: recipient receipt page count mismatch", ErrRecipientPackageInvalid)
	}
	for _, f := range []struct {
		path string
		file RecipientPackageFile
	}{
		{"VOL001/DATA.DAT", receipt.LoadFile},
		{"VOL001/DATA.OPT", receipt.PageMap},
		{"mapping.json", receipt.Mapping},
	} {
		if f.file.Path != f.path || f.file.Size < 1 || f.file.Size > MaxRecipientPackageMetadataBytes || !recipientSHA256(f.file.SHA256) {
			return nil, fmt.Errorf("%w: invalid package metadata file %s", ErrRecipientPackageInvalid, f.path)
		}
	}

	var b strings.Builder
	b.WriteString("# Delivery Cover Sheet\n\n")
	fmt.Fprintf(&b, "- **Archive:** %s\n", coverSheetCode(in.ArchiveName))
	fmt.Fprintf(&b, "- **Archive size:** %d bytes\n", in.ArchiveSize)
	fmt.Fprintf(&b, "- **Archive SHA-256:** `%s`\n", in.ArchiveSHA256)
	fmt.Fprintf(&b, "- **Receipt SHA-256:** `%s`\n", in.ReceiptSHA256)
	fmt.Fprintf(&b, "- **Contract:** `%s`\n", receipt.Contract)
	fmt.Fprintf(&b, "- **Documents:** %d\n", receipt.DocumentCount)
	fmt.Fprintf(&b, "- **Pages:** %d\n", receipt.PageCount)
	b.WriteString("- **Verification:** `masks_text_and_numbers`\n\n")

	b.WriteString("## Package contents\n\n")
	fmt.Fprintf(&b, "- **Load file (`dat-concordance-v1`, UTF-8):** `%s` (%d bytes, SHA-256 `%s`)\n",
		receipt.LoadFile.Path, receipt.LoadFile.Size, receipt.LoadFile.SHA256)
	fmt.Fprintf(&b, "- **Page map (`opt-standard-v1`, UTF-8):** `%s` (%d bytes, SHA-256 `%s`)\n",
		receipt.PageMap.Path, receipt.PageMap.Size, receipt.PageMap.SHA256)
	fmt.Fprintf(&b, "- **Field mapping:** `%s` (%d bytes, SHA-256 `%s`)\n",
		receipt.Mapping.Path, receipt.Mapping.Size, receipt.Mapping.SHA256)
	fmt.Fprintf(&b, "- **Receipt:** `receipt.json` (SHA-256 `%s`)\n\n", in.ReceiptSHA256)

	b.WriteString("## Delivered documents\n\n")
	b.WriteString("| # | Document ID | Begin Bates | End Bates | Pages | PDF | PDF SHA-256 | Text | Text SHA-256 |\n")
	b.WriteString("| ---: | --- | --- | --- | ---: | --- | --- | --- | --- |\n")
	for _, d := range receipt.Documents {
		first := d.Labels[0]
		last := d.Labels[len(d.Labels)-1]
		fmt.Fprintf(&b, "| %d | %s | %s | %s | %d | `%s` | `%s` | `%s` | `%s` |\n",
			d.Ordinal,
			coverSheetTableCode(d.DocumentID),
			coverSheetTableCode(first),
			coverSheetTableCode(last),
			d.PageCount,
			d.PDF.Path,
			d.PDF.SHA256,
			d.Text.Path,
			d.Text.SHA256,
		)
	}

	b.WriteString("\n## Verification boundary\n\n")
	b.WriteString("PDF masks, reviewed text, and visible Bates labels were checked against the sender's private reviews when this archive was built. Unmasked image content and producer identity are not proven. Compare the whole-archive SHA-256 above against the delivered ZIP before importing.\n")

	out := []byte(b.String())
	if len(out) > MaxRecipientPackageMetadataBytes {
		return nil, ErrRecipientPackageLimit
	}
	return out, nil
}

func validCoverSheetArchiveName(name string) bool {
	if name == "" || len(name) > 255 || !utf8.ValidString(name) || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, `/\`) || strings.TrimSpace(name) != name {
		return false
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func coverSheetCode(value string) string {
	fence := "`"
	for strings.Contains(value, fence) {
		fence += "`"
	}
	if strings.HasPrefix(value, "`") || strings.HasSuffix(value, "`") ||
		strings.HasPrefix(value, " ") || strings.HasSuffix(value, " ") {
		return fence + " " + value + " " + fence
	}
	return fence + value + fence
}

func coverSheetTableCode(value string) string {
	escaped := strings.ReplaceAll(value, "|", `\|`)
	return coverSheetCode(escaped)
}
