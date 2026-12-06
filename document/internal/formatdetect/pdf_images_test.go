package formatdetect_test

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"image/color"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/internal/formatdetect"
	"go.kenn.io/docbank/document/media/mediatest"
)

// imageObject is a stream object whose dictionary holds the given entries.
func imageObject(entries string, data []byte) string {
	return fmt.Sprintf("<< /Type /XObject %s /Length %d >>\nstream\n%s\nendstream", entries, len(data), data)
}

func jpegObject(data []byte, width, height int, colorSpace string) string {
	return imageObject(fmt.Sprintf("/Subtype /Image /Width %d /Height %d /ColorSpace /%s /BitsPerComponent 8 /Filter /DCTDecode", width, height, colorSpace), data)
}

// jpegHeader is SOI and a baseline frame header with 1:1 sampling, enough
// for InspectPDF to bound the image without any scan data.
func jpegHeader(width, height uint16, components int) []byte {
	length := 8 + 3*components
	header := []byte{0xFF, 0xD8, 0xFF, 0xC0, byte(length >> 8), byte(length), 8, byte(height >> 8), byte(height), byte(width >> 8), byte(width), byte(components)}
	for index := range components {
		header = append(header, byte(index+1), 0x11, 0)
	}
	return header
}

func jbig2Object(data []byte, width, height int) string {
	return imageObject(fmt.Sprintf("/Subtype /Image /Width %d /Height %d /ColorSpace /DeviceGray /BitsPerComponent 1 /Filter /JBIG2Decode", width, height), data)
}

// jbig2Page is an embedded JBIG2 stream holding only a page information
// segment, enough for InspectPDF to bound the page.
func jbig2Page(width, height uint32) []byte {
	segment := []byte{0, 0, 0, 0, 48, 0, 1, 0, 0, 0, 19}
	segment = binary.BigEndian.AppendUint32(segment, width)
	segment = binary.BigEndian.AppendUint32(segment, height)
	return append(segment, make([]byte, 11)...)
}

// JPEG 2000 images need no /ColorSpace or /BitsPerComponent in PDF.
func jpxObject(data []byte, width, height int) string {
	return imageObject(fmt.Sprintf("/Subtype /Image /Width %d /Height %d /Filter /JPXDecode", width, height), data)
}

// jpxHeader is SOC and a single-tile SIZ segment whose components share one
// precision.
func jpxHeader(width, height uint32, components int, precision byte) []byte {
	siz := []byte{0xFF, 0x4F, 0xFF, 0x51, 0, byte(38 + 3*components), 0, 0}
	for _, value := range []uint32{width, height, 0, 0, width, height, 0, 0} {
		siz = binary.BigEndian.AppendUint32(siz, value)
	}
	siz = binary.BigEndian.AppendUint16(siz, uint16(components))
	for range components {
		siz = append(siz, precision-1, 1, 1)
	}
	return siz
}

// imagePDF writes objects 3 onward and one page per element of pages. Each
// page's resources reference the listed object indexes; an object no page
// lists is an xref orphan.
func imagePDF(pages [][]int, objects ...string) []byte {
	all := append([]string{"<< /Type /Catalog /Pages 2 0 R >>", ""}, objects...)
	kids := make([]string, 0, len(pages))
	for _, painted := range pages {
		resources := make([]string, 0, len(painted))
		for _, index := range painted {
			resources = append(resources, fmt.Sprintf("/Im%d %d 0 R", index, index+3))
		}
		kids = append(kids, fmt.Sprintf("%d 0 R", len(all)+1))
		all = append(all, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /XObject << "+strings.Join(resources, " ")+" >> >> >>")
	}
	all[1] = fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), len(pages))
	return mediatest.PDFObjects("synthetic images", all)
}

func flate(t *testing.T, data []byte) []byte {
	t.Helper()
	var compressed bytes.Buffer
	writer := zlib.NewWriter(&compressed)
	_, err := writer.Write(data)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	return compressed.Bytes()
}

func pdfLimits(maxBytes int64) formatdetect.PDFLimits {
	return formatdetect.PDFLimits{MaxExpandedBytes: maxBytes, MaxEntryBytes: maxBytes, MaxEntries: 1_000}
}

