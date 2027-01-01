package loadfile

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pdfapi "github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/canonical"
)

func TestValidatePDFPageCountFailures(t *testing.T) {
	locked, err := mediatest.EncryptedPDF(t.Context(), "open", "owner", 256)
	require.NoError(t, err)
	configuration, err := pdfapi.LoadConfiguration(pdfapi.ConfigurationOptions{Mode: pdfapi.ConfigurationModeStateless})
	require.NoError(t, err)

	for _, tc := range []struct {
		name     string
		role     string
		data     []byte
		severity string
	}{
		{"locked produced PDF", "produced_pdf", locked, diagnosticSeverityBlocking},
		{"corrupt native PDF", "native", []byte("not a PDF"), diagnosticSeverityBlocking},
		{"locked native PDF", "native", locked, "warning"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(root, "VOL001"), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(root, "VOL001", "DOC-A.pdf"), tc.data, 0o600))
			resolver := mustResolver(t, root)
			t.Cleanup(func() { require.NoError(t, resolver.Close()) })
			_, diagnostics, err := Validate(t.Context(), ValidateInput{
				Resolver: resolver, Volumes: []Volume{{Name: "VOL001", DeclaredRoot: "VOL001"}},
				Records: []Record{{DocID: "DOC-A", Files: []FileRef{{Role: tc.role, Volume: "VOL001", RelPath: "DOC-A.pdf"}}}},
				PageCount: func(file io.ReadSeeker) (int, error) {
					return pdfapi.PageCount(t.Context(), file, configuration)
				},
			})
			require.NoError(t, err)
			require.Len(t, diagnostics, 1)
			assert.Equal(t, "page_count_unavailable", diagnostics[0].Code)
			assert.Contains(t, diagnostics[0].Detail, "VOL001/DOC-A.pdf")
			assert.Equal(t, tc.severity, diagnostics[0].Severity)
			assert.Equal(t, tc.severity == diagnosticSeverityBlocking, Blocking(diagnostics))
		})
	}
}

func TestValidateCountsCapturedPDFWhenSourceChanges(t *testing.T) {
	configuration, err := pdfapi.LoadConfiguration(pdfapi.ConfigurationOptions{Mode: pdfapi.ConfigurationModeStateless})
	require.NoError(t, err)
	for _, change := range []string{"overwrite", "remove"} {
		t.Run(change, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(root, "VOL001"), 0o700))
			original, err := os.ReadFile("../../document/testdata/scanassessment/blank.pdf")
			require.NoError(t, err)
			path := filepath.Join(root, "VOL001", "source.pdf")
			require.NoError(t, os.WriteFile(path, original, 0o600))
			resolver, err := NewResolver(t.Context(), root, nil)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, resolver.Close()) })
			snapshotDir := t.TempDir()
			for _, variable := range []string{"TMPDIR", "TMP", "TEMP"} {
				t.Setenv(variable, snapshotDir)
			}
			files, diagnostics, err := Validate(t.Context(), ValidateInput{
				Resolver: resolver, Volumes: []Volume{{Name: "VOL001", DeclaredRoot: "VOL001"}},
				Records: []Record{{DocID: "DOC-A", Files: []FileRef{{Role: "native", Volume: "VOL001", RelPath: "source.pdf"}}}},
				PageCount: func(file io.ReadSeeker) (int, error) {
					if change == "overwrite" {
						require.NoError(t, os.WriteFile(path, bytes.Repeat([]byte("x"), len(original)), 0o600))
					} else {
						require.NoError(t, os.Remove(path))
					}
					pages, countErr := pdfapi.PageCount(t.Context(), file, configuration)
					require.NoError(t, countErr)
					assert.Equal(t, 1, pages)
					return pages, nil
				},
			})
			require.NoError(t, err)
			assert.Empty(t, diagnostics)
			require.Len(t, files, 1)
			assert.Equal(t, fmt.Sprintf("%x", sha256.Sum256(original)), files[0].SHA256)
			assert.Equal(t, int64(len(original)), files[0].Size)
			remaining, err := os.ReadDir(snapshotDir)
			require.NoError(t, err)
			assert.Empty(t, remaining, "PDF snapshots must be removed after validation")
		})
	}
}

