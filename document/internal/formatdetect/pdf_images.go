package formatdetect

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/pdfcpu/pdfcpu/pkg/filter"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

// Default-mode inspection admits JPEG, JBIG2 and JPEG 2000 image streams by
// their declared decoded raster. Each image must fit the per-entry limit. The
// distinct images of one document share an allowance of four bytes for each
// pixel of document.MaxPagePixels per page (a 600 DPI A4 CMYK page), capped so
// a long document cannot declare more than 16 GiB of image samples.
const (
	pdfImageRasterBytesPerPage int64 = 160_000_000
	maxPDFImageRasterBytes     int64 = 16 << 30
	imageHeaderCheckInterval         = 4096
)

// errPDFImageHeader marks an image codestream or dictionary that is invalid
// or truncated. Callers report it as malformed input.
var errPDFImageHeader = errors.New("PDF image header is malformed")

// pdfStreamMeasure is one stream's contribution to PDFMeasurements. decoded
// counts the bytes Docbank decoded locally; entry is the larger of that and
// an admitted image's declared raster; raster is that declared raster.
type pdfStreamMeasure struct {
	decoded, entry, raster int64
}

type pdfImageRaster struct {
	width, height, bytes int64
}

// boundedPDFImage measures a default-mode image stream whose pipeline names an
// opaque image codec. It decodes only the general-purpose filters before the
// codec and bounds the codec output from its header.
func boundedPDFImage(ctx context.Context, pdf *model.Context, stream *types.StreamDict, limits PDFLimits, expanded int64) (pdfStreamMeasure, error) {
	subtype, err := pdfDictName(pdf, stream.Dict, "Subtype")
	if err != nil {
		return pdfStreamMeasure{}, err
	}
	if subtype != "Image" {
		return pdfStreamMeasure{}, fmt.Errorf("opaque codec on a /%s stream: %w", subtype, ErrPDFUnbounded)
	}
	pipeline := stream.FilterPipeline
	last := len(pipeline) - 1
	codec := pipeline[last].Name
	var raster func(context.Context, []byte) (pdfImageRaster, error)
	switch codec {
	case filter.DCT:
		raster = jpegRaster
	case filter.JBIG2:
		raster = jbig2Raster
	case filter.JPX:
		raster = jpxRaster
	default:
		return pdfStreamMeasure{}, fmt.Errorf("%s after the image codec: %w", codec, ErrPDFUnbounded)
	}
	for _, prefix := range pipeline[:last] {
		if !pdfImagePrefixFilter(prefix.Name) {
			return pdfStreamMeasure{}, fmt.Errorf("%s before the image codec: %w", prefix.Name, ErrPDFUnbounded)
		}
	}
	// A fresh dictionary without Content decodes only the prefix filters.
	// Cached Content would hold the full pipeline's output.
	outer := types.StreamDict{Dict: stream.Dict, Raw: stream.Raw, FilterPipeline: pipeline[:last]}
	codestream, err := decodePDFStreamWithinBudget(&outer, limits, expanded)
	if err != nil {
		return pdfStreamMeasure{}, err
	}
	if codec == filter.JBIG2 {
		if err := checkJBIG2Globals(ctx, pdf, stream, last, limits); err != nil {
			return pdfStreamMeasure{}, err
		}
	}
	image, err := raster(ctx, codestream)
	if err != nil {
		return pdfStreamMeasure{}, err
	}
	if err := pdfImageDimension(pdf, stream.Dict, "Width", image.width); err != nil {
		return pdfStreamMeasure{}, err
	}
	if err := pdfImageDimension(pdf, stream.Dict, "Height", image.height); err != nil {
		return pdfStreamMeasure{}, err
	}
	if image.bytes > limits.MaxEntryBytes {
		return pdfStreamMeasure{}, fmt.Errorf("%s raster of %d bytes: %w", codec, image.bytes, ErrPDFEntryBytes)
	}
	decoded := int64(len(codestream))
	return pdfStreamMeasure{decoded: decoded, entry: max(decoded, image.bytes), raster: image.bytes}, nil
}

