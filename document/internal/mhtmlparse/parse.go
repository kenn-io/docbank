// Package mhtmlparse reads bounded multipart/related web archives in memory.
package mhtmlparse

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/textproto"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html/charset"
	"golang.org/x/text/encoding/charmap"
)

const (
	MediaType        = "multipart/related"
	MaxDocumentBytes = 100 << 20
	MaxHeaderBytes   = 64 << 10
	MaxDepth         = 8
	MaxPageBytes     = 16 << 20
)

var (
	ErrNotArchive = errors.New("not a web archive")
	ErrDepth      = errors.New("MHTML nesting exceeds limit")
	ErrPageBytes  = errors.New("saved page exceeds byte limit")
	ErrMalformed  = errors.New("invalid or unsupported MHTML")
)

type Limits struct {
	MaxDepth, MaxPageBytes int64
}

// Archive retains only the selected HTML and aggregate measurements.
type Archive struct {
	HTML      []byte
	XHTML     bool
	Parts     int64
	Depth     int64
	PageBytes int64
}

func envelope(data []byte) (map[string]string, []byte, bool) {
	prefix := data[:min(len(data), MaxHeaderBytes)]
	source := bytes.NewReader(prefix)
	reader := bufio.NewReader(source)
	headers, err := textproto.NewReader(reader).ReadMIMEHeader()
	if err != nil || len(headers.Values("Content-Type")) != 1 || len(headers.Values("Content-Transfer-Encoding")) > 1 {
		return nil, nil, false
	}
	typ, params, err := mime.ParseMediaType(headers.Get("Content-Type"))
	if err != nil || typ != MediaType || multipart.NewWriter(io.Discard).SetBoundary(params["boundary"]) != nil || !identityEncoding(headers) {
		return nil, nil, false
	}
	return params, data[len(prefix)-source.Len()-reader.Buffered():], true
}

// IsArchive reads only the archive headers, at most MaxHeaderBytes.
func IsArchive(head []byte) bool {
	_, _, ok := envelope(head)
	return ok
}

type parser struct {
	limits  Limits
	archive Archive
}

func Parse(ctx context.Context, data []byte, limits Limits) (Archive, error) {
	if err := ctx.Err(); err != nil {
		return Archive{}, err
	}
	params, body, ok := envelope(data)
	if !ok {
		return Archive{}, ErrNotArchive
	}
	if len(data) > MaxDocumentBytes {
		return Archive{}, ErrMalformed
	}
	p := parser{limits: Limits{
		MaxDepth: min(limits.MaxDepth, MaxDepth), MaxPageBytes: min(limits.MaxPageBytes, MaxPageBytes),
	}}
	if err := p.multipart(ctx, bytes.NewReader(body), params, 1); err != nil {
		return Archive{}, err
	}
	if len(p.archive.HTML) == 0 {
		return Archive{}, ErrMalformed
	}
	if err := ctx.Err(); err != nil {
		return Archive{}, err
	}
	return p.archive, nil
}

func contentID(value string) string {
	return strings.Trim(strings.TrimSpace(value), "<>")
}

// Resolve start within its multipart, so a nested part cannot steal a sibling's root.
func (p *parser) multipart(ctx context.Context, body io.Reader, params map[string]string, depth int64) error {
	if depth > p.limits.MaxDepth {
		return ErrDepth
	}
	p.archive.Depth = max(p.archive.Depth, depth)
	rawStart, hasStart := params["start"]
	start := contentID(rawStart)
	if (depth > 1 && multipart.NewWriter(io.Discard).SetBoundary(params["boundary"]) != nil) || (hasStart && start == "") {
		return ErrMalformed
	}
	reader := multipart.NewReader(body, params["boundary"])
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		part, err := reader.NextRawPart()
		if err == io.EOF { //nolint:errorlint // A wrapped EOF means the closing MIME boundary was missing.
			break
		}
		if err != nil {
			return ErrMalformed
		}
		p.archive.Parts++
		header := part.Header
		// Only the first matching HTML page is decoded to text. Duplicate
		// resource IDs and damaged frames cannot replace the chosen page.
		candidate := p.archive.HTML == nil && (start == "" || contentID(header.Get("Content-ID")) == start)
		typ, options, typeErr := mime.ParseMediaType(header.Get("Content-Type"))
		nested := strings.HasPrefix(typ, "multipart/")
		root := candidate && (nested || typ == "text/html" || typ == "application/xhtml+xml")
		if root && (typeErr != nil || len(header.Values("Content-Type")) != 1 ||
			len(header.Values("Content-ID")) > 1 || len(header.Values("Content-Transfer-Encoding")) > 1) {
			return ErrMalformed
		}
		if !root {
			continue
		}
		if nested {
			if !identityEncoding(header) {
				return ErrMalformed
			}
			err = p.multipart(ctx, part, options, depth+1)
		} else {
			err = p.leaf(part, typ, options["charset"])
		}
		if err != nil {
			return err
		}
	}
	if hasStart && p.archive.HTML == nil {
		return ErrMalformed
	}
	return nil
}

