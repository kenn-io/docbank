package photostore_test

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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func photoNumber(value float64) document.SourceMetadataValueV1 {
	return document.SourceMetadataValueV1{Kind: document.SourceMetadataNumber, Number: &value}
}

func photoBoolean() document.SourceMetadataValueV1 {
	return document.SourceMetadataValueV1{Kind: document.SourceMetadataBoolean, Boolean: new(true)}
}

func TestPhotoTechnicalMetadataFields(t *testing.T) {
	t.Parallel()
	metadata := document.SourceMetadataV1{ContractVersion: document.SourceMetadataContractV1, Fields: []document.SourceMetadataFieldV1{
		storetest.PhotoMetadataField("image.exif.camera_make", "image.exif", "Make", storetest.PhotoString("Synthetic Camera")),
		storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString("Model 1")),
		storetest.PhotoMetadataField("image.exif.body_serial_number", "image.exif", "BodySerialNumber", storetest.PhotoString("Body-001")),
		storetest.PhotoMetadataField("image.exif.lens_make", "image.exif", "LensMake", storetest.PhotoString("Synthetic Lens")),
		storetest.PhotoMetadataField("image.exif.lens_model", "image.exif", "LensModel", storetest.PhotoString("Lens 1")),
		storetest.PhotoMetadataField("image.exif.iso", "image.exif", "PhotographicSensitivity", storetest.PhotoInteger(400)),
		storetest.PhotoMetadataField("media.container.width_px", "media.container", "RAFImageWidth", storetest.PhotoInteger(640)),
		storetest.PhotoMetadataField("image.exif.pixel_width", "image.exif", "PixelXDimension", storetest.PhotoInteger(320)),
		storetest.PhotoMetadataField("media.container.height_px", "media.container", "Height", storetest.PhotoInteger(480)),
		storetest.PhotoMetadataField("image.exif.exposure_time_seconds", "image.exif", "ExposureTime", photoNumber(0.01)),
		storetest.PhotoMetadataField("image.exif.f_number", "image.exif", "FNumber", photoNumber(2.8)),
		storetest.PhotoMetadataField("image.exif.exposure_bias_ev", "image.exif", "ExposureBiasValue", photoNumber(-1.5)),
		storetest.PhotoMetadataField("image.exif.focal_length_mm", "image.exif", "FocalLength", photoNumber(50)),
		storetest.PhotoMetadataField("image.exif.orientation", "image.exif", "Orientation", storetest.PhotoInteger(6)),
		storetest.PhotoMetadataField("created", "image.exif", "DateTimeOriginal",
			storetest.PhotoTimestamp("2024:05:06 12:34:56-07:00", "2024-05-06T12:34:56-07:00",
				document.SourceMetadataPrecisionSecond, document.SourceMetadataTimezoneOffset, "-07:00")),
		storetest.PhotoMetadataField("title", "xmp", "Title", storetest.PhotoString("ignored")),
	}}
	canonical, _, err := document.MarshalSourceMetadataV1(metadata)
	require.NoError(t, err)
	decoded, _, err := document.DecodeSourceMetadataV1(canonical)
	require.NoError(t, err)
	fields := photostore.ProjectPhotoTechnicalMetadata(decoded, nil)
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
	fields := photostore.ProjectPhotoTechnicalMetadata(document.SourceMetadataV1{
		ContractVersion: document.SourceMetadataContractV1,
		Fields: []document.SourceMetadataFieldV1{
			storetest.PhotoMetadataField("image.exif.iso", "image.exif", "ISO", storetest.PhotoInteger(800)),
		},
	}, nil)
	require.NotNil(t, fields.ISO)
	assert.Equal(t, int64(800), *fields.ISO)
}

