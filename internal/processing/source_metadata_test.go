package processing

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"image/color"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/emailmime"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/kit/packstore"
)

func TestExtractSourceMetadataFromSyntheticFormats(t *testing.T) {
	t.Parallel()
	ooxml := syntheticOOXML(t)
	locked, err := mediatest.EncryptPDF(t.Context(), mediatest.PDF(), "open-secret", "owner-secret", 128)
	require.NoError(t, err)
	for _, testCase := range []struct {
		name      string
		payload   []byte
		keys      []string
		sensitive string
		facts     map[string]document.SourceMetadataValueV1
	}{
		{name: "PDF info and XMP", payload: syntheticMetadataPDFWithInfo(9,
			"<< /Title (Quarterly report) /Author (Records Office, Inc.; Clerk, Jo) /Subject (Synthetic) /Keywords (one,two) /CreationDate (D:20240102030405) >>"),
			facts: map[string]document.SourceMetadataValueV1{"creators": listValue("Records Office, Inc.", "Clerk, Jo"), "keywords": listValue("one", "two")}, keys: []string{"created", "creators", "description", "keywords", "modified", "page_count", "pdf.info.embedded_file_count", "pdf.info.encrypted", "pdf.info.has_javascript", "pdf.info.has_launch_actions", "pdf.info.signature_field_count", "subject", "title"}},
		{name: "PDF locked", payload: locked, facts: map[string]document.SourceMetadataValueV1{"pdf.info.encrypted": {Kind: document.SourceMetadataBoolean, Boolean: new(true)}}, keys: []string{"pdf.info.encrypted"}},
		{name: "OOXML core, app, and custom", payload: ooxml, keys: []string{"created", "office.core.word_count", "office.custom.matter_number", "page_count", "title"}},
		{name: "RFC 5322 email", payload: []byte("From: Ada <ada@example.test>\r\nTo: Grace <grace@example.test>\r\nBcc: Private <private@example.test>\r\nSubject: Synthetic mail\r\nDate: Tue, 2 Jan 2024 03:04:05 -0700\r\n\r\nbody"), keys: []string{"email.bcc", "email.from", "email.sent", "email.subject", "email.to"}, sensitive: "email.bcc"},
		{name: "iCalendar", payload: []byte("BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nSUMMARY:Synthetic meeting\r\nDTSTART:20240102T030405\r\nDTEND:20240102T040405\r\nEND:VEVENT\r\nEND:VCALENDAR"), keys: []string{"calendar.event.e000001.end", "calendar.event.e000001.start", "title"}},
		{name: "iCalendar quoted colon, escapes and reminder", payload: []byte("BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\n" +
			"ORGANIZER;CN=\"Budget: Office\":mailto:clerk%2Bbudget@example.test\r\nSUMMARY:Budget\\, staffing\\; Q3\r\n" +
			"BEGIN:VALARM\r\nDESCRIPTION:This is an event reminder\r\nEND:VALARM\r\nEND:VEVENT\r\nEND:VCALENDAR"),
			facts: map[string]document.SourceMetadataValueV1{"creators": listValue(`"Budget: Office" <clerk+budget@example.test>`), "title": stringValue("Budget, staffing; Q3")},
			keys:  []string{"creators", "title"}},
		{name: "iCalendar with byte order mark", payload: []byte("\ufeffBEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nDESCRIPTION:Line one\\nLine two\r\nEND:VEVENT\r\nEND:VCALENDAR"),
			facts: map[string]document.SourceMetadataValueV1{"description": stringValue("Line one\nLine two")},
			keys:  []string{"description"}},
		{name: "JPEG EXIF", payload: syntheticExifJPEG(), keys: []string{"creators", "description", "media.container.animated", "media.container.format", "media.container.frame_count", "media.container.height_px", "media.container.kind", "media.container.width_px"}},
		{name: "ID3 media tags", payload: syntheticID3Tag(4,
			syntheticID3Frame{id: "TIT2", encoding: 3, text: []byte("Synthetic song")},
			syntheticID3Frame{id: "TPE1", encoding: 3, text: []byte("Records Office, Inc.\x00Clerk, Casey")},
			syntheticID3Frame{id: "TALB", encoding: 3, text: []byte("Synthetic album")}),
			facts: map[string]document.SourceMetadataValueV1{"creators": listValue("Records Office, Inc.", "Clerk, Casey")},
			keys:  []string{"creators", "media.id3.album", "title"}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), testCase.payload)
			require.NoError(t, err)
			keys := make([]string, 0, len(metadata.Fields))
			sensitive := map[string]bool{}
			facts := map[string]document.SourceMetadataValueV1{}
			for _, field := range metadata.Fields {
				keys = append(keys, field.Key)
				sensitive[field.Key] = field.Sensitive
				facts[field.Key] = field.Value
			}
			assert.ElementsMatch(t, testCase.keys, keys)
			for key, expected := range testCase.facts {
				assert.Equal(t, expected, facts[key])
			}
			if testCase.sensitive != "" {
				assert.True(t, sensitive[testCase.sensitive])
			}
			canonical, _, err := document.MarshalSourceMetadataV1(metadata)
			require.NoError(t, err)
			assert.NotContains(t, string(canonical), "source_path")
		})
	}
}

func listValue(values ...string) document.SourceMetadataValueV1 {
	return document.SourceMetadataValueV1{Kind: document.SourceMetadataStringList, Strings: values}
}

func stringValue(value string) document.SourceMetadataValueV1 {
	return document.SourceMetadataValueV1{Kind: document.SourceMetadataString, String: &value}
}

func TestExtractSourceMetadataReadsVisualContainerFacts(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name       string
		payload    []byte
		kind       string
		width      int64
		height     int64
		frames     int64
		durationMS int64
		animated   bool
	}{
		{name: "PNG", payload: mediatest.PNG(12, 8, color.Black), kind: "image", width: 12, height: 8, frames: 1},
		{name: "animated GIF", payload: mediatest.GIF(16, 10, 2), kind: "image", width: 16, height: 10, frames: 2, animated: true},
		{name: "WebP", payload: mediatest.WebP(20, 14), kind: "image", width: 20, height: 14, frames: 1},
		{name: "MP4", payload: mediatest.MP4(640, 368, 3500), kind: "video", width: 640, height: 368, durationMS: 3500},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), testCase.payload)
			require.NoError(t, err)
			kind, found := sourceMetadataString(metadata, "media.container.kind")
			require.True(t, found)
			assert.Equal(t, testCase.kind, kind)
			width, found := sourceMetadataInteger(metadata, "media.container.width_px")
			require.True(t, found)
			assert.Equal(t, testCase.width, width)
			height, found := sourceMetadataInteger(metadata, "media.container.height_px")
			require.True(t, found)
			assert.Equal(t, testCase.height, height)
			if testCase.frames > 0 {
				frames, found := sourceMetadataInteger(metadata, "media.container.frame_count")
				require.True(t, found)
				assert.Equal(t, testCase.frames, frames)
				animated, found := sourceMetadataBoolean(metadata, "media.container.animated")
				require.True(t, found)
				assert.Equal(t, testCase.animated, animated)
			}
			if testCase.durationMS > 0 {
				duration, found := sourceMetadataInteger(metadata, "media.container.duration_ms")
				require.True(t, found)
				assert.Equal(t, testCase.durationMS, duration)
			}
		})
	}
}

func TestExtractSourceMetadataReadsMP4CreationTime(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name    string
		payload []byte
	}{
		{name: "video", payload: mediatest.MP4(640, 368, 3500)},
		{name: "audio only", payload: mediatest.AACM4A()},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			payload := withQualifiedCreationTime(t, testCase.payload)

			metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), payload)
			require.NoError(t, err)
			assertQualifiedCreationTime(t, metadata)
			assert.Empty(t, metadata.Warnings)
		})
	}
}

// Compacting a fragmented MP4 appends an 8-byte marker, which can push the
// compacted metadata past the media reader's input limit.
func TestExtractLargeSourceMetadataRejectsCompactedM4AOverReaderLimit(t *testing.T) {
	t.Parallel()
	fixture := qualifiedM4AMetadataFixture(t)
	ftyp := fixture[:binary.BigEndian.Uint32(fixture)]
	moov := fixture[bytes.Index(fixture, []byte("moov"))-4:]
	padding := mediatest.Box("free", make([]byte, int(maxSourceMetadataWindowBytes)-len(ftyp)-len(moov)-8))
	payload := slices.Concat(ftyp, mediatest.Box("moov", slices.Concat(moov[8:], padding)), mediatest.Box("moof", nil))

	metadata, err := extractLargeSourceMetadata(
		t.Context(), bytes.NewReader(payload), int64(len(payload)), sourceMetadataTestSpool(t))
	require.NoError(t, err)
	_, found := sourceMetadataTimestamp(metadata, "created")
	assert.False(t, found)
	require.Len(t, metadata.Warnings, 1)
	assert.Equal(t, "unparseable_metadata", metadata.Warnings[0].Code)
}

func TestExtractSourceMetadataReadsTIFFPhotoFacts(t *testing.T) {
	t.Parallel()
	metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), syntheticRichExifTIFF())
	require.NoError(t, err)
	for key, want := range map[string]string{
		"media.container.format":        "tiff",
		"media.container.kind":          "image",
		"image.exif.camera_make":        "Fiction Camera Co.",
		"image.exif.camera_model":       "Model One",
		"image.exif.body_serial_number": "Body-001",
		"image.exif.lens_make":          "Fiction Lens Co.",
		"image.exif.lens_model":         "Prime 50mm",
	} {
		value, found := sourceMetadataString(metadata, key)
		require.True(t, found, key)
		assert.Equal(t, want, value, key)
	}
	for key, want := range map[string]int64{
		"media.container.width_px":  6000,
		"media.container.height_px": 4000,
		"image.exif.orientation":    6,
		"image.exif.iso":            800,
		"image.exif.pixel_width":    6000,
		"image.exif.pixel_height":   4000,
	} {
		value, found := sourceMetadataInteger(metadata, key)
		require.True(t, found, key)
		assert.Equal(t, want, value, key)
	}
	for key, want := range map[string]float64{
		"image.exif.exposure_time_seconds": 0.004,
		"image.exif.f_number":              2.8,
		"image.exif.exposure_bias_ev":      -1.0 / 3.0,
		"image.exif.focal_length_mm":       50,
	} {
		value, found := sourceMetadataNumber(metadata, key)
		require.True(t, found, key)
		assert.InDelta(t, want, value, 0.0000001, key)
	}
	for _, field := range metadata.Fields {
		if field.Key == "image.exif.body_serial_number" {
			assert.True(t, field.Sensitive)
		}
	}
	created, found := sourceMetadataTimestamp(metadata, "created")
	require.True(t, found)
	assert.Equal(t, "2024:01:02 03:04:05", created.Raw)
}

func TestExtractSourceMetadataReadsRawTIFFVariants(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name, format string
		magic        uint16
		standardISO  uint16
		rw2ISO       uint16
		wantISO      int64
	}{
		{name: "ORF original signature", format: "orf", magic: 0x4f52, standardISO: 640, wantISO: 640},
		{name: "ORF later signature", format: "orf", magic: 0x5352, standardISO: 640, wantISO: 640},
		{name: "RW2 fallback ISO", format: "rw2", magic: 0x0055, rw2ISO: 1250, wantISO: 1250},
		{name: "RW2 standard ISO wins", format: "rw2", magic: 0x0055, standardISO: 800, rw2ISO: 1250, wantISO: 800},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			root := []syntheticTIFFEntry{
				tiffLong(0x0100, 6000),
				tiffLong(0x0101, 4000),
				tiffASCII(0x010f, "Synthetic Camera Co."),
				tiffASCII(0x0110, "Model Raw"),
			}
			var exif []syntheticTIFFEntry
			if testCase.standardISO > 0 {
				exif = append(exif, tiffShort(0x8827, testCase.standardISO))
			}
			if testCase.rw2ISO > 0 {
				root = append(root, tiffShort(0x0017, testCase.rw2ISO))
			}
			metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), syntheticTIFF(testCase.magic, root, exif))
			require.NoError(t, err)
			format, found := sourceMetadataString(metadata, "media.container.format")
			require.True(t, found)
			assert.Equal(t, testCase.format, format)
			model, found := sourceMetadataString(metadata, "image.exif.camera_model")
			require.True(t, found)
			assert.Equal(t, "Model Raw", model)
			iso, found := sourceMetadataInteger(metadata, "image.exif.iso")
			require.True(t, found)
			assert.Equal(t, testCase.wantISO, iso)
		})
	}
}

func TestExtractSourceMetadataReadsRAFPhotoFacts(t *testing.T) {
	t.Parallel()
	metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), syntheticRAF())
	require.NoError(t, err)
	for key, want := range map[string]string{
		"media.container.format":  "raf",
		"media.container.kind":    "image",
		"image.exif.camera_make":  "Fiction Camera Co.",
		"image.exif.camera_model": "Model One",
	} {
		value, found := sourceMetadataString(metadata, key)
		require.True(t, found, key)
		assert.Equal(t, want, value, key)
	}
	for key, want := range map[string]int64{
		"media.container.width_px":  6240,
		"media.container.height_px": 4160,
		"image.exif.iso":            800,
	} {
		value, found := sourceMetadataInteger(metadata, key)
		require.True(t, found, key)
		assert.Equal(t, want, value, key)
	}
	assert.Empty(t, metadata.Warnings)
}

