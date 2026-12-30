package photostore

import (
	"context"
	"fmt"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
)

type metadataPhotoFaceBeforeDetection struct {
	Type             string  `json:"type"`
	FaceID           string  `json:"face_id" db:"face_id"`
	ContentVersionID string  `json:"content_version_id" db:"content_version_id"`
	X                float64 `json:"x" db:"x"`
	Y                float64 `json:"y" db:"y"`
	Width            float64 `json:"width" db:"width"`
	Height           float64 `json:"height" db:"height"`
	Revision         int64   `json:"revision" db:"revision"`
	AssertionID      *string `json:"assertion_id" db:"assertion_id"`
	CreatedAt        string  `json:"created_at" db:"created_at"`
}

type MetadataPhotoFace struct {
	Roll                *float64 `json:"roll,omitempty" db:"roll"`
	Facing              *float64 `json:"facing,omitempty" db:"facing"`
	EyesOpen            *bool    `json:"eyes_open,omitempty" db:"eyes_open"`
	Smile               *bool    `json:"smile,omitempty" db:"smile"`
	DetectorFingerprint *string  `json:"detector_fingerprint,omitempty" db:"detector_fingerprint"`
	Type                string   `json:"type"`
	FaceID              string   `json:"face_id" db:"face_id"`
	ContentVersionID    string   `json:"content_version_id" db:"content_version_id"`
	X                   float64  `json:"x" db:"x"`
	Y                   float64  `json:"y" db:"y"`
	Width               float64  `json:"width" db:"width"`
	Height              float64  `json:"height" db:"height"`
	Revision            int64    `json:"revision" db:"revision"`
	AssertionID         *string  `json:"assertion_id" db:"assertion_id"`
	CreatedAt           string   `json:"created_at" db:"created_at"`
}

var PhotoFaceMetadata = corestore.NewMetadataTable(corestore.MetadataTable[MetadataPhotoFace]{Record: MetadataPhotoFace{Type: "photo_face"}, Table: "photo_faces", Suffix: "ORDER BY face_id", Validate: func(v MetadataPhotoFace) error {
	if v.Type != "photo_face" {
		return processingstore.ErrInvalidPhotoFace
	}
	face := processingstore.PhotoFace{FaceID: v.FaceID, ContentVersionID: v.ContentVersionID, Box: document.FaceBox{X: v.X, Y: v.Y, Width: v.Width, Height: v.Height}, Revision: v.Revision, CreatedAt: v.CreatedAt, Roll: v.Roll, Facing: v.Facing, EyesOpen: v.EyesOpen, Smile: v.Smile}
	if v.DetectorFingerprint != nil {
		face.DetectorFingerprint = *v.DetectorFingerprint
	}
	if v.AssertionID != nil {
		face.AssertionID = *v.AssertionID
	}
	return validatePhotoFace(face)
}, CheckExport: true})

func ValidatePhotoFaceMetadataState(ctx context.Context, q corestore.MetadataQuerier, version int) error {
	var codec corestore.MetadataRecordCodec = PhotoFaceMetadata
	if version < corestore.PhotoFaceDetectionStorageSchemaVersion {
		codec = PhotoFaceMetadataBeforeDetection
	}
	if err := codec.ValidateRows(ctx, q); err != nil {
		return fmt.Errorf("validating photo face metadata records: %w", err)
	}
	return validatePhotoFaceReferences(ctx, q)
}

func ValidatePhotoFaceDecisionReferences(ctx context.Context, q corestore.MetadataQuerier, rejectionLimit int) error {
	if rejectionLimit <= 0 {
		rejectionLimit = maxPhotoFaceRejections
	}
	if err := RequirePhotoFaceRejectionBound(ctx, q, "", "", "", rejectionLimit); err != nil {
		return fmt.Errorf("%w: validating face rejection bounds: %w", processingstore.ErrInvalidPhotoFace, err)
	}
	return validatePersonKeyFaces(ctx, q, "", processingstore.ErrInvalidPhotoFace)
}

func validatePersonKeyFaces(ctx context.Context, q corestore.MetadataQuerier, personID string, invalidError error) error {
	var invalid bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM persons p LEFT JOIN photo_faces f ON f.face_id=p.key_face_id LEFT JOIN person_document_assertions a ON a.assertion_id=f.assertion_id WHERE ($1='' OR p.person_id=$2) AND p.key_face_id IS NOT NULL AND (a.person_id IS NULL OR a.person_id<>p.person_id OR a.action<>'assert'))`, personID, personID).Scan(&invalid); err != nil {
		return err
	}
	if invalid {
		return invalidError
	}
	return nil
}

var PhotoFaceMetadataBeforeDetection = corestore.NewMetadataTable(corestore.MetadataTable[metadataPhotoFaceBeforeDetection]{Record: metadataPhotoFaceBeforeDetection{Type: "photo_face"}, Table: "photo_faces", Suffix: "ORDER BY face_id", CheckExport: true, Validate: func(v metadataPhotoFaceBeforeDetection) error {
	face := processingstore.PhotoFace{FaceID: v.FaceID, ContentVersionID: v.ContentVersionID, Box: document.FaceBox{X: v.X, Y: v.Y, Width: v.Width, Height: v.Height}, Revision: v.Revision, CreatedAt: v.CreatedAt}
	if v.AssertionID != nil {
		face.AssertionID = *v.AssertionID
	}
	return validatePhotoFace(face)
}})
