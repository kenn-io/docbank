package renderpdf

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"

	"go.kenn.io/docbank/document/internal/formatdetect"
)

const (
	FlatTextKind          = "fodt"
	FlatPresKind          = "fodp"
	FlatCalcKind          = "fods"
	maxXMLTokenBytes      = 1 << 20
	maxXMLAttributes      = 128
	officeNamespace       = "urn:oasis:names:tc:opendocument:xmlns:office:1.0"
	libreOfficeNamespace  = "http://openoffice.org/2004/office"
	scriptNamespace       = "urn:oasis:names:tc:opendocument:xmlns:script:1.0"
	presentationNamespace = "urn:oasis:names:tc:opendocument:xmlns:presentation:1.0"
	tableNamespace        = "urn:oasis:names:tc:opendocument:xmlns:table:1.0"
	chartNamespace        = "urn:oasis:names:tc:opendocument:xmlns:chart:1.0"
)

var flatKindMIMETypes = map[string]string{
	FlatTextKind: "application/vnd.oasis.opendocument.text",
	FlatPresKind: "application/vnd.oasis.opendocument.presentation",
	FlatCalcKind: "application/vnd.oasis.opendocument.spreadsheet",
}

// Admission records the bounded normalized document accepted by the scanner.
type Admission struct {
	Kind     string
	Bytes    int64
	Elements int
	Depth    int
}

// Scan checks one exact flat ODF byte sequence against its expected profile.
func Scan(data []byte, expectedKind string, limits Limits) (Admission, error) {
	if int64(len(data)) <= 0 || int64(len(data)) > limits.MaxNormalizedBytes {
		return Admission{}, errors.New("normalized ODF exceeds byte limit")
	}
	if _, ok := flatKindMIMETypes[expectedKind]; !ok {
		return Admission{}, errors.New("normalized ODF kind is unsupported")
	}
	decoder := xml.NewDecoder(bytes.NewReader(data))
	decoder.Strict = true
	depth := 0
	maxDepth := 0
	elements := 0
	rootSeen := false
	rootClosed := false
	scriptDepth := 0
	scriptLibrariesDepth := 0
	scriptLibraryEmbedded := false
	stack := make([]xml.Name, 0, 16)
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			if !rootSeen || !rootClosed || depth != 0 {
				return Admission{}, errors.New("normalized ODF document root is invalid")
			}
			return Admission{Kind: expectedKind, Bytes: int64(len(data)), Elements: elements, Depth: maxDepth}, nil
		}
		if err != nil {
			return Admission{}, errors.New("normalized ODF XML is malformed")
		}
		switch value := token.(type) {
		case xml.StartElement:
			if len(value.Attr) > maxXMLAttributes {
				return Admission{}, errors.New("normalized ODF has too many attributes")
			}
			if len(value.Name.Local) > maxXMLTokenBytes {
				return Admission{}, errors.New("normalized ODF token exceeds limit")
			}
			if depth == 0 {
				if rootSeen || value.Name.Local != "document" || value.Name.Space != officeNamespace {
					return Admission{}, errors.New("normalized ODF document root is invalid")
				}
				rootSeen = true
				if !hasExpectedMimeType(value.Attr, expectedKind) {
					return Admission{}, errors.New("normalized ODF document kind does not match profile")
				}
			}
			depth++
			local := strings.ToLower(value.Name.Local)
			if scriptDepth > 0 {
				if err := inspectLibreOfficeScriptMetadata(value, depth, scriptDepth, stack, &scriptLibrariesDepth, &scriptLibraryEmbedded); err != nil {
					return Admission{}, err
				}
			}
			if local == "script" && value.Name.Space == officeNamespace {
				if !hasLibreOfficeScriptLanguage(value.Attr) {
					return Admission{}, errors.New("normalized ODF contains a script or event handler")
				}
				scriptDepth = depth
				scriptLibrariesDepth = 0
				scriptLibraryEmbedded = false
			}
			maxDepth = max(maxDepth, depth)
			if depth > limits.MaxXMLDepth {
				return Admission{}, fmt.Errorf("%w: normalized ODF exceeds XML depth limit", ErrXMLLimit)
			}
			elements++
			if elements > limits.MaxXMLElements {
				return Admission{}, fmt.Errorf("%w: normalized ODF exceeds XML element limit", ErrXMLLimit)
			}
			if err := inspectStartElement(value); err != nil {
				return Admission{}, err
			}
			for _, attr := range value.Attr {
				if len(attr.Value) > maxXMLTokenBytes {
					return Admission{}, errors.New("normalized ODF attribute exceeds limit")
				}
				if err := inspectAttribute(value, attr); err != nil {
					return Admission{}, err
				}
			}
			stack = append(stack, value.Name)
		case xml.EndElement:
			if depth <= 0 || len(stack) == 0 || stack[len(stack)-1] != value.Name {
				return Admission{}, errors.New("normalized ODF XML nesting is invalid")
			}
			stack = stack[:len(stack)-1]
			if depth == scriptDepth {
				if scriptLibrariesDepth == 0 {
					return Admission{}, errors.New("normalized ODF contains a script or event handler")
				}
				scriptDepth = 0
				scriptLibrariesDepth = 0
				scriptLibraryEmbedded = false
			}
			depth--
			if depth == 0 {
				rootClosed = true
			}
		case xml.CharData:
			if len(value) > maxXMLTokenBytes {
				return Admission{}, errors.New("normalized ODF character data exceeds limit")
			}
			if len(stack) > 0 && formulaElement(stack[len(stack)-1]) && hasUnsafeFormula(string(value)) {
				return Admission{}, errors.New("normalized ODF contains an external or linked formula")
			}
			if scriptDepth > 0 && depth >= scriptDepth && len(bytes.TrimSpace(value)) != 0 {
				return Admission{}, errors.New("normalized ODF contains a script or event handler")
			}
		case xml.Directive:
			return Admission{}, errors.New("normalized ODF directives are not admitted")
		case xml.ProcInst:
			if value.Target != "xml" {
				return Admission{}, errors.New("normalized ODF processing instruction is not admitted")
			}
		}
	}
}