func TestPhotoTechnicalMetadataIgnoresBooleanCameraKey(t *testing.T) {
	t.Parallel()
	canonical := storetest.PhotoCanonical(t,
		storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", photoBoolean()),
		storetest.PhotoMetadataField("image.exif.lens_model", "image.exif", "LensModel", storetest.PhotoString("Lens 1")),
	)
	metadata, _, err := document.DecodeSourceMetadataV1(canonical)
	require.NoError(t, err)
	fields := photostore.ProjectPhotoTechnicalMetadata(metadata, nil)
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
			fields := photostore.ProjectPhotoTechnicalMetadata(document.SourceMetadataV1{
				ContractVersion: document.SourceMetadataContractV1,
				Fields: []document.SourceMetadataFieldV1{
					storetest.PhotoMetadataField("media.container.width_px", "media.container", test.widthSource, storetest.PhotoInteger(6016)),
					storetest.PhotoMetadataField("media.container.height_px", "media.container", test.heightSource, storetest.PhotoInteger(4016)),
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
	fields := photostore.ProjectPhotoTechnicalMetadata(document.SourceMetadataV1{
		ContractVersion: document.SourceMetadataContractV1,
		Fields: []document.SourceMetadataFieldV1{storetest.PhotoMetadataField("created", "image.exif", "DateTimeOriginal",
			storetest.PhotoTimestamp("20240506", "2024-05-06", document.SourceMetadataPrecisionDate,
				document.SourceMetadataTimezoneOmitted, ""))},
	}, nil)
	require.NotNil(t, fields.CaptureTime)
	assert.Equal(t, "2024-05-06", *fields.CaptureTime)
	assert.Equal(t, "20240506", *fields.CaptureTimeRaw)
	assert.Equal(t, string(document.SourceMetadataPrecisionDate), *fields.CaptureTimePrecision)
	assert.Equal(t, string(document.SourceMetadataTimezoneOmitted), *fields.CaptureTimeTimezone)
	assert.Empty(t, *fields.CaptureTimeOffset)

	containerFields := photostore.ProjectPhotoTechnicalMetadata(document.SourceMetadataV1{
		ContractVersion: document.SourceMetadataContractV1,
		Fields: []document.SourceMetadataFieldV1{storetest.PhotoMetadataField("created", "media.container", "mvhd.CreationTime",
			storetest.PhotoTimestamp("2024-05-06T12:34:56-07:00", "2024-05-06T12:34:56-07:00",
				document.SourceMetadataPrecisionSecond, document.SourceMetadataTimezoneOffset, "-07:00"))},
	}, nil)
	require.NotNil(t, containerFields.CaptureTime)
	assert.Equal(t, "2024-05-06T12:34:56-07:00", *containerFields.CaptureTime)
	assert.Equal(t, "-07:00", *containerFields.CaptureTimeOffset)
}

func TestPhotoTechnicalMetadataVideoLocalDay(t *testing.T) { //nolint:paralleltest // sets time.Local
	original := time.Local
	t.Cleanup(func() { time.Local = original })
	for _, test := range []struct {
		zone, utc, want, kind, offset string
	}{
		{"America/New_York", "2024-07-05T01:30:00Z", "2024-07-04T21:30:00-04:00", "offset", "-04:00"},
		{"America/New_York", "2025-01-01T02:00:00Z", "2024-12-31T21:00:00-05:00", "offset", "-05:00"},
		{"UTC", "2024-07-05T01:30:00Z", "2024-07-05T01:30:00Z", "utc", ""},
		// Liberia was 44m30s behind UTC, and RFC 3339 cannot write the seconds.
		{"Africa/Monrovia", "1970-07-05T01:30:00Z", "1970-07-05T00:46:00-00:44", "offset", "-00:44"},
	} {
		t.Run(test.zone+"/"+test.utc, func(t *testing.T) {
			loc, err := time.LoadLocation(test.zone)
			require.NoError(t, err)
			time.Local = loc
			field := storetest.PhotoMetadataField("created", "media.container", "mvhd.CreationTime",
				storetest.PhotoTimestamp(test.utc, test.utc, document.SourceMetadataPrecisionSecond, document.SourceMetadataTimezoneUTC, ""))
			fields := photostore.ProjectPhotoTechnicalMetadata(document.SourceMetadataV1{
				ContractVersion: document.SourceMetadataContractV1,
				Fields:          []document.SourceMetadataFieldV1{field},
			}, nil)
			assert.Equal(t, &test.want, fields.CaptureTime)
			assert.Equal(t, &test.utc, fields.CaptureTimeRaw)
			assert.Equal(t, &test.kind, fields.CaptureTimeTimezone)
			assert.Equal(t, &test.offset, fields.CaptureTimeOffset)
		})
	}
}

func TestPhotoTechnicalMetadataCaptureKeys(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	node := storetest.MustFile(t, s, s.RootID(), "capture.jpg", storetest.FakeHash("a4"), 1, "image/jpeg")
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
				storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString("Capture Camera")),
			}
			if test.normalized != "" {
				fields = append(fields, storetest.PhotoMetadataField("created", "image.exif", "DateTimeOriginal",
					storetest.PhotoTimestamp(test.normalized, test.normalized, document.SourceMetadataTimestampPrecision(test.precision),
						document.SourceMetadataTimezoneKind(test.zone), test.offset)))
			}
			storetest.MustPublishMetadata(t, s, node.BlobHash, fmt.Sprintf("%064x", i+1), storetest.PhotoCanonical(t, fields...))
			var sortKey, date string
			require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT p.capture_sort_key, p.capture_date
				FROM photo_technical_metadata p JOIN source_metadata_heads h USING(generation_id)
				WHERE h.source_sha256=?`, node.BlobHash).Scan(&sortKey, &date))
			assert.Equal(t, test.sortKey, sortKey)
			assert.Equal(t, test.date, date)
		})
	}
}

func TestPhotoTechnicalMetadataFoldedLabels(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	node := storetest.MustFile(t, s, s.RootID(), "labels.jpg", storetest.FakeHash("b4"), 1, "image/jpeg")
	generation := storetest.MustPublishMetadata(t, s, node.BlobHash, storetest.FakeHash("e4"), storetest.PhotoCanonical(t,
		storetest.PhotoMetadataField("image.exif.camera_make", "image.exif", "Make", storetest.PhotoString("Straße")),
		storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString("MODEL")),
		storetest.PhotoMetadataField("image.exif.lens_make", "image.exif", "LensMake", storetest.PhotoString("Éclair")),
		storetest.PhotoMetadataField("image.exif.lens_model", "image.exif", "LensModel", storetest.PhotoString("Lens Σ"))))
	var cameraMake, cameraModel, lensMake, lensModel string
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT camera_make_folded, camera_model_folded,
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
		storetest.PhotoMetadataField("image.exif.gps_latitude", "image.exif", "GPSLatitude", storetest.PhotoString("48.8566000")),
		storetest.PhotoMetadataField("image.exif.gps_longitude", "image.exif", "GPSLongitude", storetest.PhotoString("2.3522000")),
	}}
	fields := photostore.ProjectPhotoTechnicalMetadata(valid, nil)
	require.NotNil(t, fields.Latitude)
	require.NotNil(t, fields.Longitude)
	assert.InDelta(t, 48.8566, *fields.Latitude, 0.0000001)
	assert.InDelta(t, 2.3522, *fields.Longitude, 0.0000001)
	invalid := valid
	invalid.Fields[1].Value.String = new("NaN")
	invalidFields := photostore.ProjectPhotoTechnicalMetadata(invalid, nil)
	assert.Nil(t, invalidFields.Latitude)
	assert.Nil(t, invalidFields.Longitude)
	ocean := valid
	ocean.Fields[0].Value.String = new("0")
	ocean.Fields[1].Value.String = new("-30")
	places, err := photostore.PhotoNaturalEarth()
	require.NoError(t, err)
	oceanFields := photostore.ProjectPhotoTechnicalMetadata(ocean, places)
	require.NotNil(t, oceanFields.Latitude)
	require.NotNil(t, oceanFields.Longitude)
	assert.Nil(t, oceanFields.LocationLabel, "valid open-ocean GPS keeps coordinates without a fabricated label")
}

func TestPhotoTechnicalMetadataPublication(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	sourceSHA256 := storetest.FakeHash("a5")
	storetest.MustFile(t, s, s.RootID(), "atomic.jpg", sourceSHA256, 1, "image/jpeg")
	canonical := storetest.PhotoCanonical(t,
		storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString("Atomic")),
	)
	storetest.MustExec(t, s.DB, `CREATE TRIGGER photo_technical_metadata_test_failure
		BEFORE INSERT ON photo_technical_metadata BEGIN SELECT RAISE(ABORT, 'test projection failure'); END`)
	_, err := s.PublishSourceMetadata(ctx, sourceSHA256, storetest.FakeHash("f5"), canonical)
	require.ErrorContains(t, err, "test projection failure")
	var generations int
	require.NoError(t, s.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM source_metadata_generations WHERE source_sha256=?`, sourceSHA256).Scan(&generations))
	assert.Zero(t, generations, "projection failure must roll back source publication")
}