// requireMalformed asserts an error that callers report as malformed input:
// one that matches none of the reason-bearing sentinels.
func requireMalformed(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	for _, sentinel := range []error{
		formatdetect.ErrPDFUnbounded, formatdetect.ErrPDFEntryBytes, formatdetect.ErrPDFExpandedBytes,
		formatdetect.ErrPDFEntryCount, formatdetect.ErrPDFImageRasterBytes, formatdetect.ErrPDFExternalReference,
		formatdetect.ErrPDFEncrypted,
	} {
		require.NotErrorIs(t, err, sentinel)
	}
}

func TestInspectPDFBoundsJPEGByDeclaredRaster(t *testing.T) {
	square := mediatest.JPEG(64, 64, color.White) // 12,288 decoded bytes.
	data := imagePDF([][]int{{0}}, jpegObject(square, 64, 64, "DeviceRGB"))
	limits := pdfLimits(1 << 20)
	limits.MaxEntryBytes = 12_288
	got, err := formatdetect.InspectPDF(t.Context(), data, limits)
	require.NoError(t, err)
	require.Equal(t, formatdetect.PDFMeasurements{
		Pages: 1, CompressedBytes: int64(len(square)), ExpandedBytes: int64(len(square)),
		Entries: 1, MaxEntryBytes: 12_288, ImageRasterBytes: 12_288,
	}, got)

	limits.MaxEntryBytes = 12_287
	_, err = formatdetect.InspectPDF(t.Context(), data, limits)
	require.ErrorIs(t, err, formatdetect.ErrPDFEntryBytes)

	small := mediatest.JPEG(16, 8, color.White) // Codestream larger than its 384-byte raster.
	got, err = formatdetect.InspectPDF(t.Context(), imagePDF([][]int{{0}}, jpegObject(small, 16, 8, "DeviceRGB")), pdfLimits(1<<20))
	require.NoError(t, err)
	require.Equal(t, int64(len(small)), got.MaxEntryBytes)
	require.Equal(t, int64(384), got.ImageRasterBytes)
}

func TestInspectPDFRefusesJPEGHeaderBomb(t *testing.T) {
	bomb := jpegHeader(65535, 65535, 4)
	require.Len(t, bomb, 24)
	_, err := formatdetect.InspectPDF(t.Context(), imagePDF([][]int{{0}}, jpegObject(bomb, 65535, 65535, "DeviceCMYK")), pdfLimits(1<<30))
	require.ErrorIs(t, err, formatdetect.ErrPDFEntryBytes)

	got, err := formatdetect.InspectPDF(t.Context(), imagePDF([][]int{{0}}, jpegObject(jpegHeader(64, 64, 4), 64, 64, "DeviceCMYK")), pdfLimits(1<<30))
	require.NoError(t, err)
	require.Equal(t, int64(16_384), got.ImageRasterBytes)
}

func TestInspectPDFDecodesFiltersBeforeJPEG(t *testing.T) {
	square := mediatest.JPEG(64, 64, color.White)
	for name, tc := range map[string]struct {
		filters string
		raw     []byte
	}{
		"Flate":    {"[/FlateDecode /DCTDecode]", flate(t, square)},
		"ASCIIHex": {"[/ASCIIHexDecode /DCTDecode]", append([]byte(hex.EncodeToString(square)), '>')},
	} {
		t.Run(name, func(t *testing.T) {
			data := imagePDF([][]int{{0}}, imageObject("/Subtype /Image /Width 64 /Height 64 /ColorSpace /DeviceRGB /BitsPerComponent 8 /Filter "+tc.filters, tc.raw))
			got, err := formatdetect.InspectPDF(t.Context(), data, pdfLimits(1<<20))
			require.NoError(t, err)
			require.Equal(t, formatdetect.PDFMeasurements{
				Pages: 1, CompressedBytes: int64(len(tc.raw)), ExpandedBytes: int64(len(square)),
				Entries: 1, MaxEntryBytes: 12_288, ImageRasterBytes: 12_288,
			}, got)
		})
	}

	t.Run("prefix output exceeds the cumulative budget", func(t *testing.T) {
		data := imagePDF([][]int{{0}}, imageObject("/Subtype /Image /Width 64 /Height 64 /ColorSpace /DeviceRGB /BitsPerComponent 8 /Filter [/FlateDecode /DCTDecode]", flate(t, square)))
		limits := pdfLimits(1 << 20)
		limits.MaxExpandedBytes = int64(len(square)) - 1
		_, err := formatdetect.InspectPDF(t.Context(), data, limits)
		require.ErrorIs(t, err, formatdetect.ErrPDFExpandedBytes)
	})
	t.Run("prefix output exceeds the entry limit", func(t *testing.T) {
		small := mediatest.JPEG(16, 8, color.White) // 384-byte raster, larger codestream.
		raw := flate(t, small)
		limits := pdfLimits(1 << 20)
		limits.MaxEntryBytes = int64(len(small)) - 1
		require.Less(t, int64(len(raw)), limits.MaxEntryBytes)
		data := imagePDF([][]int{{0}}, imageObject("/Subtype /Image /Width 16 /Height 8 /ColorSpace /DeviceRGB /BitsPerComponent 8 /Filter [/FlateDecode /DCTDecode]", raw))
		_, err := formatdetect.InspectPDF(t.Context(), data, limits)
		require.ErrorIs(t, err, formatdetect.ErrPDFEntryBytes)
	})
}

