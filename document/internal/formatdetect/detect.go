package formatdetect

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/csv"
	"encoding/json/jsontext"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/mail"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/filter"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
	"github.com/xdg-go/stringprep"

	"go.kenn.io/docbank/document/internal/mhtmlparse"
)

const (
	// MaxDocumentBytes is the absolute detector allocation and read ceiling.
	MaxDocumentBytes         = int64(500 << 20)
	maxSniffBytes            = int64(8 << 20)
	maxTextSniffBytes        = int64(50 << 20)
	maxZIPEntries            = 10_000
	maxZIPCentralDirectory   = uint32(16 << 20)
	maxZIPExpandedBytes      = uint64(500 << 20)
	maxZIPSingleExpandedByte = uint64(100 << 20)
	maxPDFTailBytes          = int64(64 << 10)
	maxPDFXRefBytes          = int64(4 << 10)
	maxPDFTokens             = 1 << 20
	maxPDFPageTreeDepth      = 256
	ooxmlContentTypesName    = "[Content_Types].xml"
)

// DetectionImplementationID is the version label exercised by format qualification fixtures.
const DetectionImplementationID = "docbank-document-format-detection:pdf+ooxml+epub+compound+rtf+utf8-structured-text:v1"

// MHTMLDetectionImplementationID is separate because released provider
// fingerprints include DetectionImplementationID.
const MHTMLDetectionImplementationID = "docbank-document-format-detection:mhtml:v1"

// CompoundDirectoryNames validates one legacy compound-file directory. It is
// exported only so the Mistral compatibility suite can retain its allocation
// regression test while format detection is shared with core inspection.
func CompoundDirectoryNames(reader io.ReaderAt, size int64) (map[string]bool, error) {
	return compoundDirectoryNames(reader, size)
}

var (
	compoundFileMagic = []byte{0xd0, 0xcf, 0x11, 0xe0, 0xa1, 0xb1, 0x1a, 0xe1}
)

const compoundNoStream = uint32(0xffffffff)

type compoundDirectoryEntry struct {
	name               string
	entryType          byte
	left, right, child uint32
}

// DetectFormat validates a provider candidate from bounded bytes. Declared
// type is a hint only: container families must prove internal markers, while
// inherently ambiguous text formats also require syntactically safe UTF-8.
func DetectFormat(reader io.ReaderAt, size int64, declaredMediaType string) (CandidateFormat, error) {
	return DetectFormatContext(context.Background(), reader, size, declaredMediaType)
}

// DetectFormatContext validates a provider candidate while observing cancellation.
func DetectFormatContext(ctx context.Context, reader io.ReaderAt, size int64, declaredMediaType string) (CandidateFormat, error) {
	if err := ctx.Err(); err != nil {
		return CandidateFormat{}, err
	}
	if reader == nil || size <= 0 {
		return CandidateFormat{}, errors.New("document format detection requires nonempty bytes")
	}
	if size > MaxDocumentBytes {
		return CandidateFormat{}, errors.New("document exceeds the format-detection byte limit")
	}
	mediaType, parameters, err := mime.ParseMediaType(declaredMediaType)
	if err != nil || len(parameters) != 0 || mediaType != strings.ToLower(mediaType) {
		return CandidateFormat{}, errors.New("document format detection requires a canonical media type")
	}
	prefix, err := readPrefix(reader, size, maxSniffBytes)
	if err != nil {
		return CandidateFormat{}, err
	}

	var detected CandidateFormat
	switch header := PDFHeaderOffset(prefix); {
	case bytes.HasPrefix(prefix, []byte(`{\rtf`)):
		detected, _ = CandidateFormatByID("rtf")
	case bytes.HasPrefix(prefix, compoundFileMagic):
		detected, err = detectCompoundFormat(reader, size)
	case bytes.HasPrefix(prefix, []byte("PK\x03\x04")) || bytes.HasPrefix(prefix, []byte("PK\x05\x06")):
		detected, err = detectZIPFormatContext(ctx, reader, size)
	case mediaType == mhtmlparse.MediaType && mhtmlparse.LooksLike(prefix):
		detected, _ = CandidateFormatByID("mhtml")
	case header == 0 || (header > 0 && mediaType == mediaTypePDF):
		if err = validatePDFStructure(reader, size, prefix, header); err == nil {
			detected, _ = CandidateFormatByID(formatIDPDF)
		} else {
			err = fmt.Errorf("%w: %w", ErrPDFStructure, err)
		}
	default:
		if size > maxTextSniffBytes {
			return CandidateFormat{}, errors.New("document text exceeds type-detection limit")
		}
		content, readErr := readPrefix(reader, size, maxTextSniffBytes)
		if readErr != nil {
			return CandidateFormat{}, readErr
		}
		detected, err = detectTextFormat(content, mediaType)
	}
	if err != nil {
		return CandidateFormat{}, err
	}
	if err := ctx.Err(); err != nil {
		return CandidateFormat{}, err
	}
	if detected.MediaType != mediaType {
		return CandidateFormat{}, fmt.Errorf("document bytes are %s, not declared %s", detected.MediaType, mediaType)
	}
	return detected, nil
}

// PDFHeaderOffset locates the PDF marker within the first 1024 bytes.
func PDFHeaderOffset(data []byte) int {
	return excludeTar(data, bytes.Index(data[:min(len(data), 1024)], []byte("%PDF-")))
}

// A tar archive can put its first member's PDF header at byte 512.
func excludeTar(data []byte, offset int) int {
	if offset >= 0 {
		if _, err := tar.NewReader(bytes.NewReader(data)).Next(); err == nil {
			return -1
		}
	}
	return offset
}

// HasPDFHeader checks the structure of prefixed PDFs to exclude text mentioning the marker.
func HasPDFHeader(data []byte) bool {
	offset := PDFHeaderOffset(data)
	return offset == 0 || offset > 0 && validatePDFStructure(bytes.NewReader(data), int64(len(data)), data, offset) == nil
}

func validatePDFStructure(reader io.ReaderAt, size int64, prefix []byte, offset int) error {
	header := prefix[offset:]
	if len(header) < 9 || !validPDFVersion(header[5:8]) || !isPDFWhitespace(header[8]) {
		return errors.New("PDF header is invalid")
	}
	// A prepended prefix leaves offsets relative to the header. Producers
	// that wrote the prefix themselves may count from the start of the file.
	if offset > 0 {
		length := size - int64(offset)
		if err := validatePDFXRef(io.NewSectionReader(reader, int64(offset), length), length, header); err == nil {
			return nil
		}
	}
	return validatePDFXRef(reader, size, prefix)
}

func validatePDFXRef(reader io.ReaderAt, size int64, prefix []byte) error {
	tailLength := min(size, maxPDFTailBytes)
	tailOffset := size - tailLength
	tail := make([]byte, tailLength)
	read, err := reader.ReadAt(tail, tailOffset)
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("read PDF trailer: %w", err)
	}
	if int64(read) != tailLength {
		return errors.New("document bytes changed during PDF trailer read")
	}
	startXRefIndex := lastPDFKeyword(tail, "startxref")
	if startXRefIndex < 0 {
		return errors.New("PDF startxref is missing")
	}
	offsetText := trimPDFWhitespace(tail[startXRefIndex+len("startxref"):])
	digitEnd := 0
	for digitEnd < len(offsetText) && offsetText[digitEnd] >= '0' && offsetText[digitEnd] <= '9' {
		digitEnd++
	}
	if digitEnd == 0 {
		return errors.New("PDF startxref offset is invalid")
	}
	// Preserve missing-marker recovery, but permit bounded inert producer data
	// after an EOF line. Never skip a later startxref to recover an older revision.
	if !validPDFEpilogue(offsetText[digitEnd:]) {
		return errors.New("PDF trailer is not final")
	}
	xrefOffset, err := strconv.ParseInt(string(offsetText[:digitEnd]), 10, 64)
	if err != nil || xrefOffset <= 0 || xrefOffset >= tailOffset+int64(startXRefIndex) {
		return errors.New("PDF startxref offset is outside the document")
	}
	xrefLength := min(size-xrefOffset, maxPDFXRefBytes)
	xref := make([]byte, xrefLength)
	read, err = reader.ReadAt(xref, xrefOffset)
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("read PDF cross-reference data: %w", err)
	}
	if int64(read) != xrefLength {
		return errors.New("document bytes changed during PDF cross-reference read")
	}
	beforeStartXRef := tail[:startXRefIndex]
	if validPDFTableXRef(xref, beforeStartXRef) {
		return nil
	}
	if validPDFStreamXRef(xref) &&
		(validPDFStreamClosure(xref, xrefOffset, beforeStartXRef, tailOffset) ||
			validPDFLinearizedStreamClosure(reader, size, prefix, xref, xrefOffset, beforeStartXRef, tailOffset)) {
		return nil
	}
	return errors.New("PDF cross-reference data is invalid")
}

func validPDFEpilogue(data []byte) bool {
	data = trimPDFWhitespace(data)
	if len(data) == 0 {
		return true // Readers also recover a lost final EOF line.
	}
	if !bytes.HasPrefix(data, []byte("%%EOF")) {
		return false
	}
	data = data[len("%%EOF"):]
	// A bounded compatibility allowance is not an alternate container or a
	// partial PDF revision. Keep rejecting markup, archive signatures, and PDF
	// syntax, even when hidden behind otherwise harmless scanner padding.
	if bytes.ContainsAny(data, "<>") || bytes.Contains(data, []byte("%%EOF")) ||
		bytes.Contains(data, []byte("%PDF-")) {
		return false
	}
	for _, signature := range []string{"PK\x03\x04", "PK\x05\x06", "PK\x07\x08"} {
		if bytes.Contains(data, []byte(signature)) {
			return false
		}
	}
	for _, keyword := range pdfStructureKeywords {
		if firstPDFKeyword(data, keyword) >= 0 {
			return false
		}
	}
	return true
}

// PDF comments may mention %%EOF; only a standalone line marks a prior trailer.
func containsStandalonePDFEOFLine(data []byte) bool {
	for len(data) > 0 {
		lineEnd := bytes.IndexAny(data, "\r\n")
		if lineEnd < 0 {
			lineEnd = len(data)
		}
		if bytes.Equal(trimPDFWhitespace(data[:lineEnd]), []byte("%%EOF")) {
			return true
		}
		if lineEnd == len(data) {
			return false
		}
		nextLine := lineEnd + 1
		if data[lineEnd] == '\r' && nextLine < len(data) && data[nextLine] == '\n' {
			nextLine++
		}
		data = data[nextLine:]
	}
	return false
}

