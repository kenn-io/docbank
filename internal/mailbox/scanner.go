package mailbox

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"strings"
	"time"

	"go.kenn.io/docbank/internal/emailmime"
	"go.kenn.io/docbank/internal/productionstore"
)

// Separator layouts and explicit From-line dialect handling are narrowly
// adapted from kenn-io/msgvault 98ef7c85e4f8585be35759594d119c70faeca4e3
// (MIT; see NOTICE). Storage and bounded scanning are Docbank's own.
var separatorLayouts = []string{
	"Mon Jan 2 15:04:05 2006", "Mon Jan 2 15:04:05 -0700 2006", "Mon Jan 2 15:04:05 -07:00 2006", "Mon Jan 2 15:04:05 MST 2006",
	"Mon Jan 2 15:04:05 2006 -0700", "Mon Jan 2 15:04:05 2006 -07:00", "Mon Jan 2 15:04:05 2006 MST",
	"Mon Jan 2 15:04 2006", "Mon Jan 2 15:04 -0700 2006", "Mon Jan 2 15:04 MST 2006",
	"Jan 2 15:04:05 2006", "Jan 2 15:04:05 -0700 2006", "Jan 2 15:04:05 MST 2006",
}

func parseSeparator(line []byte) (string, string, bool) {
	if len(line) > 4096 || !bytes.HasPrefix(line, []byte("From ")) {
		return "", "", false
	}
	rest := strings.TrimLeft(string(line[len("From "):]), " \t")
	inQuote, escaped := false, false
	i := 0
	for ; i < len(rest); i++ {
		c := rest[i]
		if inQuote {
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inQuote = false
			}
			continue
		}
		if c == '"' {
			inQuote = true
		} else if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			break
		}
	}
	if i == 0 || inQuote {
		return "", "", false
	}
	sender := rest[:i]
	dateFields := strings.Fields(rest[i:])
	if len(dateFields) >= 7 && dateFields[len(dateFields)-3] == "remote" && dateFields[len(dateFields)-2] == "from" {
		dateFields = dateFields[:len(dateFields)-3]
	}
	if len(dateFields) < 4 {
		return "", "", false
	}
	date := strings.Join(dateFields, " ")
	for _, layout := range separatorLayouts {
		if _, err := time.Parse(layout, date); err == nil {
			return sender, date, true
		}
	}
	return "", "", false
}

func validSeparator(line []byte) bool {
	_, _, ok := parseSeparator(line)
	return ok
}

// validSeparatorV1 preserves the pre-v2 separator check for in-flight v1 jobs
// resuming across an upgrade so unpublished occurrence boundaries do not shift.
func validSeparatorV1(line []byte) bool {
	if len(line) > 4096 || !bytes.HasPrefix(line, []byte("From ")) {
		return false
	}
	fields := strings.Fields(string(line))
	if len(fields) < 6 {
		return false
	}
	date := strings.Join(fields[2:], " ")
	for _, layout := range separatorLayouts {
		if _, err := time.Parse(layout, date); err == nil {
			return true
		}
	}
	return false
}

func invalidFirstLineError(line []byte) error {
	if bytes.HasPrefix(line, []byte("!BDN")) {
		return invalidInputError("Outlook .pst archives are not supported; export the mailbox as .mbox first")
	}
	if bytes.HasPrefix(line, []byte("PK\x03\x04")) || bytes.HasPrefix(line, []byte("PK\x05\x06")) {
		return invalidInputError("file is a ZIP archive, not an .mbox file; rename it to end in .zip to import it")
	}
	if looksLikeEMLHeader(line) {
		return invalidInputError("file looks like a single .eml message, not an .mbox archive; import individual emails with docbank document add or upload them as files")
	}
	return invalidInputError(`file is not a valid .mbox archive (expected a "From " message separator on the first line)`)
}

