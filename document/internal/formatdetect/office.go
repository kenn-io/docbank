package formatdetect

import (
	"encoding/xml"
	"net/url"
	"slices"
	"strings"
)

// OfficeHyperlinkTarget reports whether a click opens a web page or email address.
func OfficeHyperlinkTarget(target string) bool {
	u, err := url.Parse(target)
	if err != nil || u.User != nil {
		return false
	}
	switch u.Scheme {
	case "http", "https":
		return u.Hostname() != ""
	case "mailto":
		return u.Opaque != ""
	}
	return false
}

// ODFLink classifies an xlink:href on an OpenDocument anchor or linked resource.
// Local template paths and web or email anchors that require a click are passive.
func ODFLink(element xml.StartElement, target string) (passive, reviewable bool) {
	template := element.Name == (xml.Name{Space: "urn:oasis:names:tc:opendocument:xmlns:meta:1.0", Local: "template"})
	const drawing = "urn:oasis:names:tc:opendocument:xmlns:drawing:1.0"
	const text = "urn:oasis:names:tc:opendocument:xmlns:text:1.0"
	const table = "urn:oasis:names:tc:opendocument:xmlns:table:1.0"
	anchor := element.Name.Local == "a" && (element.Name.Space == text || element.Name.Space == drawing)
	if !template && !anchor && element.Name != (xml.Name{Space: drawing, Local: "image"}) &&
		element.Name != (xml.Name{Space: table, Local: "table-source"}) &&
		element.Name != (xml.Name{Space: text, Local: "section-source"}) {
		return false, false
	}
	if anchor && OfficeHyperlinkTarget(target) {
		for _, attr := range element.Attr {
			if attr.Name.Space == "http://www.w3.org/1999/xlink" && attr.Name.Local == "actuate" && attr.Value != "onRequest" {
				return false, true
			}
		}
		return true, false
	}
	u, err := url.Parse(strings.ReplaceAll(strings.TrimSpace(target), `\`, "/"))
	if template {
		local := err == nil && u.Host == "" && !strings.HasPrefix(u.Path, "//") && (u.Scheme == "" || u.Scheme == "file")
		return local, !local
	}
	if err != nil {
		return false, false
	}
	return false, slices.Contains([]string{"", "file", "http", "https", "ftp", "mailto"}, u.Scheme)
}