// pdfImagePrefixFilter lists the filters Docbank decodes before an image
// codec. It is explicit so a dependency upgrade cannot widen admission.
func pdfImagePrefixFilter(name string) bool {
	switch name {
	case filter.ASCII85, filter.ASCIIHex, filter.RunLength, filter.LZW, filter.Flate:
		return true
	default:
		return false
	}
}

// pdfImageDimension requires a positive integer /Width or /Height equal to
// the codec header. ISO 32000-1 Table 89 requires both entries on every image.
func pdfImageDimension(pdf *model.Context, dictionary types.Dict, key string, want int64) error {
	value, _, err := pdf.DereferenceIntegerEntry(dictionary, key)
	if err != nil {
		return fmt.Errorf("%w: image /%s: %w", errPDFImageHeader, key, err)
	}
	if value == nil || int64(*value) <= 0 {
		return fmt.Errorf("%w: image /%s is not a positive integer", errPDFImageHeader, key)
	}
	if int64(*value) != want {
		return fmt.Errorf("%w: image /%s %d does not match the codestream's %d", errPDFImageHeader, key, int64(*value), want)
	}
	return nil
}

// jpegRaster reads the first frame header of a JPEG codestream and returns
// the size of its full-grid 8-bit sample array. It admits baseline, extended
// sequential and progressive Huffman frames with 8-bit precision and one,
// three or four components. Other well-formed frames return ErrPDFUnbounded;
// invalid or truncated input returns errPDFImageHeader.
//
// The walker skips whole marker segments before the frame, so data inside an
// APP1 thumbnail cannot be mistaken for the frame. It never allocates from
// declared sizes.
func jpegRaster(ctx context.Context, data []byte) (pdfImageRaster, error) {
	if len(data) < 2 || data[0] != 0xFF || data[1] != 0xD8 {
		return pdfImageRaster{}, fmt.Errorf("%w: JPEG does not start with SOI", errPDFImageHeader)
	}
	position := 2
	for markers := 1; ; markers++ {
		if markers%imageHeaderCheckInterval == 0 {
			if err := ctx.Err(); err != nil {
				return pdfImageRaster{}, err
			}
		}
		if position >= len(data) || data[position] != 0xFF {
			return pdfImageRaster{}, fmt.Errorf("%w: JPEG marker expected at offset %d", errPDFImageHeader, position)
		}
		for position < len(data) && data[position] == 0xFF {
			position++
		}
		if position >= len(data) {
			return pdfImageRaster{}, fmt.Errorf("%w: JPEG ends inside a marker", errPDFImageHeader)
		}
		code := data[position]
		position++
		switch {
		case code == 0xC0 || code == 0xC1 || code == 0xC2:
			return jpegFrameRaster(code, data[position:])
		case code >= 0xE0 && code <= 0xEF, code == 0xFE, code == 0xDB, code == 0xC4, code == 0xDD, code == 0xCC:
			segment, err := jpegSegmentLength(data[position:])
			if err != nil {
				return pdfImageRaster{}, fmt.Errorf("%w: JPEG marker 0x%02X", err, code)
			}
			position += segment
		case code == 0xC3 || code >= 0xC5 && code <= 0xCB || code >= 0xCD && code <= 0xCF,
			code == 0xDE, code == 0xDF, code >= 0xF0 && code <= 0xFD:
			return pdfImageRaster{}, fmt.Errorf("JPEG frame marker 0x%02X: %w", code, ErrPDFUnbounded)
		default:
			return pdfImageRaster{}, fmt.Errorf("%w: JPEG marker 0x%02X before the frame header", errPDFImageHeader, code)
		}
	}
}

// jpegSegmentLength returns the length of the segment at the start of data,
// including its two length bytes, after checking that the segment fits.
func jpegSegmentLength(data []byte) (int, error) {
	if len(data) < 2 {
		return 0, fmt.Errorf("%w: truncated segment length", errPDFImageHeader)
	}
	length := int(binary.BigEndian.Uint16(data))
	if length < 2 || length > len(data) {
		return 0, fmt.Errorf("%w: segment length %d with %d bytes left", errPDFImageHeader, length, len(data))
	}
	return length, nil
}