func looksLikeEMLHeader(line []byte) bool {
	line = bytes.TrimPrefix(line, []byte("\xef\xbb\xbf"))
	colon := bytes.IndexByte(line, ':')
	if colon < 1 || colon > 64 {
		return false
	}
	nameBytes := line[:colon]
	for _, b := range nameBytes {
		if b <= 32 || b >= 127 {
			return false
		}
	}
	name := strings.ToLower(string(nameBytes))
	switch name {
	case "from", "return-path", "delivered-to", "received", "subject", "date", "to", "cc", "bcc",
		"reply-to", "message-id", "in-reply-to", "references", "mime-version", "content-type",
		"content-transfer-encoding", "dkim-signature", "authentication-results",
		"arc-seal", "arc-message-signature", "arc-authentication-results":
		return true
	}
	return strings.HasPrefix(name, "x-") && len(name) > 2
}

type Message struct {
	Sequence      int64                  `json:"sequence"`
	Start         int64                  `json:"start"`
	End           int64                  `json:"end"`
	Separator     string                 `json:"separator"`
	RawSHA256     string                 `json:"raw_sha256"`
	EMLSHA256     string                 `json:"eml_sha256"`
	EMLSize       int64                  `json:"eml_size"`
	Note          string                 `json:"-"`
	Rejection     string                 `json:"rejection,omitempty"`
	EML           *emailmime.SourceSpool `json:"-"`
	headerSnippet []byte
}

func (m *Message) Close() error {
	if m.EML == nil {
		return nil
	}
	f := m.EML
	m.EML = nil
	return f.Close()
}

type Scanner struct {
	r                       *bufio.Reader
	dialect, spool          string
	limit, offset, sequence int64
	pending                 []byte
	pendingOffset           int64
	eof                     bool
	legacySeparators        bool
}

func (s *Scanner) isSeparator(line []byte) bool {
	if s.legacySeparators {
		return validSeparatorV1(line)
	}
	return validSeparator(line)
}

func NewScanner(r io.Reader, dialect, spool string, limit int64) (*Scanner, error) {
	if dialect == "" {
		dialect = "mboxrd"
	}
	if (dialect != "mboxrd" && dialect != "mboxo") || limit <= 0 || limit > 128<<20 {
		return nil, productionstore.ErrMailboxInvalid
	}
	return &Scanner{r: bufio.NewReaderSize(r, 64<<10), dialect: dialect, spool: spool, limit: limit}, nil
}
func (s *Scanner) Next(ctx context.Context) (_ *Message, retErr error) {
	if s.eof {
		return nil, io.EOF
	}
	start := s.pendingOffset
	sep := s.pending
	s.pending = nil
	if sep == nil {
		line, err := s.r.ReadSlice('\n')
		start = s.offset
		s.offset += int64(len(line))
		if errors.Is(err, io.EOF) && len(line) == 0 {
			s.eof = true
			if s.sequence == 0 {
				return nil, invalidInputError("mailbox file is empty")
			}
			return nil, io.EOF
		}
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, bufio.ErrBufferFull) {
			return nil, productionstore.ErrMailboxInvalid
		}
		if errors.Is(err, bufio.ErrBufferFull) || !s.isSeparator(line) {
			return nil, invalidFirstLineError(line)
		}
		sep = bytes.Clone(line)
	}
	s.sequence++
	m := &Message{Sequence: s.sequence, Start: start, Separator: strings.ToValidUTF8(string(sep), "?")}
	if m.Separator != string(sep) {
		m.Note = "the From line before this message has unreadable bytes, shown as ?"
	}
	var err error
	m.EML, err = emailmime.NewSourceSpool(s.spool)
	if err != nil {
		return nil, err
	}
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, m.Close())
		}
	}()
	raw := sha256.New()
	_, _ = raw.Write(sep)
	eml := sha256.New()
	writer := &messageWriter{m: m, hash: eml, limit: s.limit}
	atStart := true
	transform := lineUnescaper{writer: writer, dialect: s.dialect}
	for {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		offset := s.offset
		fragment, readErr := s.r.ReadSlice('\n')
		s.offset += int64(len(fragment))
		if atStart && !errors.Is(readErr, bufio.ErrBufferFull) && s.isSeparator(fragment) {
			s.pending = bytes.Clone(fragment)
			s.pendingOffset = offset
			m.End = offset
			break
		}
		if len(fragment) > 0 {
			_, _ = raw.Write(fragment)
			if _, err = transform.Write(fragment); err != nil {
				return nil, err
			}
		}
		if !errors.Is(readErr, bufio.ErrBufferFull) {
			if err = transform.finish(); err != nil {
				return nil, err
			}
			transform = lineUnescaper{writer: writer, dialect: s.dialect}
			atStart = true
		} else {
			atStart = false
		}
		if errors.Is(readErr, io.EOF) {
			s.eof = true
			m.End = s.offset
			break
		}
		if readErr != nil && !errors.Is(readErr, bufio.ErrBufferFull) {
			return nil, fmt.Errorf("read mailbox fragment: %w", readErr)
		}
	}
	m.RawSHA256 = hex.EncodeToString(raw.Sum(nil))
	m.EMLSHA256 = hex.EncodeToString(eml.Sum(nil))
	if m.EMLSize == 0 {
		m.Rejection = "empty_message"
	}
	if m.Rejection != "" {
		if err = m.Close(); err != nil {
			return nil, err
		}
		return m, nil
	}
	if _, err = m.EML.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return m, nil
}

