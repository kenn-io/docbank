package main

import (
	"strconv"
	"strings"
	"unicode"
)

// displayName makes a name safe to print in a listing. Other people choose the
// names of the files they send, and a raw control character, line separator or
// text-direction override could hide a row or show a false one.
func displayName(name string) string {
	var out strings.Builder
	for _, r := range name {
		if unicode.In(r, unicode.Cc, unicode.Zl, unicode.Zp, unicode.Bidi_Control) {
			out.WriteString(strings.Trim(strconv.QuoteRuneToASCII(r), "'"))
			continue
		}
		out.WriteRune(r)
	}
	return out.String()
}
