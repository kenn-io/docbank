package mcp

import (
	"encoding/json/v2"

	"go.kenn.io/docbank/internal/api"
)

// maxResolutionWarningBytes bounds the wire cost of one item's warnings.
const maxResolutionWarningBytes = 8 << 10

// stringWireBytes counts a string as the tool result carries it: once in the
// structured output and once escaped again inside the text content.
func stringWireBytes(value string) int {
	encoded, _ := json.Marshal(value)
	text, _ := json.Marshal(string(encoded))
	return len(encoded) + len(text) + 2
}

func boundResolutionWarnings(warnings []string) []string {
	var kept []string
	used := 0
	for _, warning := range warnings {
		cost := stringWireBytes(warning)
		if used+cost > maxResolutionWarningBytes {
			return append(kept, "warnings_truncated")
		}
		used += cost
		kept = append(kept, warning)
	}
	return kept
}

// boundResolutionPage keeps every match and the paging fields inside the tool
// result cap by shortening warnings, then dropping links from the last item back.
func boundResolutionPage(page api.RenditionResolutionPage, err error) (api.RenditionResolutionPage, error) {
	if err != nil {
		return page, err
	}
	for i := range page.Items {
		page.Items[i].Warnings = boundResolutionWarnings(page.Items[i].Warnings)
	}
	encoded, _ := json.Marshal(page)
	total := stringWireBytes(string(encoded))
	for i := len(page.Items) - 1; i >= 0 && total > maxToolResponseBytes-8<<10; i-- {
		total -= stringWireBytes(page.Items[i].Link)
		page.Items[i].Link = ""
	}
	return page, nil
}
