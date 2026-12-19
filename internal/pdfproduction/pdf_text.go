package pdfproduction

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/jpeg"
	"math"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/klippa-app/go-pdfium"
	"github.com/klippa-app/go-pdfium/enums"
	"github.com/klippa-app/go-pdfium/references"
	"github.com/klippa-app/go-pdfium/requests"
)

// PDFTextPolicy binds extraction behavior to the pinned engine and resource policy.
const PDFTextPolicy = "pdftext/v1:count-before-get;native-zero-omissions;empty-text-omissions;remove-U+FFFE-and-controls-except-LF-CR-tab;literal-markdown;per-page-lease;memory=512MiB;execution=60s;rss=1GiB;text-only-admission;" + wasmSHA256

// PDFTextPage contains the native character count before any text normalization.
type PDFTextPage struct {
	Pages      int
	Characters int
	Text       string
}

// ReadPDFTextPage opens verified bytes in a fresh bounded runtime. Waiting for
// another job's lease uses the caller's context; execution gets the page deadline.
func ReadPDFTextPage(ctx context.Context, data []byte, index int, maxPages int64, maxBytes int) (result PDFTextPage, resultErr error) {
	e, err := newPDFium(QualifiedRecipe(), readProcessRSS)
	if err != nil {
		return result, err
	}
	defer func() { resultErr = errors.Join(resultErr, e.Close()) }()
	e.session, err = wasmBacking.acquire(ctx, uint64(e.recipe.WASMMemoryBytes)) //nolint:gosec // Qualified recipe has a positive, bounded memory limit.
	if err != nil {
		return result, err
	}
	err = e.withInstanceContext(ctx, func(_ context.Context, instance pdfium.Pdfium) error {
		doc, pages, err := openPDF(instance, data, maxPages)
		if err != nil {
			return err
		}
		if index < 0 || index >= pages {
			return errors.New("PDF text page limit exceeded")
		}
		result, err = pageText(instance, doc, index, maxBytes)
		result.Pages = pages
		return err
	})
	return result, err
}

func normalizePDFText(text string) string {
	return strings.Map(func(r rune) rune {
		if r == '\ufffe' || (unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t') {
			return -1
		}
		return r
	}, text)
}

// RenderPDFPage renders any page in a bounded PDFium session.
func RenderPDFPage(ctx context.Context, data []byte, index int, maxPages int64, maxEdge int) (jpegData []byte, resultErr error) {
	e, err := newPDFium(QualifiedRecipe(), readProcessRSS)
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, e.Close()) }()
	e.session, err = wasmBacking.acquire(ctx, uint64(e.recipe.WASMMemoryBytes)) //nolint:gosec // The qualified recipe has a bounded positive limit.
	if err != nil {
		return nil, err
	}
	err = e.withInstanceContext(ctx, func(_ context.Context, instance pdfium.Pdfium) error {
		doc, pages, err := openPDF(instance, data, maxPages)
		if err != nil {
			return err
		}
		if index < 0 || index >= pages {
			return errors.New("PDF page limit exceeded")
		}
		page := requests.Page{ByIndex: &requests.PageByIndex{Document: doc, Index: index}}
		size, err := instance.GetPageSize(&requests.GetPageSize{Page: page})
		if err != nil {
			return fmt.Errorf("read PDF page dimensions: %w", err)
		}
		scale := float64(maxEdge) / math.Max(size.Width, size.Height)
		w, h := max(1, int(math.Round(size.Width*scale))), max(1, int(math.Round(size.Height*scale)))
		rendered, err := instance.RenderPageInPixels(&requests.RenderPageInPixels{Page: page, Width: w, Height: h, RenderForm: true})
		if err != nil {
			return fmt.Errorf("render PDF page: %w", err)
		}
		defer rendered.Cleanup()
		var output bytes.Buffer
		if err := jpeg.Encode(&output, rendered.Result.RenderedImage, nil); err != nil {
			return fmt.Errorf("encode PDF page: %w", err)
		}
		jpegData = output.Bytes()
		return nil
	})
	return jpegData, err
}