func TestValidateCancelsPDFSnapshotReadsAndCleansUp(t *testing.T) {
	input := abPackageWithFaults(t)
	snapshotDir := t.TempDir()
	for _, variable := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(variable, snapshotDir)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	input.PageCount = func(file io.ReadSeeker) (int, error) {
		cancel()
		_, err := file.Read(make([]byte, 1))
		require.ErrorIs(t, err, context.Canceled)
		_, err = file.Seek(0, io.SeekStart)
		require.ErrorIs(t, err, context.Canceled)
		return 0, err
	}
	_, _, err := Validate(ctx, input)
	require.ErrorIs(t, err, context.Canceled)
	remaining, err := os.ReadDir(snapshotDir)
	require.NoError(t, err)
	assert.Empty(t, remaining, "canceled PDF validation must remove its snapshot")
}

func TestPreflightRefusesEveryHostileReference(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "VOL001"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "VOL001", "a.pdf"), []byte("%PDF-1.7\n"), 0o600))
	resolver, err := NewResolver(t.Context(), root, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, resolver.Close()) })
	volume := Volume{Name: "VOL001", DeclaredRoot: "VOL001", Ordinal: 1}
	for name, relPath := range map[string]string{
		"traversal": "../../etc/passwd",
		"absolute":  "/etc/passwd",
		"url":       "https://example.test/a.pdf",
		"casefold":  "A.PDF",
		"reserved":  "AUX.txt",
		"ads":       "a.pdf:secret",
	} {
		_, err = resolver.Open(volume, relPath)
		require.ErrorIs(t, err, ErrUnsafeReference, name)
	}
	for _, declared := range []string{`\\VOL001\a.pdf`, "//VOL001/a.pdf", "/../VOL001/a.pdf", "/VOL001/../a.pdf", "/C:/a.pdf", ".//a.pdf"} {
		records := []Record{{Files: []FileRef{{RelPath: declared}}}}
		NormalizeFileReferences(records, []Volume{volume})
		_, err = resolver.Open(volume, records[0].Files[0].RelPath)
		require.ErrorIs(t, err, ErrUnsafeReference, declared)
	}
	// A page map may start a path with ".\"; no other dot segment gets through.
	for declared, safe := range map[string]bool{
		`.\a.pdf`: true, `./.\a.pdf`: true,
		`.\..\VOL001\a.pdf`: false, `.//a.pdf`: false, `./C:\a.pdf`: false, `VOL001\.\a.pdf`: false, `.`: false,
	} {
		images, _, err := ParseOPT(strings.NewReader("A,VOL001,"+declared+",Y,,,1\n"), mustProfile(t, "opt-standard-v1"))
		require.NoError(t, err)
		require.Len(t, images, 1)
		file, err := resolver.Open(volume, images[0].RelPath)
		if !safe {
			require.ErrorIs(t, err, ErrUnsafeReference, declared)
			continue
		}
		require.NoError(t, err, declared)
		require.NoError(t, file.Close())
	}
	_, err = resolver.Open(Volume{Name: "VOL999"}, "a.pdf")
	require.ErrorIs(t, err, ErrUnsafeReference)
	resolved, err := resolver.Open(volume, "a.pdf")
	require.NoError(t, err)
	require.NoError(t, resolved.Close())
	digest, err := resolver.RootDigest()
	require.NoError(t, err)
	assert.True(t, canonical.IsSHA256Hex(digest))
	assert.NotContains(t, digest, root)
}

func TestValidateReportsBrokenFamilyDuplicateIDAndPageMismatch(t *testing.T) {
	_, diagnostics, err := Validate(t.Context(), abPackageWithFaults(t))
	require.NoError(t, err)
	codes := diagnosticCodes(diagnostics)
	assert.Contains(t, codes, "family_edge_unresolved")
	assert.Contains(t, codes, "duplicate_document_id")
	assert.Contains(t, codes, "page_count_mismatch")
	assert.Contains(t, codes, "image_missing")
	assert.True(t, Blocking(diagnostics))
}

func TestValidateRejectsSourceGrowth(t *testing.T) {
	for _, role := range []string{"native", "page_image"} {
		t.Run(role, func(t *testing.T) {
			root := syntheticRoot(t)
			resolver, err := NewResolver(t.Context(), root, nil)
			require.NoError(t, err)
			defer func() { require.NoError(t, resolver.Close()) }()
			require.NoError(t, os.Truncate(filepath.Join(root, "VOL001", "NATIVES", "DOC-A.pdf"), 1024))
			input := ValidateInput{Resolver: resolver, Volumes: []Volume{{Name: "VOL001", DeclaredRoot: "VOL001"}}}
			if role == "native" {
				input.Records = []Record{{DocID: "DOC-A", Files: []FileRef{{Role: role, Volume: "VOL001", RelPath: "NATIVES/DOC-A.pdf", Status: "available"}}}}
			} else {
				input.Images = []ImageRef{{Volume: "VOL001", RelPath: "NATIVES/DOC-A.pdf"}}
			}
			_, _, err = Validate(t.Context(), input)
			require.ErrorIs(t, err, ErrMalformedInput)
		})
	}
}

