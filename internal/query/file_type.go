package query

import "strings"

var fileTypeLabels = map[string]string{
	"application/pdf":    "PDF",
	"text/plain":         "Plain text",
	"text/markdown":      "Markdown",
	"text/csv":           "CSV",
	"text/html":          "HTML",
	"application/json":   "JSON",
	"message/rfc822":     "Email",
	"application/mbox":   "Mailbox",
	"application/zip":    "ZIP archive",
	"application/msword": "Word document",
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document": "Word document",
	"application/vnd.ms-excel": "Excel spreadsheet",
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         "Excel spreadsheet",
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": "PowerPoint",
}

// FileTypeLabel returns the type the web app shows for a file's media type.
// It mirrors fileTypeLabel in frontend/src/fileType.ts. Change both together,
// or a large folder sorted by type is cut in a different order than it reads.
func FileTypeLabel(mediaType string) string {
	essence, _, _ := strings.Cut(mediaType, ";")
	essence = strings.ToLower(strings.TrimSpace(essence))
	if essence == "" {
		return "File"
	}
	if label, ok := fileTypeLabels[essence]; ok {
		return label
	}
	parts := strings.Split(essence, "/")
	switch major := parts[0]; major {
	case "image", "audio", "video":
		minor := ""
		if len(parts) > 1 {
			minor = parts[1]
		}
		return strings.ToUpper(strings.TrimPrefix(minor, "x-")) + " " + major
	}
	return essence
}