// Locate a stream's closing syntax within bounded reads. Search from the
// stream keyword when it lies in the tail; otherwise anchor on a direct
// /Length. Only complete objects without streams may follow the closing
// syntax, so a forged startxref after an EOF line or payload is rejected.
func validPDFStreamClosure(xref []byte, xrefOffset int64, beforeStartXRef []byte, tailOffset int64) bool {
	closing, ok := pdfStreamClosing(xref, xrefOffset, beforeStartXRef, tailOffset)
	if !ok || containsStandalonePDFEOFLine(closing) {
		return false
	}
	tokens, ok := tokenizePDF(closing)
	if !ok || len(tokens) < 2 || !slices.Equal(tokens[:2], []string{"endstream", "endobj"}) {
		return false
	}
	return pdfObjectsWithoutStreams(tokens[2:])
}

func pdfStreamClosing(xref []byte, xrefOffset int64, beforeStartXRef []byte, tailOffset int64) ([]byte, bool) {
	streamIndex := firstPDFKeyword(xref, "stream")
	if streamIndex < 0 {
		return nil, false
	}
	streamEnd := xrefOffset + int64(streamIndex+len("stream"))
	tailEnd := tailOffset + int64(len(beforeStartXRef))
	if streamEnd >= tailEnd {
		return nil, false
	}
	if streamEnd >= tailOffset {
		start := streamEnd - tailOffset
		end := firstPDFKeyword(beforeStartXRef[start:], "endstream")
		if end < 0 {
			return nil, false
		}
		return beforeStartXRef[start+int64(end):], true
	}
	header, ok := tokenizePDF(xref[:streamIndex])
	if !ok {
		return nil, false
	}
	dictionary, _, ok := parsePDFDictionaryTokens(header, 3, 0)
	if !ok {
		return nil, false
	}
	length, ok := pdfPositiveInteger(dictionary["Length"])
	if !ok || length > uint64(MaxDocumentBytes) {
		return nil, false
	}
	end := streamEnd + int64(pdfStreamLineEndLength(xref[streamIndex+len("stream"):])) + int64(length)
	if end < tailOffset || end >= tailEnd {
		return nil, false
	}
	return beforeStartXRef[end-tailOffset:], true
}

// The stream keyword ends with CRLF or LF. Readers also accept a lone CR and
// spaces or tabs before the line ending, so skip those when a line ending
// follows; otherwise the data starts immediately.
func pdfStreamLineEndLength(data []byte) int {
	padding := 0
	for padding < len(data) && (data[padding] == ' ' || data[padding] == '\t') {
		padding++
	}
	rest := data[padding:]
	switch {
	case bytes.HasPrefix(rest, []byte("\r\n")):
		return padding + 2
	case len(rest) > 0 && (rest[0] == '\n' || rest[0] == '\r'):
		return padding + 1
	default:
		return 0
	}
}

// Producers may write objects, such as an indirect stream length, between an
// xref stream and startxref. Admit complete objects but no streams or trailers.
func pdfObjectsWithoutStreams(tokens []string) bool {
	for position := 0; position < len(tokens); {
		if position+3 >= len(tokens) || !decimalString(tokens[position]) ||
			!decimalString(tokens[position+1]) || tokens[position+2] != "obj" {
			return false
		}
		next, ok := skipPDFObject(tokens, position+3, 0)
		if !ok || next >= len(tokens) || tokens[next] != "endobj" {
			return false
		}
		for _, token := range tokens[position+3 : next] {
			if slices.Contains(pdfStructureKeywords, token) {
				return false
			}
		}
		position = next + 1
	}
	return true
}

var pdfStructureKeywords = []string{"obj", "endobj", "stream", "endstream", "xref", "trailer", "startxref"}

// Linearized files end with a startxref pointing to the first-page stream.
// Its forward /Prev link identifies the main xref whose closure must precede
// that startxref. Follow exactly one link, keeping each read at the same bound.
func validPDFLinearizedStreamClosure(
	reader io.ReaderAt,
	size int64,
	prefix, xref []byte,
	xrefOffset int64,
	beforeStartXRef []byte,
	tailOffset int64,
) bool {
	end := min(int64(len(prefix)), xrefOffset, maxPDFXRefBytes)
	start := min(int64(max(0, PDFHeaderOffset(prefix))), end)
	header, ok := tokenizePDF(prefix[start:end])
	if !ok || len(header) < 5 || header[2] != "obj" {
		return false
	}
	linearization, _, ok := parsePDFDictionaryTokens(header, 3, 0)
	if !ok || len(linearization["Linearized"]) != 1 {
		return false
	}
	version, err := strconv.ParseFloat(linearization["Linearized"][0], 64)
	if err != nil || version != 1 {
		return false
	}
	streamIndex := firstPDFKeyword(xref, "stream")
	if streamIndex < 0 {
		return false
	}
	streamHeader, ok := tokenizePDF(xref[:streamIndex])
	if !ok {
		return false
	}
	first, _, ok := parsePDFDictionaryTokens(streamHeader, 3, 0)
	if !ok {
		return false
	}
	previous, ok := pdfPositiveInteger(first["Prev"])
	if !ok || previous <= uint64(xrefOffset) || previous >= uint64(tailOffset+int64(len(beforeStartXRef))) { // #nosec G115 -- offsets are positive and bounded by MaxDocumentBytes in validatePDFStructure.
		return false
	}
	mainOffset := int64(previous) // #nosec G115 -- previous is bounded by the startxref inside MaxDocumentBytes above.
	mainLength := min(size-mainOffset, maxPDFXRefBytes)
	var main []byte
	if mainOffset >= tailOffset {
		index := mainOffset - tailOffset
		main = beforeStartXRef[index:min(index+maxPDFXRefBytes, int64(len(beforeStartXRef)))]
	} else if mainOffset+mainLength <= int64(len(prefix)) {
		main = prefix[mainOffset : mainOffset+mainLength]
	} else {
		main = make([]byte, mainLength)
		read, err := reader.ReadAt(main, mainOffset)
		if (err != nil && !errors.Is(err, io.EOF)) || read != len(main) {
			return false
		}
	}
	return validPDFTableXRefWithRoot(main, beforeStartXRef, first["Root"]) ||
		(validPDFStreamXRefWithRoot(main, first["Root"]) &&
			validPDFStreamClosure(main, mainOffset, beforeStartXRef, tailOffset))
}

var (
	// ErrPDFStructure identifies a failure of the PDF structure detector.
	ErrPDFStructure         = errors.New("PDF structure could not be validated")
	ErrPDFEncrypted         = errors.New("PDF is encrypted")
	ErrPDFExpandedBytes     = errors.New("PDF expanded bytes exceed the bound")
	ErrPDFEntryBytes        = errors.New("PDF stream bytes exceed the entry bound")
	ErrPDFEntryCount        = errors.New("PDF stream count exceeds the entry bound")
	ErrPDFUnbounded         = errors.New("PDF stream cannot be bounded locally")
	ErrPDFExternalReference = errors.New("PDF contains an external reference")
	// ErrPDFImageRasterBytes reports that the declared rasters of the
	// document's distinct images exceed its page-based allowance.
	ErrPDFImageRasterBytes = errors.New("PDF image rasters exceed the document bound")
)

// PDFLimits binds parser allocations and decoded stream measurements to one
// inspection policy.
type PDFLimits struct {
	TextOnly         bool
	ImageStreams     bool
	MaxExpandedBytes int64
	MaxEntryBytes    int64
	MaxEntries       int64
}

// PDFMeasurements contains the finite PDF measurements established while
// resolving the authoritative cross-reference table. ExpandedBytes sums the
// bytes Docbank decodes locally. MaxEntryBytes is the largest stream's
// decoded length or, for an admitted JPEG image, its declared raster, so it
// can exceed ExpandedBytes. ImageRasterBytes sums those declared rasters.
type PDFMeasurements struct {
	Pages            int64
	CompressedBytes  int64
	ExpandedBytes    int64
	Entries          int64
	MaxEntryBytes    int64
	ImageRasterBytes int64 `json:",omitzero"`
}

// PDFMetadata contains optional metadata resolved after the authoritative core
// object graph and page tree have been validated.
type PDFMetadata struct {
	Facts  PDFFacts
	Pages  int64
	Info   PDFInfoMetadata
	XMP    []byte
	Issues []PDFMetadataIssue
}

// PDFMetadataIssue identifies optional metadata that could not be resolved.
type PDFMetadataIssue struct {
	SourceField string
}

// PDFInfoMetadata contains the standard document information dictionary
// fields that Docbank recognizes.
type PDFInfoMetadata struct {
	Title, Author, Subject, Keywords, CreationDate, ModDate string
}

// InspectPDF validates the authoritative PDF object graph and measures every
// supported stream under the supplied limits. Text-only and image-stream
// inspection admit opaque image streams without decoding pixels. Default
// inspection bounds a JPEG image from its frame header and rejects other
// opaque image codecs.
func InspectPDF(ctx context.Context, data []byte, limits PDFLimits) (PDFMeasurements, error) {
	context, err := validatePDFObjectGraph(ctx, data, limits, false)
	if err != nil {
		return PDFMeasurements{}, err
	}

	measurements := PDFMeasurements{Pages: int64(context.PageCount)}
	rasterAllowance := pdfImageRasterAllowance(measurements.Pages)
	objectNumbers := make([]int, 0, len(context.Table))
	for number := range context.Table {
		objectNumbers = append(objectNumbers, number)
	}
	slices.Sort(objectNumbers)
	for _, number := range objectNumbers {
		if err := ctx.Err(); err != nil {
			return PDFMeasurements{}, err
		}
		entry := context.Table[number]
		if entry == nil || entry.Free {
			continue
		}
		stream, ok := pdfStreamDictionary(entry.Object)
		if !ok {
			continue
		}
		measurements.Entries++
		if measurements.Entries > limits.MaxEntries {
			return PDFMeasurements{}, ErrPDFEntryCount
		}
		encodedBytes := int64(len(stream.Raw))
		if encodedBytes > limits.MaxEntryBytes {
			return PDFMeasurements{}, ErrPDFEntryBytes
		}
		if encodedBytes > math.MaxInt64-measurements.CompressedBytes {
			return PDFMeasurements{}, ErrPDFEntryBytes
		}
		measurements.CompressedBytes += encodedBytes

		measure, err := boundedPDFStream(ctx, context, stream, limits, measurements.ExpandedBytes)
		if err != nil {
			return PDFMeasurements{}, fmt.Errorf("measure PDF stream %d: %w", number, err)
		}
		if measure.raster > 0 && measurements.Pages <= 0 {
			// Callers report an empty page tree as malformed; keep that
			// reason rather than calling the image too large.
			return PDFMeasurements{}, fmt.Errorf("measure PDF stream %d: image in a PDF without pages", number)
		}
		if measure.raster > rasterAllowance-measurements.ImageRasterBytes {
			return PDFMeasurements{}, fmt.Errorf("measure PDF stream %d: %w", number, ErrPDFImageRasterBytes)
		}
		measurements.ExpandedBytes += measure.decoded
		measurements.MaxEntryBytes = max(measurements.MaxEntryBytes, measure.entry)
		measurements.ImageRasterBytes += measure.raster
	}
	return measurements, nil
}

