package mailbox

import (
	"bytes"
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
	inventory := decoded.Evidence.Inventory
	usable := inventory != nil && inventory.State == document.EmailInventoryComplete
	if inventory != nil && inventory.Termination != nil {
		// Mailbox jobs keep the original even when a broken part stops decoding.
		switch inventory.Termination.Code {
		case document.EmailDiagnosticBoundaryUnclosed:
			usable = commit != nil || len(inventory.Parts) >= 2
		case document.EmailDiagnosticBoundaryMissing, document.EmailDiagnosticBoundaryInvalid,
			document.EmailDiagnosticTransferInvalid, document.EmailDiagnosticTransferUnsupported, document.EmailDiagnosticDepthLimit:
			usable = commit != nil
		default:
			// Other reasons keep the inventory's own state.
		}
	}
	if !usable {
		if commit != nil && inventory != nil && len(inventory.Messages) > 0 {
			populateOccurrenceSummaryFromMessage(&commit.occurrence, inventory.Messages[0])
		}
		return productionstore.MailboxTransferReceipt{}, fmt.Errorf("%w: %s", ErrRejected, rejectionDetail(decoded.Evidence))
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
	} else if messageDamaged(inventory) {
		notes = append(notes, "message is malformed, so some details or parts may be missing (the original message is kept whole)")
	}
	if separatorNote != "" {
		notes = append(notes, separatorNote)
	}
	if labelNote != "" {
		notes = append(notes, labelNote)
	}
	return strings.Join(notes, "; ")
}

func messageDamaged(inventory *document.EmailInventoryV1) bool {
	if inventory.Termination != nil {
		return true
	}
	damaged := func(d document.EmailDiagnosticV1) bool {
		switch d.Code {
		case document.EmailDiagnosticMalformedHeader, document.EmailDiagnosticInvalidHeader, document.EmailDiagnosticDuplicateHeader,
			document.EmailDiagnosticContentIDInvalid, document.EmailDiagnosticContentIDAmbiguous,
			document.EmailDiagnosticTransferInvalid, document.EmailDiagnosticTransferUnsupported:
			return true
		default:
			return false
		}
	}
	for _, part := range inventory.Parts {
		if part.Filename.State == document.EmailInterpretationInvalid || part.Filename.State == document.EmailInterpretationUnsupported {
			return true
		}
		if part.DispositionCount() > 1 || slices.ContainsFunc(part.Diagnostics, damaged) || slices.ContainsFunc(part.Media.Diagnostics, damaged) {
			return true
		}
	}
	for _, message := range inventory.Messages {
		if message.Date.State == document.EmailDateInvalid || slices.ContainsFunc(message.Diagnostics, damaged) || textUnread(message.Fields) {
			return true
		}
	}
	return false
}

