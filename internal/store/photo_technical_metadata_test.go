package store

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/query"
)

func photoMetadataField(key, namespace, source string, value document.SourceMetadataValueV1) document.SourceMetadataFieldV1 {
	return document.SourceMetadataFieldV1{Key: key, Namespace: namespace, SourceField: source, Value: value}
}

func photoString(value string) document.SourceMetadataValueV1 {
	return document.SourceMetadataValueV1{Kind: document.SourceMetadataString, String: &value}
}

func photoInteger(value int64) document.SourceMetadataValueV1 {
	return document.SourceMetadataValueV1{Kind: document.SourceMetadataInteger, Integer: &value}
}

func photoNumber(value float64) document.SourceMetadataValueV1 {
	return document.SourceMetadataValueV1{Kind: document.SourceMetadataNumber, Number: &value}
}

func photoBoolean() document.SourceMetadataValueV1 {
	return document.SourceMetadataValueV1{Kind: document.SourceMetadataBoolean, Boolean: new(true)}
}

func photoTimestamp(raw, normalized string, precision document.SourceMetadataTimestampPrecision,
	timezone document.SourceMetadataTimezoneKind, offset string) document.SourceMetadataValueV1 {
	return document.SourceMetadataValueV1{Kind: document.SourceMetadataTimestamp,
		Timestamp: &document.SourceMetadataTimestampV1{Raw: raw, Normalized: normalized,
			Precision: precision, Timezone: timezone, Offset: offset}}
}

func photoCanonical(t *testing.T, fields ...document.SourceMetadataFieldV1) []byte {
	t.Helper()
	canonical, _, err := document.MarshalSourceMetadataV1(document.SourceMetadataV1{
		ContractVersion: document.SourceMetadataContractV1, Fields: fields,
	})
	require.NoError(t, err)
	return canonical
}

func TestPhotoTechnicalMetadataFields(t *testing.T) {
	t.Parallel()
	metadata := document.SourceMetadataV1{ContractVersion: document.SourceMetadataContractV1, Fields: []document.SourceMetadataFieldV1{
		photoMetadataField("image.exif.camera_make", "image.exif", "Make", photoString("Synthetic Camera")),
		photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("Model 1")),
		photoMetadataField("image.exif.body_serial_number", "image.exif", "BodySerialNumber", photoString("Body-001")),
		photoMetadataField("image.exif.lens_make", "image.exif", "LensMake", photoString("Synthetic Lens")),
		photoMetadataField("image.exif.lens_model", "image.exif", "LensModel", photoString("Lens 1")),
		photoMetadataField("image.exif.iso", "image.exif", "PhotographicSensitivity", photoInteger(400)),
		photoMetadataField("media.container.width_px", "media.container", "RAFImageWidth", photoInteger(640)),
		photoMetadataField("image.exif.pixel_width", "image.exif", "PixelXDimension", photoInteger(320)),
		photoMetadataField("media.container.height_px", "media.container", "Height", photoInteger(480)),
		photoMetadataField("image.exif.exposure_time_seconds", "image.exif", "ExposureTime", photoNumber(0.01)),
		photoMetadataField("image.exif.f_number", "image.exif", "FNumber", photoNumber(2.8)),
		photoMetadataField("image.exif.exposure_bias_ev", "image.exif", "ExposureBiasValue", photoNumber(-1.5)),
		photoMetadataField("image.exif.focal_length_mm", "image.exif", "FocalLength", photoNumber(50)),
		photoMetadataField("image.exif.orientation", "image.exif", "Orientation", photoInteger(6)),
		photoMetadataField("created", "image.exif", "DateTimeOriginal",
			photoTimestamp("2024:05:06 12:34:56-07:00", "2024-05-06T12:34:56-07:00",
				document.SourceMetadataPrecisionSecond, document.SourceMetadataTimezoneOffset, "-07:00")),
		photoMetadataField("title", "xmp", "Title", photoString("ignored")),
	}}
	canonical, _, err := document.MarshalSourceMetadataV1(metadata)
	require.NoError(t, err)
	decoded, _, err := document.DecodeSourceMetadataV1(canonical)
	require.NoError(t, err)
	fields := projectPhotoTechnicalMetadata(decoded, nil)
	require.NotNil(t, fields.CameraMake)
	require.Equal(t, new("Body-001"), fields.BodySerialNumber)
	assert.Equal(t, "Synthetic Camera", *fields.CameraMake)
	assert.Equal(t, "Synthetic Lens", *fields.LensMake)
	assert.Equal(t, int64(400), *fields.ISO)
	assert.InDelta(t, 0.01, *fields.ExposureTimeSeconds, 0.000001)
	assert.InDelta(t, 2.8, *fields.FNumber, 0.000001)
	assert.InDelta(t, -1.5, *fields.ExposureBiasEV, 0.000001)
	assert.InDelta(t, 50, *fields.FocalLengthMM, 0.000001)
	assert.Equal(t, int64(640), *fields.WidthPX, "container dimensions take precedence")
	assert.Equal(t, int64(480), *fields.HeightPX)
	assert.Equal(t, "2024-05-06T12:34:56-07:00", *fields.CaptureTime)
	assert.Equal(t, "-07:00", *fields.CaptureTimeOffset)
	assert.Equal(t, int64(6), *fields.Orientation)
	assert.Nil(t, fields.LocationLabel)
}