func TestExtractSourceMetadataReadsCR3PhotoFacts(t *testing.T) {
	t.Parallel()
	metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), syntheticCR3())
	require.NoError(t, err)
	for key, want := range map[string]string{
		"media.container.format":  "cr3",
		"media.container.kind":    "image",
		"image.exif.camera_make":  "Fiction Camera Co.",
		"image.exif.camera_model": "Model One",
		"image.exif.lens_model":   "Prime 50mm",
	} {
		value, found := sourceMetadataString(metadata, key)
		require.True(t, found, key)
		assert.Equal(t, want, value, key)
	}
	for key, want := range map[string]int64{
		"media.container.width_px":  6000,
		"media.container.height_px": 4000,
		"image.exif.orientation":    6,
		"image.exif.iso":            800,
		"image.exif.pixel_width":    6000,
		"image.exif.pixel_height":   4000,
	} {
		value, found := sourceMetadataInteger(metadata, key)
		require.True(t, found, key)
		assert.Equal(t, want, value, key)
	}
	exposure, found := sourceMetadataNumber(metadata, "image.exif.exposure_time_seconds")
	require.True(t, found)
	assert.InDelta(t, 0.004, exposure, 0.0000001)
	latitude, found := sourceMetadataString(metadata, "image.exif.gps_latitude")
	require.True(t, found)
	assert.Equal(t, "41.8750000", latitude)
	longitude, found := sourceMetadataString(metadata, "image.exif.gps_longitude")
	require.True(t, found)
	assert.Equal(t, "-87.6250000", longitude)
	gpsTimestamp, found := sourceMetadataTimestamp(metadata, "image.exif.gps_timestamp")
	require.True(t, found)
	assert.Equal(t, "2024-01-02T03:04:05Z", gpsTimestamp.Normalized)
	assert.Equal(t, document.SourceMetadataTimezoneUTC, gpsTimestamp.Timezone)
	assert.Empty(t, metadata.Warnings)
}

func TestExtractSourceMetadataOmitsIncompleteOrInvalidGPSCoordinates(t *testing.T) {
	t.Parallel()
	validLatitude := []syntheticTIFFEntry{
		tiffASCII(0x0001, "N"),
		tiffRationals(0x0002, [][2]uint32{{41, 1}, {52, 1}, {30, 1}}),
	}
	validLongitude := []syntheticTIFFEntry{
		tiffASCII(0x0003, "W"),
		tiffRationals(0x0004, [][2]uint32{{87, 1}, {37, 1}, {30, 1}}),
	}
	for _, testCase := range []struct {
		name    string
		entries []syntheticTIFFEntry
	}{
		{name: "missing longitude", entries: validLatitude},
		{name: "unknown latitude reference", entries: append([]syntheticTIFFEntry{
			tiffASCII(0x0001, "X"),
			tiffRationals(0x0002, [][2]uint32{{41, 1}, {52, 1}, {30, 1}}),
		}, validLongitude...)},
		{name: "lowercase latitude reference", entries: append([]syntheticTIFFEntry{
			tiffASCII(0x0001, "n"),
			tiffRationals(0x0002, [][2]uint32{{41, 1}, {52, 1}, {30, 1}}),
		}, validLongitude...)},
		{name: "latitude has wrong TIFF type", entries: append([]syntheticTIFFEntry{
			tiffASCII(0x0001, "N"),
			{tag: 0x0002, kind: 2, value: tiffRationals(0x0002, [][2]uint32{{41, 1}, {52, 1}, {30, 1}}).value},
		}, validLongitude...)},
		{name: "latitude outside range", entries: append([]syntheticTIFFEntry{
			tiffASCII(0x0001, "N"),
			tiffRationals(0x0002, [][2]uint32{{91, 1}, {0, 1}, {0, 1}}),
		}, validLongitude...)},
		{name: "minutes outside range", entries: append([]syntheticTIFFEntry{
			tiffASCII(0x0001, "N"),
			tiffRationals(0x0002, [][2]uint32{{41, 1}, {60, 1}, {0, 1}}),
		}, validLongitude...)},
		{name: "null island", entries: []syntheticTIFFEntry{
			tiffASCII(0x0001, "N"),
			tiffRationals(0x0002, [][2]uint32{{0, 1}, {0, 1}, {0, 1}}),
			tiffASCII(0x0003, "E"),
			tiffRationals(0x0004, [][2]uint32{{0, 1}, {0, 1}, {0, 1}}),
		}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), syntheticCR3WithDirectories(
				syntheticBMFFBox("CMT1", syntheticCR3CMT1()),
				syntheticBMFFBox("CMT4", syntheticTIFFRoot(testCase.entries)),
			))
			require.NoError(t, err)
			_, latitudeFound := sourceMetadataString(metadata, "image.exif.gps_latitude")
			_, longitudeFound := sourceMetadataString(metadata, "image.exif.gps_longitude")
			assert.False(t, latitudeFound)
			assert.False(t, longitudeFound)
			assert.Contains(t, sourceMetadataWarningCodes(metadata), "unparseable_metadata")
		})
	}
}

func TestExtractSourceMetadataOmitsIncompleteGPSTimestamp(t *testing.T) {
	t.Parallel()
	metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), syntheticCR3WithDirectories(
		syntheticBMFFBox("CMT1", syntheticCR3CMT1()),
		syntheticBMFFBox("CMT4", syntheticTIFFRoot([]syntheticTIFFEntry{
			tiffASCII(0x001d, "2024:01:02"),
		})),
	))
	require.NoError(t, err)

	_, found := sourceMetadataTimestamp(metadata, "image.exif.gps_timestamp")
	assert.False(t, found)
	assert.Contains(t, sourceMetadataWarningCodes(metadata), "unparseable_metadata")
}

func TestExtractSourceMetadataWarnsForMalformedGPSDirectory(t *testing.T) {
	t.Parallel()
	metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), syntheticTIFF(42,
		[]syntheticTIFFEntry{
			tiffLong(0x0100, 6000),
			tiffLong(0x0101, 4000),
			tiffLong(0x8825, 0xfffffff0),
		},
		nil,
	))
	require.NoError(t, err)

	assert.Contains(t, sourceMetadataWarningCodes(metadata), "unparseable_metadata")
}

func TestExtractSourceMetadataWarnsForDuplicateCR3Directory(t *testing.T) {
	t.Parallel()
	cmt1 := syntheticCR3CMT1()
	metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), syntheticCR3WithDirectories(
		syntheticBMFFBox("CMT1", cmt1),
		syntheticBMFFBox("CMT1", cmt1),
	))
	require.NoError(t, err)

	assert.Contains(t, sourceMetadataWarningCodes(metadata), "unparseable_metadata")
	format, found := sourceMetadataString(metadata, "media.container.format")
	require.True(t, found)
	assert.Equal(t, "cr3", format)
}

func TestExtractSourceMetadataWarnsForMalformedRAFOffsets(t *testing.T) {
	t.Parallel()
	payload := syntheticRAF()
	binary.BigEndian.PutUint32(payload[sourceMetadataRAFDirectoryOffset:], uint32(len(payload)+1))

	metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), payload)
	require.NoError(t, err)
	assert.Contains(t, sourceMetadataWarningCodes(metadata), "unparseable_metadata")
	format, found := sourceMetadataString(metadata, "media.container.format")
	require.True(t, found)
	assert.Equal(t, "raf", format)
}

func TestExtractSourceMetadataKeepsRAFDirectoryInsideDeclaredBounds(t *testing.T) {
	t.Parallel()
	payload := syntheticRAF()
	binary.BigEndian.PutUint32(payload[sourceMetadataRAFDirectoryLength:], 4)

	metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), payload)
	require.NoError(t, err)
	assert.Contains(t, sourceMetadataWarningCodes(metadata), "unparseable_metadata")
	_, found := sourceMetadataInteger(metadata, "media.container.width_px")
	assert.False(t, found)
}

func TestExtractSourceMetadataRejectsOverlappingRAFMetadataRegions(t *testing.T) {
	t.Parallel()
	payload := syntheticRAF()
	jpegOffset := int(binary.BigEndian.Uint32(payload[sourceMetadataRAFJPEGOffset:]))
	directoryOffset := jpegOffset + 2
	directory := append([]byte(nil), payload[len(payload)-12:]...)
	copy(payload[directoryOffset:], directory)
	binary.BigEndian.PutUint32(payload[sourceMetadataRAFDirectoryOffset:], uint32(directoryOffset))
	binary.BigEndian.PutUint32(payload[sourceMetadataRAFDirectoryLength:], uint32(len(directory)))

	metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), payload)
	require.NoError(t, err)
	assert.Contains(t, sourceMetadataWarningCodes(metadata), "unparseable_metadata")
	_, found := sourceMetadataInteger(metadata, "media.container.width_px")
	assert.False(t, found)
}

func TestExtractSourceMetadataReadsOOXMLAppProperties(t *testing.T) {
	t.Parallel()
	metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), syntheticOOXML(t))
	require.NoError(t, err)
	pages, found := sourceMetadataInteger(metadata, "page_count")
	require.True(t, found)
	assert.Equal(t, int64(7), pages)
	words, found := sourceMetadataInteger(metadata, "office.core.word_count")
	require.True(t, found)
	assert.Equal(t, int64(321), words)
}

func TestExtractSourceMetadataFromSyntheticDOCX(t *testing.T) {
	t.Parallel()
	assertQualifiedOOXMLMetadata(t, "docx", "word/document.xml",
		"TestExtractSourceMetadataFromSyntheticDOCX")
}

func TestExtractSourceMetadataFromSyntheticPPTX(t *testing.T) {
	t.Parallel()
	assertQualifiedOOXMLMetadata(t, "pptx", "ppt/presentation.xml",
		"TestExtractSourceMetadataFromSyntheticPPTX")
}

func TestExtractSourceMetadataFromSyntheticXLSX(t *testing.T) {
	t.Parallel()
	assertQualifiedOOXMLMetadata(t, "xlsx", "xl/workbook.xml",
		"TestExtractSourceMetadataFromSyntheticXLSX")
}

func assertQualifiedOOXMLMetadata(t *testing.T, catalogID, familyPart, evidence string) {
	t.Helper()
	metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), syntheticOOXMLFamily(t, familyPart))
	require.NoError(t, err)
	title, found := sourceMetadataString(metadata, "title")
	require.True(t, found)
	assert.Equal(t, "Synthetic office", title)
	pages, found := sourceMetadataInteger(metadata, "page_count")
	require.True(t, found)
	assert.Equal(t, int64(7), pages)
	_, qualified := canonical.LookupFormatQualification(canonical.FormatQualificationQuery{
		CatalogID: catalogID, Capability: canonical.FormatCapabilityMetadata,
		Evidence: evidence, ImplementationID: SourceMetadataImplementationID,
		InputKind: canonical.FormatInputOriginalFile,
	})
	assert.True(t, qualified, "executed %s fixture is absent from the qualification manifest", catalogID)
}

func TestExtractSourceMetadataUsesVerifiedPDFPageTree(t *testing.T) {
	t.Parallel()
	metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), syntheticMetadataPDF(2))
	require.NoError(t, err)
	pageCount, found := sourceMetadataInteger(metadata, "page_count")
	require.True(t, found)
	assert.Equal(t, int64(2), pageCount,
		"an unrelated earlier /Count must not override the catalog page tree")

	malformed, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), []byte("%PDF-1.7 /Count 99"))
	require.NoError(t, err)
	_, found = sourceMetadataInteger(malformed, "page_count")
	assert.False(t, found)
	assert.Contains(t, sourceMetadataWarningCodes(malformed), "unparseable_pdf_pages")
}

func TestExtractSourceMetadataUsesAuthoritativePDFInfo(t *testing.T) {
	t.Parallel()
	metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), syntheticMetadataPDF(1))
	require.NoError(t, err)
	title, found := sourceMetadataString(metadata, "title")
	require.True(t, found)
	assert.Equal(t, "Quarterly report", title)
}

func TestExtractSourceMetadataPreservesPDFPagesWhenInfoFieldIsMalformed(t *testing.T) {
	t.Parallel()
	metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), syntheticMetadataPDFWithInfo(2,
		"<< /Title 42 /Author (Ada) /Subject (Synthetic) >>"))
	require.NoError(t, err)
	pageCount, found := sourceMetadataInteger(metadata, "page_count")
	require.True(t, found)
	assert.Equal(t, int64(2), pageCount)
	creators, found := sourceMetadataStrings(metadata, "creators")
	require.True(t, found)
	assert.Equal(t, []string{"Ada"}, creators)
	assert.Contains(t, sourceMetadataWarningCodes(metadata), "unparseable_pdf_metadata")
	assert.NotContains(t, sourceMetadataWarningCodes(metadata), "unparseable_pdf_pages")
}

func TestExtractSourceMetadataPreservesPDFPagesWhenXMPIsMalformed(t *testing.T) {
	t.Parallel()
	metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), syntheticMetadataPDFWithInfoAndMetadata(2,
		"<< /Title (Quarterly report) >>",
		"<< /Type /Metadata /Subtype /XML /Filter /FlateDecode /Length 4 >>\nstream\nnope\nendstream"))
	require.NoError(t, err)
	pageCount, found := sourceMetadataInteger(metadata, "page_count")
	require.True(t, found)
	assert.Equal(t, int64(2), pageCount)
	title, found := sourceMetadataString(metadata, "title")
	require.True(t, found)
	assert.Equal(t, "Quarterly report", title)
	assert.Contains(t, sourceMetadataWarningCodes(metadata), "unparseable_pdf_metadata")
	assert.NotContains(t, sourceMetadataWarningCodes(metadata), "unparseable_pdf_pages")
}

func TestExtractID3TextEncodingsAndFrameBoundary(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name     string
		version  byte
		encoding byte
		text     []byte
		want     string
	}{
		{name: "Latin-1", version: 3, encoding: 0, text: []byte{'C', 'a', 'f', 0xe9}, want: "Café"},
		{name: "UTF-16 with BOM", version: 3, encoding: 1, text: []byte{0xfe, 0xff, 0x00, 'C', 0x00, 'a', 0x00, 'f', 0x00, 0xe9}, want: "Café"},
		{name: "UTF-16BE", version: 4, encoding: 2, text: []byte{0x00, 'C', 0x00, 'a', 0x00, 'f', 0x00, 0xe9}, want: "Café"},
		{name: "UTF-8", version: 4, encoding: 3, text: []byte("Café"), want: "Café"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), syntheticID3TextTag(testCase.version, testCase.encoding, testCase.text))
			require.NoError(t, err)
			title, found := sourceMetadataString(metadata, "title")
			require.True(t, found)
			assert.Equal(t, testCase.want, title)
		})
	}

	metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), append(syntheticID3TextTag(4, 3, nil), []byte("TIT2\x00Decoy audio bytes")...))
	require.NoError(t, err)
	_, found := sourceMetadataString(metadata, "title")
	assert.False(t, found)
}

