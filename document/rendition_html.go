package document

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html"
)

// RenditionMarkdownFromHTML extracts static body text from a decoded web page.
// Only tag names, list numbering, and text reach the bounded Markdown writer. In particular,
// event handlers, resource URLs and link destinations never enter evidence.
func RenditionMarkdownFromHTML(ctx context.Context, source []byte, xhtml bool, maxRunes int) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if xhtml {
		return renditionMarkdownFromXHTML(ctx, source, maxRunes, maxRenditionXHTMLAttributes, true)
	}
	if maxRunes < 0 || len(source) > 100<<20 {
		return "", ErrRenditionXHTMLBudget
	}
	if !utf8.Valid(source) || bytes.IndexByte(source, 0) >= 0 {
		return "", errors.New("HTML must be UTF-8 without NUL")
	}
	maxRunes = min(maxRunes, maxEvidenceTextBytes)
	writer, budget := boundedRenditionWriter(len(source), maxRunes)
	page, err := webHTMLForParsing(ctx, source, 1<<20)
	if err != nil {
		return "", err
	}
	root, err := html.Parse(bytes.NewReader(page))
	if err != nil {
		return "", fmt.Errorf("parse web page: %w", err)
	}
	if err := writer.walkWebHTML(ctx, root); err != nil {
		return "", err
	}
	return writer.boundedMarkdown(budget, maxRunes)
}

// Standalone tokenizers don't know when a self-closing script, style, or
// title belongs to SVG. Leave raw text handling to html.Parse in both passes
// so the budget counts the same tokens the second pass writes.
func nextWebToken(z *html.Tokenizer) html.TokenType {
	kind := z.Next()
	if kind == html.SelfClosingTagToken {
		z.NextIsNotRawText()
	}
	return kind
}

// html.Parse reconstructs open formatting elements across implied block ends.
// Only keep that behavior for names that can carry hidden across a boundary.
// With only hidden retained, the parser keeps at most three identical entries
// per name and visibility in the active formatting list between markers.
func webHTMLForParsing(ctx context.Context, source []byte, limit int) ([]byte, error) {
	hidden := make(map[string]bool)
	z := html.NewTokenizer(bytes.NewReader(source))
	cost := 0
	for nextWebToken(z) != html.ErrorToken {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		tag, more := z.TagName()
		cost++
		for more {
			var key []byte
			key, _, more = z.TagAttr()
			cost++
			if string(key) == "hidden" && isHTMLFormattingTag(string(tag)) {
				hidden[string(tag)] = true
			}
		}
		if cost > limit/(1+6*len(hidden)) {
			return nil, ErrRenditionXHTMLBudget
		}
	}
	if !errors.Is(z.Err(), io.EOF) {
		return nil, z.Err()
	}

	var page bytes.Buffer
	page.Grow(len(source))
	z = html.NewTokenizer(bytes.NewReader(source))
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		switch kind := nextWebToken(z); kind {
		case html.ErrorToken:
			if errors.Is(z.Err(), io.EOF) {
				return page.Bytes(), nil
			}
			return nil, z.Err()
		case html.CommentToken, html.DoctypeToken:
			continue
		case html.TextToken:
			page.WriteString(html.EscapeString(string(z.Text())))
		case html.StartTagToken, html.SelfClosingTagToken, html.EndTagToken:
			name, more := z.TagName()
			token := html.Token{Type: kind, Data: string(name)}
			if isHTMLFormattingTag(token.Data) && !hidden[token.Data] {
				continue
			}
			var reversed bool
			for more {
				var key, val []byte
				key, val, more = z.TagAttr()
				if string(key) == "hidden" {
					token.Attr = append(token.Attr, html.Attribute{Key: "hidden"})
					// No other attribute matters on a hidden element.
					break
				}
				if token.Data == "ol" && string(key) == "reversed" {
					reversed = true
				} else if len(token.Attr) == 0 && webAttribute(token.Data, string(key)) {
					token.Attr = append(token.Attr, html.Attribute{Key: string(key), Val: string(val)})
				}
			}
			if reversed {
				token.Attr = append(token.Attr, html.Attribute{Key: "reversed"})
			}
			// Unlike raw text elements, pre decodes the escapes added above.
			if token.Data == "xmp" || token.Data == "plaintext" {
				token.Data = "pre"
			}
			page.WriteString(token.String())
		}
	}
}

