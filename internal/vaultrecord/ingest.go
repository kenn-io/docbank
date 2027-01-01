package vaultrecord

import "net/url"

// SourceURL keeps the location without saving credentials or signed parameters.
func SourceURL(u url.URL) string {
	u.User = nil
	u.RawQuery, u.Fragment, u.RawFragment = "", "", ""
	u.ForceQuery = false
	return u.String()
}

// SourceURLPath removes credentials and signed parameters from the original
// path of a native URL import recorded by an earlier version.
func SourceURLPath(path string) string {
	u, err := url.Parse(path)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return path
	}
	return SourceURL(*u)
}

// CallerSuppliedSourceKindPrefix keeps the stored prefix compatible with existing provenance records.
const CallerSuppliedSourceKindPrefix = "embedded:"
