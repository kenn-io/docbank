package processingstore

import (
	"strings"

	"go.kenn.io/docbank/document"
)

// SidecarCaptureZone returns the zone of a stored sidecar date, which is
// either UTC or an offset.
func SidecarCaptureZone(stamp string) (timezone, offset string) {
	if strings.HasSuffix(stamp, "Z") {
		return string(document.SourceMetadataTimezoneUTC), ""
	}
	return string(document.SourceMetadataTimezoneOffset), stamp[len(stamp)-6:]
}
