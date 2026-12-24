package pdfproduction

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/klippa-app/go-pdfium"
	"github.com/klippa-app/go-pdfium/enums"
	"github.com/klippa-app/go-pdfium/references"
	"github.com/klippa-app/go-pdfium/requests"
)

// Browsers draw common Latin ligatures as one glyph and record the letters
// in /ActualText. These are the Unicode compatibility expansions of the
// Alphabetic Presentation Forms ligatures.
var latinLigatures = strings.NewReplacer(
	"ﬀ", "ff", "ﬁ", "fi", "ﬂ", "fl", "ﬃ", "ffi",
	"ﬄ", "ffl", "ﬅ", "st", "ﬆ", "st",
)

// ligatureLetters are the letter runs that PDFium reports for one Latin
// ligature glyph.
var ligatureLetters = map[string]bool{"ff": true, "fi": true, "fl": true, "ffi": true, "ffl": true, "st": true}

// mergeLigatureLetters joins the letters PDFium reports for one ligature glyph.
// A font's Unicode map can give a ligature glyph several letters, and PDFium
// reports each one with the whole glyph's box. Those identical boxes would make
// every letter's ink ambiguous, so each would become a gap. Consecutive
// accepted letters of one text object with exactly the same box become one
// observation, but only when together they spell a Latin ligature; any other
// shared box keeps its separate, ambiguous observations.
func mergeLigatureLetters(glyphs []nativeGlyphObservation) []nativeGlyphObservation {
	accepted := func(glyph nativeGlyphObservation) bool {
		return glyph.GapReason == "" && glyph.Text != "" && glyph.object != ""
	}
	result := make([]nativeGlyphObservation, 0, len(glyphs))
	for start := 0; start < len(glyphs); {
		end := start + 1
		if accepted(glyphs[start]) {
			for end < len(glyphs) && accepted(glyphs[end]) && glyphs[end].objectKey == glyphs[start].objectKey &&
				glyphs[end].Bounds == glyphs[start].Bounds {
				end++
			}
		}
		var letters strings.Builder
		for _, glyph := range glyphs[start:end] {
			letters.WriteString(glyph.Text)
		}
		if end-start > 1 && ligatureLetters[letters.String()] {
			merged := glyphs[start]
			merged.Text = letters.String()
			result = append(result, merged)
		} else {
			result = append(result, glyphs[start:end]...)
		}
		start = end
	}
	return result
}

// acceptVerifiedActualText replaces characters refused only because their
// text object carries /ActualText. PDFium substitutes that text for the
// object's own characters and divides the object's box evenly among them, so
// neither the text nor the boxes describe the glyphs. The object is accepted
// only when its glyphs, read through their font's Unicode map from a text page
// built without the /ActualText, spell the same text after expanding Latin
// ligatures. Its substituted characters are then replaced by those glyph
// observations with their own boxes, and a ligature becomes one observation
// carrying all of its letters. Anything else stays an actual_text_disagreement
// gap.
//
// The /ActualText parameters are removed from the parsed page objects and not
// restored. Nothing later reads marks: the source text page was built before
// the removal, rendering ignores marks, and the page's parsed objects are
// discarded when the page closes without being saved.
func acceptVerifiedActualText(ctx context.Context, instance pdfium.Pdfium, page requests.Page,
	textPage references.FPDF_TEXTPAGE, glyphs []nativeGlyphObservation) ([]nativeGlyphObservation, error) {
	runs := actualTextRuns(glyphs)
	if len(runs) == 0 {
		return glyphs, nil
	}
	actual := make(map[nativeObjectKey]string, len(runs))
	for key, run := range runs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		substituted, err := substitutedText(instance, textPage, run)
		if err != nil {
			return nil, err
		}
		value, ok, err := removeActualText(instance, glyphs[run.start].object)
		if err != nil {
			return nil, err
		}
		// PDFium must have produced exactly this object's /ActualText.
		if ok && substituted == value {
			actual[key] = value
		}
	}
	if len(actual) == 0 {
		return glyphs, nil
	}
	own, err := objectGlyphs(ctx, instance, page, actual)
	if err != nil {
		return nil, err
	}
	replacements := make(map[int][]nativeGlyphObservation, len(own))
	for key, observed := range own {
		var text strings.Builder
		for _, glyph := range observed {
			// The line break added for a wrapped hyphen is outside the object.
			if glyph.Text == "-\n" {
				text.WriteByte('-')
			} else {
				text.WriteString(glyph.Text)
			}
		}
		if text.String() == actual[key] {
			replacements[runs[key].start] = observed
		}
	}
	if len(replacements) == 0 {
		return glyphs, nil
	}
	result := make([]nativeGlyphObservation, 0, len(glyphs))
	for index := 0; index < len(glyphs); index++ {
		replacement, ok := replacements[index]
		if !ok {
			result = append(result, glyphs[index])
			continue
		}
		result = append(result, replacement...)
		index = runs[glyphs[index].objectKey].end - 1
	}
	return result, nil
}