func TestInspectPDFRefusesUnboundedImageShapes(t *testing.T) {
	square := mediatest.JPEG(64, 64, color.White)
	rgb := "/Width 64 /Height 64 /ColorSpace /DeviceRGB /BitsPerComponent 8"
	for name, object := range map[string]string{
		"Flate after DCT":           imageObject("/Subtype /Image "+rgb+" /Filter [/DCTDecode /FlateDecode]", flate(t, square)),
		"DCT between Flate filters": imageObject("/Subtype /Image "+rgb+" /Filter [/FlateDecode /DCTDecode /FlateDecode]", flate(t, flate(t, square))),
		"CCITT before DCT":          imageObject("/Subtype /Image "+rgb+" /Filter [/CCITTFaxDecode /DCTDecode]", square),
		"two DCT filters":           imageObject("/Subtype /Image "+rgb+" /Filter [/DCTDecode /DCTDecode]", square),
		"JPEG 2000 after Flate":     imageObject("/Subtype /Image "+rgb+" /Filter [/JPXDecode /FlateDecode]", flate(t, jpxHeader(64, 64, 3, 8))),
		"17-bit JPEG 2000":          jpxObject(jpxHeader(64, 64, 1, 17), 64, 64),
		"striped JBIG2 page":        jbig2Object(jbig2Page(64, 0xFFFFFFFF), 64, 64),
		"DNL height":                jpegObject(jpegHeader(64, 0, 3), 64, 64, "DeviceRGB"),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := formatdetect.InspectPDF(t.Context(), imagePDF([][]int{{0}}, object), pdfLimits(1<<20))
			require.ErrorIs(t, err, formatdetect.ErrPDFUnbounded)
		})
	}
	t.Run("JPEG stream without an image subtype", func(t *testing.T) {
		orphan := imageObject(rgb+" /Filter /DCTDecode", square)
		_, err := formatdetect.InspectPDF(t.Context(), imagePDF([][]int{{}}, orphan), pdfLimits(1<<20))
		require.ErrorIs(t, err, formatdetect.ErrPDFUnbounded)
	})
}