// jpegFrameRaster validates one SOF0, SOF1 or SOF2 segment. All malformed
// checks run before the subset checks, so an invalid frame never reports
// ErrPDFUnbounded.
func jpegFrameRaster(code byte, data []byte) (pdfImageRaster, error) {
	length, err := jpegSegmentLength(data)
	if err != nil {
		return pdfImageRaster{}, fmt.Errorf("%w: JPEG frame header", err)
	}
	if length < 8 {
		return pdfImageRaster{}, fmt.Errorf("%w: JPEG frame header length %d", errPDFImageHeader, length)
	}
	precision := data[2]
	height := int64(binary.BigEndian.Uint16(data[3:]))
	width := int64(binary.BigEndian.Uint16(data[5:]))
	components := int(data[7])
	if length != 8+3*components {
		return pdfImageRaster{}, fmt.Errorf("%w: JPEG frame header length %d for %d components", errPDFImageHeader, length, components)
	}
	if components == 0 {
		return pdfImageRaster{}, fmt.Errorf("%w: JPEG frame has no components", errPDFImageHeader)
	}
	var seen [256]bool
	for index := range components {
		component := data[8+3*index:]
		horizontal, vertical, table := component[1]>>4, component[1]&0x0F, component[2]
		if seen[component[0]] || horizontal < 1 || horizontal > 4 || vertical < 1 || vertical > 4 || table > 3 {
			return pdfImageRaster{}, fmt.Errorf("%w: JPEG frame component %d", errPDFImageHeader, index)
		}
		seen[component[0]] = true
	}
	if precision != 8 && (code == 0xC0 || precision != 12) {
		return pdfImageRaster{}, fmt.Errorf("%w: JPEG frame precision %d", errPDFImageHeader, precision)
	}
	if width == 0 {
		return pdfImageRaster{}, fmt.Errorf("%w: JPEG frame width is zero", errPDFImageHeader)
	}
	switch {
	case precision != 8:
		return pdfImageRaster{}, fmt.Errorf("JPEG frame precision %d: %w", precision, ErrPDFUnbounded)
	case height == 0:
		return pdfImageRaster{}, fmt.Errorf("JPEG height defined by a later DNL marker: %w", ErrPDFUnbounded)
	case components != 1 && components != 3 && components != 4:
		return pdfImageRaster{}, fmt.Errorf("JPEG frame with %d components: %w", components, ErrPDFUnbounded)
	}
	// 65535 × 65535 × 4 fits in int64, so the product cannot overflow.
	return pdfImageRaster{width: width, height: height, bytes: width * height * int64(components)}, nil
}

// JBIG2 segment types (ITU-T T.88 section 7.3) that inspection recognizes.
const (
	jbig2SymbolDictionary  = 0
	jbig2PatternDictionary = 16
	jbig2PageInformation   = 48
	jbig2EndOfPage         = 49
	jbig2EndOfStripe       = 50
	jbig2EndOfFile         = 51
	jbig2Profiles          = 52
	jbig2Tables            = 53
	jbig2Extension         = 62
	jbig2UnknownLength     = 0xFFFFFFFF
)

// jbig2Region reports whether a segment type is a region segment, whose data
// starts with the region's width, height and position.
func jbig2Region(kind byte) bool {
	switch kind {
	case 4, 6, 7, 20, 22, 23, 36, 38, 39, 40, 42, 43:
		return true
	default:
		return false
	}
}