func TestPhotoTechnicalMetadataISOAlias(t *testing.T) {
	t.Parallel()
	fields := projectPhotoTechnicalMetadata(document.SourceMetadataV1{
		ContractVersion: document.SourceMetadataContractV1,
		Fields: []document.SourceMetadataFieldV1{
			photoMetadataField("image.exif.iso", "image.exif", "ISO", photoInteger(800)),
		},
	}, nil)
	require.NotNil(t, fields.ISO)
	assert.Equal(t, int64(800), *fields.ISO)
}

func TestPhotoTechnicalMetadataIgnoresBooleanCameraKey(t *testing.T) {
	t.Parallel()
	canonical := photoCanonical(t,
		photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoBoolean()),
		photoMetadataField("image.exif.lens_model", "image.exif", "LensModel", photoString("Lens 1")),
	)
	metadata, _, err := document.DecodeSourceMetadataV1(canonical)
	require.NoError(t, err)
	fields := projectPhotoTechnicalMetadata(metadata, nil)
	assert.Nil(t, fields.CameraModel)
	require.NotNil(t, fields.LensModel)
	assert.Equal(t, "Lens 1", *fields.LensModel)
}

func TestPhotoTechnicalMetadataContainerAliases(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, widthSource, heightSource string
	}{
		{name: "RAF", widthSource: "RAFImageWidth", heightSource: "RAFImageLength"},
		{name: "preview", widthSource: "ImageWidth", heightSource: "ImageLength"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fields := projectPhotoTechnicalMetadata(document.SourceMetadataV1{
				ContractVersion: document.SourceMetadataContractV1,
				Fields: []document.SourceMetadataFieldV1{
					photoMetadataField("media.container.width_px", "media.container", test.widthSource, photoInteger(6016)),
					photoMetadataField("media.container.height_px", "media.container", test.heightSource, photoInteger(4016)),
				},
			}, nil)
			require.NotNil(t, fields.WidthPX)
			require.NotNil(t, fields.HeightPX)
			assert.Equal(t, int64(6016), *fields.WidthPX)
			assert.Equal(t, int64(4016), *fields.HeightPX)
		})
	}
}

func TestPhotoTechnicalMetadataTimestampIdentity(t *testing.T) {
	t.Parallel()
	fields := projectPhotoTechnicalMetadata(document.SourceMetadataV1{
		ContractVersion: document.SourceMetadataContractV1,
		Fields: []document.SourceMetadataFieldV1{photoMetadataField("created", "image.exif", "DateTimeOriginal",
			photoTimestamp("20240506", "2024-05-06", document.SourceMetadataPrecisionDate,
				document.SourceMetadataTimezoneOmitted, ""))},
	}, nil)
	require.NotNil(t, fields.CaptureTime)
	assert.Equal(t, "2024-05-06", *fields.CaptureTime)
	assert.Equal(t, "20240506", *fields.CaptureTimeRaw)
	assert.Equal(t, string(document.SourceMetadataPrecisionDate), *fields.CaptureTimePrecision)
	assert.Equal(t, string(document.SourceMetadataTimezoneOmitted), *fields.CaptureTimeTimezone)
	assert.Empty(t, *fields.CaptureTimeOffset)

	containerFields := projectPhotoTechnicalMetadata(document.SourceMetadataV1{
		ContractVersion: document.SourceMetadataContractV1,
		Fields: []document.SourceMetadataFieldV1{photoMetadataField("created", "media.container", "mvhd.CreationTime",
			photoTimestamp("2024-05-06T12:34:56-07:00", "2024-05-06T12:34:56-07:00",
				document.SourceMetadataPrecisionSecond, document.SourceMetadataTimezoneOffset, "-07:00"))},
	}, nil)
	require.NotNil(t, containerFields.CaptureTime)
	assert.Equal(t, "2024-05-06T12:34:56-07:00", *containerFields.CaptureTime)
	assert.Equal(t, "-07:00", *containerFields.CaptureTimeOffset)
}

