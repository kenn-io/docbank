package media

import (
	"mime"
)

const (
	extensionEPUB  = ".epub"
	extensionMHTML = ".mhtml"
)

// ExtensionForMediaType returns the file ending a provider upload uses when
// the source name is withheld, or "" for an unknown media type.
func ExtensionForMediaType(value string) string {
	base, _, _ := mime.ParseMediaType(value)
	// Use the spellings accepted by capability inspection, independent of the
	// host MIME database's aliases. Sealed identities withhold the source name.
	if extension := map[string]string{
		"multipart/related": extensionMHTML, "application/msword": ".doc",
		"text/plain": ".txt", "text/markdown": ".md", "text/x-rst": ".rst",
		"application/x-tex": ".tex", "application/x-ndjson": ".jsonl",
		"application/xml": ".xml", "application/yaml": ".yaml",
		"text/x-go": ".go", "text/x-python": ".py", "text/javascript": ".js",
		"image/jpeg": ".jpg", "audio/wav": ".wav", "audio/x-wav": ".wav", "video/mp4": ".mp4", "video/quicktime": ".mov",
		"audio/mpeg": ".mp3", "audio/mp4": ".m4a", "audio/x-m4a": ".m4a", "message/rfc822": ".eml",
		"application/vnd.openxmlformats-officedocument.wordprocessingml.document": ".docx",
		"application/vnd.oasis.opendocument.presentation":                         ".odp",
		"application/vnd.oasis.opendocument.text":                                 ".odt",
		"application/epub+zip":                                                    extensionEPUB, "application/vnd.oasis.opendocument.spreadsheet": ".ods",
		"application/vnd.openxmlformats-officedocument.presentationml.presentation": ".pptx",
		"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         ".xlsx",
	}[base]; extension != "" {
		return extension
	}
	extensions, _ := mime.ExtensionsByType(base)
	if len(extensions) == 0 {
		return ""
	}
	return extensions[0]
}