func TestInspectPDFBoundsJBIG2AndJPXByDeclaredRaster(t *testing.T) {
	// A4 at 600 DPI: 620 bytes per one-bit row.
	jbig2 := jbig2Page(4960, 7016)
	jpx := jpxHeader(2480, 3508, 3, 8)
	gray16 := jpxHeader(100, 50, 1, 16)
	for _, tc := range []struct {
		name   string
		object string
		raw    int
		raster int64
	}{
		{"JBIG2", jbig2Object(jbig2, 4960, 7016), len(jbig2), 4_349_920},
		{"JPEG 2000 codestream", jpxObject(jpx, 2480, 3508), len(jpx), 26_099_520},
		{"16-bit gray JPEG 2000", jpxObject(gray16, 100, 50), len(gray16), 10_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limits := pdfLimits(64 << 20)
			got, err := formatdetect.InspectPDF(t.Context(), imagePDF([][]int{{0}}, tc.object), limits)
			require.NoError(t, err)
			require.Equal(t, formatdetect.PDFMeasurements{
				Pages: 1, CompressedBytes: int64(tc.raw), ExpandedBytes: int64(tc.raw),
				Entries: 1, MaxEntryBytes: tc.raster, ImageRasterBytes: tc.raster,
			}, got)
			limits.MaxEntryBytes = tc.raster - 1
			_, err = formatdetect.InspectPDF(t.Context(), imagePDF([][]int{{0}}, tc.object), limits)
			require.ErrorIs(t, err, formatdetect.ErrPDFEntryBytes)
		})
	}
	t.Run("JBIG2 after Flate", func(t *testing.T) {
		raw := flate(t, jbig2)
		object := imageObject("/Subtype /Image /Width 4960 /Height 7016 /ColorSpace /DeviceGray /BitsPerComponent 1 /Filter [/FlateDecode /JBIG2Decode]", raw)
		got, err := formatdetect.InspectPDF(t.Context(), imagePDF([][]int{{0}}, object), pdfLimits(64<<20))
		require.NoError(t, err)
		require.Equal(t, int64(4_349_920), got.ImageRasterBytes)
	})
	t.Run("header bombs", func(t *testing.T) {
		for name, object := range map[string]string{
			"JBIG2": jbig2Object(jbig2Page(0xFFFFFFFF, 0xFFFFFFFE), 0xFFFFFFFF, 0xFFFFFFFE),
			"JPX":   jpxObject(jpxHeader(0xFFFFFFFF, 0xFFFFFFFF, 4, 16), 0xFFFFFFFF, 0xFFFFFFFF),
		} {
			t.Run(name, func(t *testing.T) {
				_, err := formatdetect.InspectPDF(t.Context(), imagePDF([][]int{{0}}, object), pdfLimits(1<<30))
				require.ErrorIs(t, err, formatdetect.ErrPDFEntryBytes)
			})
		}
	})
	t.Run("ten JBIG2 pages share the page allowance", func(t *testing.T) {
		pages := make([][]int, 10)
		for index := range pages {
			pages[index] = []int{index}
		}
		got, err := formatdetect.InspectPDF(t.Context(), imagePDF(pages, slices.Repeat([]string{jbig2Object(jbig2, 4960, 7016)}, 10)...), pdfLimits(64<<20))
		require.NoError(t, err)
		require.Equal(t, int64(43_499_200), got.ImageRasterBytes)
	})
	t.Run("dimensions must match the header", func(t *testing.T) {
		for name, object := range map[string]string{
			"JBIG2 width":  jbig2Object(jbig2, 4961, 7016),
			"JPX height":   jpxObject(jpx, 2480, 3507),
			"JBIG2 header": jbig2Object([]byte("data"), 64, 64),
			"JPX header":   jpxObject([]byte("data"), 64, 64),
		} {
			t.Run(name, func(t *testing.T) {
				_, err := formatdetect.InspectPDF(t.Context(), imagePDF([][]int{{}}, object), pdfLimits(64<<20))
				requireMalformed(t, err)
			})
		}
	})
}

