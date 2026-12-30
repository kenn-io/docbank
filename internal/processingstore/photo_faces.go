package processingstore

import (
	"context"
	"errors"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
)

var ErrInvalidPhotoFace = errors.New("invalid photo face")

type PhotoFace struct {
	Roll                *float64 `json:"roll,omitzero"`
	Facing              *float64 `json:"facing,omitzero"`
	EyesOpen            *bool    `json:"eyes_open,omitzero"`
	Smile               *bool    `json:"smile,omitzero"`
	DetectorFingerprint string   `json:"detector_fingerprint,omitzero"`

	FaceID            string           `json:"face_id"`
	ContentVersionID  string           `json:"content_version_id"`
	Box               document.FaceBox `json:"box"`
	Revision          int64            `json:"revision"`
	AssertionID       string           `json:"assertion_id,omitzero"`
	CreatedAt         string           `json:"created_at"`
	RejectedPersonIDs []string         `json:"rejected_person_ids,omitzero" maxItems:"1000"`
	Dismissed         bool             `json:"dismissed"`
}

const PhotoFaceColumns = `face_id,content_version_id,x,y,width,height,revision,COALESCE(assertion_id,''),created_at,roll,facing,eyes_open,smile,COALESCE(detector_fingerprint,'')`

func ScanPhotoFace(row corestore.Scanner) (PhotoFace, error) {
	var face PhotoFace
	err := row.Scan(&face.FaceID, &face.ContentVersionID, &face.Box.X, &face.Box.Y, &face.Box.Width, &face.Box.Height, &face.Revision, &face.AssertionID, &face.CreatedAt, &face.Roll, &face.Facing, &face.EyesOpen, &face.Smile, &face.DetectorFingerprint)
	return face, err
}

func PhotoFacesQuery(ctx context.Context, q corestore.MetadataQuerier, versionID string) ([]PhotoFace, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+PhotoFaceColumns+` FROM photo_faces WHERE content_version_id=$1 ORDER BY face_id LIMIT $2`, versionID, document.MaxPhotoRecordsPerVersion+1)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	faces := make([]PhotoFace, 0)
	for rows.Next() {
		face, err := ScanPhotoFace(rows)
		if err != nil {
			return nil, err
		}
		if len(faces) == document.MaxPhotoRecordsPerVersion {
			return nil, ErrInvalidPhotoFace
		}
		faces = append(faces, face)
	}
	return faces, rows.Err()
}