// pdfImageRasterAllowance returns the declared image raster a document of
// the given page count may carry.
func pdfImageRasterAllowance(pages int64) int64 {
	if pages <= 0 {
		return 0
	}
	if pages > maxPDFImageRasterBytes/pdfImageRasterBytesPerPage {
		return maxPDFImageRasterBytes
	}
	return min(maxPDFImageRasterBytes, pages*pdfImageRasterBytesPerPage)
}

// CountPDFPages returns the authoritative page-tree count without decoding
// unrelated content streams. Parsing remains bounded by the source size.
// It rejects encrypted PDFs. Provider and generated-output callers rely on this refusal.
func CountPDFPages(ctx context.Context, data []byte) (int64, error) {
	return countPDFPages(ctx, data, false)
}

// CountPDFPagesWithEmptyPassword also counts encrypted PDFs that open with an
// empty user password. It uses the same parsing limits as CountPDFPages.
func CountPDFPagesWithEmptyPassword(ctx context.Context, data []byte) (int64, error) {
	return countPDFPages(ctx, data, true)
}

func countPDFPages(ctx context.Context, data []byte, allowEmptyPassword bool) (int64, error) {
	sourceBytes := int64(len(data))
	context, err := validatePDFObjectGraph(ctx, data, PDFLimits{
		MaxExpandedBytes: sourceBytes,
		MaxEntryBytes:    sourceBytes,
		MaxEntries:       sourceBytes,
	}, allowEmptyPassword)
	if err != nil {
		return 0, err
	}
	if context.PageCount <= 0 {
		return 0, errors.New("PDF page tree is empty")
	}
	return int64(context.PageCount), nil
}

// ReadPDFMetadata resolves the document information dictionary and catalog XMP
// stream instead of scanning unrelated object or page-stream bytes.
func ReadPDFMetadata(ctx context.Context, data []byte) (PDFMetadata, error) {
	sourceBytes := int64(len(data))
	context, err := readPDFMetadataObjectGraph(ctx, data, PDFLimits{
		MaxExpandedBytes: sourceBytes,
		MaxEntryBytes:    sourceBytes,
		MaxEntries:       sourceBytes,
	})
	if err != nil {
		if errors.Is(err, pdfcpu.ErrWrongPassword) {
			return PDFMetadata{Facts: PDFFacts{Encrypted: new(true)}, Issues: []PDFMetadataIssue{{SourceField: "Password"}}}, nil
		}
		if errors.Is(err, pdfcpu.ErrUnsupportedEncryptionFeature) {
			return PDFMetadata{Facts: PDFFacts{Encrypted: new(true)}, Issues: []PDFMetadataIssue{{SourceField: "Encryption"}}}, nil
		}
		return PDFMetadata{}, err
	}
	if context.PageCount <= 0 {
		return PDFMetadata{}, errors.New("PDF page tree is empty")
	}
	metadata := PDFMetadata{Pages: int64(context.PageCount)}
	readPDFFacts(context, sourceBytes, &metadata)
	if context.Info != nil {
		dictionary, err := context.DereferenceDict(*context.Info)
		if err != nil {
			metadata.Issues = append(metadata.Issues, PDFMetadataIssue{SourceField: "Info"})
		}
		if dictionary != nil {
			for _, field := range []struct {
				name  string
				value *string
			}{
				{"Title", &metadata.Info.Title},
				{"Author", &metadata.Info.Author},
				{"Subject", &metadata.Info.Subject},
				{"Keywords", &metadata.Info.Keywords},
				{"CreationDate", &metadata.Info.CreationDate},
				{"ModDate", &metadata.Info.ModDate},
			} {
				object, found := dictionary.Find(field.name)
				if !found {
					continue
				}
				text, err := context.DereferenceStringOrHexLiteral(object, model.V10, nil)
				if err != nil {
					metadata.Issues = append(metadata.Issues, PDFMetadataIssue{SourceField: field.name})
					continue
				}
				*field.value = text
			}
		}
	}
	if object, found := context.RootDict.Find("Metadata"); found {
		stream, _, err := context.DereferenceStreamDict(object)
		if err != nil {
			metadata.Issues = append(metadata.Issues, PDFMetadataIssue{SourceField: "XMP"})
		} else if stream != nil {
			if err := stream.DecodeWithLimit(sourceBytes); err != nil {
				metadata.Issues = append(metadata.Issues, PDFMetadataIssue{SourceField: "XMP"})
			} else {
				metadata.XMP = append([]byte(nil), stream.Content...)
			}
		}
	}
	return metadata, nil
}

func readPDFMetadataObjectGraph(ctx context.Context, data []byte, limits PDFLimits) (*model.Context, error) {
	configuration := pdfConfiguration(len(data), limits)
	context, err := api.ReadContext(ctx, bytes.NewReader(data), configuration)
	if err != nil {
		return nil, fmt.Errorf("read PDF object graph: %w", err)
	}
	if context.RootDict == nil {
		return nil, errors.New("PDF catalog is missing")
	}
	info := context.Info
	context.Info = nil
	metadata, hasMetadata := context.RootDict.Find("Metadata")
	if hasMetadata {
		context.RootDict.Delete("Metadata")
	}
	err = api.ValidateContext(ctx, context)
	context.Info = info
	if hasMetadata {
		context.RootDict.Insert("Metadata", metadata)
	}
	if err != nil {
		if errors.Is(err, filter.ErrDecodeLimitExceeded) {
			return nil, ErrPDFExpandedBytes
		}
		return nil, fmt.Errorf("validate PDF object graph: %w", err)
	}
	return context, nil
}

func pdfConfiguration(sourceBytes int, limits PDFLimits) *model.Configuration {
	resourceLimits := model.DefaultResourceLimits()
	resourceLimits.MaxStreamBytes = limits.MaxEntryBytes
	resourceLimits.MaxDecodeBytes = min(limits.MaxEntryBytes, limits.MaxExpandedBytes)
	resourceLimits.MaxImageBytes = limits.MaxExpandedBytes
	resourceLimits.MaxImagePixels = limits.MaxExpandedBytes
	resourceLimits.MaxObjectCount = min(resourceLimits.MaxObjectCount, sourceBytes+1)
	resourceLimits.MaxXRefEntries = min(resourceLimits.MaxXRefEntries, sourceBytes+1)
	resourceLimits.MaxObjectStreamCount = min(resourceLimits.MaxObjectStreamCount, sourceBytes+1)
	resourceLimits.MaxObjectStreamFirst = min(resourceLimits.MaxObjectStreamFirst, limits.MaxEntryBytes)
	resourceLimits.MaxRecursionDepth = maxPDFPageTreeDepth
	return &model.Configuration{
		Reader15: true, ValidationMode: model.ValidationRelaxed, Offline: true,
		Cmd: model.VALIDATE, Limits: resourceLimits,
	}
}

func validatePDFObjectGraph(ctx context.Context, data []byte, limits PDFLimits, allowEmptyPassword bool) (*model.Context, error) {
	configuration := pdfConfiguration(len(data), limits)
	context, err := api.ReadAndValidate(ctx, bytes.NewReader(data), configuration)
	if err != nil {
		if errors.Is(err, pdfcpu.ErrWrongPassword) {
			return nil, ErrPDFEncrypted
		}
		if errors.Is(err, filter.ErrDecodeLimitExceeded) {
			return nil, ErrPDFExpandedBytes
		}
		return nil, fmt.Errorf("validate PDF object graph: %w", err)
	}
	return checkPDFReferences(context, allowEmptyPassword, limits.TextOnly)
}

func checkPDFReferences(context *model.Context, allowEmptyPassword, allowExternalReferences bool) (*model.Context, error) {
	if context.Encrypt != nil && !allowEmptyPassword {
		return nil, ErrPDFEncrypted
	}
	external, err := pdfHasExternalReference(context)
	if err != nil {
		if errors.Is(err, filter.ErrDecodeLimitExceeded) {
			return nil, ErrPDFExpandedBytes
		}
		return nil, fmt.Errorf("inspect PDF object graph: %w", err)
	}
	if external && !allowExternalReferences {
		return nil, ErrPDFExternalReference
	}
	return context, nil
}

type pdfRefWalkMode uint8

const (
	pdfRefStrict pdfRefWalkMode = iota
	pdfRefPageAnnots
	pdfRefPageAnnot
	pdfRefLinkAction
)

type pdfPageTree struct {
	pages  map[int]bool
	annots map[int]bool
}

func pdfHasExternalReference(context *model.Context) (bool, error) {
	if context.Root == nil {
		return false, errors.New("PDF catalog is missing")
	}
	pageTree, err := pdfCollectPageTree(context)
	if err != nil {
		return false, err
	}
	rootNumber := context.Root.ObjectNumber.Value()
	type walkItem struct {
		object       types.Object
		mode         pdfRefWalkMode
		objectNumber int
	}
	type visitKey struct {
		number int
		mode   pdfRefWalkMode
	}
	pending := []walkItem{{object: *context.Root, mode: pdfRefStrict}}
	visited := make(map[visitKey]bool, len(context.Table))
	for len(pending) != 0 {
		item := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		switch value := item.object.(type) {
		case types.IndirectRef:
			number := value.ObjectNumber.Value()
			mode := item.mode
			// Tagged PDFs reference page annotations from both /Annots and
			// /StructTreeRoot /OBJR; promote indirect page-attached annotations
			// regardless of which edge reaches them first.
			if mode == pdfRefStrict && pageTree.annots[number] {
				mode = pdfRefPageAnnot
			}
			key := visitKey{number: number, mode: mode}
			if visited[key] {
				continue
			}
			visited[key] = true
			resolved, err := context.Dereference(value)
			if err != nil {
				return false, fmt.Errorf("dereference PDF object %d: %w", number, err)
			}
			if resolved != nil {
				pending = append(pending, walkItem{object: resolved, mode: mode, objectNumber: number})
			}
		case types.Dict:
			isCatalog := item.objectNumber == rootNumber
			external, err := pdfDictHasExternalReference(context, value, item.mode, isCatalog)
			if err != nil || external {
				return external, err
			}
			isLinkAnnot := false
			if item.mode == pdfRefPageAnnot {
				isLinkAnnot, err = pdfIsLinkAnnotation(context, value)
				if err != nil {
					return false, err
				}
			}
			isPage := item.objectNumber > 0 && pageTree.pages[item.objectNumber]
			for key, child := range value {
				childMode := pdfRefStrict
				switch {
				case isLinkAnnot && key == "A":
					childMode = pdfRefLinkAction
				case isPage && key == "Annots":
					childMode = pdfRefPageAnnots
				}
				pending = append(pending, walkItem{object: child, mode: childMode})
			}
		case types.Array:
			childMode := pdfRefStrict
			if item.mode == pdfRefPageAnnots {
				childMode = pdfRefPageAnnot
			}
			for _, child := range value {
				pending = append(pending, walkItem{object: child, mode: childMode})
			}
		case types.StreamDict:
			pending = append(pending, walkItem{object: value.Dict, mode: pdfRefStrict})
		case *types.StreamDict:
			pending = append(pending, walkItem{object: value.Dict, mode: pdfRefStrict})
		case types.ObjectStreamDict:
			pending = append(pending, walkItem{object: value.Dict, mode: pdfRefStrict})
		case *types.ObjectStreamDict:
			pending = append(pending, walkItem{object: value.Dict, mode: pdfRefStrict})
		case types.XRefStreamDict:
			pending = append(pending, walkItem{object: value.Dict, mode: pdfRefStrict})
		case *types.XRefStreamDict:
			pending = append(pending, walkItem{object: value.Dict, mode: pdfRefStrict})
		}
	}
	return false, nil
}

