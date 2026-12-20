package processing

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"image/color"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/store"
)

func TestExifCapturePhotoOrdering(t *testing.T) {
	t.Parallel()
	makePhoto := func(date, fraction, offset string, jpeg bool) []byte {
		tiff := syntheticTIFF(42, nil, []syntheticTIFFEntry{tiffASCII(0x9003, date), tiffASCII(0x9291, fraction), tiffASCII(0x9011, offset)})
		if !jpeg {
			return tiff
		}
		return jpegWithExif(tiff)
	}
	for _, jpeg := range []bool{false, true} {
		var keys []string
		for _, p := range []struct{ date, fraction, offset, want string }{
			{"2024:06:02 00:30:00", "", "+02:00", "2024-06-01T22:30:00.000000000"},
			{"2024:06:01 23:30:00", "", "-02:00", "2024-06-02T01:30:00.000000000"},
			{"2024:06:02 00:30:00", "1", "+02:00", "2024-06-01T22:30:00.100000000"},
			{"2024:06:02 00:30:00", "25", "+02:00", "2024-06-01T22:30:00.250000000"},
			{"2024:06:02 00:30:00", "1234567890", "+02:00", "2024-06-01T22:30:00.123456789"},
			{"2024:06:02 00:30:00", "123456789", "+02:00", "2024-06-01T22:30:00.123456789"},
		} {
			metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), makePhoto(p.date, p.fraction, p.offset, jpeg))
			require.NoError(t, err)
			stamp, ok := sourceMetadataTimestamp(metadata, "created")
			require.True(t, ok)
			key := query.CaptureTimeKey(stamp.Normalized, string(stamp.Precision), string(stamp.Timezone), stamp.Offset)
			if len(p.fraction) > 9 {
				fraction, ok := sourceMetadataString(metadata, "image.exif.subsec_time_original")
				require.True(t, ok)
				require.Equal(t, p.fraction, fraction)
			}
			keys = append(keys, key)
			assert.Equal(t, p.want, key, "jpeg=%v", jpeg)
		}
		assert.Less(t, keys[0], keys[1])
		assert.Less(t, keys[2], keys[3])
		assert.Equal(t, keys[4], keys[5])
	}
}

func TestExifCapturePhotoProjectionSQLite(t *testing.T) {
	t.Parallel()
	catalog, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "docbank.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, catalog.Close()) })
	checkExifCapturePhotoProjection(t, catalog)
}

func TestExifCapturePhotoProjectionPostgres(t *testing.T) {
	t.Parallel()
	catalog := postgresProcessingStore(t)
	t.Cleanup(func() { require.NoError(t, catalog.Close()) })
	checkExifCapturePhotoProjection(t, catalog)
}

func checkExifCapturePhotoProjection(t *testing.T, catalog *store.Store) {
	t.Helper()
	var ids []string
	for i, p := range []struct{ date, fraction, offset string }{
		{"2024:06:01 23:30:00", "", "-02:00"},
		{"2024:06:02 00:30:00", "25", "+02:00"},
		{"2024:06:02 00:30:00", "", "+02:00"},
	} {
		tiff := syntheticTIFF(42, nil, []syntheticTIFFEntry{tiffASCII(0x9003, p.date), tiffASCII(0x9291, p.fraction), tiffASCII(0x9011, p.offset)})
		data := jpegWithExif(tiff)
		metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), data)
		require.NoError(t, err)
		canonical, _, err := document.MarshalSourceMetadataV1(metadata)
		require.NoError(t, err)
		hash := fmt.Sprintf("%x", sha256.Sum256(data))
		node, err := catalog.CreateFile(t.Context(), catalog.RootID(), fmt.Sprintf("photo-%d.jpg", i), hash, int64(len(data)), "image/jpeg")
		require.NoError(t, err)
		_, err = catalog.PublishSourceMetadata(t.Context(), hash, SourceMetadataExtractorFingerprint, canonical)
		require.NoError(t, err)
		asset, err := catalog.PhotoAssetForNode(t.Context(), node.ID)
		require.NoError(t, err)
		ids = append(ids, asset.ID)
	}
	page, err := catalog.ListPhotoAssets(t.Context(), store.PhotoBrowseRequest{Query: query.Query{V: 1, Mode: "lexical", Syntax: "advanced", Filters: query.Filters{AssetIDs: ids}, Sort: query.Sort{Field: "capture_time", Direction: "asc"}}}, nil)
	require.NoError(t, err)
	require.Len(t, page.Items, 3)
	for i, want := range []string{ids[2], ids[1], ids[0]} {
		require.Equal(t, want, page.Items[i].AssetID)
	}
}

func TestExifCaptureLargeJPEGCompanion(t *testing.T) {
	t.Parallel()
	fraction := strings.Repeat("1", 65000)
	tiff := syntheticTIFF(42, nil, []syntheticTIFFEntry{tiffASCII(0x9003, "2024:06:02 00:30:00"), tiffASCII(0x9291, fraction)})
	require.LessOrEqual(t, len(tiff)+8, 65535)
	data := jpegWithExif(tiff)
	metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), data)
	require.NoError(t, err)
	stamp, ok := sourceMetadataTimestamp(metadata, "created")
	require.True(t, ok)
	require.Equal(t, "2024-06-02T00:30:00.111111111", stamp.Normalized)
	value, ok := sourceMetadataString(metadata, "image.exif.subsec_time_original")
	require.True(t, ok)
	require.Equal(t, fraction, value)
	require.Empty(t, metadata.Warnings)
}

func jpegWithExif(tiff []byte) []byte {
	payload := append([]byte("Exif\x00\x00"), tiff...)
	header := []byte{0xff, 0xe1, 0, 0}
	binary.BigEndian.PutUint16(header[2:], uint16(len(payload)+2))
	base := mediatest.JPEG(40, 30, color.Black)
	return append(append(append(append([]byte{}, base[:2]...), header...), payload...), base[2:]...)
}
