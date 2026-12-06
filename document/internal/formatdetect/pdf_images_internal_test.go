package formatdetect

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"math"
	"math/big"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

// jpegFrame returns SOI followed by one frame header. Each component is
// written as ID, sampling byte (H<<4|V) and quantization table.
func jpegFrame(code, precision byte, height, width uint16, components ...[3]byte) []byte {
	segment := []byte{0xFF, code, 0, 0, precision, byte(height >> 8), byte(height), byte(width >> 8), byte(width), byte(len(components))}
	for _, component := range components {
		segment = append(segment, component[:]...)
	}
	binary.BigEndian.PutUint16(segment[2:], uint16(len(segment)-2))
	return append([]byte{0xFF, 0xD8}, segment...)
}

var (
	gray = [][3]byte{{1, 0x11, 0}}
	rgb  = [][3]byte{{1, 0x22, 0}, {2, 0x11, 1}, {3, 0x11, 1}}
	cmyk = [][3]byte{{1, 0x11, 0}, {2, 0x11, 0}, {3, 0x11, 0}, {4, 0x11, 0}}
)

func encodedJPEG(tb testing.TB, picture image.Image) []byte {
	tb.Helper()
	var out bytes.Buffer
	require.NoError(tb, jpeg.Encode(&out, picture, &jpeg.Options{Quality: 90}))
	return out.Bytes()
}

func TestJPEGRasterAdmitsEightBitHuffmanFrames(t *testing.T) {
	grayPicture := image.NewGray(image.Rect(0, 0, 64, 64))
	rgbPicture := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for index := range rgbPicture.Pix {
		rgbPicture.Pix[index] = 0xFF
	}
	// An APP1 segment whose payload holds a larger frame header, as an EXIF
	// thumbnail would.
	payload := slices.Concat(jpegFrame(0xC0, 8, 4000, 4000, rgb...)[2:], []byte{0, 0})
	thumbnail := append([]byte{0xFF, 0xE1, 0, byte(len(payload) + 2)}, payload...)
	for _, tc := range []struct {
		name  string
		data  []byte
		width int64
		bytes int64
	}{
		{"Go RGB encoder", encodedJPEG(t, rgbPicture), 64, 12_288},
		{"Go gray encoder", encodedJPEG(t, grayPicture), 64, 4_096},
		{"A4 300 DPI RGB baseline", jpegFrame(0xC0, 8, 3508, 2480, rgb...), 2480, 26_099_520},
		{"extended sequential", jpegFrame(0xC1, 8, 10, 20, gray...), 20, 200},
		{"progressive CMYK", jpegFrame(0xC2, 8, 10, 20, cmyk...), 20, 800},
		{"APP1 thumbnail frame skipped as a unit", append(append([]byte{0xFF, 0xD8}, thumbnail...), jpegFrame(0xC0, 8, 10, 20, gray...)[2:]...), 20, 200},
		{"fill bytes before a marker", append([]byte{0xFF, 0xD8, 0xFF, 0xFF}, jpegFrame(0xC0, 8, 10, 20, gray...)[2:]...), 20, 200},
		{"first frame governs", append(jpegFrame(0xC0, 8, 10, 20, gray...), jpegFrame(0xC0, 8, 1000, 1000, cmyk...)[2:]...), 20, 200},
		{"largest frame", jpegFrame(0xC0, 8, 65535, 65535, cmyk...), 65535, 17_179_344_900},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := jpegRaster(t.Context(), tc.data)
			require.NoError(t, err)
			require.Equal(t, tc.width, got.width)
			require.Equal(t, tc.bytes, got.bytes)
		})
	}
}