type actualTextRun struct{ start, end int }

// actualTextRuns finds each object whose characters were all refused for
// /ActualText and appear as one contiguous run.
func actualTextRuns(glyphs []nativeGlyphObservation) map[nativeObjectKey]actualTextRun {
	runs := map[nativeObjectKey]actualTextRun{}
	split := map[nativeObjectKey]bool{}
	for index, glyph := range glyphs {
		if glyph.object == "" {
			continue
		}
		run, seen := runs[glyph.objectKey]
		switch {
		case glyph.GapReason != "actual_text_disagreement":
			split[glyph.objectKey] = true
		case !seen:
			runs[glyph.objectKey] = actualTextRun{start: index, end: index + 1}
		case run.end == index:
			run.end++
			runs[glyph.objectKey] = run
		default:
			split[glyph.objectKey] = true
		}
	}
	for key := range split {
		delete(runs, key)
	}
	return runs
}

func substitutedText(instance pdfium.Pdfium, textPage references.FPDF_TEXTPAGE, run actualTextRun) (string, error) {
	var text strings.Builder
	for index := run.start; index < run.end; index++ {
		value, err := instance.FPDFText_GetUnicode(&requests.FPDFText_GetUnicode{TextPage: textPage, Index: index})
		if err != nil {
			return "", fmt.Errorf("read native ActualText character: %w", err)
		}
		if value.Unicode == 0 || value.Unicode > utf8.MaxRune || value.Unicode >= 0xd800 && value.Unicode <= 0xdfff {
			return "", nil
		}
		char, err := nativeTextRune(instance, textPage, index, rune(value.Unicode))
		if err != nil {
			return "", err
		}
		text.WriteRune(char)
	}
	return text.String(), nil
}