// pdfCollectPageTree walks the catalog's /Pages tree to record the object
// numbers of pages and page-attached annotations. Only annotations attached to
// a page can carry an exempted clickable URI link action.
func pdfCollectPageTree(context *model.Context) (pdfPageTree, error) {
	tree := pdfPageTree{
		pages:  make(map[int]bool),
		annots: make(map[int]bool),
	}
	rootDict, err := context.DereferenceDict(*context.Root)
	if err != nil {
		return pdfPageTree{}, fmt.Errorf("dereference PDF catalog: %w", err)
	}
	if rootDict == nil {
		return tree, nil
	}
	pagesRef, ok := rootDict["Pages"]
	if !ok {
		return tree, nil
	}
	visited := make(map[int]bool)
	var walk func(object types.Object, depth int) error
	walk = func(object types.Object, depth int) error {
		if depth > maxPDFPageTreeDepth {
			return errors.New("PDF page tree depth exceeded")
		}
		var objNum int
		if ref, ok := object.(types.IndirectRef); ok {
			objNum = ref.ObjectNumber.Value()
			if visited[objNum] {
				return nil
			}
			visited[objNum] = true
		}
		dict, err := context.DereferenceDict(object)
		if err != nil {
			return fmt.Errorf("dereference PDF page tree node: %w", err)
		}
		if dict == nil {
			return nil
		}
		if kidsObj, hasKids := dict["Kids"]; hasKids {
			kids, err := context.DereferenceArray(kidsObj)
			if err != nil {
				return fmt.Errorf("dereference PDF page tree kids: %w", err)
			}
			for _, kid := range kids {
				if err := walk(kid, depth+1); err != nil {
					return err
				}
			}
		}
		nodeType, err := pdfDictName(context, dict, "Type")
		if err != nil {
			return err
		}
		if nodeType == "Page" {
			if objNum > 0 {
				tree.pages[objNum] = true
			}
			if annotsObj, hasAnnots := dict["Annots"]; hasAnnots {
				annots, err := context.DereferenceArray(annotsObj)
				if err != nil {
					return fmt.Errorf("dereference PDF page annotations: %w", err)
				}
				for _, annot := range annots {
					if ref, ok := annot.(types.IndirectRef); ok {
						tree.annots[ref.ObjectNumber.Value()] = true
					}
				}
			}
		}
		return nil
	}
	if err := walk(pagesRef, 0); err != nil {
		return pdfPageTree{}, err
	}
	return tree, nil
}

func pdfWalkDicts(context *model.Context, visit func(types.Dict) (bool, error)) (bool, error) {
	if context.Root == nil {
		return false, errors.New("PDF catalog is missing")
	}
	pending := []types.Object{*context.Root}
	visited := make(map[int]bool, len(context.Table))
	for len(pending) != 0 {
		object := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		switch value := object.(type) {
		case types.IndirectRef:
			number := value.ObjectNumber.Value()
			if visited[number] {
				continue
			}
			visited[number] = true
			resolved, err := context.Dereference(value)
			if err != nil {
				return false, fmt.Errorf("dereference PDF object %d: %w", number, err)
			}
			if resolved != nil {
				pending = append(pending, resolved)
			}
		case types.Dict:
			external, err := visit(value)
			if err != nil || external {
				return external, err
			}
			for _, child := range value {
				pending = append(pending, child)
			}
		case types.Array:
			pending = append(pending, value...)
		case types.StreamDict:
			pending = append(pending, value.Dict)
		case *types.StreamDict:
			pending = append(pending, value.Dict)
		case types.ObjectStreamDict:
			pending = append(pending, value.Dict)
		case *types.ObjectStreamDict:
			pending = append(pending, value.Dict)
		case types.XRefStreamDict:
			pending = append(pending, value.Dict)
		case *types.XRefStreamDict:
			pending = append(pending, value.Dict)
		}
	}
	return false, nil
}

func pdfDictHasExternalReference(context *model.Context, dictionary types.Dict, mode pdfRefWalkMode, isCatalog bool) (bool, error) {
	if dictionary.HasEntry("URI") {
		allowed := false
		switch {
		case isCatalog:
			var err error
			allowed, err = pdfIsCatalogURIDict(context, dictionary)
			if err != nil {
				return false, err
			}
		case mode == pdfRefLinkAction:
			var err error
			allowed, err = pdfIsPlainURIAction(context, dictionary)
			if err != nil {
				return false, err
			}
		}
		if !allowed {
			return true, nil
		}
	}
	action, err := pdfDictName(context, dictionary, "S")
	if err != nil {
		return false, err
	}
	if action == "GoToR" || action == "Launch" {
		return true, nil
	}
	fileSystem, err := pdfDictName(context, dictionary, "FS")
	if err != nil {
		return false, err
	}
	if fileSystem == "URL" {
		return true, nil
	}
	// /Type is optional in a file specification, so the path entries decide.
	// They must be strings: an annotation's /F is an integer flags field, and a
	// stream's /F names external data, which is external in its own right.
	// An /EF entry means the file travels embedded rather than by reference.
	//
	// /DOS, /Mac, and /Unix hold the same path for one platform. A viewer on
	// that platform reads them, and a specification may carry them with no /F
	// at all, so all five keys count.
	embedded, err := pdfCarriesEmbeddedFile(context, dictionary)
	if err != nil {
		return false, err
	}
	if embedded {
		return false, nil
	}
	for _, key := range pdfFileSpecPathKeys {
		isPath, err := pdfDictHasStringEntry(context, dictionary, key)
		if err != nil || isPath {
			return isPath, err
		}
	}
	return false, nil
}

// pdfIsLinkAnnotation reports whether dictionary is a PDF Link annotation
// (ISO 32000-1 §12.5.6.5). /Type is optional and, if present, must be /Annot.
// Rejecting dictionaries with /S keeps an action dictionary from posing as an
// annotation.
func pdfIsLinkAnnotation(context *model.Context, dictionary types.Dict) (bool, error) {
	subtype, err := pdfDictName(context, dictionary, "Subtype")
	if err != nil || subtype != "Link" {
		return false, err
	}
	if dictionary.HasEntry("Type") {
		dictType, err := pdfDictName(context, dictionary, "Type")
		if err != nil || dictType != "Annot" {
			return false, err
		}
	}
	if dictionary.HasEntry("S") {
		return false, nil
	}
	return true, nil
}

// pdfIsPlainURIAction reports whether dictionary is a plain URI action
// dictionary (ISO 32000-1 §12.6.4.7): /S is /URI, optional /Type is /Action,
// and /URI resolves to a string literal or hex string. Callers still check the
// dictionary for GoToR, Launch, /FS /URL, and file specification path keys, and
// walk its children (such as /Next) under strict rules.
func pdfIsPlainURIAction(context *model.Context, dictionary types.Dict) (bool, error) {
	action, err := pdfDictName(context, dictionary, "S")
	if err != nil || action != "URI" {
		return false, err
	}
	if dictionary.HasEntry("Type") {
		dictType, err := pdfDictName(context, dictionary, "Type")
		if err != nil || dictType != "Action" {
			return false, err
		}
	}
	return pdfDictHasStringEntry(context, dictionary, "URI")
}

// pdfIsCatalogURIDict reports whether the catalog's /URI entry is a document
// URI dictionary (ISO 32000-1 §12.6.4.7, Table 207) with an optional string
// /Base entry. The dictionary itself is still walked under strict rules so any
// nested external-reference entries inside it are rejected.
func pdfIsCatalogURIDict(context *model.Context, dictionary types.Dict) (bool, error) {
	object, ok := dictionary["URI"]
	if !ok {
		return false, nil
	}
	resolved, err := context.Dereference(object)
	if err != nil {
		return false, fmt.Errorf("dereference PDF dictionary %q: %w", "URI", err)
	}
	uriDict, ok := resolved.(types.Dict)
	if !ok {
		return false, nil
	}
	if uriDict.HasEntry("Base") {
		isString, err := pdfDictHasStringEntry(context, uriDict, "Base")
		if err != nil || !isString {
			return false, err
		}
	}
	return true, nil
}

// pdfFileSpecPathKeys are the entries of a file specification that hold a path.
// /DOS, /Mac, and /Unix hold the same path for one platform, and a specification
// may carry them with no /F at all, so all five count.
var pdfFileSpecPathKeys = []string{"F", "UF", "DOS", "Mac", "Unix"}

// pdfCarriesEmbeddedFile reports whether a file specification holds the file
// rather than pointing at one. Only then do its path entries name bytes the
// document already carries, instead of somewhere to fetch them from.
//
// The file travels when /EF holds a stream under one of the path keys. Anything
// else leaves a viewer nothing to open, and a viewer with nothing to open falls
// back to the path, so an /EF that is empty, holds a non-stream, or names only
// keys that are not path keys let "/etc/passwd" pass as an embedded file.
//
// One such stream covers the whole specification rather than the key it is
// named after. ISO 32000-1 §7.11.4 defines /EF as carrying a subset of the path
// keys, and the ordinary attachment written by real producers is a /F and a /UF
// name over a single stream. Requiring each path key to have its own stream
// rejects that document, and the file is embedded either way.
func pdfCarriesEmbeddedFile(context *model.Context, dictionary types.Dict) (bool, error) {
	streams, err := pdfEmbeddedFileStreams(context, dictionary)
	if len(streams) > 0 {
		return true, nil
	}
	return false, err
}

func pdfEmbeddedFileStreams(context *model.Context, dictionary types.Dict) ([]types.Object, error) {
	object, ok := dictionary["EF"]
	if !ok {
		return nil, nil
	}
	resolved, err := context.Dereference(object)
	if err != nil {
		return nil, fmt.Errorf("dereference PDF dictionary %q: %w", "EF", err)
	}
	streams, ok := resolved.(types.Dict)
	if !ok {
		return nil, nil
	}
	var refs []types.Object
	for _, key := range pdfFileSpecPathKeys {
		entry, ok := streams[key]
		if !ok {
			continue
		}
		value, err := context.Dereference(entry)
		if err != nil {
			return refs, fmt.Errorf("dereference PDF embedded file %q: %w", key, err)
		}
		switch value.(type) {
		case types.StreamDict, *types.StreamDict:
			refs = append(refs, entry)
		}
	}
	return refs, nil
}