func TestExtractXMLTextDoesNotCopyWrittenFrames(t *testing.T) {
	t.Parallel()
	collector := metadataCollector{record: new(emptySourceMetadata()), seen: map[string]bool{}}
	require.NotPanics(t, func() {
		collector.extractXMLText([]byte(`<root>prefix<group><title>Synthetic</title></group></root>`), "office.core")
	})
	title, found := sourceMetadataString(*collector.record, "title")
	require.True(t, found)
	assert.Equal(t, "Synthetic", title)

	metadata := emptySourceMetadata()
	collector = metadataCollector{record: &metadata, seen: map[string]bool{}}
	collector.extractXMLText([]byte(`<root><title>`+strings.Repeat("x", document.MaxSourceMetadataValueBytes+1)+`</title></root>`), "office.core")
	_, found = sourceMetadataString(metadata, "title")
	assert.False(t, found)
	assert.Contains(t, sourceMetadataWarningCodes(metadata), "value_too_large")
}

func TestExtractXMLTextReadsXMPAttributesAndRDFCollections(t *testing.T) {
	t.Parallel()
	const xmp = `<x:xmpmeta xmlns:x="adobe:ns:meta/" xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#" xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:xmp="http://ns.adobe.com/xap/1.0/">
		<rdf:RDF><rdf:Description xmp:CreateDate="2024-01-02T03:04:05Z">
			<dc:title><rdf:Alt><rdf:li xml:lang="fr">Rapport</rdf:li><rdf:li xml:lang="x-default">Synthetic report</rdf:li></rdf:Alt></dc:title>
			<dc:creator><rdf:Seq><rdf:li>Ada</rdf:li><rdf:li>Grace</rdf:li></rdf:Seq></dc:creator>
		</rdf:Description></rdf:RDF>
	</x:xmpmeta>`

	t.Run("attribute", func(t *testing.T) {
		metadata := emptySourceMetadata()
		collector := metadataCollector{record: &metadata, seen: map[string]bool{}}
		collector.extractXMLText([]byte(xmp), "xmp")
		created, found := sourceMetadataTimestamp(metadata, "created")
		require.True(t, found)
		assert.Equal(t, "2024-01-02T03:04:05Z", created.Raw)
	})
	t.Run("collection", func(t *testing.T) {
		metadata := emptySourceMetadata()
		collector := metadataCollector{record: &metadata, seen: map[string]bool{}}
		collector.extractXMLText([]byte(xmp), "xmp")
		title, found := sourceMetadataString(metadata, "title")
		require.True(t, found)
		assert.Equal(t, "Synthetic report", title)
		creators, found := sourceMetadataStrings(metadata, "creators")
		require.True(t, found)
		assert.Equal(t, []string{"Ada", "Grace"}, creators)
	})
}

func TestExtractXMLTextSkipsXMPStructureAndUnknownNamespaces(t *testing.T) {
	t.Parallel()
	t.Run("RDF structure", func(t *testing.T) {
		metadata := emptySourceMetadata()
		collector := metadataCollector{record: &metadata, seen: map[string]bool{}}
		collector.extractXMLText([]byte(`<rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#" xmlns:dc="http://purl.org/dc/elements/1.1/"><rdf:Description><dc:title>Synthetic title</dc:title></rdf:Description></rdf:RDF>`), "xmp")
		_, found := sourceMetadataString(metadata, "description")
		assert.False(t, found)
	})
	t.Run("unknown property namespace", func(t *testing.T) {
		metadata := emptySourceMetadata()
		collector := metadataCollector{record: &metadata, seen: map[string]bool{}}
		collector.extractXMLText([]byte(`<rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#" xmlns:unknown="https://example.test/xmp"><rdf:Description><unknown:title>Fabricated title</unknown:title></rdf:Description></rdf:RDF>`), "xmp")
		_, found := sourceMetadataString(metadata, "title")
		assert.False(t, found)
	})
}

func TestExtractImageIgnoresMetadataLikeEntropyBytes(t *testing.T) {
	t.Parallel()
	data := append([]byte{0xff, 0xd8, 0xff, 0xda, 0x00, 0x02}, []byte("ImageDescription=Fabricated entropy\x00")...)
	data = append(data, 0xff, 0xd9)
	metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), data)
	require.NoError(t, err)
	_, found := sourceMetadataString(metadata, "description")
	assert.False(t, found)
}

func TestMalformedXMLMetadataEmitsWarnings(t *testing.T) {
	t.Parallel()
	t.Run("generic", func(t *testing.T) {
		metadata := emptySourceMetadata()
		collector := metadataCollector{record: &metadata, seen: map[string]bool{}}
		collector.extractXMLText([]byte(`<root><title>Partial title</title><description>`), "xmp")
		assert.Contains(t, sourceMetadataWarningCodes(metadata), "malformed_metadata")
	})
	t.Run("office custom", func(t *testing.T) {
		metadata := emptySourceMetadata()
		collector := metadataCollector{record: &metadata, seen: map[string]bool{}}
		collector.extractOfficeCustom([]byte(`<Properties><property name="Matter Number"><lpwstr>MAT-001`))
		assert.Contains(t, sourceMetadataWarningCodes(metadata), "malformed_metadata")
	})
	t.Run("office app", func(t *testing.T) {
		metadata := emptySourceMetadata()
		collector := metadataCollector{record: &metadata, seen: map[string]bool{}}
		collector.extractOfficeApp([]byte(`<Properties><Pages>7</Pages>`))
		assert.Contains(t, sourceMetadataWarningCodes(metadata), "malformed_metadata")
	})
}

func TestExtractCalendarRetainsUnsupportedNamedTimezone(t *testing.T) {
	t.Parallel()
	metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), []byte("BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nDTSTART;TZID=America/New_York:20240102T030405\r\nEND:VEVENT\r\nEND:VCALENDAR"))
	require.NoError(t, err)
	raw, found := sourceMetadataString(metadata, "calendar.event.e000001.start.raw")
	require.True(t, found)
	assert.Equal(t, "20240102T030405", raw)
	_, found = sourceMetadataTimestamp(metadata, "calendar.event.e000001.start")
	assert.False(t, found)
	assert.Contains(t, sourceMetadataWarningCodes(metadata), "unsupported_timezone")
}

func TestMetadataCollectorBoundsLabelsAndAggregateValues(t *testing.T) {
	t.Parallel()
	metadata := emptySourceMetadata()
	collector := metadataCollector{record: &metadata, seen: map[string]bool{}}
	collector.extractOfficeCustom([]byte(`<Properties><property name="` +
		strings.Repeat("a", 257) + `"><lpwstr>value</lpwstr></property></Properties>`))
	for index := range 70 {
		collector.string(fmt.Sprintf("office.custom.field_%d", index), "office.custom",
			fmt.Sprintf("Field%d", index), strings.Repeat(`"`, document.MaxSourceMetadataValueBytes), false)
	}
	_, _, err := document.MarshalSourceMetadataV1(metadata)
	require.NoError(t, err)
	assert.Contains(t, sourceMetadataWarningCodes(metadata), "invalid_label")
	assert.Contains(t, sourceMetadataWarningCodes(metadata), "aggregate_value_limit")
}

func TestCanonicalSourceMetadataResultPublishesWarningForInvalidExtraction(t *testing.T) {
	t.Parallel()
	metadata := emptySourceMetadata()
	metadata.Fields = append(metadata.Fields, document.SourceMetadataFieldV1{
		Key: "forbidden", Namespace: "xmp", SourceField: "Synthetic",
		Value: document.SourceMetadataValueV1{Kind: document.SourceMetadataString, String: new("value")},
	})

	bounded := canonicalSourceMetadataResult(metadata)
	canonical, _, err := document.MarshalSourceMetadataV1(bounded)
	require.NoError(t, err)
	assert.Empty(t, bounded.Fields)
	assert.Equal(t, []string{"extraction_limit"}, sourceMetadataWarningCodes(bounded))
	assert.NotEmpty(t, canonical)
}

func TestExtractSourceMetadataUsesSharedEmailInterpretation(t *testing.T) {
	t.Parallel()
	for _, zone := range []string{"XYZ", "-0700", "GMT", ""} {
		t.Run(zone, func(t *testing.T) {
			date := strings.TrimSpace("Tue, 2 Jan 2024 03:04:05 " + zone)
			payload := []byte("From: =?UTF-8?Q?Ad=C3=A1?= <ada@example.test>\r\n" +
				"Subject: =?UTF-8?Q?Synthetic_caf=C3=A9?=\r\nDate: " + date + "\r\n" +
				"Received: from sender.example.test\r\n\tby receiver.example.test\r\n\r\nLook for %PDF-")
			digest := sha256.Sum256(payload)
			decoded, err := emailmime.Decode(t.Context(), hex.EncodeToString(digest[:]),
				int64(len(payload)), bytes.NewReader(payload), sourceMetadataTestSpool(t))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, decoded.Close()) })
			message := decoded.Evidence.Inventory.Messages[0]
			metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), payload)
			require.NoError(t, err)
			from, found := sourceMetadataString(metadata, "email.from")
			require.True(t, found)
			assert.Equal(t, *message.Fields.From[0].Text, from)
			subject, found := sourceMetadataString(metadata, "email.subject")
			require.True(t, found)
			assert.Equal(t, *message.Fields.Subject[0].Text, subject)
			received, found := sourceMetadataStrings(metadata, "email.received")
			require.True(t, found)
			assert.Equal(t, []string{"from sender.example.test by receiver.example.test"}, received)
			sent, found := sourceMetadataTimestamp(metadata, "email.sent")
			switch message.Date.TimezoneState {
			case document.EmailTimezoneUnknownNamed:
				assert.False(t, found)
				raw, found := sourceMetadataString(metadata, "email.sent.raw")
				require.True(t, found)
				assert.Equal(t, date, raw)
				assert.Contains(t, sourceMetadataWarningCodes(metadata), "unsupported_timezone")
			case document.EmailTimezoneMissing:
				require.True(t, found)
				assert.Equal(t, *message.Date.Civil, sent.Normalized)
				assert.Equal(t, document.SourceMetadataTimezoneOmitted, sent.Timezone)
			default:
				require.True(t, found)
				parsed, err := time.Parse(time.RFC3339, sent.Normalized)
				require.NoError(t, err)
				assert.Equal(t, *message.Date.UTC, parsed.UTC().Format(time.RFC3339))
				assert.Equal(t, date, sent.Raw)
			}
		})
	}
}

func TestExtractSourceMetadataWarnsForUndecodableEmailFields(t *testing.T) {
	t.Parallel()
	for _, header := range []string{"From", "To", "Cc", "Bcc", "Subject"} {
		metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), []byte(header+": \xff\r\n\r\nbody"))
		require.NoError(t, err)
		assert.Empty(t, metadata.Fields)
		assert.Contains(t, sourceMetadataWarningCodes(metadata), "unparseable_metadata", header)
	}
	metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), []byte("From: invalid-address\r\n\r\nbody"))
	require.NoError(t, err)
	from, found := sourceMetadataString(metadata, "email.from")
	require.True(t, found)
	assert.Equal(t, "invalid-address", from)
	assert.Contains(t, sourceMetadataWarningCodes(metadata), "unparseable_metadata")
}

func TestExtractSourceMetadataRejectsUnsupportedTextAndXML(t *testing.T) {
	t.Parallel()
	for _, payload := range []string{`<rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#" xmlns="http://purl.org/rss/1.0/"><channel rdf:about="https://example.test/feed"/></rdf:RDF>`, "", "plain text\r\n\r\nbody", "\r\nFrom: body@example.test\r\n", `<?xml version="1.0"?><note/>`} {
		metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), []byte(payload))
		require.NoError(t, err)
		assert.Empty(t, metadata.Fields)
		assert.Contains(t, sourceMetadataWarningCodes(metadata), "unsupported_format")
	}
}

func TestExtractSourceMetadataOwnsEmailSpool(t *testing.T) { //nolint:paralleltest // t.Setenv rewrites TMPDIR, TMP, and TEMP
	spool := sourceMetadataTestSpool(t)
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, filepath.Join(spool, "missing"))
	}
	payload := []byte("Subject: Synthetic message\r\n\r\nbody")
	metadata, err := ExtractSourceMetadata(t.Context(), spool, payload)
	require.NoError(t, err)
	subject, found := sourceMetadataString(metadata, "email.subject")
	require.True(t, found)
	assert.Equal(t, "Synthetic message", subject)
	entries, err := os.ReadDir(spool)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestExtractSourceMetadataParsesMultipartAttachmentHeaders(t *testing.T) {
	t.Parallel()
	payload := strings.Join([]string{
		"From: Ada <ada@example.test>",
		"Subject: Attachments",
		`Content-Type: multipart/mixed; boundary="synthetic-boundary"`,
		"",
		"--synthetic-boundary",
		"Content-Type: text/plain",
		"",
		"literal Content-Disposition: attachment is not a MIME part header",
		"--synthetic-boundary",
		"content-disposition: ATTACHMENT; filename=one.txt",
		"",
		"one",
		"--synthetic-boundary",
		"Content-Disposition:",
		" attachment; filename=two.txt",
		"",
		"two",
		"--synthetic-boundary--",
		"",
	}, "\r\n")
	metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), []byte(payload))
	require.NoError(t, err)
	count, found := sourceMetadataInteger(metadata, "attachment_count")
	require.True(t, found)
	assert.Equal(t, int64(2), count)

	metadata, err = ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), []byte(strings.ReplaceAll(payload, "--synthetic-boundary--\r\n", "")))
	require.NoError(t, err)
	_, found = sourceMetadataInteger(metadata, "attachment_count")
	assert.False(t, found)
	assert.Contains(t, sourceMetadataWarningCodes(metadata), "unparseable_attachments")
}

func sourceMetadataInteger(metadata document.SourceMetadataV1, key string) (int64, bool) {
	for _, field := range metadata.Fields {
		if field.Key == key && field.Value.Integer != nil {
			return *field.Value.Integer, true
		}
	}
	return 0, false
}

func sourceMetadataNumber(metadata document.SourceMetadataV1, key string) (float64, bool) {
	for _, field := range metadata.Fields {
		if field.Key == key && field.Value.Number != nil {
			return *field.Value.Number, true
		}
	}
	return 0, false
}

