package peoplestore_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkPhotoTechnicalMetadataRepublication(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	node := storetest.MustFile(t, s, s.RootID(), "republication.jpg", storetest.FakeHash("ac"), 1, "image/jpeg")
	canonicalA := storetest.PhotoCanonical(t,
		storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString("A")),
	)
	canonicalB := storetest.PhotoCanonical(t,
		storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString("B")),
	)
	generationA := storetest.MustPublishMetadata(t, s, node.BlobHash, storetest.FakeHash("fc"), canonicalA)
	storetest.MustPublishMetadata(t, s, node.BlobHash, storetest.FakeHash("fd"), canonicalB)
	storetest.MustPublishMetadata(t, s, node.BlobHash, storetest.FakeHash("fc"), canonicalA)
	projection, err := s.ContentVersionPhotoMetadata(ctx, node.CurrentVersionID)
	require.NoError(t, err)
	assert.Equal(t, generationA.GenerationID, projection.GenerationID)
	assert.Equal(t, "A", *projection.Fields.CameraModel)
	storetest.MustExec(t, s.DB, `DELETE FROM photo_technical_metadata WHERE generation_id=$1`, generationA.GenerationID)
	storetest.MustPublishMetadata(t, s, node.BlobHash, storetest.FakeHash("fc"), canonicalA)
	projection, err = s.ContentVersionPhotoMetadata(ctx, node.CurrentVersionID)
	require.NoError(t, err)
	assert.Equal(t, generationA.GenerationID, projection.GenerationID)
}

func checkPhotoTechnicalMetadataVersionBinding(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	first := storetest.MustFile(t, s, s.RootID(), "versioned.jpg", storetest.FakeHash("a6"), 1, "image/jpeg")
	canonicalA := storetest.PhotoCanonical(t,
		storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString("A")),
	)
	canonicalB := storetest.PhotoCanonical(t,
		storetest.PhotoMetadataField("image.exif.camera_model", "image.exif", "Model", storetest.PhotoString("B")),
	)
	generationA := storetest.MustPublishMetadata(t, s, first.BlobHash, storetest.FakeHash("f6"), canonicalA)
	replaced, second := storetest.MustReplace(t, s, first.ID, first.Revision, storetest.FakeHash("b6"), 1, "image/jpeg")
	generationB := storetest.MustPublishMetadata(t, s, second.BlobHash, storetest.FakeHash("f7"), canonicalB)
	reverted, revert, _, err := s.RevertContent(ctx, replaced.ID, replaced.Revision, first.CurrentVersionID)
	require.NoError(t, err)
	late := storetest.MustFile(t, s, s.RootID(), "late-copy.jpg", first.BlobHash, 1, "image/jpeg")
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