// jbig2Raster walks every segment header of an embedded JBIG2 stream (ISO
// 32000-1 section 7.4.7) and returns the size of its one-bit page raster with
// byte-aligned rows. The stream must hold one page information segment, before
// any region, and each region must be no wider or taller than the page.
// Dictionary segments may precede the page; the dictionaries in /JBIG2Globals
// are a separate stream that inspection decodes like any other.
//
// A page of unknown height, a segment of unknown length, a region larger than
// the page and a segment type outside T.88 return ErrPDFUnbounded. Invalid or
// truncated input returns errPDFImageHeader. Symbol and pattern dictionary
// contents are coded data that inspection does not decode.
func jbig2Raster(ctx context.Context, data []byte) (pdfImageRaster, error) {
	var page pdfImageRaster
	position := 0
	for segments := 1; position < len(data); segments++ {
		if segments%imageHeaderCheckInterval == 0 {
			if err := ctx.Err(); err != nil {
				return pdfImageRaster{}, err
			}
		}
		kind, body, next, err := jbig2Segment(data, position)
		if err != nil {
			return pdfImageRaster{}, err
		}
		switch {
		case kind == jbig2PageInformation:
			if page.width != 0 {
				return pdfImageRaster{}, fmt.Errorf("%w: JBIG2 stream has a second page information segment", errPDFImageHeader)
			}
			if page, err = jbig2PageRaster(body); err != nil {
				return pdfImageRaster{}, err
			}
		case jbig2Region(kind):
			if page.width == 0 {
				return pdfImageRaster{}, fmt.Errorf("%w: JBIG2 region segment before the page information", errPDFImageHeader)
			}
			if len(body) < 17 {
				return pdfImageRaster{}, fmt.Errorf("%w: JBIG2 region segment of %d bytes", errPDFImageHeader, len(body))
			}
			width, height := int64(binary.BigEndian.Uint32(body)), int64(binary.BigEndian.Uint32(body[4:]))
			if width > page.width || height > page.height {
				return pdfImageRaster{}, fmt.Errorf("JBIG2 %dx%d region on a %dx%d page: %w", width, height, page.width, page.height, ErrPDFUnbounded)
			}
		case kind == jbig2EndOfPage || kind == jbig2EndOfStripe || kind == jbig2EndOfFile:
			if page.width == 0 {
				return pdfImageRaster{}, fmt.Errorf("%w: JBIG2 segment type %d before the page information", errPDFImageHeader, kind)
			}
		case kind == jbig2SymbolDictionary, kind == jbig2PatternDictionary, kind == jbig2Profiles,
			kind == jbig2Tables, kind == jbig2Extension:
		default:
			return pdfImageRaster{}, fmt.Errorf("JBIG2 segment type %d: %w", kind, ErrPDFUnbounded)
		}
		position = next
	}
	if page.width == 0 {
		return pdfImageRaster{}, fmt.Errorf("%w: JBIG2 stream has no page information segment", errPDFImageHeader)
	}
	return page, nil
}

// checkJBIG2Globals walks the segment headers of the /JBIG2Globals stream a
// JBIG2 image names. Decoders read these segments before the image's own, so
// they may hold only dictionaries, tables, profiles and extensions; a page,
// region, or end marker there would escape jbig2Raster's checks. It reads
// /DecodeParms from the stream dictionary because pdfcpu drops the entry for
// some filter arrays. InspectPDF charges the globals stream to the cumulative
// budget once as its own entry, so this check decodes it against the limits
// alone; charging it again here would make admission depend on object order.
func checkJBIG2Globals(ctx context.Context, pdf *model.Context, stream *types.StreamDict, last int, limits PDFLimits) error {
	malformed := func(detail string) error {
		return fmt.Errorf("%w: JBIG2 %s", errPDFImageHeader, detail)
	}
	object, ok := stream.Dict["DecodeParms"]
	if !ok {
		return nil
	}
	resolved, err := pdf.Dereference(object)
	if err != nil {
		return fmt.Errorf("%w: JBIG2 /DecodeParms: %w", errPDFImageHeader, err)
	}
	if array, ok := resolved.(types.Array); ok {
		if len(array) != len(stream.FilterPipeline) {
			return malformed("/DecodeParms does not match /Filter")
		}
		if resolved, err = pdf.Dereference(array[last]); err != nil {
			return fmt.Errorf("%w: JBIG2 /DecodeParms: %w", errPDFImageHeader, err)
		}
	}
	var parameters types.Dict
	switch value := resolved.(type) {
	case nil:
		return nil
	case types.Dict:
		parameters = value
	default:
		return malformed("/DecodeParms is not a dictionary")
	}
	reference, ok := parameters["JBIG2Globals"]
	if !ok {
		return nil
	}
	resolved, err = pdf.Dereference(reference)
	if err != nil {
		return fmt.Errorf("%w: /JBIG2Globals: %w", errPDFImageHeader, err)
	}
	globals, ok := pdfStreamDictionary(resolved)
	if !ok {
		return malformed("/JBIG2Globals is not a stream")
	}
	data, err := decodePDFStreamWithinBudget(globals, limits, 0)
	if err != nil {
		return err
	}
	for position, segments := 0, 1; position < len(data); segments++ {
		if segments%imageHeaderCheckInterval == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		kind, _, next, err := jbig2Segment(data, position)
		if err != nil {
			return err
		}
		switch kind {
		case jbig2SymbolDictionary, jbig2PatternDictionary, jbig2Profiles, jbig2Tables, jbig2Extension:
		default:
			return fmt.Errorf("JBIG2 global segment type %d: %w", kind, ErrPDFUnbounded)
		}
		position = next
	}
	return nil
}

