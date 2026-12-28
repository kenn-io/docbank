package querystore

import (
	"mime"
	"strings"

	"go.kenn.io/docbank/document"
)

// DocumentEventKindForMIMEType returns the immutable document kind used by
// evidence manifests, derivation, and publication validation.
func DocumentEventKindForMIMEType(mimeType string) document.DocumentKind {
	mediaType, _, err := mime.ParseMediaType(mimeType)
	if err != nil {
		return "other"
	}
	switch {
	case mediaType == "message/rfc822":
		return "email"
	case mediaType == "text/calendar":
		return "calendar"
	case strings.HasPrefix(mediaType, "image/"):
		return "image"
	case strings.HasPrefix(mediaType, "audio/"), strings.HasPrefix(mediaType, "video/"):
		return "audio_video"
	default:
		return "other"
	}
}
