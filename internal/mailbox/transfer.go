package mailbox

import (
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html/charset"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/emailmime"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/productionstore"
)

var ErrRejected = errors.New("email occurrence rejected")

// Transfer accepts an explicitly identified EML from any registered archive.
// It does not discover or connect to another application's data or accounts.
func (s *Service) Transfer(ctx context.Context, owner string, request productionstore.MailboxTransferRequest, input io.Reader) (_ productionstore.MailboxTransferReceipt, retErr error) {
	run, err := s.Store.BeginIngest(ctx, "mailbox", "Explicit EML transfer")
	if err != nil {
		return productionstore.MailboxTransferReceipt{}, err
	}
	if request.Size < 1 || request.Size > 128<<20 {
		return productionstore.MailboxTransferReceipt{}, productionstore.ErrMailboxLimit
	}
	source, err := emailmime.NewSourceSpool(s.Spool)
	if err != nil {
		return productionstore.MailboxTransferReceipt{}, err
	}
	defer func() { retErr = errors.Join(retErr, source.Close()) }()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(source, h), io.LimitReader(contextReader{ctx, input}, request.Size+1))
	if err != nil {
		return productionstore.MailboxTransferReceipt{}, err
	}
	if n != request.Size || hex.EncodeToString(h.Sum(nil)) != request.SHA256 {
		return productionstore.MailboxTransferReceipt{}, corestore.ErrMailboxConflict
	}
	if _, err = source.Seek(0, io.SeekStart); err != nil {
		return productionstore.MailboxTransferReceipt{}, err
	}
	return s.transferSource(ctx, owner, run, request, source, nil, nil)
}

type occurrenceCommit struct {
	job        productionstore.MailboxJob
	occurrence productionstore.MailboxOccurrence
}

// transferSource borrows the scanner's verified source until publication ends.
// The decoder owns its independent verified inventory spool.
func (s *Service) transferSource(ctx context.Context, owner string, run photostore.IngestRun, request productionstore.MailboxTransferRequest, source *emailmime.SourceSpool, location *productionstore.MailboxLocation, commit *occurrenceCommit) (_ productionstore.MailboxTransferReceipt, retErr error) {
	decoded, err := emailmime.Decode(ctx, request.SHA256, request.Size, source, s.Spool)
	if decoded != nil {
		defer func() { retErr = errors.Join(retErr, decoded.Close()) }()
	}
	if err != nil {
		return productionstore.MailboxTransferReceipt{}, err
	}
	// Mailbox jobs can retain a deep forward with the parts decoded before
	// the depth limit. Direct transfers still reject over-limit messages.
	inventory := decoded.Evidence.Inventory
	usable := inventory != nil && inventory.State == document.EmailInventoryComplete
	if inventory != nil && inventory.Termination != nil && len(inventory.Parts) >= 2 {
		code := inventory.Termination.Code
		usable = code == document.EmailDiagnosticBoundaryUnclosed || commit != nil && code == document.EmailDiagnosticDepthLimit
	}
	if !usable {
		return productionstore.MailboxTransferReceipt{}, fmt.Errorf("%w: malformed or over-limit MIME inventory", ErrRejected)
	}
	if location != nil {
		labels, note, err := messageLabels(ctx, decoded)
		if err != nil {
			return productionstore.MailboxTransferReceipt{}, err
		}
		location.Labels = labels
		if commit != nil {
			commit.occurrence.Location = *location
			commit.occurrence.Reason = occurrenceReason(inventory, commit.occurrence.Reason, note)
		}
	}
	canonical, _, err := document.MarshalEmailV1(decoded.Evidence)
	if err != nil {
		return productionstore.MailboxTransferReceipt{}, err
	}
	p := productionstore.MailboxTransferPublication{Owner: owner, Run: run, Request: request, Email: peoplestore.EmailPublication{CanonicalJSON: canonical, Artifacts: []photostore.EmailPartArtifactRecord{}}, Location: location}
	var receipt productionstore.MailboxTransferReceipt
	err = s.mutate(ctx, func() error {
		return s.Blobs.WithMutation(ctx, func() error {
			if _, err := source.Seek(0, io.SeekStart); err != nil {
				return err
			}
			for _, a := range decoded.Artifacts() {
				p.Email.Artifacts = append(p.Email.Artifacts, photostore.EmailPartArtifactRecord{PartPath: a.PartPath, Role: string(a.Reference.Role), BlobSHA256: a.Reference.SHA256, Size: a.Reference.Size})
			}
			if err := s.stageMessage(ctx, source, decoded, request, p.Email.Artifacts); err != nil {
				return err
			}
			if commit != nil {
				return s.Store.CommitMailboxOccurrence(ctx, commit.job.ID, commit.job.Claim, commit.occurrence, &p)
			}
			var err error
			receipt, err = s.Store.PublishMailboxTransfer(ctx, p)
			return err
		})
	})
	return receipt, err
}

