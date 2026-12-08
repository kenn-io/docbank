package misslog

import (
	"encoding/csv"
	"encoding/json/v2"
	"io"
	"strconv"
	"strings"
	"unicode"
)

// Reasons an export leaves a receipt out.
const (
	SkipUnlabeled           = "unlabeled"
	SkipEmptyQuestion       = "empty_question"
	SkipMissingExpectation  = "missing_expectation"
	SkipExpectedUnavailable = "expected_unavailable"
	SkipExpectedChanged     = "expected_changed"
)

// ReviewedExample is a labeled miss ready for human review in evaluation or
// answer-card intake. It is not a runnable evaluation case or a finished card.
type ReviewedExample struct {
	SourceRecordID   string            `json:"source_record_id"`
	Question         string            `json:"question"`
	Verdict          string            `json:"verdict"`
	Expected         *ExpectedDocument `json:"expected,omitempty"`
	ScopeFingerprint string            `json:"-"`
}

// ReviewedExampleFor projects a receipt, or names why it cannot be exported
// before its expected file is checked.
func ReviewedExampleFor(receipt Receipt) (ReviewedExample, string) {
	switch {
	case receipt.Label == nil:
		return ReviewedExample{}, SkipUnlabeled
	case strings.TrimSpace(receipt.Query) == "":
		return ReviewedExample{}, SkipEmptyQuestion
	case receipt.Label.Verdict == VerdictMissing && receipt.Label.Expected == nil:
		return ReviewedExample{}, SkipMissingExpectation
	}
	return ReviewedExample{SourceRecordID: receipt.ID, Question: receipt.Query, Verdict: receipt.Label.Verdict,
		Expected: receipt.Label.Expected, ScopeFingerprint: receipt.FenceFingerprint}, ""
}

// EvalCSVHeader names the reviewed-example CSV columns.
var EvalCSVHeader = []string{"source_record_id", "question", "verdict", "expected_node_id", "expected_content_version_id", "scope_fingerprint"}

// WriteEvalCSV writes reviewed examples as CSV rows without a header.
func WriteEvalCSV(w *csv.Writer, examples []ReviewedExample) error {
	for _, example := range examples {
		var nodeID, versionID string
		if example.Expected != nil {
			nodeID, versionID = strconv.FormatInt(example.Expected.NodeID, 10), example.Expected.ContentVersionID
		}
		if err := w.Write([]string{example.SourceRecordID, spreadsheetText(example.Question), example.Verdict, nodeID, versionID, spreadsheetText(example.ScopeFingerprint)}); err != nil {
			return err
		}
	}
	w.Flush()
	return w.Error()
}

// spreadsheetText keeps a submitted value from running as a spreadsheet
// formula by prefixing an apostrophe to text that starts like one. Browser
// sessions can submit receipts, so their text is not trusted.
func spreadsheetText(value string) string {
	// Spreadsheets can trim leading spaces and controls before parsing.
	trimmed := strings.TrimLeftFunc(value, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
	if strings.HasPrefix(value, "\t") || strings.HasPrefix(value, "\r") ||
		trimmed != "" && strings.ContainsRune("=+-@", rune(trimmed[0])) {
		return "'" + value
	}
	return value
}

// WriteCardsJSONL writes reviewed examples as one intake object per line.
func WriteCardsJSONL(w io.Writer, examples []ReviewedExample) error {
	for _, example := range examples {
		if err := json.MarshalWrite(w, example); err != nil {
			return err
		}
		if _, err := io.WriteString(w, "\n"); err != nil {
			return err
		}
	}
	return nil
}
