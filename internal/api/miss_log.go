package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/recordtime"
	"go.kenn.io/kit/atomicfile"
)

// Verdicts an operator can give a retained miss.
const (
	MissLogVerdictMissing     = "missing"
	MissLogVerdictNoneInVault = "none_in_vault"
)

const (
	missLogFileTimeLayout = "20060102T150405.000000000Z"
	missLogPruneInterval  = time.Hour
	missLogOrderFile      = ".order"
	missLogOrderDigits    = 20 // Maximum decimal digits in a uint64.

	missLogMaxTagID     = 128
	missLogMaxMIMEType  = 128
	missLogMaxUnderPath = 512
	missLogMaxTimestamp = 64
	missLogMaxPDFFilter = 256
	missLogMaxAsOf      = 32
	missLogMaxCorpus    = 32
	missLogMaxSyntax    = 32
)

// ErrInvalidMissLogLabel reports a verdict and expectation that cannot go together.
var ErrInvalidMissLogLabel = errors.New("invalid miss log label")

// MissLogFilters holds compact typed filter context for a recorded miss.
type MissLogFilters struct {
	TagID            string   `json:"tag_id,omitempty" maxLength:"128"`
	MIMEType         string   `json:"mime_type,omitempty" maxLength:"128"`
	UnderPath        string   `json:"under_path,omitempty" maxLength:"512"`
	UnderNodeID      int64    `json:"under_node_id,omitempty" minimum:"0"`
	ModifiedSince    string   `json:"modified_since,omitempty" maxLength:"64"`
	ModifiedBefore   string   `json:"modified_before,omitempty" maxLength:"64"`
	PDFFilter        string   `json:"pdf_filter,omitempty" maxLength:"256"`
	SourcePresent    bool     `json:"source_present,omitempty"`
	AsOf             string   `json:"as_of,omitempty" maxLength:"32"`
	Corpus           string   `json:"corpus,omitempty" maxLength:"32"`
	Syntax           string   `json:"syntax,omitempty" maxLength:"32"`
	ActiveFields     []string `json:"active_fields,omitempty" maxItems:"64" uniqueItems:"true" maxLength:"64"`
	ScopeFingerprint string   `json:"scope_fingerprint,omitempty" maxLength:"128"`
}

func (f *MissLogFilters) isEmpty() bool {
	return f == nil || !f.hasFilter() && f.Corpus == "" && f.Syntax == ""
}

func (f *MissLogFilters) hasFilter() bool {
	return f != nil &&
		(f.TagID != "" || f.MIMEType != "" || f.UnderPath != "" || f.UnderNodeID != 0 ||
			f.ModifiedSince != "" || f.ModifiedBefore != "" || f.PDFFilter != "" || f.SourcePresent ||
			f.AsOf != "" || len(f.ActiveFields) > 0 || f.ScopeFingerprint != "")
}

