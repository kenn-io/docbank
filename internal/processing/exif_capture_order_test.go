package processing

import (
	"encoding/binary"
	"image/color"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/query"
)

func TestExifCapturePhotoOrdering(t *testing.T) {
	t.Parallel()
	makePhoto := func(date, fraction, offset string, jpeg bool) []byte {
		tiff := syntheticTIFF(42, nil, []syntheticTIFFEntry{tiffASCII(0x9003, date), tiffASCII(0x9291, fraction), tiffASCII(0x9011, offset)})
		if !jpeg {
			return tiff
		}
		segment := append([]byte("Exif\x00\x00"), tiff...)
		app1 := []byte{0xff, 0xe1, 0, 0}
		binary.BigEndian.PutUint16(app1[2:], uint16(len(segment)+2))
		base := mediatest.JPEG(40, 30, color.Black)
		return append(append(append(append([]byte{}, base[:2]...), app1...), segment...), base[2:]...)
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
