package loadfile

import (
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	pdfapi "github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/media/mediatest"
)

// syntheticTIFF chains one directory per value, each holding NewSubfileType.
func syntheticTIFF(order binary.AppendByteOrder, subfileTypes ...uint32) []byte {
	data := []byte("II")
	if order == binary.BigEndian {
		data = []byte("MM")
	}
	data = order.AppendUint16(data, 42)
	data = order.AppendUint32(data, 8)
	for index, subfileType := range subfileTypes {
		data = order.AppendUint16(data, 1)   // entries
		data = order.AppendUint16(data, 254) // NewSubfileType
		data = order.AppendUint16(data, 4)   // LONG
		data = order.AppendUint32(data, 1)
		data = order.AppendUint32(data, subfileType)
		next := uint32(0)
		if index+1 < len(subfileTypes) {
			next = uint32(len(data) + 4)
		}
		data = order.AppendUint32(data, next)
	}
	return data
}

// validatePackage runs preflight over files written under one VOL001 volume.
// Each row is one record; a row's Files are names under that volume.
func validatePackage(t *testing.T, files map[string][]byte, records []Record, images []ImageRef) []Diagnostic {
	t.Helper()
	root := t.TempDir()
	for name, data := range files {
		path := filepath.Join(root, "VOL001", filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, data, 0o600))
	}
	resolver := mustResolver(t, root)
	t.Cleanup(func() { require.NoError(t, resolver.Close()) })
	_, diagnostics, err := Validate(t.Context(), ValidateInput{
		Records: records, Images: images, Resolver: resolver,
		Volumes:   []Volume{{Name: "VOL001", DeclaredRoot: "VOL001"}},
		LoadFiles: []FileRef{{Volume: "VOL001", RelPath: "DATA.dat", Status: "available"}},
		PageCount: func(file io.ReadSeeker) (int, error) {
			return pdfapi.PageCount(t.Context(), file, model.NewStatelessConfiguration())
		},
	})
	require.NoError(t, err)
	return diagnostics
}

// findings renders each diagnostic as "severity code: detail".
func findings(diagnostics []Diagnostic) []string {
	result := make([]string, len(diagnostics))
	for index, d := range diagnostics {
		result[index] = d.Severity + " " + d.Code + ": " + d.Detail
	}
	return result
}

func page(key, name string, declared int) ImageRef {
	return ImageRef{ImageKey: key, Volume: "VOL001", RelPath: name, DocumentBreak: key != "", DeclaredPageCount: declared}
}

