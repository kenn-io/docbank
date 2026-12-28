package corestore

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
)

const maxCatalogJSONBytes = 2 << 20

// RenditionHeadRecord identifies the attachment visible at one exact content
// version and processing profile key.
type RenditionHeadRecord struct {
	ContentVersionID             string
	ProcessingProfileFingerprint string
	AttachmentID                 string
	PublishedAt                  string
}

func CanonicalCatalogJSON(raw jsontext.Value, subject string) (jsontext.Value, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("%s JSON is required", subject)
	}
	if len(raw) > maxCatalogJSONBytes {
		return nil, fmt.Errorf("%s JSON exceeds %d bytes", subject, maxCatalogJSONBytes)
	}
	canonical := append(jsontext.Value(nil), raw...)
	if err := canonical.Canonicalize(jsontext.CanonicalizeRawInts(false)); err != nil {
		return nil, fmt.Errorf("invalid %s JSON: %w", subject, err)
	}
	return canonical, nil
}

func MustCatalogJSON(value any) string {
	encoded, err := json.Marshal(value, json.Deterministic(true))
	if err != nil {
		panic(fmt.Sprintf("encoding validated catalog JSON: %v", err))
	}
	canonical, err := CanonicalCatalogJSON(encoded, "catalog")
	if err != nil {
		panic(err)
	}
	return string(canonical)
}
