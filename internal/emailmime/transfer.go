package emailmime

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime/quotedprintable"
	"strings"
)

var errTransferUnsupported = errors.New("email MIME transfer encoding is unsupported")

type infrastructureReadError struct{ err error }

func (e *infrastructureReadError) Error() string {
	return fmt.Sprintf("read email MIME spool: %v", e.err)
}
func (e *infrastructureReadError) Unwrap() error { return e.err }

type infrastructureMarkingReader struct{ reader io.Reader }

func (r infrastructureMarkingReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, errBoundaryUnclosed) {
		return n, &infrastructureReadError{err: err}
	}
	return n, err
}

func transferDecodedReader(reader io.Reader, encoding string, sourceSize int64) (io.Reader, error) {
	marked := infrastructureMarkingReader{reader: reader}
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "", "7bit", "8bit", "binary":
		return marked, nil
	case "base64":
		return base64.NewDecoder(base64.StdEncoding, marked), nil
	case "quoted-printable":
		// Leave room to detect EOF after a final line of exactly 1 MiB.
		return quotedprintable.NewReader(bufio.NewReaderSize(marked, int(min(sourceSize, 1<<20))+1)), nil
	default:
		return nil, errTransferUnsupported
	}
}

// transferEncodingName drops the bracketed comments RFC 2045 allows around
// the encoding name, and a stray semicolon with anything after it.
func transferEncodingName(value string) string {
	var name strings.Builder
	depth := 0
	for _, r := range value {
		switch {
		case r == '(':
			depth++
		case r == ')' && depth > 0:
			depth--
		case depth == 0:
			name.WriteRune(r)
		}
	}
	encoding, _, _ := strings.Cut(name.String(), ";")
	return strings.ToLower(strings.TrimSpace(encoding))
}

// base64Text skips bytes outside the base64 alphabet, as RFC 2045 asks. A later
// line that starts with the same such byte twice ends the data: mailing lists
// add footers below a line of "_" or "-".
type base64Text struct {
	source                          *bufio.Reader
	lineStart, seen, ended, dropped bool
}

func newBase64Text(source io.Reader) *base64Text {
	return &base64Text{source: bufio.NewReader(infrastructureMarkingReader{reader: source}), lineStart: true}
}

func (r *base64Text) Read(p []byte) (n int, err error) {
	for n < len(p) && !r.ended {
		value, err := r.source.ReadByte()
		if errors.Is(err, io.EOF) {
			// The base64 decoder compares with io.EOF, so it stays unwrapped.
			return n, io.EOF
		}
		if err != nil {
			return n, fmt.Errorf("read base64 text: %w", err)
		}
		switch {
		case value == '\r' || value == '\n':
			r.lineStart = true
		case value == '+' || value == '/' || value == '=' || '0' <= value && value <= '9' ||
			'A' <= value && value <= 'Z' || 'a' <= value && value <= 'z':
			p[n] = value
			n++
			r.lineStart, r.seen = false, true
		default:
			r.dropped = true
			if value != ' ' && value != '\t' {
				next, _ := r.source.Peek(1) // A read error returns on the next read.
				r.ended = r.lineStart && r.seen && len(next) == 1 && next[0] == value
				r.lineStart = false
			}
		}
	}
	if r.ended {
		// Read the rest so that a missing closing boundary is still reported.
		if err := drainPart(r.source); err != nil {
			return n, err
		}
		return n, io.EOF
	}
	return n, nil
}

// partialReader ends a stream normally at damage that leaves readable bytes
// behind: a missing closing boundary, or with encoding set, malformed transfer
// data. It returns the error when nothing could be read.
type partialReader struct {
	decoded, source   io.Reader
	encoding          string
	read              bool
	unclosed, invalid bool
}

func (r *partialReader) Read(p []byte) (int, error) {
	if r.unclosed || r.invalid {
		return 0, io.EOF
	}
	n, err := r.decoded.Read(p)
	r.read = r.read || n > 0
	if err == nil || !r.read {
		return n, err
	}
	switch {
	case errors.Is(err, errBoundaryUnclosed):
		r.unclosed = true
	case !errors.Is(err, io.EOF) && malformedTransferError(err, r.encoding):
		r.invalid = true
		if drainErr := drainPart(r.source); errors.Is(drainErr, errBoundaryUnclosed) {
			r.unclosed = true
		} else if drainErr != nil {
			return n, drainErr
		}
	default:
		return n, err
	}
	return n, io.EOF
}

func hasOperationalFailure(err error) bool {
	if err == nil {
		return false
	}
	var infrastructure *infrastructureReadError
	var storage *spoolIOError
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.As(err, &infrastructure) || errors.As(err, &storage)
}

func malformedTransferError(err error, encoding string) bool {
	if hasOperationalFailure(err) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "base64":
		var corrupt base64.CorruptInputError
		return errors.As(err, &corrupt) || errors.Is(err, io.ErrUnexpectedEOF)
	case "quoted-printable":
		return errors.Is(err, bufio.ErrBufferFull) || strings.HasPrefix(err.Error(), "quotedprintable:") || errors.Is(err, io.ErrUnexpectedEOF)
	default:
		return false
	}
}

func drainPart(ctxReader io.Reader) error {
	buffer := make([]byte, 32<<10)
	for {
		n, err := ctxReader.Read(buffer)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if n == 0 {
			return io.ErrNoProgress
		}
	}
}