func sourceMetadataBoolean(metadata document.SourceMetadataV1, key string) (bool, bool) {
	for _, field := range metadata.Fields {
		if field.Key == key && field.Value.Boolean != nil {
			return *field.Value.Boolean, true
		}
	}
	return false, false
}

func sourceMetadataString(metadata document.SourceMetadataV1, key string) (string, bool) {
	for _, field := range metadata.Fields {
		if field.Key == key && field.Value.Kind == document.SourceMetadataString {
			return *field.Value.String, true
		}
	}
	return "", false
}

func sourceMetadataStrings(metadata document.SourceMetadataV1, key string) ([]string, bool) {
	for _, field := range metadata.Fields {
		if field.Key == key && field.Value.Kind == document.SourceMetadataStringList {
			return field.Value.Strings, true
		}
	}
	return nil, false
}

func sourceMetadataTimestamp(metadata document.SourceMetadataV1, key string) (document.SourceMetadataTimestampV1, bool) {
	for _, field := range metadata.Fields {
		if field.Key == key && field.Value.Timestamp != nil {
			return *field.Value.Timestamp, true
		}
	}
	return document.SourceMetadataTimestampV1{}, false
}

func sourceMetadataWarningCodes(metadata document.SourceMetadataV1) []string {
	codes := make([]string, 0, len(metadata.Warnings))
	for _, warning := range metadata.Warnings {
		codes = append(codes, warning.Code)
	}
	return codes
}

func syntheticMetadataPDF(pageCount int) []byte {
	return syntheticMetadataPDFWithInfo(pageCount,
		"<< /Title (Quarterly report) /Author (Ada; Grace) /Subject (Synthetic) /Keywords (one,two) /CreationDate (D:20240102030405) >>")
}

func syntheticMetadataPDFWithInfo(pageCount int, info string) []byte {
	xmp := `<x:xmpmeta xmlns:x="adobe:ns:meta/" xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#" xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:xmp="http://ns.adobe.com/xap/1.0/"><rdf:RDF><rdf:Description xmp:ModifyDate="2024-01-03T04:05:06Z"><dc:description><rdf:Alt><rdf:li xml:lang="x-default">Synthetic PDF description</rdf:li></rdf:Alt></dc:description></rdf:Description></rdf:RDF></x:xmpmeta>`
	return syntheticMetadataPDFWithInfoAndMetadata(pageCount, info,
		fmt.Sprintf("<< /Type /Metadata /Subtype /XML /Length %d >>\nstream\n%s\nendstream", len(xmp), xmp))
}

func syntheticMetadataPDFWithInfoAndMetadata(pageCount int, info, metadata string) []byte {
	kids := make([]string, 0, pageCount)
	objects := []string{
		"",
		"",
	}
	for index := range pageCount {
		kids = append(kids, fmt.Sprintf("%d 0 R", index+3))
		objects = append(objects, fmt.Sprintf(
			"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Label (page-%d) >>", index+1))
	}
	objects[1] = fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), pageCount)
	objects = append(objects, "<< /Length 14 >>\nstream\n/Title (Decoy)\nendstream")
	infoObject := len(objects) + 1
	objects = append(objects, info)
	metadataObject := len(objects) + 1
	objects = append(objects, metadata)
	objects[0] = fmt.Sprintf("<< /Type /Catalog /Pages 2 0 R /Metadata %d 0 R /Count 99 >>", metadataObject)
	var output bytes.Buffer
	_, _ = output.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objects))
	for index, object := range objects {
		offsets[index] = output.Len()
		_, _ = fmt.Fprintf(&output, "%d 0 obj\n%s\nendobj\n", index+1, object)
	}
	xref := output.Len()
	_, _ = fmt.Fprintf(&output, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for _, offset := range offsets {
		_, _ = fmt.Fprintf(&output, "%010d 00000 n \n", offset)
	}
	_, _ = fmt.Fprintf(&output,
		"trailer\n<< /Size %d /Root 1 0 R /Info %d 0 R >>\nstartxref\n%d\n%%%%EOF\n",
		len(objects)+1, infoObject, xref)
	return output.Bytes()
}

func syntheticID3TextTag(version, encoding byte, text []byte) []byte {
	return syntheticID3Tag(version, syntheticID3Frame{id: "TIT2", encoding: encoding, text: text})
}

func syntheticExifJPEG() []byte {
	description := []byte("Synthetic image\x00")
	artist := []byte("Ada\x00")
	const directoryEnd = 38
	tiff := make([]byte, directoryEnd+len(description)+len(artist))
	copy(tiff, "II")
	binary.LittleEndian.PutUint16(tiff[2:4], 42)
	binary.LittleEndian.PutUint32(tiff[4:8], 8)
	binary.LittleEndian.PutUint16(tiff[8:10], 2)
	for _, entry := range []struct {
		offset int
		tag    uint16
		value  []byte
		start  int
	}{
		{offset: 10, tag: 0x010e, value: description, start: directoryEnd},
		{offset: 22, tag: 0x013b, value: artist, start: directoryEnd + len(description)},
	} {
		binary.LittleEndian.PutUint16(tiff[entry.offset:], entry.tag)
		binary.LittleEndian.PutUint16(tiff[entry.offset+2:], 2)
		binary.LittleEndian.PutUint32(tiff[entry.offset+4:], uint32(len(entry.value)))
		binary.LittleEndian.PutUint32(tiff[entry.offset+8:], uint32(entry.start))
		copy(tiff[entry.start:], entry.value)
	}
	segment := append([]byte("Exif\x00\x00"), tiff...)
	app1 := []byte{0xff, 0xe1, 0, 0}
	binary.BigEndian.PutUint16(app1[2:4], uint16(len(segment)+2))
	jpeg := mediatest.JPEG(40, 30, color.Black)
	result := append([]byte{}, jpeg[:2]...)
	result = append(result, app1...)
	result = append(result, segment...)
	return append(result, jpeg[2:]...)
}

func syntheticRAF() []byte {
	tiff := syntheticRichExifTIFF()
	segment := append([]byte("Exif\x00\x00"), tiff...)
	app1 := []byte{0xff, 0xe1, 0, 0}
	binary.BigEndian.PutUint16(app1[2:4], uint16(len(segment)+2))
	baseJPEG := mediatest.JPEG(40, 30, color.Black)
	jpeg := append([]byte{}, baseJPEG[:2]...)
	jpeg = append(jpeg, app1...)
	jpeg = append(jpeg, segment...)
	jpeg = append(jpeg, baseJPEG[2:]...)

	cfa := make([]byte, 12)
	binary.BigEndian.PutUint32(cfa[:4], 1)
	binary.BigEndian.PutUint16(cfa[4:6], sourceMetadataRAFImageSizeTag)
	binary.BigEndian.PutUint16(cfa[6:8], 4)
	binary.BigEndian.PutUint16(cfa[8:10], 4160)
	binary.BigEndian.PutUint16(cfa[10:12], 6240)

	jpegOffset := sourceMetadataRAFHeaderBytes
	cfaOffset := jpegOffset + len(jpeg)
	payload := make([]byte, cfaOffset+len(cfa))
	copy(payload, sourceMetadataRAFSignature)
	binary.BigEndian.PutUint32(payload[sourceMetadataRAFJPEGOffset:], uint32(jpegOffset))
	binary.BigEndian.PutUint32(payload[sourceMetadataRAFJPEGOffset+4:], uint32(len(jpeg)))
	binary.BigEndian.PutUint32(payload[sourceMetadataRAFDirectoryOffset:], uint32(cfaOffset))
	binary.BigEndian.PutUint32(payload[sourceMetadataRAFDirectoryLength:], uint32(len(cfa)))
	copy(payload[jpegOffset:], jpeg)
	copy(payload[cfaOffset:], cfa)
	return payload
}

type syntheticTIFFEntry struct {
	tag   uint16
	kind  uint16
	value []byte
}

func syntheticRichExifTIFF() []byte {
	return syntheticTIFF(42,
		[]syntheticTIFFEntry{
			tiffLong(0x0100, 6000),
			tiffLong(0x0101, 4000),
			tiffASCII(0x010f, "Fiction Camera Co."),
			tiffASCII(0x0110, "Model One"),
			tiffShort(0x0112, 6),
		},
		[]syntheticTIFFEntry{
			tiffRational(0x829a, 1, 250, false),
			tiffRational(0x829d, 28, 10, false),
			tiffShort(0x8827, 800),
			tiffASCII(0x9003, "2024:01:02 03:04:05"),
			tiffRational(0x9204, -1, 3, true),
			tiffRational(0x920a, 50, 1, false),
			tiffLong(0xa002, 6000),
			tiffLong(0xa003, 4000),
			tiffASCII(0xa431, "Body-001"),
			tiffASCII(0xa433, "Fiction Lens Co."),
			tiffASCII(0xa434, "Prime 50mm"),
		},
	)
}

func TestTopLevelBoxWalkersCapBoxCount(t *testing.T) {
	t.Parallel()
	padding := func(count int) []byte {
		free := syntheticBMFFBox("free", nil)
		out := make([]byte, 0, count*len(free))
		for range count {
			out = append(out, free...)
		}
		return out
	}
	cr3 := syntheticCR3()
	ftypLen := int(binary.BigEndian.Uint32(cr3[:4]))
	ftyp, moov := cr3[:ftypLen], cr3[ftypLen:]
	mp4 := mediatest.MP4(64, 48, 1000)
	mp4Ftyp := mp4[:int(binary.BigEndian.Uint32(mp4[:4]))]
	mp4Rest := mp4[len(mp4Ftyp):]

	t.Run("CR3 within cap", func(t *testing.T) {
		data := append(append(append([]byte(nil), ftyp...), padding(maxSourceMetadataTopLevelBoxes-2)...), moov...)
		_, size, warning, err := findCR3Moov(bytes.NewReader(data), int64(len(data)))
		require.NoError(t, err)
		require.Nil(t, warning)
		assert.Positive(t, size)
	})
	t.Run("CR3 over cap", func(t *testing.T) {
		data := append(append(append([]byte(nil), ftyp...), padding(maxSourceMetadataTopLevelBoxes)...), moov...)
		_, _, warning, err := findCR3Moov(bytes.NewReader(data), int64(len(data)))
		require.NoError(t, err)
		require.NotNil(t, warning)
		assert.Equal(t, "CR3 top-level box structure is malformed", warning.Detail)
	})
	t.Run("MP4 within cap", func(t *testing.T) {
		data := append(append(append([]byte(nil), mp4Ftyp...), padding(maxSourceMetadataTopLevelBoxes-3)...), mp4Rest...)
		compact, warning, err := compactMP4SourceMetadata(bytes.NewReader(data), int64(len(data)))
		require.NoError(t, err)
		require.Nil(t, warning)
		assert.NotEmpty(t, compact)
	})
	t.Run("MP4 over cap", func(t *testing.T) {
		data := append(append(append([]byte(nil), mp4Ftyp...), padding(maxSourceMetadataTopLevelBoxes)...), mp4Rest...)
		_, warning, err := compactMP4SourceMetadata(bytes.NewReader(data), int64(len(data)))
		require.NoError(t, err)
		require.NotNil(t, warning)
		assert.Equal(t, "MP4 top-level box structure is malformed", warning.Detail)
	})
}

func syntheticCR3() []byte {
	return syntheticCR3WithDirectories(
		syntheticBMFFBox("CMT1", syntheticCR3CMT1()),
		syntheticBMFFBox("CMT2", syntheticTIFFRoot([]syntheticTIFFEntry{
			tiffRational(0x829a, 1, 250, false),
			tiffRational(0x829d, 28, 10, false),
			tiffShort(0x8827, 800),
			tiffASCII(0x9003, "2024:01:02 03:04:05"),
			tiffRational(0x920a, 50, 1, false),
			tiffLong(0xa002, 6000),
			tiffLong(0xa003, 4000),
			tiffASCII(0xa434, "Prime 50mm"),
		})),
		syntheticBMFFBox("CMT4", syntheticTIFFRoot([]syntheticTIFFEntry{
			tiffASCII(0x0001, "N"),
			tiffRationals(0x0002, [][2]uint32{{41, 1}, {52, 1}, {30, 1}}),
			tiffASCII(0x0003, "W"),
			tiffRationals(0x0004, [][2]uint32{{87, 1}, {37, 1}, {30, 1}}),
			tiffRationals(0x0007, [][2]uint32{{3, 1}, {4, 1}, {5, 1}}),
			tiffASCII(0x001d, "2024:01:02"),
		})),
	)
}

func syntheticCR3CMT1() []byte {
	return syntheticTIFFRoot([]syntheticTIFFEntry{
		tiffLong(0x0100, 1600),
		tiffLong(0x0101, 1066),
		tiffASCII(0x010f, "Fiction Camera Co."),
		tiffASCII(0x0110, "Model One"),
		tiffShort(0x0112, 6),
	})
}

func syntheticCR3WithDirectories(directories ...[]byte) []byte {
	ftyp := syntheticBMFFBox("ftyp", []byte("crx \x00\x00\x00\x00crx "))
	uuidPayload := append([]byte(nil), sourceMetadataCanonUUID[:]...)
	for _, directory := range directories {
		uuidPayload = append(uuidPayload, directory...)
	}
	moov := syntheticBMFFBox("moov", syntheticBMFFBox("uuid", uuidPayload))
	return append(ftyp, moov...)
}

func syntheticBMFFBox(kind string, payload []byte) []byte {
	box := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(box[:4], uint32(len(box)))
	copy(box[4:8], kind)
	copy(box[8:], payload)
	return box
}

func syntheticTIFFRoot(entries []syntheticTIFFEntry) []byte {
	const headerSize = 8
	ifdSize := 2 + len(entries)*12 + 4
	externalSize := 0
	for _, entry := range entries {
		if len(entry.value) > 4 {
			externalSize += len(entry.value)
		}
	}
	tiff := make([]byte, headerSize+ifdSize+externalSize)
	copy(tiff, "II")
	binary.LittleEndian.PutUint16(tiff[2:4], 42)
	binary.LittleEndian.PutUint32(tiff[4:8], headerSize)
	externalOffset := headerSize + ifdSize
	writeSyntheticTIFFIFD(tiff, headerSize, entries, &externalOffset)
	return tiff
}