func TestJPEGRasterRefusesFramesOutsideTheSubset(t *testing.T) {
	cases := map[string][]byte{
		"SOF1 12-bit":         jpegFrame(0xC1, 12, 10, 10, gray...),
		"SOF2 12-bit":         jpegFrame(0xC2, 12, 10, 10, gray...),
		"two components":      jpegFrame(0xC0, 8, 10, 10, rgb[:2]...),
		"five components":     jpegFrame(0xC0, 8, 10, 10, append(cmyk[:4:4], [3]byte{5, 0x11, 0})...),
		"height from DNL":     jpegFrame(0xC0, 8, 0, 10, gray...),
		"JPEG-LS frame (F7)":  jpegFrame(0xF7, 8, 10, 10, gray...),
		"hierarchical (DHP)":  jpegFrame(0xDE, 8, 10, 10, gray...),
		"expand reference":    {0xFF, 0xD8, 0xFF, 0xDF, 0x00, 0x03, 0x11},
		"JPEG extension (C8)": jpegFrame(0xC8, 8, 10, 10, gray...),
	}
	for _, code := range []byte{0xC3, 0xC5, 0xC6, 0xC7, 0xC9, 0xCA, 0xCB, 0xCD, 0xCE, 0xCF} {
		cases[fmt.Sprintf("SOF%d", code-0xC0)] = jpegFrame(code, 8, 10, 10, gray...)
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := jpegRaster(t.Context(), data)
			require.ErrorIs(t, err, ErrPDFUnbounded)
			require.NotErrorIs(t, err, errPDFImageHeader)
		})
	}
}

func TestJPEGRasterRejectsMalformedHeaders(t *testing.T) {
	valid := jpegFrame(0xC0, 8, 10, 10, rgb...)
	withMarker := func(code byte) []byte { return append([]byte{0xFF, 0xD8, 0xFF, code}, valid[2:]...) }
	badLength := bytes.Clone(valid)
	badLength[5]++ // SOF length one byte longer than 8 + 3·Nf.
	cases := map[string][]byte{
		"SOF0 12-bit":                  jpegFrame(0xC0, 12, 10, 10, gray...),
		"SOF2 16-bit":                  jpegFrame(0xC2, 16, 10, 10, gray...),
		"zero width":                   jpegFrame(0xC0, 8, 10, 0, gray...),
		"no components":                jpegFrame(0xC0, 8, 10, 10),
		"zero horizontal sampling":     jpegFrame(0xC0, 8, 10, 10, [3]byte{1, 0x01, 0}),
		"vertical sampling five":       jpegFrame(0xC0, 8, 10, 10, [3]byte{1, 0x15, 0}),
		"quantization table four":      jpegFrame(0xC0, 8, 10, 10, [3]byte{1, 0x11, 4}),
		"duplicate component IDs":      jpegFrame(0xC0, 8, 10, 10, [3]byte{1, 0x11, 0}, [3]byte{2, 0x11, 0}, [3]byte{1, 0x11, 0}),
		"frame length mismatch":        badLength,
		"segment length below two":     {0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x01},
		"segment length past the end":  {0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 0x00},
		"missing SOI":                  valid[2:],
		"leading junk":                 append([]byte{0x00}, valid...),
		"repeated SOI":                 withMarker(0xD8),
		"EOI before frame":             withMarker(0xD9),
		"SOS before frame":             withMarker(0xDA),
		"DNL before frame":             withMarker(0xDC),
		"RST0 before frame":            withMarker(0xD0),
		"TEM before frame":             withMarker(0x01),
		"stuffed zero before frame":    withMarker(0x00),
		"reserved marker before frame": withMarker(0x02),
		"byte that is not a marker":    {0xFF, 0xD8, 0x00, 0xC0},
		"only fill bytes":              {0xFF, 0xD8, 0xFF, 0xFF},
		"empty":                        {},
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := jpegRaster(t.Context(), data)
			require.ErrorIs(t, err, errPDFImageHeader)
			require.NotErrorIs(t, err, ErrPDFUnbounded)
		})
	}
	t.Run("every truncation of a valid header", func(t *testing.T) {
		for end := range valid {
			_, err := jpegRaster(t.Context(), valid[:end])
			require.ErrorIs(t, err, errPDFImageHeader, "length %d", end)
		}
	})
}

