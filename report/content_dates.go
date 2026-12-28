package report

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	maxDocumentTextBytes = 16 << 20
	maxDocumentDates     = 256
	maxQuoteBytes        = 512
	maxPageMapBytes      = 1 << 20
)

const monthPattern = `(?:January|February|March|April|May|June|July|August|September|October|November|December|` +
	`(?:Jan|Feb|Mar|Apr|Jun|Jul|Aug|Sept|Sep|Oct|Nov|Dec)(?:\\?\.)?)`
const dayPattern = `\d{1,2}(?:st|nd|rd|th)?`

// Month first or day first, both with a written month. Numeric dates keep
// their own forms because their order is unknown.
const writtenDatePattern = monthPattern + `\s+` + dayPattern + `(?:\\?,)?\s+\d{4}|` +
	dayPattern + `\s+` + monthPattern + `(?:\\?,)?\s+\d{4}`
const dateTokenPattern = `(?:\d{4}-\d{2}-\d{2}|\d{1,2}/\d{1,2}/\d{4}|` + writtenDatePattern + `)`
const dateLabelPattern = `(?i)\b(document\s+dated|date\s+of\s+document|signed\s+on|` +
	`executed\s+on|effective\s+date|commencement\s+date|expires\s+on)`

// Rendition Markdown escapes punctuation. Match its original bytes so evidence
// offsets and quotes still refer to the retained artifact, not decoded text.
const markdownDateTokenPattern = `(?:\d{4}\\?-\d{2}\\?-\d{2}|` +
	`\d{1,2}\\?/\d{1,2}\\?/\d{4}|` + writtenDatePattern + `)`

var (
	labeledDatePattern = regexp.MustCompile(
		dateLabelPattern + `\s*[:,-]?\s*(` + dateTokenPattern + `)`)
	bareDatePattern            = regexp.MustCompile(`(?i)\b` + dateTokenPattern + `\b`)
	labeledMarkdownDatePattern = regexp.MustCompile(
		dateLabelPattern + `\s*(?:\\?[:,-])?\s*(` + markdownDateTokenPattern + `)`)
	bareMarkdownDatePattern = regexp.MustCompile(`(?i)\b` + markdownDateTokenPattern + `\b`)
	// Forms whose mentions always count: 2024-06-03, 6/3/2024, and June 3, 2024.
	basicDatePattern     = regexp.MustCompile(`(?i)^(?:\d{4}|\d{1,2}\\?/|[a-z]+\s+\d{1,2}(?:\\?,)?\s)`)
	ordinalSuffixPattern = regexp.MustCompile(`(?i)(\d)(?:st|nd|rd|th)\b`)
	// In "Section 12 May 2024" or "4.3 May 2024" the number before the month
	// numbers a heading; it is not a day.
	numberedHeadingPattern = regexp.MustCompile(
		`(?i)(?:\b(?:section|clause|article|paragraph|page|item|exhibit|schedule|rule)\s+|\d\\?\.)$`)
)

type pageSpan struct {
	StartByte int64 `json:"start_byte"`
	EndByte   int64 `json:"end_byte"`
	Page      int   `json:"page"`
}

type byteSpan struct{ start, end int }

// ContentDateLimitError identifies the document whose date candidates exceed
// the retained-evidence limit. No truncated candidate list is returned.
type ContentDateLimitError struct {
	Document Identity
	Limit    int
}

func (e *ContentDateLimitError) Error() string {
	return fmt.Sprintf("document %d (version %s) has more than %d date candidates", e.Document.NodeID, e.Document.VersionID, e.Limit)
}

func (e *ContentDateLimitError) Unwrap() error { return ErrReportLimit }

