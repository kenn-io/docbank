package productionstore

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"

	"go.kenn.io/docbank/internal/corestore"
)

// PackageImportQueryJSON: Only worker-envelope fields participate in package progress and retention.
// Other receipt bytes are opaque and have no such query fields.
func PackageImportQueryJSON(raw []byte) (string, error) {
	query := struct {
		HasGaps  bool     `json:"has_gaps"`
		Gaps     []any    `json:"gaps"`
		Versions []string `json:"versions"`
	}{Gaps: []any{}, Versions: []string{}}
	var envelope map[string]jsontext.Value
	if json.Unmarshal(raw, &envelope) == nil {
		query.HasGaps = bytes.Contains(raw, []byte(`"gaps":[`)) && !bytes.Contains(raw, []byte(`"gaps":[]`))
		var gaps []jsontext.Value
		if json.Unmarshal(envelope["gaps"], &gaps) == nil {
			for _, gap := range gaps {
				var text string
				if json.Unmarshal(gap, &text) == nil {
					query.Gaps = append(query.Gaps, []byte(text))
				} else if bytes.Equal(gap, []byte("null")) {
					query.Gaps = append(query.Gaps, nil)
				} else {
					query.Gaps = append(query.Gaps, []byte(gap))
				}
			}
		}
		var member map[string]jsontext.Value
		if json.Unmarshal(envelope["member"], &member) == nil {
			var reps []struct {
				Version string `json:"content_version_id"`
			}
			if json.Unmarshal(member["representations"], &reps) == nil {
				for _, rep := range reps {
					if corestore.ValidateUUIDv4(rep.Version) == nil {
						query.Versions = append(query.Versions, rep.Version)
					}
				}
			}
		}
	}
	encoded, err := json.Marshal(query)
	return string(encoded), err
}