func TestValidateVendorFileColumns(t *testing.T) {
	resolver := mustResolver(t, syntheticRoot(t))
	t.Cleanup(func() { require.NoError(t, resolver.Close()) })
	volumes := []Volume{{Name: "VOL001", DeclaredRoot: "VOL001"}}
	mappedRecords := func(t *testing.T, fields ...Field) []Record {
		t.Helper()
		records := []Record{{Fields: fields}}
		_, err := ApplyMapping(records, Mapping{}, Profile{}, func(int64) error { return nil })
		require.NoError(t, err)
		NormalizeFileReferences(records, volumes)
		return records
	}

	t.Run("vendor columns", func(t *testing.T) {
		records := mappedRecords(t,
			Field{Column: "BEGBATES", Raw: "DOC-A"},
			Field{Column: "NATIVELINK", Ordinal: 1, Raw: `NATIVES\DOC-A.pdf`},
			Field{Column: "TEXTLINK", Ordinal: 2, Raw: "VOL001/TEXT/DOC-A.txt"},
			Field{Column: "OTHER", Ordinal: 3, Raw: `.\vol001\text\doc-b.TXT`},
			Field{Column: "NOTES", Ordinal: 4, Raw: "absent.txt"},
			Field{Column: "FOLDER", Ordinal: 5, Raw: "VOL001/NATIVES"},
			Field{Column: "FILEPATH", Ordinal: 6, Raw: "VOL001/NATIVES/DOC-A.pdf"},
			Field{Column: "IMAGEPATH", Ordinal: 7, Raw: "IMAGES/001/DOC-A-1.tif"},
		)
		images := []ImageRef{{ImageKey: "DOC-A", DocumentBreak: true, Volume: "VOL001", RelPath: "IMAGES/001/DOC-A-1.tif"}}
		files, diagnostics, err := Validate(t.Context(), ValidateInput{Resolver: resolver, Volumes: volumes, Records: records, Images: images})
		require.NoError(t, err)
		require.Len(t, files, 3)
		assert.Equal(t, "native", files[0].Role)
		assert.Equal(t, "supplied_text", files[1].Role)
		diagnostics = rowDiagnostics(diagnostics)
		require.Len(t, diagnostics, 1)
		assert.Equal(t, "OTHER", diagnostics[0].Column)
		assert.Equal(t, "warning", diagnostics[0].Severity)
	})

	t.Run("package root references", func(t *testing.T) {
		records := mappedRecords(t,
			Field{Column: "DOCID", Raw: "DOC-A"},
			Field{Column: "NATIVE", Ordinal: 1, Raw: `\VOL001\NATIVES\DOC-A.pdf`},
			Field{Column: "NATIVELINK", Ordinal: 2, Raw: "/VOL001/NATIVES/DOC-A.pdf"},
			Field{Column: "TEXTLINK", Ordinal: 3, Raw: "/VOL001/TEXT/DOC-A.txt"},
		)
		files, diagnostics, err := Validate(t.Context(), ValidateInput{Resolver: resolver, Volumes: volumes, Records: records})
		require.NoError(t, err)
		require.Empty(t, rowDiagnostics(diagnostics))
		require.Len(t, files, 2)
		assert.Equal(t, `\VOL001\NATIVES\DOC-A.pdf`, files[0].Declared)
		assert.Equal(t, "NATIVES/DOC-A.pdf", files[0].RelPath)
		assert.Equal(t, "TEXT/DOC-A.txt", files[1].RelPath)

		opt, diagnostics, err := ParseOPT(strings.NewReader("DOC-A,VOL001,/VOL001/IMAGES/001/DOC-A-1.tif,Y,,,1\n"), mustReadProfile(t, "opt-standard-v1"))
		require.NoError(t, err)
		require.Empty(t, diagnostics)
		var lfp []ImageRef
		require.NoError(t, ScanLFP(t.Context(), strings.NewReader("IM,DOC-A,D,0,@VOL001;\\VOL001\\IMAGES\\001;DOC-A-1.tif;2,0\n"), mustReadProfile(t, "lfp-ipro-v1"), func(image ImageRef) error {
			lfp = append(lfp, image)
			return nil
		}))
		for format, images := range map[string][]ImageRef{"OPT": opt, "LFP": lfp} {
			files, diagnostics, err := Validate(t.Context(), ValidateInput{Resolver: resolver, Volumes: volumes, Records: records, Images: images})
			require.NoError(t, err, format)
			require.Empty(t, rowDiagnostics(diagnostics), format)
			require.Len(t, files, 3, format)
			assert.Equal(t, "IMAGES/001/DOC-A-1.tif", files[2].RelPath, format)
		}
	})
}

