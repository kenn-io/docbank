package pdfproduction

// Repairs and additions that apply only to text extracted for search. The
// scanned-page check and redaction read PDFium's text without them.

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/klippa-app/go-pdfium"
	"github.com/klippa-app/go-pdfium/enums"
	"github.com/klippa-app/go-pdfium/references"
	"github.com/klippa-app/go-pdfium/requests"
	"github.com/klippa-app/go-pdfium/structs"
)

// A line-end U+2010, as written by automatic hyphenation. PDFium itself removes
// only an ASCII hyphen here.
var lineEndHyphen = regexp.MustCompile(`(\p{L}\p{M}*)\x{2010}\r\n(\p{Ll})`)

// Four capitals with a space between each, the cheap sign of a spaced heading.
var spacedCapitals = regexp.MustCompile(`(?:\p{Lu} ){3}\p{Lu}`)

const passwordField enums.FPDF_FORMFLAG = 1 << 13

type textChars struct {
	instance pdfium.Pdfium
	page     references.FPDF_TEXTPAGE
	runes    []rune
}

// repairTextGeometry fixes what only character positions can decide. Character
// indexes must match the runes of raw, so it leaves any other page unchanged.
func repairTextGeometry(instance pdfium.Pdfium, page references.FPDF_TEXTPAGE, count int, raw string) (string, error) {
	lam := strings.ContainsRune(raw, 'ل')
	spaced := spacedCapitals.MatchString(raw)
	if !lam && !spaced || utf8.RuneCountInString(raw) != count {
		return raw, nil
	}
	chars := textChars{instance: instance, page: page, runes: []rune(raw)}
	if lam {
		if err := chars.swapLamLigatures(); err != nil {
			return "", err
		}
	}
	if spaced {
		if err := chars.joinSpacedCapitals(); err != nil {
			return "", err
		}
	}
	return string(slices.DeleteFunc(chars.runes, func(r rune) bool { return r < 0 })), nil
}

func arabicLetter(r rune) bool { return unicode.IsLetter(r) && unicode.Is(unicode.Arabic, r) }

func (c textChars) origin(i int) (x, y float64, err error) {
	o, err := c.instance.FPDFText_GetCharOrigin(&requests.FPDFText_GetCharOrigin{TextPage: c.page, Index: i})
	if err != nil {
		return 0, 0, fmt.Errorf("read PDF character origin: %w", err)
	}
	return o.X, o.Y, nil
}

// swapLamLigatures restores "lam, letter" where PDFium reversed the two
// characters of one glyph. A shared origin proves one glyph. Lam comes first in
// a correct lam ligature, so only a pair ending in lam is reversed. ActualText
// also shares an origin, but its boxes already run right to left.
func (c textChars) swapLamLigatures() error {
	for i := 0; i+1 < len(c.runes); i++ {
		if c.runes[i+1] != 'ل' || c.runes[i] == 'ل' || !arabicLetter(c.runes[i]) {
			continue
		}
		x, y, err := c.origin(i)
		if err != nil {
			return err
		}
		sameOrigin := func(j int) (bool, error) {
			if j < 0 || j >= len(c.runes) || !arabicLetter(c.runes[j]) {
				return false, nil
			}
			ox, oy, err := c.origin(j)
			return math.Abs(ox-x) < 0.01 && math.Abs(oy-y) < 0.01, err
		}
		pair, err := sameOrigin(i + 1)
		if err != nil {
			return err
		}
		if !pair {
			continue
		}
		// Three or more letters in one glyph have no proven order here.
		before, err := sameOrigin(i - 1)
		if err != nil {
			return err
		}
		after, err := sameOrigin(i + 2)
		if err != nil {
			return err
		}
		if before || after {
			continue
		}
		first, err := c.instance.FPDFText_GetCharBox(&requests.FPDFText_GetCharBox{TextPage: c.page, Index: i})
		if err != nil {
			return fmt.Errorf("read PDF character box: %w", err)
		}
		second, err := c.instance.FPDFText_GetCharBox(&requests.FPDFText_GetCharBox{TextPage: c.page, Index: i + 1})
		if err != nil {
			return fmt.Errorf("read PDF character box: %w", err)
		}
		if math.Abs(first.Left-second.Left) < 0.01 && math.Abs(first.Right-second.Right) < 0.01 || first.Right <= second.Left+0.5 {
			c.runes[i], c.runes[i+1] = c.runes[i+1], c.runes[i]
			i++
		}
	}
	return nil
}

