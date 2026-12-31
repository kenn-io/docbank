package document

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html"
)

// RenditionMarkdownFromHTML extracts static body text from a decoded web page.
// Only tag names and text reach the bounded Markdown writer. In particular,
// event handlers, resource URLs and link destinations never enter evidence.
// XHTML allows self-closing non-void tags. In HTML, <script/> still opens a script.
func RenditionMarkdownFromHTML(ctx context.Context, source []byte, xhtml bool, maxRunes int) (string, error) {
	if maxRunes < 0 || len(source) > 100<<20 {
		return "", ErrRenditionXHTMLBudget
	}
	if !utf8.Valid(source) || bytes.IndexByte(source, 0) >= 0 {
		return "", errors.New("HTML must be UTF-8 without NUL")
	}
	maxRunes = min(maxRunes, maxEvidenceTextBytes)
	writer, budget := boundedRenditionWriter(len(source), maxRunes)
	z := html.NewTokenizer(bytes.NewReader(source))
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if !writer.charge(1) || writer.work.exceeded || len(writer.lists) > maxRenditionInlineDepth || writer.linkDepthTruncated {
			return "", ErrRenditionXHTMLBudget
		}
		kind := z.Next()
		switch kind {
		case html.CommentToken, html.DoctypeToken:
			continue
		case html.ErrorToken:
			if errors.Is(z.Err(), io.EOF) {
				return writer.boundedMarkdown(budget, maxRunes)
			}
			return "", z.Err()
		case html.TextToken:
			if writer.skipDepth == 0 {
				text := z.Text()
				if !writer.charge(int64(len(text))) {
					return "", ErrRenditionXHTMLBudget
				}
				writer.writeText(string(text))
			}
		case html.StartTagToken, html.SelfClosingTagToken, html.EndTagToken:
			name, more := z.TagName()
			tag := string(name)
			if _, local, ok := strings.Cut(tag, ":"); ok {
				tag = local
			}
			if kind == html.EndTagToken {
				writer.endTag(tag)
				continue
			}
			if xhtml && kind == html.SelfClosingTagToken {
				z.NextIsNotRawText()
			}
			hidden := tag == "head" || tag == "title" || tag == "template" || tag == "noscript"
			for more && !hidden {
				key, _, next := z.TagAttr()
				hidden = string(key) == "hidden"
				more = next
			}
			if writer.skipDepth == 0 && hidden && !isHTMLVoidElement(tag) {
				writer.skipTag, writer.skipDepth = tag, 1
			} else {
				writer.startTag(html.Token{Data: tag}, 0, false)
			}
			if xhtml && kind == html.SelfClosingTagToken && !isHTMLVoidElement(tag) {
				writer.endTag(tag)
			}
		}
	}
}