func syntheticTIFF(magic uint16, root, exif []syntheticTIFFEntry) []byte {
	const headerSize = 8
	rootEntries := append([]syntheticTIFFEntry{}, root...)
	rootIFDSize := 2 + (len(rootEntries)+1)*12 + 4
	exifOffset := headerSize + rootIFDSize
	pointer := make([]byte, 4)
	binary.LittleEndian.PutUint32(pointer, uint32(exifOffset))
	rootEntries = append(rootEntries, syntheticTIFFEntry{tag: 0x8769, kind: 4, value: pointer})
	exifIFDSize := 2 + len(exif)*12 + 4
	externalSize := 0
	for _, entry := range append(append([]syntheticTIFFEntry{}, rootEntries...), exif...) {
		if len(entry.value) > 4 {
			externalSize += len(entry.value)
		}
	}
	tiff := make([]byte, exifOffset+exifIFDSize+externalSize)
	copy(tiff, "II")
	binary.LittleEndian.PutUint16(tiff[2:4], magic)
	binary.LittleEndian.PutUint32(tiff[4:8], headerSize)
	externalOffset := exifOffset + exifIFDSize
	writeSyntheticTIFFIFD(tiff, headerSize, rootEntries, &externalOffset)
	writeSyntheticTIFFIFD(tiff, exifOffset, exif, &externalOffset)
	return tiff
}

func writeSyntheticTIFFIFD(data []byte, offset int, entries []syntheticTIFFEntry, externalOffset *int) {
	binary.LittleEndian.PutUint16(data[offset:], uint16(len(entries)))
	for index, entry := range entries {
		base := offset + 2 + index*12
		binary.LittleEndian.PutUint16(data[base:], entry.tag)
		binary.LittleEndian.PutUint16(data[base+2:], entry.kind)
		width := map[uint16]int{1: 1, 2: 1, 3: 2, 4: 4, 5: 8, 7: 1, 10: 8, 11: 4}[entry.kind]
		binary.LittleEndian.PutUint32(data[base+4:], uint32(len(entry.value)/width))
		if len(entry.value) <= 4 {
			copy(data[base+8:base+12], entry.value)
			continue
		}
		binary.LittleEndian.PutUint32(data[base+8:], uint32(*externalOffset))
		copy(data[*externalOffset:], entry.value)
		*externalOffset += len(entry.value)
	}
}

func tiffASCII(tag uint16, value string) syntheticTIFFEntry {
	return syntheticTIFFEntry{tag: tag, kind: 2, value: append([]byte(value), 0)}
}

func tiffShort(tag, value uint16) syntheticTIFFEntry {
	encoded := make([]byte, 2)
	binary.LittleEndian.PutUint16(encoded, value)
	return syntheticTIFFEntry{tag: tag, kind: 3, value: encoded}
}

func tiffLong(tag uint16, value uint32) syntheticTIFFEntry {
	encoded := make([]byte, 4)
	binary.LittleEndian.PutUint32(encoded, value)
	return syntheticTIFFEntry{tag: tag, kind: 4, value: encoded}
}

func tiffRational(tag uint16, numerator, denominator int32, signed bool) syntheticTIFFEntry {
	encoded := make([]byte, 8)
	binary.LittleEndian.PutUint32(encoded, uint32(numerator))
	binary.LittleEndian.PutUint32(encoded[4:], uint32(denominator))
	kind := uint16(5)
	if signed {
		kind = 10
	}
	return syntheticTIFFEntry{tag: tag, kind: kind, value: encoded}
}

func tiffRationals(tag uint16, values [][2]uint32) syntheticTIFFEntry {
	encoded := make([]byte, len(values)*8)
	for index, value := range values {
		binary.LittleEndian.PutUint32(encoded[index*8:], value[0])
		binary.LittleEndian.PutUint32(encoded[index*8+4:], value[1])
	}
	return syntheticTIFFEntry{tag: tag, kind: 5, value: encoded}
}

type syntheticID3Frame struct {
	id       string
	encoding byte
	text     []byte
}

func syntheticID3Tag(version byte, frames ...syntheticID3Frame) []byte {
	var body bytes.Buffer
	for _, source := range frames {
		payload := append([]byte{source.encoding}, source.text...)
		frame := make([]byte, 10+len(payload))
		copy(frame, source.id)
		if version == 4 {
			putSynchsafe(frame[4:8], len(payload))
		} else {
			binary.BigEndian.PutUint32(frame[4:8], uint32(len(payload)))
		}
		copy(frame[10:], payload)
		_, _ = body.Write(frame)
	}
	tag := make([]byte, 10, 10+body.Len())
	copy(tag, "ID3")
	tag[3] = version
	putSynchsafe(tag[6:10], body.Len())
	return append(tag, body.Bytes()...)
}

func putSynchsafe(target []byte, value int) {
	target[0] = byte(value >> 21 & 0x7f)
	target[1] = byte(value >> 14 & 0x7f)
	target[2] = byte(value >> 7 & 0x7f)
	target[3] = byte(value & 0x7f)
}

func syntheticOOXML(t *testing.T) []byte {
	t.Helper()
	return syntheticOOXMLFamily(t, "word/document.xml")
}

func syntheticOOXMLFamily(t *testing.T, familyPart string) []byte {
	t.Helper()
	var contentType, familyXML string
	switch familyPart {
	case "word/document.xml":
		contentType = "application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"
		familyXML = `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"/>`
	case "ppt/presentation.xml":
		contentType = "application/vnd.openxmlformats-officedocument.presentationml.presentation.main+xml"
		familyXML = `<p:presentation xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"/>`
	case "xl/workbook.xml":
		contentType = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"
		familyXML = `<workbook xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main"/>`
	default:
		require.FailNow(t, "unsupported synthetic OOXML family", familyPart)
	}
	var output bytes.Buffer
	writer := zip.NewWriter(&output)
	contentTypes, err := writer.Create("[Content_Types].xml")
	require.NoError(t, err)
	_, err = fmt.Fprintf(contentTypes,
		`<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Override PartName="/%s" ContentType="%s"/></Types>`,
		familyPart, contentType)
	require.NoError(t, err)
	family, err := writer.Create(familyPart)
	require.NoError(t, err)
	_, err = io.WriteString(family, familyXML)
	require.NoError(t, err)
	core, err := writer.Create("docProps/core.xml")
	require.NoError(t, err)
	_, err = io.WriteString(core, `<cp:coreProperties xmlns:cp="urn:cp" xmlns:dc="urn:dc" xmlns:dcterms="urn:dcterms"><dc:title>Synthetic office</dc:title><dcterms:created>2024-01-02T03:04:05Z</dcterms:created></cp:coreProperties>`)
	require.NoError(t, err)
	custom, err := writer.Create("docProps/custom.xml")
	require.NoError(t, err)
	_, err = io.WriteString(custom, `<Properties><property name="Matter Number"><lpwstr>MAT-001</lpwstr></property></Properties>`)
	require.NoError(t, err)
	app, err := writer.Create("docProps/app.xml")
	require.NoError(t, err)
	_, err = io.WriteString(app, `<Properties><Pages>7</Pages><Words>321</Words></Properties>`)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	return output.Bytes()
}

func TestParseSourceTimestampPreservesExplicitZeroOffset(t *testing.T) {
	t.Parallel()
	stamp, ok := parseSourceTimestamp("2024-01-02T03:04:05+00:00")
	require.True(t, ok)
	assert.Equal(t, document.SourceMetadataTimezoneOffset, stamp.Timezone)
	assert.Equal(t, "+00:00", stamp.Offset)
	assert.Equal(t, "2024-01-02T03:04:05+00:00", stamp.Normalized)

	record := document.SourceMetadataV1{ContractVersion: document.SourceMetadataContractV1,
		Fields: []document.SourceMetadataFieldV1{{Key: "created", Namespace: "xmp", SourceField: "CreateDate",
			Value: document.SourceMetadataValueV1{Kind: document.SourceMetadataTimestamp, Timestamp: &stamp}}}}
	_, _, err := document.MarshalSourceMetadataV1(record)
	require.NoError(t, err)
}

func TestInvalidCompactDateDoesNotDiscardOtherMetadata(t *testing.T) {
	t.Parallel()
	metadata := emptySourceMetadata()
	collector := metadataCollector{record: &metadata, seen: map[string]bool{}}
	collector.string("title", "pdf.info", "Title", "Synthetic report", false)
	collector.timestamp("created", "pdf.info", "CreationDate", "D:20241399")
	metadata = canonicalSourceMetadataResult(metadata)

	title, found := sourceMetadataString(metadata, "title")
	require.True(t, found)
	assert.Equal(t, "Synthetic report", title)
	_, found = sourceMetadataTimestamp(metadata, "created")
	assert.False(t, found)
	assert.Contains(t, sourceMetadataWarningCodes(metadata), "unparseable_timestamp")
	assert.NotContains(t, sourceMetadataWarningCodes(metadata), "extraction_limit")
}

func TestBackfillSourceMetadataPublishesOnlyAfterVerifiedEOF(t *testing.T) {
	t.Parallel()
	payload := []byte("%PDF-1.7 /Title (Verified report)")
	target := photostore.SourceMetadataTarget{SourceSHA256: processingHash("a1"), Size: int64(len(payload))}
	catalog := &sourceMetadataCatalogStub{targets: []photostore.SourceMetadataTarget{target}}
	reader := &sourceMetadataReaderStub{payload: payload, closeErr: errors.New("verification failed")}
	completed, err := BackfillSourceMetadataTargets(t.Context(), catalog, reader, sourceMetadataTestSpool(t), catalog.targets)
	require.ErrorContains(t, err, "verification failed")
	assert.Zero(t, completed)
	assert.Zero(t, catalog.published)
	reader.closeErr = nil
	completed, err = BackfillSourceMetadataTargets(t.Context(), catalog, reader, sourceMetadataTestSpool(t), catalog.targets)
	require.NoError(t, err)
	assert.Equal(t, 1, completed)
	assert.Equal(t, 1, catalog.published)
}

func TestSourceMetadataPublishesPhotoTechnicalProjection(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "docbank.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	payload := syntheticRichExifTIFF()
	digest := sha256.Sum256(payload)
	sourceSHA256 := hex.EncodeToString(digest[:])
	node, err := s.CreateFile(ctx, s.RootID(), "photo.tiff", sourceSHA256, int64(len(payload)), "image/tiff")
	require.NoError(t, err)
	completed, err := BackfillSourceMetadataTargets(ctx, s, &sourceMetadataReaderStub{payload: payload},
		sourceMetadataTestSpool(t), []photostore.SourceMetadataTarget{{SourceSHA256: sourceSHA256, Size: int64(len(payload))}})
	require.NoError(t, err)
	assert.Equal(t, 1, completed)
	projection, err := s.ContentVersionPhotoMetadata(ctx, node.CurrentVersionID)
	require.NoError(t, err)
	require.NotNil(t, projection.Fields.CameraMake)
	assert.Equal(t, "Fiction Camera Co.", *projection.Fields.CameraMake)
	assert.Equal(t, int64(6000), *projection.Fields.WidthPX)
}

func sourceMetadataTestSpool(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	return root
}

func TestBackfillSourceMetadataRetriesEmailSpoolFailure(t *testing.T) { //nolint:paralleltest // t.Setenv rewrites TMPDIR, TMP, and TEMP
	f := newEmailPipelineFixture(t)
	target := f.add(t, "message.eml", "Subject: Synthetic message\r\n\r\nbody", "message/rfc822")
	targets, err := f.catalog.MissingSourceMetadataTargetsAfter(t.Context(), SourceMetadataExtractorFingerprint, "", 10)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, filepath.Join(f.spool, "missing"))
	}
	completed, err := BackfillSourceMetadataTargets(t.Context(), f.catalog, f.blobs, filepath.Join(f.spool, "missing"), targets)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Zero(t, completed)
	_, _, err = f.catalog.ActiveSourceMetadata(t.Context(), target.Version.BlobHash)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	retryTargets, err := f.catalog.MissingSourceMetadataTargetsAfter(t.Context(), SourceMetadataExtractorFingerprint, "", 10)
	require.NoError(t, err)
	require.Equal(t, targets, retryTargets)
	completed, err = BackfillSourceMetadataTargets(t.Context(), f.catalog, f.blobs, f.spool, retryTargets)
	require.NoError(t, err)
	require.Equal(t, 1, completed)
	_, metadata, err := f.catalog.ActiveSourceMetadata(t.Context(), target.Version.BlobHash)
	require.NoError(t, err)
	subject, found := sourceMetadataString(metadata, "email.subject")
	require.True(t, found)
	assert.Equal(t, "Synthetic message", subject)
	f.emptySpool(t)
}

func TestBackfillUnavailablePhotoKeepsMetadataIncomplete(t *testing.T) {
	t.Parallel()
	f := newEmailPipelineFixture(t)
	ctx := t.Context()
	payload := mediatest.JPEG(2, 2, color.RGBA{R: 255, A: 255})
	hash := processingHash(string(payload))
	// The live catalog entry has no readable original in the real blob store.
	_, err := f.catalog.CreateFile(ctx, f.catalog.RootID(), "missing.jpg", hash, int64(len(payload)), "image/jpeg")
	require.NoError(t, err)
	targets, err := f.catalog.MissingSourceMetadataTargetsAfter(ctx, SourceMetadataExtractorFingerprint, "", 10)
	require.NoError(t, err)
	require.Equal(t, []photostore.SourceMetadataTarget{{SourceSHA256: hash, Size: int64(len(payload))}}, targets)
	for range 2 {
		completed, err := BackfillSourceMetadataTargets(ctx, f.catalog, f.blobs, f.spool, targets)
		require.True(t, IsSourceContentUnavailable(err), "%v", err)
		require.Zero(t, completed)
		_, _, err = f.catalog.ActiveSourceMetadata(ctx, hash)
		require.ErrorIs(t, err, corestore.ErrNotFound)
		retry, err := f.catalog.MissingSourceMetadataTargetsAfter(ctx, SourceMetadataExtractorFingerprint, "", 10)
		require.NoError(t, err)
		require.Equal(t, targets, retry)
	}
}

