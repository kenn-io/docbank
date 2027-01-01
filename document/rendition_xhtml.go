package document

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/net/html"
)

// ErrRenditionXHTMLBudget means XHTML could not be normalized completely within its limits.
var ErrRenditionXHTMLBudget = errors.New("XHTML rendition exceeds its work or output limit")

// RenditionMarkdownFromXHTML converts a complete UTF-8 XML document to bounded Markdown.
func RenditionMarkdownFromXHTML(source []byte, maxRunes int) (string, error) {
	return renditionMarkdownFromXHTMLWithAttrLimit(source, maxRunes, maxRenditionXHTMLAttributes)
}

func renditionMarkdownFromXHTMLWithAttrLimit(source []byte, maxRunes, maxAttributes int) (string, error) {
	// The public EPUB converter has no caller context.
	return renditionMarkdownFromXHTML(context.Background(), source, maxRunes, maxAttributes, false)
}

func renditionMarkdownFromXHTML(ctx context.Context, source []byte, maxRunes, maxAttributes int, web bool) (string, error) {
	if maxRunes < 0 || len(source) > 100<<20 {
		return "", ErrRenditionXHTMLBudget
	}
	if !utf8.Valid(source) {
		return "", errors.New("XHTML must be UTF-8")
	}
	if err := checkRenditionXHTMLAttributeBoundWithLimit(source, maxAttributes); err != nil {
		return "", err
	}
	maxRunes = min(maxRunes, maxEvidenceTextBytes)
	writer, budget := boundedRenditionWriter(len(source), maxRunes)
	source = bytes.TrimPrefix(source, []byte{0xef, 0xbb, 0xbf})
	decoder := newRenditionXMLDecoder(source, web)
	var listCounts map[int64]int
	depth, roots, skipped := 0, 0, 0
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", errors.New("XHTML XML is invalid or uses an unsupported encoding")
		}
		if !writer.charge(1) {
			return "", ErrRenditionXHTMLBudget
		}
		switch token := token.(type) {
		case xml.StartElement:
			if depth == 0 {
				roots++
				validNamespace := token.Name.Space == "http://www.w3.org/1999/xhtml" || web && token.Name.Space == ""
				if roots != 1 || token.Name.Local != "html" || !validNamespace {
					return "", errors.New("XHTML requires one XHTML html root")
				}
			}
			depth++
			if depth > maxRenditionInlineDepth {
				return "", ErrRenditionXHTMLBudget
			}
			if skipped > 0 || token.Name.Local == "head" || web && hiddenXHTMLElement(token) {
				skipped++
				continue
			}
			converted := html.Token{Data: token.Name.Local}
			if web {
				converted.Data = webTag(converted.Data)
			}
			for _, attr := range token.Attr {
				if web && (attr.Name.Space != "" || !webAttribute(converted.Data, attr.Name.Local)) {
					continue
				}
				if !writer.charge(int64(len(attr.Name.Local)) + int64(len(attr.Value)) + 2*int64(unsafe.Sizeof(html.Attribute{}))) {
					return "", ErrRenditionXHTMLBudget
				}
				converted.Attr = append(converted.Attr, html.Attribute{Key: attr.Name.Local, Val: attr.Value})
			}
			if web && hiddenWebTag(converted.Data, converted.Attr) {
				skipped = 1
				continue
			}
			if !web {
				writer.startTag(converted, 0, false)
			} else if frame := writer.startWebTag(converted); frame != nil {
				if listCounts == nil {
					listCounts, err = countXHTMLListItems(ctx, source)
					if err != nil {
						return "", err
					}
				}
				frame.next = strconv.Itoa(listCounts[decoder.InputOffset()])
			}
		case xml.EndElement:
			depth--
			if skipped > 0 {
				skipped--
				continue
			}
			if web {
				writer.endWebTag(webTag(token.Name.Local))
			} else {
				writer.endTag(token.Name.Local)
			}
		case xml.CharData:
			if depth == 0 && len(bytes.TrimSpace(token)) > 0 {
				return "", errors.New("XHTML has text outside its root")
			}
			if skipped == 0 && writer.skipDepth == 0 {
				if !writer.charge(int64(len(token))) {
					return "", ErrRenditionXHTMLBudget
				}
				writer.writeText(canonicalEvidenceString(string(token)))
			}
		}
		if writer.work.exceeded || writer.linkDepthTruncated {
			return "", ErrRenditionXHTMLBudget
		}
	}
	if roots != 1 || depth != 0 {
		return "", errors.New("XHTML document is incomplete")
	}
	return writer.boundedMarkdown(budget, maxRunes)
}