func pdfDictHasStringEntry(
	context *model.Context, dictionary types.Dict, key string,
) (bool, error) {
	object, ok := dictionary[key]
	if !ok {
		return false, nil
	}
	resolved, err := context.Dereference(object)
	if err != nil {
		return false, fmt.Errorf("dereference PDF dictionary %q: %w", key, err)
	}
	switch resolved.(type) {
	case types.StringLiteral, types.HexLiteral:
		return true, nil
	}
	return false, nil
}

func pdfDictName(context *model.Context, dictionary types.Dict, key string) (string, error) {
	object, ok := dictionary[key]
	if !ok {
		return "", nil
	}
	resolved, err := context.Dereference(object)
	if err != nil {
		return "", fmt.Errorf("dereference PDF dictionary %q: %w", key, err)
	}
	name, ok := resolved.(types.Name)
	if !ok {
		return "", nil
	}
	return name.Value(), nil
}

func pdfStreamDictionary(object types.Object) (*types.StreamDict, bool) {
	switch value := object.(type) {
	case types.StreamDict:
		return &value, true
	case *types.StreamDict:
		return value, true
	case types.ObjectStreamDict:
		return &value.StreamDict, true
	case *types.ObjectStreamDict:
		return &value.StreamDict, true
	case types.XRefStreamDict:
		return &value.StreamDict, true
	case *types.XRefStreamDict:
		return &value.StreamDict, true
	default:
		return nil, false
	}
}

func boundedPDFStream(ctx context.Context, context *model.Context, stream *types.StreamDict, limits PDFLimits, expanded int64) (pdfStreamMeasure, error) {
	if limits.ImageStreams {
		subtype, err := pdfDictName(context, stream.Dict, "Subtype")
		if err != nil {
			return pdfStreamMeasure{}, err
		}
		if subtype == "Image" {
			return pdfStreamMeasure{}, nil
		}
	}
	for _, pipeline := range stream.FilterPipeline {
		switch pipeline.Name {
		case filter.DCT, filter.JBIG2, filter.JPX:
			if limits.TextOnly {
				subtype, err := pdfDictName(context, stream.Dict, "Subtype")
				if err != nil {
					return pdfStreamMeasure{}, err
				}
				if subtype == "Image" {
					return pdfStreamMeasure{}, nil
				}
			}
			if limits.TextOnly || limits.ImageStreams {
				return pdfStreamMeasure{}, ErrPDFUnbounded
			}
			return boundedPDFImage(ctx, context, stream, limits, expanded)
		}
	}
	decoded, err := decodePDFStreamWithinBudget(stream, limits, expanded)
	if err != nil {
		return pdfStreamMeasure{}, err
	}
	decodedBytes := int64(len(decoded))
	return pdfStreamMeasure{decoded: decodedBytes, entry: decodedBytes}, nil
}

// decodePDFStreamWithinBudget decodes a stream's filters under the per-entry
// limit and the remaining cumulative budget. Both limits are checked again
// after decoding because pdfcpu returns preserved raw data unchecked.
func decodePDFStreamWithinBudget(stream *types.StreamDict, limits PDFLimits, expanded int64) ([]byte, error) {
	remaining := limits.MaxExpandedBytes - expanded
	if remaining <= 0 && len(stream.Raw) != 0 {
		return nil, ErrPDFExpandedBytes
	}
	decodeLimit := min(limits.MaxEntryBytes, max(remaining, int64(1)))
	decoded, err := stream.DecodeLengthWithLimit(-1, decodeLimit)
	if errors.Is(err, filter.ErrDecodeLimitExceeded) {
		if limits.MaxEntryBytes <= remaining {
			return nil, ErrPDFEntryBytes
		}
		return nil, ErrPDFExpandedBytes
	}
	if errors.Is(err, filter.ErrUnsupportedFilter) {
		return nil, ErrPDFUnbounded
	}
	if err != nil {
		return nil, fmt.Errorf("decode PDF stream: %w", err)
	}
	decodedBytes := int64(len(decoded))
	if decodedBytes > limits.MaxEntryBytes {
		return nil, ErrPDFEntryBytes
	}
	if decodedBytes > remaining {
		return nil, ErrPDFExpandedBytes
	}
	return decoded, nil
}

func validPDFVersion(version []byte) bool {
	return len(version) == 3 && version[1] == '.' &&
		((version[0] == '1' && version[2] >= '0' && version[2] <= '7') ||
			(version[0] == '2' && version[2] == '0'))
}

func validPDFTableXRef(xref, beforeStartXRef []byte) bool {
	return validPDFTableXRefWithRoot(xref, beforeStartXRef, nil)
}

// A table's own trailer governs it. Linearized files put the first-page
// table and its trailer near the start, and their final trailer may omit
// /Root. When that trailer lies beyond the bounded read, the final trailer
// governs, as it does for an ordinary table. The final trailer must still
// immediately precede startxref, so appended data cannot borrow a trailer.
func validPDFTableXRefWithRoot(xref, beforeStartXRef []byte, inheritedRoot []string) bool {
	position := 0
	line, ok := nextPDFLine(xref, &position)
	if !ok || !bytes.Equal(trimPDFWhitespace(line), []byte("xref")) {
		return false
	}
	end, records, trailer, ok := scanPDFTableXRef(xref, position)
	if !ok {
		return false
	}
	final, ok := finalPDFTrailer(beforeStartXRef)
	if !ok {
		return false
	}
	if _, ok := pdfPositiveInteger(final["Size"]); !ok {
		return false
	}
	if trailer == nil {
		trailer = final
	}
	// A hybrid-reference update may add no table entries and defer to the
	// /XRefStm stream or the /Prev section.
	_, stream := pdfPositiveInteger(trailer["XRefStm"])
	_, previous := pdfPositiveInteger(trailer["Prev"])
	if records == 0 && !stream && !previous {
		return false
	}
	root := trailer["Root"]
	if len(root) == 0 {
		root = inheritedRoot
	}
	size, sizeOK := pdfPositiveInteger(trailer["Size"])
	return validPDFRootReference(root) && sizeOK && end <= size
}

// Scan subsections until the trailer keyword. Return the highest object number
// covered plus one, the number of validated records, and the table's own
// trailer, or nil when the bounded read ends first.
func scanPDFTableXRef(xref []byte, position int) (uint64, int, map[string][]string, bool) {
	end, records := uint64(0), 0
	for {
		start := position
		header, ok := nextNonemptyPDFLine(xref, &position)
		if !ok {
			return end, records, nil, true
		}
		if firstPDFKeyword(header, "trailer") == 0 {
			trailerIndex := start + firstPDFKeyword(xref[start:], "trailer") + len("trailer")
			return end, records, pdfOwnTrailer(xref[trailerIndex:]), true
		}
		// A line cut off by the bounded read is truncation, not a bad header.
		if position == len(xref) && !bytes.ContainsAny(xref[len(xref)-1:], "\r\n") {
			return end, records, nil, true
		}
		if header[0] == '%' {
			continue
		}
		headerFields := bytes.Fields(header)
		if len(headerFields) != 2 {
			return 0, 0, nil, false
		}
		first, firstErr := strconv.ParseUint(string(headerFields[0]), 10, 64)
		count, countErr := strconv.ParseUint(string(headerFields[1]), 10, 64)
		if firstErr != nil || countErr != nil || first > math.MaxUint64-count {
			return 0, 0, nil, false
		}
		end = max(end, first+count)
		for range count {
			record, ok := nextPDFLine(xref, &position)
			if !ok {
				return end, records, nil, true
			}
			if !validPDFXRefRecord(record) {
				if position == len(xref) {
					return end, records, nil, true
				}
				return 0, 0, nil, false
			}
			records++
		}
	}
}

// Parse the dictionary after a table's trailer keyword. It ends at a following
// startxref; that keyword may also appear inside a string or comment. When no
// startxref closes it, the bounded read may end after the dictionary. Return
// nil when no complete dictionary is found, so the final trailer governs.
func pdfOwnTrailer(data []byte) map[string][]string {
	for start := 0; ; {
		index := firstPDFKeyword(data[start:], "startxref")
		if index < 0 {
			break
		}
		if trailer, ok := parsePDFDictionary(data[:start+index]); ok {
			return trailer
		}
		start += index + len("startxref")
	}
	tokens, ok := tokenizePDF(data)
	if !ok {
		return nil
	}
	trailer, _, ok := parsePDFDictionaryTokens(tokens, 0, 0)
	if !ok {
		return nil
	}
	return trailer
}

func validPDFStreamXRef(xref []byte) bool {
	return validPDFStreamXRefWithRoot(xref, nil)
}

func validPDFStreamXRefWithRoot(xref []byte, inheritedRoot []string) bool {
	streamIndex := firstPDFKeyword(xref, "stream")
	if streamIndex < 0 {
		return false
	}
	tokens, ok := tokenizePDF(xref[:streamIndex])
	if !ok || len(tokens) < 5 || tokens[2] != "obj" {
		return false
	}
	objectNumber, err := strconv.ParseUint(tokens[0], 10, 64)
	if err != nil || objectNumber == 0 {
		return false
	}
	generation, err := strconv.ParseUint(tokens[1], 10, 64)
	if err != nil || generation > 65_535 {
		return false
	}
	dictionary, next, ok := parsePDFDictionaryTokens(tokens, 3, 0)
	if !ok || next != len(tokens) {
		return false
	}
	_, sizeOK := pdfPositiveInteger(dictionary["Size"])
	root := dictionary["Root"]
	if len(root) == 0 {
		root = inheritedRoot
	}
	return sizeOK && len(dictionary["Type"]) == 1 && dictionary["Type"][0] == "/XRef" &&
		validPDFRootReference(root) && validPDFWidths(dictionary["W"]) &&
		validPDFStreamLength(dictionary["Length"])
}

// Return the trailer dictionary that immediately precedes startxref. A later
// trailer keyword may appear inside a string, so try earlier ones in turn.
func finalPDFTrailer(data []byte) (map[string][]string, bool) {
	for end := len(data); end > 0; {
		trailerIndex := lastPDFKeyword(data[:end], "trailer")
		if trailerIndex < 0 {
			return nil, false
		}
		if trailer, ok := parsePDFDictionary(data[trailerIndex+len("trailer"):]); ok {
			return trailer, true
		}
		end = trailerIndex
	}
	return nil, false
}

func nextPDFLine(data []byte, position *int) ([]byte, bool) {
	if *position >= len(data) {
		return nil, false
	}
	start := *position
	for *position < len(data) && data[*position] != '\n' && data[*position] != '\r' {
		*position++
	}
	line := data[start:*position]
	if *position < len(data) && data[*position] == '\r' {
		*position++
	}
	if *position < len(data) && data[*position] == '\n' {
		*position++
	}
	return line, true
}