// removeActualText removes the object's only /ActualText and returns it. An
// object with several /ActualText values, or a value PDFium cannot read as a
// string, is left unverified.
func removeActualText(instance pdfium.Pdfium, object references.FPDF_PAGEOBJECT) (string, bool, error) {
	marks, err := instance.FPDFPageObj_CountMarks(&requests.FPDFPageObj_CountMarks{PageObject: object})
	if err != nil {
		return "", false, fmt.Errorf("count native text marks: %w", err)
	}
	var found []references.FPDF_PAGEOBJECTMARK
	for i := range marks.Count {
		mark, err := instance.FPDFPageObj_GetMark(&requests.FPDFPageObj_GetMark{PageObject: object, Index: uint64(i)})
		if err != nil {
			return "", false, fmt.Errorf("read native text mark: %w", err)
		}
		params, err := instance.FPDFPageObjMark_CountParams(&requests.FPDFPageObjMark_CountParams{PageObjectMark: mark.Mark})
		if err != nil {
			return "", false, fmt.Errorf("count native text mark parameters: %w", err)
		}
		for j := range params.Count {
			key, err := instance.FPDFPageObjMark_GetParamKey(&requests.FPDFPageObjMark_GetParamKey{PageObjectMark: mark.Mark, Index: uint64(j)})
			if err != nil {
				return "", false, fmt.Errorf("read native text mark parameter: %w", err)
			}
			if key.Key == "ActualText" {
				found = append(found, mark.Mark)
			}
		}
	}
	if len(found) != 1 {
		return "", false, nil
	}
	kind, err := instance.FPDFPageObjMark_GetParamValueType(&requests.FPDFPageObjMark_GetParamValueType{PageObjectMark: found[0], Key: "ActualText"})
	if err != nil {
		return "", false, fmt.Errorf("read native ActualText type: %w", err)
	}
	if kind.ValueType != enums.FPDF_OBJECT_TYPE_STRING {
		return "", false, nil
	}
	value, err := instance.FPDFPageObjMark_GetParamStringValue(&requests.FPDFPageObjMark_GetParamStringValue{PageObjectMark: found[0], Key: "ActualText"})
	if err != nil {
		return "", false, fmt.Errorf("read native ActualText: %w", err)
	}
	if value.Value == "" || !utf8.ValidString(value.Value) {
		return "", false, nil
	}
	if _, err := instance.FPDFPageObjMark_RemoveParam(&requests.FPDFPageObjMark_RemoveParam{PageObject: object, PageObjectMark: found[0], Key: "ActualText"}); err != nil {
		return "", false, fmt.Errorf("remove native ActualText: %w", err)
	}
	return value.Value, true, nil
}

// objectGlyphs inspects the claimed objects' characters on a fresh text page
// built without their /ActualText. An object with any refused glyph is
// omitted, and each ligature glyph carries all of its letters.
func objectGlyphs(ctx context.Context, instance pdfium.Pdfium, page requests.Page,
	claims map[nativeObjectKey]string) (_ map[nativeObjectKey][]nativeGlyphObservation, resultErr error) {
	loaded, err := instance.FPDFText_LoadPage(&requests.FPDFText_LoadPage{Page: page})
	if err != nil {
		return nil, fmt.Errorf("load native glyph text page: %w", err)
	}
	defer func() {
		_, closeErr := instance.FPDFText_ClosePage(&requests.FPDFText_ClosePage{TextPage: loaded.TextPage})
		resultErr = errors.Join(resultErr, closeErr)
	}()
	count, err := instance.FPDFText_CountChars(&requests.FPDFText_CountChars{TextPage: loaded.TextPage})
	if err != nil {
		return nil, fmt.Errorf("count native glyph text: %w", err)
	}
	glyphs := make(map[nativeObjectKey][]nativeGlyphObservation, len(claims))
	refused := map[nativeObjectKey]bool{}
	actualText := map[references.FPDF_PAGEOBJECT]bool{}
	for index := range count.Count {
		if index&1023 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		glyph, object, key, err := inspectNativeGlyph(instance, loaded.TextPage, index, actualText)
		if err != nil {
			return nil, err
		}
		if object == "" {
			continue
		}
		if _, ok := claims[key]; !ok {
			continue
		}
		if glyph.GapReason != "" || glyph.Text == "" {
			refused[key] = true
			continue
		}
		glyph.Text = latinLigatures.Replace(glyph.Text)
		// PDFium reports each letter of a ligature with the whole glyph's box.
		// One observation per glyph keeps those letters from hiding each
		// other's ink.
		if previous := glyphs[key]; len(previous) > 0 && previous[len(previous)-1].Bounds == glyph.Bounds {
			previous[len(previous)-1].Text += glyph.Text
			continue
		}
		glyphs[key] = append(glyphs[key], nativeGlyphObservation{NativeGlyph: glyph, object: object, objectKey: key})
	}
	for key := range refused {
		delete(glyphs, key)
	}
	return glyphs, nil
}