func hasExpectedMimeType(attributes []xml.Attr, kind string) bool {
	want, ok := flatKindMIMETypes[kind]
	if !ok {
		return false
	}
	for _, attr := range attributes {
		if attr.Name.Local == "mimetype" && attr.Name.Space == "urn:oasis:names:tc:opendocument:xmlns:office:1.0" {
			return attr.Value == want
		}
	}
	return false
}

func inspectStartElement(element xml.StartElement) error {
	local := strings.ToLower(element.Name.Local)
	switch {
	case element.Name.Space == chartNamespace:
		return errors.New("normalized ODF contains a chart")
	case local == "scripts" || local == "script" && element.Name.Space == officeNamespace:
		return nil
	case local == "script" || local == "event-listener" || local == "event-listeners":
		return errors.New("normalized ODF contains a script or event handler")
	case element.Name.Space == tableNamespace && (local == "database-ranges" || local == "database-range"):
		// Local filter and sort metadata; external source children are scanned separately.
		return nil
	case local == "dde" || strings.Contains(local, "dde-") || strings.Contains(local, "database") ||
		local == "datasource" || local == "data-source" || local == "external-data":
		return errors.New("normalized ODF contains a DDE or database source")
	case local == "section-source" || local == "linked-section" || local == "linked-image" || local == "linked-object":
		return errors.New("normalized ODF contains a linked section or object")
	case local == "object" || local == "object-ole" || local == "ole" || local == "plugin" ||
		local == "applet" || local == "nested-document" || local == "embedded-document" || local == "subdocument":
		return errors.New("normalized ODF contains an opaque active object")
	}
	return nil
}

func hasLibreOfficeScriptLanguage(attributes []xml.Attr) bool {
	for _, attribute := range attributes {
		if attribute.Name.Local == "language" && attribute.Name.Space == scriptNamespace {
			return attribute.Value == "ooo:Basic"
		}
	}
	return false
}

func inspectLibreOfficeScriptMetadata(
	element xml.StartElement, depth, scriptDepth int, stack []xml.Name,
	librariesDepth *int, libraryEmbedded *bool,
) error {
	if depth == scriptDepth+1 {
		if element.Name.Space != libreOfficeNamespace || element.Name.Local != "libraries" ||
			len(stack) == 0 || stack[len(stack)-1].Space != officeNamespace || stack[len(stack)-1].Local != "script" ||
			*librariesDepth != 0 {
			return errors.New("normalized ODF contains a script or event handler")
		}
		*librariesDepth = depth
		return nil
	}
	if depth == scriptDepth+2 && *librariesDepth == scriptDepth+1 &&
		element.Name.Space == libreOfficeNamespace && element.Name.Local == "library-embedded" &&
		!*libraryEmbedded && hasLibreOfficeStandardLibrary(element.Attr) {
		*libraryEmbedded = true
		return nil
	}
	return errors.New("normalized ODF contains a script or event handler")
}

