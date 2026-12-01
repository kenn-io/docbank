package formatdetect

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/pdfcpu/pdfcpu/pkg/filter"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/types"
)

// Default-mode inspection admits JPEG image streams by their declared
// decoded raster. Each image must fit the per-entry limit. The distinct images
// of one document share an allowance of four bytes for each pixel of
// document.MaxPagePixels per page (a 600 DPI A4 CMYK page), capped so a long
// document cannot declare more than 16 GiB of image samples.
const (
	pdfImageRasterBytesPerPage int64 = 160_000_000
	maxPDFImageRasterBytes     int64 = 16 << 30
	jpegMarkerCheckInterval          = 4096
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
	if pipeline[last].Name != filter.DCT {
		return pdfStreamMeasure{}, fmt.Errorf("%s image: %w", pipeline[last].Name, ErrPDFUnbounded)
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
	image, err := jpegRaster(ctx, codestream)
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
		return pdfStreamMeasure{}, fmt.Errorf("JPEG raster of %d bytes: %w", image.bytes, ErrPDFEntryBytes)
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
		if markers%jpegMarkerCheckInterval == 0 {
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
