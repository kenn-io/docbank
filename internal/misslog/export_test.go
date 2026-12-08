package misslog

import (
	"bytes"
	"encoding/csv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEvalCSVKeepsSubmittedTextFromRunningAsFormulas(t *testing.T) {
	var out bytes.Buffer
	writer := csv.NewWriter(&out)
	examples := []ReviewedExample{}
	for _, text := range []string{"=HYPERLINK(\"x\")", "+1", "-1", "@SUM(A1)", "\tsynthetic", "\rsynthetic", " =1", "\u00a0 +1", "\x01@x", "plain question", " plain", "a=b", ""} {
		examples = append(examples, ReviewedExample{SourceRecordID: "synthetic", Question: text, Verdict: VerdictNoneInVault, ScopeFingerprint: text})
	}
	require.NoError(t, WriteEvalCSV(writer, examples))
	rows, err := csv.NewReader(&out).ReadAll()
	require.NoError(t, err)
	want := []string{"'=HYPERLINK(\"x\")", "'+1", "'-1", "'@SUM(A1)", "'\tsynthetic", "'\rsynthetic", "' =1", "'\u00a0 +1", "'\x01@x", "plain question", " plain", "a=b", ""}
	require.Len(t, rows, len(want))
	for i, row := range rows {
		require.Equal(t, want[i], row[1])
		require.Equal(t, want[i], row[5])
	}
}