func TestValidateRootedPathsWithColonInVolumeName(t *testing.T) {
	resolver := mustResolver(t, syntheticRoot(t))
	t.Cleanup(func() { require.NoError(t, resolver.Close()) })
	volumes := []Volume{{Name: "Case:1", DeclaredRoot: "VOL001"}}
	records := []Record{{DocID: "DOC-A", Files: []FileRef{{Role: "native", RelPath: `\Case:1\NATIVES\DOC-A.pdf`}}}}
	NormalizeFileReferences(records, volumes)
	images := []ImageRef{{ImageKey: "DOC-A", Volume: "Case:1", DocumentBreak: true, RelPath: "/Case:1/IMAGES/001/DOC-A-1.tif"}}
	files, diagnostics, err := Validate(t.Context(), ValidateInput{Resolver: resolver, Volumes: volumes, Records: records, Images: images})
	require.NoError(t, err)
	require.Empty(t, rowDiagnostics(diagnostics))
	require.Len(t, files, 2)
}

func TestValidateRejectsRootedPathsWithInvalidPrefix(t *testing.T) {
	resolver := mustResolver(t, syntheticRoot(t))
	t.Cleanup(func() { require.NoError(t, resolver.Close()) })
	for prefix, volume := range map[string]string{"/": "VOL001", "//VOL001/": "VOL001"} {
		volumes := []Volume{{Name: volume, DeclaredRoot: "VOL001"}}
		records := []Record{{DocID: "DOC-A", Files: []FileRef{{Role: "native", RelPath: prefix + "NATIVES/DOC-A.pdf"}}}}
		NormalizeFileReferences(records, volumes)
		images := []ImageRef{{ImageKey: "DOC-A", Volume: volume, DocumentBreak: true, RelPath: prefix + "IMAGES/001/DOC-A-1.tif"}}
		_, diagnostics, err := Validate(t.Context(), ValidateInput{Resolver: resolver, Volumes: volumes, Records: records, Images: images})
		require.NoError(t, err)
		assert.Equal(t, []string{"file_missing", "image_missing"}, diagnosticCodes(rowDiagnostics(diagnostics)), prefix)
	}
}

func TestValidateHashesFilesAndRejectsCancellation(t *testing.T) {
	root := syntheticRoot(t)
	resolver, err := NewResolver(t.Context(), root, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, resolver.Close()) })
	input := ValidateInput{
		Resolver: resolver, Volumes: []Volume{{Name: "VOL001", DeclaredRoot: "VOL001"}},
		Records: []Record{{DocID: "DOC-A", Files: []FileRef{{Role: "text", Volume: "VOL001", RelPath: "TEXT/DOC-A.txt", Declared: `TEXT\DOC-A.txt`}}}},
	}
	files, diagnostics, err := Validate(t.Context(), input)
	require.NoError(t, err)
	require.Empty(t, rowDiagnostics(diagnostics))
	require.Len(t, files, 1)
	assert.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte("synthetic text A"))), files[0].SHA256)
	assert.Equal(t, int64(len("synthetic text A")), files[0].Size)
	assert.Equal(t, `TEXT\DOC-A.txt`, files[0].Declared)
	assert.Equal(t, files[0], input.Records[0].Files[0])
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err = Validate(ctx, input)
	require.ErrorIs(t, err, context.Canceled)
}

func TestValidateRejectsUnsafeImageVolumePrefixes(t *testing.T) {
	root := syntheticRoot(t)
	for _, volume := range []string{"../VOL001", ".", ".."} {
		resolver, err := NewResolver(t.Context(), root, map[string]string{volume: "VOL001"})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, resolver.Close()) })
		_, diagnostics, err := Validate(t.Context(), ValidateInput{
			Resolver: resolver,
			Volumes:  []Volume{{Name: volume, DeclaredRoot: volume}},
			Records:  []Record{{DocID: "DOC-A", RowID: "row-a"}},
			Images:   []ImageRef{{ImageKey: "DOC-A", Volume: volume, RelPath: volume + "/IMAGES/001/DOC-A-1.tif", DocumentBreak: true}},
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"image_missing"}, diagnosticCodes(rowDiagnostics(diagnostics)), volume)
	}
}