func TestJPEGRasterStopsWhenCanceled(t *testing.T) {
	data := []byte{0xFF, 0xD8}
	for range imageHeaderCheckInterval {
		data = append(data, 0xFF, 0xFE, 0x00, 0x02)
	}
	data = append(data, jpegFrame(0xC0, 8, 10, 10, gray...)[2:]...)
	got, err := jpegRaster(t.Context(), data)
	require.NoError(t, err)
	require.Equal(t, int64(100), got.bytes)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = jpegRaster(ctx, data)
	require.ErrorIs(t, err, context.Canceled)
}

func FuzzPDFImageHeaders(f *testing.F) {
	rgbPicture := image.NewRGBA(image.Rect(0, 0, 16, 8))
	f.Add(encodedJPEG(f, rgbPicture))
	f.Add(jpegFrame(0xC0, 8, 3508, 2480, rgb...))
	f.Add(jpegFrame(0xC2, 8, 1, 1, cmyk...))
	f.Add(jpegFrame(0xC1, 12, 10, 10, gray...))
	f.Add(jpegFrame(0xC0, 8, 0, 10, gray...))
	f.Add([]byte{0xFF, 0xD8, 0xFF, 0xE1, 0x00, 0x04, 0xFF, 0xC0, 0xFF, 0xD9})
	f.Fuzz(func(t *testing.T, data []byte) {
		got, err := jpegRaster(context.Background(), data)
		if err != nil {
			if !errors.Is(err, ErrPDFUnbounded) && !errors.Is(err, errPDFImageHeader) {
				t.Fatalf("unclassified error: %v", err)
			}
			return
		}
		if got.width <= 0 || got.height <= 0 {
			t.Fatalf("admitted non-positive dimensions %+v", got)
		}
		components := got.bytes / (got.width * got.height)
		if components*got.width*got.height != got.bytes || components != 1 && components != 3 && components != 4 {
			t.Fatalf("raster %d is not %dx%d with 1, 3 or 4 components", got.bytes, got.width, got.height)
		}
		// The frame header stores Y, X and Nf in that order.
		frame := []byte{byte(got.height >> 8), byte(got.height), byte(got.width >> 8), byte(got.width), byte(components)}
		if !bytes.Contains(data, frame) {
			t.Fatalf("input has no frame fields matching %+v", got)
		}
	})
}

// jbig2Seg returns a segment header with no referred-to segments, a
// one-byte page association, and data.
func jbig2Seg(number uint32, kind byte, data []byte) []byte {
	segment := binary.BigEndian.AppendUint32(nil, number)
	segment = append(segment, kind, 0x00, 0x01)
	segment = binary.BigEndian.AppendUint32(segment, uint32(len(data)))
	return append(segment, data...)
}

// jbig2PageInfo is page information segment data at unknown resolution.
func jbig2PageInfo(width, height uint32) []byte {
	data := binary.BigEndian.AppendUint32(nil, width)
	data = binary.BigEndian.AppendUint32(data, height)
	return append(data, make([]byte, 11)...)
}

// jbig2MMRRegion is an immediate lossless generic region segment, 8×2 pixels
// at the origin, coded with MMR as one black row over one white row. PDFium
// decodes it to exactly those rows.
func jbig2MMRRegion(number uint32) []byte {
	data := binary.BigEndian.AppendUint32(nil, 8)
	data = binary.BigEndian.AppendUint32(data, 2)
	data = append(data, make([]byte, 9)...)
	// Generic region flags (MMR), then two horizontal-mode rows: white 0,
	// black 8; white 8, black 0.
	data = append(data, 0x01, 0x26, 0xA2, 0x99, 0x86, 0xE0)
	return jbig2Seg(number, 39, data)
}

func jbig2RegionInfo(width, height uint32) []byte {
	data := binary.BigEndian.AppendUint32(nil, width)
	data = binary.BigEndian.AppendUint32(data, height)
	return append(data, make([]byte, 10)...)
}

