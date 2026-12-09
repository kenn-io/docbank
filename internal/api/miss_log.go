package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/kit/atomicfile"
)

// Verdicts an operator can give a retained miss.
const (
	MissLogVerdictMissing     = "missing"
	MissLogVerdictNoneInVault = "none_in_vault"
)

// Reasons an export leaves a receipt out.
const (
	MissLogSkipUnlabeled           = "unlabeled"
	MissLogSkipEmptyQuestion       = "empty_question"
	MissLogSkipMissingExpectation  = "missing_expectation"
	MissLogSkipExpectedUnavailable = "expected_unavailable"
	MissLogSkipExpectedChanged     = "expected_changed"
)

const (
	missLogReceiptVersion = 1
	missLogFileTimeLayout = "20060102T150405.000000000Z"
)

var (
	// ErrInvalidMissLogLabel reports a verdict and expectation that cannot go together.
	ErrInvalidMissLogLabel = errors.New("invalid miss log label")
	// ErrUnsupportedMissLogVersion reports a receipt written by a newer Docbank.
	ErrUnsupportedMissLogVersion = errors.New("unsupported miss log receipt version")
)

// MissLogRequest describes the empty result accepted by a submitting client.
type MissLogRequest struct {
	Query            string         `json:"query" maxLength:"32768"`
	BindingID        string         `json:"binding_id,omitempty" maxLength:"128"`
	Profile          string         `json:"profile,omitempty" maxLength:"128"`
	RequestedMode    string         `json:"requested_mode" enum:"auto,lexical,semantic,hybrid,fuzzy"`
	ActualMode       string         `json:"actual_mode" enum:"auto,lexical,semantic,hybrid,fuzzy"`
	Filters          map[string]any `json:"filters,omitempty"`
	Coverage         map[string]any `json:"coverage,omitempty" maxProperties:"32"`
	Truncated        bool           `json:"truncated"`
	Degradations     []string       `json:"degradations,omitempty" maxItems:"64"`
	Reranking        map[string]any `json:"reranking,omitempty" maxProperties:"8"`
	FenceFingerprint string         `json:"fence_fingerprint,omitempty" maxLength:"128"`
	DocumentCount    *int           `json:"document_count,omitempty" minimum:"0"`
}

// MissLogLabel records an operator's judgment of one retained miss. A receipt
// without a label is unreviewed.
type MissLogLabel struct {
	Verdict  string                   `json:"verdict" enum:"missing,none_in_vault"`
	Expected *MissLogExpectedDocument `json:"expected,omitempty"`
}

// MissLogExpectedDocument pins the file version the operator expected the
// search to find, as it was when the miss was labeled.
type MissLogExpectedDocument struct {
	NodeID           int64  `json:"node_id" minimum:"1"`
	ContentVersionID string `json:"content_version_id" format:"uuid"`
}

// Validate checks the verdict and its optional expectation.
func (l MissLogLabel) Validate() error {
	switch l.Verdict {
	case MissLogVerdictMissing:
		if l.Expected != nil && (l.Expected.NodeID < 1 || l.Expected.ContentVersionID == "") {
			return fmt.Errorf("%w: expected document needs a node and version", ErrInvalidMissLogLabel)
		}
	case MissLogVerdictNoneInVault:
		if l.Expected != nil {
			return fmt.Errorf("%w: none_in_vault takes no expected document", ErrInvalidMissLogLabel)
		}
	default:
		return fmt.Errorf("%w: unknown verdict", ErrInvalidMissLogLabel)
	}
	return nil
}

// MissLogReceipt adds daemon-owned identity and time to the submitted outcome.
type MissLogReceipt struct {
	MissLogRequest

	Version   int           `json:"version"`
	ID        string        `json:"id"`
	CreatedAt time.Time     `json:"created_at"`
	VaultUID  string        `json:"vault_uid"`
	Label     *MissLogLabel `json:"label,omitempty"`
}

// MissLogService owns sensitive local search receipts for one vault owner and
// one daemon lifetime. Portable metadata and telemetry never consume these records.
type MissLogService struct {
	mu        sync.Mutex
	dir       string
	vaultUID  string
	files     []string // Oldest first, ordered by creation time and ID.
	config    config.MissLogConfig
	logger    *slog.Logger
	writeFile func(string, []byte, ...atomicfile.Option) error
}