func openPDF(instance pdfium.Pdfium, data []byte, maxPages int64) (references.FPDF_DOCUMENT, int, error) {
	doc, err := instance.OpenDocument(&requests.OpenDocument{FileReader: bytes.NewReader(data), FileReaderSize: int64(len(data))})
	if err != nil {
		return "", 0, fmt.Errorf("open PDF document: %w", err)
	}
	count, err := instance.FPDF_GetPageCount(&requests.FPDF_GetPageCount{Document: doc.Document})
	if err != nil {
		return "", 0, fmt.Errorf("count PDF pages: %w", err)
	}
	if count.PageCount < 1 || int64(count.PageCount) > maxPages {
		return "", 0, errors.New("PDF page limit exceeded")
	}
	return doc.Document, count.PageCount, nil
}
func pageText(instance pdfium.Pdfium, doc references.FPDF_DOCUMENT, index, maxBytes int) (result PDFTextPage, err error) {
	loaded, err := instance.FPDFText_LoadPage(&requests.FPDFText_LoadPage{Page: requests.Page{ByIndex: &requests.PageByIndex{Document: doc, Index: index}}})
	if err != nil {
		return result, fmt.Errorf("load PDF text page: %w", err)
	}
	defer instance.FPDFText_ClosePage(&requests.FPDFText_ClosePage{TextPage: loaded.TextPage}) //nolint:errcheck // Session cleanup also closes text pages.
	chars, err := instance.FPDFText_CountChars(&requests.FPDFText_CountChars{TextPage: loaded.TextPage})
	if err != nil {
		return result, fmt.Errorf("count PDF text characters: %w", err)
	}
	if chars.Count < 0 || chars.Count > maxBytes {
		return result, errors.New("PDF text character limit exceeded")
	}
	result.Characters = chars.Count
	if chars.Count == 0 {
		return result, nil
	}
	text, err := instance.FPDFText_GetText(&requests.FPDFText_GetText{TextPage: loaded.TextPage, Count: chars.Count})
	if err != nil {
		return result, fmt.Errorf("read PDF text: %w", err)
	}
	if len(text.Text) > maxBytes {
		return result, errors.New("PDF text byte limit exceeded")
	}
	result.Text = normalizePDFText(text.Text)
	return result, nil
}

// ScannedPDFPages inspects candidate pages without rendering or disclosing them.
func ScannedPDFPages(ctx context.Context, data []byte, maxPages int64, limit int) (pages int, scanned []int, resultErr error) {
	e, err := newPDFium(QualifiedRecipe(), readProcessRSS)
	if err != nil {
		return 0, nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, e.Close()) }()
	e.session, err = wasmBacking.acquire(ctx, uint64(e.recipe.WASMMemoryBytes)) //nolint:gosec // Qualified recipe has a positive bounded limit.
	if err != nil {
		return 0, nil, err
	}
	err = e.withInstanceContext(ctx, func(_ context.Context, instance pdfium.Pdfium) error {
		doc, count, err := openPDF(instance, data, maxPages)
		if err != nil {
			return err
		}
		pages = count
		for index := range min(count, limit) {
			text, err := pageText(instance, doc, index, 16<<20)
			if err != nil {
				return err
			}
			readable := strings.TrimSpace(text.Text)
			if readable == "" {
				scanned = append(scanned, index)
				continue
			}
			page := requests.Page{ByIndex: &requests.PageByIndex{Document: doc, Index: index}}
			size, err := instance.GetPageSize(&requests.GetPageSize{Page: page})
			if err != nil {
				return fmt.Errorf("read PDF page dimensions: %w", err)
			}
			count, err := instance.FPDFPage_CountObjects(&requests.FPDFPage_CountObjects{Page: page})
			if err != nil {
				return fmt.Errorf("count PDF page objects: %w", err)
			}
			var boxes []imageBox
			for i := range count.Count {
				object, err := instance.FPDFPage_GetObject(&requests.FPDFPage_GetObject{Page: page, Index: i})
				if err != nil {
					return fmt.Errorf("read PDF page object: %w", err)
				}
				if err := collectImageBoxes(instance, object.PageObject, [6]float64{1, 0, 0, 1, 0, 0}, &boxes); err != nil {
					return err
				}
			}
			if len(boxes) > 0 && (utf8.RuneCountInString(readable) < 20 || imageUnionArea(boxes, size.Width, size.Height) >= size.Width*size.Height/2) {
				scanned = append(scanned, index)
			}
		}
		return nil
	})
	return pages, scanned, err
}