func nextNonemptyPDFLine(data []byte, position *int) ([]byte, bool) {
	for {
		line, ok := nextPDFLine(data, position)
		if !ok {
			return nil, false
		}
		if line = trimPDFWhitespace(line); len(line) != 0 {
			return line, true
		}
	}
}

func validPDFXRefRecord(line []byte) bool {
	fields := bytes.Fields(line)
	if len(fields) != 3 || len(fields[0]) != 10 || len(fields[1]) != 5 || len(fields[2]) != 1 ||
		(fields[2][0] != 'n' && fields[2][0] != 'f') {
		return false
	}
	return decimalBytes(fields[0]) && decimalBytes(fields[1])
}

func decimalBytes(value []byte) bool {
	if len(value) == 0 {
		return false
	}
	for _, char := range value {
		if char < '0' || char > '9' {
			return false
		}
	}
	return true
}

func lastPDFKeyword(data []byte, keyword string) int {
	for end := len(data); end > 0; {
		index := bytes.LastIndex(data[:end], []byte(keyword))
		if index < 0 {
			return -1
		}
		beforeOK := index == 0 || isPDFTokenBoundary(data[index-1])
		after := index + len(keyword)
		afterOK := after == len(data) || isPDFTokenBoundary(data[after])
		if beforeOK && afterOK {
			return index
		}
		end = index
	}
	return -1
}

func firstPDFKeyword(data []byte, keyword string) int {
	for start := 0; start < len(data); {
		relative := bytes.Index(data[start:], []byte(keyword))
		if relative < 0 {
			return -1
		}
		index := start + relative
		beforeOK := index == 0 || isPDFTokenBoundary(data[index-1])
		after := index + len(keyword)
		afterOK := after == len(data) || isPDFTokenBoundary(data[after])
		if beforeOK && afterOK {
			return index
		}
		start = index + 1
	}
	return -1
}

func isPDFTokenBoundary(char byte) bool {
	return isPDFWhitespace(char) || strings.ContainsRune("()<>[]{}/%", rune(char))
}

func tokenizePDF(data []byte) ([]string, bool) {
	tokens := make([]string, 0, 32)
	for position := 0; position < len(data); {
		if len(tokens) >= maxPDFTokens {
			return nil, false
		}
		char := data[position]
		if isPDFWhitespace(char) {
			position++
			continue
		}
		if char == '%' {
			for position < len(data) && data[position] != '\r' && data[position] != '\n' {
				position++
			}
			continue
		}
		if position+1 < len(data) && (string(data[position:position+2]) == "<<" ||
			string(data[position:position+2]) == ">>") {
			tokens = append(tokens, string(data[position:position+2]))
			position += 2
			continue
		}
		if char == '(' {
			start, depth, escaped := position, 0, false
			for ; position < len(data); position++ {
				current := data[position]
				if escaped {
					escaped = false
					continue
				}
				if current == '\\' {
					escaped = true
					continue
				}
				if current == '(' {
					depth++
				} else if current == ')' {
					depth--
					if depth == 0 {
						position++
						break
					}
				}
			}
			if depth != 0 {
				return nil, false
			}
			tokens = append(tokens, string(data[start:position]))
			continue
		}
		if char == '<' {
			start := position
			position++
			for position < len(data) && data[position] != '>' {
				position++
			}
			if position == len(data) {
				return nil, false
			}
			position++
			tokens = append(tokens, string(data[start:position]))
			continue
		}
		if strings.ContainsRune("[]{}", rune(char)) {
			tokens = append(tokens, string(char))
			position++
			continue
		}
		start := position
		if char == '/' {
			position++
		}
		for position < len(data) && !isPDFTokenBoundary(data[position]) {
			position++
		}
		if position == start || (position == start+1 && char == '/') {
			return nil, false
		}
		tokens = append(tokens, string(data[start:position]))
	}
	return tokens, true
}

func parsePDFDictionary(data []byte) (map[string][]string, bool) {
	tokens, ok := tokenizePDF(data)
	if !ok {
		return nil, false
	}
	dictionary, next, ok := parsePDFDictionaryTokens(tokens, 0, 0)
	return dictionary, ok && next == len(tokens)
}

func parsePDFDictionaryTokens(
	tokens []string,
	position int,
	depth int,
) (map[string][]string, int, bool) {
	if depth > 32 || position >= len(tokens) || tokens[position] != "<<" {
		return nil, position, false
	}
	position++
	dictionary := make(map[string][]string)
	for position < len(tokens) && tokens[position] != ">>" {
		key := tokens[position]
		if len(key) < 2 || key[0] != '/' {
			return nil, position, false
		}
		key = key[1:]
		if _, exists := dictionary[key]; exists {
			return nil, position, false
		}
		position++
		valueStart := position
		var ok bool
		position, ok = skipPDFObject(tokens, position, depth+1)
		if !ok {
			return nil, position, false
		}
		dictionary[key] = tokens[valueStart:position]
	}
	if position >= len(tokens) || tokens[position] != ">>" {
		return nil, position, false
	}
	return dictionary, position + 1, true
}

func skipPDFObject(tokens []string, position, depth int) (int, bool) {
	if depth > 32 || position >= len(tokens) {
		return position, false
	}
	switch tokens[position] {
	case "<<":
		_, next, ok := parsePDFDictionaryTokens(tokens, position, depth)
		return next, ok
	case "[":
		position++
		for position < len(tokens) && tokens[position] != "]" {
			var ok bool
			position, ok = skipPDFObject(tokens, position, depth+1)
			if !ok {
				return position, false
			}
		}
		return position + 1, position < len(tokens)
	case ">>", "]":
		return position, false
	default:
		if position+2 < len(tokens) && decimalString(tokens[position]) &&
			decimalString(tokens[position+1]) && tokens[position+2] == "R" {
			return position + 3, true
		}
		return position + 1, true
	}
}

func pdfPositiveInteger(value []string) (uint64, bool) {
	if len(value) != 1 {
		return 0, false
	}
	integer := strings.TrimPrefix(value[0], "+")
	if !decimalString(integer) {
		return 0, false
	}
	parsed, err := strconv.ParseUint(integer, 10, 64)
	return parsed, err == nil && parsed > 0
}

func validPDFRootReference(value []string) bool {
	if len(value) != 3 || value[2] != "R" {
		return false
	}
	objectNumber, objectErr := strconv.ParseUint(value[0], 10, 64)
	generation, generationErr := strconv.ParseUint(value[1], 10, 64)
	return objectErr == nil && objectNumber > 0 && generationErr == nil && generation <= 65_535
}

func validPDFWidths(value []string) bool {
	if len(value) != 5 || value[0] != "[" || value[4] != "]" {
		return false
	}
	total := uint64(0)
	for _, width := range value[1:4] {
		parsed, err := strconv.ParseUint(width, 10, 64)
		if err != nil || parsed > 8 {
			return false
		}
		total += parsed
	}
	return total > 0
}

func validPDFStreamLength(value []string) bool {
	if _, ok := pdfPositiveInteger(value); ok {
		return true
	}
	return validPDFRootReference(value)
}

func decimalString(value string) bool {
	return decimalBytes([]byte(value))
}

func trimPDFWhitespace(value []byte) []byte {
	for len(value) > 0 && isPDFWhitespace(value[0]) {
		value = value[1:]
	}
	for len(value) > 0 && isPDFWhitespace(value[len(value)-1]) {
		value = value[:len(value)-1]
	}
	return value
}

func isPDFWhitespace(char byte) bool {
	return char == 0 || char == '\t' || char == '\n' || char == '\f' || char == '\r' || char == ' '
}

func detectCompoundFormat(reader io.ReaderAt, size int64) (CandidateFormat, error) {
	names, err := compoundDirectoryNames(reader, size)
	if err != nil {
		return CandidateFormat{}, err
	}
	ids := make([]string, 0, 2)
	if names["WordDocument"] {
		ids = append(ids, "doc")
	}
	if names["Workbook"] || names["Book"] {
		ids = append(ids, "xls")
	}
	if names["PowerPoint Document"] {
		ids = append(ids, "ppt")
	}
	if names["__properties_version1.0"] {
		ids = append(ids, "msg")
	}
	if len(ids) != 1 {
		return CandidateFormat{}, errors.New("compound document has missing or ambiguous family markers")
	}
	format, _ := CandidateFormatByID(ids[0])
	return format, nil
}