func TestValidateComparesPageImagesWithThePageMap(t *testing.T) {
	const mismatch = "warning page_image_count_mismatch: Image page counts that differ from the page map (1): "
	const multipage = "warning multipage_image: TIFF files with more pages than the page map lists (1): "
	const kept = ". The files are kept unchanged, but only listed pages get page numbers and count in exports."
	four := syntheticTIFF(binary.LittleEndian, 0, 2, 0, 0)
	twoPDF := mediatest.PDFScanPages(2)
	for _, tc := range []struct {
		name   string
		files  map[string][]byte
		images []ImageRef
		want   []string
	}{
		{"fewer images than declared", map[string][]byte{"1.tif": nil, "2.tif": nil},
			[]ImageRef{page("A", "1.tif", 5), page("", "2.tif", 0)},
			[]string{mismatch + "row 2 declares 5, has 2."}},
		{"one image per declared page", map[string][]byte{"1.tif": syntheticTIFF(binary.LittleEndian, 0), "2.jpg": nil},
			[]ImageRef{page("A", "1.tif", 2), page("", "2.jpg", 0)}, []string{}},
		{"multi-page TIFF listed once", map[string][]byte{"1.tif": four},
			[]ImageRef{page("A", "1.tif", 4)},
			[]string{multipage + "VOL001/1.tif has 4 pages, listed 1" + kept}},
		{"multi-page TIFF short of its declared count", map[string][]byte{"1.tif": syntheticTIFF(binary.BigEndian, 0, 0)},
			[]ImageRef{page("A", "1.tif", 3)},
			[]string{mismatch + "row 2 declares 3, has 2.", multipage + "VOL001/1.tif has 2 pages, listed 1" + kept}},
		{"multi-page TIFF listed once per page", map[string][]byte{"1.tif": four},
			[]ImageRef{page("A", "1.tif", 4), page("", "1.tif", 0), page("", "1.tif", 0), page("", "1.tif", 0)}, []string{}},
		{"PDF and TIFF short of the declared count", map[string][]byte{"1.pdf": mediatest.PDF(), "2.tif": syntheticTIFF(binary.LittleEndian, 0)},
			[]ImageRef{page("A", "1.pdf", 5), page("", "2.tif", 0)},
			[]string{mismatch + "row 2 declares 5, has 2."}},
		{"multi-page PDF listed once", map[string][]byte{"1.PDF": twoPDF},
			[]ImageRef{page("A", "1.PDF", 2)}, []string{}},
		{"multi-page PDF listed once per page", map[string][]byte{"1.pdf": twoPDF},
			[]ImageRef{page("A", "1.pdf", 2), page("", "1.pdf", 0)}, []string{}},
		{"multi-page TIFF beside a PDF", map[string][]byte{"1.pdf": twoPDF, "2.tif": four},
			[]ImageRef{page("A", "1.pdf", 9), page("", "2.tif", 0)},
			[]string{mismatch + "row 2 declares 9, has 6.", multipage + "VOL001/2.tif has 4 pages, listed 1" + kept}},
		{"thumbnail and mask are not pages", map[string][]byte{"1.tif": syntheticTIFF(binary.LittleEndian, 0, 1, 4)},
			[]ImageRef{page("A", "1.tif", 1)}, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := validatePackage(t, tc.files, []Record{{DocID: "A", RowOrdinal: 2}}, tc.images)
			assert.Equal(t, tc.want, findings(got))
		})
	}
}

func TestPageMapCountsEachFileOncePerDocument(t *testing.T) {
	t.Parallel()
	twoTIFF := syntheticTIFF(binary.LittleEndian, 0, 0)
	for _, file := range []struct {
		name string
		data []byte
	}{
		{"pages.pdf", mediatest.PDFScanPages(2)},
		{"pages.tif", twoTIFF},
	} {
		for _, tc := range []struct {
			declared, listed int
		}{
			{2, 1}, {2, 2}, {2, 3},
			{3, 1}, {3, 2}, {3, 3},
		} {
			t.Run(fmt.Sprintf("%s/declared%d/listed%d", file.name, tc.declared, tc.listed), func(t *testing.T) {
				rows := []ImageRef{page("A", file.name, tc.declared)}
				for len(rows) < tc.listed {
					rows = append(rows, page("", file.name, 0))
				}
				got := validatePackage(t, map[string][]byte{file.name: file.data}, []Record{{DocID: "A", RowOrdinal: 2}}, rows)
				assert.False(t, Blocking(got))
				var want []string
				if tc.declared == 3 {
					want = append(want, "page_image_count_mismatch")
					require.NotEmpty(t, got)
					assert.Contains(t, got[0].Detail, "declares 3, has 2")
				}
				if file.name == "pages.tif" && tc.listed == 1 {
					want = append(want, "multipage_image")
				}
				assert.ElementsMatch(t, want, diagnosticCodes(got))
			})
		}
	}
	t.Run("same file in two documents", func(t *testing.T) {
		got := validatePackage(t, map[string][]byte{"pages.tif": twoTIFF},
			[]Record{{DocID: "A", RowOrdinal: 2}, {DocID: "B", RowOrdinal: 3}},
			[]ImageRef{page("A", "pages.tif", 2), page("", "pages.tif", 0),
				page("B", "pages.tif", 3), page("", "pages.tif", 0), page("", "pages.tif", 0)})
		require.Len(t, got, 1)
		assert.Contains(t, got[0].Detail, "row 3 declares 3, has 2")
	})
}

