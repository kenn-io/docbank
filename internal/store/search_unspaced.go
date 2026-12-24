package store

import (
	"slices"
	"strings"
	"unicode"

	"go.kenn.io/kit/search/lexical"
	pgsearch "go.kenn.io/kit/search/postgres"
	"go.kenn.io/kit/search/sqlitefts"
	"go.kenn.io/kit/search/sqlquery"
	"golang.org/x/text/unicode/norm"
)

type contentTerms struct {
	query, match string
	words        []string
	natural      lexical.Natural
}

func prepareContentTerms(query, match string) contentTerms {
	if !lexical.ContainsUnspaced(query) {
		return contentTerms{query: query, match: match}
	}
	natural, quotes, err := analyzeSearch(query)
	if err != nil {
		return contentTerms{query: query, match: match}
	}
	return naturalContentTerms(natural, quotes)
}

func naturalContentTerms(natural lexical.Natural, quotes string) contentTerms {
	var words []string
	natural.Words = slices.DeleteFunc(natural.Words, func(term lexical.Term) bool {
		_, parts := splitContentWords([]string{term.Text})
		words = append(words, parts...)
		return len(parts) > 0
	})
	match, _, _ := sqliteNaturalExpression(natural, quotes)
	return contentTerms{query: quotes, match: match, words: words, natural: natural}
}

func (terms contentTerms) postgresExpression() sqlquery.Predicate {
	if len(terms.words) == 0 {
		return postgresSearchExpression(terms.query, anonymousSearchParameters)
	}
	return postgresNaturalExpression(terms.natural, terms.query, anonymousSearchParameters, false)
}

func splitContentWords(fields []string) (rest, words []string) {
	quoted := false
	for _, field := range fields {
		wasQuoted := quoted
		hasQuote := false
		for _, r := range field {
			if strings.ContainsRune(`"“”„`, r) {
				quoted = !quoted
				hasQuote = true
			}
		}
		if wasQuoted || hasQuote {
			rest = append(rest, field)
			continue
		}
		plain, parts := lexical.SplitUnspaced(field)
		if len(plain) == 0 && len(parts) > 0 && !slices.ContainsFunc(parts, hasCaseOrPunctuation) {
			words = append(words, parts...)
		} else if !lexical.IsStopWord(strings.ToLower(field)) {
			rest = append(rest, field)
		}
	}
	if quoted || len(words) == 0 {
		return fields, nil
	}
	return rest, words
}

func hasCaseOrPunctuation(part string) bool {
	for _, r := range part {
		if unicode.IsUpper(r) || unicode.IsLower(r) || unicode.IsTitle(r) || (!unicode.IsLetter(r) && !unicode.IsMark(r) && !unicode.IsNumber(r)) {
			return true
		}
	}
	return false
}

func andContent(index, term sqlquery.Predicate) sqlquery.Predicate {
	if index.SQL != "" {
		index.SQL += " AND "
	}
	index.SQL += term.SQL
	index.Args = append(index.Args, term.Args...)
	return index
}

func postgresContentCondition(index sqlquery.Predicate, alias string, words []string) sqlquery.Predicate {
	for _, word := range words {
		index = andContent(index, postgresWordCondition(alias+".search_text", word))
	}
	return index
}

func postgresWordCondition(column, word string) sqlquery.Predicate {
	composed := norm.NFC.String(word)
	// A bare kana must not match the base of a voiced kana.
	guard := !norm.NFC.IsNormalString(composed+"\u3099") || !norm.NFC.IsNormalString(composed+"\u309a")
	if !guard && norm.NFD.IsNormalString(composed) {
		return pgsearch.Contains(column, composed, nil)
	}
	var pattern strings.Builder
	for _, r := range composed {
		char := string(r)
		if split := norm.NFD.String(char); split != char {
			pattern.WriteString("(?:" + char + "|" + split + ")")
		} else {
			pattern.WriteRune(r)
		}
	}
	if guard {
		pattern.WriteString("(?![\u3099\u309a])")
	}
	return sqlquery.Predicate{SQL: column + " ~ ?", Args: []any{pattern.String()}}
}

func (terms contentTerms) sqliteCondition(table string) sqlquery.Predicate {
	var index sqlquery.Predicate
	if terms.match != "" {
		index = sqlquery.Predicate{SQL: table + " MATCH ?", Args: []any{terms.match}}
	}
	for _, word := range terms.words {
		index = andContent(index, sqlitefts.Contains(table+".text", word, nil))
	}
	return index
}

func (terms contentTerms) rank(table string) string {
	if terms.match == "" {
		return "0.0"
	}
	return table + ".rank"
}

func (terms contentTerms) sqliteExcerpt(table string) sqlquery.Predicate {
	if len(terms.words) == 0 {
		return sqlquery.Predicate{SQL: "snippet(" + table + ",2,char(1),char(2),' … ',24)"}
	}
	// Text substr stops at NUL. Cut bytes and discard partial runes when scanning.
	text := "CAST(" + table + ".text AS BLOB)"
	return sqlquery.Predicate{SQL: `(SELECT substr(txt,max(1,pos-128),min(128,pos-1))||char(1)||substr(txt,pos,384)
 FROM (SELECT ` + text + ` AS txt,instr(` + text + `,CAST(? AS BLOB)) AS pos))`, Args: []any{terms.words[0]}}
}