func compoundDirectoryNames(reader io.ReaderAt, size int64) (map[string]bool, error) {
	const (
		freeSector        = uint32(0xffffffff)
		endOfChain        = uint32(0xfffffffe)
		fatSector         = uint32(0xfffffffd)
		difatSector       = uint32(0xfffffffc)
		maxDIFATSectors   = 1_024
		maxDirectoryBytes = int64(8 << 20)
	)
	if size < 512 {
		return nil, errors.New("compound document header is truncated")
	}
	header := make([]byte, 512)
	if _, err := reader.ReadAt(header, 0); err != nil {
		return nil, fmt.Errorf("read compound document header: %w", err)
	}
	if !bytes.Equal(header[:8], compoundFileMagic) || binary.LittleEndian.Uint16(header[28:30]) != 0xfffe {
		return nil, errors.New("compound document header is invalid")
	}
	sectorShift := binary.LittleEndian.Uint16(header[30:32])
	majorVersion := binary.LittleEndian.Uint16(header[26:28])
	if (majorVersion != 3 || sectorShift != 9) && (majorVersion != 4 || sectorShift != 12) {
		return nil, errors.New("compound document sector size is unsupported")
	}
	sectorSize := int64(1 << sectorShift)
	sectorCount := size/sectorSize - 1
	if sectorCount <= 0 || size%sectorSize != 0 {
		return nil, errors.New("compound document size is invalid")
	}
	fatEntriesPerSector := sectorSize / 4
	maxFATSectors := int((sectorCount + fatEntriesPerSector - 1) / fatEntriesPerSector)
	numFAT := int(binary.LittleEndian.Uint32(header[44:48]))
	firstDirectory := binary.LittleEndian.Uint32(header[48:52])
	firstDIFAT := binary.LittleEndian.Uint32(header[68:72])
	numDIFAT := int(binary.LittleEndian.Uint32(header[72:76]))
	if numFAT <= 0 || numFAT > maxFATSectors || numDIFAT > maxDIFATSectors {
		return nil, errors.New("compound document allocation table exceeds limits")
	}
	fatSectors := make([]uint32, 0, numFAT)
	for offset := 76; offset < 512 && len(fatSectors) < numFAT; offset += 4 {
		sector := binary.LittleEndian.Uint32(header[offset : offset+4])
		if sector != freeSector {
			fatSectors = append(fatSectors, sector)
		}
	}
	seenDIFAT := map[uint32]bool{}
	for i, sector := 0, firstDIFAT; i < numDIFAT; i++ {
		if int64(sector) >= sectorCount || seenDIFAT[sector] {
			return nil, errors.New("compound document DIFAT chain is invalid")
		}
		seenDIFAT[sector] = true
		data, readErr := readCompoundSector(reader, sector, sectorSize, size)
		if readErr != nil {
			return nil, readErr
		}
		for offset := 0; offset < len(data)-4 && len(fatSectors) < numFAT; offset += 4 {
			fatID := binary.LittleEndian.Uint32(data[offset : offset+4])
			if fatID != freeSector {
				fatSectors = append(fatSectors, fatID)
			}
		}
		sector = binary.LittleEndian.Uint32(data[len(data)-4:])
		if i == numDIFAT-1 && sector != endOfChain {
			return nil, errors.New("compound document DIFAT chain does not terminate")
		}
	}
	if len(fatSectors) != numFAT {
		return nil, errors.New("compound document FAT sector count is invalid")
	}
	fat := make([]uint32, 0, int(sectorCount))
	seenFAT := map[uint32]bool{}
	for _, sector := range fatSectors {
		if int64(sector) >= sectorCount || seenFAT[sector] {
			return nil, errors.New("compound document FAT sector list is invalid")
		}
		seenFAT[sector] = true
		data, readErr := readCompoundSector(reader, sector, sectorSize, size)
		if readErr != nil {
			return nil, readErr
		}
		for offset := 0; offset < len(data); offset += 4 {
			fat = append(fat, binary.LittleEndian.Uint32(data[offset:offset+4]))
		}
	}
	if len(fat) < int(sectorCount) {
		return nil, errors.New("compound document FAT is truncated")
	}
	for _, sector := range fatSectors {
		if fat[sector] != fatSector {
			return nil, errors.New("compound document FAT sector is not self-marked")
		}
	}
	for sector := range seenDIFAT {
		if fat[sector] != difatSector {
			return nil, errors.New("compound document DIFAT sector is not self-marked")
		}
	}

	var directory bytes.Buffer
	seenDirectory := map[uint32]bool{}
	for sector := firstDirectory; sector != endOfChain; {
		if int64(sector) >= sectorCount || seenDirectory[sector] || int64(directory.Len())+sectorSize > maxDirectoryBytes {
			return nil, errors.New("compound document directory chain exceeds limits")
		}
		seenDirectory[sector] = true
		data, readErr := readCompoundSector(reader, sector, sectorSize, size)
		if readErr != nil {
			return nil, readErr
		}
		_, _ = directory.Write(data)
		next := fat[sector]
		if next == freeSector || next == fatSector || next == difatSector {
			return nil, errors.New("compound document directory chain is invalid")
		}
		sector = next
	}
	entries := make([]compoundDirectoryEntry, 0, directory.Len()/128)
	rootIndex := -1
	data := directory.Bytes()
	for offset := 0; offset+128 <= len(data); offset += 128 {
		entry := data[offset : offset+128]
		entryType := entry[66]
		if entryType == 0 {
			entries = append(entries, compoundDirectoryEntry{})
			continue
		}
		if entryType != 1 && entryType != 2 && entryType != 5 {
			return nil, errors.New("compound document directory entry type is invalid")
		}
		nameLength := int(binary.LittleEndian.Uint16(entry[64:66]))
		if nameLength < 2 || nameLength > 64 || nameLength%2 != 0 {
			return nil, errors.New("compound document directory name is invalid")
		}
		name, decodeErr := decodeUTF16LE(entry[:nameLength-2])
		if decodeErr != nil || name == "" {
			return nil, errors.New("compound document directory name is invalid")
		}
		entries = append(entries, compoundDirectoryEntry{
			name: name, entryType: entryType,
			left: binary.LittleEndian.Uint32(entry[68:72]), right: binary.LittleEndian.Uint32(entry[72:76]),
			child: binary.LittleEndian.Uint32(entry[76:80]),
		})
		if entryType == 5 {
			if rootIndex != -1 {
				return nil, errors.New("compound document has multiple root entries")
			}
			rootIndex = len(entries) - 1
		}
	}
	if rootIndex < 0 {
		return nil, errors.New("compound document has no root entry")
	}
	names := map[string]bool{}
	seen := map[uint32]bool{}
	stack := []uint32{entries[rootIndex].child}
	for len(stack) > 0 {
		index := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if index == compoundNoStream {
			continue
		}
		if uint64(index) >= uint64(len(entries)) || seen[index] || entries[index].entryType == 0 || entries[index].entryType == 5 {
			return nil, errors.New("compound document root directory tree is invalid")
		}
		seen[index] = true
		entry := entries[index]
		if entry.entryType == 2 {
			names[entry.name] = true
		}
		stack = append(stack, entry.left, entry.right)
	}
	return names, nil
}

func readCompoundSector(reader io.ReaderAt, sector uint32, sectorSize, size int64) ([]byte, error) {
	offset := (int64(sector) + 1) * sectorSize
	if offset < sectorSize || offset > size-sectorSize {
		return nil, errors.New("compound document sector is out of range")
	}
	data := make([]byte, sectorSize)
	if _, err := reader.ReadAt(data, offset); err != nil {
		return nil, fmt.Errorf("read compound document sector: %w", err)
	}
	return data, nil
}

func decodeUTF16LE(data []byte) (string, error) {
	if len(data)%2 != 0 {
		return "", errors.New("odd UTF-16 length")
	}
	runes := make([]rune, 0, len(data)/2)
	for i := 0; i < len(data); i += 2 {
		value := binary.LittleEndian.Uint16(data[i : i+2])
		if value == 0 || value >= 0xd800 && value <= 0xdfff {
			return "", errors.New("unsupported UTF-16 directory name")
		}
		runes = append(runes, rune(value))
	}
	return string(runes), nil
}

func detectZIPFormatContext(ctx context.Context, reader io.ReaderAt, size int64) (CandidateFormat, error) {
	if err := ctx.Err(); err != nil {
		return CandidateFormat{}, err
	}
	reader = contextReaderAt{ctx: ctx, reader: reader}
	if err := validateZIPEndRecord(reader, size); err != nil {
		return CandidateFormat{}, err
	}
	archive, err := zip.NewReader(reader, size)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return CandidateFormat{}, ctxErr
		}
		return CandidateFormat{}, fmt.Errorf("open document ZIP container: %w", err)
	}
	if len(archive.File) > maxZIPEntries {
		return CandidateFormat{}, errors.New("document ZIP container has too many entries")
	}
	names := make(map[string]bool, len(archive.File))
	var expanded uint64
	var mimeValue string
	var contentTypes []byte
	for _, entry := range archive.File {
		if err := ctx.Err(); err != nil {
			return CandidateFormat{}, err
		}
		if err := validateZIPName(entry.Name); err != nil {
			return CandidateFormat{}, err
		}
		if entry.Mode()&os.ModeSymlink != 0 {
			return CandidateFormat{}, errors.New("document ZIP container contains a symlink")
		}
		if entry.Flags&1 != 0 || (entry.Method != zip.Store && entry.Method != zip.Deflate) {
			return CandidateFormat{}, errors.New("document ZIP container uses unsupported encryption or compression")
		}
		if entry.UncompressedSize64 > maxZIPSingleExpandedByte || expanded > maxZIPExpandedBytes-entry.UncompressedSize64 {
			return CandidateFormat{}, errors.New("document ZIP container exceeds expanded-byte limits")
		}
		expanded += entry.UncompressedSize64
		if names[entry.Name] {
			return CandidateFormat{}, errors.New("document ZIP container has duplicate entry names")
		}
		names[entry.Name] = true
		if err := verifyZIPEntryContext(ctx, entry); err != nil {
			return CandidateFormat{}, err
		}
		if entry.Name == "mimetype" {
			value, readErr := readZIPEntryContext(ctx, entry, 256)
			if readErr != nil {
				return CandidateFormat{}, readErr
			}
			mimeValue = string(value)
		}
		if entry.Name == ooxmlContentTypesName {
			value, readErr := readZIPEntryContext(ctx, entry, 2<<20)
			if readErr != nil {
				return CandidateFormat{}, readErr
			}
			contentTypes = value
		}
	}

	var id string
	switch {
	case names["word/document.xml"] && hasOOXMLMainType(contentTypes, "/word/document.xml",
		"application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"):
		id = "docx"
	case names["ppt/presentation.xml"] && hasOOXMLMainType(contentTypes, "/ppt/presentation.xml",
		"application/vnd.openxmlformats-officedocument.presentationml.presentation.main+xml"):
		id = "pptx"
	case names["xl/workbook.xml"] && hasOOXMLMainType(contentTypes, "/xl/workbook.xml",
		"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"):
		id = "xlsx"
	case mimeValue == "application/vnd.oasis.opendocument.text" && names["META-INF/manifest.xml"]:
		id = "odt"
	case mimeValue == "application/vnd.oasis.opendocument.spreadsheet" && names["META-INF/manifest.xml"]:
		id = "ods"
	case mimeValue == "application/vnd.oasis.opendocument.presentation" && names["META-INF/manifest.xml"] && names["content.xml"]:
		id = "odp"
	case mimeValue == "application/epub+zip" && names["META-INF/container.xml"]:
		id = "epub"
	case hasNumbersMarker(names):
		id = "numbers"
	default:
		return CandidateFormat{}, errors.New("zip container is not a supported document format")
	}
	format, _ := CandidateFormatByID(id)
	return format, nil
}

func hasOOXMLMainType(content []byte, partName, contentType string) bool {
	content = bytes.TrimPrefix(content, []byte{0xef, 0xbb, 0xbf})
	if len(content) == 0 || !validXMLDocument(content) {
		return false
	}
	var document struct {
		XMLName   xml.Name `xml:"Types"`
		Overrides []struct {
			PartName    string `xml:"PartName,attr"`
			ContentType string `xml:"ContentType,attr"`
		} `xml:"Override"`
	}
	if err := xml.Unmarshal(content, &document); err != nil ||
		document.XMLName.Space != "http://schemas.openxmlformats.org/package/2006/content-types" {
		return false
	}
	found := false
	for _, override := range document.Overrides {
		if override.PartName != partName {
			continue
		}
		if found || override.ContentType != contentType {
			return false
		}
		found = true
	}
	return found
}

func validateZIPEndRecord(reader io.ReaderAt, size int64) error {
	const maxTail = int64(65_557)
	tailSize := min(size, maxTail)
	tail := make([]byte, tailSize)
	if _, err := reader.ReadAt(tail, size-tailSize); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("read document ZIP end record: %w", err)
	}
	signature := []byte{'P', 'K', 0x05, 0x06}
	offset := bytes.LastIndex(tail, signature)
	if offset < 0 || len(tail)-offset < 22 {
		return errors.New("document ZIP container has no bounded end record")
	}
	record := tail[offset:]
	entries := binary.LittleEndian.Uint16(record[10:12])
	entriesOnDisk := binary.LittleEndian.Uint16(record[8:10])
	centralSize := binary.LittleEndian.Uint32(record[12:16])
	centralOffset := binary.LittleEndian.Uint32(record[16:20])
	commentSize := int(binary.LittleEndian.Uint16(record[20:22]))
	if binary.LittleEndian.Uint16(record[4:6]) != 0 || binary.LittleEndian.Uint16(record[6:8]) != 0 || entriesOnDisk != entries {
		return errors.New("multi-disk document ZIP containers are unsupported")
	}
	if entries == 0xffff || centralSize == 0xffffffff || centralOffset == 0xffffffff ||
		int(entries) > maxZIPEntries || centralSize > maxZIPCentralDirectory {
		return errors.New("document ZIP central directory exceeds limits")
	}
	if int64(centralOffset)+int64(centralSize) > size {
		return errors.New("document ZIP central directory is out of range")
	}
	if len(record) != 22+commentSize {
		return errors.New("document ZIP end record has invalid comment length")
	}
	return nil
}