func TestIncompletePageCountsLeaveOtherWarningsIntact(t *testing.T) {
	t.Parallel()
	two := syntheticTIFF(binary.LittleEndian, 0, 0)
	for name, data := range map[string][]byte{"broken.pdf": nil, "truncated.tif": two[:len(two)-1]} {
		got := validatePackage(t, map[string][]byte{name: data, "extra.tif": two},
			[]Record{{DocID: "A"}}, []ImageRef{page("A", name, 9), page("", "extra.tif", 0)})
		assert.Equal(t, []string{"multipage_image"}, diagnosticCodes(got), name)
		assert.False(t, Blocking(got))
	}
}

func TestPageMapMismatchAlreadyReportedForDocumentPDF(t *testing.T) {
	t.Parallel()
	for _, role := range []string{"native", "produced_pdf"} {
		record := Record{DocID: "A", Files: []FileRef{{Role: role, Volume: "VOL001", RelPath: "1.pdf"}}}
		got := validatePackage(t, map[string][]byte{"1.pdf": mediatest.PDF()}, []Record{record}, []ImageRef{page("A", "1.pdf", 3)})
		assert.Equal(t, []string{"page_count_mismatch"}, diagnosticCodes(got), role)

		got = validatePackage(t, map[string][]byte{"1.pdf": mediatest.PDF(), "2.tif": syntheticTIFF(binary.LittleEndian, 0)},
			[]Record{record}, []ImageRef{page("A", "1.pdf", 3), page("", "2.tif", 0)})
		assert.Equal(t, []string{"page_count_mismatch", "page_image_count_mismatch"}, diagnosticCodes(got), role)
	}
}

func TestValidateListsFilesNoRecordUses(t *testing.T) {
	const summary = "warning unimported_files: Files that belong to no record and will not be imported "
	many := map[string][]byte{"used.txt": nil}
	for index := range 12 {
		many[fmt.Sprintf("x%02d.txt", index)] = nil
	}
	for _, tc := range []struct {
		name  string
		files map[string][]byte
		want  []string
	}{
		{"load files and system files are expected", map[string][]byte{"used.txt": nil, "DATA.dat": nil,
			".DS_Store": nil, "IMAGES/Thumbs.db": nil, "__MACOSX/a": nil, "desktop.ini": nil}, []string{}},
		{"left-out files are named", map[string][]byte{"used.txt": nil, "NATIVES/b.doc": nil, "a.txt": nil},
			[]string{summary + "(2): VOL001/NATIVES/b.doc; VOL001/a.txt."}},
		{"long lists are bounded", many, []string{summary +
			"(12): VOL001/x00.txt; VOL001/x01.txt; VOL001/x02.txt; VOL001/x03.txt; VOL001/x04.txt; " +
			"VOL001/x05.txt; VOL001/x06.txt; VOL001/x07.txt; VOL001/x08.txt; VOL001/x09.txt; and 2 more."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			records := []Record{{DocID: "A", Files: []FileRef{{Role: "native", Volume: "VOL001", RelPath: "used.txt"}}}}
			assert.Equal(t, tc.want, findings(validatePackage(t, tc.files, records, nil)))
		})
	}
}

func TestValidateRowsWithoutFiles(t *testing.T) {
	file := func(row int) Record {
		return Record{DocID: strconv.Itoa(row), RowOrdinal: row,
			Files: []FileRef{{Role: "native", Volume: "VOL001", RelPath: "used.txt"}}}
	}
	empty := func(row int) Record { return Record{DocID: strconv.Itoa(row), RowOrdinal: row} }
	for _, tc := range []struct {
		name    string
		records []Record
		images  []ImageRef
		want    []string
	}{
		{"withheld rows", []Record{file(2), empty(3), empty(4)}, nil,
			[]string{"warning record_without_files: Rows with no file (2 of 3): rows 3, 4. Their metadata is kept " +
				"without a document, and the import finishes as partial."}},
		{"page images are a row's files", []Record{file(2), empty(3)}, []ImageRef{page("3", "used.txt", 0)}, []string{}},
		{"nothing to import", []Record{empty(2)}, nil,
			[]string{"blocking no_importable_records: No row has a file, so there is nothing to import."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := validatePackage(t, map[string][]byte{"used.txt": nil}, tc.records, tc.images)
			if len(tc.records) == 1 {
				got = got[:min(len(got), 1)] // The unused file is listed too.
			}
			assert.Equal(t, tc.want, findings(got))
		})
	}
}