func TestBackfillSourceMetadataContinuesPastUnreadableTarget(t *testing.T) {
	t.Parallel()
	payload := []byte("%PDF-1.7 /Title (Verified report)")
	targets := []photostore.SourceMetadataTarget{{SourceSHA256: processingHash("a1"), Size: int64(len(payload))}, {SourceSHA256: processingHash("b2"), Size: int64(len(payload))}}
	catalog := &sourceMetadataCatalogStub{targets: targets}
	reader := &sourceMetadataReaderStub{payload: payload, closeErrors: []error{errors.New("first corrupt"), nil}}
	completed, err := BackfillSourceMetadataTargets(t.Context(), catalog, reader, sourceMetadataTestSpool(t), targets)
	require.ErrorContains(t, err, "first corrupt")
	assert.Equal(t, 1, completed)
	assert.Equal(t, 1, catalog.published)
}

func TestLargeMP4SourceMetadataSkipsPayloadWithoutBufferingIt(t *testing.T) {
	t.Parallel()
	reader := syntheticSparseLargeMP4()
	hasher := sha256.New()
	_, err := io.Copy(hasher, reader.clone())
	require.NoError(t, err)
	expected := hex.EncodeToString(hasher.Sum(nil))
	blobs := &largeSourceMetadataReaderStub{reader: reader}

	metadata, err := sourceMetadataForTarget(t.Context(), blobs, sourceMetadataTestSpool(t), photostore.SourceMetadataTarget{
		SourceSHA256: expected, Size: reader.size,
	})
	require.NoError(t, err)
	assert.Equal(t, 0, blobs.streamCalls)
	assert.Equal(t, 1, blobs.seekCalls)
	width, found := sourceMetadataInteger(metadata, "media.container.width_px")
	require.True(t, found)
	assert.Equal(t, int64(640), width)
	duration, found := sourceMetadataInteger(metadata, "media.container.duration_ms")
	require.True(t, found)
	assert.Equal(t, int64(3500), duration)
	created, found := sourceMetadataTimestamp(metadata, "created")
	require.True(t, found)
	assert.Equal(t, "2024-06-15T14:30:22Z", created.Normalized)
	assert.NotContains(t, sourceMetadataWarningCodes(metadata), "input_too_large")
}

func TestLargeMP4SourceMetadataMalformedBoxWarnsInsteadOfRetrying(t *testing.T) {
	t.Parallel()
	reader := syntheticSparseLargeMP4()
	binary.BigEndian.PutUint64(reader.segments[1].data[8:16], 8)
	hasher := sha256.New()
	_, err := io.Copy(hasher, reader.clone())
	require.NoError(t, err)
	blobs := &largeSourceMetadataReaderStub{reader: reader}

	metadata, err := sourceMetadataForTarget(t.Context(), blobs, sourceMetadataTestSpool(t), photostore.SourceMetadataTarget{
		SourceSHA256: hex.EncodeToString(hasher.Sum(nil)), Size: reader.size,
	})
	require.NoError(t, err)
	assert.Contains(t, sourceMetadataWarningCodes(metadata), "unparseable_metadata")
	assert.Empty(t, metadata.Fields)
}

func TestLargeRAFSourceMetadataUsesBoundedContainerReads(t *testing.T) {
	t.Parallel()
	reader := syntheticSparseLargeRAF()
	require.Greater(t, reader.size, int64(maxSourceMetadataOriginalBytes))

	metadata, err := extractLargeSourceMetadata(t.Context(), reader, reader.size, sourceMetadataTestSpool(t))
	require.NoError(t, err)
	format, found := sourceMetadataString(metadata, "media.container.format")
	require.True(t, found)
	assert.Equal(t, "raf", format)
	width, found := sourceMetadataInteger(metadata, "media.container.width_px")
	require.True(t, found)
	assert.Equal(t, int64(6240), width)
	model, found := sourceMetadataString(metadata, "image.exif.camera_model")
	require.True(t, found)
	assert.Equal(t, "Model One", model)
	assert.NotContains(t, sourceMetadataWarningCodes(metadata), "input_too_large")
}

func TestLargeCR3SourceMetadataUsesBoundedContainerReads(t *testing.T) {
	t.Parallel()
	payload := syntheticCR3()
	reader := &sparseSourceMetadataReader{
		size: maxSourceMetadataOriginalBytes + 1024,
		segments: []sparseSourceMetadataSegment{
			{offset: 0, data: payload},
		},
	}

	metadata, err := extractLargeSourceMetadata(t.Context(), reader, reader.size, sourceMetadataTestSpool(t))
	require.NoError(t, err)
	format, found := sourceMetadataString(metadata, "media.container.format")
	require.True(t, found)
	assert.Equal(t, "cr3", format)
	model, found := sourceMetadataString(metadata, "image.exif.camera_model")
	require.True(t, found)
	assert.Equal(t, "Model One", model)
	assert.NotContains(t, sourceMetadataWarningCodes(metadata), "input_too_large")
}

type sourceMetadataCatalogStub struct {
	targets   []photostore.SourceMetadataTarget
	published int
}

func (s *sourceMetadataCatalogStub) PublishSourceMetadata(context.Context, string, string, []byte) (photostore.SourceMetadataGeneration, error) {
	s.published++
	return photostore.SourceMetadataGeneration{}, nil
}

type sourceMetadataReaderStub struct {
	payload     []byte
	closeErr    error
	closeErrors []error
	calls       int
}

func (s *sourceMetadataReaderStub) OpenStreamContext(context.Context, string) (packstore.VerifiedReadCloser, int64, error) {
	closeErr := s.closeErr
	if s.calls < len(s.closeErrors) {
		closeErr = s.closeErrors[s.calls]
	}
	s.calls++
	return &verifiedSourceMetadataReader{Reader: bytes.NewReader(s.payload), closeErr: closeErr}, int64(len(s.payload)), nil
}

func (s *sourceMetadataReaderStub) OpenSeekableContext(context.Context, string) (io.ReadSeekCloser, int64, error) {
	return &sourceMetadataSeekableReader{Reader: bytes.NewReader(s.payload)}, int64(len(s.payload)), nil
}

type sourceMetadataSeekableReader struct {
	*bytes.Reader
}

func (r *sourceMetadataSeekableReader) Close() error { return nil }

type largeSourceMetadataReaderStub struct {
	reader      *sparseSourceMetadataReader
	streamCalls int
	seekCalls   int
}

func (s *largeSourceMetadataReaderStub) OpenStreamContext(context.Context, string) (packstore.VerifiedReadCloser, int64, error) {
	s.streamCalls++
	return nil, 0, errors.New("large metadata must not open a buffered stream")
}

func (s *largeSourceMetadataReaderStub) OpenSeekableContext(context.Context, string) (io.ReadSeekCloser, int64, error) {
	s.seekCalls++
	return s.reader.clone(), s.reader.size, nil
}

type sparseSourceMetadataSegment struct {
	offset int64
	data   []byte
}

type sparseSourceMetadataReader struct {
	size     int64
	position int64
	segments []sparseSourceMetadataSegment
}

func syntheticSparseLargeMP4() *sparseSourceMetadataReader {
	metadata := mediatest.MP4(640, 368, 3500)
	mvhd := bytes.Index(metadata, []byte("mvhd"))
	const mp4EpochToUnix = int64(2_082_844_800)
	binary.BigEndian.PutUint32(metadata[mvhd+8:mvhd+12], uint32(
		time.Date(2024, 6, 15, 14, 30, 22, 0, time.UTC).Unix()+mp4EpochToUnix))
	ftypSize := int(binary.BigEndian.Uint32(metadata[:4]))
	ftyp := append([]byte(nil), metadata[:ftypSize]...)
	moov := append([]byte(nil), metadata[ftypSize:]...)
	mdatSize := int64(maxSourceMetadataOriginalBytes + 1024)
	mdatHeader := make([]byte, 16)
	binary.BigEndian.PutUint32(mdatHeader[:4], 1)
	copy(mdatHeader[4:8], "mdat")
	binary.BigEndian.PutUint64(mdatHeader[8:16], uint64(mdatSize))
	moovOffset := int64(len(ftyp)) + mdatSize
	return &sparseSourceMetadataReader{
		size: moovOffset + int64(len(moov)),
		segments: []sparseSourceMetadataSegment{
			{offset: 0, data: ftyp},
			{offset: int64(len(ftyp)), data: mdatHeader},
			{offset: moovOffset, data: moov},
		},
	}
}

func syntheticSparseLargeRAF() *sparseSourceMetadataReader {
	payload := syntheticRAF()
	return &sparseSourceMetadataReader{
		size: maxSourceMetadataOriginalBytes + 1024,
		segments: []sparseSourceMetadataSegment{
			{offset: 0, data: payload},
		},
	}
}

func (r *sparseSourceMetadataReader) clone() *sparseSourceMetadataReader {
	return &sparseSourceMetadataReader{size: r.size, segments: r.segments}
}

func (r *sparseSourceMetadataReader) Read(target []byte) (int, error) {
	n, err := r.ReadAt(target, r.position)
	r.position += int64(n)
	return n, err
}

func (r *sparseSourceMetadataReader) ReadAt(target []byte, offset int64) (int, error) {
	if offset < 0 || offset >= r.size {
		return 0, io.EOF
	}
	count := min(int64(len(target)), r.size-offset)
	clear(target[:count])
	end := offset + count
	for _, segment := range r.segments {
		segmentEnd := segment.offset + int64(len(segment.data))
		start := max(offset, segment.offset)
		stop := min(end, segmentEnd)
		if start < stop {
			copy(target[start-offset:stop-offset], segment.data[start-segment.offset:stop-segment.offset])
		}
	}
	if count < int64(len(target)) {
		return int(count), io.EOF
	}
	return int(count), nil
}

func (r *sparseSourceMetadataReader) Seek(offset int64, whence int) (int64, error) {
	position := offset
	switch whence {
	case io.SeekCurrent:
		position = r.position + offset
	case io.SeekEnd:
		position = r.size + offset
	case io.SeekStart:
	default:
		return 0, errors.New("invalid seek origin")
	}
	if position < 0 {
		return 0, errors.New("negative seek position")
	}
	r.position = position
	return position, nil
}

func (r *sparseSourceMetadataReader) Close() error { return nil }

type verifiedSourceMetadataReader struct {
	*bytes.Reader

	closeErr error
}

func (r *verifiedSourceMetadataReader) Close() error   { return r.closeErr }
func (r *verifiedSourceMetadataReader) Verified() bool { return r.closeErr == nil }
func (r *verifiedSourceMetadataReader) Verify() error  { return r.closeErr }

var _ packstore.VerifiedReadCloser = (*verifiedSourceMetadataReader)(nil)

func TestExtractSourceMetadataSkipsExportOnlyTIFFKinds(t *testing.T) {
	t.Parallel()
	for _, kind := range []uint16{6, 8, 11, 12, 13} {
		data := syntheticTIFF(42, []syntheticTIFFEntry{tiffShort(0x0112, 6), tiffLong(0x9999, 1)}, []syntheticTIFFEntry{tiffShort(0x8827, 800)})
		binary.LittleEndian.PutUint16(data[24:26], kind)
		binary.LittleEndian.PutUint32(data[26:30], 100)
		binary.LittleEndian.PutUint32(data[30:34], 0xfffffff0)
		metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), data)
		require.NoError(t, err)
		orientation, found := sourceMetadataInteger(metadata, "image.exif.orientation")
		require.True(t, found)
		assert.Equal(t, int64(6), orientation)
		iso, found := sourceMetadataInteger(metadata, "image.exif.iso")
		require.True(t, found)
		assert.Equal(t, int64(800), iso)
	}
}

func TestSourceMetadataPDFFactsSearch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "docbank.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	payload := syntheticMetadataPDF(1)
	digest := sha256.Sum256(payload)
	hash := hex.EncodeToString(digest[:])
	node, err := s.CreateFile(ctx, s.RootID(), "review.pdf", hash, int64(len(payload)), "application/pdf")
	require.NoError(t, err)
	completed, err := BackfillSourceMetadataTargets(ctx, s, &sourceMetadataReaderStub{payload: payload}, sourceMetadataTestSpool(t), []photostore.SourceMetadataTarget{{SourceSHA256: hash, Size: int64(len(payload))}})
	require.NoError(t, err)
	require.Equal(t, 1, completed)
	payload = mediatest.PDFWithActionsAndAttachment()
	digest = sha256.Sum256(payload)
	hash = hex.EncodeToString(digest[:])
	positive, err := s.CreateFile(ctx, s.RootID(), "active.pdf", hash, int64(len(payload)), "application/pdf")
	require.NoError(t, err)
	completed, err = BackfillSourceMetadataTargets(ctx, s, &sourceMetadataReaderStub{payload: payload}, sourceMetadataTestSpool(t), []photostore.SourceMetadataTarget{{SourceSHA256: hash, Size: int64(len(payload))}})
	require.NoError(t, err)
	require.Equal(t, 1, completed)
	hits, _, err := s.SearchPageWithOptions(ctx, "", 50, querystore.SearchOptions{PDFFilter: "pdf_embedded_file_count:0 AND pdf_has_javascript:false", MIMEType: "application/pdf"})
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, node.ID, hits[0].Node.ID)
	for _, filter := range []string{
		"pdf_has_javascript:true",
		"pdf_embedded_file_count_min:1",
	} {
		hits, _, err = s.SearchPageWithOptions(ctx, "", 50, querystore.SearchOptions{PDFFilter: filter, MIMEType: "application/pdf"})
		require.NoError(t, err, filter)
		require.Len(t, hits, 1, filter)
		assert.Equal(t, positive.ID, hits[0].Node.ID, filter)
	}
}

