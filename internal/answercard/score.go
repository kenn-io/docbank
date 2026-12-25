package answercard

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// MatchThreshold favors precision; unmatched questions fall through to search.
const MatchThreshold = 0.75

// Score computes Dice similarity over searchable tokens. Numbers, a negation,
// and names must agree first, because one such word changes the answer but
// hardly changes the score. Decimal and date components retain their order.
func Score(question, phrasing string) float64 {
	q, qn := scoreTokens(question)
	p, pn := scoreTokens(phrasing)
	if len(q) == 0 || len(p) == 0 || !slices.Equal(qn, pn) || negated(question) != negated(phrasing) ||
		!namesIn(question, phrasing) || !namesIn(phrasing, question) {
		return 0
	}
	common := 0
	for word := range q {
		if p[word] {
			common++
		}
	}
	return 2 * float64(common) / float64(len(q)+len(p))
}

// apostrophes are the characters people type in "can't". They are replaced
// before NFKC, which would split the word at an acute accent.
var apostrophes = strings.NewReplacer("’", "'", "‘", "'", "`", "'", "´", "'", "ʼ", "'")

// negated reports whether s has a word such as "not", "can't", "cant" or the
// "non" of "non-refundable".
func negated(s string) bool {
	s = cases.Fold().String(norm.NFKC.String(apostrophes.Replace(s)))
	for word := range strings.FieldsFuncSeq(s, func(r rune) bool { return r != '\'' && !unicode.IsLetter(r) }) {
		word = strings.Trim(word, "'")
		switch word {
		case "not", "no", "non", "never", "without", "cannot", "neither", "nor", "none", "nobody", "nothing", "nowhere",
			"aint", "arent", "cant", "couldnt", "didnt", "doesnt", "dont", "hadnt", "hasnt", "havent", "isnt",
			"mustnt", "neednt", "shouldnt", "wasnt", "werent", "wont", "wouldnt":
			return true
		}
		if strings.HasSuffix(word, "n't") {
			return true
		}
	}
	return false
}

// namesIn reports whether other has every name in s. A name is a capitalized
// word after the first, so the start of the question doesn't count. Nor do the
// small words that a question written in title case capitalizes.
func namesIn(s, other string) bool {
	words := " " + normalize(other) + " "
	first := true
	for word := range strings.FieldsFuncSeq(norm.NFKC.String(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		initial, _ := utf8.DecodeRuneInString(word)
		acronym := word != "I" && word == strings.ToUpper(word) // "US" and "IT" are names, "Us" and "It" are not.
		if !first && unicode.IsUpper(initial) && (acronym || !smallWord(normalize(word))) && !strings.Contains(words, " "+normalize(word)+" ") {
			return false
		}
		first = false
	}
	return true
}

// ignoredWord reports whether a word is too common to count in the score.
func ignoredWord(word string) bool {
	switch word {
	case "a", "an", "the", "is", "are", "was", "were", "do", "does", "did", "what", "when", "where", "how", "of", "to", "for", "and", "in", "on", "at":
		return true
	}
	return false
}

// smallWord reports whether a word can't be a name. "May" and "March" can.
func smallWord(word string) bool {
	switch word {
	case "i", "my", "me", "we", "our", "us", "you", "your", "it", "its", "they", "their", "this", "that", "these", "those", "there",
		"who", "which", "why", "if", "or", "but", "as", "by", "from", "with", "about", "into", "be", "been", "am",
		"has", "have", "had", "can", "could", "will", "would", "should", "must", "any", "all", "some":
		return true
	}
	return ignoredWord(word)
}

func scoreTokens(s string) (map[string]bool, []string) {
	s = cases.Fold().String(norm.NFKC.String(s))
	tokens := map[string]bool{}
	for word := range strings.FieldsSeq(normalize(s)) {
		if !ignoredWord(word) {
			tokens[word] = true
		}
	}
	// Numeric runs preserve leading fractions and signs, plus separators
	// between digits, keeping decimals and dates as complete expressions.
	var numbers []string
	r := []rune(s)
	for i := 0; i < len(r); i++ {
		if !unicode.IsDigit(r[i]) {
			continue
		}
		start := i
		if start > 0 && strings.ContainsRune(".,", r[start-1]) {
			start--
		}
		if start > 0 && strings.ContainsRune("+-−", r[start-1]) {
			start--
		}
		for i+1 < len(r) {
			if unicode.IsDigit(r[i+1]) {
				i++
				continue
			}
			if i+2 < len(r) && strings.ContainsRune(".,/:-", r[i+1]) && unicode.IsDigit(r[i+2]) {
				i += 2
				continue
			}
			break
		}
		// Keep scientific notation as one numeric expression so 1e5 and 5e1
		// cannot collide as the same multiset of digits.
		if i+1 < len(r) && (r[i+1] == 'e' || r[i+1] == 'E') {
			exponent := i + 2
			if exponent < len(r) && strings.ContainsRune("+-−", r[exponent]) {
				exponent++
			}
			if exponent < len(r) && unicode.IsDigit(r[exponent]) {
				i = exponent
				for i+1 < len(r) && unicode.IsDigit(r[i+1]) {
					i++
				}
			}
		}
		numbers = append(numbers, strings.ReplaceAll(string(r[start:i+1]), "−", "-"))
	}
	slices.Sort(numbers)
	numbers = slices.Compact(numbers)
	return tokens, numbers
}

// Numeric identity is part of a phrasing's deduplication key: punctuation
// that distinguishes the scorer's numbers must not erase an explicit alternate.
func phrasingKey(s string) string {
	_, numbers := scoreTokens(s)
	return normalize(s) + "\x00" + strings.Join(numbers, "\x00")
}

func (c Card) score(question string) (best float64, phrasing string, count int) {
	for _, p := range append([]string{c.Question}, c.Alternates...) {
		s := Score(question, p)
		if s >= MatchThreshold {
			count++
		}
		if s > best {
			best, phrasing = s, p
		}
	}
	return
}