func TestJBIG2RasterAdmitsEmbeddedPages(t *testing.T) {
	page := jbig2Seg(0, 48, jbig2PageInfo(8, 2))
	// Segment 300 refers to segments 1 and 2 with two-byte numbers, after a
	// long-form count, and carries a four-byte page association.
	longForm := binary.BigEndian.AppendUint32(nil, 300)
	longForm = append(longForm, 0x40|53)
	longForm = binary.BigEndian.AppendUint32(longForm, 0xE0000002)
	longForm = append(longForm, 0x00, 0, 1, 0, 2)
	longForm = binary.BigEndian.AppendUint32(longForm, 1)
	longForm = binary.BigEndian.AppendUint32(longForm, 3)
	longForm = append(longForm, 1, 2, 3)
	for _, tc := range []struct {
		name          string
		data          []byte
		width, height int64
		bytes         int64
	}{
		{"page information only", page, 8, 2, 2},
		{"MMR generic region", slices.Concat(page, jbig2MMRRegion(1)), 8, 2, 2},
		{"rows round up to whole bytes", jbig2Seg(0, 48, jbig2PageInfo(9, 3)), 9, 3, 6},
		{"A4 600 DPI page", jbig2Seg(0, 48, jbig2PageInfo(4960, 7016)), 4960, 7016, 4_349_920},
		{"symbol dictionary before the page", slices.Concat(jbig2Seg(0, 0, []byte{1, 2, 3}), jbig2Seg(1, 48, jbig2PageInfo(8, 2))), 8, 2, 2},
		{"long-form referred-to count", slices.Concat(page, longForm), 8, 2, 2},
		{"end of stripe and page after the page", slices.Concat(page, jbig2Seg(1, 50, []byte{0, 0, 0, 1}), jbig2Seg(2, 49, nil)), 8, 2, 2},
		{"region as large as the page", slices.Concat(page, jbig2Seg(1, 38, jbig2RegionInfo(8, 2))), 8, 2, 2},
		{"largest page", jbig2Seg(0, 48, jbig2PageInfo(0xFFFFFFFF, 0xFFFFFFFE)), 0xFFFFFFFF, 0xFFFFFFFE, 0x2000_0000 * 0xFFFFFFFE},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := jbig2Raster(t.Context(), tc.data)
			require.NoError(t, err)
			require.Equal(t, pdfImageRaster{width: tc.width, height: tc.height, bytes: tc.bytes}, got)
		})
	}
}

func TestJBIG2RasterRefusesStreamsOutsideTheSubset(t *testing.T) {
	page := jbig2Seg(0, 48, jbig2PageInfo(8, 2))
	unknownLength := jbig2Seg(1, 38, jbig2RegionInfo(8, 2))
	binary.BigEndian.PutUint32(unknownLength[7:], 0xFFFFFFFF)
	for name, data := range map[string][]byte{
		"striped page of unknown height": jbig2Seg(0, 48, jbig2PageInfo(8, 0xFFFFFFFF)),
		"region wider than the page":     slices.Concat(page, jbig2Seg(1, 38, jbig2RegionInfo(9, 2))),
		"region taller than the page":    slices.Concat(page, jbig2Seg(1, 6, jbig2RegionInfo(8, 1<<30))),
		"segment of unknown length":      slices.Concat(page, unknownLength),
		"unassigned segment type":        slices.Concat(page, jbig2Seg(1, 1, nil)),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := jbig2Raster(t.Context(), data)
			require.ErrorIs(t, err, ErrPDFUnbounded)
			require.NotErrorIs(t, err, errPDFImageHeader)
		})
	}
}