func TestCalendarMetadataFieldLimitPreservesLateTitle(t *testing.T) {
	t.Parallel()
	var payload strings.Builder
	payload.WriteString("BEGIN:VCALENDAR\r\n")
	for range 256 {
		payload.WriteString("BEGIN:VEVENT\r\nDTSTART;VALUE=DATE:20260309\r\nDTEND;VALUE=DATE:20260311\r\nEND:VEVENT\r\n")
	}
	payload.WriteString("BEGIN:VEVENT\r\nSUMMARY:Late synthetic title\r\nDESCRIPTION:Late synthetic description\r\nORGANIZER:mailto:organizer@example.test\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
	metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), []byte(payload.String()))
	require.NoError(t, err)
	require.LessOrEqual(t, len(metadata.Fields), document.MaxSourceMetadataFields)
	title, found := sourceMetadataString(metadata, "title")
	require.True(t, found, "calendar title should remain available at the field limit")
	require.Equal(t, "Late synthetic title", title)
	description, found := sourceMetadataString(metadata, "description")
	require.True(t, found)
	require.Equal(t, "Late synthetic description", description)
	creators, found := sourceMetadataStrings(metadata, "creators")
	require.True(t, found)
	require.Equal(t, []string{"organizer@example.test"}, creators)
	require.Contains(t, sourceMetadataWarningCodes(metadata), "field_limit")
}

func TestSourceMetadataExifCaptureCompanionsInPhotos(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, fraction, offset, normalized, source, warning string }{
		{"both", "25", "+02:00", "2024-06-02T00:30:00.25+02:00", "DateTimeOriginal", ""},
		{"east", "", "+02:00", "2024-06-02T00:30:00+02:00", "DateTimeOriginal", ""},
		{"frame one", "1", "", "2024-06-02T00:30:00.1", "DateTimeOriginal", ""},
		{"frame two", "25", "", "2024-06-02T00:30:00.25", "DateTimeOriginal", ""},
		{"bad offset range", "25", "+25:00", "2024-06-02T00:30:00.25", "DateTimeOriginal", "OffsetTimeOriginal"},
		{"bad offset text", "25", "ab:cd", "2024-06-02T00:30:00.25", "DateTimeOriginal", "OffsetTimeOriginal"},
		{"bad digits", "12a", "+02:00", "2024-06-02T00:30:00+02:00", "DateTimeOriginal", "SubSecTimeOriginal"},
		{"blank offset", "", "   :  ", "2024-06-02T00:30:00", "DateTimeOriginal", ""},
		{"unknown offset", "", "-00:00", "2024-06-02T00:30:00", "DateTimeOriginal", "OffsetTimeOriginal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tiff := syntheticTIFF(42, nil, []syntheticTIFFEntry{tiffASCII(0x9003, "2024:06:02 00:30:00"), tiffASCII(0x9291, tc.fraction), tiffASCII(0x9011, tc.offset)})
			inputs := [][]byte{tiff}
			if tc.name == "both" {
				inputs = append(inputs, jpegWithExif(tiff))
			}
			for _, data := range inputs {
				metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), data)
				require.NoError(t, err)
				stamp, ok := sourceMetadataTimestamp(metadata, "created")
				require.True(t, ok)
				assert.Equal(t, tc.normalized, stamp.Normalized)
				for _, field := range metadata.Fields {
					if field.Key == "created" {
						assert.Equal(t, tc.source, field.SourceField)
					}
				}
				if tc.warning == "" {
					assert.Empty(t, metadata.Warnings)
				} else {
					require.Len(t, metadata.Warnings, 1)
					assert.Equal(t, "unparseable_metadata", metadata.Warnings[0].Code)
					assert.Equal(t, tc.warning, metadata.Warnings[0].SourceField)
				}
			}
		})
	}
}

func TestSourceMetadataExifGPSDoesNotSetCaptureZone(t *testing.T) {
	t.Parallel()
	gps := syntheticBMFFBox("CMT4", syntheticTIFFRoot([]syntheticTIFFEntry{tiffASCII(0x001d, "2024:01:02"), tiffRationals(0x0007, [][2]uint32{{3, 1}, {4, 1}, {5, 1}})}))
	for _, tc := range []struct {
		name    string
		exif    []syntheticTIFFEntry
		capture bool
	}{
		{"capture and GPS", []syntheticTIFFEntry{tiffASCII(0x9003, "2024:01:02 03:04:05")}, true},
		{"GPS only", nil, false},
		{"digitization only", []syntheticTIFFEntry{tiffASCII(0x9004, "2024:01:02 03:04:05"), tiffASCII(0x9012, "+02:00")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directories := [][]byte{syntheticBMFFBox("CMT1", syntheticCR3CMT1()), gps}
			if len(tc.exif) > 0 {
				directories = append(directories, syntheticBMFFBox("CMT2", syntheticTIFFRoot(tc.exif)))
			}
			data := syntheticCR3WithDirectories(directories...)
			metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), data)
			require.NoError(t, err)
			gpsStamp, ok := sourceMetadataTimestamp(metadata, "image.exif.gps_timestamp")
			require.True(t, ok)
			assert.Equal(t, "2024-01-02T03:04:05Z", gpsStamp.Normalized)
			stamp, ok := sourceMetadataTimestamp(metadata, "created")
			assert.Equal(t, tc.capture, ok)
			if ok {
				assert.Equal(t, document.SourceMetadataTimezoneOmitted, stamp.Timezone)
				assert.Empty(t, stamp.Offset)
			}
			assert.Empty(t, metadata.Warnings)
		})
	}
}

func TestSourceMetadataExifOversizedDateKeepsOtherFields(t *testing.T) {
	t.Parallel()
	for _, offset := range []string{"", "+02:00"} {
		data := syntheticTIFF(42, []syntheticTIFFEntry{tiffASCII(0x010f, "Camera")}, []syntheticTIFFEntry{tiffASCII(0x9003, "2024:06:02 00:30:00."+strings.Repeat("1", 70000)), tiffASCII(0x9011, offset)})
		metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), data)
		require.NoError(t, err)
		_, ok := sourceMetadataTimestamp(metadata, "created")
		assert.False(t, ok)
		cameraMake, ok := sourceMetadataString(metadata, "image.exif.camera_make")
		require.True(t, ok)
		assert.Equal(t, "Camera", cameraMake)
		require.Len(t, metadata.Warnings, 1)
		assert.Equal(t, "value_too_large", metadata.Warnings[0].Code)
		assert.Equal(t, "DateTimeOriginal", metadata.Warnings[0].SourceField)
	}
}

func TestSourceMetadataExifOversizedDateKeepsGPS(t *testing.T) {
	t.Parallel()
	gps := syntheticTIFFRoot([]syntheticTIFFEntry{tiffASCII(0x001d, "2024:01:02"), tiffRationals(0x0007, [][2]uint32{{3, 1}, {4, 1}, {5, 1}})})
	exif := syntheticTIFFRoot([]syntheticTIFFEntry{tiffASCII(0x9003, "2024:06:02 00:30:00."+strings.Repeat("1", 70000)), tiffASCII(0x9011, "+02:00")})
	data := syntheticCR3WithDirectories(syntheticBMFFBox("CMT1", syntheticCR3CMT1()), syntheticBMFFBox("CMT2", exif), syntheticBMFFBox("CMT4", gps))
	metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), data)
	require.NoError(t, err)
	_, ok := sourceMetadataTimestamp(metadata, "created")
	assert.False(t, ok)
	stamp, ok := sourceMetadataTimestamp(metadata, "image.exif.gps_timestamp")
	require.True(t, ok)
	assert.Equal(t, "2024-01-02T03:04:05Z", stamp.Normalized)
	require.Len(t, metadata.Warnings, 1)
	assert.Equal(t, "value_too_large", metadata.Warnings[0].Code)
}

func TestSourceMetadataExifLongCompanions(t *testing.T) {
	t.Parallel()
	for _, n := range []int{10, 70000, (1 << 20) + 1} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			fraction := strings.Repeat("1", n)
			data := syntheticTIFF(42, nil, []syntheticTIFFEntry{tiffASCII(0x9003, "2024:06:02 00:30:00"), tiffASCII(0x9291, fraction)})
			metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), data)
			require.NoError(t, err)
			stamp, ok := sourceMetadataTimestamp(metadata, "created")
			require.True(t, ok)
			require.Equal(t, "2024:06:02 00:30:00", stamp.Raw)
			if n <= 1<<20 {
				require.Equal(t, "2024-06-02T00:30:00.111111111", stamp.Normalized)
			} else {
				require.Equal(t, "2024-06-02T00:30:00", stamp.Normalized)
			}
			value, ok := sourceMetadataString(metadata, "image.exif.subsec_time_original")
			if n == 10 {
				require.True(t, ok)
				require.Equal(t, fraction, value)
			} else {
				require.False(t, ok)
			}
			if n == 70000 {
				require.Contains(t, sourceMetadataWarningCodes(metadata), "value_too_large")
			} else if n > 1<<20 {
				require.Contains(t, sourceMetadataWarningCodes(metadata), "unparseable_metadata")
			} else {
				require.Empty(t, metadata.Warnings)
			}
		})
	}
}

func TestSourceMetadataExifDuplicateJPEGSegments(t *testing.T) {
	t.Parallel()
	segment := func(date string) []byte {
		tiff := syntheticTIFF(42, nil, []syntheticTIFFEntry{tiffASCII(0x9003, date)})
		payload := append([]byte("Exif\x00\x00"), tiff...)
		header := []byte{0xff, 0xe1, 0, 0}
		binary.BigEndian.PutUint16(header[2:], uint16(len(payload)+2))
		return append(header, payload...)
	}
	base := mediatest.JPEG(40, 30, color.Black)
	data := append([]byte{}, base[:2]...)
	data = append(data, segment("2024:06:02 00:30:00")...)
	data = append(data, segment("2025:06:02 00:30:00")...)
	data = append(data, base[2:]...)
	metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), data)
	require.NoError(t, err)
	stamp, ok := sourceMetadataTimestamp(metadata, "created")
	require.True(t, ok)
	require.Equal(t, "2024-06-02T00:30:00", stamp.Normalized)
}

func TestSourceMetadataExifCompanionWithExistingZoneOrFraction(t *testing.T) {
	t.Parallel()
	for _, date := range []string{"2024-06-02T00:30:00.123", "2024-06-02T00:30:00.123+02:00"} {
		t.Run(date, func(t *testing.T) {
			tiff := syntheticTIFF(42, []syntheticTIFFEntry{tiffASCII(0x010f, "Camera")}, []syntheticTIFFEntry{tiffASCII(0x9003, date), tiffASCII(0x9291, "25")})
			metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), tiff)
			require.NoError(t, err)
			stamp, ok := sourceMetadataTimestamp(metadata, "created")
			require.True(t, ok)
			require.Equal(t, date, stamp.Normalized)
			cameraMake, ok := sourceMetadataString(metadata, "image.exif.camera_make")
			require.True(t, ok)
			require.Equal(t, "Camera", cameraMake)
			_, ok = sourceMetadataString(metadata, "image.exif.subsec_time_original")
			require.False(t, ok)
			require.Len(t, metadata.Warnings, 1)
			require.Equal(t, "unparseable_metadata", metadata.Warnings[0].Code)
			require.Equal(t, "SubSecTimeOriginal", metadata.Warnings[0].SourceField)
		})
	}
}

func TestSourceMetadataExifRejectsNonASCIICompanions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, value, normalized string
		tag                     uint16
	}{
		{"OffsetTimeOriginal", "+02:00", "2024-06-02T00:30:00", 0x9011},
		{"SubSecTimeOriginal", "25", "2024-06-02T00:30:00", 0x9291},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := tiffASCII(tc.tag, tc.value)
			entry.kind = 1
			data := syntheticTIFF(42, nil, []syntheticTIFFEntry{tiffASCII(0x9003, "2024:06:02 00:30:00"), entry})
			metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), data)
			require.NoError(t, err)
			stamp, ok := sourceMetadataTimestamp(metadata, "created")
			require.True(t, ok)
			require.Equal(t, tc.normalized, stamp.Normalized)
			require.Len(t, metadata.Warnings, 1)
			require.Equal(t, "unparseable_metadata", metadata.Warnings[0].Code)
			require.Equal(t, tc.name, metadata.Warnings[0].SourceField)
		})
	}
}

func TestSourceMetadataExifPreservesNonASCIIDate(t *testing.T) {
	t.Parallel()
	entry := tiffASCII(0x9003, "2024:06:02 00:30:00")
	entry.kind = 1
	data := syntheticTIFF(42, nil, []syntheticTIFFEntry{entry})
	metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), data)
	require.NoError(t, err)
	stamp, ok := sourceMetadataTimestamp(metadata, "created")
	require.True(t, ok)
	require.Equal(t, "2024-06-02T00:30:00", stamp.Normalized)
	require.Empty(t, metadata.Warnings)
}

func TestExifCR3PartialDirectoryKeepsCapture(t *testing.T) {
	t.Parallel()
	exif := syntheticTIFFRoot([]syntheticTIFFEntry{tiffASCII(0x9003, "2024:01:02 03:04:05"), tiffASCII(0x9003, "2025:01:02 03:04:05")})
	data := syntheticCR3WithDirectories(syntheticBMFFBox("CMT1", syntheticCR3CMT1()), syntheticBMFFBox("CMT2", exif))
	metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), data)
	require.NoError(t, err)
	stamp, ok := sourceMetadataTimestamp(metadata, "created")
	require.True(t, ok)
	require.Equal(t, "2024-01-02T03:04:05", stamp.Normalized)
}

func TestExifFractionOnZonedDate(t *testing.T) {
	t.Parallel()
	data := syntheticTIFF(42, nil, []syntheticTIFFEntry{tiffASCII(0x9003, "2024-06-02T00:30:00Z"), tiffASCII(0x9291, "25")})
	metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), data)
	require.NoError(t, err)
	stamp, ok := sourceMetadataTimestamp(metadata, "created")
	require.True(t, ok)
	require.Equal(t, "2024-06-02T00:30:00.25Z", stamp.Normalized)
	require.Empty(t, metadata.Warnings)
}

func TestExifCR3CaptureCompanions(t *testing.T) {
	t.Parallel()
	exif := syntheticTIFFRoot([]syntheticTIFFEntry{tiffASCII(0x9003, "2024:01:02 03:04:05"), tiffASCII(0x9291, "7"), tiffASCII(0x9011, "-05:00")})
	data := syntheticCR3WithDirectories(syntheticBMFFBox("CMT1", syntheticCR3CMT1()), syntheticBMFFBox("CMT2", exif))
	metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), data)
	require.NoError(t, err)
	stamp, ok := sourceMetadataTimestamp(metadata, "created")
	require.True(t, ok)
	require.Equal(t, "2024-01-02T03:04:05.7-05:00", stamp.Normalized)
	require.Empty(t, metadata.Warnings)
}