func TestPhotoTechnicalMetadataSkipsFilesWithoutPhotoFacts(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	source := storetest.New(t)
	node := storetest.MustFile(t, source, source.RootID(), "report.pdf", storetest.FakeHash("b1"), 1, "application/pdf")
	canonical := storetest.PhotoCanonical(t, storetest.PhotoMetadataField("title", "xmp", "Title", storetest.PhotoString("Report")))
	storetest.MustPublishMetadata(t, source, node.BlobHash, storetest.FakeHash("e1"), canonical)
	_, err := source.ContentVersionPhotoMetadata(ctx, node.CurrentVersionID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	target := restoredFromExport(t, source)
	var rows int
	require.NoError(t, target.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM photo_technical_metadata`).Scan(&rows))
	assert.Zero(t, rows)
}

func TestPhotoTechnicalMetadataRecipeChangeReprojectsOnOpen(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "docbank.db")
	s, err := store.Open(t.Context(), path)
	require.NoError(t, err)
	stale := storetest.MustFile(t, s, s.RootID(), "stale.jpg", storetest.FakeHash("b2"), 1, "image/jpeg")
	storetest.MustPublishMetadata(t, s, stale.BlobHash, storetest.FakeHash("e2"), storetest.PhotoCanonical(t,
		storetest.PhotoMetadataField("created", "image.exif", "DateTimeOriginal",
			storetest.PhotoTimestamp("2024-06-02T00:30:00+02:00", "2024-06-02T00:30:00+02:00",
				document.SourceMetadataPrecisionSecond, document.SourceMetadataTimezoneOffset, "+02:00")),
		storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString("Current")),
		storetest.PhotoMetadataField("image.exif.body_serial_number", "image.exif", "BodySerialNumber", storetest.PhotoString("Body-001"))))
	gained := storetest.MustFile(t, s, s.RootID(), "gained.jpg", storetest.FakeHash("b3"), 1, "image/jpeg")
	gainedGeneration := storetest.MustPublishMetadata(t, s, gained.BlobHash, storetest.FakeHash("e3"), storetest.PhotoCanonical(t,
		storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString("Gained"))))
	// Simulate rows from an older recipe: one stale row and one generation it left without a row.
	storetest.MustExec(t, s.DB, `UPDATE photo_technical_metadata SET camera_model='Stale', body_serial_number=NULL,
		capture_sort_key='', capture_date='', camera_model_folded=''
		WHERE generation_id<>?`, gainedGeneration.GenerationID)
	storetest.MustExec(t, s.DB, `DELETE FROM photo_technical_metadata WHERE generation_id=?`, gainedGeneration.GenerationID)
	storetest.MustExec(t, s.DB, `UPDATE photo_technical_metadata_state SET projection_recipe='photo-technical/v0'`)
	require.NoError(t, s.Close())

	reopened, err := store.Open(t.Context(), path)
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
	current, err := photostore.PhotoTechnicalRecipeCurrent(ctx, reopened.DB)
	require.NoError(t, err)
	assert.True(t, current)
	var sortKey, date, camera string
	require.NoError(t, reopened.DB.QueryRowContext(ctx, `SELECT p.capture_sort_key, p.capture_date, p.camera_model_folded
		FROM photo_technical_metadata p JOIN source_metadata_heads h USING(generation_id)
		WHERE h.source_sha256=?`, stale.BlobHash).Scan(&sortKey, &date, &camera))
	assert.Equal(t, "2024-06-01T22:30:00.000000000", sortKey)
	assert.Equal(t, "2024-06-02", date)
	assert.Equal(t, "current", camera)
	require.Equal(t, int64(1), storetest.BrowsePhotoPage(t, reopened, `{"text":"Current","sort":{"field":"relevance"}}`).Total)
}

func TestPhotoTechnicalMetadataBackupScope(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	node := storetest.MustFile(t, s, s.RootID(), "backup.jpg", storetest.FakeHash("a8"), 1, "image/jpeg")
	canonical := storetest.PhotoCanonical(t,
		storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString("Backup")),
	)
	generation := storetest.MustPublishMetadata(t, s, node.BlobHash, storetest.FakeHash("f9"), canonical)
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
	s := storetest.New(t)
	ctx := t.Context()
	directory, _, err := s.MkdirPath(ctx, "/photos")
	require.NoError(t, err)
	_, err = s.ContentVersionPhotoMetadata(ctx, directory.CurrentVersionID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	node := storetest.MustFile(t, s, s.RootID(), "lifecycle.jpg", storetest.FakeHash("aa"), 1, "image/jpeg")
	canonical := storetest.PhotoCanonical(t,
		storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString("Lifecycle")),
	)
	generation := storetest.MustPublishMetadata(t, s, node.BlobHash, storetest.FakeHash("fa"), canonical)
	automatic := storetest.MustAssetOf(t, s, node.ID)
	assert.Equal(t, photostore.PhotoRoleImage, automatic.Files[0].Role)
	projection, err := s.ContentVersionPhotoMetadata(ctx, node.CurrentVersionID)
	require.NoError(t, err)
	assert.Equal(t, generation.GenerationID, projection.GenerationID)
	excluded := mustExclude(t, s, automatic.ID, automatic.Revision)
	require.NotNil(t, excluded.ExcludedAt)
	projection, err = s.ContentVersionPhotoMetadata(ctx, node.CurrentVersionID)
	require.NoError(t, err)
	assert.Equal(t, generation.GenerationID, projection.GenerationID)
	trashed := storetest.MustTrash(t, s, node.ID, node.Revision)
	projection, err = s.ContentVersionPhotoMetadata(ctx, node.CurrentVersionID)
	require.NoError(t, err)
	assert.Equal(t, generation.GenerationID, projection.GenerationID)
	_, _, err = s.Restore(ctx, trashed.ID, trashed.Revision)
	require.NoError(t, err)
	projection, err = s.ContentVersionPhotoMetadata(ctx, node.CurrentVersionID)
	require.NoError(t, err)
	assert.Equal(t, "Lifecycle", *projection.Fields.CameraModel)

	raw := storetest.MustFile(t, s, s.RootID(), "lifecycle.cr2", storetest.FakeHash("ab"), 1, "application/octet-stream")
	group := storetest.MustPromote(t, s, raw.ID, nil, photostore.PhotoRoleRAW, "")
	assert.Equal(t, photostore.PhotoRoleRAW, group.Files[0].Role)

	attached := storetest.MustFile(t, s, s.RootID(), "attached.jpg", storetest.FakeHash("ac"), 1, "image/jpeg")
	attachedCanonical := storetest.PhotoCanonical(t,
		storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString("Attached")),
	)
	storetest.MustPublishMetadata(t, s, attached.BlobHash, storetest.FakeHash("fb"), attachedCanonical)
	attachedAutomatic := storetest.MustAssetOf(t, s, attached.ID)
	attachedFileID := attachedAutomatic.Files[0].ID
	storetest.MustDetach(t, s, attachedAutomatic.ID, attachedAutomatic.Revision, attachedFileID, photostore.PhotoDetachOptions{})
	group = storetest.MustAttach(t, s, group.ID, group.Revision, attached.ID, photostore.PhotoRoleImage, nil)
	attachedMembership := storetest.MustAssetOf(t, s, attached.ID)
	assert.Equal(t, group.ID, attachedMembership.ID)

	preference := "image"
	settings := mustSetPhotoSettings(t, s, 1, photostore.PhotoSettingsUpdate{Preference: &preference})
	assert.Equal(t, int64(2), settings.Revision)
	group = storetest.MustAsset(t, s, group.ID)
	assert.Equal(t, photostore.PhotoDisplayVault, group.DisplaySource)
	assert.Equal(t, photostore.PhotoRoleImage, storetest.FileByID(group.Files, *group.DisplayFileID).Role)
	rawFileID := storetest.FileByRole(group.Files, photostore.PhotoRoleRAW).ID
	group = storetest.MustSetDisplay(t, s, group.ID, group.Revision, &rawFileID)
	assert.Equal(t, photostore.PhotoDisplayAsset, group.DisplaySource)
	assert.Equal(t, rawFileID, *group.DisplayOverrideFileID)
	group = mustExclude(t, s, group.ID, group.Revision)
	require.NotNil(t, group.ExcludedAt)
	attachedProjection, err := s.ContentVersionPhotoMetadata(ctx, attached.CurrentVersionID)
	require.NoError(t, err)
	assert.Equal(t, "Attached", *attachedProjection.Fields.CameraModel)

	history := storetest.MustFile(t, s, s.RootID(), "history.jpg", storetest.FakeHash("ad"), 1, "image/jpeg")
	historicalVersionID := history.CurrentVersionID
	historicalCanonical := storetest.PhotoCanonical(t,
		storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString("Historical")),
	)
	storetest.MustPublishMetadata(t, s, history.BlobHash, storetest.FakeHash("fc"), historicalCanonical)
	replaced, replacement := storetest.MustReplace(t, s, history.ID, history.Revision, storetest.FakeHash("ae"), 1, "image/jpeg")
	replacementCanonical := storetest.PhotoCanonical(t,
		storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString("Replacement")),
	)
	storetest.MustPublishMetadata(t, s, replacement.BlobHash, storetest.FakeHash("fd"), replacementCanonical)
	storetest.MustPrune(t, s, replaced.ID, replaced.Revision,
		store.VersionPruneSelector{VersionIDs: []string{historicalVersionID}})
	_, err = s.ContentVersionPhotoMetadata(ctx, historicalVersionID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	replacementProjection, err := s.ContentVersionPhotoMetadata(ctx, replacement.ID)
	require.NoError(t, err)
	assert.Equal(t, "Replacement", *replacementProjection.Fields.CameraModel)
}

func TestPhotoTechnicalMetadataGenerationCascade(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	node := storetest.MustFile(t, s, s.RootID(), "cascade.jpg", storetest.FakeHash("ab"), 1, "image/jpeg")
	canonical := storetest.PhotoCanonical(t,
		storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString("DeletedCamera")),
	)
	generation := storetest.MustPublishMetadata(t, s, node.BlobHash, storetest.FakeHash("fb"), canonical)
	storetest.MustExec(t, s.DB, `DELETE FROM source_metadata_heads WHERE source_sha256=?`, node.BlobHash)
	storetest.MustExec(t, s.DB, `DELETE FROM source_metadata_generations WHERE generation_id=?`, generation.GenerationID)
	var projections int
	require.NoError(t, s.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM photo_technical_metadata WHERE generation_id=?`, generation.GenerationID).Scan(&projections))
	assert.Zero(t, projections)
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM photo_metadata_fts WHERE generation_id=?`, generation.GenerationID).Scan(&projections))
	require.Zero(t, projections)
}

func TestPhotoTechnicalMetadataCorruptSource(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	type published struct {
		node       corestore.Node
		generation string
	}
	var sources []published
	for _, seed := range []string{"a2", "b2"} {
		node := storetest.MustFile(t, s, s.RootID(), seed+".jpg", storetest.FakeHash(seed), 1, "image/jpeg")
		canonical := storetest.PhotoCanonical(t, storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString(seed)))
		generation := storetest.MustPublishMetadata(t, s, node.BlobHash, storetest.FakeHash("e"+seed), canonical)
		sources = append(sources, published{node: node, generation: generation.GenerationID})
	}
	// Corrupt the generation the refresh visits first, so a stop there would skip the healthy one.
	if sources[1].generation < sources[0].generation {
		sources[0], sources[1] = sources[1], sources[0]
	}
	corrupt, healthy := sources[0], sources[1]
	storetest.MustExec(t, s.DB, `DROP TRIGGER source_metadata_generations_immutable_update`)
	storetest.MustExec(t, s.DB, `UPDATE source_metadata_generations SET canonical_json=? WHERE generation_id=?`, []byte("{}"), corrupt.generation)
	_, err := s.ContentVersionPhotoMetadata(ctx, corrupt.node.CurrentVersionID)
	require.ErrorIs(t, err, photostore.ErrSourceMetadataCorrupt)
	storetest.MustExec(t, s.DB, `DELETE FROM photo_technical_metadata`)
	storetest.MustExec(t, s.DB, `DELETE FROM photo_technical_metadata_state`)
	tx, err := s.DB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	require.NoError(t, s.RefreshPhotoTechnicalMetadataTx(ctx, tx), "corrupt evidence must not block re-projection")
	var projected int
	require.NoError(t, tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM photo_technical_metadata WHERE generation_id=?`, healthy.generation).Scan(&projected))
	assert.Equal(t, 1, projected, "a corrupt generation must not stop later generations from projecting")
	current, err := photostore.PhotoTechnicalRecipeCurrent(ctx, tx)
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
		compressed, err := os.ReadFile(filepath.Join("..", "geo", "geodata", name+".gz"))
		require.NoError(t, err)
		reader, err := gzip.NewReader(bytes.NewReader(compressed))
		require.NoError(t, err)
		data, err := io.ReadAll(reader)
		require.NoError(t, err)
		sum := sha256.Sum256(data)
		sums[name] = hex.EncodeToString(sum[:])
	}
	assert.Equal(t, "photo-technical/v7", photostore.PhotoTechnicalProjectionRecipe)
	assert.Equal(t, map[string]string{
		"ne_10m_admin_0_countries.geojson":        "27db73de0818a97f9c7beda9590d39a0c39e9ff45e8f2f32fe6c9f284945d572",
		"ne_10m_admin_1_states_provinces.geojson": "ae0d6d65975daead72e054f3715273eda770e89386df5fc299b4cc198f9f4f20",
		"ne_10m_populated_places.geojson":         "91fdec1d0d1efae4d152f4ce08f11263a7e66fc7ee7a08553f7d1060e3234cc6",
	}, sums, "the embedded map changed: bump PhotoTechnicalProjectionRecipe so stored location labels are re-derived, then update both pins here")
}