// BuildMissLogFilters returns a bounded copy of in whose string fields fit the
// miss-log wire limits while preserving active_fields and a SHA-256
// scope_fingerprint over the complete untruncated filter values. It returns nil
// when no filter or corpus/syntax context is present.
func BuildMissLogFilters(in MissLogFilters) *MissLogFilters {
	var active []string
	if in.AsOf != "" {
		active = append(active, "as_of")
	}
	if in.MIMEType != "" {
		active = append(active, "mime_type")
	}
	if in.ModifiedBefore != "" {
		active = append(active, "modified_before")
	}
	if in.ModifiedSince != "" {
		active = append(active, "modified_since")
	}
	if in.PDFFilter != "" {
		active = append(active, "pdf_filter")
	}
	if in.SourcePresent {
		active = append(active, "source_present")
	}
	if in.TagID != "" {
		active = append(active, "tag_id")
	}
	if in.UnderNodeID != 0 {
		active = append(active, "under_node_id")
	}
	if in.UnderPath != "" {
		active = append(active, "under_path")
	}
	if len(active) == 0 && len(in.ActiveFields) == 0 && in.ScopeFingerprint == "" && in.Corpus == "" && in.Syntax == "" {
		return nil
	}
	scopeFingerprint := in.ScopeFingerprint
	if scopeFingerprint == "" && len(active) > 0 {
		type fingerprintInput struct {
			AsOf           string `json:"as_of,omitempty"`
			MIMEType       string `json:"mime_type,omitempty"`
			ModifiedBefore string `json:"modified_before,omitempty"`
			ModifiedSince  string `json:"modified_since,omitempty"`
			PDFFilter      string `json:"pdf_filter,omitempty"`
			SourcePresent  bool   `json:"source_present,omitempty"`
			TagID          string `json:"tag_id,omitempty"`
			UnderNodeID    int64  `json:"under_node_id,omitempty"`
			UnderPath      string `json:"under_path,omitempty"`
		}
		encoded, _ := json.Marshal(fingerprintInput{ //nolint:errchkjson // the log only groups searches by this value
			AsOf:           in.AsOf,
			MIMEType:       in.MIMEType,
			ModifiedBefore: in.ModifiedBefore,
			ModifiedSince:  in.ModifiedSince,
			PDFFilter:      in.PDFFilter,
			SourcePresent:  in.SourcePresent,
			TagID:          in.TagID,
			UnderNodeID:    in.UnderNodeID,
			UnderPath:      in.UnderPath,
		})
		sum := sha256.Sum256(encoded)
		scopeFingerprint = "sha256:" + hex.EncodeToString(sum[:])
	}
	if len(active) == 0 {
		active = slices.Clone(in.ActiveFields)
	}
	return &MissLogFilters{
		TagID:            truncateRunes(in.TagID, missLogMaxTagID),
		MIMEType:         truncateRunes(in.MIMEType, missLogMaxMIMEType),
		UnderPath:        truncateRunes(in.UnderPath, missLogMaxUnderPath),
		UnderNodeID:      in.UnderNodeID,
		ModifiedSince:    truncateRunes(in.ModifiedSince, missLogMaxTimestamp),
		ModifiedBefore:   truncateRunes(in.ModifiedBefore, missLogMaxTimestamp),
		PDFFilter:        truncateRunes(in.PDFFilter, missLogMaxPDFFilter),
		SourcePresent:    in.SourcePresent,
		AsOf:             truncateRunes(in.AsOf, missLogMaxAsOf),
		Corpus:           truncateRunes(in.Corpus, missLogMaxCorpus),
		Syntax:           truncateRunes(in.Syntax, missLogMaxSyntax),
		ActiveFields:     active,
		ScopeFingerprint: scopeFingerprint,
	}
}