func TestPhotoTechnicalMetadataVideoLocalDay(t *testing.T) { //nolint:paralleltest // sets time.Local
	original := time.Local
	t.Cleanup(func() { time.Local = original })
	s := newTestStore(t)
	run := mustIngestRun(t, s, "cli", "videos")
	for i, test := range []struct {
		zone, utc, want, kind, offset string
	}{
		{"America/New_York", "2024-07-05T01:30:00Z", "2024-07-04T21:30:00-04:00", "offset", "-04:00"},
		{"America/New_York", "2025-01-01T02:00:00Z", "2024-12-31T21:00:00-05:00", "offset", "-05:00"},
		{"Asia/Tokyo", "2024-07-04T20:00:00Z", "2024-07-05T05:00:00+09:00", "offset", "+09:00"},
		{"UTC", "2024-07-05T01:30:00Z", "2024-07-05T01:30:00Z", "utc", ""},
	} {
		t.Run(test.zone+"/"+test.utc, func(t *testing.T) {
			loc, err := time.LoadLocation(test.zone)
			require.NoError(t, err)
			time.Local = loc
			name := fmt.Sprintf("video-%d.mp4", i)
			node := mustIngestExact(t, s, run, s.RootID(), name, browseHash(name), 20, "video/mp4", "/shots/"+name, "2026-01-01T00:00:00Z")
			field := photoMetadataField("created", "media.container", "mvhd.CreationTime",
				photoTimestamp(test.utc, test.utc, document.SourceMetadataPrecisionSecond, document.SourceMetadataTimezoneUTC, ""))
			mustPublishMetadata(t, s, node.BlobHash, browseHash("metadata-"+name), photoCanonical(t, field))
			var capture, raw, kind, offset, date, day, key string
			require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT p.capture_time, p.capture_time_raw, p.capture_time_timezone,
				p.capture_time_offset, p.capture_date, pl.day, pl.sort_key
				FROM photo_technical_metadata p JOIN source_metadata_heads h USING(generation_id)
				JOIN photo_files f ON f.node_id=? JOIN photo_timeline pl ON pl.file_id=f.file_id
				WHERE h.source_sha256=?`, node.ID, node.BlobHash).Scan(&capture, &raw, &kind, &offset, &date, &day, &key))
			assert.Equal(t, test.want, capture)
			assert.Equal(t, test.utc, raw)
			assert.Equal(t, test.kind, kind)
			assert.Equal(t, test.offset, offset)
			assert.Equal(t, test.want[:10], date)
			assert.Equal(t, date, day)
			assert.Equal(t, query.CaptureTimeKey(test.utc, "second", "utc", ""), key)
		})
	}
}

func TestPhotoTechnicalMetadataCaptureKeys(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	node := mustFile(t, s, s.RootID(), "capture.jpg", fakeHash("a4"), 1, "image/jpeg")
	for i, test := range []struct {
		name, normalized, precision, zone, offset, sortKey, date string
	}{
		{"east crosses midnight", "2024-06-02T00:30:00+02:00", "second", "offset", "+02:00", "2024-06-01T22:30:00.000000000", "2024-06-02"},
		{"west crosses midnight", "2024-06-01T23:30:00-02:00", "second", "offset", "-02:00", "2024-06-02T01:30:00.000000000", "2024-06-01"},
		{"fraction one", "2024-06-02T00:30:00.1+02:00", "fraction", "offset", "+02:00", "2024-06-01T22:30:00.100000000", "2024-06-02"},
		{"fraction two", "2024-06-02T00:30:00.25+02:00", "fraction", "offset", "+02:00", "2024-06-01T22:30:00.250000000", "2024-06-02"},
		{"omitted zone", "2024-06-03", "date", "omitted", "", "2024-06-03T00:00:00.000000000", "2024-06-03"},
		{"outside axis", "0000-01-01", "date", "omitted", "", "", ""},
		{"missing timestamp", "", "", "", "", "", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			fields := []document.SourceMetadataFieldV1{
				photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("Capture Camera")),
			}
			if test.normalized != "" {
				fields = append(fields, photoMetadataField("created", "image.exif", "DateTimeOriginal",
					photoTimestamp(test.normalized, test.normalized, document.SourceMetadataTimestampPrecision(test.precision),
						document.SourceMetadataTimezoneKind(test.zone), test.offset)))
			}
			mustPublishMetadata(t, s, node.BlobHash, fmt.Sprintf("%064x", i+1), photoCanonical(t, fields...))
			var sortKey, date string
			require.NoError(t, s.db.QueryRowContext(ctx, `SELECT p.capture_sort_key, p.capture_date
				FROM photo_technical_metadata p JOIN source_metadata_heads h USING(generation_id)
				WHERE h.source_sha256=?`, node.BlobHash).Scan(&sortKey, &date))
			assert.Equal(t, test.sortKey, sortKey)
			assert.Equal(t, test.date, date)
		})
	}
}

func TestPhotoTechnicalMetadataFoldedLabels(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	node := mustFile(t, s, s.RootID(), "labels.jpg", fakeHash("b4"), 1, "image/jpeg")
	generation := mustPublishMetadata(t, s, node.BlobHash, fakeHash("e4"), photoCanonical(t,
		photoMetadataField("image.exif.camera_make", "image.exif", "Make", photoString("Straße")),
		photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("MODEL")),
		photoMetadataField("image.exif.lens_make", "image.exif", "LensMake", photoString("Éclair")),
		photoMetadataField("image.exif.lens_model", "image.exif", "LensModel", photoString("Lens Σ"))))
	var cameraMake, cameraModel, lensMake, lensModel string
	require.NoError(t, s.db.QueryRowContext(ctx, `SELECT camera_make_folded, camera_model_folded,
		lens_make_folded, lens_model_folded FROM photo_technical_metadata WHERE generation_id=?`,
		generation.GenerationID).Scan(&cameraMake, &cameraModel, &lensMake, &lensModel))
	assert.Equal(t, "strasse", cameraMake)
	assert.Equal(t, "model", cameraModel)
	assert.Equal(t, "éclair", lensMake)
	assert.Equal(t, "lens σ", lensModel)
	projection, err := s.ContentVersionPhotoMetadata(ctx, node.CurrentVersionID)
	require.NoError(t, err)
	assert.Equal(t, "Straße", *projection.Fields.CameraMake)
}

func TestPhotoTechnicalMetadataGPSStrings(t *testing.T) {
	t.Parallel()
	valid := document.SourceMetadataV1{ContractVersion: document.SourceMetadataContractV1, Fields: []document.SourceMetadataFieldV1{
		photoMetadataField("image.exif.gps_latitude", "image.exif", "GPSLatitude", photoString("48.8566000")),
		photoMetadataField("image.exif.gps_longitude", "image.exif", "GPSLongitude", photoString("2.3522000")),
	}}
	fields := projectPhotoTechnicalMetadata(valid, nil)
	require.NotNil(t, fields.Latitude)
	require.NotNil(t, fields.Longitude)
	assert.InDelta(t, 48.8566, *fields.Latitude, 0.0000001)
	assert.InDelta(t, 2.3522, *fields.Longitude, 0.0000001)
	invalid := valid
	invalid.Fields[1].Value.String = new("NaN")
	invalidFields := projectPhotoTechnicalMetadata(invalid, nil)
	assert.Nil(t, invalidFields.Latitude)
	assert.Nil(t, invalidFields.Longitude)
	ocean := valid
	ocean.Fields[0].Value.String = new("0")
	ocean.Fields[1].Value.String = new("-30")
	places, err := photoNaturalEarth()
	require.NoError(t, err)
	oceanFields := projectPhotoTechnicalMetadata(ocean, places)
	require.NotNil(t, oceanFields.Latitude)
	require.NotNil(t, oceanFields.Longitude)
	assert.Nil(t, oceanFields.LocationLabel, "valid open-ocean GPS keeps coordinates without a fabricated label")
}

func TestPhotoTechnicalMetadataPublication(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	sourceSHA256 := fakeHash("a5")
	mustFile(t, s, s.RootID(), "atomic.jpg", sourceSHA256, 1, "image/jpeg")
	canonical := photoCanonical(t,
		photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("Atomic")),
	)
	mustExec(t, s.db, `CREATE TRIGGER photo_technical_metadata_test_failure
		BEFORE INSERT ON photo_technical_metadata BEGIN SELECT RAISE(ABORT, 'test projection failure'); END`)
	_, err := s.PublishSourceMetadata(ctx, sourceSHA256, fakeHash("f5"), canonical)
	require.ErrorContains(t, err, "test projection failure")
	var generations int
	require.NoError(t, s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM source_metadata_generations WHERE source_sha256=?`, sourceSHA256).Scan(&generations))
	assert.Zero(t, generations, "projection failure must roll back source publication")
}

func checkPhotoTechnicalMetadataRepublication(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	node := mustFile(t, s, s.RootID(), "republication.jpg", fakeHash("ac"), 1, "image/jpeg")
	canonicalA := photoCanonical(t,
		photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("A")),
	)
	canonicalB := photoCanonical(t,
		photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("B")),
	)
	generationA := mustPublishMetadata(t, s, node.BlobHash, fakeHash("fc"), canonicalA)
	mustPublishMetadata(t, s, node.BlobHash, fakeHash("fd"), canonicalB)
	mustPublishMetadata(t, s, node.BlobHash, fakeHash("fc"), canonicalA)
	projection, err := s.ContentVersionPhotoMetadata(ctx, node.CurrentVersionID)
	require.NoError(t, err)
	assert.Equal(t, generationA.GenerationID, projection.GenerationID)
	assert.Equal(t, "A", *projection.Fields.CameraModel)
	mustExec(t, s.db, `DELETE FROM photo_technical_metadata WHERE generation_id=$1`, generationA.GenerationID)
	mustPublishMetadata(t, s, node.BlobHash, fakeHash("fc"), canonicalA)
	projection, err = s.ContentVersionPhotoMetadata(ctx, node.CurrentVersionID)
	require.NoError(t, err)
	assert.Equal(t, generationA.GenerationID, projection.GenerationID)
}

