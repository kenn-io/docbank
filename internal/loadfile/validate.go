package loadfile

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu"
)

type ValidateInput struct {
	Records []Record
	Images  []ImageRef
	Volumes []Volume
	// LoadFiles are the package's own load files, which are not documents.
	LoadFiles []FileRef
	Resolver  *Resolver
	PageCount func(file io.ReadSeeker) (int, error)
}

type imageFile struct{ volume, relPath string }

// Validate hashes each referenced file while validating it. PDF page counts use a
// private snapshot of those same bytes; this does not snapshot the whole package.
func Validate(ctx context.Context, in ValidateInput) ([]FileRef, []Diagnostic, error) {
	if in.Resolver == nil {
		return nil, nil, ErrUnsafeReference
	}
	volumes := make(map[string]Volume, len(in.Volumes))
	for _, volume := range in.Volumes {
		volumes[volume.Name] = volume
	}
	documents := PageMapDocuments(in.Records, in.Images)
	declaredPages := make(map[int]int)
	for _, image := range in.Images {
		if matches := documents[image.ImageKey]; image.DocumentBreak && image.DeclaredPageCount > 0 &&
			len(matches) == 1 && declaredPages[matches[0]] == 0 {
			declaredPages[matches[0]] = image.DeclaredPageCount
		}
	}
	files := make([]FileRef, 0, len(in.Images))
	diagnostics := make([]Diagnostic, 0)
	addDiagnostic := func(diagnostic Diagnostic) error {
		return appendDiagnosticBounded(&diagnostics, diagnostic)
	}
	records := make(map[string]Record, len(in.Records))
	for _, record := range in.Records {
		if err := ctx.Err(); err != nil {
			return files, diagnostics, err
		}
		if record.DocID == "" {
			if err := addDiagnostic(packageDiagnostic("missing_document_id", record, "record has no mapped document id")); err != nil {
				return files, diagnostics, err
			}
		} else if previous, exists := records[record.DocID]; exists {
			if err := addDiagnostic(packageDiagnostic("duplicate_document_id", record, fmt.Sprintf("document id is also used by row %d", previous.RowOrdinal))); err != nil {
				return files, diagnostics, err
			}
		} else {
			records[record.DocID] = record
		}
	}
	pdfPages := make(map[imageFile]int)
	for recordIndex, record := range in.Records {
		if err := ctx.Err(); err != nil {
			return files, diagnostics, err
		}
		if parent := record.Family.ParentDocID; parent != "" {
			if _, exists := records[parent]; !exists {
				if err := addDiagnostic(packageDiagnostic("family_edge_unresolved", record, "parent document id is absent")); err != nil {
					return files, diagnostics, err
				}
			}
		}
		for _, child := range record.Family.AttachmentDocIDs {
			if _, exists := records[child]; !exists {
				if err := addDiagnostic(packageDiagnostic("family_edge_unresolved", record, "attachment document id is absent")); err != nil {
					return files, diagnostics, err
				}
			}
		}
		for fileIndex := range record.Files {
			fileRef := &record.Files[fileIndex]
			if fileRef.Status != "" && fileRef.Status != "available" {
				continue
			}
			volume, exists := volumes[fileRef.Volume]
			var checkPDF func(io.ReadSeeker) error
			var verifiedPageCount int
			var passwordLocked bool
			if in.PageCount != nil && (fileRef.Role == "native" || fileRef.Role == "produced_pdf") && strings.EqualFold(filepath.Ext(fileRef.RelPath), ".pdf") {
				checkPDF = func(file io.ReadSeeker) error {
					actual, countErr := in.PageCount(file)
					if countErr != nil {
						prefix := fileRef.Volume + "/" + fileRef.RelPath + ": "
						d := packageDiagnostic("page_count_unavailable", record, prefix+countErr.Error())
						if fileRef.Role == "native" && errors.Is(countErr, pdfcpu.ErrWrongPassword) {
							passwordLocked = true
							d.Severity = "warning"
							d.Detail = fileRef.PasswordLockedDetail()
						}
						return addDiagnostic(d)
					}
					if len(in.Images) > 0 {
						pdfPages[imageFile{fileRef.Volume, fileRef.RelPath}] = actual
					}
					if declared := declaredPages[recordIndex]; declared > 0 && actual != declared {
						return addDiagnostic(packageDiagnostic("page_count_mismatch", record, fmt.Sprintf("declared %d pages; source has %d", declared, actual)))
					}
					verifiedPageCount = actual
					return nil
				}
			}
			var err error
			if exists {
				*fileRef, err = validatePackageFile(ctx, in.Resolver, volume, *fileRef, checkPDF)
			} else {
				err = ErrUnsafeReference
			}
			if err != nil {
				if !errors.Is(err, ErrUnsafeReference) {
					return files, diagnostics, err
				}
				fileRef.Status = "missing"
				if err := addDiagnostic(packageDiagnostic("file_missing", record, "declared file is absent or unsafe")); err != nil {
					return files, diagnostics, err
				}
			}
			fileRef.VerifiedPageCount = verifiedPageCount
			fileRef.PasswordLocked = passwordLocked
			files = append(files, *fileRef)
		}
	}
	firstImage := len(files)
	var declared int
	for index := range in.Images {
		image := &in.Images[index]
		if err := ctx.Err(); err != nil {
			return files, diagnostics, err
		}
		if index == 0 && !image.DocumentBreak {
			if err := addDiagnostic(Diagnostic{Code: "image_boundary_missing", Severity: diagnosticSeverityBlocking, RowID: image.ImageKey, RowOrdinal: 1, Detail: "first page-map image must start a document"}); err != nil {
				return files, diagnostics, err
			}
		}
		if image.DocumentBreak {
			declared = image.DeclaredPageCount
			problem := Diagnostic{Severity: diagnosticSeverityBlocking, RowID: image.ImageKey, RowOrdinal: index + 1}
			switch matches := documents[image.ImageKey]; {
			case len(matches) == 0:
				problem.Code, problem.Detail = "image_identity_unresolved", "page-map document boundary has no metadata record"
			case len(matches) > 1:
				problem.Code, problem.Detail = "image_identity_ambiguous", "page-map document name matches "+rowList(in.Records, matches)+" of the load file"
			case image.Boundary == "child" && in.Records[matches[0]].Family.ParentDocID == "":
				problem.Code, problem.Detail = "family_edge_unresolved", "child page-map boundary has no metadata parent"
			}
			if problem.Code != "" {
				if err := addDiagnostic(problem); err != nil {
					return files, diagnostics, err
				}
			}
		}
		volume, exists := volumes[image.Volume]
		if first, rest, found := splitVolumePath(image.RelPath); found && first == image.Volume {
			image.RelPath = rest
		}
		ref := FileRef{Role: "page_image", Volume: image.Volume, RelPath: image.RelPath, Declared: image.RelPath}
		// A page map can name a PDF that no document column names. Count it
		// from the same snapshot as its digest, once even if every page lists it.
		var checkPDF func(io.ReadSeeker) error
		key := imageFile{ref.Volume, ref.RelPath}
		if _, counted := pdfPages[key]; !counted && declared > 0 && in.PageCount != nil &&
			strings.EqualFold(filepath.Ext(ref.RelPath), ".pdf") {
			checkPDF = func(file io.ReadSeeker) error {
				pages, err := in.PageCount(file)
				if err != nil {
					pages = 0 // Unknown totals cannot establish a mismatch.
				}
				pdfPages[key] = pages
				return ctx.Err()
			}
		}
		var err error
		if exists {
			ref, err = validatePackageFile(ctx, in.Resolver, volume, ref, checkPDF)
		} else {
			err = ErrUnsafeReference
		}
		if err != nil {
			if !errors.Is(err, ErrUnsafeReference) {
				return files, diagnostics, err
			}
			ref.Status = "missing"
			if err := addDiagnostic(Diagnostic{Code: "image_missing", Severity: diagnosticSeverityBlocking, RowID: image.ImageKey, RowOrdinal: index + 1, Detail: "declared image is absent or unsafe"}); err != nil {
				return files, diagnostics, err
			}
		}
		files = append(files, ref)
	}
	if err := warnPageImages(ctx, in, volumes, files[firstImage:], documents, pdfPages, addDiagnostic); err != nil {
		return files, diagnostics, err
	}
	if err := checkRecordsWithoutFiles(in.Records, documents, Blocking(diagnostics), addDiagnostic); err != nil {
		return files, diagnostics, err
	}
	if err := warnRepeatedNumbers(in.Records, addDiagnostic); err != nil {
		return files, diagnostics, err
	}
	if err := warnUnimportedFiles(ctx, in, volumes, files, addDiagnostic); err != nil {
		return files, diagnostics, err
	}
	for _, diagnostic := range familyCycleDiagnostics(in.Records) {
		if err := addDiagnostic(diagnostic); err != nil {
			return files, diagnostics, err
		}
	}
	return files, diagnostics, nil
}

