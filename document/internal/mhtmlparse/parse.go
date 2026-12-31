// Package mhtmlparse reads bounded multipart/related web archives in memory.
package mhtmlparse

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/textproto"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html/charset"
)

const (
	MediaType        = "multipart/related"
	MaxDocumentBytes = 100 << 20
	MaxHeaderBytes   = 64 << 10
	MaxParts         = 1000
	MaxDepth         = 8
	MaxPartBytes     = 16 << 20
)

var (
	ErrParts         = errors.New("MHTML part count exceeds limit")
	ErrDepth         = errors.New("MHTML nesting exceeds limit")
	ErrPartBytes     = errors.New("MHTML part exceeds byte limit")
	ErrExpandedBytes = errors.New("MHTML expansion exceeds byte limit")
	ErrMalformed     = errors.New("invalid or unsupported MHTML")
)

type Limits struct {
	MaxParts, MaxDepth, MaxPartBytes, MaxExpandedBytes int64
}

// Archive retains only the selected HTML and aggregate measurements. Resources
// are used to classify references, never opened as URLs or local paths.
type Archive struct {
	HTML          []byte
	XHTML         bool
	External      bool
	Parts         int64
	Depth         int64
	LargestPart   int64
	ExpandedBytes int64
	Characters    int64
	Lines         int64
}

// LooksLike requires a web archive envelope and a matching opening delimiter.
// A related HTML email can have the same MIME tree. Keep addressed or
// delivered messages on the mail path, including messages with inline images.
func LooksLike(data []byte) bool {
	_, _, ok := envelope(data)
	return ok
}

func envelope(data []byte) (map[string]string, []byte, bool) {
	prefix := data[:min(len(data), MaxHeaderBytes)]
	source := bytes.NewReader(prefix)
	reader := bufio.NewReader(source)
	headers, err := textproto.NewReader(reader).ReadMIMEHeader()
	if err != nil || len(headers.Values("Content-Type")) != 1 || len(headers.Values("Content-Transfer-Encoding")) > 1 {
		return nil, nil, false
	}
	for _, key := range []string{"To", "Cc", "Bcc", "Return-Path", "Received", "Delivered-To", "Sender"} {
		if len(headers.Values(key)) != 0 {
			return nil, nil, false
		}
	}
	// Browsers may supply a producer label such as "From: <Saved by Blink>".
	if strings.Contains(headers.Get("From"), "@") {
		return nil, nil, false
	}
	typ, params, err := mime.ParseMediaType(headers.Get("Content-Type"))
	if err != nil || typ != MediaType || !validBoundary(params["boundary"]) || !identityEncoding(headers) {
		return nil, nil, false
	}
	switch strings.ToLower(params["type"]) {
	case "", "text/html", "application/xhtml+xml", "multipart/alternative", MediaType:
	default:
		return nil, nil, false
	}
	offset := len(prefix) - source.Len() - reader.Buffered()
	delimiter := []byte("--" + params["boundary"])
	for line := range bytes.SplitSeq(prefix[offset:], []byte{'\n'}) {
		if bytes.Equal(bytes.TrimRight(line, " \t\r"), delimiter) {
			return params, data[offset:], true
		}
	}
	return nil, nil, false
}

func validBoundary(value string) bool {
	if len(value) == 0 || len(value) > 70 || strings.HasSuffix(value, " ") {
		return false
	}
	for _, ch := range value {
		switch {
		case ch >= 'a' && ch <= 'z', ch >= 'A' && ch <= 'Z', ch >= '0' && ch <= '9', strings.ContainsRune("'()+_,-./:=? ", ch):
		default:
			return false
		}
	}
	return true
}

type parser struct {
	limits    Limits
	archive   Archive
	resources []resource
	ids       map[string]bool
}

func Parse(ctx context.Context, data []byte, limits Limits) (Archive, error) {
	if err := ctx.Err(); err != nil {
		return Archive{}, err
	}
	params, body, ok := envelope(data)
	if !ok || len(data) > MaxDocumentBytes {
		return Archive{}, ErrMalformed
	}
	p := parser{limits: Limits{
		MaxParts: min(limits.MaxParts, MaxParts), MaxDepth: min(limits.MaxDepth, MaxDepth),
		MaxPartBytes: min(limits.MaxPartBytes, MaxPartBytes), MaxExpandedBytes: min(limits.MaxExpandedBytes, MaxDocumentBytes),
	}, ids: make(map[string]bool)}
	root, err := p.multipart(ctx, bytes.NewReader(body), params, 1)
	if err != nil {
		return Archive{}, err
	}
	if root == nil || len(root.data) == 0 {
		return Archive{}, ErrMalformed
	}
	p.archive.HTML = root.data
	p.archive.XHTML = root.mediaType == "application/xhtml+xml"
	p.archive.External = p.archive.External || p.externalReferences(ctx, root.location)
	if err := ctx.Err(); err != nil {
		return Archive{}, err
	}
	return p.archive, nil
}

func contentID(value string) string {
	return strings.Trim(strings.TrimSpace(value), "<>")
}