// bates is a record with a document ID and a first Bates number in the given
// column state: mapped, or an unmapped BEGBATES column.
func bates(row int, id, number string, mapped bool) Record {
	field := Field{Column: "BEGBATES", Raw: number}
	if mapped {
		field.Canonical = "loadfile.label.begin"
	}
	return Record{DocID: id, RowOrdinal: row, Fields: []Field{field},
		Files: []FileRef{{Role: "native", Volume: "VOL001", RelPath: "used.txt"}}}
}

func TestPageMapDocumentNames(t *testing.T) {
	const repeated = "warning duplicate_first_number: These rows have the same first Bates number: rows 2, 3. " +
		"That number cannot tell them apart."
	for _, tc := range []struct {
		name    string
		records []Record
		keys    []string
		owners  []int // records index that each key resolves to
		want    []string
	}{
		{"Bates numbers beside document IDs",
			[]Record{bates(2, "DOC-1", "PX1", true), bates(3, "DOC-2", "PX4", true)},
			[]string{"PX1", "PX4"}, []int{0, 1}, []string{}},
		{"unmapped BEGBATES column",
			[]Record{bates(2, "DOC-1", "PX1", false), bates(3, "DOC-2", "PX4", false)},
			[]string{"PX4"}, []int{1}, []string{}},
		{"a map by Bates number whose values are also other rows' IDs",
			[]Record{bates(2, "1", "3", true), bates(3, "3", "5", true)},
			[]string{"3", "5"}, []int{0, 1}, []string{}},
		{"a map by document ID stays one",
			[]Record{bates(2, "1", "3", true), bates(3, "3", "5", true)},
			[]string{"1", "3"}, []int{0, 1}, []string{}},
		{"swapped numbers that both ways of reading the map explain",
			[]Record{bates(2, "1", "3", true), bates(3, "3", "1", true)},
			[]string{"1", "3"}, []int{-1, -1},
			[]string{"blocking image_identity_ambiguous: page-map document name matches rows 2, 3 of the load file",
				"blocking image_identity_ambiguous: page-map document name matches rows 2, 3 of the load file"}},
		{"a mixed map with a name two rows claim",
			[]Record{bates(2, "1", "3", true), bates(3, "3", "5", true)},
			[]string{"1", "3", "5"}, []int{0, -1, 1},
			[]string{"blocking image_identity_ambiguous: page-map document name matches rows 2, 3 of the load file"}},
		{"a repeated number that the map uses",
			[]Record{bates(2, "DOC-1", "PX1", true), bates(3, "DOC-2", "PX1", true)},
			[]string{"PX1"}, []int{-1},
			[]string{"blocking image_identity_ambiguous: page-map document name matches rows 2, 3 of the load file", repeated}},
		{"a repeated number that nothing uses",
			[]Record{bates(2, "DOC-1", "WITHHELD", true), bates(3, "DOC-2", "WITHHELD", true)},
			nil, nil, []string{repeated}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var images []ImageRef
			for _, key := range tc.keys {
				images = append(images, page(key, "used.txt", 0))
			}
			documents := PageMapDocuments(tc.records, images)
			for index, key := range tc.keys {
				if want := tc.owners[index]; want >= 0 {
					assert.Equal(t, []int{want}, documents[key], key)
				} else {
					assert.Len(t, documents[key], 2, key)
				}
			}
			got := validatePackage(t, map[string][]byte{"used.txt": nil}, tc.records, images)
			assert.Equal(t, tc.want, findings(got), strings.Join(tc.keys, ","))
		})
	}
}