// ExtractContentDates scans exact, already verified native or rendition text.
// pageMap is an optional bounded JSON array of byte spans with one-based pages.
// The function does no I/O and never requests OCR or another provider.
func ExtractContentDates(ctx context.Context, budget Budget, identity Identity, binding TextBinding, text []byte, pageMap string) (_ []DateCandidate, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if budget == nil {
		return nil, errors.New("missing report budget")
	}
	if len(text) > maxDocumentTextBytes {
		return nil, fmt.Errorf("%w: text exceeds %d-byte limit", ErrReportLimit, maxDocumentTextBytes)
	}
	if binding.Document != identity || binding.Size != int64(len(text)) {
		return nil, errors.New("text binding does not match captured document")
	}
	digest := sha256.Sum256(text)
	textSHA := hex.EncodeToString(digest[:])
	switch binding.Kind {
	case "native":
		if binding.Native == nil || binding.Native.TextSHA256 != textSHA || binding.Native.SearchableVersionID != identity.VersionID {
			return nil, errors.New("native text binding differs from captured bytes")
		}
	case "rendition":
		if binding.Native != nil || binding.ArtifactSHA256 != textSHA || binding.RenditionID == "" {
			return nil, errors.New("rendition text binding differs from captured bytes")
		}
	default:
		return nil, fmt.Errorf("unknown text binding kind %q", binding.Kind)
	}
	pages, err := parsePageMap(pageMap, int64(len(text)))
	if err != nil {
		return nil, err
	}
	releaseScratch, err := budget.Reserve(ctx, int64(len(text)))
	if err != nil {
		return nil, err
	}
	defer releaseScratch()
	result := make([]DateCandidate, 0, 4)
	releases := make([]func(), 0, 4)
	defer func() {
		if err != nil {
			for _, release := range releases {
				release()
			}
		}
	}()
	add := func(start, end int, raw, role, confidence string) error {
		if len(result) == maxDocumentDates {
			return &ContentDateLimitError{Document: identity, Limit: maxDocumentDates}
		}
		if start < 0 || end > len(text) || start >= end {
			return errors.New("invalid date evidence span")
		}
		if end-start > maxQuoteBytes {
			return fmt.Errorf("%w: date evidence quote exceeds %d bytes", ErrReportLimit, maxQuoteBytes)
		}
		quote := string(text[start:end])
		release, reserveErr := budget.Reserve(ctx, int64(2048+len(raw)+len(quote)))
		if reserveErr != nil {
			return reserveErr
		}
		releases = append(releases, release)
		token := raw
		if binding.Kind == "rendition" {
			// The token pattern permits backslashes only before date punctuation.
			token = strings.ReplaceAll(token, `\`, "")
		}
		value, rejection := normalizeContentToken(token)
		locator := Locator{
			EvidenceID: binding.GenerationID, EvidenceSHA256: textSHA,
			RenditionID: binding.RenditionID, TextSHA256: textSHA,
			Page:      pageForSpan(pages, int64(start), int64(end)),
			StartByte: int64(start), EndByte: int64(end), Quote: quote,
		}
		candidate := DateCandidate{
			Document: identity, Role: role, SourceClass: "content",
			Raw: raw, Value: value, Precision: "date", Timezone: "date_only",
			Confidence: confidence, Locator: locator, Rejection: rejection,
		}
		candidate.ID = contentCandidateID(candidate)
		result = append(result, candidate)
		return nil
	}
	labeledPattern, barePattern := labeledDatePattern, bareDatePattern
	if binding.Kind == "rendition" {
		labeledPattern, barePattern = labeledMarkdownDatePattern, bareMarkdownDatePattern
	}
	labeled := make([]byteSpan, 0, 4)
	for cursor := 0; cursor < len(text); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		match := labeledPattern.FindSubmatchIndex(text[cursor:])
		if match == nil {
			break
		}
		start, end := cursor+match[0], cursor+match[1]
		label := strings.ToLower(strings.Join(strings.Fields(string(text[cursor+match[2]:cursor+match[3]])), " "))
		role := roleForDateLabel(label)
		raw := string(text[cursor+match[4] : cursor+match[5]])
		confidence := "explicit_label"
		if strings.Contains(raw, "/") {
			confidence = "ambiguous"
		}
		if err := add(start, end, raw, role, confidence); err != nil {
			return nil, err
		}
		labeled = append(labeled, byteSpan{start, end})
		cursor = end
	}
	// A statement or a log can name a date on each line. Mentions in the extra
	// written forms are left out when they would push the document over the limit,
	// which stops the whole report.
	var extraForms []byteSpan
	for cursor := 0; cursor < len(text); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		match := barePattern.FindIndex(text[cursor:])
		if match == nil {
			break
		}
		start, end := cursor+match[0], cursor+match[1]
		cursor = end
		covered := false
		for _, span := range labeled {
			if start >= span.start && end <= span.end {
				covered = true
				break
			}
		}
		if covered {
			continue
		}
		if dayFirst := !bytes.ContainsAny(text[start:end], "-/") && text[start] >= '0' && text[start] <= '9'; dayFirst &&
			numberedHeadingPattern.Match(text[max(0, start-16):start]) {
			continue
		}
		if !basicDatePattern.Match(text[start:end]) {
			if len(extraForms) <= maxDocumentDates {
				extraForms = append(extraForms, byteSpan{start, end})
			}
			continue
		}
		if err := add(start, end, string(text[start:end]), "unclassified", "unclassified"); err != nil {
			return nil, err
		}
	}
	if len(result)+len(extraForms) > maxDocumentDates {
		return result, nil
	}
	for _, span := range extraForms {
		if err := add(span.start, span.end, string(text[span.start:span.end]), "unclassified", "unclassified"); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// IsExtraDateMention reports whether candidate is an unlabeled date in the text
// that is written day first, or with an ordinal or a shortened month. Reports
// leave these out of a document that has too many dates.
func IsExtraDateMention(candidate DateCandidate) bool {
	return candidate.SourceClass == "content" && candidate.Role == "unclassified" && !basicDatePattern.MatchString(candidate.Raw)
}

func roleForDateLabel(label string) string {
	switch label {
	case "document dated", "date of document":
		return "document_date"
	case "signed on", "executed on":
		return "signed"
	case "effective date", "commencement date":
		return "effective"
	case "expires on":
		return "expiry"
	default:
		return "unclassified"
	}
}

func normalizeContentToken(raw string) (value, rejection string) {
	if date, err := parseISODate(raw); err == nil {
		return date.Format(time.DateOnly), ""
	}
	if strings.Contains(raw, "/") {
		return "", "ambiguous_numeric_date"
	}
	clean := ordinalSuffixPattern.ReplaceAllString(strings.NewReplacer(",", "", ".", "").Replace(raw), "$1")
	fields := strings.Fields(clean)
	for i, field := range fields {
		if strings.EqualFold(field, "Sept") {
			fields[i] = "Sep"
		}
	}
	clean = strings.Join(fields, " ")
	for _, layout := range []string{"January 2 2006", "Jan 2 2006", "2 January 2006", "2 Jan 2006"} {
		if date, err := time.Parse(layout, clean); err == nil {
			return date.Format(time.DateOnly), ""
		}
	}
	return "", "invalid_calendar_date"
}

func contentCandidateID(candidate DateCandidate) string {
	hash := sha256.New()
	for _, value := range []string{
		strconv.FormatInt(candidate.Document.NodeID, 10), candidate.Document.VersionID, candidate.Document.SHA256,
		candidate.Role, candidate.Raw, candidate.Locator.TextSHA256,
		strconv.FormatInt(candidate.Locator.StartByte, 10), strconv.FormatInt(candidate.Locator.EndByte, 10),
	} {
		_, _ = fmt.Fprintf(hash, "%d:%s", len(value), value)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func parsePageMap(encoded string, textBytes int64) ([]pageSpan, error) {
	if encoded == "" {
		return nil, nil
	}
	if len(encoded) > maxPageMapBytes {
		return nil, fmt.Errorf("%w: text page map exceeds limit", ErrReportLimit)
	}
	var pages []pageSpan
	if err := json.Unmarshal([]byte(encoded), &pages, json.RejectUnknownMembers(true)); err != nil {
		return nil, fmt.Errorf("invalid text page map: %w", err)
	}
	if len(pages) > 4096 {
		return nil, fmt.Errorf("%w: text page map has too many spans", ErrReportLimit)
	}
	previousEnd := int64(0)
	for _, page := range pages {
		if page.Page <= 0 || page.StartByte < previousEnd || page.EndByte <= page.StartByte || page.EndByte > textBytes {
			return nil, errors.New("invalid text page span")
		}
		previousEnd = page.EndByte
	}
	return pages, nil
}

func pageForSpan(pages []pageSpan, start, end int64) int {
	for _, page := range pages {
		if start >= page.StartByte && end <= page.EndByte {
			return page.Page
		}
	}
	return 0
}