// Resolve start within its multipart, so a nested part cannot steal a sibling's root.
func (p *parser) multipart(ctx context.Context, body io.Reader, params map[string]string, depth int64) (*resource, error) {
	if depth > p.limits.MaxDepth {
		return nil, ErrDepth
	}
	p.archive.Depth = max(p.archive.Depth, depth)
	rawStart, hasStart := params["start"]
	start := contentID(rawStart)
	if !validBoundary(params["boundary"]) || (hasStart && start == "") {
		return nil, ErrMalformed
	}
	reader := multipart.NewReader(body, params["boundary"])
	var root *resource
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		part, err := reader.NextRawPart()
		if err == io.EOF { //nolint:errorlint // A wrapped EOF means the closing MIME boundary was missing.
			break
		}
		if err != nil {
			return nil, ErrMalformed
		}
		p.archive.Parts++
		if p.archive.Parts > p.limits.MaxParts {
			return nil, ErrParts
		}
		header := part.Header
		if len(header.Values("Content-Type")) != 1 || len(header.Values("Content-ID")) > 1 || len(header.Values("Content-Transfer-Encoding")) > 1 {
			return nil, ErrMalformed
		}
		id := contentID(header.Get("Content-ID"))
		if id != "" {
			if p.ids[id] {
				return nil, ErrMalformed
			}
			p.ids[id] = true
		}
		typ, options, err := mime.ParseMediaType(header.Get("Content-Type"))
		if err != nil {
			return nil, ErrMalformed
		}
		var candidate *resource
		if strings.HasPrefix(typ, "multipart/") {
			if !identityEncoding(header) {
				return nil, ErrMalformed
			}
			candidate, err = p.multipart(ctx, part, options, depth+1)
		} else {
			candidate, err = p.leaf(part, typ, options["charset"])
		}
		if err != nil {
			return nil, err
		}
		if root == nil && (start == "" || id == start) {
			root = candidate
		}
	}
	if start != "" && root == nil {
		return nil, ErrMalformed
	}
	return root, nil
}

func identityEncoding(header textproto.MIMEHeader) bool {
	switch strings.ToLower(header.Get("Content-Transfer-Encoding")) {
	case "", "7bit", "8bit", "binary":
		return true
	}
	return false
}

func (p *parser) leaf(part *multipart.Part, typ, label string) (*resource, error) {
	var reader io.Reader = part
	switch strings.ToLower(part.Header.Get("Content-Transfer-Encoding")) {
	case "quoted-printable":
		reader = quotedprintable.NewReader(part)
	case "base64":
		reader = base64.NewDecoder(base64.StdEncoding, part)
	default:
		if !identityEncoding(part.Header) {
			return nil, ErrMalformed
		}
	}
	remaining := p.limits.MaxExpandedBytes - p.archive.ExpandedBytes
	limit := min(p.limits.MaxPartBytes, remaining)
	html := typ == "text/html" || typ == "application/xhtml+xml"
	text := html || typ == "text/css"
	var data []byte
	var size int64
	var err error
	limited := io.LimitReader(reader, limit+1)
	if text {
		data, err = io.ReadAll(limited)
		size = int64(len(data))
	} else {
		size, err = io.Copy(io.Discard, limited)
	}
	if err != nil {
		return nil, ErrMalformed
	}
	if text && size <= limit {
		data, err = decodeText(data, label, limit)
		if err != nil {
			if html {
				return nil, err
			}
			p.archive.External = true
		}
		size = max(size, int64(len(data)))
	}
	if size > p.limits.MaxPartBytes {
		return nil, ErrPartBytes
	}
	if size > remaining {
		return nil, ErrExpandedBytes
	}
	p.archive.LargestPart = max(p.archive.LargestPart, size)
	p.archive.ExpandedBytes += size
	p.resources = append(p.resources, resource{location: part.Header.Get("Content-Location"), data: data, mediaType: typ})
	var candidate *resource
	if html {
		candidate = &p.resources[len(p.resources)-1]
		p.archive.Characters += int64(utf8.RuneCount(data))
		// A lone CR, a lone LF and a CRLF each terminate one line.
		p.archive.Lines += int64(bytes.Count(data, []byte{'\n'}) + bytes.Count(data, []byte{'\r'}) - bytes.Count(data, []byte("\r\n")))
		if len(data) > 0 && data[len(data)-1] != '\n' && data[len(data)-1] != '\r' {
			p.archive.Lines++
		}
	}
	return candidate, nil
}

func decodeText(data []byte, label string, limit int64) ([]byte, error) {
	if label == "" {
		_, name, certain := charset.DetermineEncoding(data, "")
		if certain || name != "windows-1252" || !utf8.Valid(data) {
			label = name
		} else {
			label = "utf-8"
		}
	}
	enc, name := charset.Lookup(label)
	if enc == nil || name == "replacement" {
		return nil, ErrMalformed
	}
	if name != "utf-8" {
		decoded, err := io.ReadAll(io.LimitReader(enc.NewDecoder().Reader(bytes.NewReader(data)), limit+1))
		if err != nil || bytes.Contains(decoded, []byte("\ufffd")) {
			return nil, ErrMalformed
		}
		data = decoded
	}
	if int64(len(data)) > limit {
		return data, nil // Preserve the overflow byte for the caller's limit classification.
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return nil, ErrMalformed
	}
	return bytes.TrimPrefix(data, []byte("\ufeff")), nil
}
