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

// acceptVerifiedActualText re-inspects characters refused only because their
// text object carries /ActualText. PDFium substitutes that text for the
// object's own characters, so it is accepted only when the object's glyphs,
// read through their font's Unicode map with the /ActualText removed, spell
// the same text after expanding Latin ligatures. A verified object then faces
// every other character check; anything else stays an
// actual_text_disagreement gap.
//
// The /ActualText parameters are removed from the parsed page objects and not
// restored. Nothing later reads marks: the source text page was built before
// the removal, rendering ignores marks, and the page's parsed objects are
// discarded when the page closes without being saved.
func acceptVerifiedActualText(ctx context.Context, instance pdfium.Pdfium, page requests.Page,
	textPage references.FPDF_TEXTPAGE, glyphs []nativeGlyphObservation) error {
	claims := map[nativeObjectKey]references.FPDF_PAGEOBJECT{}
	for _, glyph := range glyphs {
		if glyph.GapReason == "actual_text_disagreement" && glyph.object != "" {
			if _, ok := claims[glyph.objectKey]; !ok {
				claims[glyph.objectKey] = glyph.object
			}
		}
	}
	if len(claims) == 0 {
		return nil
	}
	verified, err := verifyActualText(ctx, instance, page, claims)
	if err != nil || len(verified) == 0 {
		return err
	}
	actualText := map[references.FPDF_PAGEOBJECT]bool{}
	substituted := map[nativeObjectKey]string{}
	var indexes []int
	for index := range glyphs {
		if glyphs[index].GapReason != "actual_text_disagreement" {
			continue
		}
		if _, ok := verified[glyphs[index].objectKey]; !ok {
			continue
		}
		glyph, object, key, err := inspectNativeGlyph(instance, textPage, index, actualText, verified)
		if err != nil {
			return err
		}
		glyphs[index] = nativeGlyphObservation{NativeGlyph: glyph, object: object, objectKey: key}
		indexes = append(indexes, index)
		substituted[key] += glyph.Text
	}
	// The characters PDFium produced must be exactly the verified text, so a
	// substitution that differs from its own /ActualText cannot pass.
	for _, index := range indexes {
		key := glyphs[index].objectKey
		if substituted[key] != verified[key] {
			glyphs[index].GapReason = "actual_text_disagreement"
			glyphs[index].Text = ""
		}
	}
	return nil
}

// verifyActualText returns each claimed object's /ActualText when the object's
// own glyphs spell it.
func verifyActualText(ctx context.Context, instance pdfium.Pdfium, page requests.Page,
	claims map[nativeObjectKey]references.FPDF_PAGEOBJECT) (map[nativeObjectKey]string, error) {
	actual := make(map[nativeObjectKey]string, len(claims))
	for key, object := range claims {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		value, ok, err := removeActualText(instance, object)
		if err != nil {
			return nil, err
		}
		if ok {
			actual[key] = value
		}
	}
	if len(actual) == 0 {
		return actual, nil
	}
	own, err := objectGlyphText(ctx, instance, page, actual)
	if err != nil {
		return nil, err
	}
	verified := make(map[nativeObjectKey]string, len(actual))
	for key, value := range actual {
		text, ok := own[key]
		if ok && text != "" && latinLigatures.Replace(text) == value {
			verified[key] = value
		}
	}
	return verified, nil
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

// objectGlyphText reads the claimed objects' characters from a fresh text page
// built without their /ActualText.
func objectGlyphText(ctx context.Context, instance pdfium.Pdfium, page requests.Page,
	claims map[nativeObjectKey]string) (_ map[nativeObjectKey]string, resultErr error) {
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
	text := make(map[nativeObjectKey]string, len(claims))
	unmapped := map[nativeObjectKey]bool{}
	for index := range count.Count {
		if index&1023 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		generated, err := instance.FPDFText_IsGenerated(&requests.FPDFText_IsGenerated{TextPage: loaded.TextPage, Index: index})
		if err != nil {
			return nil, fmt.Errorf("inspect generated native glyph: %w", err)
		}
		if generated.IsGenerated {
			continue
		}
		object, err := instance.FPDFText_GetTextObject(&requests.FPDFText_GetTextObject{TextPage: loaded.TextPage, Index: index})
		if err != nil || object.TextObject == "" {
			continue
		}
		key, err := nativeTextObjectKey(instance, object.TextObject)
		if err != nil {
			return nil, err
		}
		if _, ok := claims[key]; !ok {
			continue
		}
		mapping, err := instance.FPDFText_HasUnicodeMapError(&requests.FPDFText_HasUnicodeMapError{TextPage: loaded.TextPage, Index: index})
		if err != nil {
			return nil, fmt.Errorf("inspect native glyph Unicode mapping: %w", err)
		}
		value, err := instance.FPDFText_GetUnicode(&requests.FPDFText_GetUnicode{TextPage: loaded.TextPage, Index: index})
		if err != nil {
			return nil, fmt.Errorf("read native glyph Unicode: %w", err)
		}
		if mapping.HasUnicodeMapError || value.Unicode == 0 || value.Unicode > utf8.MaxRune ||
			value.Unicode >= 0xd800 && value.Unicode <= 0xdfff {
			// An unmappable glyph cannot confirm any text.
			unmapped[key] = true
			continue
		}
		text[key] += string(rune(value.Unicode))
	}
	for key := range unmapped {
		delete(text, key)
	}
	return text, nil
}
