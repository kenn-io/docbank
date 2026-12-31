package document

import "strings"

// literalLanguage marks a code block that holds a whole unit of plain text.
const literalLanguage = "text"

// LiteralMarkdown writes plain text as Markdown that keeps every character and
// line break. A provider that reads plain text uses it as a unit's evidence
// text, and BuildRenditionV1 then keeps that unit's text as it was.
func LiteralMarkdown(text string) string {
	return serializeRenditionCodeBlock(literalLanguage, text+"\n")
}

// literalMarkdownText returns the plain text of a LiteralMarkdown block.
func literalMarkdownText(markdown string) (string, bool) {
	fence := markdown[:len(markdown)-len(strings.TrimLeft(markdown, "`"))]
	body, opened := strings.CutPrefix(markdown[len(fence):], literalLanguage+"\n")
	text, closed := strings.CutSuffix(body, "\n"+fence)
	return text, opened && closed && len(fence) >= 3 && maxBacktickRun(text) < len(fence)
}

// sanitizeRenditionUnit sanitizes a unit's text. A literal unit holds plain
// text, which is not read as Markdown: an image interpretation, a speech
// transcript, or a LiteralMarkdown block.
func sanitizeRenditionUnit(
	unit NormalizedEvidenceUnitV1, family string, imageUnderstanding bool, maxLinkChars, maxSourceBytes, maxRunes int,
) (text string, literal, sourceTruncated, renditionTruncated bool, err error) {
	source := unit.Text
	switch {
	case imageUnderstanding && isImageUnderstandingUnit(unit.HeadingPath):
	case family == "audio" || family == "video":
		source = stripUnsafeControls(source)
	default:
		plain, ok := literalMarkdownText(source)
		if !ok {
			text, sourceTruncated, renditionTruncated, err = sanitizeRenditionMarkdown(source, maxLinkChars, maxSourceBytes, maxRunes)
			return text, false, sourceTruncated, renditionTruncated, err
		}
		source = stripUnsafeControls(plain)
	}
	source, sourceTruncated = truncateUTF8Bytes(source, maxSourceBytes)
	text, renditionTruncated = truncateRunes(source, maxRunes)
	return text, true, sourceTruncated, renditionTruncated, nil
}

// literalRenditionBlock is how a literal unit appears in the Markdown, and the
// byte offset of its text within that block.
func literalRenditionBlock(text string) (string, int) {
	block := serializeRenditionCodeBlock("", text+"\n")
	return block, strings.IndexByte(block, '\n') + 1
}

// literalRenditionPrefix cuts text so that its block fits within budget runes.
func literalRenditionPrefix(text string, budget int) string {
	end, count, run, longest := 0, 0, 0, 0
	for offset, r := range text {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
		count++
		if count+2*max(3, longest+1)+2 > budget {
			break
		}
		end = offset + len(string(r))
	}
	return text[:end]
}
