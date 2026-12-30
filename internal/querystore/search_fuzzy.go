package querystore

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/kit/search/fuzzy"
)

// ErrFuzzyQuery reports opt-in discovery without query text.
var ErrFuzzyQuery = errors.New("fuzzy search requires query text")

type FuzzyQuery struct {
	components [][]string
	rooted     bool
	Eligible   bool
}

type FuzzyRank struct{ Edits, Prefixes, Suffix int }

func (r FuzzyRank) less(other FuzzyRank) bool {
	if r.Edits != other.Edits {
		return r.Edits < other.Edits
	}
	if r.Prefixes != other.Prefixes {
		return r.Prefixes < other.Prefixes
	}
	return r.Suffix < other.Suffix
}

// ParseFuzzyQuery rejects only blank text. Text outside the supplemental
// syntax or bounds is ineligible, so ordinary search still answers it.
func ParseFuzzyQuery(raw string) (FuzzyQuery, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return FuzzyQuery{}, ErrFuzzyQuery
	}
	_, _, phrase := prepareSearch(raw)
	if phrase || len(raw) > 256 || !fuzzyASCII(raw) {
		return FuzzyQuery{}, nil
	}
	q := FuzzyQuery{rooted: strings.HasPrefix(raw, "/")}
	path := strings.Contains(raw, "/")
	parts := strings.Split(strings.TrimPrefix(raw, "/"), "/")
	if len(parts) > 8 {
		return FuzzyQuery{}, nil
	}
	count := 0
	for _, part := range parts {
		words := FuzzyWords(part)
		if part == "." || part == ".." || len(words) == 0 {
			return FuzzyQuery{}, nil
		}
		count += len(words)
		for _, word := range words {
			if len(word) > 64 {
				return FuzzyQuery{}, nil
			}
			q.Eligible = q.Eligible || len(word) >= 5
		}
		q.components = append(q.components, words)
	}
	if count > 16 {
		return FuzzyQuery{}, nil
	}
	q.Eligible = q.Eligible || path
	return q, nil
}

func fuzzyASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// FuzzyComparable admits non-ASCII spaces, punctuation and symbols, such as
// the narrow no-break space in macOS screenshot names. SQLite's unicode61
// tokenizer and FuzzyWords both split words there, so the FTS anchor still
// selects every name the matcher accepts. Non-ASCII letters, digits and
// private-use characters are FTS token characters, and unicode61 removes
// combining diacritics inside a word; FuzzyWords would split either case
// differently, so those names stay out of scope.
func FuzzyComparable(s string) bool {
	for _, r := range s {
		if r < utf8.RuneSelf {
			continue
		}
		if unicode.In(r, unicode.Letter, unicode.Number, unicode.Mark, unicode.Co) {
			return false
		}
	}
	return true
}

func fuzzyAlpha(r rune) bool { return r >= 'a' && r <= 'z' }

func FuzzyWords(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	})
}

// FuzzyAnchor: The anchor is a conservative superset: edited words keep their first
// character; short words must match cleanly. Every anchor is quoted literally.
func FuzzyAnchor(q FuzzyQuery) string {
	words := q.components[len(q.components)-1]
	anchors := make([]string, len(words))
	for i, w := range words {
		if len(w) >= 5 {
			anchors[i] = w[:1]
		} else {
			anchors[i] = w
		}
	}
	terms := make([]string, len(anchors))
	for i, a := range anchors {
		terms[i] = `"` + a + `"*`
	}
	return strings.Join(terms, " ")
}

// fuzzySuffixRulesOut reports whether the known root-first path suffix of a
// candidate whose full path exceeded a bound already proves it cannot match.
// An oversized ancestor stops the walk below a non-root node, and an exhausted
// walk leaves more components than any query has, so a rooted query never
// matches once the suffix is as long as the query. Otherwise the suffix must
// still match the query's trailing components within the edit budget.
func fuzzySuffixRulesOut(q FuzzyQuery, suffix []string) bool {
	if q.rooted && len(suffix) >= len(q.components) {
		return true
	}
	trailing := FuzzyQuery{components: q.components[max(0, len(q.components)-len(suffix)):]}
	_, ok := MatchFuzzyComponents(trailing, suffix)
	return !ok
}

func MatchFuzzyComponents(q FuzzyQuery, components []string) (FuzzyRank, bool) {
	if len(q.components) == 0 || len(components) < len(q.components) ||
		q.rooted && len(components) != len(q.components) {
		return FuzzyRank{}, false
	}
	// Track the best rank separately for each total edit budget. Repeated
	// query words can reuse a name word; choosing words never spends greedily.
	ranks := [2]FuzzyRank{}
	valid := [2]bool{true, false}
	start := len(components) - len(q.components)
	for i, words := range q.components {
		component := components[start+i]
		if !FuzzyComparable(component) {
			return FuzzyRank{}, false
		}
		candidateWords := FuzzyWords(component)
		for _, queryWord := range words {
			var next [2]FuzzyRank
			var nextValid [2]bool
			for _, candidate := range candidateWords {
				r, ok := matchFuzzyWord(queryWord, candidate)
				if !ok {
					continue
				}
				for edits := range 2 {
					total := edits + r.Edits
					if !valid[edits] || total > 1 {
						continue
					}
					prior := ranks[edits]
					combined := FuzzyRank{total, prior.Prefixes + r.Prefixes, prior.Suffix + r.Suffix}
					if !nextValid[total] || combined.less(next[total]) {
						next[total] = combined
						nextValid[total] = true
					}
				}
			}
			ranks, valid = next, nextValid
		}
	}
	for i := range 2 {
		if valid[i] {
			return ranks[i], true
		}
	}
	return FuzzyRank{}, false
}

func matchFuzzyWord(query, candidate string) (FuzzyRank, bool) {
	rank := func(edits, consumed int) FuzzyRank {
		suffix := len(candidate) - consumed
		p := 0
		if suffix > 0 {
			p = 1
		}
		return FuzzyRank{edits, p, suffix}
	}
	if strings.HasPrefix(candidate, query) {
		return rank(0, len(query)), true
	}
	if len(query) < 5 || candidate == "" || query[0] != candidate[0] {
		return FuzzyRank{}, false
	}
	var best FuzzyRank
	found := false
	for length := len(query) - 1; length <= len(query)+1 && length <= len(candidate); length++ {
		if fuzzy.OneEdit(query, candidate[:length], fuzzyAlpha) {
			r := rank(1, length)
			if !found || r.less(best) {
				best = r
				found = true
			}
		}
	}
	return best, found
}
