package document

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"unicode/utf8"

	"golang.org/x/net/html"
)

// RenditionMarkdownFromHTML extracts static body text from a decoded web page.
// Only tag names and text reach the bounded Markdown writer. In particular,
// event handlers, resource URLs and link destinations never enter evidence.
func RenditionMarkdownFromHTML(ctx context.Context, source []byte, xhtml bool, maxRunes int) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if maxRunes < 0 || len(source) > 100<<20 {
		return "", ErrRenditionXHTMLBudget
	}
	if !utf8.Valid(source) || bytes.IndexByte(source, 0) >= 0 {
		return "", errors.New("HTML must be UTF-8 without NUL")
	}
	maxRunes = min(maxRunes, maxEvidenceTextBytes)
	writer, budget := boundedRenditionWriter(len(source), maxRunes)
	if xhtml {
		if err := writer.readWebXHTML(ctx, source); err != nil {
			return "", err
		}
	} else {
		if err := checkHTMLTreeBudget(ctx, source, 1<<18); err != nil {
			return "", err
		}
		// The browser's implied end tags decide where a hidden subtree ends.
		root, err := html.Parse(bytes.NewReader(source))
		if err != nil {
			return "", fmt.Errorf("parse web page: %w", err)
		}
		if err := writer.walkWebHTML(ctx, root); err != nil {
			return "", err
		}
	}
	return writer.boundedMarkdown(budget, maxRunes)
}

// Bound the number of objects a compact page can ask the DOM parser to build.
// A large script or style body is a single token, regardless of its text.
// HTML5 reconstructs open active formatting elements on each new block, so
// charge the current open formatting cost on every token that can trigger it.
func checkHTMLTreeBudget(ctx context.Context, source []byte, limit int) error {
	type openFormatting struct {
		tag  string
		cost int
	}
	var formatting []openFormatting
	formattingCost := 0
	z := html.NewTokenizer(bytes.NewReader(source))
	for left := limit; left >= 0; left-- {
		if err := ctx.Err(); err != nil {
			return err
		}
		switch z.Next() {
		case html.ErrorToken:
			if errors.Is(z.Err(), io.EOF) {
				return nil
			}
			return z.Err()
		case html.StartTagToken:
			rawTag, more := z.TagName()
			tag := string(rawTag)
			attrs := 0
			for more && left > 0 {
				_, _, more = z.TagAttr()
				attrs++
				left--
			}
			left -= formattingCost
			if left < 0 {
				return ErrRenditionXHTMLBudget
			}
			if isHTMLFormattingTag(tag) {
				cost := 1 + attrs
				formatting = append(formatting, openFormatting{tag: tag, cost: cost})
				formattingCost += cost
			}
		case html.SelfClosingTagToken:
			for _, more := z.TagName(); more && left > 0; left-- {
				_, _, more = z.TagAttr()
			}
			left -= formattingCost
			if left < 0 {
				return ErrRenditionXHTMLBudget
			}
		case html.EndTagToken:
			rawTag, _ := z.TagName()
			tag := string(rawTag)
			for i := len(formatting) - 1; i >= 0; i-- {
				if formatting[i].tag == tag {
					formattingCost -= formatting[i].cost
					formatting = append(formatting[:i], formatting[i+1:]...)
					break
				}
			}
		case html.TextToken:
			left -= formattingCost
			if left < 0 {
				return ErrRenditionXHTMLBudget
			}
		case html.CommentToken, html.DoctypeToken:
		}
	}
	return ErrRenditionXHTMLBudget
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

func hiddenWebTag(tag string) bool {
	switch tag {
	case "head", "title", "template", "noscript", "option", "optgroup", "datalist":
		return true
	}
	return isRenditionActiveHTML(tag)
}

func (w *renditionHTMLWriter) walkWebHTML(ctx context.Context, node *html.Node) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !w.charge(1) || w.work.exceeded || len(w.lists) > maxRenditionInlineDepth || w.linkDepthTruncated {
		return ErrRenditionXHTMLBudget
	}
	switch node.Type {
	case html.TextNode:
		w.writeText(node.Data)
		return nil
	case html.ElementNode:
		tag := webTag(node.Data)
		if hiddenWebTag(tag) {
			return nil
		}
		for _, attr := range node.Attr {
			if attr.Key == "hidden" {
				return nil
			}
		}
		w.startTag(html.Token{Data: tag}, 0, false)
		defer w.endTag(tag)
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

// XML tokenization preserves CDATA and respects self-closing tags such as
// <script/>. HTML treats the same spelling as the start of a script.
func (w *renditionHTMLWriter) readWebXHTML(ctx context.Context, source []byte) error {
	if err := checkRenditionXHTMLAttributeBoundWithLimit(source, maxRenditionXHTMLAttributes); err != nil {
		return err
	}
	decoder := xml.NewDecoder(bytes.NewReader(source))
	decoder.Entity = xml.HTMLEntity
	// The MIME decoder has already converted the body to UTF-8.
	decoder.CharsetReader = func(_ string, body io.Reader) (io.Reader, error) { return body, nil }
	depth, hidden := 0, 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("parse XHTML page: %w", err)
		}
		if !w.charge(1) || w.work.exceeded || w.linkDepthTruncated {
			return ErrRenditionXHTMLBudget
		}
		switch t := token.(type) {
		case xml.StartElement:
			depth++
			if depth > maxRenditionInlineDepth {
				return ErrRenditionXHTMLBudget
			}
			tag := webTag(t.Name.Local)
			if hidden != 0 || hiddenWebTag(tag) {
				hidden++
				continue
			}
			for _, attr := range t.Attr {
				if attr.Name.Local == "hidden" {
					hidden = 1
					break
				}
			}
			if hidden == 0 {
				w.startTag(html.Token{Data: tag}, 0, false)
			}
		case xml.EndElement:
			depth--
			if hidden > 0 {
				hidden--
			} else {
				w.endTag(webTag(t.Name.Local))
			}
		case xml.CharData:
			if hidden == 0 {
				w.writeText(string(t))
			}
		}
	}
}
