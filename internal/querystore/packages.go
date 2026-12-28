package querystore

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"

	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/loadfile"
)

var ErrPackageConflict = errors.New("package_conflict: package request conflicts with recorded authority")

// CollectionSnapshotRepresentation freezes one verified role of an occurrence.
type CollectionSnapshotRepresentation struct {
	OccurrenceID        string `json:"occurrence_id"`
	Role                string `json:"role"`
	Ordinal             int    `json:"ordinal"`
	Status              string `json:"status"`
	TextAuthority       string `json:"text_authority"`
	ContentVersionID    string `json:"content_version_id"`
	BlobSHA256          string `json:"blob_sha256"`
	MediaType           string `json:"media_type"`
	Size                int64  `json:"size"`
	PageNumber          int    `json:"page_number"`
	VerifiedPageCount   int    `json:"verified_page_count"`
	RecipeSHA256        string `json:"recipe_sha256"`
	RenditionBuildID    string `json:"rendition_build_id"`
	LexicalGenerationID string `json:"lexical_generation_id"`
}

// CollectionSnapshotMember is durable package membership. Query snapshots use
// a separate SnapshotMember projection and have a different lifetime.
type CollectionSnapshotMember struct {
	Ordinal             int                                `json:"ordinal"`
	OccurrenceID        string                             `json:"occurrence_id"`
	NodeID              int64                              `json:"node_id"`
	ContentVersionID    string                             `json:"content_version_id"`
	BlobSHA256          string                             `json:"blob_sha256"`
	Size                int64                              `json:"size"`
	FamilyID            string                             `json:"family_id"`
	ParentOccurrenceID  string                             `json:"parent_occurrence_id"`
	FamilyOrder         int                                `json:"family_order"`
	DisplayName         string                             `json:"display_name"`
	FrozenFieldsJSON    string                             `json:"frozen_fields_json"`
	DocumentKind        string                             `json:"document_kind"`
	SelectedSourcePages []int                              `json:"selected_source_pages"`
	SelectedPDFSHA256   string                             `json:"selected_pdf_sha256"`
	SourcePageCount     int                                `json:"source_page_count"`
	SourceCollectionIDs []string                           `json:"source_collection_ids"`
	Representations     []CollectionSnapshotRepresentation `json:"representations"`
}

// PackageFrozenField retains the import mapping's disclosure decision.
type PackageFrozenField struct {
	Field     loadfile.Field `json:"field"`
	Sensitive bool           `json:"sensitive"`
}

func DecodeSnapshotMember(encoded []byte, checksum string) (CollectionSnapshotMember, error) {
	member, err := canonical.Decode[CollectionSnapshotMember](encoded)
	if err != nil {
		return CollectionSnapshotMember{}, err
	}
	hash := sha256.Sum256(encoded)
	if hex.EncodeToString(hash[:]) != checksum {
		return CollectionSnapshotMember{}, ErrPackageConflict
	}
	return member, nil
}