func TestJBIG2RasterRejectsMalformedStreams(t *testing.T) {
	page := jbig2Seg(0, 48, jbig2PageInfo(8, 2))
	reserved := bytes.Clone(page)
	reserved[5] = 5 << 5
	overrun := bytes.Clone(page)
	binary.BigEndian.PutUint32(overrun[7:], 20)
	for name, data := range map[string][]byte{
		"empty":                         {},
		"JBIG2 file header":             slices.Concat([]byte{0x97, 'J', 'B', '2', 0x0D, 0x0A, 0x1A, 0x0A, 0x01}, page),
		"no page information":           jbig2Seg(0, 0, []byte{1}),
		"region before the page":        slices.Concat(jbig2MMRRegion(0), jbig2Seg(1, 48, jbig2PageInfo(8, 2))),
		"end of page before the page":   slices.Concat(jbig2Seg(0, 49, nil), jbig2Seg(1, 48, jbig2PageInfo(8, 2))),
		"second page information":       slices.Concat(page, jbig2Seg(1, 48, jbig2PageInfo(8, 2))),
		"page information of 18 bytes":  jbig2Seg(0, 48, jbig2PageInfo(8, 2)[:18]),
		"zero width":                    jbig2Seg(0, 48, jbig2PageInfo(0, 2)),
		"zero height":                   jbig2Seg(0, 48, jbig2PageInfo(8, 0)),
		"region info of 16 bytes":       slices.Concat(page, jbig2Seg(1, 38, jbig2RegionInfo(8, 2)[:16])),
		"reserved referred-to count":    reserved,
		"data longer than the stream":   overrun,
		"long-form count past the end":  {0, 0, 0, 0, 48, 0xE0, 0xFF, 0xFF, 0xFF, 0x00},
		"trailing bytes after the page": slices.Concat(page, []byte{0}),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := jbig2Raster(t.Context(), data)
			require.ErrorIs(t, err, errPDFImageHeader)
			require.NotErrorIs(t, err, ErrPDFUnbounded)
		})
	}
	t.Run("every truncation of a valid page", func(t *testing.T) {
		for end := range page {
			_, err := jbig2Raster(t.Context(), page[:end])
			require.ErrorIs(t, err, errPDFImageHeader, "length %d", end)
		}
	})
}

func TestJBIG2RasterStopsWhenCanceled(t *testing.T) {
	data := slices.Concat(slices.Repeat(jbig2Seg(0, 0, nil), imageHeaderCheckInterval), jbig2Seg(1, 48, jbig2PageInfo(8, 2)))
	got, err := jbig2Raster(t.Context(), data)
	require.NoError(t, err)
	require.Equal(t, int64(2), got.bytes)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = jbig2Raster(ctx, data)
	require.ErrorIs(t, err, context.Canceled)
}

// jpxCodestreamHeader returns SOC and a SIZ segment for a single-tile image
// at the origin. Each component is written as Ssiz, XRsiz and YRsiz.
func jpxCodestreamHeader(width, height uint32, components ...[3]byte) []byte {
	siz := []byte{0xFF, 0x4F, 0xFF, 0x51, 0, 0, 0, 0}
	for _, value := range []uint32{width, height, 0, 0, width, height, 0, 0} {
		siz = binary.BigEndian.AppendUint32(siz, value)
	}
	siz = binary.BigEndian.AppendUint16(siz, uint16(len(components)))
	for _, component := range components {
		siz = append(siz, component[:]...)
	}
	binary.BigEndian.PutUint16(siz[4:], uint16(len(siz)-4))
	return siz
}

func jp2Box(kind string, payload []byte) []byte {
	box := binary.BigEndian.AppendUint32(nil, uint32(8+len(payload)))
	return append(append(box, kind...), payload...)
}

// jp2File wraps a codestream in the boxes a JP2 writer emits.
func jp2File(codestream []byte, headerBoxes ...[]byte) []byte {
	header := jp2Box("jp2h", slices.Concat(append([][]byte{jp2Box("ihdr", make([]byte, 14)), jp2Box("colr", []byte{1, 0, 0, 0, 0, 0, 16})}, headerBoxes...)...))
	return slices.Concat(jp2Signature, jp2Box("ftyp", []byte("jp2 \x00\x00\x00\x00jp2 ")), header, jp2Box("jp2c", codestream))
}