func TestInspectPDFChecksJBIG2Globals(t *testing.T) {
	segment := func(kind byte, length uint32, data []byte) []byte {
		header := binary.BigEndian.AppendUint32([]byte{0, 0, 0, 1, kind, 0, 0}, length)
		return append(header, data...)
	}
	symbols := segment(0, 3, []byte{1, 2, 3})
	tallRegion := segment(36, 17, binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, 64), 1<<30))
	tallRegion = append(tallRegion, make([]byte, 9)...)
	page := jbig2Page(64, 64)
	image := func(parameters string) string {
		return imageObject("/Subtype /Image /Width 64 /Height 64 /ColorSpace /DeviceGray /BitsPerComponent 1 /Filter /JBIG2Decode /DecodeParms "+parameters, page)
	}
	globals := func(data []byte) string {
		return fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(data), data)
	}
	inspect := func(objects ...string) error {
		_, err := formatdetect.InspectPDF(t.Context(), imagePDF([][]int{{0}}, objects...), pdfLimits(1<<20))
		return err
	}

	require.NoError(t, inspect(image("<< /JBIG2Globals 4 0 R >>"), globals(symbols)))
	require.NoError(t, inspect(image("<< /JBIG2Globals 4 0 R >>"), globals(nil)))
	for name, data := range map[string][]byte{
		"region taller than the page": slices.Concat(symbols, tallRegion),
		"page information":            jbig2Page(64, 64),
		"segment of unknown length":   segment(0, 0xFFFFFFFF, nil),
	} {
		t.Run(name, func(t *testing.T) {
			require.ErrorIs(t, inspect(image("<< /JBIG2Globals 4 0 R >>"), globals(data)), formatdetect.ErrPDFUnbounded)
		})
	}
	t.Run("parameters in a filter array", func(t *testing.T) {
		raw := flate(t, page)
		object := imageObject("/Subtype /Image /Width 64 /Height 64 /ColorSpace /DeviceGray /BitsPerComponent 1 /Filter [/FlateDecode /JBIG2Decode] /DecodeParms [null << /JBIG2Globals 4 0 R >>]", raw)
		require.ErrorIs(t, inspect(object, globals(tallRegion)), formatdetect.ErrPDFUnbounded)
	})
	t.Run("indirect parameters", func(t *testing.T) {
		require.ErrorIs(t, inspect(image("5 0 R"), globals(tallRegion), "<< /JBIG2Globals 4 0 R >>"), formatdetect.ErrPDFUnbounded)
	})
	t.Run("object order does not change the expanded budget", func(t *testing.T) {
		// The globals outweigh the image, so charging them twice would
		// exceed the budget.
		large := segment(0, 100, make([]byte, 100))
		limits := pdfLimits(1 << 20)
		limits.MaxExpandedBytes = int64(len(large) + len(page))
		for name, data := range map[string][]byte{
			"globals after the image":  imagePDF([][]int{{0}}, image("<< /JBIG2Globals 4 0 R >>"), globals(large)),
			"globals before the image": imagePDF([][]int{{1}}, globals(large), image("<< /JBIG2Globals 3 0 R >>")),
		} {
			t.Run(name, func(t *testing.T) {
				got, err := formatdetect.InspectPDF(t.Context(), data, limits)
				require.NoError(t, err)
				require.Equal(t, limits.MaxExpandedBytes, got.ExpandedBytes)
			})
		}
	})
	t.Run("globals that are not a stream", func(t *testing.T) {
		requireMalformed(t, inspect(image("<< /JBIG2Globals 4 0 R >>"), "<< /Type /Font >>"))
	})
}

func TestInspectPDFChargesJPEG2000PaletteChannels(t *testing.T) {
	// An 8000×8000 index image mapped to RGB decodes to 192,000,000 bytes.
	codestream := jpxHeader(8000, 8000, 1, 8)
	pclr := slices.Concat([]byte{0, 0, 0, 17}, []byte("pclr"), []byte{0, 1, 3, 7, 7, 7}, []byte{0, 0, 0})
	box := func(kind string, payload []byte) []byte {
		return slices.Concat(binary.BigEndian.AppendUint32(nil, uint32(8+len(payload))), []byte(kind), payload)
	}
	jp2 := slices.Concat([]byte{0, 0, 0, 0x0C, 'j', 'P', ' ', ' ', 0x0D, 0x0A, 0x87, 0x0A}, box("jp2h", pclr), box("jp2c", codestream))
	_, err := formatdetect.InspectPDF(t.Context(), imagePDF([][]int{{0}}, jpxObject(jp2, 8000, 8000)), pdfLimits(1<<30))
	require.ErrorIs(t, err, formatdetect.ErrPDFImageRasterBytes)
	got, err := formatdetect.InspectPDF(t.Context(), imagePDF([][]int{{0}}, jpxObject(codestream, 8000, 8000)), pdfLimits(200<<20))
	require.NoError(t, err)
	require.Equal(t, int64(64_000_000), got.ImageRasterBytes)
}