func truncateRunes(s string, maxRunes int) string {
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

// MissLogRequest describes the empty result accepted by a submitting client.
type MissLogRequest struct {
	Query            string          `json:"query" maxLength:"32768"`
	RequestedMode    string          `json:"requested_mode" enum:"auto,lexical,semantic,hybrid,fuzzy"`
	ActualMode       string          `json:"actual_mode" enum:"auto,lexical,semantic,hybrid,fuzzy"`
	Profile          string          `json:"profile,omitempty" maxLength:"128"`
	FenceFingerprint string          `json:"fence_fingerprint,omitempty" maxLength:"128"`
	Filters          *MissLogFilters `json:"filters,omitempty"`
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

// Validate checks the verdict and its expectation.
func (l MissLogLabel) Validate() error {
	switch l.Verdict {
	case MissLogVerdictMissing:
		if l.Expected == nil || l.Expected.NodeID < 1 || l.Expected.ContentVersionID == "" {
			return fmt.Errorf("%w: missing verdict requires a live file node and version", ErrInvalidMissLogLabel)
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

	ID        string        `json:"id"`
	CreatedAt time.Time     `json:"created_at"`
	Label     *MissLogLabel `json:"label,omitempty"`
}

// MissLogService owns sensitive local search receipts for one vault owner and
// one daemon lifetime. Portable metadata and telemetry never consume these records.
type MissLogService struct {
	mu         sync.Mutex
	dir        string
	files      []string        // Oldest first, ordered by creation time and sequence.
	labeled    map[string]bool // Cached labeled status by filename, populated lazily on prune.
	config     config.MissLogConfig
	logger     *slog.Logger
	writeFile  func(string, []byte, ...atomicfile.Option) error
	newID      func() string
	sequence   uint64
	orderReady bool
}

// NewMissLogService loads the file index and prunes expired and excess receipts.
func NewMissLogService(ctx context.Context, root string, cfg config.MissLogConfig, logger *slog.Logger) *MissLogService {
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
		labeled:   make(map[string]bool),
		config:    cfg,
		logger:    logger,
		writeFile: atomicfile.WriteFile,
		newID:     rand.Text,
	}
	if s.load(ctx) {
		if err := s.pruneLocked(ctx, recordtime.Now().UTC()); err != nil {
			logger.Warn("miss_log_prune_failed")
		}
	}
	return s
}

func (s *MissLogService) load(ctx context.Context) bool {
	entries, err := os.ReadDir(s.dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		s.logger.Warn("miss_log_load_failed")
		return false
	}
	s.files = nil
	clear(s.labeled)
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
			s.logger.Warn("miss_log_prune_failed")
		}
	}
	s.loadOrder()
	return s.orderReady
}

// Record stores a receipt accepted by the HTTP body limit. Failures leave the search usable.
func (s *MissLogService) Record(ctx context.Context, request MissLogRequest) {
	if s == nil || !s.config.Enabled {
		return
	}
	if request.Filters.isEmpty() {
		request.Filters = nil
	}
	if strings.TrimSpace(request.Query) == "" && !request.Filters.hasFilter() {
		return
	}
	receipt := MissLogReceipt{
		MissLogRequest: request,
		ID:             s.newID(),
		CreatedAt:      recordtime.Now().UTC(),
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
	if !s.orderReady {
		s.load(ctx)
	}
	if !s.orderReady || s.sequence == math.MaxUint64 {
		s.logger.Warn("miss_log_write_failed")
		return
	}
	sequence := s.sequence + 1
	if err := s.writeFile(filepath.Join(s.dir, missLogOrderFile), strconv.AppendUint(nil, sequence, 10), atomicfile.WithPrivate()); err != nil {
		s.logger.Warn("miss_log_write_failed")
		if !errors.Is(err, atomicfile.ErrPublished) {
			return
		}
	}
	s.sequence = sequence
	// Legacy IDs use base32, so the tilde sorts new records after legacy ties.
	name := fmt.Sprintf("%s-~%0*d-%s.json", receipt.CreatedAt.Format(missLogFileTimeLayout), missLogOrderDigits, sequence, receipt.ID)
	if err := s.writeFile(filepath.Join(s.dir, name), encoded, atomicfile.WithPrivate()); err != nil {
		s.logger.Warn("miss_log_write_failed")
		if !errors.Is(err, atomicfile.ErrPublished) {
			return
		}
	}
	index, _ := slices.BinarySearch(s.files, name)
	s.files = slices.Insert(s.files, index, name)
	s.labeled[name] = false
	if err := s.pruneLocked(context.WithoutCancel(ctx), receipt.CreatedAt); err != nil {
		s.logger.Warn("miss_log_prune_failed")
	}
}

// loadOrder retains cursor order after records are deleted or the service restarts.
func (s *MissLogService) loadOrder() {
	file, err := os.Open(filepath.Join(s.dir, missLogOrderFile))
	if errors.Is(err, fs.ErrNotExist) {
		for _, name := range s.files {
			if strings.Contains(name, "-~") {
				s.logger.Warn("miss_log_load_failed")
				return
			}
		}
		var seed [8]byte
		if _, err := rand.Read(seed[:]); err != nil {
			s.logger.Warn("miss_log_load_failed")
			return
		}
		s.sequence = binary.BigEndian.Uint64(seed[:]) >> 1
	} else if err != nil {
		s.logger.Warn("miss_log_load_failed")
		return
	} else {
		defer func() { _ = file.Close() }()
		data, err := io.ReadAll(io.LimitReader(file, missLogOrderDigits+1))
		if err != nil || len(data) > missLogOrderDigits {
			s.logger.Warn("miss_log_load_failed")
			return
		}
		s.sequence, err = strconv.ParseUint(string(data), 10, 64)
		if err != nil {
			s.logger.Warn("miss_log_load_failed")
			return
		}
	}
	s.orderReady = true
}

// List returns visible receipts newest first, including retained records when disabled.
// Passing before continues after an earlier page's cursor so deletions never shift
// later receipts out of view. The returned cursor is empty once the page was the last.
func (s *MissLogService) List(ctx context.Context, limit int, before string) ([]MissLogReceipt, string, error) {
	items := []MissLogReceipt{}
	if s == nil {
		return items, "", nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.pruneExpiredLocked(ctx, recordtime.Now().UTC()); err != nil {
		return nil, "", err
	}
	last := ""
	for i := len(s.files) - 1; i >= 0 && len(items) < limit; i-- {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		cursor := strings.TrimSuffix(s.files[i], ".json")
		if before != "" && cursor >= before {
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.dir, s.files[i]))
		if errors.Is(err, fs.ErrNotExist) {
			delete(s.labeled, s.files[i])
			s.files = slices.Delete(s.files, i, i+1)
			continue
		}
		if err != nil {
			return nil, "", err
		}
		var receipt MissLogReceipt
		if err := json.Unmarshal(data, &receipt); err != nil {
			return nil, "", err
		}
		s.labeled[s.files[i]] = receipt.Label != nil
		items = append(items, receipt)
		last = cursor
	}
	if len(items) < limit {
		last = ""
	}
	return items, last, nil
}

// SetLabel replaces the label of a retained receipt and returns the result.
// It keeps the original creation time and file name, so labeling does not
// extend retention or change listing order. Deletion, purge, and pruning hold
// the same lock, so a label never recreates a receipt they removed.
func (s *MissLogService) SetLabel(ctx context.Context, id string, label MissLogLabel) (MissLogReceipt, error) {
	if err := label.Validate(); err != nil {
		return MissLogReceipt{}, err
	}
	if s == nil {
		return MissLogReceipt{}, fs.ErrNotExist
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.pruneExpiredLocked(ctx, recordtime.Now().UTC()); err != nil {
		return MissLogReceipt{}, err
	}
	index := s.indexLocked(id)
	if index < 0 {
		return MissLogReceipt{}, fs.ErrNotExist
	}
	name := s.files[index]
	path := filepath.Join(s.dir, name)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		delete(s.labeled, name)
		s.files = slices.Delete(s.files, index, index+1)
		return MissLogReceipt{}, fs.ErrNotExist
	}
	if err != nil {
		return MissLogReceipt{}, err
	}
	var receipt MissLogReceipt
	if err := json.Unmarshal(data, &receipt); err != nil {
		return MissLogReceipt{}, err
	}
	receipt.Label = &label
	encoded, err := json.Marshal(receipt)
	if err != nil {
		return MissLogReceipt{}, err
	}
	if err := s.writeFile(path, encoded, atomicfile.WithPrivate()); err != nil {
		if !errors.Is(err, atomicfile.ErrPublished) {
			return MissLogReceipt{}, err
		}
		s.logger.Warn("miss_log_write_failed")
	}
	s.labeled[name] = true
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
	name := s.files[i]
	if err := os.Remove(filepath.Join(s.dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	delete(s.labeled, name)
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
	}
	s.files = nil
	clear(s.labeled)
	return nil
}

func (s *MissLogService) indexLocked(id string) int {
	suffix := "-" + id + ".json"
	return slices.IndexFunc(s.files, func(name string) bool { return strings.HasSuffix(name, suffix) })
}

// PruneExpired physically removes receipts past RetentionDays, even when
// recording is disabled.
func (s *MissLogService) PruneExpired(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pruneExpiredLocked(ctx, recordtime.Now().UTC())
}

// StartPruner periodically deletes expired receipts on a running daemon, even
// while recording is disabled or idle. The returned stop function cancels the
// loop and waits for it to exit.
func (s *MissLogService) StartPruner(ctx context.Context, interval time.Duration) func() {
	if s == nil || interval <= 0 {
		return func() {}
	}
	runCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				if err := s.PruneExpired(runCtx); err != nil && runCtx.Err() == nil {
					s.logger.Warn("miss_log_prune_failed")
				}
			}
		}
	})
	return func() {
		cancel()
		wg.Wait()
	}
}