func newRenditionXMLDecoder(source []byte, web bool) *xml.Decoder {
	decoder := xml.NewDecoder(bytes.NewReader(source))
	decoder.Entity = xml.HTMLEntity
	if web {
		// The archive reader already decoded the page to UTF-8.
		decoder.CharsetReader = func(_ string, body io.Reader) (io.Reader, error) { return body, nil }
	}
	return decoder
}

func hiddenXHTMLElement(element xml.StartElement) bool {
	for _, attr := range element.Attr {
		if attr.Name.Local == "hidden" {
			return true
		}
	}
	return false
}

// Count direct children by the byte offset of each opening ol tag. One
// extra pass avoids rescanning a nested list for each of its ancestors.
func countXHTMLListItems(ctx context.Context, source []byte) (map[int64]int, error) {
	decoder := newRenditionXMLDecoder(source, true)
	counts := make(map[int64]int)
	var lists [maxRenditionInlineDepth + 1]int64
	depth := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return counts, nil
		}
		if err != nil {
			return nil, errors.New("invalid XHTML list")
		}
		switch token := token.(type) {
		case xml.StartElement:
			if depth == maxRenditionInlineDepth {
				return nil, ErrRenditionXHTMLBudget
			}
			if token.Name.Local == "li" && lists[depth] != 0 && !hiddenXHTMLElement(token) {
				counts[lists[depth]]++
			}
			depth++
			if token.Name.Local == "ol" {
				lists[depth] = decoder.InputOffset()
			}
		case xml.EndElement:
			lists[depth] = 0
			depth--
		}
	}
}

func boundedRenditionWriter(sourceBytes, maxRunes int) (renditionHTMLWriter, int64) {
	inlineAllocation := int64(unsafe.Sizeof(renditionInline{}))
	inlineAllowance := 4*inlineAllocation + 4
	budget := min(int64(100<<20), int64(sourceBytes)+(int64(maxRunes)+1)*inlineAllowance)
	writer := renditionHTMLWriter{maxLinkChars: renditionMaxLinkChars, work: &renditionXHTMLWork{remaining: budget}}
	return writer, budget
}

func (w *renditionHTMLWriter) boundedMarkdown(budget int64, maxRunes int) (string, error) {
	w.finalize()
	canonicalizeRenditionBlocks(w.blocks)
	if w.work.exceeded || !renditionXHTMLSerializationFits(w.blocks, budget) {
		return "", ErrRenditionXHTMLBudget
	}
	text, truncated := serializeRenditionBlocks(w.blocks, maxRunes)
	text = canonicalEvidenceString(text)
	if truncated || len(text) > maxEvidenceTextBytes || utf8.RuneCountInString(text) > maxRunes {
		return "", ErrRenditionXHTMLBudget
	}
	return text, nil
}

const maxRenditionXHTMLAttributes = 1 << 18

func checkRenditionXHTMLAttributeBoundWithLimit(source []byte, maxAttributes int) error {
	for index := 0; index < len(source); {
		if source[index] != '<' || index+1 >= len(source) {
			index++
			continue
		}
		if bytes.HasPrefix(source[index:], []byte("<!--")) {
			index += len("<!--")
			for index+2 < len(source) && !bytes.Equal(source[index:index+3], []byte("-->")) {
				index++
			}
			index += min(3, len(source)-index)
			continue
		}
		if bytes.HasPrefix(source[index:], []byte("<![CDATA[")) {
			index += len("<![CDATA[")
			for index+2 < len(source) && !bytes.Equal(source[index:index+3], []byte("]]>")) {
				index++
			}
			index += min(3, len(source)-index)
			continue
		}
		if source[index+1] == '?' {
			index += 2
			for index+1 < len(source) && (source[index] != '?' || source[index+1] != '>') {
				index++
			}
			index += min(2, len(source)-index)
			continue
		}
		if source[index+1] == '!' {
			if !bytes.HasPrefix(source[index:], []byte("<!DOCTYPE")) {
				return errors.New("unsupported XHTML directive")
			}
			index++
			quote := byte(0)
			for index < len(source) {
				if quote == 0 && bytes.HasPrefix(source[index:], []byte("<!--")) {
					index += len("<!--")
					for index+2 < len(source) && !bytes.Equal(source[index:index+3], []byte("-->")) {
						index++
					}
					index += min(3, len(source)-index)
					continue
				}
				character := source[index]
				if quote != 0 {
					if character == quote {
						quote = 0
					}
				} else if character == '\'' || character == '"' {
					quote = character
				} else if character == '<' {
					return errors.New("XHTML DOCTYPE contains unsupported markup")
				} else if character == '[' {
					return errors.New("XHTML internal DTD subsets are unsupported")
				} else if character == '>' {
					index++
					break
				}
				index++
			}
			continue
		}
		if source[index+1] == '/' {
			index++
			for index < len(source) && source[index] != '>' {
				index++
			}
			index += min(1, len(source)-index)
			continue
		}

		index++
		attributes := 0
		quote := byte(0)
		for index < len(source) {
			character := source[index]
			if quote != 0 {
				if character == quote {
					quote = 0
				}
			} else if character == '\'' || character == '"' {
				quote = character
			} else if character == '=' {
				attributes++
				if attributes > maxAttributes {
					return ErrRenditionXHTMLBudget
				}
			} else if character == '>' {
				index++
				break
			}
			index++
		}
	}
	return nil
}