// NewMissLogService loads the file index and prunes expired and excess receipts.
func NewMissLogService(ctx context.Context, root, vaultUID string, cfg config.MissLogConfig, logger *slog.Logger) *MissLogService {
	defaults := config.Default().MissLog
	if cfg.RetentionDays == 0 {
		cfg.RetentionDays = defaults.RetentionDays
	}
	if cfg.MaxRecords == 0 {
		cfg.MaxRecords = defaults.MaxRecords
	}
	if logger == nil {
		logger = slog.Default()
	}
	s := &MissLogService{
		dir:       filepath.Join(root, "miss-log"),
		vaultUID:  vaultUID,
		config:    cfg,
		logger:    logger,
		writeFile: atomicfile.WriteFile,
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		logger.Warn("miss_log_load_failed")
		return s
	}
	for _, entry := range entries {
		if entry.IsDir() || !isMissLogFile(entry.Name()) {
			continue
		}
		if strings.HasSuffix(entry.Name(), ".json") {
			s.files = append(s.files, entry.Name())
			continue
		}
		if ctx.Err() != nil {
			break
		}
		if err := os.Remove(filepath.Join(s.dir, entry.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			logger.Warn("miss_log_prune_failed")
		}
	}
	if err := s.pruneLocked(ctx, time.Now().UTC()); err != nil {
		logger.Warn("miss_log_prune_failed")
	}
	return s
}

// Record stores a receipt accepted by the HTTP body limit. Failures leave the search usable.
func (s *MissLogService) Record(ctx context.Context, request MissLogRequest) {
	if s == nil || !s.config.Enabled {
		return
	}
	request.Filters = missLogReceiptFilters(request.Filters)
	if strings.TrimSpace(request.Query) == "" && len(request.Filters) == 0 {
		return
	}
	receipt := MissLogReceipt{
		MissLogRequest: request,
		Version:        missLogReceiptVersion,
		ID:             rand.Text(),
		CreatedAt:      time.Now().UTC(),
		VaultUID:       s.vaultUID,
	}
	encoded, err := json.Marshal(receipt)
	if err != nil {
		s.logger.Warn("miss_log_write_failed")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		s.logger.Warn("miss_log_write_failed")
		return
	}
	name := receipt.CreatedAt.Format(missLogFileTimeLayout) + "-" + receipt.ID + ".json"
	if err := s.writeFile(filepath.Join(s.dir, name), encoded, atomicfile.WithPrivate()); err != nil {
		s.logger.Warn("miss_log_write_failed")
		if !errors.Is(err, atomicfile.ErrPublished) {
			return
		}
	}
	index, _ := slices.BinarySearch(s.files, name)
	s.files = slices.Insert(s.files, index, name)
	if err := s.pruneLocked(context.WithoutCancel(ctx), receipt.CreatedAt); err != nil {
		s.logger.Warn("miss_log_prune_failed")
	}
}

// List returns visible receipts newest first, including retained records when disabled.
// Passing before continues after an earlier page's cursor so deletions never shift
// later receipts out of view. The returned cursor is empty once the page was the last.
func (s *MissLogService) List(ctx context.Context, limit, offset int, before string) ([]MissLogReceipt, string, error) {
	items := []MissLogReceipt{}
	if s == nil {
		return items, "", nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cutoff := time.Now().UTC().AddDate(0, 0, -s.config.RetentionDays).Format(missLogFileTimeLayout)
	last := ""
	for i := len(s.files) - 1; i >= 0 && len(items) < limit; i-- {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		if s.files[i] < cutoff {
			break
		}
		cursor := strings.TrimSuffix(s.files[i], ".json")
		if before != "" && cursor >= before {
			continue
		}
		if offset > 0 {
			offset--
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.dir, s.files[i]))
		if errors.Is(err, fs.ErrNotExist) {
			s.files = slices.Delete(s.files, i, i+1)
			continue
		}
		if err != nil {
			return nil, "", err
		}
		receipt, err := decodeMissLogReceipt(data)
		if err != nil {
			return nil, "", err
		}
		items = append(items, receipt)
		last = cursor
	}
	if len(items) < limit {
		last = ""
	}
	return items, last, nil
}

// SetLabel replaces the label of a retained receipt and returns the result.
// It keeps every recorded field and the file name, so the receipt keeps its
// place in retention and listing order. Deletion, purge, and pruning hold the
// same lock, so a label never recreates a receipt they removed.
func (s *MissLogService) SetLabel(ctx context.Context, id string, label MissLogLabel) (MissLogReceipt, error) {
	if err := label.Validate(); err != nil {
		return MissLogReceipt{}, err
	}
	if s == nil {
		return MissLogReceipt{}, fs.ErrNotExist
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return MissLogReceipt{}, err
	}
	index := s.indexLocked(id)
	cutoff := time.Now().UTC().AddDate(0, 0, -s.config.RetentionDays).Format(missLogFileTimeLayout)
	if index < 0 || s.files[index] < cutoff {
		return MissLogReceipt{}, fs.ErrNotExist
	}
	path := filepath.Join(s.dir, s.files[index])
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		s.files = slices.Delete(s.files, index, index+1)
		return MissLogReceipt{}, fs.ErrNotExist
	}
	if err != nil {
		return MissLogReceipt{}, err
	}
	receipt, err := decodeMissLogReceipt(data)
	if err != nil {
		return MissLogReceipt{}, err
	}
	// Rewrite only the label, keeping every recorded field as written.
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(data, &fields); err != nil {
		return MissLogReceipt{}, err
	}
	encodedLabel, err := json.Marshal(label)
	if err != nil {
		return MissLogReceipt{}, err
	}
	fields["label"] = encodedLabel
	encoded, err := json.Marshal(fields, json.Deterministic(true))
	if err != nil {
		return MissLogReceipt{}, err
	}
	if err := s.writeFile(path, encoded, atomicfile.WithPrivate()); err != nil {
		if !errors.Is(err, atomicfile.ErrPublished) {
			return MissLogReceipt{}, err
		}
		s.logger.Warn("miss_log_write_failed")
	}
	receipt.Label = &label
	return receipt, nil
}