func TestPhotoCaptureIdentityMatchesExtractSourceMetadata(t *testing.T) {
	t.Parallel()
	jpegTIFF := syntheticTIFF(42,
		[]syntheticTIFFEntry{tiffASCII(0x010f, "Canon"), tiffASCII(0x0110, "Canon EOS R5")},
		[]syntheticTIFFEntry{tiffASCII(0x9003, "2025:01:10 09:00:00"), tiffASCII(0xa431, "SER-123")},
	)
	for _, tc := range []struct {
		name     string
		payload  []byte
		complete bool
	}{
		{name: "jpeg", payload: jpegWithExif(jpegTIFF), complete: true},
		{name: "tiff", payload: syntheticRichExifTIFF(), complete: true},
		{name: "raf", payload: syntheticRAF(), complete: true},
		{name: "cr3", payload: syntheticCR3(), complete: true},
		{name: "plain_non_exif", payload: []byte("not a camera image"), complete: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			expectedMetadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), tc.payload)
			require.NoError(t, err)
			expected := photostore.PhotoCaptureIdentityFromMetadata(expectedMetadata)
			require.Equal(t, tc.complete, expected.Complete())

			fromReader, err := PhotoCaptureIdentityFromReader(t.Context(), bytes.NewReader(tc.payload), int64(len(tc.payload)))
			require.NoError(t, err)
			require.Equal(t, expected, fromReader)

			sum := sha256.Sum256(tc.payload)
			fromBlob, err := PhotoCaptureIdentityFromBlob(t.Context(), &sourceMetadataReaderStub{payload: tc.payload},
				photostore.SourceMetadataTarget{SourceSHA256: hex.EncodeToString(sum[:]), Size: int64(len(tc.payload))})
			require.NoError(t, err)
			require.Equal(t, expected, fromBlob)
		})
	}
}

func TestExtractSourceMetadataPDFLeadingBytes(t *testing.T) {
	t.Parallel()
	for _, prefix := range []string{"\n", "\xef\xbb\xbf"} {
		data := append([]byte(prefix), syntheticMetadataPDF(2)...)
		metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), data)
		require.NoError(t, err)
		pages, found := sourceMetadataInteger(metadata, "page_count")
		require.True(t, found, "%v", metadata.Warnings)
		require.Equal(t, int64(2), pages)
	}
}

func TestExtractSourceMetadataTarContainingPDF(t *testing.T) {
	t.Parallel()
	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	pdf := syntheticMetadataPDF(2)
	require.NoError(t, writer.WriteHeader(&tar.Header{Name: "report.pdf", Size: int64(len(pdf))}))
	_, err := writer.Write(pdf)
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), archive.Bytes())
	require.NoError(t, err)
	require.Empty(t, metadata.Fields)
}

func TestExtractSourceMetadataPDFMention(t *testing.T) {
	t.Parallel()
	for _, text := range []string{"Look for %PDF-", "# Header\nLook for %PDF-", "format,marker\npdf,%PDF-"} {
		metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), []byte(text))
		require.NoError(t, err)
		assert.Contains(t, sourceMetadataWarningCodes(metadata), "unsupported_format")
	}
}

func TestPDFZeroOffsetTimestamp(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"D:20261224020756Z00'00'", "D:20261224020756+00'00'"} {
		metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), syntheticMetadataPDFWithInfo(2,
			"<< /CreationDate ("+raw+") >>"))
		require.NoError(t, err)
		stamp, ok := sourceMetadataTimestamp(metadata, "created")
		require.True(t, ok)
		instant, err := time.Parse(time.RFC3339, stamp.Normalized)
		require.NoError(t, err)
		assert.Equal(t, "2026-12-24T02:07:56Z", instant.UTC().Format(time.RFC3339))
		assert.Equal(t, raw, stamp.Raw)
	}
}

func TestExtractID3RecordingDate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, date, clock, tdrc, want, raw, warning string
	}{
		{"date", "1503", "", "", "2024-03-15", "2024 1503", ""},
		{"minute", "2902", "1420", "", "2024-02-29T14:20", "2024 2902 1420", ""},
		{"year", "", "", "", "2024", "2024", ""},
		{"bad day", "3102", "1420", "", "2024", "2024", "TDAT"},
		{"bad time", "1503", "2560", "", "2024-03-15", "2024 1503", "TIME"},
		{"preferred date", "1503", "", "2023-12-31", "2023-12-31", "2023-12-31", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var frames []syntheticID3Frame
			for _, frame := range []struct{ id, text string }{{"TIME", tc.clock}, {"TDAT", tc.date}, {"TYER", "2024"}, {"TDRC", tc.tdrc}} {
				if frame.text != "" {
					frames = append(frames, syntheticID3Frame{id: frame.id, text: []byte(frame.text)})
				}
			}
			tag := append(syntheticID3Tag(3, frames...), make([]byte, 10)...)
			putSynchsafe(tag[6:10], len(tag)-10)
			metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), tag)
			require.NoError(t, err)
			stamp, found := sourceMetadataTimestamp(metadata, "created")
			require.True(t, found)
			assert.Equal(t, tc.want, stamp.Normalized)
			assert.Equal(t, tc.raw, stamp.Raw)
			assert.Equal(t, document.SourceMetadataTimezoneOmitted, stamp.Timezone)
			if tc.warning != "" {
				require.Len(t, metadata.Warnings, 1)
				assert.Equal(t, tc.warning, metadata.Warnings[0].SourceField)
				assert.Equal(t, "unparseable_timestamp", metadata.Warnings[0].Code)
			} else {
				assert.Empty(t, metadata.Warnings)
			}
			if tc.name == "year" {
				events, _, _, _, err := metadataAdapter(documentEventInput("audio/mpeg", metadata.Fields))
				require.NoError(t, err)
				require.Len(t, events, 1)
				assert.Equal(t, tc.want, events[0].DateValue)
			}
		})
	}
}

func TestCalendarDatesOmitted(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name             string
		count, malformed int
	}{
		{"fits", 2, 0},
		{"overflow", 400, 0},
		{"full warnings", 400, document.MaxSourceMetadataWarnings},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var payload strings.Builder
			payload.WriteString("BEGIN:VCALENDAR\r\n")
			for range tc.malformed {
				payload.WriteString("BEGIN:VEVENT\r\nDTSTART:bad\r\nEND:VEVENT\r\n")
			}
			for range tc.count {
				payload.WriteString("BEGIN:VEVENT\r\nDTSTART:20260309T100000Z\r\nDTEND:20260309T110000Z\r\nEND:VEVENT\r\n")
			}
			payload.WriteString("END:VCALENDAR\r\n")
			metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), []byte(payload.String()))
			require.NoError(t, err)
			input := documentEventInput("text/calendar", metadata.Fields)
			input.Metadata = metadata
			record, _, err := DeriveDocumentEvents(input)
			require.NoError(t, err)
			if tc.count == 400 {
				require.Len(t, record.Diagnostics, 1)
				assert.Equal(t, "calendar_dates_omitted", record.Diagnostics[0].Code)
			} else {
				assert.Empty(t, record.Diagnostics)
			}
		})
	}
}

func TestCalendarRepeats(t *testing.T) {
	t.Parallel()
	const weekly = "DTSTART:20220103T090000Z\nRRULE:FREQ=WEEKLY;COUNT=3"
	const newYork = "DTSTART;TZID=America/New_York:20220307T090000\n"
	for _, tc := range []struct {
		name   string
		events []string
		starts []string
		// omitted means the file is marked as having dates that are not stored.
		omitted bool
	}{
		{"count", []string{weekly}, []string{"20220103T090000Z", "20220110T090000Z", "20220117T090000Z"}, false},
		{"all day until", []string{"DTSTART;VALUE=DATE:20220103\nRRULE:FREQ=DAILY;INTERVAL=2;UNTIL=20220107"},
			[]string{"20220103", "20220105", "20220107"}, false},
		// The clock time holds across the daylight saving change, and the UTC end still counts.
		{"zone and exclusion", []string{newYork + "RRULE:FREQ=WEEKLY;UNTIL=20220321T130000Z\nEXDATE:20220314T130000Z"},
			[]string{"20220307T090000", "20220321T090000"}, false},
		{"moved and excluded starts", []string{
			"UID:a\n" + weekly + "\nEXDATE:20220103T090000Z",
			"UID:a\nRECURRENCE-ID:20220110T090000Z\nDTSTART:20220111T150000Z",
		}, []string{"20220111T150000Z", "20220117T090000Z"}, false},
		{"unknown zone end", []string{"DTSTART;TZID=Eastern Standard Time:20220307T090000\nRRULE:FREQ=WEEKLY;UNTIL=20220321T130000Z"},
			[]string{"20220307T090000", "20220314T090000"}, true},
		{"never ends", []string{"DTSTART:20220103T090000Z\nRRULE:FREQ=WEEKLY"}, []string{"20220103T090000Z"}, true},
		{"hourly", []string{"DTSTART:20220103T090000Z\nRRULE:FREQ=HOURLY;COUNT=3"}, []string{"20220103T090000Z"}, true},
		{"rule disagrees with start", []string{"DTSTART:20220103T090000Z\nRRULE:FREQ=YEARLY;BYMONTH=2;BYMONTHDAY=30;COUNT=3"},
			[]string{"20220103T090000Z"}, true},
		{"extra dates", []string{weekly + "\nRDATE:20220301T090000Z"},
			[]string{"20220103T090000Z", "20220110T090000Z", "20220117T090000Z"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := "BEGIN:VCALENDAR\nBEGIN:VEVENT\n" + strings.Join(tc.events, "\nEND:VEVENT\nBEGIN:VEVENT\n") +
				"\nEND:VEVENT\nEND:VCALENDAR\n"
			metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), []byte(payload))
			require.NoError(t, err)
			var starts []string
			for _, field := range metadata.Fields {
				switch {
				case !strings.Contains(field.Key, ".start"):
				case field.Value.Timestamp != nil:
					starts = append(starts, field.Value.Timestamp.Raw)
				default:
					starts = append(starts, *field.Value.String)
				}
			}
			slices.Sort(starts)
			assert.Equal(t, tc.starts, starts)
			assert.Equal(t, tc.omitted, slices.Contains(sourceMetadataWarningCodes(metadata), "calendar_dates_omitted"))
		})
	}
}

func TestCalendarRepeatEnds(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, start, end string
		// want is the end of the first repeat, a week later and across the
		// daylight saving change in New York. It is empty when left out.
		want string
	}{
		{"UTC end", ";TZID=America/New_York:20220307T180000", ":20220308T000000Z", "20220314T230000Z"},
		{"end in another zone", ";TZID=America/New_York:20220307T140000", ";TZID=Europe/London:20220308T003000", "20220314T233000"},
		{"over the change", ";TZID=America/New_York:20220305T220000", ";TZID=America/New_York:20220306T060000", "20220313T070000"},
		{"all day", ";VALUE=DATE:20220307", ";VALUE=DATE:20220309", "20220316"},
		{"same unknown zone", ";TZID=Eastern Standard Time:20220307T090000", ";TZID=Eastern Standard Time:20220307T100000", "20220314T100000"},
		{"unknown zone and UTC", ";TZID=Eastern Standard Time:20220307T180000", ":20220307T230000Z", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			payload := "BEGIN:VCALENDAR\nBEGIN:VEVENT\nDTSTART" + tc.start + "\nDTEND" + tc.end +
				"\nRRULE:FREQ=WEEKLY;COUNT=2\nEND:VEVENT\nEND:VCALENDAR\n"
			metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), []byte(payload))
			require.NoError(t, err)
			end := ""
			for _, field := range metadata.Fields {
				switch {
				case !strings.HasPrefix(field.Key, "calendar.event.e000002.end"):
				case field.Value.Timestamp != nil:
					end = field.Value.Timestamp.Raw
				default:
					end = *field.Value.String
				}
			}
			assert.Equal(t, tc.want, end)
			assert.Equal(t, tc.want == "", slices.Contains(sourceMetadataWarningCodes(metadata), "calendar_dates_omitted"))
		})
	}
}

func TestCalendarRepeatsKeepWrittenDates(t *testing.T) {
	t.Parallel()
	// An endless supply of repeats must not push out a later event's own date.
	payload := "BEGIN:VCALENDAR\nBEGIN:VEVENT\nDTSTART:20220103T090000Z\nDTEND:20220103T100000Z\n" +
		"RRULE:FREQ=DAILY;COUNT=1000\nEND:VEVENT\nBEGIN:VEVENT\nDTSTART:20300101T090000Z\nEND:VEVENT\nEND:VCALENDAR\n"
	metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), []byte(payload))
	require.NoError(t, err)
	later, found := sourceMetadataTimestamp(metadata, "calendar.event.e000002.start")
	require.True(t, found)
	assert.Equal(t, "2030-01-01T09:00:00Z", later.Normalized)
	end, found := sourceMetadataTimestamp(metadata, "calendar.event.e000003.end")
	require.True(t, found)
	assert.Equal(t, "2022-01-04T10:00:00Z", end.Normalized)
	assert.LessOrEqual(t, len(metadata.Fields), document.MaxSourceMetadataFields)
	assert.Equal(t, []string{"calendar_dates_omitted"}, sourceMetadataWarningCodes(metadata))
}

func TestCalendarLegacyFieldLimit(t *testing.T) {
	t.Parallel()
	event := "BEGIN:VEVENT\r\nDTSTART:20260309T100000Z\r\nEND:VEVENT\r\n"
	payload := "BEGIN:VCALENDAR\r\n" + strings.Repeat(event, document.MaxSourceMetadataFields+1) + "END:VCALENDAR\r\n"
	metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), []byte(payload))
	require.NoError(t, err)
	require.Equal(t, []string{"field_limit", "calendar_dates_omitted"}, sourceMetadataWarningCodes(metadata))
	// Older extractions recorded only the field limit.
	metadata.Warnings = metadata.Warnings[:1]
	input := documentEventInput("text/calendar", metadata.Fields)
	input.Metadata = metadata
	record, _, err := DeriveDocumentEvents(input)
	require.NoError(t, err)
	assert.Empty(t, record.Diagnostics)
}
