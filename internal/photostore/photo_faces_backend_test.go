package photostore_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/storetest"
)

func checkPhotoFaceMetadataPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	ctx := t.Context()
	setup, owner, login := storetest.NewTemplateDatabase(t)
	destination := storetest.OpenPostgresStore(t, owner, login)
	fixture := storetest.NewFaceDetectionTestFixture(t)
	require.NoError(t, fixture.Scan("b1", document.FaceObservation{
		Box:  document.FaceBox{X: .1, Y: .1, Width: .2, Height: .2},
		Roll: new(0.0), Facing: new(.9), EyesOpen: new(true), Smile: new(false),
	}))
	manualID := uuid.NewString()
	storetest.MustPhotoFace(t, fixture.S, fixture.Version, manualID, document.FaceBox{X: .7, Y: .7, Width: .2, Height: .2}, "")
	storetest.CopyStoreCatalogFixture(t, fixture.S, setup, storetest.PostgresEnrollmentCatalogs)

	var faces []photostore.MetadataPhotoFace
	require.NoError(t, photostore.PhotoFaceMetadata.Export(ctx, destination.DB, func(value any) error {
		face, ok := value.(photostore.MetadataPhotoFace)
		require.True(t, ok)
		faces = append(faces, face)
		return nil
	}))
	require.Len(t, faces, 2)
	for _, face := range faces {
		if face.FaceID == manualID {
			require.Nil(t, face.Roll)
			require.Nil(t, face.Facing)
			require.Nil(t, face.EyesOpen)
			require.Nil(t, face.Smile)
			require.Nil(t, face.DetectorFingerprint)
		} else {
			require.Equal(t, new(0.0), face.Roll)
			require.Equal(t, new(.9), face.Facing)
			require.Equal(t, new(true), face.EyesOpen)
			require.Equal(t, new(false), face.Smile)
			require.Equal(t, new(storetest.FakeHash("b1")), face.DetectorFingerprint)
		}
	}
	plan, err := destination.PreviewInitialAudit(ctx, destination.RootID(), "cli", nil)
	require.NoError(t, err)
	_, err = destination.EnableInitialAudit(ctx, plan)
	require.NoError(t, err)
}