func checkPhotoTechnicalMetadataVersionBinding(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	first := mustFile(t, s, s.RootID(), "versioned.jpg", fakeHash("a6"), 1, "image/jpeg")
	canonicalA := photoCanonical(t,
		photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("A")),
	)
	canonicalB := photoCanonical(t,
		photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("B")),
	)
	generationA := mustPublishMetadata(t, s, first.BlobHash, fakeHash("f6"), canonicalA)
	replaced, second := mustReplace(t, s, first.ID, first.Revision, fakeHash("b6"), 1, "image/jpeg")
	generationB := mustPublishMetadata(t, s, second.BlobHash, fakeHash("f7"), canonicalB)
	reverted, revert, _, err := s.RevertContent(ctx, replaced.ID, replaced.Revision, first.CurrentVersionID)
	require.NoError(t, err)
	late := mustFile(t, s, s.RootID(), "late-copy.jpg", first.BlobHash, 1, "image/jpeg")
	checks := []struct {
		name         string
		versionID    string
		generationID string
		model        string
	}{
		{"historical", first.CurrentVersionID, generationA.GenerationID, "A"},
		{"replacement", second.ID, generationB.GenerationID, "B"},
		{"revert", revert.ID, generationA.GenerationID, "A"},
		{"late duplicate", late.CurrentVersionID, generationA.GenerationID, "A"},
	}
	for _, check := range checks {
		t.Run(check.name, func(t *testing.T) {
			projection, err := s.ContentVersionPhotoMetadata(ctx, check.versionID)
			require.NoError(t, err)
			assert.Equal(t, check.versionID, projection.ContentVersionID)
			assert.Equal(t, check.generationID, projection.GenerationID)
			require.NotNil(t, projection.Fields.CameraModel)
			assert.Equal(t, check.model, *projection.Fields.CameraModel)
		})
	}
	assert.Equal(t, revert.ID, reverted.CurrentVersionID)
}