// A failed encoded word can still leave readable text in the original header.
func textUnread(fields document.EmailFieldsV1) bool {
	for _, values := range [][]document.EmailDecodedFieldV1{fields.Subject, fields.From, fields.To, fields.Cc, fields.Bcc, fields.ReplyTo, fields.MessageID, fields.InReplyTo, fields.References} {
		for _, value := range values {
			if value.Text == nil {
				return true
			}
		}
	}
	return false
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

func rejectionDetail(evidence document.EmailV1) string {
	if evidence.Failure != nil && evidence.Failure.Detail != "" {
		return evidence.Failure.Detail
	}
	if evidence.Inventory != nil && evidence.Inventory.Termination != nil {
		t := evidence.Inventory.Termination
		switch t.Code {
		case document.EmailDiagnosticPartCountLimit:
			return "message has too many MIME parts"
		case document.EmailDiagnosticHeaderBytesLimit:
			return "message header block exceeds the size limit"
		case document.EmailDiagnosticHeaderTotalBytesLimit:
			return "message headers exceed the total size limit"
		case document.EmailDiagnosticHeaderFieldsLimit:
			return "message has too many header fields"
		case document.EmailDiagnosticHeaderTotalFieldsLimit:
			return "message has too many header fields in total"
		case document.EmailDiagnosticDecodedBytesLimit:
			return "message decoded content exceeds the size limit"
		case document.EmailDiagnosticPartBytesLimit:
			return "message part exceeds the size limit"
		case document.EmailDiagnosticBodyUTF8Limit, document.EmailDiagnosticBodyUTF8TotalLimit:
			return "message text body exceeds the size limit"
		case document.EmailDiagnosticHeaderDisplayLimit:
			return "message headers exceed the decoded display size limit"
		case document.EmailDiagnosticLimit:
			return "message produced too many format diagnostics"
		default:
		}
	}
	return "malformed or over-limit MIME inventory"
}

func populateOccurrenceSummaryFromMessage(o *productionstore.MailboxOccurrence, msg document.EmailMessageV1) {
	if o.Subject == "" {
		o.Subject = sanitizeSummaryField(firstDecodedField(msg.Fields.Subject), 512)
	}
	if o.From == "" {
		o.From = sanitizeSummaryField(firstDecodedField(msg.Fields.From), 512)
	}
	if o.Date == "" {
		if msg.Date.UTC != nil && *msg.Date.UTC != "" {
			o.Date = sanitizeSummaryField(*msg.Date.UTC, 128)
		} else if msg.Date.Civil != nil && *msg.Date.Civil != "" {
			o.Date = sanitizeSummaryField(*msg.Date.Civil, 128)
		}
	}
}

func firstDecodedField(fields []document.EmailDecodedFieldV1) string {
	for _, f := range fields {
		if f.Text != nil && strings.TrimSpace(*f.Text) != "" {
			return *f.Text
		}
	}
	return ""
}

func fillRejectedSummary(o *productionstore.MailboxOccurrence, headerSnippet []byte, separator string) {
	if o.Subject == "" || o.From == "" || o.Date == "" {
		subject, from, date := extractHeaderSummary(headerSnippet)
		if o.Subject == "" {
			o.Subject = sanitizeSummaryField(subject, 512)
		}
		if o.From == "" {
			o.From = sanitizeSummaryField(from, 512)
		}
		if o.Date == "" {
			o.Date = sanitizeSummaryField(date, 128)
		}
	}
	if o.From == "" || o.Date == "" {
		if sepSender, sepDate, ok := parseSeparator([]byte(separator)); ok {
			if o.From == "" {
				o.From = sanitizeSummaryField(sepSender, 512)
			}
			if o.Date == "" {
				o.Date = sanitizeSummaryField(sepDate, 128)
			}
		}
	}
}

func extractHeaderSummary(raw []byte) (subject, from, date string) {
	raw = bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))
	var current string
	var currentVal strings.Builder
	flush := func() {
		if current == "" {
			return
		}
		val := strings.TrimSpace(currentVal.String())
		switch current {
		case "subject":
			if subject == "" {
				subject = val
			}
		case "from":
			if from == "" {
				from = val
			}
		case "date":
			if date == "" {
				date = val
			}
		}
		current = ""
		currentVal.Reset()
	}
	for len(raw) > 0 {
		var line []byte
		if idx := bytes.IndexByte(raw, '\n'); idx >= 0 {
			line = raw[:idx]
			raw = raw[idx+1:]
		} else {
			line = raw
			raw = nil
		}
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		if len(line) == 0 {
			break
		}
		if line[0] == ' ' || line[0] == '\t' {
			if current != "" && currentVal.Len() < 4096 {
				trimmed := strings.TrimSpace(string(line))
				if trimmed != "" {
					if currentVal.Len() > 0 {
						currentVal.WriteByte(' ')
					}
					currentVal.WriteString(trimmed)
				}
			}
			continue
		}
		flush()
		colon := bytes.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(string(line[:colon])))
		if name == "subject" || name == "from" || name == "date" {
			current = name
			val := strings.TrimSpace(string(line[colon+1:]))
			if len(val) > 4096 {
				val = val[:4096]
			}
			currentVal.WriteString(val)
		}
	}
	flush()
	words := mime.WordDecoder{CharsetReader: charset.NewReaderLabel}
	decodeWord := func(v string) string {
		if v == "" {
			return ""
		}
		if decoded, err := words.DecodeHeader(v); err == nil && utf8.ValidString(decoded) {
			return decoded
		}
		return v
	}
	return decodeWord(subject), decodeWord(from), date
}

func sanitizeSummaryField(s string, maxBytes int) string {
	if s == "" {
		return ""
	}
	s = strings.ToValidUTF8(s, "?")
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= maxBytes {
		return s
	}
	// Truncate cleanly on a UTF-8 rune boundary.
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return strings.TrimSpace(s[:end])
}