func identityEncoding(header textproto.MIMEHeader) bool {
	switch strings.ToLower(header.Get("Content-Transfer-Encoding")) {
	case "", "7bit", "8bit", "binary":
		return true
	}
	return false
}

func (p *parser) leaf(part *multipart.Part, typ, label string) error {
	limit := p.limits.MaxPageBytes
	var reader io.Reader = part
	switch strings.ToLower(part.Header.Get("Content-Transfer-Encoding")) {
	case "quoted-printable":
		reader = quotedprintable.NewReader(part)
	case "base64":
		reader = base64.NewDecoder(base64.StdEncoding, part)
	default:
		if !identityEncoding(part.Header) {
			return ErrMalformed
		}
	}
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return ErrMalformed
	}
	size := int64(len(data))
	if size <= limit {
		data, err = decodeText(data, label, limit, typ == "application/xhtml+xml")
		if err != nil {
			return err
		}
		if len(data) == 0 {
			return ErrMalformed
		}
		size = max(size, int64(len(data)))
	}
	if size > limit {
		return ErrPageBytes
	}
	p.archive.HTML, p.archive.XHTML, p.archive.PageBytes = data, typ == "application/xhtml+xml", size
	return nil
}

func decodeText(data []byte, label string, limit int64, xhtml bool) ([]byte, error) {
	if label == "" && xhtml && bytes.HasPrefix(data, []byte("<?xml")) {
		decoder := xml.NewDecoder(bytes.NewReader(data))
		decoder.CharsetReader = func(encoding string, body io.Reader) (io.Reader, error) {
			label = encoding
			return body, nil
		}
		if _, err := decoder.Token(); err != nil {
			return nil, ErrMalformed
		}
		// encoding/xml doesn't call CharsetReader for UTF-8.
		if label == "" {
			label = "utf-8"
		}
	}
	if label == "" {
		enc, name, _ := charset.DetermineEncoding(data, "")
		label = name
		// An explicit Windows-1252 label uses charset.Lookup's wrapper.
		if enc == charmap.Windows1252 && (xhtml || utf8.Valid(data)) {
			label = "utf-8"
		}
	}
	enc, name := charset.Lookup(label)
	if enc == nil || name == "replacement" {
		return nil, ErrMalformed
	}
	// The decoder replaces damaged sequences in HTML. XML requires valid input.
	if name != "utf-8" || !xhtml && !utf8.Valid(data) {
		decoded, err := io.ReadAll(io.LimitReader(enc.NewDecoder().Reader(bytes.NewReader(data)), limit+1))
		if err != nil || xhtml && bytes.Contains(decoded, []byte("\ufffd")) {
			return nil, ErrMalformed
		}
		data = decoded
	}
	if int64(len(data)) > limit {
		return data, nil // Preserve the overflow byte for the caller's limit classification.
	}
	if xhtml {
		if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
			return nil, ErrMalformed
		}
	} else if bytes.IndexByte(data, 0) >= 0 {
		data = bytes.ReplaceAll(data, []byte{0}, nil)
	}
	return bytes.TrimPrefix(data, []byte("\ufeff")), nil
}