func TestPhotoTechnicalMetadataSkipsFilesWithoutPhotoFacts(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	source := newTestStore(t)
	node := mustFile(t, source, source.RootID(), "report.pdf", fakeHash("b1"), 1, "application/pdf")
	canonical := photoCanonical(t, photoMetadataField("title", "xmp", "Title", photoString("Report")))
	mustPublishMetadata(t, source, node.BlobHash, fakeHash("e1"), canonical)
	_, err := source.ContentVersionPhotoMetadata(ctx, node.CurrentVersionID)
	require.ErrorIs(t, err, ErrNotFound)
	target := restoredFromExport(t, source)
	var rows int
	require.NoError(t, target.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM photo_technical_metadata`).Scan(&rows))
	assert.Zero(t, rows)
}

func TestPhotoTechnicalMetadataRecipeChangeReprojectsOnOpen(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "docbank.db")
	s, err := Open(t.Context(), path)
	require.NoError(t, err)
	stale := mustFile(t, s, s.RootID(), "stale.jpg", fakeHash("b2"), 1, "image/jpeg")
	mustPublishMetadata(t, s, stale.BlobHash, fakeHash("e2"), photoCanonical(t,
		photoMetadataField("created", "image.exif", "DateTimeOriginal",
			photoTimestamp("2024-06-02T00:30:00+02:00", "2024-06-02T00:30:00+02:00",
				document.SourceMetadataPrecisionSecond, document.SourceMetadataTimezoneOffset, "+02:00")),
		photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("Current")),
		photoMetadataField("image.exif.body_serial_number", "image.exif", "BodySerialNumber", photoString("Body-001"))))
	gained := mustFile(t, s, s.RootID(), "gained.jpg", fakeHash("b3"), 1, "image/jpeg")
	gainedGeneration := mustPublishMetadata(t, s, gained.BlobHash, fakeHash("e3"), photoCanonical(t,
		photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("Gained"))))
	// Simulate rows from an older recipe: one stale row and one generation it left without a row.
	mustExec(t, s.db, `UPDATE photo_technical_metadata SET camera_model='Stale', body_serial_number=NULL,
		capture_sort_key='', capture_date='', camera_model_folded=''
		WHERE generation_id<>?`, gainedGeneration.GenerationID)
	mustExec(t, s.db, `DELETE FROM photo_technical_metadata WHERE generation_id=?`, gainedGeneration.GenerationID)
	mustExec(t, s.db, `UPDATE photo_technical_metadata_state SET projection_recipe='photo-technical/v0'`)
	require.NoError(t, s.Close())

	reopened, err := Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	for versionID, want := range map[string]string{stale.CurrentVersionID: "Current", gained.CurrentVersionID: "Gained"} {
		projection, err := reopened.ContentVersionPhotoMetadata(ctx, versionID)
		require.NoError(t, err)
		assert.Equal(t, want, *projection.Fields.CameraModel)
		if versionID == stale.CurrentVersionID {
			require.Equal(t, new("Body-001"), projection.Fields.BodySerialNumber)
		}
	}
	current, err := photoTechnicalRecipeCurrent(ctx, reopened.db)
	require.NoError(t, err)
	assert.True(t, current)
	var sortKey, date, camera string
	require.NoError(t, reopened.db.QueryRowContext(ctx, `SELECT p.capture_sort_key, p.capture_date, p.camera_model_folded
		FROM photo_technical_metadata p JOIN source_metadata_heads h USING(generation_id)
		WHERE h.source_sha256=?`, stale.BlobHash).Scan(&sortKey, &date, &camera))
	assert.Equal(t, "2024-06-01T22:30:00.000000000", sortKey)
	assert.Equal(t, "2024-06-02", date)
	assert.Equal(t, "current", camera)
	require.Equal(t, int64(1), browsePhotoPage(t, reopened, `{"text":"Current","sort":{"field":"relevance"}}`).Total)
}

func TestPhotoTechnicalMetadataBackupScope(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	node := mustFile(t, s, s.RootID(), "backup.jpg", fakeHash("a8"), 1, "image/jpeg")
	canonical := photoCanonical(t,
		photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("Backup")),
	)
	generation := mustPublishMetadata(t, s, node.BlobHash, fakeHash("f9"), canonical)
	snapshot, err := s.BeginMetadataSnapshot(ctx)
	require.NoError(t, err)
	var exported bytes.Buffer
	require.NoError(t, snapshot.ExportBackup(ctx, &exported))
	require.NoError(t, snapshot.Close())
	assert.Contains(t, exported.String(), `"type":"source_metadata_generation"`)
	assert.Contains(t, exported.String(), generation.GenerationID)
	for _, derivedType := range []string{"photo_technical_metadata", "photo_technical_metadata_state"} {
		assert.NotContains(t, exported.String(), `"type":"`+derivedType+`"`, "restore rebuilds the projection from source generations")
	}
}

func TestPhotoTechnicalMetadataMembershipIndependence(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	directory, _, err := s.MkdirPath(ctx, "/photos")
	require.NoError(t, err)
	_, err = s.ContentVersionPhotoMetadata(ctx, directory.CurrentVersionID)
	require.ErrorIs(t, err, ErrNotFound)
	node := mustFile(t, s, s.RootID(), "lifecycle.jpg", fakeHash("aa"), 1, "image/jpeg")
	canonical := photoCanonical(t,
		photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("Lifecycle")),
	)
	generation := mustPublishMetadata(t, s, node.BlobHash, fakeHash("fa"), canonical)
	automatic := mustAssetOf(t, s, node.ID)
	assert.Equal(t, PhotoRoleImage, automatic.Files[0].Role)
	projection, err := s.ContentVersionPhotoMetadata(ctx, node.CurrentVersionID)
	require.NoError(t, err)
	assert.Equal(t, generation.GenerationID, projection.GenerationID)
	excluded := mustExclude(t, s, automatic.ID, automatic.Revision)
	require.NotNil(t, excluded.ExcludedAt)
	projection, err = s.ContentVersionPhotoMetadata(ctx, node.CurrentVersionID)
	require.NoError(t, err)
	assert.Equal(t, generation.GenerationID, projection.GenerationID)
	trashed := mustTrash(t, s, node.ID, node.Revision)
	projection, err = s.ContentVersionPhotoMetadata(ctx, node.CurrentVersionID)
	require.NoError(t, err)
	assert.Equal(t, generation.GenerationID, projection.GenerationID)
	_, _, err = s.Restore(ctx, trashed.ID, trashed.Revision)
	require.NoError(t, err)
	projection, err = s.ContentVersionPhotoMetadata(ctx, node.CurrentVersionID)
	require.NoError(t, err)
	assert.Equal(t, "Lifecycle", *projection.Fields.CameraModel)

	raw := mustFile(t, s, s.RootID(), "lifecycle.cr2", fakeHash("ab"), 1, "application/octet-stream")
	group := mustPromote(t, s, raw.ID, nil, PhotoRoleRAW, "")
	assert.Equal(t, PhotoRoleRAW, group.Files[0].Role)

	attached := mustFile(t, s, s.RootID(), "attached.jpg", fakeHash("ac"), 1, "image/jpeg")
	attachedCanonical := photoCanonical(t,
		photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("Attached")),
	)
	mustPublishMetadata(t, s, attached.BlobHash, fakeHash("fb"), attachedCanonical)
	attachedAutomatic := mustAssetOf(t, s, attached.ID)
	attachedFileID := attachedAutomatic.Files[0].ID
	mustDetach(t, s, attachedAutomatic.ID, attachedAutomatic.Revision, attachedFileID, PhotoDetachOptions{})
	group = mustAttach(t, s, group.ID, group.Revision, attached.ID, PhotoRoleImage, nil)
	attachedMembership := mustAssetOf(t, s, attached.ID)
	assert.Equal(t, group.ID, attachedMembership.ID)

	preference := "image"
	settings := mustSetPhotoSettings(t, s, 1, PhotoSettingsUpdate{Preference: &preference})
	assert.Equal(t, int64(2), settings.Revision)
	group = mustAsset(t, s, group.ID)
	assert.Equal(t, PhotoDisplayVault, group.DisplaySource)
	assert.Equal(t, PhotoRoleImage, fileByID(group.Files, *group.DisplayFileID).Role)
	rawFileID := fileByRole(group.Files, PhotoRoleRAW).ID
	group = mustSetDisplay(t, s, group.ID, group.Revision, &rawFileID)
	assert.Equal(t, PhotoDisplayAsset, group.DisplaySource)
	assert.Equal(t, rawFileID, *group.DisplayOverrideFileID)
	group = mustExclude(t, s, group.ID, group.Revision)
	require.NotNil(t, group.ExcludedAt)
	attachedProjection, err := s.ContentVersionPhotoMetadata(ctx, attached.CurrentVersionID)
	require.NoError(t, err)
	assert.Equal(t, "Attached", *attachedProjection.Fields.CameraModel)

	history := mustFile(t, s, s.RootID(), "history.jpg", fakeHash("ad"), 1, "image/jpeg")
	historicalVersionID := history.CurrentVersionID
	historicalCanonical := photoCanonical(t,
		photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("Historical")),
	)
	mustPublishMetadata(t, s, history.BlobHash, fakeHash("fc"), historicalCanonical)
	replaced, replacement := mustReplace(t, s, history.ID, history.Revision, fakeHash("ae"), 1, "image/jpeg")
	replacementCanonical := photoCanonical(t,
		photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("Replacement")),
	)
	mustPublishMetadata(t, s, replacement.BlobHash, fakeHash("fd"), replacementCanonical)
	mustPrune(t, s, replaced.ID, replaced.Revision,
		VersionPruneSelector{VersionIDs: []string{historicalVersionID}})
	_, err = s.ContentVersionPhotoMetadata(ctx, historicalVersionID)
	require.ErrorIs(t, err, ErrNotFound)
	replacementProjection, err := s.ContentVersionPhotoMetadata(ctx, replacement.ID)
	require.NoError(t, err)
	assert.Equal(t, "Replacement", *replacementProjection.Fields.CameraModel)
}

func TestPhotoTechnicalMetadataGenerationCascade(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	node := mustFile(t, s, s.RootID(), "cascade.jpg", fakeHash("ab"), 1, "image/jpeg")
	canonical := photoCanonical(t,
		photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("DeletedCamera")),
	)
	generation := mustPublishMetadata(t, s, node.BlobHash, fakeHash("fb"), canonical)
	mustExec(t, s.db, `DELETE FROM source_metadata_heads WHERE source_sha256=?`, node.BlobHash)
	mustExec(t, s.db, `DELETE FROM source_metadata_generations WHERE generation_id=?`, generation.GenerationID)
	var projections int
	require.NoError(t, s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM photo_technical_metadata WHERE generation_id=?`, generation.GenerationID).Scan(&projections))
	assert.Zero(t, projections)
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM photo_metadata_fts WHERE generation_id=?`, generation.GenerationID).Scan(&projections))
	require.Zero(t, projections)
}

func TestPhotoTechnicalMetadataCorruptSource(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	type published struct {
		node       Node
		generation string
	}
	var sources []published
	for _, seed := range []string{"a2", "b2"} {
		node := mustFile(t, s, s.RootID(), seed+".jpg", fakeHash(seed), 1, "image/jpeg")
		canonical := photoCanonical(t, photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString(seed)))
		generation := mustPublishMetadata(t, s, node.BlobHash, fakeHash("e"+seed), canonical)
		sources = append(sources, published{node: node, generation: generation.GenerationID})
	}
	// Corrupt the generation the refresh visits first, so a stop there would skip the healthy one.
	if sources[1].generation < sources[0].generation {
		sources[0], sources[1] = sources[1], sources[0]
	}
	corrupt, healthy := sources[0], sources[1]
	mustExec(t, s.db, `DROP TRIGGER source_metadata_generations_immutable_update`)
	mustExec(t, s.db, `UPDATE source_metadata_generations SET canonical_json=? WHERE generation_id=?`, []byte("{}"), corrupt.generation)
	_, err := s.ContentVersionPhotoMetadata(ctx, corrupt.node.CurrentVersionID)
	require.ErrorIs(t, err, ErrSourceMetadataCorrupt)
	mustExec(t, s.db, `DELETE FROM photo_technical_metadata`)
	mustExec(t, s.db, `DELETE FROM photo_technical_metadata_state`)
	tx, err := s.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	require.NoError(t, s.refreshPhotoTechnicalMetadataTx(ctx, tx), "corrupt evidence must not block re-projection")
	var projected int
	require.NoError(t, tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM photo_technical_metadata WHERE generation_id=?`, healthy.generation).Scan(&projected))
	assert.Equal(t, 1, projected, "a corrupt generation must not stop later generations from projecting")
	current, err := photoTechnicalRecipeCurrent(ctx, tx)
	require.NoError(t, err)
	assert.True(t, current, "refresh must record its recipe after skipping corrupt evidence")
}

