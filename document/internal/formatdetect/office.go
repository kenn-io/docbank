package formatdetect

import "net/url"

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