type spacedLetter struct {
	left, right, baseline, height float64
}

func (c textChars) letter(i int) (spacedLetter, error) {
	box, err := c.instance.FPDFText_GetLooseCharBox(&requests.FPDFText_GetLooseCharBox{TextPage: c.page, Index: i})
	if err != nil {
		return spacedLetter{}, fmt.Errorf("read PDF character box: %w", err)
	}
	_, y, err := c.origin(i)
	return spacedLetter{left: float64(box.Rect.Left), right: float64(box.Rect.Right), baseline: y, height: float64(box.Rect.Top - box.Rect.Bottom)}, err
}

// joinSpacedCapitals removes the spaces PDFium inserted inside a letter-spaced
// word. Spaces stored in the PDF are never removed.
func (c textChars) joinSpacedCapitals() error {
	for start := 0; start < len(c.runes); start++ {
		if !unicode.IsUpper(c.runes[start]) || start > 0 && unicode.IsLetter(c.runes[start-1]) {
			continue
		}
		var spaces []int
		var gaps []float64
		var previous spacedLetter
		end := start
		for end+2 < len(c.runes) && c.runes[end+1] == ' ' && unicode.IsUpper(c.runes[end+2]) &&
			(end+3 == len(c.runes) || !unicode.IsLetter(c.runes[end+3])) {
			generated, err := c.instance.FPDFText_IsGenerated(&requests.FPDFText_IsGenerated{TextPage: c.page, Index: end + 1})
			if err != nil {
				return fmt.Errorf("read PDF generated character: %w", err)
			}
			if !generated.IsGenerated {
				break
			}
			if end == start {
				if previous, err = c.letter(start); err != nil {
					return err
				}
			}
			next, err := c.letter(end + 2)
			if err != nil {
				return err
			}
			gap := next.left - previous.right
			if gap <= 0 || gap > 1.5*previous.height || math.Abs(next.baseline-previous.baseline) > 0.1*previous.height ||
				math.Abs(next.height-previous.height) > 0.1*previous.height {
				break
			}
			spaces, gaps, previous = append(spaces, end+1), append(gaps, gap), next
			end += 2
		}
		if len(gaps) == 0 {
			continue
		}
		// The narrowest gap is the letter spacing; a clearly wider one ends a word.
		spacing := slices.Min(gaps)
		limit := spacing + 0.15*previous.height
		even, longest := 0, 0
		for _, gap := range gaps {
			if gap <= limit {
				even++
				longest = max(longest, even)
			} else {
				even = 0
			}
		}
		// Require a word of four letters, set closer than table columns are.
		if longest >= 3 && spacing <= 0.75*previous.height {
			for i, gap := range gaps {
				if gap <= limit {
					c.runes[spaces[i]] = -1
				}
			}
		}
		start = end
	}
	return nil
}

// searchForm reads filled form fields. The zero value reads none.
type searchForm struct {
	handle  references.FPDF_FORMHANDLE
	present bool
}

// openSearchForm treats a form PDFium can't open as no form, so that the page
// text stays readable.
func openSearchForm(instance pdfium.Pdfium, doc references.FPDF_DOCUMENT) searchForm {
	kind, err := instance.FPDF_GetFormType(&requests.FPDF_GetFormType{Document: doc})
	if err != nil || kind.FormType == enums.FPDF_FORMTYPE_NONE {
		return searchForm{}
	}
	env, err := instance.FPDFDOC_InitFormFillEnvironment(&requests.FPDFDOC_InitFormFillEnvironment{Document: doc, FormFillInfo: inertFormCallbacks()})
	if err != nil {
		return searchForm{}
	}
	return searchForm{handle: env.FormHandle, present: true}
}

