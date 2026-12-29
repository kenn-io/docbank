package media

import (
	"encoding/xml"
	"path"
	"slices"
	"strings"

	"go.kenn.io/docbank/document/internal/formatdetect"
)

const (
	wordNamespace             = "http://schemas.openxmlformats.org/wordprocessingml/2006/main"
	strictWordNamespace       = "http://purl.oclc.org/ooxml/wordprocessingml/main"
	packageRelationships      = "http://schemas.openxmlformats.org/package/2006/relationships"
	officeRelationships       = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
	strictOfficeRelationships = "http://purl.oclc.org/ooxml/officeDocument/relationships"
)

// Relationship IDs are local to the source part. Its markup and its .rels
// can occur in either ZIP order, and one ID can have several consumers.
type officeLinkID struct{ part, id string }
type officeLink struct {
	external, click, review bool
}
type officeLinks map[officeLinkID]officeLink

func (links officeLinks) needsReview() bool {
	for _, link := range links {
		if link.external && (!link.click || link.review) {
			return true
		}
	}
	return false
}

func (links officeLinks) inspectUse(part string, element xml.StartElement) []xml.Attr {
	click, drawing := officeHyperlink(element)
	for _, attr := range element.Attr {
		if attr.Name.Space != officeRelationships && attr.Name.Space != strictOfficeRelationships {
			continue
		}
		key := officeLinkID{part, attr.Value}
		link := links[key]
		if attr.Name.Local == "id" && click {
			link.click = true
		} else {
			link.review = true
		}
		links[key] = link
	}
	if drawing {
		// Action names aren't targets. External relationships still require review.
		return slices.DeleteFunc(element.Attr, func(attr xml.Attr) bool {
			return attr.Name.Space == "" && (attr.Name.Local == "tooltip" ||
				attr.Name.Local == "action" && strings.HasPrefix(attr.Value, "ppaction://"))
		})
	}
	if click {
		// Excel and Word can repeat the URL as a label or tooltip.
		return slices.DeleteFunc(element.Attr, func(attr xml.Attr) bool {
			return attr.Name.Space == "" && (attr.Name.Local == "display" || attr.Name.Local == "tooltip")
		})
	}
	return element.Attr
}

const (
	sheetNamespace       = "http://schemas.openxmlformats.org/spreadsheetml/2006/main"
	strictSheetNamespace = "http://purl.oclc.org/ooxml/spreadsheetml/main"
	excel2010Namespace   = "http://schemas.microsoft.com/office/spreadsheetml/2009/9/main"
)

// Connections and external links share the sheet namespace. Require the root
// and every content declaration to agree before treating addresses as data.
func (declarations contentDeclarations) sheetData(part string, root xml.Name) bool {
	const prefix = "application/vnd.openxmlformats-officedocument.spreadsheetml."
	var want string
	switch root.Space {
	case sheetNamespace, strictSheetNamespace:
		switch root.Local {
		case "worksheet":
			want = ooxmlWorksheetType
		case "table", "pivotCacheDefinition", "pivotCacheRecords":
			want = prefix + strings.ToLower(root.Local) + "+xml"
		case "pivotTableDefinition":
			want = prefix + "pivottable+xml"
		}
	case excel2010Namespace:
		switch root.Local {
		case "slicers":
			want = "application/vnd.ms-excel.slicer+xml"
		case "slicerCacheDefinition":
			want = "application/vnd.ms-excel.slicercache+xml"
		}
	}
	types := declarations[part]
	for _, typ := range types {
		if typ != want {
			return false
		}
	}
	return want != "" && len(types) != 0
}

// officeMetadata recognizes text and data, including addresses displayed as words.
// Keep checking fields that can load resources directly. inspectUse handles relationship IDs.
func officeMetadata(part string, sheetData bool, element, attr xml.Name) bool {
	if strings.HasPrefix(part, "customXml/") && attr.Space == "http://schemas.microsoft.com/office/2006/metadata/properties/metaAttributes" {
		return true
	}
	switch element.Space {
	case sheetNamespace, strictSheetNamespace, excel2010Namespace:
		if attr.Space == "" && sheetData {
			return element.Local != "oleObject" || attr.Local != "link"
		}
		fallthrough
	case "http://schemas.openxmlformats.org/drawingml/2006/chart", "http://purl.oclc.org/ooxml/drawingml/chart", "http://schemas.microsoft.com/office/drawing/2014/chartex":
		return element.Local == "numFmt" && attr == (xml.Name{Local: "formatCode"})
	case "http://schemas.openxmlformats.org/drawingml/2006/spreadsheetDrawing", "http://purl.oclc.org/ooxml/drawingml/spreadsheetDrawing":
		return element.Local == "cNvPr" && attr == (xml.Name{Local: "name"})
	case "http://schemas.microsoft.com/office/drawing/2010/slicer":
		return element.Local == "slicer" && attr == (xml.Name{Local: "name"})
	case wordNamespace, strictWordNamespace:
		switch element.Local {
		case "connectString", "query", "udl":
			return false
		case "smartTagType":
			if attr.Local == "url" {
				return false
			}
		}
		return attr.Space == element.Space && attr.Local != "instr" && attr.Local != "fieldCodes"
	case "http://schemas.openxmlformats.org/officeDocument/2006/customXml", "http://purl.oclc.org/ooxml/officeDocument/customXml":
		return element.Local == "schemaRef" && attr == (xml.Name{Space: element.Space, Local: "uri"})
	case "http://www.w3.org/2001/XMLSchema":
		return strings.HasPrefix(part, "customXml/") && attr.Space == "" &&
			(attr.Local != "schemaLocation" || element.Local == "import")
	case "http://schemas.openxmlformats.org/drawingml/2006/main", "http://purl.oclc.org/ooxml/drawingml/main", "http://schemas.openxmlformats.org/drawingml/2006/diagram", "http://purl.oclc.org/ooxml/drawingml/diagram", "http://schemas.microsoft.com/office/drawing/2008/diagram":
		return attr == (xml.Name{Local: "minVer"}) || attr == (xml.Name{Local: "uri"}) && (element.Local == "graphicData" || element.Local == "ext")
	case "http://schemas.microsoft.com/office/spreadsheetml/2010/11/ac":
		return element.Local == "absPath" && attr == (xml.Name{Local: "url"})
	}
	return false
}

