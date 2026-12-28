package processingstore

import (
	"encoding/json/v2"

	"go.kenn.io/docbank/document"
)

// ProcessingProfileBindingsJSON: SQL reads these structural fields without decoding unrelated provider text.
// The complete profile and receipt remain unchanged in their evidence columns.
func ProcessingProfileBindingsJSON(raw []byte) (string, error) {
	var profile document.ProcessingProfileV1
	if err := json.Unmarshal(raw, &profile); err != nil {
		return "", err
	}
	type descriptor struct {
		Fingerprint string `json:"fingerprint"`
	}
	type binding struct {
		Name       string                      `json:"name"`
		Kind       document.EmbeddingInputKind `json:"input_kind"`
		Descriptor descriptor                  `json:"descriptor"`
	}
	entries := make([]binding, len(profile.Embeddings))
	for i, b := range profile.Embeddings {
		entries[i] = binding{b.Name, b.InputKind, descriptor{b.Descriptor.Fingerprint}}
	}
	encoded, err := json.Marshal(entries)
	return string(encoded), err
}
