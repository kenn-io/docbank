package storetest

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
)

type FaceDetectionTestFixture struct {
	t       *testing.T
	S       *store.Store
	Version string
}

func NewFaceDetectionTestFixture(t *testing.T) *FaceDetectionTestFixture {
	t.Helper()
	s := New(t)
	node := BrowsePhotoNode(t, s, "portrait.jpg", FakeHash("a1"), "image/jpeg")
	return &FaceDetectionTestFixture{t: t, S: s, Version: node.CurrentVersionID}
}

func (f *FaceDetectionTestFixture) Scan(detector string, observations ...document.FaceObservation) error {
	return f.S.WithStorageTx(f.t.Context(), func(tx *sql.Tx) error {
		return f.S.PublishFaceDetectionTx(f.t.Context(), tx, f.Version, FakeHash(detector), document.FaceDetection{Faces: observations}, time.Now())
	})
}

func (f *FaceDetectionTestFixture) Read() []processingstore.PhotoFace {
	f.t.Helper()
	faces, _, _, err := PhotoFacePersonNames(f.t.Context(), f.S, f.Version)
	require.NoError(f.t, err)
	return faces
}