// close releases the binding's process-wide entry for the form.
func (f searchForm) close(instance pdfium.Pdfium) error {
	if !f.present {
		return nil
	}
	if _, err := instance.FPDFDOC_ExitFormFillEnvironment(&requests.FPDFDOC_ExitFormFillEnvironment{FormHandle: f.handle}); err != nil {
		return fmt.Errorf("close PDF form: %w", err)
	}
	return nil
}

// inertFormCallbacks satisfies the binding. Reading values calls none of them
// for anything that matters.
func inertFormCallbacks() structs.FPDF_FORMFILLINFO {
	return structs.FPDF_FORMFILLINFO{
		FFI_Invalidate:         func(references.FPDF_PAGE, float64, float64, float64, float64) {},
		FFI_SetCursor:          func(enums.FXCT) {},
		FFI_SetTimer:           func(int, func(int)) int { return 0 },
		FFI_KillTimer:          func(int) {},
		FFI_GetLocalTime:       func() structs.FPDF_SYSTEMTIME { return structs.FPDF_SYSTEMTIME{} },
		FFI_GetPage:            func(references.FPDF_DOCUMENT, int) *references.FPDF_PAGE { return nil },
		FFI_GetRotation:        func(references.FPDF_PAGE) enums.FPDF_PAGE_ROTATION { return enums.FPDF_PAGE_ROTATION_NONE },
		FFI_ExecuteNamedAction: func(string) {},
	}
}

// values returns the filled values the page's own text does not already show,
// one per line. Password, hidden, button and signature fields are left out, and
// so is a damaged field: it must not cost the reader the rest of the document.
func (f searchForm) values(instance pdfium.Pdfium, page requests.Page, text references.FPDF_TEXTPAGE, maxBytes int) (string, error) {
	count, err := instance.FPDFPage_GetAnnotCount(&requests.FPDFPage_GetAnnotCount{Page: page})
	if err != nil {
		return "", nil //nolint:nilerr // The page text is still worth indexing.
	}
	var out strings.Builder
	for i := range count.Count {
		annot, err := instance.FPDFPage_GetAnnot(&requests.FPDFPage_GetAnnot{Page: page, Index: i})
		if err != nil {
			continue
		}
		value, err := f.value(instance, text, annot.Annotation)
		if _, closeErr := instance.FPDFPage_CloseAnnot(&requests.FPDFPage_CloseAnnot{Annotation: annot.Annotation}); closeErr != nil {
			return "", fmt.Errorf("close PDF annotation: %w", closeErr)
		}
		if err != nil || value == "" {
			continue
		}
		if out.Len()+len(value) >= maxBytes {
			return "", errors.New("PDF text byte limit exceeded")
		}
		out.WriteString(value)
		out.WriteByte('\n')
	}
	return out.String(), nil
}

