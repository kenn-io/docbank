package storetest

import (
	"fmt"
	"path"
	"strings"
	"testing"
	"time"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
)

// StackPhoto imports one synthetic frame from source. An empty stamp leaves
// only the file's modified time.
func StackPhoto(t *testing.T, s *store.Store, run photostore.IngestRun, source, stamp string, precision document.SourceMetadataTimestampPrecision, fields ...document.SourceMetadataFieldV1) string {
	t.Helper()
	name := BrowseHash(source)[:6] + "-" + path.Base(strings.ReplaceAll(source, `\`, "/"))
	node := MustIngestExact(t, s, run, s.RootID(), name, BrowseHash(source), 20, "image/jpeg", source, "2024-01-01T00:00:00Z")
	if stamp != "" {
		zone, offset := document.SourceMetadataTimezoneOmitted, ""
		if strings.HasSuffix(stamp, "Z") {
			zone = document.SourceMetadataTimezoneUTC
		} else if len(stamp) > 19 && (stamp[len(stamp)-6] == '+' || stamp[len(stamp)-6] == '-') {
			zone, offset = document.SourceMetadataTimezoneOffset, stamp[len(stamp)-6:]
		}
		fields = append(fields, PhotoMetadataField("created", "image.exif", "DateTimeOriginal", PhotoTimestamp(stamp, stamp, precision, zone, offset)))
		BrowsePhotoMetadata(t, s, node, source, fields...)
	}
	asset := MustAssetOf(t, s, node.ID)
	return asset.ID
}

func BurstPhotos(t *testing.T, s *store.Store, count int) []string {
	t.Helper()
	run := MustIngestRun(t, s, "cli", "synthetic bursts")
	ids := make([]string, count)
	for i := range ids {
		stamp := time.Date(2024, 6, 10, 12, 0, 0, 0, time.UTC).Add(time.Duration(i) * time.Second).Format(time.RFC3339)
		ids[i] = StackPhoto(t, s, run, fmt.Sprintf("/shots/frame-%04d.jpg", i), stamp, document.SourceMetadataPrecisionSecond)
	}
	return ids
}