func TestValidateBlocksReferencesRemovedBeforeCapture(t *testing.T) {
	root := syntheticRoot(t)
	resolver, err := NewResolver(t.Context(), root, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, resolver.Close()) })
	input := ValidateInput{
		Resolver: resolver, Volumes: []Volume{{Name: "VOL001", DeclaredRoot: "VOL001"}},
		Records: []Record{{DocID: "DOC-A", RowID: "row-a", RowOrdinal: 2, Files: []FileRef{
			{Role: "native", Volume: "VOL001", RelPath: "NATIVES/DOC-A.pdf"},
			{Role: "text", Volume: "VOL001", RelPath: "TEXT/DOC-A.txt"},
		}}},
		Images: []ImageRef{{ImageKey: "DOC-A", Volume: "VOL001", RelPath: "IMAGES/001/DOC-A-1.tif", DocumentBreak: true}},
		PageCount: func(io.ReadSeeker) (int, error) {
			require.NoError(t, os.Remove(filepath.Join(root, "VOL001", "TEXT", "DOC-A.txt")))
			require.NoError(t, os.Remove(filepath.Join(root, "VOL001", "IMAGES", "001", "DOC-A-1.tif")))
			return 1, nil
		},
	}
	files, diagnostics, err := Validate(t.Context(), input)
	require.NoError(t, err)
	require.Len(t, files, 3)
	assert.Equal(t, "missing", files[1].Status)
	assert.Equal(t, "missing", files[2].Status)
	assert.Equal(t, files[1], input.Records[0].Files[1])
	diagnostics = rowDiagnostics(diagnostics)
	require.Len(t, diagnostics, 2)
	assert.True(t, Blocking(diagnostics))
	assert.Equal(t, []string{"file_missing", "image_missing"}, diagnosticCodes(diagnostics))
	assert.Equal(t, "row-a", diagnostics[0].RowID)
	assert.Equal(t, "DOC-A", diagnostics[1].RowID)
}

func TestAuthorizedVolumeRootRemappingIsExplicit(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "DELIVERY", "VOL001"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "DELIVERY", "VOL001", "a.pdf"), []byte("%PDF-1.7\n"), 0o600))
	volume := Volume{Name: "VOL001", DeclaredRoot: "VOL001", Ordinal: 1}

	plain, err := NewResolver(t.Context(), root, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plain.Close()) })
	_, err = plain.Open(volume, "a.pdf")
	require.ErrorIs(t, err, ErrUnsafeReference)

	remapped, err := NewResolver(t.Context(), root, map[string]string{"VOL001": "DELIVERY/VOL001"})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, remapped.Close()) })
	resolved, err := remapped.Open(volume, "a.pdf")
	require.NoError(t, err)
	require.NoError(t, resolved.Close())

	_, err = NewResolver(t.Context(), root, map[string]string{"VOL001": "../elsewhere"})
	require.ErrorIs(t, err, ErrUnsafeReference)

	unused, err := NewResolver(t.Context(), root, map[string]string{"VOL001": "DELIVERY/VOL001"})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, unused.Close()) })
	_, err = unused.Open(volume, "missing.pdf")
	require.ErrorIs(t, err, ErrUnsafeReference)
}

func TestValidateReconcilesImageIdentityChildBoundariesAndFamilyCycles(t *testing.T) {
	root := syntheticRoot(t)
	resolver, err := NewResolver(t.Context(), root, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, resolver.Close()) })
	_, diagnostics, err := Validate(t.Context(), ValidateInput{
		Records: []Record{
			{RowID: "row-a", DocID: "DOC-A", Family: Family{ParentDocID: "DOC-B"}},
			{RowID: "row-b", DocID: "DOC-B", Family: Family{AttachmentDocIDs: []string{"DOC-A"}, ParentDocID: "DOC-A"}},
			{RowID: "row-c", DocID: "DOC-C"},
		},
		Images: []ImageRef{
			{ImageKey: "DOC-C", Volume: "VOL001", RelPath: "IMAGES/001/DOC-A-1.tif", DocumentBreak: true, Boundary: "child", PageOrdinal: 1},
			{ImageKey: "DOC-UNKNOWN", Volume: "VOL001", RelPath: "IMAGES/001/DOC-B-1.tif", DocumentBreak: true, Boundary: "document", PageOrdinal: 1},
		},
		Volumes:  []Volume{{Name: "VOL001", DeclaredRoot: "VOL001", Ordinal: 1}},
		Resolver: resolver,
	})
	require.NoError(t, err)
	codes := diagnosticCodes(diagnostics)
	assert.Contains(t, codes, "image_identity_unresolved")
	assert.Contains(t, codes, "family_edge_unresolved")
	assert.Contains(t, codes, "family_cycle")
}

