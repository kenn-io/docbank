package loadfile

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
)

// The checks in this file compare what a package declares with what it holds.
// Each reports one summary, so a large package cannot exhaust the diagnostic
// limit and fail a preflight that would otherwise import.

const maxNamedExamples = 10

// examples counts findings and keeps the first few by name.
type examples struct {
	names []string
	total int
}

func (e *examples) addf(format string, args ...any) {
	e.total++
	if len(e.names) < maxNamedExamples {
		e.names = append(e.names, fmt.Sprintf(format, args...))
	}
}

func (e *examples) String() string {
	text := strings.Join(e.names, "; ")
	if more := e.total - len(e.names); more > 0 {
		text += fmt.Sprintf("; and %d more", more)
	}
	return text
}

// rowList names the load-file rows of records, such as "rows 2, 3".
func rowList(records []Record, indexes []int) string {
	var rows examples
	for _, index := range indexes {
		rows.addf("%d", records[index].RowOrdinal)
	}
	noun := "rows "
	if rows.total == 1 {
		noun = "row "
	}
	return noun + strings.ReplaceAll(rows.String(), "; ", ", ")
}

func packageWarning(code string, record Record, detail string) Diagnostic {
	diagnostic := packageDiagnostic(code, record, detail)
	diagnostic.Severity = "warning"
	return diagnostic
}

// warnRepeatedNumbers names the rows that share a first Bates number. The import
// keeps them all; only a page map that uses the number cannot.
func warnRepeatedNumbers(records []Record, addDiagnostic func(Diagnostic) error) error {
	rows := make(map[string][]int, len(records))
	var repeated []string
	for index, record := range records {
		for _, number := range firstNumbers(record) {
			found := rows[number]
			if len(found) > 0 && found[len(found)-1] == index {
				continue
			}
			if len(found) == 1 {
				repeated = append(repeated, number)
			}
			rows[number] = append(found, index)
		}
	}
	if len(repeated) == 0 {
		return nil
	}
	var groups examples
	for _, number := range repeated {
		groups.addf("%s", rowList(records, rows[number]))
	}
	return addDiagnostic(packageWarning("duplicate_first_number", records[rows[repeated[0]][1]],
		"These rows have the same first Bates number: "+groups.String()+". That number cannot tell them apart."))
}

// checkRecordsWithoutFiles reports rows that declare neither a file nor a page.
// The import keeps such a row's metadata without making a document for it, and
// needs at least one other row to make one. A package that is already blocked
// does not repeat that as a second reason.
func checkRecordsWithoutFiles(records []Record, documents map[string][]int, blocked bool, addDiagnostic func(Diagnostic) error) error {
	paged := make(map[int]bool, len(documents))
	for _, matches := range documents {
		if len(matches) != 1 {
			return nil // Its pages have no owner yet, which already blocks.
		}
		paged[matches[0]] = true
	}
	var empty []int
	for index, record := range records {
		if len(record.Files) == 0 && !paged[index] {
			empty = append(empty, index)
		}
	}
	switch {
	case len(empty) == len(records) && !blocked:
		return addDiagnostic(Diagnostic{Code: "no_importable_records", Severity: diagnosticSeverityBlocking,
			Detail: "No row has a file, so there is nothing to import."})
	case len(empty) == 0 || len(empty) == len(records):
		return nil
	}
	return addDiagnostic(packageWarning("record_without_files", records[empty[0]], fmt.Sprintf(
		"Rows with no file (%d of %d): %s. Their metadata is kept without a document, and the import finishes as partial.",
		len(empty), len(records), rowList(records, empty))))
}

