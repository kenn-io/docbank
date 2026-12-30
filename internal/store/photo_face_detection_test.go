package store_test

import (
	"bytes"
	"path/filepath"
	"testing"
	"uuid"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestPhotoFaceDetectionReleasedFaces(t *testing.T) {
	t.Parallel()
	for _, driver := range storetest.V090UpgradeDrivers() {
		t.Run(driver.Name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "vault.db")
			db, legacy := newReleasedFixtureStore(t, path, driver.Driver, schemaV0160SQL, 41)
			node := createReleasedFixtureFile(t, legacy, "portrait.jpg", storetest.FakeHash("a1"), 4, "image/jpeg")
			seedReleasedPhotoAsset(t, db, node.ID)
			faceID := uuid.New().String()
			storetest.MustExec(t, db, `INSERT INTO photo_faces(face_id,content_version_id,x,y,width,height,revision,created_at) VALUES(?,?,0,0,0.2,0.3,1,?)`, faceID, node.CurrentVersionID, corestore.NowRFC3339())
			require.NoError(t, db.Close())
			upgraded, err := store.Open(t.Context(), path, driver.Driver)
			require.NoError(t, err)
			defer func() { require.NoError(t, upgraded.Close()) }()
			faces, err := processingstore.PhotoFacesQuery(ctx, upgraded.DB, node.CurrentVersionID)
			require.NoError(t, err)
			require.Len(t, faces, 1)
			require.Equal(t, faceID, faces[0].FaceID)
			require.Nil(t, faces[0].Roll)
			require.Empty(t, faces[0].DetectorFingerprint)
			var exported bytes.Buffer
			require.NoError(t, upgraded.ExportMetadata(ctx, &exported))
			require.Contains(t, exported.String(), faceID)
			require.NotContains(t, exported.String(), `"detector_fingerprint":"`)
		})
	}
}