// warnUnimportedFiles lists the files that no record uses, and the columns
// that name one of them.
func warnUnimportedFiles(ctx context.Context, in ValidateInput, volumes map[string]Volume, files []FileRef, addDiagnostic func(Diagnostic) error) error {
	unused := make(map[string]bool)
	for name, info := range in.Resolver.inventory {
		if info.Mode().IsRegular() {
			unused[name] = true
		}
	}
	for _, file := range slices.Concat(files, in.LoadFiles) {
		if name, err := in.Resolver.nameFor(volumes[file.Volume], file.RelPath); err == nil && file.Status == "available" {
			delete(unused, name)
		}
	}
	unimported := make(map[string]bool, len(unused))
	names := make([]string, 0, len(unused))
	for name := range unused {
		unimported[strings.ToLower(name)] = true
		if !systemFile(name) {
			names = append(names, name)
		}
	}
	if len(names) > 0 {
		slices.Sort(names)
		var listed examples
		for _, name := range names {
			listed.addf("%s", name)
		}
		if err := addDiagnostic(Diagnostic{Code: "unimported_files", Severity: "warning", Detail: fmt.Sprintf(
			"Files that belong to no record and will not be imported (%d): %s.", listed.total, listed.String())}); err != nil {
			return err
		}
	}
	type sourceColumn struct {
		file    string
		ordinal int
	}
	warned := make(map[sourceColumn]bool)
	roots := make(map[string]string, len(volumes))
	for name, volume := range volumes {
		root := strings.ReplaceAll(in.Resolver.volumeRoot(volume), `\`, "/")
		roots[strings.ToLower(name)] = strings.ToLower(root) + "/"
	}
	for _, record := range in.Records {
		if err := ctx.Err(); err != nil {
			return err
		}
		for _, field := range record.Fields {
			key := sourceColumn{record.LoadFile, field.Ordinal}
			if field.Canonical != "" || field.Raw == "" || warned[key] {
				continue
			}
			if !matchesUnimportedFile(field.Raw, roots, unimported) {
				continue
			}
			d := packageDiagnostic("unmapped_file", record, fmt.Sprintf("Column %q refers to a file Docbank won't import. If you used a --map file, map the column there. Otherwise, rename it in the load file to NATIVELINK for original documents or TEXTLINK for extracted text.", field.Column))
			d.Column, d.Severity = field.Column, "warning"
			if err := addDiagnostic(d); err != nil {
				return err
			}
			warned[key] = true
		}
	}
	return nil
}

// systemFile reports the hidden files that operating systems and archive tools
// add on their own.
func systemFile(name string) bool {
	parts := strings.Split(strings.ToLower(name), "/")
	base := parts[len(parts)-1]
	return base == "thumbs.db" || base == "desktop.ini" || slices.ContainsFunc(parts, func(part string) bool {
		return strings.HasPrefix(part, ".") || part == "__macosx"
	})
}

func matchesUnimportedFile(raw string, roots map[string]string, unimported map[string]bool) bool {
	path := strings.TrimLeft(slashPath(strings.ToLower(raw)), "/")
	first, rest, found := strings.Cut(path, "/")
	if root, known := roots[first]; found && known {
		return unimported[root+rest]
	}
	for _, root := range roots {
		if unimported[root+path] {
			return true
		}
	}
	return false
}

// PasswordLockedDetail identifies the locked PDF in preflight warnings and import gaps.
func (f FileRef) PasswordLockedDetail() string {
	return f.Volume + "/" + f.RelPath + ": PDF is password-locked"
}

func packageDiagnostic(code string, record Record, detail string) Diagnostic {
	return Diagnostic{Code: code, Severity: diagnosticSeverityBlocking, LoadFile: record.LoadFile, RowID: record.RowID, RowOrdinal: record.RowOrdinal, Detail: detail}
}

func familyCycleDiagnostics(records []Record) []Diagnostic {
	parents := make(map[string][]string, len(records))
	byID := make(map[string]Record, len(records))
	for _, record := range records {
		if record.DocID != "" {
			byID[record.DocID] = record
			if record.Family.ParentDocID != "" {
				parents[record.DocID] = append(parents[record.DocID], record.Family.ParentDocID)
			}
			for _, child := range record.Family.AttachmentDocIDs {
				parents[child] = append(parents[child], record.DocID)
			}
		}
	}
	for id := range parents {
		slices.Sort(parents[id])
	}
	state := make(map[string]uint8, len(parents))
	stack := make([]string, 0, len(parents))
	stackIndex := make(map[string]int, len(parents))
	cycleMembers := make(map[string]bool)
	var visit func(string)
	visit = func(id string) {
		state[id] = 1
		stackIndex[id] = len(stack)
		stack = append(stack, id)
		for _, next := range parents[id] {
			switch state[next] {
			case 0:
				visit(next)
			case 1:
				for _, member := range stack[stackIndex[next]:] {
					cycleMembers[member] = true
				}
			}
		}
		stack = stack[:len(stack)-1]
		delete(stackIndex, id)
		state[id] = 2
	}
	ids := make([]string, 0, len(parents))
	for id := range parents {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		if state[id] == 0 {
			visit(id)
		}
	}
	cycleIDs := make([]string, 0, len(cycleMembers))
	for id := range cycleMembers {
		cycleIDs = append(cycleIDs, id)
	}
	slices.Sort(cycleIDs)
	result := make([]Diagnostic, 0, len(cycleIDs))
	for _, id := range cycleIDs {
		result = append(result, packageDiagnostic("family_cycle", byID[id], "family relationship contains a cycle"))
	}
	return result
}

func Blocking(diagnostics []Diagnostic) bool {
	for _, diagnostic := range diagnostics {
		if diagnostic.Severity == diagnosticSeverityBlocking {
			return true
		}
	}
	return false
}
