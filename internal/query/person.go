package query

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// PersonNameMatchesAnywhere reports whether a typed name starts in a script
// written without spaces between words, so it can match inside a name.
func PersonNameMatchesAnywhere(prefix string) bool {
	first, _ := utf8.DecodeRuneInString(prefix)
	return unicode.In(first, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul) && unicode.IsLetter(first)
}

// PersonNameStartsWithWord matches a literal prefix at word starts in a folded name.
// Letters, numbers, and combining marks belong to the same word.
func PersonNameStartsWithWord(name, prefix string) bool {
	if prefix == "" {
		return true
	}
	// A name holding NUL keeps to word starts, as PostgreSQL's byte search does.
	if PersonNameMatchesAnywhere(prefix) && !strings.ContainsRune(name, 0) {
		return strings.Contains(name, prefix)
	}
	wordStart := true
	for offset, r := range name {
		if wordStart && strings.HasPrefix(name[offset:], prefix) {
			return true
		}
		wordStart = !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.IsMark(r)
	}
	return false
}
