package mistral

import (
	"fmt"
	"io"
	"slices"

	"go.kenn.io/docbank/document/internal/formatdetect"
)

const ooxmlContentTypesName = "[Content_Types].xml"

// DetectFormat validates a provider candidate from bounded bytes. Core media
// inspection and Mistral preparation share the same fail-closed detector.
func DetectFormat(reader io.ReaderAt, size int64, declaredMediaType string) (CandidateFormat, error) {
	format, err := formatdetect.DetectFormat(reader, size, declaredMediaType)
	if err == nil && !slices.Contains(candidateFormats, format) {
		return CandidateFormat{}, fmt.Errorf("unsupported Mistral format %q", format.ID)
	}
	return format, err
}