func TestInspectPDFRequiresJPEGDimensionsToMatchTheFrame(t *testing.T) {
	square := mediatest.JPEG(64, 64, color.White)
	image := func(width string) string {
		return imageObject("/Subtype /Image /Width "+width+" /Height 64 /ColorSpace /DeviceRGB /BitsPerComponent 8 /Filter /DCTDecode", square)
	}
	// Unreferenced images bypass pdfcpu's own image validation, so only
	// Docbank's check can reject them.
	for name, entry := range map[string]string{
		"wider than the frame": "65",
		"real number":          "64.0",
		"zero":                 "0",
		"negative":             "-64",
		"missing object":       "9 0 R",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := formatdetect.InspectPDF(t.Context(), imagePDF([][]int{{}}, image(entry)), pdfLimits(1<<20))
			requireMalformed(t, err)
		})
	}
	t.Run("missing width", func(t *testing.T) {
		object := imageObject("/Subtype /Image /Height 64 /ColorSpace /DeviceRGB /BitsPerComponent 8 /Filter /DCTDecode", square)
		_, err := formatdetect.InspectPDF(t.Context(), imagePDF([][]int{{}}, object), pdfLimits(1<<20))
		requireMalformed(t, err)
	})
	t.Run("indirect width", func(t *testing.T) {
		got, err := formatdetect.InspectPDF(t.Context(), imagePDF([][]int{{0}}, image("4 0 R"), "64"), pdfLimits(1<<20))
		require.NoError(t, err)
		require.Equal(t, int64(12_288), got.ImageRasterBytes)
	})
	t.Run("invalid frame header", func(t *testing.T) {
		_, err := formatdetect.InspectPDF(t.Context(), imagePDF([][]int{{0}}, jpegObject([]byte("data"), 64, 64, "DeviceRGB")), pdfLimits(1<<20))
		requireMalformed(t, err)
	})
}

func TestInspectPDFChargesDistinctImageRastersToThePageAllowance(t *testing.T) {
	// 10,000 × 16,000 gray is exactly one page's 160,000,000-byte allowance.
	page := jpegObject(jpegHeader(10_000, 16_000, 1), 10_000, 16_000, "DeviceGray")
	pixel := jpegObject(jpegHeader(1, 1, 1), 1, 1, "DeviceGray")
	limits := pdfLimits(1 << 30)
	for _, tc := range []struct {
		name   string
		data   []byte
		raster int64
	}{
		{"one page at its allowance", imagePDF([][]int{{0}}, page), 160_000_000},
		{"two pages, one image each", imagePDF([][]int{{0}, {1}}, page, page), 320_000_000},
		{"image shared by two pages is charged once", imagePDF([][]int{{0}, {0, 1}}, page, page), 320_000_000},
		{"six A4 300 DPI RGB images on one page", imagePDF([][]int{{0, 1, 2, 3, 4, 5}},
			slices.Repeat([]string{jpegObject(jpegHeader(2480, 3508, 3), 2480, 3508, "DeviceRGB")}, 6)...), 156_597_120},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := formatdetect.InspectPDF(t.Context(), tc.data, limits)
			require.NoError(t, err)
			require.Equal(t, tc.raster, got.ImageRasterBytes)
		})
	}
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"one byte over one page", imagePDF([][]int{{0, 1}}, page, pixel)},
		{"two pages, three images", imagePDF([][]int{{0}, {1, 2}}, page, page, pixel)},
		{"unreferenced image is charged", imagePDF([][]int{{0}}, page, pixel)},
		{"seven A4 300 DPI RGB images on one page", imagePDF([][]int{{0, 1, 2, 3, 4, 5, 6}},
			slices.Repeat([]string{jpegObject(jpegHeader(2480, 3508, 3), 2480, 3508, "DeviceRGB")}, 7)...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := formatdetect.InspectPDF(t.Context(), tc.data, limits)
			require.ErrorIs(t, err, formatdetect.ErrPDFImageRasterBytes)
		})
	}
}

func TestInspectPDFCapsTheImageAllowanceForLongDocuments(t *testing.T) {
	// Two 12.9 GB images fit 200 pages × 160 MB but not the 16 GiB ceiling.
	huge := jpegObject(jpegHeader(65535, 65535, 3), 65535, 65535, "DeviceRGB")
	pages := make([][]int, 200)
	limits := pdfLimits(16 << 30)
	pages[0] = []int{0}
	got, err := formatdetect.InspectPDF(t.Context(), imagePDF(pages, huge), limits)
	require.NoError(t, err)
	require.Equal(t, int64(12_884_508_675), got.ImageRasterBytes)

	pages[1] = []int{1}
	_, err = formatdetect.InspectPDF(t.Context(), imagePDF(pages, huge, huge), limits)
	require.ErrorIs(t, err, formatdetect.ErrPDFImageRasterBytes)
}