// jp2PaletteBox is a pclr box with two entries and one channel per depth
// byte (bit depth minus one, high bit for signed).
func jp2PaletteBox(depths ...byte) []byte {
	payload := append([]byte{0, 2, byte(len(depths))}, depths...)
	return jp2Box("pclr", append(payload, make([]byte, 2*len(depths)*2)...))
}

func TestJPXRasterCountsPaletteChannels(t *testing.T) {
	index := jpxCodestreamHeader(100, 100, jpxGray...)
	for _, tc := range []struct {
		name  string
		data  []byte
		bytes int64
	}{
		{"8-bit RGB palette", jp2File(index, jp2PaletteBox(7, 7, 7)), 40_000},
		{"16-bit gray palette", jp2File(index, jp2PaletteBox(15)), 30_000},
		{"no palette", jp2File(index), 10_000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := jpxRaster(t.Context(), tc.data)
			require.NoError(t, err)
			require.Equal(t, tc.bytes, got.bytes)
		})
	}
	for name, data := range map[string][]byte{
		"five palette channels":  jp2File(index, jp2PaletteBox(7, 7, 7, 7, 7)),
		"17-bit palette channel": jp2File(index, jp2PaletteBox(7, 16, 7)),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := jpxRaster(t.Context(), data)
			require.ErrorIs(t, err, ErrPDFUnbounded)
			require.NotErrorIs(t, err, errPDFImageHeader)
		})
	}
	for name, data := range map[string][]byte{
		"palette without channels":  jp2File(index, jp2Box("pclr", []byte{0, 2, 0})),
		"palette depths cut short":  jp2File(index, jp2Box("pclr", []byte{0, 2, 3, 7, 7})),
		"39-bit palette channel":    jp2File(index, jp2PaletteBox(38)),
		"two palettes":              jp2File(index, jp2PaletteBox(7), jp2PaletteBox(7)),
		"header child past its end": jp2File(index, []byte{0, 0, 0, 0x40, 'p', 'c', 'l', 'r'}),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := jpxRaster(t.Context(), data)
			require.ErrorIs(t, err, errPDFImageHeader)
			require.NotErrorIs(t, err, ErrPDFUnbounded)
		})
	}
}

var (
	jpxGray = [][3]byte{{7, 1, 1}}
	jpxRGB  = [][3]byte{{7, 1, 1}, {7, 1, 1}, {7, 1, 1}}
)

func TestJPXRasterAdmitsCodestreamsAndJP2Files(t *testing.T) {
	a4 := jpxCodestreamHeader(2480, 3508, jpxRGB...)
	offset := jpxCodestreamHeader(110, 60, jpxGray...)
	binary.BigEndian.PutUint32(offset[16:], 10) // XOsiz
	binary.BigEndian.PutUint32(offset[20:], 20) // YOsiz
	extended := jp2Box("jp2c", a4)
	extended = slices.Concat(extended[:4], []byte("jp2c"), binary.BigEndian.AppendUint64(nil, uint64(16+len(a4))), a4)
	binary.BigEndian.PutUint32(extended, 1)
	for _, tc := range []struct {
		name          string
		data          []byte
		width, height int64
		bytes         int64
	}{
		{"A4 300 DPI RGB codestream", a4, 2480, 3508, 26_099_520},
		{"JP2 file", jp2File(a4), 2480, 3508, 26_099_520},
		{"JP2 codestream box to end of file", slices.Concat(jp2Signature, jp2Box("ftyp", nil), []byte{0, 0, 0, 0}, []byte("jp2c"), a4), 2480, 3508, 26_099_520},
		{"JP2 box with an extended length", slices.Concat(jp2Signature, extended), 2480, 3508, 26_099_520},
		{"image offset from the reference grid", offset, 100, 40, 4_000},
		{"subsampled chroma counts at full resolution", jpxCodestreamHeader(10, 10, [3]byte{7, 1, 1}, [3]byte{7, 2, 2}, [3]byte{7, 2, 2}), 10, 10, 300},
		{"16-bit gray with alpha", jpxCodestreamHeader(10, 10, [3]byte{15, 1, 1}, [3]byte{15, 1, 1}), 10, 10, 400},
		{"signed 1-bit and 12-bit components", jpxCodestreamHeader(10, 10, [3]byte{0x80, 1, 1}, [3]byte{11, 1, 1}), 10, 10, 300},
		{"declared raster saturates", jpxCodestreamHeader(0xFFFFFFFF, 0xFFFFFFFF, jpxRGB...), 0xFFFFFFFF, 0xFFFFFFFF, math.MaxInt64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := jpxRaster(t.Context(), tc.data)
			require.NoError(t, err)
			require.Equal(t, pdfImageRaster{width: tc.width, height: tc.height, bytes: tc.bytes}, got)
		})
	}
}