func TestValidateRejectsPageMapWhenEveryDocumentIdentityIsUnknown(t *testing.T) {
	root := syntheticRoot(t)
	resolver, err := NewResolver(t.Context(), root, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, resolver.Close()) })
	_, diagnostics, err := Validate(t.Context(), ValidateInput{
		Records:  []Record{{RowID: "row-a", DocID: "DOC-A"}},
		Images:   []ImageRef{{ImageKey: "UNKNOWN", Volume: "VOL001", RelPath: "IMAGES/001/DOC-A-1.tif", DocumentBreak: true, Boundary: "child", PageOrdinal: 1}},
		Volumes:  []Volume{{Name: "VOL001", DeclaredRoot: "VOL001", Ordinal: 1}},
		Resolver: resolver,
	})
	require.NoError(t, err)
	assert.Contains(t, diagnosticCodes(diagnostics), "image_identity_unresolved")
}

func TestFamilyCycleDiagnosticsAreDeterministicAndNameOnlyCycleMembers(t *testing.T) {
	records := []Record{
		{RowID: "row-d", DocID: "D", Family: Family{ParentDocID: "A"}},
		{RowID: "row-b", DocID: "B", Family: Family{ParentDocID: "A"}},
		{RowID: "row-a", DocID: "A", Family: Family{ParentDocID: "B"}},
	}
	first := familyCycleDiagnostics(records)
	second := familyCycleDiagnostics(records)
	require.Equal(t, first, second)
	require.Len(t, first, 2)
	assert.Equal(t, []string{"row-a", "row-b"}, []string{first[0].RowID, first[1].RowID})
}

func TestValidateUnmappedFilePaths(t *testing.T) {
	resolver, err := NewResolver(t.Context(), syntheticRoot(t), nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, resolver.Close()) })
	for _, raw := range []string{`TEXT\DOC-B.txt`, `\VOL001\TEXT\DOC-B.txt`, "/VOL001/TEXT/DOC-B.txt"} {
		t.Run(raw, func(t *testing.T) {
			_, diagnostics, err := Validate(t.Context(), ValidateInput{
				Resolver: resolver,
				Volumes:  []Volume{{Name: "VOL002", DeclaredRoot: "VOL002"}, {Name: "VOL001", DeclaredRoot: "VOL001"}},
				Records:  []Record{{DocID: "A", Fields: []Field{{Column: "OTHER", Raw: raw}}}},
			})
			require.NoError(t, err)
			diagnostics = rowDiagnostics(diagnostics)
			require.Len(t, diagnostics, 1)
			assert.Equal(t, "unmapped_file", diagnostics[0].Code)
		})
	}
}

func TestValidateExplicitMappingWarning(t *testing.T) {
	resolver, err := NewResolver(t.Context(), syntheticRoot(t), nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, resolver.Close()) })
	records := []Record{{Fields: []Field{{Column: "ID", Raw: "A"}, {Column: "OTHER", Ordinal: 1, Raw: "TEXT/DOC-B.txt"}}}}
	_, err = ApplyMapping(records, Mapping{Columns: []MappingColumn{{SourceOrdinal: new(0), Canonical: new("loadfile.document.id")}}}, Profile{}, func(int64) error { return nil })
	require.NoError(t, err)
	_, diagnostics, err := Validate(t.Context(), ValidateInput{Resolver: resolver, Volumes: []Volume{{Name: "VOL001", DeclaredRoot: "VOL001"}}, Records: records})
	require.NoError(t, err)
	diagnostics = rowDiagnostics(diagnostics)
	require.NotEmpty(t, diagnostics)
	assert.Contains(t, diagnostics[0].Detail, "--map")
	assert.Contains(t, diagnostics[0].Detail, "NATIVELINK")
	assert.Contains(t, diagnostics[0].Detail, "TEXTLINK")
	assert.NotContains(t, diagnostics[0].Detail, "rename the column")
}
