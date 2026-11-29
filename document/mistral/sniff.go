package mistral

import (
	"io"

	"go.kenn.io/docbank/document/internal/formatdetect"
)

const ooxmlContentTypesName = "[Content_Types].xml"

// DetectFormat validates a provider candidate from bounded bytes. Core media
// inspection and Mistral preparation share the same fail-closed detector.
func DetectFormat(reader io.ReaderAt, size int64, declaredMediaType string) (CandidateFormat, error) {
	return formatdetect.DetectFormat(reader, size, declaredMediaType)
}
