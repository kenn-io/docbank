package photostore

import (
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
	"go.kenn.io/kit/packstore"
)

type MetadataWatchSource struct {
	Type             string  `json:"type"`
	WatchName        string  `json:"watch_name" db:"watch_name,bytes"`
	SourceRef        string  `json:"source_ref" db:"source_ref,bytes"`
	NodeID           int64   `json:"node_id" db:"node_id"`
	BlobHash         string  `json:"blob_hash" db:"blob_hash"`
	Size             int64   `json:"size" db:"size"`
	PendingVersionID *string `json:"pending_version_id,omitempty" db:"pending_version_id"`
}

type MetadataPushSource struct {
	Type               string `json:"type"`
	PushName           string `json:"push_name" db:"push_name"`
	SourceRef          string `json:"source_ref" db:"source_ref"`
	NodeID             int64  `json:"node_id" db:"node_id"`
	ProvenanceIdentity string `json:"provenance_identity" db:"provenance_identity"`
	BlobHash           string `json:"blob_hash" db:"blob_hash"`
	Size               int64  `json:"size" db:"size"`
	AcceptedAt         string `json:"accepted_at" db:"accepted_at"`
}

const MetadataWatchSourceType = "watch_source"

const MetadataPushSourceType = "push_source"

const metadataPhotoAssetType = "photo_asset"

const MetadataPhotoFileType = "photo_file"

const MetadataPhotoSettingsType = "photo_library_settings"

const metadataPhotoReceiptType = "photo_change_receipt"

func ValidateIngestRecord(v vaultrecord.MetadataIngest) error {
	if v.Type != vaultrecord.MetadataIngestType || v.SourceKind == "" || v.SourceDesc == "" {
		return errors.New("invalid ingest record")
	}
	if err := corestore.ValidateUUIDv4(v.ID); err != nil {
		return fmt.Errorf("invalid ingest ID: %w", err)
	}
	if err := corestore.ValidateUTF8Field("ingest source_kind", v.SourceKind); err != nil {
		return err
	}
	if err := corestore.ValidateUTF8Field("ingest source_desc", v.SourceDesc); err != nil {
		return err
	}
	return corestore.CheckMetadataTime("ingest started_at", v.StartedAt)
}

func ValidateProvenanceRecord(v corestore.MetadataProvenance) error {
	if v.Identity == "" {
		return errors.New("invalid provenance record")
	}
	if err := validateProvenanceFields(v); err != nil {
		return err
	}
	if _, err := packstore.ParseHash(v.Identity); err != nil {
		return fmt.Errorf("invalid provenance identity: %w", err)
	}
	want, err := corestore.ProvenanceIdentity(v)
	if err != nil {
		return fmt.Errorf("computing provenance identity: %w", err)
	}
	if v.Identity != want {
		return errors.New("provenance identity does not match its immutable fields")
	}
	return nil
}

func validateProvenanceFields(v corestore.MetadataProvenance) error {
	if v.Type != vaultrecord.MetadataProvenanceType || v.NodeID <= 0 || v.OriginalPath == "" {
		return errors.New("invalid provenance record")
	}
	if err := corestore.ValidateUUIDv4(v.IngestID); err != nil {
		return fmt.Errorf("invalid provenance ingest ID: %w", err)
	}
	if err := corestore.ValidateUTF8Field("provenance original_path", v.OriginalPath); err != nil {
		return err
	}
	if v.OriginalMTime != nil {
		if err := validateProvenanceTime(*v.OriginalMTime); err != nil {
			return err
		}
	}
	if v.Supersedes != nil {
		if _, err := packstore.ParseHash(*v.Supersedes); err != nil {
			return fmt.Errorf("invalid superseded provenance identity: %w", err)
		}
	}
	return nil
}

func ValidateWatchSourceRecord(v MetadataWatchSource) error {
	if v.Type != MetadataWatchSourceType || v.WatchName == "" ||
		v.SourceRef == "" || v.NodeID <= 0 || v.Size < 0 {
		return errors.New("invalid watched source record")
	}
	if err := corestore.ValidateUTF8Field("watched source name", v.WatchName); err != nil {
		return err
	}
	if err := corestore.ValidateUTF8Field("watched source reference", v.SourceRef); err != nil {
		return err
	}
	if v.SourceRef == "." || path.IsAbs(v.SourceRef) || v.SourceRef == ".." ||
		strings.HasPrefix(v.SourceRef, "../") || path.Clean(v.SourceRef) != v.SourceRef {
		return fmt.Errorf("invalid watched source reference %q", v.SourceRef)
	}
	if _, err := packstore.ParseHash(v.BlobHash); err != nil {
		return fmt.Errorf("invalid watched source blob hash: %w", err)
	}
	return nil
}

func validateProvenanceTime(value string) error {
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return fmt.Errorf("%w: %w", corestore.ErrInvalidProvenanceTime, err)
	}
	if value != parsed.UTC().Format(time.RFC3339Nano) {
		return fmt.Errorf("%w: timestamp is not canonical UTC RFC3339Nano", corestore.ErrInvalidProvenanceTime)
	}
	return nil
}