func canonicalizeRenditionBlocks(blocks []renditionBlock) {
	for index := range blocks {
		blocks[index].code = canonicalEvidenceString(blocks[index].code)
		blocks[index].inlines = canonicalizeRenditionInlines(blocks[index].inlines)
		for rowIndex := range blocks[index].rows {
			for cellIndex := range blocks[index].rows[rowIndex] {
				blocks[index].rows[rowIndex][cellIndex] = canonicalizeRenditionInlines(blocks[index].rows[rowIndex][cellIndex])
			}
		}
		if blocks[index].list == nil {
			continue
		}
		for itemIndex := range blocks[index].list.items {
			canonicalizeRenditionBlocks(blocks[index].list.items[itemIndex].blocks)
		}
	}
}

func canonicalizeRenditionInlines(values []renditionInline) []renditionInline {
	result := values[:0]
	var text strings.Builder
	flushText := func() {
		if text.Len() == 0 {
			return
		}
		result = append(result, renditionInline{kind: renditionText, text: canonicalEvidenceString(text.String())})
		text.Reset()
	}
	for _, value := range values {
		if value.kind == renditionText {
			text.WriteString(value.text)
			continue
		}
		flushText()
		if value.kind == renditionInlineCode {
			value.text = canonicalEvidenceString(value.text)
		} else {
			value.children = canonicalizeRenditionInlines(value.children)
		}
		result = append(result, value)
	}
	flushText()
	return result
}

type renditionXHTMLWork struct {
	remaining int64
	exceeded  bool
}

func (w *renditionHTMLWriter) charge(amount int64) bool {
	if w.work == nil {
		return true
	}
	if amount > w.work.remaining {
		w.work.exceeded = true
		return false
	}
	w.work.remaining -= amount
	return true
}

// Bound rectangular table padding and temporary serialization before allocation.
func renditionXHTMLSerializationFits(blocks []renditionBlock, budget int64) bool {
	var inlines func([]renditionInline) int64
	inlines = func(values []renditionInline) int64 {
		var size int64
		for _, value := range values {
			size += int64(len(value.text))
			switch value.kind {
			case renditionText:
				for _, r := range value.text {
					if isMarkdownASCIIPunctuation(r) {
						size++
					}
				}
			case renditionInlineCode:
				size += 2*int64(maxBacktickRun(value.text)+1) + 4 + int64(strings.Count(value.text, "|"))
			case renditionLinkInline:
				size += int64(len(value.destination)) + 8 + inlines(value.children)
			}
		}
		return size
	}
	var cost func([]renditionBlock, int) int64
	cost = func(blocks []renditionBlock, indent int) int64 {
		var total int64
		for _, block := range blocks {
			total += 16 + int64(indent)*int64(3+strings.Count(block.code, "\n")+len(block.rows)) + inlines(block.inlines)
			if block.kind == renditionCodeBlock {
				total += int64(len(block.code) + len(block.language) + 3 + 2*max(3, maxBacktickRun(block.code)+1))
			}
			columns := 0
			for _, row := range block.rows {
				columns = max(columns, len(row))
				for _, cell := range row {
					total += inlines(cell)
				}
			}
			total += int64(len(block.rows)+1) * (int64(columns)*6 + 3)
			if block.list != nil {
				for _, item := range block.list.items {
					total += cost(item.blocks, indent+maxOrderedListMarkerDigits+4) + int64(len(block.list.start)) + 16
				}
			}
			if total > budget {
				return total
			}
		}
		return total
	}
	return cost(blocks, 0) <= budget
}
