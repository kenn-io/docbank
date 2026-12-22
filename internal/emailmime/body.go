package emailmime

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"go.kenn.io/docbank/document"
	"golang.org/x/net/html/charset"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/ianaindex"
	"golang.org/x/text/transform"
)

func (d *decoder) deriveBody(partPath, mediaType, charsetName, payloadName string) (refResult *document.EmailArtifactRefV1, stateResult document.EmailDisplayState, diagnosticsResult []document.EmailDiagnosticV1, resultErr error) {
	file, err := d.spool.openRegular(payloadName)
	if err != nil {
		return nil, document.EmailDisplayFailed, nil, err
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			resultErr = errors.Join(resultErr, &spoolIOError{err: closeErr})
		}
	}()
	limit := d.limits.BodyUTF8Bytes
	limitCode := document.EmailDiagnosticBodyUTF8Limit
	if mediaType == "text/html" && d.limits.HTMLDisplayBytes < limit {
		limit = d.limits.HTMLDisplayBytes
		limitCode = document.EmailDiagnosticHTMLDisplayLimit
	}
	var diagnostics []document.EmailDiagnosticV1
	var reader io.Reader = infrastructureMarkingReader{reader: file}
	charsetName = strings.TrimSpace(strings.ToLower(charsetName))
	enc, canonical := charset.Lookup(charsetName)
	// HTML charset lookup folds US-ASCII into Windows-1252.
	declared, _ := ianaindex.MIME.Encoding(charsetName)
	asciiEncoding, _ := ianaindex.MIME.Encoding("us-ascii")
	ascii := charsetName == "ascii" || declared == asciiEncoding
	var recovery bodyRecovery
	if ascii || enc == nil || canonical == "utf-8" {
		if charsetName == "" {
			diagnostics = append(diagnostics, d.diagnostic(document.EmailDiagnosticCharsetMissing, document.EmailOperationCharset, partPath, nil, "text body has no declared charset")...)
		} else if enc == nil && !ascii {
			diagnostics = append(diagnostics, d.diagnostic(document.EmailDiagnosticCharsetUnsupported, document.EmailOperationCharset, partPath, nil, "declared charset is unsupported")...)
		}
		reader = transform.NewReader(reader, &recovery)
	} else {
		reader = enc.NewDecoder().Reader(reader)
	}
	ref, err := d.storeStreamLimited(partPath, document.EmailArtifactBodyUTF8, reader, limit, &d.bodyUTF8Bytes, d.limits.AggregateBodyUTF8Bytes, limitCode, document.EmailDiagnosticBodyUTF8TotalLimit, document.EmailOperationCharset)
	if recovery.invalid || ascii && recovery.nonASCII {
		detail := "text body contains invalid UTF-8"
		if ascii {
			detail = "declared US-ASCII body contains a non-ASCII byte"
		}
		diagnostics = append(diagnostics, d.diagnostic(document.EmailDiagnosticCharsetInvalid, document.EmailOperationCharset, partPath, nil, detail)...)
	}
	if err != nil {
		if hasOperationalFailure(err) {
			return nil, document.EmailDisplayFailed, diagnostics, err
		}
		if policy, ok := errors.AsType[*policyLimitError](err); ok {
			diagnostics = append(diagnostics, d.diagnostic(policy.code, policy.operation, partPath, nil, "body display exceeds its declared byte limit")...)
			return nil, document.EmailDisplayTooLarge, diagnostics, nil
		}
		diagnostics = append(diagnostics, d.diagnostic(document.EmailDiagnosticCharsetInvalid, document.EmailOperationCharset, partPath, nil, "charset conversion failed")...)
		return nil, document.EmailDisplayFailed, diagnostics, nil
	}
	if charsetName != "" || recovery.invalid {
		replacement, replacementErr := d.artifactContainsReplacement(d.artifactFilename(partPath, document.EmailArtifactBodyUTF8))
		if replacementErr != nil {
			return nil, document.EmailDisplayFailed, diagnostics, replacementErr
		}
		if replacement {
			diagnostics = append(diagnostics, d.diagnostic(document.EmailDiagnosticCharsetReplacement, document.EmailOperationCharset, partPath, nil, "charset conversion emitted a replacement rune")...)
		}
	}
	return ref, document.EmailDisplayAvailable, diagnostics, nil
}

type bodyRecovery struct {
	transform.NopResetter
	started, invalid, nonASCII bool
}

func (r *bodyRecovery) Transform(dst, src []byte, atEOF bool) (written, read int, err error) {
	if !r.started {
		if len(src) < 2 && !atEOF {
			return 0, 0, transform.ErrShortSrc
		}
		if bytes.HasPrefix(src, []byte("\xff\xfe")) || bytes.HasPrefix(src, []byte("\xfe\xff")) {
			return 0, 0, errors.New("unexpected UTF-16 byte-order mark")
		}
		r.started = true
	}
	return r.recoverText(dst, src, atEOF)
}

func (r *bodyRecovery) recoverText(dst, src []byte, atEOF bool) (written, read int, err error) {
	for read < len(src) {
		if !atEOF && !utf8.FullRune(src[read:]) {
			return written, read, transform.ErrShortSrc
		}
		value, size := utf8.DecodeRune(src[read:])
		if value >= utf8.RuneSelf {
			r.nonASCII = true
		}
		if value == utf8.RuneError && size == 1 {
			r.invalid = true
			value = charmap.Windows1252.DecodeByte(src[read])
		}
		if len(dst)-written < utf8.RuneLen(value) {
			return written, read, transform.ErrShortDst
		}
		written += utf8.EncodeRune(dst[written:], value)
		read += size
	}
	return written, read, nil
}

func (d *decoder) artifactContainsReplacement(name string) (result bool, resultErr error) {
	file, err := d.spool.openRegular(name)
	if err != nil {
		return false, err
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			resultErr = errors.Join(resultErr, &spoolIOError{err: closeErr})
		}
	}()
	reader := bufio.NewReader(file)
	for {
		value, size, readErr := reader.ReadRune()
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return false, nil
			}
			return false, fmt.Errorf("read UTF-8 body artifact: %w", readErr)
		}
		if value == utf8.RuneError && size == 3 {
			return true, nil
		}
	}
}
