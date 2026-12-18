package pdfproduction

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/jpeg"
	"math"
	"strings"
	"unicode"

	"github.com/klippa-app/go-pdfium"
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
		doc, err := instance.OpenDocument(&requests.OpenDocument{FileReader: bytes.NewReader(data), FileReaderSize: int64(len(data))})
		if err != nil {
			return fmt.Errorf("open PDF text: %w", err)
		}
		count, err := instance.FPDF_GetPageCount(&requests.FPDF_GetPageCount{Document: doc.Document})
		if err != nil {
			return fmt.Errorf("count PDF pages: %w", err)
		}
		if count.PageCount < 1 || int64(count.PageCount) > maxPages || index < 0 || index >= count.PageCount {
			return errors.New("PDF text page limit exceeded")
		}
		result.Pages = count.PageCount
		loaded, err := instance.FPDFText_LoadPage(&requests.FPDFText_LoadPage{Page: requests.Page{ByIndex: &requests.PageByIndex{Document: doc.Document, Index: index}}})
		if err != nil {
			return fmt.Errorf("load PDF text page: %w", err)
		}
		chars, err := instance.FPDFText_CountChars(&requests.FPDFText_CountChars{TextPage: loaded.TextPage})
		if err != nil {
			return fmt.Errorf("count PDF text characters: %w", err)
		}
		if chars.Count < 0 || chars.Count > maxBytes {
			return errors.New("PDF text character limit exceeded")
		}
		result.Characters = chars.Count
		if chars.Count == 0 {
			return nil
		}
		text, err := instance.FPDFText_GetText(&requests.FPDFText_GetText{TextPage: loaded.TextPage, Count: chars.Count})
		if err != nil {
			return fmt.Errorf("read PDF text: %w", err)
		}
		if len(text.Text) > maxBytes {
			return errors.New("PDF text byte limit exceeded")
		}
		result.Text = normalizePDFText(text.Text)
		return nil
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

// RenderPDFPage renders a page without readable text in a bounded PDFium session.
func RenderPDFPage(ctx context.Context, data []byte, index int, maxPages int64, maxEdge int) (result PDFTextPage, jpegData []byte, resultErr error) {
	if maxEdge <= 0 || maxEdge > 1600 {
		return result, nil, errors.New("invalid PDF render edge")
	}
	e, err := newPDFium(QualifiedRecipe(), readProcessRSS)
	if err != nil {
		return result, nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, e.Close()) }()
	e.session, err = wasmBacking.acquire(ctx, uint64(e.recipe.WASMMemoryBytes)) //nolint:gosec // The qualified recipe has a bounded positive limit.
	if err != nil {
		return result, nil, err
	}
	err = e.withInstanceContext(ctx, func(_ context.Context, instance pdfium.Pdfium) error {
		doc, err := instance.OpenDocument(&requests.OpenDocument{FileReader: bytes.NewReader(data), FileReaderSize: int64(len(data))})
		if err != nil {
			return fmt.Errorf("open PDF: %w", err)
		}
		count, err := instance.FPDF_GetPageCount(&requests.FPDF_GetPageCount{Document: doc.Document})
		if err != nil {
			return fmt.Errorf("count PDF pages: %w", err)
		}
		if count.PageCount < 1 || int64(count.PageCount) > maxPages || index < 0 || index >= count.PageCount {
			return errors.New("PDF page limit exceeded")
		}
		result.Pages = count.PageCount
		page := requests.Page{ByIndex: &requests.PageByIndex{Document: doc.Document, Index: index}}
		loaded, err := instance.FPDFText_LoadPage(&requests.FPDFText_LoadPage{Page: page})
		if err != nil {
			return fmt.Errorf("load PDF text page: %w", err)
		}
		chars, err := instance.FPDFText_CountChars(&requests.FPDFText_CountChars{TextPage: loaded.TextPage})
		if err != nil {
			return fmt.Errorf("count PDF text characters: %w", err)
		}
		if chars.Count < 0 {
			return errors.New("invalid PDF character count")
		}
		result.Characters = chars.Count
		if chars.Count > 0 {
			text, err := instance.FPDFText_GetText(&requests.FPDFText_GetText{TextPage: loaded.TextPage, Count: chars.Count})
			if err != nil {
				return fmt.Errorf("read PDF text: %w", err)
			}
			result.Text = normalizePDFText(text.Text)
			if strings.TrimSpace(result.Text) != "" {
				return nil
			}
		}
		size, err := instance.GetPageSize(&requests.GetPageSize{Page: page})
		if err != nil {
			return fmt.Errorf("read PDF page dimensions: %w", err)
		}
		if size.Width <= 0 || size.Height <= 0 || math.IsNaN(size.Width) || math.IsNaN(size.Height) || math.IsInf(size.Width, 0) || math.IsInf(size.Height, 0) {
			return errors.New("invalid PDF page dimensions")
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
	return result, jpegData, err
}