func officeHyperlink(element xml.StartElement) (click, drawing bool) {
	switch element.Name.Space {
	case wordNamespace, strictWordNamespace, sheetNamespace, strictSheetNamespace:
		return element.Name.Local == "hyperlink", false
	case "http://schemas.openxmlformats.org/drawingml/2006/main", "http://purl.oclc.org/ooxml/drawingml/main":
		if element.Name.Local != "hlinkClick" {
			return false, element.Name.Local == "hlinkHover"
		}
		for _, attr := range element.Attr {
			if attr.Name.Local == "action" && attr.Value != "" {
				return false, true
			}
		}
		return true, true
	}
	return false, false
}

// Only a complete package relationship can replace generic XML attribute
// inspection. Extra attributes, bases and unrelated XML still use that scan.
func (links officeLinks) externalRelationship(name string, element xml.StartElement) bool {
	if element.Name != (xml.Name{Space: packageRelationships, Local: "Relationship"}) {
		return false
	}
	var id, kind, target, mode string
	for _, attr := range element.Attr {
		if attr.Name.Space == "xmlns" || attr.Name.Local == "xmlns" {
			continue
		}
		if attr.Name.Space != "" || attr.Value == "" {
			return false
		}
		switch {
		case attr.Name.Local == "Id" && id == "":
			id = attr.Value
		case attr.Name.Local == "Type" && kind == "":
			kind = attr.Value
		case attr.Name.Local == "Target" && target == "":
			target = attr.Value
		case attr.Name.Local == "TargetMode" && mode == "":
			mode = attr.Value
		default:
			return false
		}
	}
	if mode != "External" || id == "" || kind == "" || target == "" {
		return false
	}
	part := path.Join(referenceOrigin(name), strings.TrimSuffix(path.Base(name), ".rels"))
	key := officeLinkID{part, id}
	link := links[key]
	hyperlink := kind == officeRelationships+"/hyperlink" || kind == strictOfficeRelationships+"/hyperlink"
	link.review = link.review || link.external || !hyperlink || !formatdetect.OfficeHyperlinkTarget(target)
	link.external = true
	links[key] = link
	return true
}

// Calc can save external formulas without a cached sheet. Check the formula
// itself and ignore the source URL in a cached sheet's name.
func (container *zipContainer) inspectODFLinks(part string, scope xmlScope, element xml.StartElement) []xml.Attr {
	return slices.DeleteFunc(element.Attr, func(attr xml.Attr) bool {
		switch {
		case element.Name == (xml.Name{Space: odfTableNamespace, Local: "named-expression"}) && attr.Name == (xml.Name{Space: odfTableNamespace, Local: "expression"}):
			container.odfReview = container.odfReview || referencesWorkbook(attr.Value) || isExternalXMLURI(attr.Value, scope.url, scope.home)
			return true
		case attr.Name == (xml.Name{Space: odfTableNamespace, Local: "formula"}) && referencesWorkbook(attr.Value):
			container.odfReview = true
		case attr.Name == (xml.Name{Space: "http://www.w3.org/1999/xlink", Local: "href"}):
			passive, reviewable := formatdetect.ODFLink(element, attr.Value)
			review := reviewable && !referenceInArchive(attr.Value, part, scope.home, container.archiveNames)
			container.odfReview = container.odfReview || review
			return passive || review
		}
		return element.Name == (xml.Name{Space: odfTableNamespace, Local: "table"}) && attr.Name == (xml.Name{Space: odfTableNamespace, Local: "name"})
	})
}

// Calc puts # after a single-quoted workbook name. Double quotes delimit
// text, and doubled delimiters close and reopen the same quoted span.
func referencesWorkbook(formula string) bool {
	var quote rune
	for i, c := range formula {
		switch {
		case quote == 0 && (c == '\'' || c == '"'):
			quote = c
		case quote == c:
			if c == '\'' && strings.HasPrefix(formula[i+1:], "#") {
				return true
			}
			quote = 0
		}
	}
	return false
}
