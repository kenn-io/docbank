package document

import (
	"errors"
)

// ImageUnderstandingProviderID selects an ordinary image interpretation rendition.
const ImageUnderstandingProviderID = "compatible-vision.understand-v1"

// MinImageUnderstandingUnits is the fewest units that fit all four sections.
const MinImageUnderstandingUnits = 4

// MaxImageUnderstandingBytes is the largest image the provider accepts.
const MaxImageUnderstandingBytes = 16 << 20

func validateImageUnderstandingRendition(binding RenditionBindingV1) error {
	if binding.AdapterContract != ImageUnderstandingAdapterContract {
		return nil
	}
	if binding.MaxUnits < MinImageUnderstandingUnits {
		return errors.New("image understanding requires at least four units")
	}
	if binding.MaxDocumentBytes > MaxImageUnderstandingBytes {
		return errors.New("image understanding requires an image at most 16 MiB")
	}
	return nil
}

// ImageUnderstandingHeading is the caveat that leads every interpreted unit's
// heading path, so each search excerpt and embedding input carries it.
const ImageUnderstandingHeading = "Machine-generated image understanding; unverified; sender intent unknown"

const imageUnderstandingTitle = "Machine-generated image understanding"
const imageUnderstandingNotice = "This is a model interpretation of an image, not verified source testimony. Possible meaning is uncertain without conversation context and does not establish anyone's beliefs, endorsement, or intent."

func isImageUnderstandingUnit(headings []string) bool {
	return len(headings) == 2 && headings[0] == ImageUnderstandingHeading
}

// renditionPresentation renders a readable unit's labels for readers: its
// escaped section heading, and before the first unit the notice and the
// model. Evidence keeps the plain text, so none of this is searched.
func renditionPresentation(unit NormalizedEvidenceUnitV1, imageUnderstanding, first bool) string {
	if !imageUnderstanding || !isImageUnderstandingUnit(unit.HeadingPath) {
		return ""
	}
	labels := "## " + EscapeRenditionText(unit.HeadingPath[1]) + "\n\n"
	if first {
		labels = "# " + EscapeRenditionText(imageUnderstandingTitle) + "\n\n" + EscapeRenditionText(imageUnderstandingNotice) + "\n\n" + EscapeRenditionText("Configured model: "+unit.Locator.Name) + "\n\n" + labels
	}
	return labels
}