func hasLibreOfficeStandardLibrary(attributes []xml.Attr) bool {
	seenName := false
	for _, attribute := range attributes {
		if attribute.Name.Space == "xmlns" || attribute.Name.Local == "xmlns" {
			continue
		}
		if attribute.Name.Space != libreOfficeNamespace || attribute.Name.Local != "name" ||
			attribute.Value != "Standard" || seenName {
			return false
		}
		seenName = true
	}
	return seenName
}

func passiveOfficeAnchor(element xml.StartElement) bool {
	if element.Name.Local != "a" || (element.Name.Space != "urn:oasis:names:tc:opendocument:xmlns:text:1.0" &&
		element.Name.Space != "urn:oasis:names:tc:opendocument:xmlns:drawing:1.0") {
		return false
	}
	for _, attr := range element.Attr {
		if attr.Name.Space == "http://www.w3.org/1999/xlink" && attr.Name.Local == "actuate" && attr.Value != "onRequest" {
			return false
		}
	}
	return true
}

func inspectAttribute(element xml.StartElement, attribute xml.Attr) error {
	if attribute.Name.Space == "xmlns" || attribute.Name.Local == "xmlns" {
		return nil
	}
	if attribute.Name.Space == "http://www.w3.org/XML/1998/namespace" && attribute.Name.Local == "base" {
		return errors.New("normalized ODF XML Base is not admitted")
	}
	local := strings.ToLower(attribute.Name.Local)
	if local == "object" && attribute.Name.Space == presentationNamespace {
		// ODF placeholder types describe layout, including placeholders for active objects.
		// Actual charts and embedded objects are rejected by inspectStartElement.
		switch attribute.Value {
		case "title", "outline", "subtitle", "text", "graphic", "object", "chart", "table",
			"orgchart", "page", "notes", "handout", "header", "footer", "date-time", "page-number":
			return nil
		}
	}
	if (local == "value" && strings.Contains(attribute.Name.Space, "field")) ||
		local == "formula" || local == "f" || local == "instr" || local == "command" {
		if hasUnsafeFormula(attribute.Value) {
			return errors.New("normalized ODF contains an external or linked formula")
		}
	}
	if attribute.Name.Space == "http://www.w3.org/1999/xlink" && local == "href" {
		if allowedInternalLink(attribute.Value) ||
			(passiveOfficeAnchor(element) && formatdetect.OfficeHyperlinkTarget(attribute.Value)) {
			return nil
		}
		return errors.New("normalized ODF contains an external or relative link")
	}
	if local == "event-name" || local == "event-handler" || local == "script" || local == "script-name" ||
		local == "listener" || local == "macro" {
		return errors.New("normalized ODF contains an event handler")
	}
	if local == "object" || local == "ole" || local == "plugin" || local == "applet" || local == "embedded-document" {
		return errors.New("normalized ODF contains an opaque active object")
	}
	return nil
}

func allowedInternalLink(value string) bool {
	if strings.HasPrefix(value, "#") && len(value) > 1 {
		return true
	}
	lower := strings.ToLower(value)
	if !strings.HasPrefix(lower, "data:image/") {
		return false
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme != "data" {
		return false
	}
	header, _, ok := strings.Cut(lower, ",")
	if !ok || !strings.HasSuffix(header, ";base64") {
		return false
	}
	mediaType := strings.TrimSuffix(strings.TrimPrefix(header, "data:"), ";base64")
	return slices.Contains([]string{"image/png", "image/jpeg", "image/gif", "image/webp", "image/bmp"}, mediaType)
}

func formulaElement(element xml.Name) bool {
	local := strings.ToLower(element.Local)
	return local == "f" || local == "formula" || local == "expression"
}

func hasUnsafeFormula(value string) bool {
	lower := strings.ToLower(strings.TrimSpace(value))
	if lower == "" {
		return false
	}
	for _, marker := range []string{
		"webservice", "dde", "http:", "https:", "file:", "ftp:",
		"vnd.sun.star.script:",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}