func (s *MissLogService) pruneExpiredLocked(ctx context.Context, now time.Time) error {
	cutoff := now.AddDate(0, 0, -s.config.RetentionDays).Format(missLogFileTimeLayout)
	for len(s.files) > 0 && s.files[0] < cutoff {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := s.files[0]
		if err := os.Remove(filepath.Join(s.dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		delete(s.labeled, name)
		s.files = s.files[1:]
	}
	return nil
}

// pruneLocked removes receipts past RetentionDays and trims excess unlabeled
// receipts above MaxRecords. Operator-labeled receipts are exempt from count
// pruning so high search volume cannot evict reviewed labels.
func (s *MissLogService) pruneLocked(ctx context.Context, now time.Time) error {
	if err := s.pruneExpiredLocked(ctx, now); err != nil {
		return err
	}
	if len(s.files) <= s.config.MaxRecords {
		return nil
	}
	unlabeled := 0
	for _, name := range s.files {
		if !s.isLabeledLocked(name) {
			unlabeled++
		}
	}
	excess := unlabeled - s.config.MaxRecords
	for i := 0; i < len(s.files) && excess > 0; {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := s.files[i]
		if s.isLabeledLocked(name) {
			i++
			continue
		}
		if err := os.Remove(filepath.Join(s.dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		delete(s.labeled, name)
		s.files = slices.Delete(s.files, i, i+1)
		excess--
	}
	return nil
}

func (s *MissLogService) isLabeledLocked(name string) bool {
	if labeled, ok := s.labeled[name]; ok {
		return labeled
	}
	data, err := os.ReadFile(filepath.Join(s.dir, name))
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	var receipt MissLogReceipt
	if json.Unmarshal(data, &receipt) != nil {
		return false
	}
	labeled := receipt.Label != nil
	s.labeled[name] = labeled
	return labeled
}

func isMissLogFile(name string) bool {
	return strings.HasSuffix(name, ".json") || strings.Contains(name, ".json.tmp-") || strings.HasPrefix(name, "."+missLogOrderFile+".tmp-")
}