type imageBox struct{ left, bottom, right, top float64 }

func collectImageBoxes(instance pdfium.Pdfium, object references.FPDF_PAGEOBJECT, transform [6]float64, boxes *[]imageBox) error {
	kind, err := instance.FPDFPageObj_GetType(&requests.FPDFPageObj_GetType{PageObject: object})
	if err != nil {
		return fmt.Errorf("read PDF object type: %w", err)
	}
	switch kind.Type {
	case enums.FPDF_PAGEOBJ_UNKNOWN, enums.FPDF_PAGEOBJ_TEXT, enums.FPDF_PAGEOBJ_PATH, enums.FPDF_PAGEOBJ_SHADING:
		return nil
	case enums.FPDF_PAGEOBJ_FORM:
		matrix, err := instance.FPDFPageObj_GetMatrix(&requests.FPDFPageObj_GetMatrix{PageObject: object})
		if err != nil {
			return fmt.Errorf("read PDF form matrix: %w", err)
		}
		m := matrix.Matrix
		a, b, c, d, e, f := float64(m.A), float64(m.B), float64(m.C), float64(m.D), float64(m.E), float64(m.F)
		t := transform
		next := [6]float64{t[0]*a + t[2]*b, t[1]*a + t[3]*b, t[0]*c + t[2]*d, t[1]*c + t[3]*d, t[0]*e + t[2]*f + t[4], t[1]*e + t[3]*f + t[5]}
		count, err := instance.FPDFFormObj_CountObjects(&requests.FPDFFormObj_CountObjects{PageObject: object})
		if err != nil {
			return fmt.Errorf("count PDF form objects: %w", err)
		}
		for i := range count.Count {
			child, err := instance.FPDFFormObj_GetObject(&requests.FPDFFormObj_GetObject{PageObject: object, Index: uint64(i)})
			if err != nil {
				return fmt.Errorf("read PDF form object: %w", err)
			}
			if err := collectImageBoxes(instance, child.PageObject, next, boxes); err != nil {
				return err
			}
		}
	case enums.FPDF_PAGEOBJ_IMAGE:
		bounds, err := instance.FPDFPageObj_GetBounds(&requests.FPDFPageObj_GetBounds{PageObject: object})
		if err != nil {
			return fmt.Errorf("read PDF image bounds: %w", err)
		}
		box := imageBox{math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)}
		for _, x := range []float64{float64(bounds.Left), float64(bounds.Right)} {
			for _, y := range []float64{float64(bounds.Bottom), float64(bounds.Top)} {
				px, py := transform[0]*x+transform[2]*y+transform[4], transform[1]*x+transform[3]*y+transform[5]
				box.left, box.right = math.Min(box.left, px), math.Max(box.right, px)
				box.bottom, box.top = math.Min(box.bottom, py), math.Max(box.top, py)
			}
		}
		*boxes = append(*boxes, box)
	}
	return nil
}

func imageUnionArea(boxes []imageBox, width, height float64) float64 {
	var xs []float64
	for i, box := range boxes {
		boxes[i] = imageBox{max(0, box.left), max(0, box.bottom), min(width, box.right), min(height, box.top)}
		xs = append(xs, boxes[i].left, boxes[i].right)
	}
	sort.Float64s(xs)
	var area float64
	for i := 1; i < len(xs); i++ {
		var spans []imageBox
		for _, box := range boxes {
			if box.left < xs[i] && box.right > xs[i-1] && box.top > box.bottom {
				spans = append(spans, box)
			}
		}
		sort.Slice(spans, func(i, j int) bool { return spans[i].bottom < spans[j].bottom })
		end, covered := 0.0, 0.0
		for _, box := range spans {
			covered += max(0, box.top-max(end, box.bottom))
			end = max(end, box.top)
		}
		area += (xs[i] - xs[i-1]) * covered
	}
	return area
}