// Location labels come from the embedded map, so new map data needs a new recipe.
func TestPhotoTechnicalProjectionRecipeIsPinnedToMapData(t *testing.T) {
	t.Parallel()
	sums := make(map[string]string)
	for _, name := range []string{
		"ne_10m_admin_0_countries.geojson",
		"ne_10m_admin_1_states_provinces.geojson",
		"ne_10m_populated_places.geojson",
	} {
		compressed, err := os.ReadFile(filepath.Join("geodata", name+".gz"))
		require.NoError(t, err)
		reader, err := gzip.NewReader(bytes.NewReader(compressed))
		require.NoError(t, err)
		data, err := io.ReadAll(reader)
		require.NoError(t, err)
		sum := sha256.Sum256(data)
		sums[name] = hex.EncodeToString(sum[:])
	}
	assert.Equal(t, "photo-technical/v5", PhotoTechnicalProjectionRecipe)
	assert.Equal(t, map[string]string{
		"ne_10m_admin_0_countries.geojson":        "27db73de0818a97f9c7beda9590d39a0c39e9ff45e8f2f32fe6c9f284945d572",
		"ne_10m_admin_1_states_provinces.geojson": "ae0d6d65975daead72e054f3715273eda770e89386df5fc299b4cc198f9f4f20",
		"ne_10m_populated_places.geojson":         "91fdec1d0d1efae4d152f4ce08f11263a7e66fc7ee7a08553f7d1060e3234cc6",
	}, sums, "the embedded map changed: bump PhotoTechnicalProjectionRecipe so stored location labels are re-derived, then update both pins here")
}