// warnPageImages compares each page-map document with its declared page count.
// images[i] is the validated file of in.Images[i].
func warnPageImages(ctx context.Context, in ValidateInput, volumes map[string]Volume, images []FileRef,
	documents map[string][]int, pdfPages map[imageFile]int, addDiagnostic func(Diagnostic) error,
) error {
	pagesIn := func(ref FileRef) (int, error) {
		if ref.Status != "available" {
			return 1, ctx.Err()
		}
		source, err := in.Resolver.Open(volumes[ref.Volume], ref.RelPath)
		if err != nil {
			return 0, err
		}
		pages, err := tiffPageCount(source)
		return pages, errors.Join(err, source.Close(), ctx.Err())
	}
	var miscounted, uncounted examples
	var firstMiscounted, firstUncounted Record
	var end int
	for start := 0; start < len(in.Images); start = end {
		next := slices.IndexFunc(in.Images[start+1:], func(image ImageRef) bool { return image.DocumentBreak })
		if end = start + 1 + next; next < 0 {
			end = len(in.Images)
		}
		matches := documents[in.Images[start].ImageKey]
		if !in.Images[start].DocumentBreak || len(matches) != 1 {
			continue // Already blocking.
		}
		record := in.Records[matches[0]]
		listed := make(map[imageFile]int)
		var order []FileRef
		for _, ref := range images[start:end] {
			key := imageFile{ref.Volume, ref.RelPath}
			if listed[key] == 0 {
				order = append(order, ref)
			}
			listed[key]++
		}
		pages := 0
		declared := in.Images[start].DeclaredPageCount
		compare := declared > 0
		for _, ref := range order {
			key := imageFile{ref.Volume, ref.RelPath}
			if strings.EqualFold(path.Ext(ref.RelPath), ".pdf") {
				// The document check covers the whole map only if this is its sole file.
				alreadyChecked := len(order) == 1 && slices.ContainsFunc(record.Files, func(file FileRef) bool {
					return file.Volume == ref.Volume && file.RelPath == ref.RelPath &&
						(file.Role == "native" || file.Role == "produced_pdf")
				})
				if pdfPages[key] == 0 || alreadyChecked {
					compare = false
				}
				pages += pdfPages[key]
				continue
			}
			rows := listed[key]
			inFile, err := pagesIn(ref)
			if err != nil {
				return err
			}
			pages += max(rows, inFile)
			if inFile > rows {
				if uncounted.total == 0 {
					firstUncounted = record
				}
				uncounted.addf("%s/%s has %d pages, listed %d", ref.Volume, ref.RelPath, inFile, rows)
			}
		}
		if compare && declared != pages {
			if miscounted.total == 0 {
				firstMiscounted = record
			}
			miscounted.addf("row %d declares %d, has %d", record.RowOrdinal, declared, pages)
		}
	}
	if miscounted.total > 0 {
		if err := addDiagnostic(packageWarning("page_image_count_mismatch", firstMiscounted, fmt.Sprintf(
			"Image page counts that differ from the page map (%d): %s.",
			miscounted.total, miscounted.String()))); err != nil {
			return err
		}
	}
	if uncounted.total > 0 {
		return addDiagnostic(packageWarning("multipage_image", firstUncounted, fmt.Sprintf(
			"TIFF files with more pages than the page map lists (%d): %s. The files are kept unchanged, but only listed pages get page numbers and count in exports.",
			uncounted.total, uncounted.String())))
	}
	return nil
}

const (
	maxTIFFDirectories   = 1 << 16
	maxTIFFEntries       = 512
	tiffSubfileTypeTag   = 254
	tiffReducedOrMask    = 1 | 4
	tiffShortType        = 3
	tiffDirectoryEntries = 12
)

// tiffPageCount counts the full-size pages of a TIFF. Any other file, including
// a BigTIFF or a damaged TIFF, counts as one page.
func tiffPageCount(source io.ReaderAt) (int, error) {
	read := func(buffer []byte, offset int64) (bool, error) {
		n, err := source.ReadAt(buffer, offset)
		if n == len(buffer) {
			return true, nil
		}
		if errors.Is(err, io.EOF) {
			err = nil
		}
		return false, err
	}
	var header [8]byte
	if ok, err := read(header[:], 0); !ok {
		return 1, err
	}
	var order binary.ByteOrder = binary.LittleEndian
	switch string(header[:4]) {
	case "II*\x00":
	case "MM\x00*":
		order = binary.BigEndian
	default:
		return 1, nil
	}
	pages := 0
	seen := make(map[uint32]bool)
	for offset := order.Uint32(header[4:]); offset != 0 && !seen[offset] && len(seen) < maxTIFFDirectories; {
		seen[offset] = true
		var count [2]byte
		if ok, err := read(count[:], int64(offset)); !ok {
			return max(pages, 1), err
		}
		entries := int(order.Uint16(count[:]))
		if entries > maxTIFFEntries {
			break
		}
		directory := make([]byte, entries*tiffDirectoryEntries+4)
		if ok, err := read(directory, int64(offset)+2); !ok {
			return max(pages, 1), err
		}
		fullSize := true
		for entry := range slices.Chunk(directory[:len(directory)-4], tiffDirectoryEntries) {
			if order.Uint16(entry) != tiffSubfileTypeTag {
				continue
			}
			value := order.Uint32(entry[8:])
			if order.Uint16(entry[2:]) == tiffShortType {
				value = uint32(order.Uint16(entry[8:]))
			}
			fullSize = value&tiffReducedOrMask == 0
		}
		if fullSize {
			pages++
		}
		offset = order.Uint32(directory[len(directory)-4:])
	}
	return max(pages, 1), nil
}
