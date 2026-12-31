package mhtmlparse

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/url"
	"strings"

	"golang.org/x/net/html"

	"go.kenn.io/docbank/document/internal/cssrefs"
)

type resource struct {
	location  string
	data      []byte
	mediaType string
}

type inventory struct {
	ids, locations map[string]bool
	remaining      int
}

func (p *parser) externalReferences(ctx context.Context, location string) bool {
	if len(location) > MaxHeaderBytes {
		return true
	}
	root, err := url.Parse(location)
	if err != nil {
		return true
	}
	files := inventory{ids: p.ids, locations: make(map[string]bool), remaining: MaxDocumentBytes}
	bases := make([]*url.URL, len(p.resources))
	for i, r := range p.resources {
		bases[i] = root
		if r.location == "" {
			continue
		}
		if len(r.location) > MaxHeaderBytes {
			return true
		}
		if r.location != location {
			bases[i], err = root.Parse(r.location)
			if err != nil {
				return true
			}
		}
		bases[i].Fragment = ""
		files.locations[bases[i].String()] = true
	}
	for i, r := range p.resources {
		if ctx.Err() != nil {
			return true
		}
		if len(r.data) == 0 {
			continue
		}
		if r.mediaType == "text/css" {
			if files.externalCSS(bases[i], r.data) {
				return true
			}
		} else if files.externalHTML(bases[i], r.data) {
			return true
		}
	}
	return false
}

func (files *inventory) external(base *url.URL, value string) bool {
	value = strings.TrimSpace(value)
	if value == "" || strings.HasPrefix(value, "#") {
		return false
	}
	// Limit repeated expansion of a long base URL by many short references.
	files.remaining -= len(base.Host) + len(base.Path) + len(base.RawQuery) + len(value)
	if files.remaining < 0 {
		return true
	}
	target, err := base.Parse(value)
	if err != nil {
		return true
	}
	switch target.Scheme {
	case "data":
		return false
	case "cid":
		id, err := url.PathUnescape(target.Opaque)
		return err != nil || !files.ids[contentID(id)]
	}
	target.Fragment = ""
	return !files.locations[target.String()]
}

// A broken stylesheet cannot prove that all references are local. The provider
// warns in either case and discards the stylesheet without rendering it.
func (files *inventory) externalCSS(base *url.URL, data []byte) bool {
	refs, err := cssrefs.References(data)
	if err != nil {
		return true
	}
	for _, ref := range refs {
		if files.external(base, ref) {
			return true
		}
	}
	return false
}

func (files *inventory) externalHTML(base *url.URL, data []byte) bool {
	z := html.NewTokenizer(bytes.NewReader(data))
	style := false
	for {
		switch z.Next() {
		case html.CommentToken, html.DoctypeToken:
			continue
		case html.ErrorToken:
			return !errors.Is(z.Err(), io.EOF)
		case html.TextToken:
			if style && files.externalCSS(base, z.Text()) {
				return true
			}
		case html.EndTagToken:
			style = false
		case html.StartTagToken, html.SelfClosingTagToken:
			name, more := z.TagName()
			style = string(name) == "style"
			for more {
				key, value, next := z.TagAttr()
				more = next
				switch string(key) {
				case "href", "src", "poster", "background", "data", "action", "xlink:href":
					if files.external(base, string(value)) {
						return true
					}
				case "srcset", "imagesrcset":
					for item := range strings.SplitSeq(string(value), ",") {
						target, _, _ := strings.Cut(strings.TrimSpace(item), " ")
						if files.external(base, target) {
							return true
						}
					}
				case "style":
					if files.externalCSS(base, value) {
						return true
					}
				}
			}
		}
	}
}
