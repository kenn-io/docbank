package pdfproduction

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/jpeg"
	"math"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/klippa-app/go-pdfium"
	"github.com/klippa-app/go-pdfium/enums"
	"github.com/klippa-app/go-pdfium/references"
	"github.com/klippa-app/go-pdfium/requests"
)

// PDFTextPolicy binds extraction behavior to the pinned engine and resource policy.
// Changing it makes every vault read all its PDFs again.
const PDFTextPolicy = "pdftext/v2:form-field-values;join-line-end-U+2010;join-spaced-capitals;reorder-lam-ligatures;count-before-get;native-zero-omissions;empty-text-omissions;remove-U+FFFE-and-controls-except-LF-CR-tab;literal-markdown;per-page-lease;memory=512MiB;execution=60s;rss=1GiB;text-only-admission;" + wasmSHA256

// PDFTextPage contains the native character count before any text normalization,
// plus the characters of any appended form values.
type PDFTextPage struct {
	Pages      int
	Characters int
	Text       string
}

// ReadPDFTextPages visits consecutive pages starting at first. The visitor returns
// the next page's byte limit. Resume at the next unread page after the lease ends.
func ReadPDFTextPages(ctx context.Context, data []byte, first int, maxPages int64, maxBytes int, visit func(PDFTextPage) (int, error)) error {
	return readPDFTextPages(ctx, data, first, maxPages, maxBytes, time.Second, visit)
}

func readPDFTextPages(ctx context.Context, data []byte, first int, maxPages int64, maxBytes int, hold time.Duration, visit func(PDFTextPage) (int, error)) (resultErr error) {
	e, err := openPageSession(ctx)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, e.Close()) }()
	started := time.Now()
	// WASM retains its initialization context. Renew the timer between pages
	// without replacing that context or extending the caller's deadline.
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	budget := time.Duration(e.recipe.PageTimeoutSeconds) * time.Second
	timer := time.AfterFunc(budget, func() { cancel(context.DeadlineExceeded) })
	defer timer.Stop()
	return e.runInstance(ctx, func(ctx context.Context, instance pdfium.Pdfium) (formErr error) {
		doc, pages, err := openPDF(instance, data, maxPages)
		if err != nil {
			return err
		}
		if first < 0 || first >= pages {
			return errors.New("PDF text page limit exceeded")
		}
		form := openSearchForm(instance, doc)
		defer func() { formErr = errors.Join(formErr, form.close(instance)) }()
		for index := first; index < pages; index++ {
			if index != first {
				timer.Reset(budget)
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			page, err := pageText(instance, doc, index, maxBytes, &form)
			if err != nil {
				return err
			}
			page.Pages = pages
			maxBytes, err = visit(page)
			if !timer.Stop() {
				return errors.Join(context.DeadlineExceeded, err)
			}
			if err != nil || time.Since(started) >= hold {
				return err
			}
		}
		return nil
	})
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
	e, err := openPageSession(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, e.Close()) }()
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
		// Keep the usual 1600-pixel render. Where the reader allows it,
		// enlarge longer pages to 120 dpi without exceeding its pixel budget.
		longSide := math.Max(size.Width, size.Height)
		edge := min(float64(maxEdge), max(1600, longSide*120/72))
		scale := edge / longSide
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