// jbig2Segment parses the segment header at position (T.88 section 7.2) and
// returns the segment type, its data and the offset of the next segment.
func jbig2Segment(data []byte, position int) (byte, []byte, int, error) {
	truncated := func() error {
		return fmt.Errorf("%w: JBIG2 segment header at offset %d is truncated", errPDFImageHeader, position)
	}
	rest := data[position:]
	if len(rest) < 6 {
		return 0, nil, 0, truncated()
	}
	number := binary.BigEndian.Uint32(rest)
	flags := rest[4]
	kind := flags & 0x3F
	offset := 5
	// The referred-to count is the top three bits of one byte, or of a
	// four-byte field when they are all set; five and six are reserved.
	referred := int64(rest[offset] >> 5)
	switch referred {
	case 5, 6:
		return 0, nil, 0, fmt.Errorf("%w: JBIG2 referred-to segment count %d", errPDFImageHeader, referred)
	case 7:
		if len(rest) < offset+4 {
			return 0, nil, 0, truncated()
		}
		referred = int64(binary.BigEndian.Uint32(rest[offset:]) & 0x1FFFFFFF)
		offset += 4 + int((referred+8)/8)
	default:
		offset++
	}
	numberSize := int64(4)
	switch {
	case number <= 256:
		numberSize = 1
	case number <= 65536:
		numberSize = 2
	}
	pageSize := 1
	if flags&0x40 != 0 {
		pageSize = 4
	}
	end := int64(offset) + referred*numberSize + int64(pageSize) + 4
	if end > int64(len(rest)) {
		return 0, nil, 0, truncated()
	}
	length := binary.BigEndian.Uint32(rest[end-4:])
	if length == jbig2UnknownLength {
		return 0, nil, 0, fmt.Errorf("JBIG2 segment of unknown length: %w", ErrPDFUnbounded)
	}
	if int64(length) > int64(len(rest))-end {
		return 0, nil, 0, fmt.Errorf("%w: JBIG2 segment data of %d bytes with %d left", errPDFImageHeader, length, int64(len(rest))-end)
	}
	next := position + int(end) + int(length)
	return kind, rest[end : end+int64(length)], next, nil
}

// jbig2PageRaster reads a page information segment (T.88 section 7.4.8).
func jbig2PageRaster(body []byte) (pdfImageRaster, error) {
	if len(body) != 19 {
		return pdfImageRaster{}, fmt.Errorf("%w: JBIG2 page information of %d bytes", errPDFImageHeader, len(body))
	}
	width, height := binary.BigEndian.Uint32(body), binary.BigEndian.Uint32(body[4:])
	switch {
	case width == 0 || height == 0:
		return pdfImageRaster{}, fmt.Errorf("%w: JBIG2 page is %dx%d", errPDFImageHeader, width, height)
	case height == jbig2UnknownLength:
		return pdfImageRaster{}, fmt.Errorf("JBIG2 page height set by end-of-stripe segments: %w", ErrPDFUnbounded)
	}
	// (2^32 / 8) × 2^32 is 2^61, so the product cannot overflow.
	return pdfImageRaster{width: int64(width), height: int64(height), bytes: (int64(width) + 7) / 8 * int64(height)}, nil
}

