package formatdetect

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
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
	for range jpegMarkerCheckInterval {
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