func (f searchForm) value(instance pdfium.Pdfium, text references.FPDF_TEXTPAGE, annot references.FPDF_ANNOTATION) (string, error) {
	kind, err := instance.FPDFAnnot_GetSubtype(&requests.FPDFAnnot_GetSubtype{Annotation: annot})
	if err != nil {
		return "", fmt.Errorf("read PDF annotation type: %w", err)
	}
	if kind.Subtype != enums.FPDF_ANNOT_SUBTYPE_WIDGET {
		return "", nil
	}
	visibility, err := instance.FPDFAnnot_GetFlags(&requests.FPDFAnnot_GetFlags{Annotation: annot})
	if err != nil {
		return "", fmt.Errorf("read PDF annotation flags: %w", err)
	}
	if visibility.Flags&(enums.FPDF_ANNOT_FLAG_INVISIBLE|enums.FPDF_ANNOT_FLAG_HIDDEN|enums.FPDF_ANNOT_FLAG_NOVIEW) != 0 {
		return "", nil
	}
	field, err := instance.FPDFAnnot_GetFormFieldType(&requests.FPDFAnnot_GetFormFieldType{FormHandle: f.handle, Annotation: annot})
	if err != nil {
		return "", fmt.Errorf("read PDF field type: %w", err)
	}
	choice := field.FormFieldType == enums.FPDF_FORMFIELD_TYPE_COMBOBOX || field.FormFieldType == enums.FPDF_FORMFIELD_TYPE_LISTBOX
	if !choice && field.FormFieldType != enums.FPDF_FORMFIELD_TYPE_TEXTFIELD {
		return "", nil
	}
	flags, err := instance.FPDFAnnot_GetFormFieldFlags(&requests.FPDFAnnot_GetFormFieldFlags{FormHandle: f.handle, Annotation: annot})
	if err != nil {
		return "", fmt.Errorf("read PDF field flags: %w", err)
	}
	if !choice && flags.Flags&passwordField != 0 {
		return "", nil
	}
	var selected []string
	if choice {
		if selected, err = f.selectedLabels(instance, annot); err != nil {
			return "", err
		}
	}
	value := strings.Join(selected, "\n")
	if value == "" {
		response, err := instance.FPDFAnnot_GetFormFieldValue(&requests.FPDFAnnot_GetFormFieldValue{FormHandle: f.handle, Annotation: annot})
		if err != nil {
			return "", fmt.Errorf("read PDF field value: %w", err)
		}
		value = response.FormFieldValue
	}
	value = strings.TrimSpace(normalizePDFText(value))
	if value == "" {
		return "", nil
	}
	rect, err := instance.FPDFAnnot_GetRect(&requests.FPDFAnnot_GetRect{Annotation: annot})
	if err != nil {
		return "", fmt.Errorf("read PDF field position: %w", err)
	}
	shown, err := instance.FPDFText_GetBoundedText(&requests.FPDFText_GetBoundedText{TextPage: text,
		Left: float64(rect.Rect.Left), Top: float64(rect.Rect.Top), Right: float64(rect.Rect.Right), Bottom: float64(rect.Rect.Bottom)})
	if err != nil {
		return "", fmt.Errorf("read PDF field text: %w", err)
	}
	if containsWords(strings.Join(strings.Fields(shown.Text), " "), strings.Join(strings.Fields(value), " ")) {
		return "", nil
	}
	return value, nil
}

// containsWords reports whether text holds words, and not only as a part of a
// longer word or number, which a search for words does not find.
func containsWords(text, words string) bool {
	// A separate accent or vowel mark belongs to the letter before it.
	inWord := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r) }
	first, _ := utf8.DecodeRuneInString(words)
	last, _ := utf8.DecodeLastRuneInString(words)
	for start := 0; ; {
		at := strings.Index(text[start:], words)
		if at < 0 {
			return false
		}
		start += at
		before, _ := utf8.DecodeLastRuneInString(text[:start])
		after, _ := utf8.DecodeRuneInString(text[start+len(words):])
		continues := inWord(before) && inWord(first) || inWord(last) && inWord(after)
		if !continues {
			return true
		}
		_, size := utf8.DecodeRuneInString(text[start:])
		start += size
	}
}

func (f searchForm) selectedLabels(instance pdfium.Pdfium, annot references.FPDF_ANNOTATION) ([]string, error) {
	options, err := instance.FPDFAnnot_GetOptionCount(&requests.FPDFAnnot_GetOptionCount{FormHandle: f.handle, Annotation: annot})
	if err != nil {
		return nil, fmt.Errorf("count PDF field options: %w", err)
	}
	var labels []string
	for i := range max(options.OptionCount, 0) {
		option, err := instance.FPDFAnnot_IsOptionSelected(&requests.FPDFAnnot_IsOptionSelected{FormHandle: f.handle, Annotation: annot, Index: i})
		if err != nil {
			return nil, fmt.Errorf("read PDF field option: %w", err)
		}
		if !option.IsOptionSelected {
			continue
		}
		label, err := instance.FPDFAnnot_GetOptionLabel(&requests.FPDFAnnot_GetOptionLabel{FormHandle: f.handle, Annotation: annot, Index: i})
		if err != nil {
			return nil, fmt.Errorf("read PDF field option: %w", err)
		}
		labels = append(labels, label.OptionLabel)
	}
	return labels, nil
}