// Delete removes the receipt whose ID matches the request.
func (s *MissLogService) Delete(ctx context.Context, id string) error {
	if s == nil {
		return fs.ErrNotExist
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.indexLocked(id)
	if i < 0 {
		return fs.ErrNotExist
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(s.dir, s.files[i])); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	s.files = slices.Delete(s.files, i, i+1)
	return nil
}

// Purge removes all local receipt files, including unfinished writes.
func (s *MissLogService) Purge(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() || !isMissLogFile(entry.Name()) {
			continue
		}
		if err := os.Remove(filepath.Join(s.dir, entry.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if i, found := slices.BinarySearch(s.files, entry.Name()); found {
			s.files = slices.Delete(s.files, i, i+1)
		}
	}
	s.files = nil
	return nil
}

func (s *MissLogService) indexLocked(id string) int {
	suffix := "-" + id + ".json"
	return slices.IndexFunc(s.files, func(name string) bool { return strings.HasSuffix(name, suffix) })
}

func (s *MissLogService) pruneLocked(ctx context.Context, now time.Time) error {
	cutoff := now.AddDate(0, 0, -s.config.RetentionDays).Format(missLogFileTimeLayout)
	for len(s.files) > 0 && (len(s.files) > s.config.MaxRecords || s.files[0] < cutoff) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := os.Remove(filepath.Join(s.dir, s.files[0])); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		s.files = s.files[1:]
	}
	return nil
}

func decodeMissLogReceipt(data []byte) (MissLogReceipt, error) {
	var receipt MissLogReceipt
	if err := json.Unmarshal(data, &receipt); err != nil {
		return MissLogReceipt{}, err
	}
	if receipt.Version > missLogReceiptVersion {
		return MissLogReceipt{}, ErrUnsupportedMissLogVersion
	}
	return receipt, nil
}

func isMissLogFile(name string) bool {
	return strings.HasSuffix(name, ".json") || strings.Contains(name, ".json.tmp-")
}

// missLogReceiptFilters replaces asset lists with compact identities in flat
// photo filters and nested QueryV1 filters.
func missLogReceiptFilters(filters map[string]any) map[string]any {
	filters = maps.Clone(filters)
	if assetIDs, ok := filters["asset_ids"]; ok {
		encoded, err := json.Marshal(assetIDs)
		var ids []string
		if err == nil && json.Unmarshal(encoded, &ids) == nil && len(ids) > 0 {
			slices.Sort(ids)
			canonical, _ := json.Marshal(ids)
			digest := sha256.Sum256(canonical)
			filters["asset_count"] = len(ids)
			filters["asset_fingerprint"] = "sha256:" + hex.EncodeToString(digest[:])
		}
	}
	delete(filters, "asset_ids")
	if nested, ok := filters["filters"].(map[string]any); ok {
		if nested = missLogReceiptFilters(nested); len(nested) > 0 {
			filters["filters"] = nested
		} else {
			delete(filters, "filters")
		}
	}
	return filters
}

// MissLogReceiptScope projects search options or outcomes without large source lists.
func MissLogReceiptScope(input any) map[string]any {
	encoded, err := json.Marshal(input)
	if err != nil {
		return nil
	}
	var scope map[string]any
	if json.Unmarshal(encoded, &scope) != nil {
		return nil
	}
	return scope
}

// MissLogReviewedExample is a labeled miss ready for human review in evaluation
// or answer-card intake. It is not a runnable evaluation case or finished card.
type MissLogReviewedExample struct {
	SourceRecordID   string                   `json:"source_record_id"`
	Question         string                   `json:"question"`
	Verdict          string                   `json:"verdict"`
	Expected         *MissLogExpectedDocument `json:"expected,omitempty"`
	ScopeFingerprint string                   `json:"-"`
}

// MissLogReviewedExampleFor projects a receipt, or names why it cannot be
// exported before its expected file is checked.
func MissLogReviewedExampleFor(receipt MissLogReceipt) (MissLogReviewedExample, string) {
	switch {
	case receipt.Label == nil:
		return MissLogReviewedExample{}, MissLogSkipUnlabeled
	case strings.TrimSpace(receipt.Query) == "":
		return MissLogReviewedExample{}, MissLogSkipEmptyQuestion
	case receipt.Label.Verdict == MissLogVerdictMissing && receipt.Label.Expected == nil:
		return MissLogReviewedExample{}, MissLogSkipMissingExpectation
	}
	return MissLogReviewedExample{
		SourceRecordID:   receipt.ID,
		Question:         receipt.Query,
		Verdict:          receipt.Label.Verdict,
		Expected:         receipt.Label.Expected,
		ScopeFingerprint: receipt.FenceFingerprint,
	}, ""
}

// MissLogEvalCSVHeader names the reviewed-example CSV columns.
var MissLogEvalCSVHeader = []string{
	"source_record_id", "question", "verdict",
	"expected_node_id", "expected_content_version_id", "scope_fingerprint",
}

// WriteMissLogEvalCSV writes reviewed examples as CSV rows without a header.
func WriteMissLogEvalCSV(w *csv.Writer, examples []MissLogReviewedExample) error {
	for _, example := range examples {
		var nodeID, versionID string
		if example.Expected != nil {
			nodeID, versionID = strconv.FormatInt(example.Expected.NodeID, 10), example.Expected.ContentVersionID
		}
		if err := w.Write([]string{
			example.SourceRecordID,
			missLogSpreadsheetText(example.Question),
			example.Verdict,
			nodeID,
			versionID,
			missLogSpreadsheetText(example.ScopeFingerprint),
		}); err != nil {
			return err
		}
	}
	w.Flush()
	return w.Error()
}

// missLogSpreadsheetText keeps a submitted value from running as a spreadsheet
// formula by prefixing an apostrophe to text that starts like one. Browser
// sessions can submit receipts, so their text is not trusted.
func missLogSpreadsheetText(value string) string {
	trimmed := strings.TrimLeftFunc(value, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
	if strings.HasPrefix(value, "\t") || strings.HasPrefix(value, "\r") ||
		trimmed != "" && strings.ContainsRune("=+-@", rune(trimmed[0])) {
		return "'" + value
	}
	return value
}

// WriteMissLogCardsJSONL writes reviewed examples as one intake object per line.
func WriteMissLogCardsJSONL(w io.Writer, examples []MissLogReviewedExample) error {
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