// Overlap durable file writes, but record receipts and report errors in MIME order.
func (s *Service) stageMessage(ctx context.Context, source io.Reader, decoded *emailmime.Result, request productionstore.MailboxTransferRequest, artifacts []photostore.EmailPartArtifactRecord) error {
	parts := []photostore.EmailPartArtifactRecord{{BlobSHA256: request.SHA256, Size: request.Size}}
	seen := map[string]bool{request.SHA256: true}
	for _, part := range artifacts {
		if !seen[part.BlobSHA256] {
			seen[part.BlobSHA256] = true
			parts = append(parts, part)
		}
	}
	const batchSize = 8
	for len(parts) > 0 {
		var wg sync.WaitGroup
		var receipts [batchSize]blob.WriteReceipt
		var writeErr, closeErr [batchSize]error
		batch := parts[:min(batchSize, len(parts))]
		for i, part := range batch {
			wg.Go(func() {
				r := source
				if part.PartPath != "" {
					reader, err := decoded.OpenArtifact(ctx, part.PartPath, part.Role)
					if err != nil {
						writeErr[i] = err
						return
					}
					defer func() { closeErr[i] = reader.Close() }()
					r = reader
				}
				receipts[i], writeErr[i] = s.Blobs.WriteDetailedContext(ctx, io.LimitReader(r, part.Size+1))
			})
		}
		wg.Wait()
		var first error
		for i, part := range batch {
			err := writeErr[i]
			if err == nil {
				err = s.recordBlob(ctx, receipts[i], part.BlobSHA256, part.Size)
			}
			if first == nil {
				first = errors.Join(err, closeErr[i])
			}
		}
		if first != nil {
			return first
		}
		parts = parts[len(batch):]
	}
	return nil
}

func (s *Service) recordBlob(ctx context.Context, wr blob.WriteReceipt, hash string, size int64) error {
	enc, err := wr.EncodingName()
	if err != nil {
		return err
	}
	if err = s.Store.RecordBlob(ctx, wr.Hash, wr.Size, corestore.BlobPhysical{Encoding: enc, StoredBytes: wr.StoredSize, PackEligible: wr.PackEligible, Created: wr.Created}); err != nil {
		return err
	}
	if wr.Hash != hash || wr.Size != size {
		return corestore.ErrMailboxConflict
	}
	return nil
}

func occurrenceReason(inventory *document.EmailInventoryV1, separatorNote, labelNote string) string {
	var notes []string
	if termination := inventory.Termination; termination != nil && termination.Code == document.EmailDiagnosticDepthLimit {
		notes = append(notes, "message nested too deep to open fully, so parts from that point on, including ordinary attachments, may not be saved separately (the original message is kept whole)")
	} else if note := messageDamageNote(inventory); note != "" {
		notes = append(notes, note)
	}
	if separatorNote != "" {
		notes = append(notes, separatorNote)
	}
	if labelNote != "" {
		notes = append(notes, labelNote)
	}
	return strings.Join(notes, "; ")
}

func messageDamageNote(inventory *document.EmailInventoryV1) string {
	if inventory.Termination != nil && inventory.Termination.Code == document.EmailDiagnosticBoundaryUnclosed {
		return "message ends before its closing boundary; some parts may be incomplete"
	}
	invalidHeader := func(d document.EmailDiagnosticV1) bool { return d.Code == document.EmailDiagnosticInvalidHeader }
	for _, part := range inventory.Parts {
		if slices.ContainsFunc(part.Diagnostics, func(d document.EmailDiagnosticV1) bool { return d.Code == document.EmailDiagnosticTransferInvalid }) {
			return "could not decode a message part fully; the original message is kept whole"
		}
		if slices.ContainsFunc(part.Diagnostics, invalidHeader) || slices.ContainsFunc(part.Media.Diagnostics, invalidHeader) {
			return "could not read a message header"
		}
	}
	for _, message := range inventory.Messages {
		if message.Date.State == document.EmailDateInvalid {
			return "could not read the message date"
		}
		if slices.ContainsFunc(message.Diagnostics, invalidHeader) {
			return "could not read a message header"
		}
	}
	return ""
}

// messageLabels returns the Gmail labels to keep, and a note for the receipt
// when some could not be kept. Labels never stop a message from being imported.
func messageLabels(ctx context.Context, decoded *emailmime.Result) ([]string, string, error) {
	labels := []string{}
	part := decoded.Evidence.Inventory.Parts[0]
	if part.HeaderBlock == nil {
		return labels, "", nil
	}
	reader, err := decoded.OpenArtifact(ctx, part.Path, string(document.EmailArtifactRawHeaders))
	if err != nil {
		return nil, "", err
	}
	raw, err := io.ReadAll(io.LimitReader(reader, (1<<20)+1))
	if err = errors.Join(err, reader.Close()); err != nil {
		return nil, "", err
	}
	words := mime.WordDecoder{CharsetReader: charset.NewReaderLabel}
	dropped := 0
	for _, header := range part.Headers {
		if header.Name == nil || *header.Name != "x-gmail-labels" {
			continue
		}
		value, err := emailmime.HeaderValue(raw, header)
		if err != nil {
			return nil, "", err
		}
		// A header that cannot be decoded is kept as written.
		if text, err := words.DecodeHeader(value); err == nil && utf8.ValidString(text) {
			value = text
		}
		list := csv.NewReader(strings.NewReader(value))
		list.FieldsPerRecord, list.LazyQuotes, list.TrimLeadingSpace = -1, true, true
		records, err := list.ReadAll()
		if err != nil {
			return nil, "", fmt.Errorf("split mailbox labels: %w", err)
		}
		for _, label := range slices.Concat(records...) {
			label = strings.TrimSpace(label)
			if label == "" {
				continue
			}
			// Control characters and invalid UTF-8 cannot be stored compactly or at all.
			if len(labels) >= 100 || len(label) > 256 || !utf8.ValidString(label) || strings.ContainsFunc(label, unicode.IsControl) {
				dropped++
				continue
			}
			labels = append(labels, label)
		}
	}
	note := ""
	if dropped > 0 {
		note = fmt.Sprintf("source labels not kept: %d (at most 100 labels of 256 bytes of readable text)", dropped)
	}
	return labels, note, nil
}
