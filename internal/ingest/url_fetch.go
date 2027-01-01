package ingest

import (
	"encoding/json/v2"
	"net/url"
	"time"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

// URLFetch records the response observed by the importing client.
type URLFetch struct {
	Version      int    `json:"version"`
	RequestedURL string `json:"requested_url"`
	FinalURL     string `json:"final_url"`
	FetchedAt    string `json:"fetched_at"`
	ETag         []byte `json:"etag,omitempty"`
	LastModified []byte `json:"last_modified,omitempty"`
}

// ParseURLFetch validates new uploads, which must omit URL credentials.
func ParseURLFetch(kind, description string) *URLFetch {
	return parseURLFetch(kind, description, false)
}

// PublicProvenance redacts native URL imports on a copy. Caller-supplied
// references and descriptions are opaque even when their kind is "url".
func PublicProvenance(fact corestore.ProvenanceFact) (corestore.ProvenanceFact, *URLFetch) {
	if !fact.NativeURL {
		return fact, nil
	}
	fetch, description := ReadURLFetch(fact.SourceKind, fact.SourceDescription)
	fact.SourceDescription = description
	fact.OriginalPath = vaultrecord.SourceURLPath(fact.OriginalPath)
	return fact, fetch
}

// ReadURLFetch projects older records without exposing credentials or signed
// parameters through either the structured evidence or its JSON description.
func ReadURLFetch(kind, description string) (*URLFetch, string) {
	f := parseURLFetch(kind, description, true)
	if f == nil {
		return nil, description
	}
	safe, err := json.Marshal(f)
	if err != nil {
		return f, f.RequestedURL
	}
	return f, string(safe)
}

func parseURLFetch(kind, description string, historical bool) *URLFetch {
	var f URLFetch
	if kind != "url" || json.Unmarshal([]byte(description), &f, json.RejectUnknownMembers(true)) != nil || f.Version != 1 {
		return nil
	}
	for _, raw := range []*string{&f.RequestedURL, &f.FinalURL} {
		u, err := url.Parse(*raw)
		if err != nil || (!historical && u.User != nil) || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			return nil
		}
		*raw = vaultrecord.SourceURL(*u)
	}
	at, err := time.Parse(time.RFC3339Nano, f.FetchedAt)
	if err != nil || at.Format("-0700") != "+0000" {
		return nil
	}
	return &f
}