func TestInspectPDFAdmitsLongScansUnderSmallSourceLimits(t *testing.T) {
	// The raster allowance, not the 64 MiB source bound, limits ten A4
	// 300 DPI colour pages.
	a4 := jpegObject(jpegHeader(2480, 3508, 3), 2480, 3508, "DeviceRGB")
	pages := make([][]int, 10)
	for index := range pages {
		pages[index] = []int{index}
	}
	got, err := formatdetect.InspectPDF(t.Context(), imagePDF(pages, slices.Repeat([]string{a4}, 10)...), pdfLimits(64<<20))
	require.NoError(t, err)
	require.Equal(t, int64(260_995_200), got.ImageRasterBytes)
	require.Equal(t, int64(26_099_520), got.MaxEntryBytes)
	require.Equal(t, int64(210), got.ExpandedBytes)
}

func TestInspectPDFReportsImagesWithoutPagesAsMalformed(t *testing.T) {
	data := imagePDF(nil, jpegObject(mediatest.JPEG(8, 8, color.White), 8, 8, "DeviceRGB"))
	_, err := formatdetect.InspectPDF(t.Context(), data, pdfLimits(1<<20))
	requireMalformed(t, err)
}

func TestInspectPDFMeasuresJPEGAndItsSoftMask(t *testing.T) {
	square := mediatest.JPEG(64, 64, color.White)
	mask := flate(t, bytes.Repeat([]byte{0xFF}, 4096))
	data := imagePDF([][]int{{0}},
		imageObject("/Subtype /Image /Width 64 /Height 64 /ColorSpace /DeviceRGB /BitsPerComponent 8 /SMask 4 0 R /Filter /DCTDecode", square),
		imageObject("/Subtype /Image /Width 64 /Height 64 /ColorSpace /DeviceGray /BitsPerComponent 8 /Filter /FlateDecode", mask))
	got, err := formatdetect.InspectPDF(t.Context(), data, pdfLimits(1<<20))
	require.NoError(t, err)
	require.Equal(t, formatdetect.PDFMeasurements{
		Pages: 1, CompressedBytes: int64(len(square) + len(mask)), ExpandedBytes: int64(len(square)) + 4096,
		Entries: 2, MaxEntryBytes: 12_288, ImageRasterBytes: 12_288,
	}, got)
}

func TestInspectPDFSumsDecodedStreamsAgainstTheExpandedBound(t *testing.T) {
	stream := imageObject("/Subtype /Form /BBox [0 0 1 1] /Filter /FlateDecode", flate(t, bytes.Repeat([]byte(" "), 600)))
	data := imagePDF([][]int{{0, 1}}, stream, stream)
	limits := pdfLimits(1_000)
	_, err := formatdetect.InspectPDF(t.Context(), data, limits)
	require.ErrorIs(t, err, formatdetect.ErrPDFExpandedBytes)
	limits.MaxExpandedBytes = 1_200
	got, err := formatdetect.InspectPDF(t.Context(), data, limits)
	require.NoError(t, err)
	require.Equal(t, int64(1_200), got.ExpandedBytes)
}

func TestInspectPDFKeepsOpaqueImageModes(t *testing.T) {
	square := mediatest.JPEG(64, 64, color.White)
	data := imagePDF([][]int{{0}}, jpegObject(square, 64, 64, "DeviceRGB"))
	for name, limits := range map[string]formatdetect.PDFLimits{
		"text only":     {TextOnly: true, MaxExpandedBytes: 1 << 20, MaxEntryBytes: 1 << 20, MaxEntries: 1_000},
		"image streams": {ImageStreams: true, MaxExpandedBytes: 1 << 20, MaxEntryBytes: 1 << 20, MaxEntries: 1_000},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := formatdetect.InspectPDF(t.Context(), data, limits)
			require.NoError(t, err)
			require.Equal(t, formatdetect.PDFMeasurements{Pages: 1, CompressedBytes: int64(len(square)), Entries: 1}, got)
		})
	}
}

func TestInspectPDFStopsWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := formatdetect.InspectPDF(ctx, imagePDF([][]int{{0}}, jpegObject(mediatest.JPEG(8, 8, color.White), 8, 8, "DeviceRGB")), pdfLimits(1<<20))
	require.ErrorIs(t, err, context.Canceled)
}