func TestPhotoTechnicalMetadataRestoreRebuildsFromSourceMetadata(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	source := storetest.New(t)
	node := storetest.MustFile(t, source, source.RootID(), "roundtrip.jpg", storetest.FakeHash("a3"), 1, "image/jpeg")
	canonical := storetest.PhotoCanonical(t,
		storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString("Roundtrip")),
		storetest.PhotoMetadataField("created", "image.exif", "DateTimeOriginal",
			storetest.PhotoTimestamp("2024:06:02 00:30:00+02:00", "2024-06-02T00:30:00+02:00",
				document.SourceMetadataPrecisionSecond, document.SourceMetadataTimezoneOffset, "+02:00")),
		storetest.PhotoMetadataField("image.exif.gps_latitude", "image.exif", "GPSLatitude", storetest.PhotoString("48.8566000")),
		storetest.PhotoMetadataField("image.exif.gps_longitude", "image.exif", "GPSLongitude", storetest.PhotoString("2.3522000")),
	)
	storetest.MustPublishMetadata(t, source, node.BlobHash, storetest.FakeHash("e3"), canonical)
	var exported bytes.Buffer
	require.NoError(t, source.ExportMetadata(ctx, &exported))
	for _, derivedType := range []string{"photo_technical_metadata", "photo_technical_metadata_state"} {
		assert.NotContains(t, exported.String(), `"type":"`+derivedType+`"`)
	}
	target := storetest.New(t)
	require.NoError(t, target.ImportMetadata(ctx, bytes.NewReader(exported.Bytes())))
	projection, err := target.ContentVersionPhotoMetadata(ctx, node.CurrentVersionID)
	require.NoError(t, err)
	assert.Equal(t, "Roundtrip", *projection.Fields.CameraModel)
	require.NotNil(t, projection.Fields.LocationLabel)
	assert.Contains(t, *projection.Fields.LocationLabel, "France")
	var sortKey, date string
	require.NoError(t, target.DB.QueryRowContext(ctx,
		`SELECT capture_sort_key, capture_date FROM photo_technical_metadata WHERE generation_id=?`,
		projection.GenerationID).Scan(&sortKey, &date))
	assert.Equal(t, "2024-06-01T22:30:00.000000000", sortKey)
	assert.Equal(t, "2024-06-02", date)
	var restored bytes.Buffer
	require.NoError(t, target.ExportMetadata(ctx, &restored))
	assert.Equal(t, exported.String(), restored.String())
	require.Equal(t, int64(1), storetest.BrowsePhotoPage(t, target, `{"text":"France","sort":{"field":"relevance"}}`).Total)
}