func TestJPXRasterRefusesImagesOutsideTheSubset(t *testing.T) {
	for name, data := range map[string][]byte{
		"five components":  jpxCodestreamHeader(10, 10, slices.Repeat(jpxGray, 5)...),
		"17-bit precision": jpxCodestreamHeader(10, 10, [3]byte{16, 1, 1}),
		"38-bit precision": jp2File(jpxCodestreamHeader(10, 10, [3]byte{37, 1, 1})),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := jpxRaster(t.Context(), data)
			require.ErrorIs(t, err, ErrPDFUnbounded)
			require.NotErrorIs(t, err, errPDFImageHeader)
		})
	}
}

func TestJPXRasterRejectsMalformedHeaders(t *testing.T) {
	valid := jpxCodestreamHeader(10, 10, jpxRGB...)
	mutate := func(offset int, value uint32) []byte {
		data := bytes.Clone(valid)
		binary.BigEndian.PutUint32(data[offset:], value)
		return data
	}
	badLength := bytes.Clone(valid)
	badLength[5]++
	for name, data := range map[string][]byte{
		"empty":                         {},
		"SOC without SIZ":               {0xFF, 0x4F, 0xFF, 0x52, 0, 2},
		"no components":                 jpxCodestreamHeader(10, 10),
		"SIZ length mismatch":           badLength,
		"zero width":                    jpxCodestreamHeader(0, 10, jpxGray...),
		"offset past the width":         mutate(16, 10),
		"zero tile width":               mutate(24, 0),
		"tile grid after the image":     mutate(32, 1),
		"39-bit precision":              jpxCodestreamHeader(10, 10, [3]byte{38, 1, 1}),
		"zero horizontal separation":    jpxCodestreamHeader(10, 10, [3]byte{7, 0, 1}),
		"zero vertical separation":      jpxCodestreamHeader(10, 10, [3]byte{7, 1, 0}),
		"bad JP2 signature":             slices.Concat([]byte{0, 0, 0, 0x0C, 'j', 'P', ' ', ' ', 0x0D, 0x0A, 0x87, 0x0B}, jp2Box("jp2c", valid)),
		"JP2 file without a codestream": slices.Concat(jp2Signature, jp2Box("ftyp", nil)),
		"JP2 box length below eight":    slices.Concat(jp2Signature, []byte{0, 0, 0, 7}, []byte("ftyp"), jp2Box("jp2c", valid)),
		"JP2 box past the end":          slices.Concat(jp2Signature, []byte{0, 0, 0, 0xFF}, []byte("ftyp")),
		"JP2 extended length below 16":  slices.Concat(jp2Signature, []byte{0, 0, 0, 1}, []byte("jp2c"), make([]byte, 7), []byte{15}, valid),
		"codestream box without SOC":    slices.Concat(jp2Signature, jp2Box("jp2c", valid[2:])),
		"raw JPEG data":                 jpegFrame(0xC0, 8, 10, 10, gray...),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := jpxRaster(t.Context(), data)
			require.ErrorIs(t, err, errPDFImageHeader)
			require.NotErrorIs(t, err, ErrPDFUnbounded)
		})
	}
	t.Run("every truncation of a valid header", func(t *testing.T) {
		for _, data := range [][]byte{valid, jp2File(valid)} {
			for end := range data {
				_, err := jpxRaster(t.Context(), data[:end])
				require.ErrorIs(t, err, errPDFImageHeader, "length %d", end)
			}
		}
	})
}

