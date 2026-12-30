package photostore

import (
	"context"
	"database/sql"

	"go.kenn.io/docbank/internal/processingstore"
)

// FaceEmbeddingFaces returns current photo boxes, including Hidden photos, for local inference.
func (s *Photos) FaceEmbeddingFaces(ctx context.Context, version string) ([]processingstore.PhotoFace, error) {
	var faces []processingstore.PhotoFace
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		if err := processingstore.LiveFaceEmbeddingSource(ctx, tx, version); err != nil {
			return err
		}
		var err error
		faces, err = processingstore.PhotoFacesQuery(ctx, tx, version)
		return err
	})
	return faces, err
}
