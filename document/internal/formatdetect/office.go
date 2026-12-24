package formatdetect

import (
	"encoding/xml"
	"net/url"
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

// ODFLink classifies an xlink:href on an OpenDocument anchor or linked image.
// Only web and email anchors that require a click are passive.
func ODFLink(element xml.StartElement, target string) (passive, reviewable bool) {
	const drawing = "urn:oasis:names:tc:opendocument:xmlns:drawing:1.0"
	anchor := element.Name.Local == "a" && (element.Name.Space == "urn:oasis:names:tc:opendocument:xmlns:text:1.0" || element.Name.Space == drawing)
	if !anchor && element.Name != (xml.Name{Space: drawing, Local: "image"}) {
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
	u, err := url.Parse(strings.TrimSpace(target))
	if err != nil {
		return false, false
	}
	switch u.Scheme {
	case "", "file", "http", "https", "ftp", "mailto":
		return false, true
	}
	return false, false
}
