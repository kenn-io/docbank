package misslog

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kit/atomicfile"
)

// Verdicts an operator can give a retained miss.
const (
	VerdictMissing     = "missing"
	VerdictNoneInVault = "none_in_vault"
)

// Label records an operator's judgment of one retained miss. A receipt
// without a label is unreviewed.
type Label struct {
	Verdict  string            `json:"verdict" enum:"missing,none_in_vault"`
	Expected *ExpectedDocument `json:"expected,omitempty"`
}

// ExpectedDocument pins the file version the operator expected the search to
// find, as it was when the miss was labeled.
type ExpectedDocument struct {
	NodeID           int64  `json:"node_id" minimum:"1"`
	ContentVersionID string `json:"content_version_id" format:"uuid"`
}

// ErrInvalidLabel reports a verdict and expectation that cannot go together.
var ErrInvalidLabel = errors.New("invalid miss log label")

// Validate checks the verdict and its optional expectation.
func (l Label) Validate() error {
	switch l.Verdict {
	case VerdictMissing:
		if l.Expected != nil && (l.Expected.NodeID < 1 || l.Expected.ContentVersionID == "") {
			return fmt.Errorf("%w: expected document needs a node and version", ErrInvalidLabel)
		}
	case VerdictNoneInVault:
		if l.Expected != nil {
			return fmt.Errorf("%w: none_in_vault takes no expected document", ErrInvalidLabel)
		}
	default:
		return fmt.Errorf("%w: unknown verdict", ErrInvalidLabel)
	}
	return nil
}

// SetLabel replaces the label of a retained receipt and returns the result.
// It keeps every recorded field and the file name, so the receipt keeps its
// place in retention and listing order. Deletion, purge, and pruning hold the
// same lock, so a label never recreates a receipt they removed.
func (s *Service) SetLabel(ctx context.Context, id string, label Label) (Receipt, error) {
	if err := label.Validate(); err != nil {
		return Receipt{}, err
	}
	if s == nil {
		return Receipt{}, fs.ErrNotExist
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Receipt{}, err
	}
	index := s.indexLocked(id)
	cutoff := time.Now().UTC().AddDate(0, 0, -s.config.RetentionDays).Format(fileTimeLayout)
	if index < 0 || s.files[index] < cutoff {
		return Receipt{}, fs.ErrNotExist
	}
	path := filepath.Join(s.dir, s.files[index])
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		s.files = slices.Delete(s.files, index, index+1)
		return Receipt{}, fs.ErrNotExist
	}
	if err != nil {
		return Receipt{}, err
	}
	receipt, err := decodeReceipt(data)
	if err != nil {
		return Receipt{}, err
	}
	// Rewrite only the version and label, keeping the recorded fields as written.
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(data, &fields); err != nil {
		return Receipt{}, err
	}
	encodedLabel, err := json.Marshal(label)
	if err != nil {
		return Receipt{}, err
	}
	fields["version"] = jsontext.Value(fmt.Appendf(nil, "%d", labeledReceiptVersion))
	fields["label"] = encodedLabel
	encoded, err := json.Marshal(fields, json.Deterministic(true))
	if err != nil {
		return Receipt{}, err
	}
	if err := s.writeFile(path, encoded, atomicfile.WithPrivate()); err != nil {
		if !errors.Is(err, atomicfile.ErrPublished) {
			return Receipt{}, err
		}
		s.logger.Warn("miss_log_write_failed")
	}
	receipt.Version = labeledReceiptVersion
	receipt.Label = &label
	return receipt, nil
}

// indexLocked returns the position of the receipt with this ID, or -1.
func (s *Service) indexLocked(id string) int {
	suffix := "-" + id + ".json"
	return slices.IndexFunc(s.files, func(name string) bool { return strings.HasSuffix(name, suffix) })
}