func validateZIPName(name string) error {
	if name == "" || strings.ContainsRune(name, 0) || strings.ContainsAny(name, "\\:") || strings.HasPrefix(name, "/") {
		return errors.New("document ZIP container has an unsafe entry name")
	}
	clean := path.Clean(name)
	if clean == ".." || strings.HasPrefix(clean, "../") || clean != strings.TrimSuffix(name, "/") {
		return errors.New("document ZIP container has a traversing entry name")
	}
	return nil
}

func readZIPEntryContext(ctx context.Context, entry *zip.File, limit int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit < 0 || entry.UncompressedSize64 > maxZIPSingleExpandedByte || int64(entry.UncompressedSize64) > limit {
		return nil, errors.New("document ZIP marker entry exceeds limit")
	}
	reader, err := entry.Open()
	if err != nil {
		return nil, fmt.Errorf("open document ZIP marker: %w", err)
	}
	defer func() { _ = reader.Close() }()
	value, err := io.ReadAll(io.LimitReader(contextReader{ctx: ctx, reader: reader}, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read document ZIP marker: %w", err)
	}
	if int64(len(value)) > limit {
		return nil, errors.New("document ZIP marker entry exceeds limit")
	}
	return value, nil
}

func verifyZIPEntryContext(ctx context.Context, entry *zip.File) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if entry.UncompressedSize64 > maxZIPSingleExpandedByte {
		return errors.New("document ZIP entry exceeds verification limit")
	}
	reader, err := entry.Open()
	if err != nil {
		return fmt.Errorf("open document ZIP entry: %w", err)
	}
	expectedSize := int64(entry.UncompressedSize64)
	written, readErr := io.Copy(io.Discard, io.LimitReader(contextReader{ctx: ctx, reader: reader}, expectedSize+1))
	closeErr := reader.Close()
	if readErr != nil {
		return readErr
	}
	if closeErr != nil || written != expectedSize {
		return errors.New("document ZIP entry failed bounded verification")
	}
	return nil
}

type contextReaderAt struct {
	ctx    context.Context
	reader io.ReaderAt
}

func (reader contextReaderAt) ReadAt(buffer []byte, offset int64) (int, error) {
	if err := reader.ctx.Err(); err != nil {
		return 0, err
	}
	read, err := reader.reader.ReadAt(buffer, offset)
	if contextErr := reader.ctx.Err(); contextErr != nil {
		return read, contextErr
	}
	return read, err
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (reader contextReader) Read(p []byte) (int, error) {
	if err := reader.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := reader.reader.Read(p)
	if contextErr := reader.ctx.Err(); contextErr != nil {
		return n, contextErr
	}
	return n, err
}

func hasNumbersMarker(names map[string]bool) bool {
	for name := range names {
		if strings.HasPrefix(name, "Index/Tables/") && strings.HasSuffix(name, ".iwa") {
			return true
		}
	}
	return false
}

func detectTextFormat(content []byte, mediaType string) (CandidateFormat, error) {
	if !utf8.Valid(content) || bytes.IndexByte(content, 0) >= 0 {
		return CandidateFormat{}, errors.New("document text is not safe UTF-8")
	}
	candidate, ok := candidateByMediaType(mediaType)
	if !ok || !isTextCandidate(candidate) {
		return CandidateFormat{}, errors.New("document bytes have no supported signature")
	}
	trimmed := bytes.TrimSpace(content)
	switch candidate.ID {
	case "json":
		if len(trimmed) == 0 || !jsontext.Value(trimmed).IsValid() {
			return CandidateFormat{}, errors.New("declared JSON document is invalid")
		}
	case "jsonl":
		for line := range bytes.SplitSeq(trimmed, []byte{'\n'}) {
			if len(bytes.TrimSpace(line)) > 0 && !jsontext.Value(bytes.TrimSpace(line)).IsValid() {
				return CandidateFormat{}, errors.New("declared JSONL document is invalid")
			}
		}
	case "xml":
		if !validXMLDocument(content) {
			return CandidateFormat{}, errors.New("declared XML document is invalid")
		}
	case "csv":
		csvReader := csv.NewReader(bytes.NewReader(content))
		csvReader.FieldsPerRecord = -1
		csvReader.ReuseRecord = true
		records := 0
		for {
			_, readErr := csvReader.Read()
			if errors.Is(readErr, io.EOF) {
				break
			}
			if readErr != nil {
				return CandidateFormat{}, errors.New("declared CSV document is invalid")
			}
			records++
		}
		if records == 0 {
			return CandidateFormat{}, errors.New("declared CSV document is invalid")
		}
	case "latex":
		if !bytes.Contains(content, []byte(`\documentclass`)) && !bytes.Contains(content, []byte(`\begin{document}`)) {
			return CandidateFormat{}, errors.New("declared LaTeX document has no document marker")
		}
	case "eml":
		message, err := mail.ReadMessage(bytes.NewReader(content))
		if err != nil || message.Header.Get("From") == "" || message.Header.Get("Date") == "" {
			return CandidateFormat{}, errors.New("declared EML document lacks required message headers")
		}
	case "yaml":
		if len(trimmed) == 0 || (!bytes.HasPrefix(trimmed, []byte("---")) && !bytes.Contains(trimmed, []byte(": "))) {
			return CandidateFormat{}, errors.New("declared YAML document has no structural marker")
		}
	}
	return candidate, nil
}

func validXMLDocument(content []byte) bool {
	content = bytes.TrimPrefix(content, []byte{0xef, 0xbb, 0xbf})
	decoder := xml.NewDecoder(bytes.NewReader(content))
	depth := 0
	roots := 0
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return roots == 1 && depth == 0
		}
		if err != nil {
			return false
		}
		switch value := token.(type) {
		case xml.StartElement:
			if depth == 0 {
				roots++
				if roots > 1 {
					return false
				}
			}
			depth++
		case xml.EndElement:
			depth--
			if depth < 0 {
				return false
			}
		case xml.CharData:
			if depth == 0 && len(bytes.TrimSpace(value)) != 0 {
				return false
			}
		}
	}
}

func isTextCandidate(candidate CandidateFormat) bool {
	switch candidate.Family {
	case "text", "structured", "source", "mail", "spreadsheet":
		return candidate.ID != "mhtml" && candidate.ID != "msg" && candidate.ID != "xls" && candidate.ID != "xlsx" && candidate.ID != "ods" && candidate.ID != "numbers"
	default:
		return false
	}
}

func candidateByMediaType(mediaType string) (CandidateFormat, bool) {
	for _, candidate := range candidateFormats {
		if candidate.MediaType == mediaType {
			return candidate, true
		}
	}
	return CandidateFormat{}, false
}

func readPrefix(reader io.ReaderAt, size, limit int64) ([]byte, error) {
	length := min(size, limit)
	buffer := make([]byte, length)
	read, err := reader.ReadAt(buffer, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("read document signature: %w", err)
	}
	if int64(read) != length {
		return nil, errors.New("document bytes changed during signature read")
	}
	return buffer, nil
}

// UnlockPDF decrypts a bounded copy and returns the password that opened it.
func UnlockPDF(ctx context.Context, data []byte, passwords []string, maxBytes int64) ([]byte, string, error) {
	for _, password := range pdfPasswordCandidates(passwords) {
		output, err := DecryptPDF(ctx, data, password, maxBytes)
		if err == nil {
			return output, password, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		if errors.Is(err, pdfcpu.ErrWrongPassword) {
			continue
		}
		// A rejected candidate must not prevent trying the remaining passwords.
		if _, invalid := errors.AsType[stringprep.Error](err); invalid || !utf8.ValidString(password) {
			continue
		}
		return nil, "", fmt.Errorf("decrypt PDF: %w", err)
	}
	return nil, "", ErrPDFEncrypted
}

// pdfPasswordCandidates adds the PDFDocEncoding bytes that legacy RC4 and AES-128 handlers compare.
func pdfPasswordCandidates(passwords []string) []string {
	candidates := []string{""}
	for _, password := range passwords {
		candidates = append(candidates, password)
		encoded := make([]byte, 0, len(password))
		for _, character := range password {
			if value, ok := pdfDocBytes()[character]; ok {
				encoded = append(encoded, value)
			}
		}
		if len(encoded) == utf8.RuneCountInString(password) && string(encoded) != password {
			candidates = append(candidates, string(encoded))
		}
	}
	return candidates
}

// pdfDocBytes inverts pdfcpu's PDFDocEncoding decoder, which unescapes a lone backslash away.
var pdfDocBytes = sync.OnceValue(func() map[rune]byte {
	encoding := map[rune]byte{'\\': '\\'}
	for value := range 256 {
		decoded, err := types.HexLiteralToString(types.NewHexLiteral([]byte{byte(value)}))
		if character, size := utf8.DecodeRuneInString(decoded); err == nil && size == len(decoded) && character != utf8.RuneError {
			encoding[character] = byte(value)
		}
	}
	return encoding
})

// DecryptPDF decrypts once with the password selected by local inspection.
func DecryptPDF(ctx context.Context, data []byte, password string, maxBytes int64) ([]byte, error) {
	configuration := pdfConfiguration(len(data), PDFLimits{MaxExpandedBytes: maxBytes, MaxEntryBytes: maxBytes})
	configuration.UserPW, configuration.OwnerPW = password, password
	configuration.Eol = types.EolLF
	output := pdfOutput{limit: maxBytes}
	err := api.Decrypt(ctx, bytes.NewReader(data), &output, configuration)
	if errors.Is(err, filter.ErrDecodeLimitExceeded) {
		err = ErrPDFExpandedBytes
	}
	if err != nil {
		clear(output.buffer.Bytes())
		return nil, err
	}
	return output.buffer.Bytes(), nil
}

// Reject overflow before retaining decrypted output.
type pdfOutput struct {
	buffer bytes.Buffer
	limit  int64
}

func (output *pdfOutput) Write(data []byte) (int, error) {
	if int64(len(data)) > output.limit-int64(output.buffer.Len()) {
		return 0, ErrPDFExpandedBytes
	}
	_, _ = output.buffer.Write(data) // bytes.Buffer.Write always returns a nil error.
	return len(data), nil
}