// JPEG 2000 markers and boxes (ITU-T T.800 annexes A and I).
var (
	jp2Signature  = []byte{0, 0, 0, 0x0C, 'j', 'P', ' ', ' ', 0x0D, 0x0A, 0x87, 0x0A}
	jpxCodestream = []byte{0xFF, 0x4F, 0xFF, 0x51}
)

const jpxMaxComponents = 4

// jpxPalette is what a JP2 palette (pclr) box adds to the decoded image: the
// output channels it maps index components to, their bytes per sample, and
// their widest precision.
type jpxPalette struct {
	channels, widest int
	bytes            int64
}

// jpxRaster returns the size of the full-grid decoded sample array that a
// JPEG 2000 stream declares: width × height × the sum of each component's
// bytes per sample. The stream is either a bare codestream or a JP2-family
// file, whose boxes are skipped whole until the first contiguous codestream
// box. The SIZ marker that must follow SOC supplies the size; subsampled
// components count at full resolution because PDF readers upsample them. A
// palette in the JP2 header adds its output channels on top of every
// codestream component, which over-counts the index component it replaces.
//
// Precision above 16 bits and more than four components or palette channels
// return ErrPDFUnbounded. Invalid or truncated input returns
// errPDFImageHeader.
func jpxRaster(ctx context.Context, data []byte) (pdfImageRaster, error) {
	if bytes.HasPrefix(data, jpxCodestream[:2]) {
		return jpxSizeRaster(data, jpxPalette{})
	}
	if !bytes.HasPrefix(data, jp2Signature) {
		return pdfImageRaster{}, fmt.Errorf("%w: JPEG 2000 stream starts with neither a codestream nor a JP2 signature", errPDFImageHeader)
	}
	var palette jpxPalette
	rest := data[len(jp2Signature):]
	for boxes := 1; ; boxes++ {
		if boxes%imageHeaderCheckInterval == 0 {
			if err := ctx.Err(); err != nil {
				return pdfImageRaster{}, err
			}
		}
		if len(rest) == 0 {
			return pdfImageRaster{}, fmt.Errorf("%w: JP2 file ends before a codestream box", errPDFImageHeader)
		}
		kind, payload, next, err := jp2NextBox(rest)
		if err != nil {
			return pdfImageRaster{}, err
		}
		switch kind {
		case "jp2c":
			return jpxSizeRaster(payload, palette)
		case "jp2h":
			if palette, err = jp2HeaderPalette(payload); err != nil {
				return pdfImageRaster{}, err
			}
		}
		rest = next
	}
}

// jp2NextBox splits the box at the start of data (T.800 section I.4) into its
// type and payload, and returns the bytes after it.
func jp2NextBox(data []byte) (string, []byte, []byte, error) {
	if len(data) < 8 {
		return "", nil, nil, fmt.Errorf("%w: JP2 box header of %d bytes", errPDFImageHeader, len(data))
	}
	length, header := uint64(binary.BigEndian.Uint32(data)), uint64(8)
	switch length {
	case 0:
		length = uint64(len(data))
	case 1:
		if len(data) < 16 {
			return "", nil, nil, fmt.Errorf("%w: JP2 extended box header of %d bytes", errPDFImageHeader, len(data))
		}
		length, header = binary.BigEndian.Uint64(data[8:]), 16
	}
	if length < header || length > uint64(len(data)) {
		return "", nil, nil, fmt.Errorf("%w: JP2 box length %d with %d bytes left", errPDFImageHeader, length, len(data))
	}
	return string(data[4:8]), data[header:length], data[length:], nil
}