func TestJPXRasterStopsWhenCanceled(t *testing.T) {
	data := slices.Concat(jp2Signature, slices.Repeat(jp2Box("free", nil), imageHeaderCheckInterval), jp2Box("jp2c", jpxCodestreamHeader(10, 10, jpxGray...)))
	got, err := jpxRaster(t.Context(), data)
	require.NoError(t, err)
	require.Equal(t, int64(100), got.bytes)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = jpxRaster(ctx, data)
	require.ErrorIs(t, err, context.Canceled)
}

func FuzzJBIG2Raster(f *testing.F) {
	page := jbig2Seg(0, 48, jbig2PageInfo(8, 2))
	f.Add(page)
	f.Add(slices.Concat(page, jbig2MMRRegion(1)))
	f.Add(slices.Concat(jbig2Seg(0, 0, []byte{1}), jbig2Seg(1, 48, jbig2PageInfo(4960, 7016))))
	f.Add(jbig2Seg(0, 48, jbig2PageInfo(8, 0xFFFFFFFF)))
	f.Fuzz(func(t *testing.T, data []byte) {
		got, err := jbig2Raster(context.Background(), data)
		if err != nil {
			if !errors.Is(err, ErrPDFUnbounded) && !errors.Is(err, errPDFImageHeader) {
				t.Fatalf("unclassified error: %v", err)
			}
			return
		}
		if got.width <= 0 || got.height <= 0 || got.bytes != (got.width+7)/8*got.height {
			t.Fatalf("raster %+v is not a positive one-bit page", got)
		}
		fields := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, uint32(got.width)), uint32(got.height))
		if !bytes.Contains(data, fields) {
			t.Fatalf("input has no page information matching %+v", got)
		}
	})
}

func FuzzJPXRaster(f *testing.F) {
	f.Add(jpxCodestreamHeader(2480, 3508, jpxRGB...))
	f.Add(jp2File(jpxCodestreamHeader(10, 10, jpxGray...)))
	f.Add(jpxCodestreamHeader(10, 10, [3]byte{15, 1, 1}, [3]byte{7, 2, 2}))
	f.Add(jpxCodestreamHeader(0xFFFFFFFF, 0xFFFFFFFF, jpxRGB...))
	f.Add(jp2File(jpxCodestreamHeader(100, 100, jpxGray...), jp2PaletteBox(15, 15, 15, 15)))
	f.Fuzz(func(t *testing.T, data []byte) {
		got, err := jpxRaster(context.Background(), data)
		if err != nil {
			if !errors.Is(err, ErrPDFUnbounded) && !errors.Is(err, errPDFImageHeader) {
				t.Fatalf("unclassified error: %v", err)
			}
			return
		}
		if got.width <= 0 || got.height <= 0 || got.width >= 1<<32 || got.height >= 1<<32 {
			t.Fatalf("admitted dimensions %+v", got)
		}
		// One to sixteen bytes per pixel (four 16-bit components and four
		// 16-bit palette channels), or saturated when that would overflow.
		pixels := new(big.Int).Mul(big.NewInt(got.width), big.NewInt(got.height))
		most := new(big.Int).Mul(pixels, big.NewInt(16))
		if got.bytes == math.MaxInt64 {
			if most.IsInt64() {
				t.Fatalf("saturated a raster of at most %v bytes", most)
			}
		} else if big.NewInt(got.bytes).Cmp(pixels) < 0 || big.NewInt(got.bytes).Cmp(most) > 0 {
			t.Fatalf("raster %d is not 1 to 16 bytes per pixel of %dx%d", got.bytes, got.width, got.height)
		}
		if !bytes.Contains(data, jpxCodestream) {
			t.Fatalf("input has no SOC and SIZ for %+v", got)
		}
	})
}