func openPageSession(ctx context.Context) (*pdfiumEngine, error) {
	e, err := newPDFium(QualifiedRecipe(), readProcessRSS)
	if err != nil {
		return nil, err
	}
	e.session, err = wasmBacking.acquire(ctx, uint64(e.recipe.WASMMemoryBytes)) //nolint:gosec // The qualified recipe has a bounded positive limit.
	if err != nil {
		return nil, errors.Join(err, e.Close())
	}
	return e, nil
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

// pageText reads one page. A nil search returns PDFium's text layer alone;
// otherwise the text is repaired for search and gains the form values.
func pageText(instance pdfium.Pdfium, doc references.FPDF_DOCUMENT, index, maxBytes int, search *searchForm) (result PDFTextPage, err error) {
	page := requests.Page{ByIndex: &requests.PageByIndex{Document: doc, Index: index}}
	loaded, err := instance.FPDFText_LoadPage(&requests.FPDFText_LoadPage{Page: page})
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
	if chars.Count > 0 {
		if result.Text, err = layerText(instance, loaded.TextPage, chars.Count, maxBytes, search != nil); err != nil {
			return result, err
		}
	}
	if search == nil || !search.present {
		return result, nil
	}
	blank := strings.TrimSpace(result.Text) == ""
	if blank {
		// A scanned page under a filled form stays reported as having no text.
		scanned, err := pageHasImage(instance, page)
		if err != nil || scanned {
			return result, err
		}
	}
	values, err := search.values(instance, page, loaded.TextPage, maxBytes-len(result.Text))
	if err != nil || values == "" {
		return result, err
	}
	if blank {
		result.Text = values
	} else {
		result.Text += "\n" + values
	}
	result.Characters += utf8.RuneCountInString(values)
	return result, nil
}

func layerText(instance pdfium.Pdfium, textPage references.FPDF_TEXTPAGE, count, maxBytes int, search bool) (string, error) {
	text, err := instance.FPDFText_GetText(&requests.FPDFText_GetText{TextPage: textPage, Count: count})
	if err != nil {
		return "", fmt.Errorf("read PDF text: %w", err)
	}
	if len(text.Text) > maxBytes {
		return "", errors.New("PDF text byte limit exceeded")
	}
	if !search {
		return normalizePDFText(text.Text), nil
	}
	repaired, err := repairTextGeometry(instance, textPage, count, text.Text)
	if err != nil {
		return "", err
	}
	return lineEndHyphen.ReplaceAllString(normalizePDFText(repaired), "$1$2"), nil
}

// ScannedPDFPages inspects candidate pages without rendering or disclosing them.
func ScannedPDFPages(ctx context.Context, data []byte, maxPages int64, limit int) (pages int, scanned []int, resultErr error) {
	e, err := openPageSession(ctx)
	if err != nil {
		return 0, nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, e.Close()) }()
	err = e.withInstanceContext(ctx, func(_ context.Context, instance pdfium.Pdfium) error {
		doc, count, err := openPDF(instance, data, maxPages)
		if err != nil {
			return err
		}
		pages = count
		for index := range min(count, limit) {
			text, err := pageText(instance, doc, index, 16<<20, nil)
			if err != nil {
				return err
			}
			if utf8.RuneCountInString(strings.TrimSpace(text.Text)) < 20 {
				scanned = append(scanned, index)
				continue
			}
			page := requests.Page{ByIndex: &requests.PageByIndex{Document: doc, Index: index}}
			image, err := pageHasImage(instance, page)
			if err != nil {
				return err
			}
			if image {
				scanned = append(scanned, index)
			}
		}
		return nil
	})
	return pages, scanned, err
}

func pageHasImage(instance pdfium.Pdfium, page requests.Page) (bool, error) {
	count, err := instance.FPDFPage_CountObjects(&requests.FPDFPage_CountObjects{Page: page})
	if err != nil {
		return false, fmt.Errorf("count PDF page objects: %w", err)
	}
	for i := range count.Count {
		object, err := instance.FPDFPage_GetObject(&requests.FPDFPage_GetObject{Page: page, Index: i})
		if err != nil {
			return false, fmt.Errorf("read PDF page object: %w", err)
		}
		found, err := hasImage(instance, object.PageObject)
		if err != nil || found {
			return found, err
		}
	}
	return false, nil
}

func hasImage(instance pdfium.Pdfium, object references.FPDF_PAGEOBJECT) (bool, error) {
	kind, err := instance.FPDFPageObj_GetType(&requests.FPDFPageObj_GetType{PageObject: object})
	if err != nil {
		return false, fmt.Errorf("read PDF object type: %w", err)
	}
	if kind.Type == enums.FPDF_PAGEOBJ_IMAGE {
		return true, nil
	}
	if kind.Type != enums.FPDF_PAGEOBJ_FORM {
		return false, nil
	}
	count, err := instance.FPDFFormObj_CountObjects(&requests.FPDFFormObj_CountObjects{PageObject: object})
	if err != nil {
		return false, fmt.Errorf("count PDF form objects: %w", err)
	}
	for i := range count.Count {
		child, err := instance.FPDFFormObj_GetObject(&requests.FPDFFormObj_GetObject{PageObject: object, Index: uint64(i)})
		if err != nil {
			return false, fmt.Errorf("read PDF form object: %w", err)
		}
		found, err := hasImage(instance, child.PageObject)
		if err != nil || found {
			return found, err
		}
	}
	return false, nil
}