const maxHeaderSnippet = 64 << 10

type messageWriter struct {
	m          *Message
	hash       hash.Hash
	limit      int64
	headerDone bool
}

func (w *messageWriter) Write(p []byte) (int, error) {
	_, _ = w.hash.Write(p)
	w.captureHeaderSnippet(p)
	w.m.EMLSize += int64(len(p))
	if w.m.Rejection != "" {
		return len(p), nil
	}
	if w.m.EMLSize > w.limit {
		w.m.Rejection = "message_too_large"
		return len(p), nil
	}
	n, err := w.m.EML.Write(p)
	return n, err
}

func (w *messageWriter) captureHeaderSnippet(p []byte) {
	if w.headerDone || len(p) == 0 || len(w.m.headerSnippet) >= maxHeaderSnippet {
		return
	}
	prevLen := len(w.m.headerSnippet)
	remaining := maxHeaderSnippet - prevLen
	w.m.headerSnippet = append(w.m.headerSnippet, p[:min(len(p), remaining)]...)
	if w.m.headerSnippet[0] == '\n' || bytes.HasPrefix(w.m.headerSnippet, []byte("\r\n")) {
		w.m.headerSnippet = w.m.headerSnippet[:0]
		w.headerDone = true
		return
	}
	scanStart := max(0, prevLen-3)
	tail := w.m.headerSnippet[scanStart:]
	if idx := bytes.Index(tail, []byte("\r\n\r\n")); idx >= 0 {
		w.m.headerSnippet = w.m.headerSnippet[:scanStart+idx+4]
		w.headerDone = true
		return
	}
	if idx := bytes.Index(tail, []byte("\n\n")); idx >= 0 {
		w.m.headerSnippet = w.m.headerSnippet[:scanStart+idx+2]
		w.headerDone = true
	}
}

type lineUnescaper struct {
	writer  io.Writer
	dialect string
	quotes  int64
	probe   []byte
	decided bool
}

func (l *lineUnescaper) Write(p []byte) (int, error) {
	count := len(p)
	for len(p) > 0 && !l.decided {
		b := p[0]
		p = p[1:]
		if len(l.probe) == 0 && b == '>' {
			l.quotes++
			continue
		}
		l.probe = append(l.probe, b)
		if l.quotes == 0 || !bytes.Equal(l.probe, []byte("From ")[:len(l.probe)]) || len(l.probe) == 5 {
			if err := l.flush(); err != nil {
				return 0, err
			}
		}
	}
	if len(p) > 0 {
		if _, err := l.writer.Write(p); err != nil {
			return 0, err
		}
	}
	return count, nil
}
func (l *lineUnescaper) flush() error {
	q := l.quotes
	if bytes.Equal(l.probe, []byte("From ")) && q > 0 && (l.dialect == "mboxrd" || q == 1) {
		q--
	}
	block := bytes.Repeat([]byte{'>'}, 4096)
	for q > 0 {
		n := min(q, int64(len(block)))
		if _, err := l.writer.Write(block[:n]); err != nil {
			return err
		}
		q -= n
	}
	if _, err := l.writer.Write(l.probe); err != nil {
		return err
	}
	l.decided = true
	return nil
}
func (l *lineUnescaper) finish() error {
	if !l.decided {
		return l.flush()
	}
	return nil
}