// jp2HeaderPalette reads the palette box, if any, among the JP2 header
// box's children (T.800 section I.5.3.4).
func jp2HeaderPalette(data []byte) (jpxPalette, error) {
	var palette jpxPalette
	for len(data) > 0 {
		kind, payload, next, err := jp2NextBox(data)
		if err != nil {
			return jpxPalette{}, err
		}
		data = next
		if kind != "pclr" {
			continue
		}
		if palette.channels != 0 {
			return jpxPalette{}, fmt.Errorf("%w: JP2 header has a second palette", errPDFImageHeader)
		}
		if len(payload) < 3 || payload[2] == 0 || len(payload) < 3+int(payload[2]) {
			return jpxPalette{}, fmt.Errorf("%w: JP2 palette header of %d bytes", errPDFImageHeader, len(payload))
		}
		palette.channels = int(payload[2])
		for _, depth := range payload[3 : 3+palette.channels] {
			precision := int(depth&0x7F) + 1
			if precision > 38 {
				return jpxPalette{}, fmt.Errorf("%w: JP2 palette precision %d", errPDFImageHeader, precision)
			}
			palette.widest = max(palette.widest, precision)
			palette.bytes += int64(precision+7) / 8
		}
	}
	return palette, nil
}

// jpxSizeRaster reads SOC and the SIZ marker segment at the start of a
// codestream and adds the palette's channels. All malformed checks run before
// the subset checks.
func jpxSizeRaster(data []byte, palette jpxPalette) (pdfImageRaster, error) {
	if !bytes.HasPrefix(data, jpxCodestream) {
		return pdfImageRaster{}, fmt.Errorf("%w: JPEG 2000 codestream does not start with SOC and SIZ", errPDFImageHeader)
	}
	length, err := jpegSegmentLength(data[4:])
	if err != nil {
		return pdfImageRaster{}, fmt.Errorf("%w: JPEG 2000 SIZ marker", err)
	}
	if length < 41 {
		return pdfImageRaster{}, fmt.Errorf("%w: JPEG 2000 SIZ length %d", errPDFImageHeader, length)
	}
	siz := data[4 : 4+length]
	field := func(index int) uint32 { return binary.BigEndian.Uint32(siz[4+4*index:]) }
	xSize, ySize, xOffset, yOffset := field(0), field(1), field(2), field(3)
	xTile, yTile, xTileOffset, yTileOffset := field(4), field(5), field(6), field(7)
	components := int(binary.BigEndian.Uint16(siz[36:]))
	if components == 0 || length != 38+3*components {
		return pdfImageRaster{}, fmt.Errorf("%w: JPEG 2000 SIZ length %d for %d components", errPDFImageHeader, length, components)
	}
	if xSize <= xOffset || ySize <= yOffset || xTile == 0 || yTile == 0 ||
		xTileOffset > xOffset || yTileOffset > yOffset ||
		uint64(xTileOffset)+uint64(xTile) <= uint64(xOffset) || uint64(yTileOffset)+uint64(yTile) <= uint64(yOffset) {
		return pdfImageRaster{}, fmt.Errorf("%w: JPEG 2000 image or tile grid is empty", errPDFImageHeader)
	}
	sampleBytes, widest := int64(0), 0
	for index := range components {
		component := siz[38+3*index:]
		precision := int(component[0]&0x7F) + 1
		if precision > 38 || component[1] == 0 || component[2] == 0 {
			return pdfImageRaster{}, fmt.Errorf("%w: JPEG 2000 component %d", errPDFImageHeader, index)
		}
		widest = max(widest, precision)
		sampleBytes += int64(precision+7) / 8
	}
	sampleBytes += palette.bytes
	widest = max(widest, palette.widest)
	switch {
	case components > jpxMaxComponents:
		return pdfImageRaster{}, fmt.Errorf("JPEG 2000 image with %d components: %w", components, ErrPDFUnbounded)
	case palette.channels > jpxMaxComponents:
		return pdfImageRaster{}, fmt.Errorf("JPEG 2000 palette with %d channels: %w", palette.channels, ErrPDFUnbounded)
	case widest > 16:
		return pdfImageRaster{}, fmt.Errorf("JPEG 2000 precision %d: %w", widest, ErrPDFUnbounded)
	}
	width, height := int64(xSize-xOffset), int64(ySize-yOffset)
	// Each dimension is below 2^32 and sampleBytes is one to sixteen, so the
	// product can exceed int64; saturate instead of overflowing.
	raster := int64(math.MaxInt64)
	if width <= math.MaxInt64/sampleBytes/height {
		raster = width * height * sampleBytes
	}
	return pdfImageRaster{width: width, height: height, bytes: raster}, nil
}