func webAttribute(tag, key string) bool {
	return tag == "ol" && (key == "start" || key == "reversed") || tag == "li" && key == "value" || tag == "template" && key == "shadowmode" || tag == "dialog" && key == "open"
}

// Return the list frame if a countdown needs its item count as the start.
func (w *renditionHTMLWriter) startWebTag(token html.Token) *renditionListFrame {
	depth := len(w.lists)
	w.startTag(token, 0, false)
	if token.Data != "ol" || len(w.lists) == depth {
		return nil
	}
	frame := &w.lists[depth]
	frame.signed = true
	var start string
	for _, attr := range token.Attr {
		switch attr.Key {
		case "reversed":
			frame.reversed = true
		case "start":
			start, _ = listOrdinal(attr.Val, true)
		}
	}
	if start != "" {
		frame.next = start
	} else if frame.reversed {
		return frame
	}
	return nil
}

func listOrdinal(value string, signed bool) (string, bool) {
	digits, negative := strings.CutPrefix(strings.TrimSpace(value), "-")
	if !negative {
		return canonicalNonnegativeDecimal(value)
	}
	if !signed || digits == "" || digits[0] < '0' || digits[0] > '9' {
		return "", false
	}
	n, ok := canonicalNonnegativeDecimal(digits)
	if !ok || n == "0" {
		return n, ok
	}
	return "-" + n, true
}

// isHTMLFormattingTag matches the HTML5 active formatting elements that
// html.Parse reconstructs across block boundaries.
func isHTMLFormattingTag(tag string) bool {
	switch tag {
	case "a", "b", "big", "code", "em", "font", "i", "nobr", "s", "small", "strike", "strong", "tt", "u":
		return true
	}
	return false
}

// Forms can wrap the entire page. Treat the wrapper as a block while leaving
// its controls out. Other Markdown and EPUB inputs retain their own form policy.
func webTag(tag string) string {
	if tag == "form" {
		return "div"
	}
	return tag
}

func hiddenWebTag(tag string, attrs []html.Attribute) bool {
	for _, attr := range attrs {
		if attr.Key == "hidden" {
			return true
		}
	}
	switch tag {
	case "dialog":
		for _, attr := range attrs {
			if attr.Key == "open" {
				return false
			}
		}
		return true
	case "template":
		// Chromium saves rendered shadow roots as otherwise inert templates.
		for _, attr := range attrs {
			if attr.Key == "shadowmode" {
				mode := strings.ToLower(attr.Val)
				return mode != "open" && mode != "closed"
			}
		}
		return true
	case "head", "title", "noscript", "canvas", "noembed", "noframes", "progress", "meter", "option", "optgroup", "datalist":
		return true
	}
	return isRenditionActiveHTML(tag)
}

// Separate trailing text from a block, even when a table cell flattens it.
func (w *renditionHTMLWriter) endWebTag(tag string) {
	w.endTag(tag)
	if isHTMLBlockElement(tag) || tag == "li" || len(tag) == 2 && tag[0] == 'h' && tag[1] >= '1' && tag[1] <= '6' {
		w.startBlock(renditionParagraph, 0)
	}
}

func (w *renditionHTMLWriter) walkWebHTML(ctx context.Context, node *html.Node) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !w.charge(1) || w.work.exceeded || w.linkDepthTruncated {
		return ErrRenditionXHTMLBudget
	}
	switch node.Type {
	case html.TextNode:
		w.writeText(node.Data)
		return nil
	case html.ElementNode:
		tag := webTag(node.Data)
		if hiddenWebTag(tag, node.Attr) {
			return nil
		}
		if frame := w.startWebTag(html.Token{Data: tag, Attr: node.Attr}); frame != nil {
			count := 0
			for child := node.FirstChild; child != nil; child = child.NextSibling {
				if child.Type == html.ElementNode && child.Data == "li" && !hiddenWebTag(child.Data, child.Attr) {
					count++
				}
			}
			frame.next = strconv.Itoa(count)
		}
		defer w.endWebTag(tag)
	case html.DocumentNode:
	default:
		return nil
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if err := w.walkWebHTML(ctx, child); err != nil {
			return err
		}
	}
	return nil
}
