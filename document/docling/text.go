package docling

import (
	"slices"
	"strings"
	"unicode"

	"go.kenn.io/docbank/document"
)

type doclingText struct {
	Label    string              `json:"label"`
	Marker   string              `json:"marker"`
	Text     string              `json:"text"`
	Prov     []doclingProvenance `json:"prov"`
	Children []doclingRef        `json:"children"`
}

// prefix is what Docling keeps beside an item's text: whether a box is ticked,
// or the number of a list item. A marker without a letter or digit is a bullet.
func (item doclingText) prefix() string {
	switch item.Label {
	case "checkbox_selected":
		return "[x] "
	case "checkbox_unselected":
		return "[ ] "
	case "list_item":
		if strings.ContainsFunc(item.Marker, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
			return item.Marker + " "
		}
	}
	return ""
}

// markdown writes text of the item as Markdown that keeps every character.
func (item doclingText) markdown(text string) string {
	if item.Label == "code" {
		return document.LiteralMarkdown(text)
	}
	return document.EscapeRenditionText(strings.TrimSpace(text))
}

type pagePart struct {
	page int64
	text string
}

// pageParts gives each page its part of a text that Docling joined across a
// page break. Docling records a character span for each page before it removes
// a hyphen at the break, so only the lengths of the spans are used, counted from
// the end of the text. When a hyphen was removed, a word at the break stays whole
// on the first page. It reports false when the text cannot be divided between
// its pages.
func (item doclingText) pageParts() ([]pagePart, bool) {
	if len(item.Prov) == 0 || slices.ContainsFunc(item.Prov, func(p doclingProvenance) bool { return p.PageNo < 1 }) {
		return nil, false
	}
	if page, ok := singlePage(item.Prov); ok {
		return []pagePart{{page: page, text: item.Text}}, true
	}
	text := []rune(item.Text)
	last := item.Prov[len(item.Prov)-1].Charspan
	hyphenRemoved := len(last) == 2 && last[1] > len(text)
	var parts []pagePart
	end, cursor := len(text), len(text)
	for index := len(item.Prov) - 1; index > 0; index-- {
		span := item.Prov[index].Charspan
		if len(span) != 2 || span[1] <= span[0] || span[1]-span[0] >= cursor {
			return nil, false
		}
		start := cursor - (span[1] - span[0])
		if item.Prov[index].PageNo != item.Prov[index-1].PageNo {
			cut := start
			for hyphenRemoved && cut < end && !unicode.IsSpace(text[cut-1]) && !unicode.IsSpace(text[cut]) {
				cut++
			}
			if cut == end {
				cut = start // No space marks a word here, so keep Docling's break.
			}
			parts = append(parts, pagePart{page: item.Prov[index].PageNo, text: string(text[cut:end])})
			end = cut
		}
		cursor = start
		if unicode.IsSpace(text[cursor-1]) {
			cursor--
		}
	}
	parts = append(parts, pagePart{page: item.Prov[0].PageNo, text: string(text[:end])})
	slices.Reverse(parts)
	return parts, true
}