func TestPhotoTechnicalMetadataRestoreRebuildsFromSourceMetadata(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	source := newTestStore(t)
	node := mustFile(t, source, source.RootID(), "roundtrip.jpg", fakeHash("a3"), 1, "image/jpeg")
	canonical := photoCanonical(t,
		photoMetadataField("image.exif.camera_model", "image.exif", "Model", photoString("Roundtrip")),
		photoMetadataField("created", "image.exif", "DateTimeOriginal",
			photoTimestamp("2024:06:02 00:30:00+02:00", "2024-06-02T00:30:00+02:00",
				document.SourceMetadataPrecisionSecond, document.SourceMetadataTimezoneOffset, "+02:00")),
		photoMetadataField("image.exif.gps_latitude", "image.exif", "GPSLatitude", photoString("48.8566000")),
		photoMetadataField("image.exif.gps_longitude", "image.exif", "GPSLongitude", photoString("2.3522000")),
	)
	mustPublishMetadata(t, source, node.BlobHash, fakeHash("e3"), canonical)
	var exported bytes.Buffer
	require.NoError(t, source.ExportMetadata(ctx, &exported))
	for _, derivedType := range []string{"photo_technical_metadata", "photo_technical_metadata_state"} {
		assert.NotContains(t, exported.String(), `"type":"`+derivedType+`"`)
	}
	target := newTestStore(t)
	require.NoError(t, target.ImportMetadata(ctx, bytes.NewReader(exported.Bytes())))
	projection, err := target.ContentVersionPhotoMetadata(ctx, node.CurrentVersionID)
	require.NoError(t, err)
	assert.Equal(t, "Roundtrip", *projection.Fields.CameraModel)
	require.NotNil(t, projection.Fields.LocationLabel)
	assert.Contains(t, *projection.Fields.LocationLabel, "France")
	var sortKey, date string
	require.NoError(t, target.db.QueryRowContext(ctx,
		`SELECT capture_sort_key, capture_date FROM photo_technical_metadata WHERE generation_id=?`,
		projection.GenerationID).Scan(&sortKey, &date))
	assert.Equal(t, "2024-06-01T22:30:00.000000000", sortKey)
	assert.Equal(t, "2024-06-02", date)
	var restored bytes.Buffer
	require.NoError(t, target.ExportMetadata(ctx, &restored))
	assert.Equal(t, exported.String(), restored.String())
	require.Equal(t, int64(1), browsePhotoPage(t, target, `{"text":"France","sort":{"field":"relevance"}}`).Total)
}
