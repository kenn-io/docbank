package pgschema

import (
	"encoding/json/v2"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/pgtest"
	"go.kenn.io/kit/search/textmatch"
)

// Letters kit folds and match_text leaves as stored: symbol and archaic forms
// (µ, long s, Greek symbol letters, old Cyrillic, Armenian ligatures), and
// capitals newer than PostgreSQL's ICU.
var matchTextExceptions = "µŉſϐϑϕϖϰϱϵևᲀᲁᲂᲃᲄᲅᲆᲇᲈẚẛ\ua7ce\ua7d2\ua7d4ﬓﬔﬕﬖﬗ"

// match_text copies kit's rule into SQL, so compare the two over every
// character, alone and accented, and every mark after each kind of letter:
// whatever kit treats as equal must be equal here, and the reverse.
func TestMatchTextFollowsFold(t *testing.T) {
	t.Parallel()
	db, owner := pgtest.NewDatabase(t)
	_, err := setupFreshSchema(t, db, Config{Schema: "documents", SchemaOwner: owner})
	require.NoError(t, err)

	type character struct {
		Text   string `json:"text"`
		Folded string `json:"folded"`
	}
	var characters []character
	add := func(text string) {
		characters = append(characters, character{text, textmatch.Fold(text)})
	}
	for r := rune(1); r <= unicode.MaxRune; r++ {
		if !utf8.ValidRune(r) || !unicode.In(r, unicode.L, unicode.M, unicode.N, unicode.P, unicode.S, unicode.Z) {
			continue
		}
		add(string(r))
		// An accent shows which letters drop their marks.
		add(string(r) + "\u0301")
		if unicode.Is(unicode.M, r) {
			// Latin and Greek letters drop marks, е drops only the dots and
			// Cyrillic к keeps all. A kept mark can end the run.
			for _, letter := range []string{"a", "α", "е", "Е", "к"} {
				add(letter + string(r))
				add(letter + string(r) + "\u0301")
				add(letter + string(r) + "\u0308")
				add(letter + "\u0301" + string(r))
			}
		}
	}
	encoded, err := json.Marshal(characters)
	require.NoError(t, err)
	rows, err := db.QueryContext(t.Context(), `SELECT text, documents.match_text(text),
		documents.match_text(text) = documents.match_text(folded)
		FROM json_to_recordset($1::json) AS c(text text, folded text)`, string(encoded))
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var missed, extra []string
	seen := 0
	for rows.Next() {
		var text, matched string
		var same bool
		require.NoError(t, rows.Scan(&text, &matched, &same))
		seen++
		if !same && !isMatchTextException(text) {
			missed = append(missed, text)
		}
		if textmatch.Fold(matched) != textmatch.Fold(text) && !strings.ContainsAny(text, matchTextNewMarks) {
			extra = append(extra, text)
		}
	}
	require.NoError(t, rows.Err())
	require.Equal(t, len(characters), seen)
	require.Empty(t, extra, "characters match_text equates and kit keeps apart")
	require.Empty(t, missed, "characters kit equates and match_text keeps apart")
}

// Marks newer than PostgreSQL's Unicode tables, which its NFD doesn't reorder.
const matchTextNewMarks = "\u1add\u1ae6\u1aeb\U00010efa\U00010efb\U000113ce\U000113cf\U000113d0\U0001612f\U0001e5ef"

func isMatchTextException(text string) bool {
	r, _ := utf8.DecodeRuneInString(text)
	return strings.ContainsAny(text, matchTextNewMarks) ||
		strings.ContainsRune(matchTextExceptions, r) || r >= 0x16ea0 && r <= 0x16eb8
}
