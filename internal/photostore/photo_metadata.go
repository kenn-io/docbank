package photostore

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/vaultrecord"
	"slices"
	"time"

	"go.kenn.io/kit/packstore"
)

type metadataPhotoAsset struct {
	Type                  string  `json:"type"`
	AssetID               string  `json:"asset_id" db:"asset_id"`
	Kind                  string  `json:"kind" db:"kind"`
	Revision              int64   `json:"revision" db:"revision"`
	HiddenAt              *string `json:"hidden_at,omitempty" db:"hidden_at"`
	ExcludedAt            *string `json:"excluded_at" db:"excluded_at"`
	DisplayFileID         *string `json:"display_file_id" db:"display_file_id"`
	DisplayOverrideFileID *string `json:"display_override_file_id" db:"display_override_file_id"`
	CreatedAt             string  `json:"created_at" db:"created_at"`
	UpdatedAt             string  `json:"updated_at" db:"updated_at"`
	RepresentativeRank    *int64  `json:"representative_rank,omitempty" db:"representative_rank"`
}

type metadataPhotoAssetBeforeHidden struct {
	Type                  string  `json:"type"`
	AssetID               string  `json:"asset_id" db:"asset_id"`
	Kind                  string  `json:"kind" db:"kind"`
	Revision              int64   `json:"revision" db:"revision"`
	ExcludedAt            *string `json:"excluded_at" db:"excluded_at"`
	DisplayFileID         *string `json:"display_file_id" db:"display_file_id"`
	DisplayOverrideFileID *string `json:"display_override_file_id" db:"display_override_file_id"`
	CreatedAt             string  `json:"created_at" db:"created_at"`
	UpdatedAt             string  `json:"updated_at" db:"updated_at"`
}

type MetadataPhotoFile struct {
	SourceProvenanceIdentity *string                         `json:"source_provenance_identity,omitempty" db:"source_provenance_identity"`
	FlagOwner                string                          `json:"flag_owner" db:"flag_owner"`
	Confirmed                vaultrecord.PhotoAuthoredFields `json:"confirmed_fields" db:"confirmed_fields"`
	Revision                 int64                           `json:"revision" db:"revision"`
	Rating                   int                             `json:"rating" db:"rating"`
	Flag                     string                          `json:"flag" db:"flag"`
	Label                    string                          `json:"label" db:"label"`
	Caption                  string                          `json:"caption" db:"caption"`
	Creator                  string                          `json:"creator" db:"creator"`
	Copyright                string                          `json:"copyright" db:"copyright"`
	Rotation                 int                             `json:"rotation" db:"rotation"`

	Type        string  `json:"type"`
	FileID      string  `json:"file_id" db:"file_id"`
	AssetID     *string `json:"asset_id" db:"asset_id"`
	NodeID      int64   `json:"node_id" db:"node_id"`
	Role        string  `json:"role" db:"role"`
	SidecarOfID *string `json:"sidecar_of_file_id" db:"sidecar_of_file_id"`
	CreatedAt   string  `json:"created_at" db:"created_at"`
}

type MetadataPhotoFileBeforeAuthored struct {
	Type        string  `json:"type"`
	FileID      string  `json:"file_id" db:"file_id"`
	AssetID     string  `json:"asset_id" db:"asset_id"`
	NodeID      int64   `json:"node_id" db:"node_id"`
	Role        string  `json:"role" db:"role"`
	SidecarOfID *string `json:"sidecar_of_file_id" db:"sidecar_of_file_id"`
	CreatedAt   string  `json:"created_at" db:"created_at"`
}

func (v MetadataPhotoFileBeforeAuthored) current() MetadataPhotoFile {
	return MetadataPhotoFile{Type: v.Type, FileID: v.FileID, AssetID: new(v.AssetID), NodeID: v.NodeID, Role: v.Role, SidecarOfID: v.SidecarOfID, CreatedAt: v.CreatedAt, Revision: 1}
}

var photoFileBeforeAuthoredMetadata = corestore.NewMetadataTable(corestore.MetadataTable[MetadataPhotoFileBeforeAuthored]{Record: MetadataPhotoFileBeforeAuthored{Type: MetadataPhotoFileType}, Table: "photo_files", Suffix: "ORDER BY file_id", Validate: func(v MetadataPhotoFileBeforeAuthored) error { return validatePhotoFileMetadataRecord(v.current()) }, CheckExport: true})

func NormalizePhotoFileMetadata(raw jsontext.Value) (jsontext.Value, error) {
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	for _, name := range []string{"revision", "rating", "flag", "label", "caption", "creator", "copyright", "rotation"} {
		if _, exists := fields[name]; exists {
			return raw, nil
		}
	}
	required, nullable := photoFileBeforeAuthoredMetadata.Fields()
	if err := processingstore.RequireMetadataFields(raw, required, nullable); err != nil {
		return nil, err
	}
	var old MetadataPhotoFileBeforeAuthored
	if err := json.Unmarshal(raw, &old, json.RejectUnknownMembers(true)); err != nil {
		return nil, err
	}
	return json.Marshal(old.current(), json.Deterministic(true))
}

// A missing burst gap restores as NULL, the 2-second default.
type metadataPhotoSettings struct {
	BackupIntervalSeconds       *int64  `json:"backup_interval_seconds,omitempty" db:"backup_interval_seconds"`
	BackupKeepLast              *int    `json:"backup_keep_last,omitempty" db:"backup_keep_last"`
	HiddenUnlockLifetimeSeconds *int64  `json:"hidden_unlock_lifetime_seconds,omitempty" db:"hidden_unlock_lifetime_seconds"`
	Type                        string  `json:"type"`
	Preference                  *string `json:"preference" db:"preference"`
	Revision                    int64   `json:"revision" db:"revision"`
	UpdatedAt                   string  `json:"updated_at" db:"updated_at"`
	BurstGapSeconds             *int    `json:"burst_gap_seconds,omitempty" db:"burst_gap_seconds"`
	RepresentativeSequence      *int64  `json:"representative_sequence" db:"representative_sequence"`
	Singleton                   int     `json:"-" db:"singleton"`
}

// Released settings tables predate the burst gap column.
type metadataPhotoSettingsBeforeBurst struct {
	Type       string  `json:"type"`
	Preference *string `json:"preference" db:"preference"`
	Revision   int64   `json:"revision" db:"revision"`
	UpdatedAt  string  `json:"updated_at" db:"updated_at"`
	// Released tables have no choices; their current-format export starts at 0.
	RepresentativeSequence int64 `json:"representative_sequence"`
	Singleton              int   `json:"-" db:"singleton"`
}

var photoSettingsBeforeBurstMetadata = corestore.NewMetadataTable(corestore.MetadataTable[metadataPhotoSettingsBeforeBurst]{
	Record: metadataPhotoSettingsBeforeBurst{Type: MetadataPhotoSettingsType, Singleton: 1}, Table: "photo_library_settings",
	Suffix: "WHERE singleton=1", Validate: func(v metadataPhotoSettingsBeforeBurst) error {
		return validatePhotoSettingsMetadataRecord(metadataPhotoSettings{Type: v.Type, Preference: v.Preference, Revision: v.Revision, UpdatedAt: v.UpdatedAt, Singleton: v.Singleton})
	}, CheckExport: true,
})

// Settings tables before the backup and hidden-lifetime columns (schema 42).
type metadataPhotoSettingsBeforeOverrides struct {
	Type                   string  `json:"type"`
	Preference             *string `json:"preference" db:"preference"`
	Revision               int64   `json:"revision" db:"revision"`
	UpdatedAt              string  `json:"updated_at" db:"updated_at"`
	BurstGapSeconds        *int    `json:"burst_gap_seconds,omitempty" db:"burst_gap_seconds"`
	RepresentativeSequence *int64  `json:"representative_sequence" db:"representative_sequence"`
	Singleton              int     `json:"-" db:"singleton"`
}

var photoSettingsBeforeOverridesMetadata = corestore.NewMetadataTable(corestore.MetadataTable[metadataPhotoSettingsBeforeOverrides]{
	Record: metadataPhotoSettingsBeforeOverrides{Type: MetadataPhotoSettingsType, Singleton: 1}, Table: "photo_library_settings",
	Suffix: "WHERE singleton=1", Validate: func(v metadataPhotoSettingsBeforeOverrides) error {
		return validatePhotoSettingsMetadataRecord(metadataPhotoSettings{Type: v.Type, Preference: v.Preference, Revision: v.Revision, UpdatedAt: v.UpdatedAt, BurstGapSeconds: v.BurstGapSeconds, RepresentativeSequence: v.RepresentativeSequence, Singleton: v.Singleton})
	}, CheckExport: true,
})

type metadataPhotoSet struct {
	Type         string  `json:"type"`
	ID           string  `json:"set_id" db:"set_id"`
	Name         string  `json:"name" db:"name"`
	Starred      bool    `json:"starred" db:"starred"`
	Revision     int64   `json:"revision" db:"revision"`
	CoverAssetID *string `json:"cover_asset_id" db:"cover_asset_id"`
	CreatedAt    string  `json:"created_at" db:"created_at"`
	UpdatedAt    string  `json:"updated_at" db:"updated_at"`
	DeletedAt    *string `json:"deleted_at" db:"deleted_at"`
}

type metadataPhotoSetMember struct {
	Type    string `json:"type"`
	SetID   string `json:"set_id" db:"set_id"`
	AssetID string `json:"asset_id" db:"asset_id"`
	AddedAt string `json:"added_at" db:"added_at"`
}

type MetadataPhotoReceipt struct {
	Type           string  `json:"type"`
	ReceiptID      string  `json:"receipt_id" db:"receipt_id"`
	Operation      string  `json:"operation" db:"operation"`
	AssetID        *string `json:"asset_id" db:"asset_id"`
	SettingsKey    *string `json:"settings_key" db:"settings_key"`
	SetID          *string `json:"set_id,omitempty" db:"set_id"`
	BeforeRevision int64   `json:"before_revision" db:"before_revision"`
	AfterRevision  int64   `json:"after_revision" db:"after_revision"`
	BeforeJSON     string  `json:"before_json" db:"before_json"`
	AfterJSON      string  `json:"after_json" db:"after_json"`
	CreatedAt      string  `json:"created_at" db:"created_at"`
}

// metadataPhotoReceiptV28 reads v0.15.0 receipts, which predate photo sets.
// Its JSON matches a current receipt whose set_id is absent.
type metadataPhotoReceiptV28 struct {
	Type           string  `json:"type"`
	ReceiptID      string  `json:"receipt_id" db:"receipt_id"`
	Operation      string  `json:"operation" db:"operation"`
	AssetID        *string `json:"asset_id" db:"asset_id"`
	SettingsKey    *string `json:"settings_key" db:"settings_key"`
	BeforeRevision int64   `json:"before_revision" db:"before_revision"`
	AfterRevision  int64   `json:"after_revision" db:"after_revision"`
	BeforeJSON     string  `json:"before_json" db:"before_json"`
	AfterJSON      string  `json:"after_json" db:"after_json"`
	CreatedAt      string  `json:"created_at" db:"created_at"`
}

var (
	photoAssetMetadata = corestore.NewMetadataTable(corestore.MetadataTable[metadataPhotoAsset]{
		Record: metadataPhotoAsset{Type: metadataPhotoAssetType}, Table: "photo_assets", Suffix: "ORDER BY asset_id",
		Validate: validatePhotoAssetMetadataRecord, CheckExport: true})
	photoFileMetadata = corestore.NewMetadataTable(corestore.MetadataTable[MetadataPhotoFile]{
		Record: MetadataPhotoFile{Type: MetadataPhotoFileType}, Table: "photo_files", Suffix: "ORDER BY file_id",
		Validate: validatePhotoFileMetadataRecord, CheckExport: true})
	photoSettingsMetadata = corestore.NewMetadataTable(corestore.MetadataTable[metadataPhotoSettings]{
		Record: metadataPhotoSettings{Type: MetadataPhotoSettingsType, Singleton: 1}, Table: "photo_library_settings",
		Suffix: "WHERE singleton=1", Validate: validatePhotoSettingsMetadataRecord, CheckExport: true})
)

// ImportPhotoSettingsWithoutSequence defaults an absent sequence while preserving
// explicit null and numeric values through the current typed codec.
func ImportPhotoSettingsWithoutSequence(ctx context.Context, tx *sql.Tx, raw jsontext.Value, postgres bool) error {
	required, nullable := photoSettingsMetadata.Fields()
	required = slices.DeleteFunc(slices.Clone(required), func(field string) bool { return field == "representative_sequence" })
	if err := processingstore.RequireMetadataFields(raw, required, nullable); err != nil {
		return err
	}
	codec := *photoSettingsMetadata
	codec.Record.RepresentativeSequence = new(int64(0))
	return codec.ImportRecord(ctx, tx, raw, postgres)
}

// PhotoMetadataTables exports the photo records in dependency order.
var PhotoMetadataTables = []corestore.MetadataRecordCodec{
	photoAssetMetadata, photoFileMetadata, photoSettingsMetadata,
	corestore.NewMetadataTable(corestore.MetadataTable[metadataPhotoSet]{Record: metadataPhotoSet{Type: "photo_set"}, Table: "photo_sets", Suffix: "ORDER BY set_id", Validate: validatePhotoSetRecord, CheckExport: true}),
	corestore.NewMetadataTable(corestore.MetadataTable[metadataPhotoSetMember]{Record: metadataPhotoSetMember{Type: "photo_set_member"}, Table: "photo_set_members", Suffix: "ORDER BY set_id,added_at,asset_id", Validate: validatePhotoSetMemberRecord, CheckExport: true}),
	corestore.NewMetadataTable(corestore.MetadataTable[MetadataPhotoReceipt]{Record: MetadataPhotoReceipt{Type: metadataPhotoReceiptType},
		Table: "photo_change_receipts", Suffix: "ORDER BY receipt_id", Validate: validatePhotoReceiptMetadataRecord,
		CheckExport: true, Insert: importPhotoReceipt}),
}

// photoMetadataTablesV28 exports the photo records of v0.15.0, which predate
// photo sets.
var photoMetadataTablesV28 = []corestore.MetadataRecordCodec{
	photoAssetMetadata, photoFileBeforeAuthoredMetadata, photoSettingsMetadata,
	corestore.NewMetadataTable(corestore.MetadataTable[metadataPhotoReceiptV28]{Record: metadataPhotoReceiptV28{Type: metadataPhotoReceiptType},
		Table: "photo_change_receipts", Suffix: "ORDER BY receipt_id", Validate: func(v metadataPhotoReceiptV28) error {
			return validatePhotoReceiptMetadataRecord(MetadataPhotoReceipt{
				Type: v.Type, ReceiptID: v.ReceiptID, Operation: v.Operation, AssetID: v.AssetID,
				SettingsKey: v.SettingsKey, BeforeRevision: v.BeforeRevision, AfterRevision: v.AfterRevision,
				BeforeJSON: v.BeforeJSON, AfterJSON: v.AfterJSON, CreatedAt: v.CreatedAt,
			})
		}, CheckExport: true}),
}

// photoSetsStorageSchemaVersion is the first schema with photo sets (v0.15.1).
const photoSetsStorageSchemaVersion = 29

const photoHiddenStorageSchemaVersion = 30

// photoSidecarDateStorageSchemaVersion is the first schema with dates from
// Takeout .json files.
const photoSidecarDateStorageSchemaVersion = 55

type metadataPhotoSidecarDate struct {
	Type        string `json:"type"`
	BlobSHA256  string `json:"blob_sha256" db:"blob_sha256"`
	CaptureTime string `json:"capture_time" db:"capture_time"`
}

// PhotoSidecarDateMetadata: A backup holds only the bytes a content version still names.
var PhotoSidecarDateMetadata = corestore.NewMetadataTable(corestore.MetadataTable[metadataPhotoSidecarDate]{Record: metadataPhotoSidecarDate{Type: "photo_sidecar_date"}, Table: "photo_sidecar_dates",
	Suffix:   "WHERE EXISTS (SELECT 1 FROM content_versions v WHERE v.blob_hash=photo_sidecar_dates.blob_sha256) ORDER BY blob_sha256",
	Validate: validatePhotoSidecarDateRecord, CheckExport: true})

func validatePhotoSidecarDateRecord(v metadataPhotoSidecarDate) error {
	if _, err := packstore.ParseHash(v.BlobSHA256); err != nil {
		return fmt.Errorf("invalid photo sidecar date hash: %w", err)
	}
	if _, err := time.Parse(time.RFC3339, v.CaptureTime); err != nil {
		return fmt.Errorf("invalid photo sidecar capture time: %w", err)
	}
	return nil
}

func validatePhotoAssetMetadataRecord(v metadataPhotoAsset) error {
	if v.Type != metadataPhotoAssetType || corestore.ValidateUUIDv4(v.AssetID) != nil || !photoKindValid(v.Kind) || v.Revision < 1 || v.RepresentativeRank != nil && *v.RepresentativeRank < 1 {
		return errors.New("invalid photo asset metadata")
	}
	if v.HiddenAt != nil {
		if err := corestore.CheckMetadataTime("photo asset hidden_at", *v.HiddenAt); err != nil {
			return err
		}
	}
	if v.ExcludedAt != nil {
		if err := corestore.CheckMetadataTime("photo asset excluded_at", *v.ExcludedAt); err != nil {
			return err
		}
	}
	if err := corestore.CheckMetadataTime("photo asset created_at", v.CreatedAt); err != nil {
		return err
	}
	return corestore.CheckMetadataTime("photo asset updated_at", v.UpdatedAt)
}

func validatePhotoFileMetadataRecord(v MetadataPhotoFile) error {
	if v.SourceProvenanceIdentity != nil && processingstore.ValidateCatalogSHA256(*v.SourceProvenanceIdentity, "photo source provenance identity") != nil {
		return errors.New("invalid photo source provenance identity")
	}
	if v.Type != MetadataPhotoFileType || corestore.ValidateUUIDv4(v.FileID) != nil || v.AssetID != nil && corestore.ValidateUUIDv4(*v.AssetID) != nil || v.NodeID < 1 || !PhotoRoleValid(v.Role) {
		return errors.New("invalid photo file metadata")
	}
	if v.AssetID == nil && v.SidecarOfID != nil {
		return errors.New("detached photo file has a sidecar pointer")
	}
	if v.AssetID != nil && v.Role == PhotoRoleSidecar && v.SidecarOfID == nil {
		return errors.New("invalid photo sidecar pointer")
	}
	if v.SidecarOfID != nil && corestore.ValidateUUIDv4(*v.SidecarOfID) != nil {
		return errors.New("invalid photo sidecar pointer")
	}
	if v.Revision < 1 {
		return errors.New("invalid photo file revision")
	}
	values := vaultrecord.PhotoAuthored{FlagOwner: v.FlagOwner, Confirmed: v.Confirmed, Rating: v.Rating, Flag: v.Flag, Label: v.Label, Caption: v.Caption, Creator: v.Creator, Copyright: v.Copyright, Rotation: v.Rotation}
	if err := vaultrecord.ValidatePhotoAuthored(values); err != nil {
		return err
	}
	// Every decision advances the revision, so a file still at revision 1 holds none.
	if v.Revision == 1 && values != (vaultrecord.PhotoAuthored{}) {
		return errors.New("photo file at revision 1 has authored decisions")
	}
	return corestore.CheckMetadataTime("photo file created_at", v.CreatedAt)
}

func validatePhotoSettingsMetadataRecord(v metadataPhotoSettings) error {
	if v.RepresentativeSequence != nil && *v.RepresentativeSequence < 0 {
		return errors.New("invalid photo representative sequence")
	}
	if v.Type != MetadataPhotoSettingsType || v.Revision < 1 || ValidatePhotoSettings(PhotoSettings{Preference: v.Preference, BackupIntervalSeconds: v.BackupIntervalSeconds, BackupKeepLast: v.BackupKeepLast, HiddenUnlockLifetimeSeconds: v.HiddenUnlockLifetimeSeconds}) != nil || v.BurstGapSeconds != nil && (*v.BurstGapSeconds < 1 || *v.BurstGapSeconds > 30) {
		return errors.New("invalid photo settings metadata")
	}
	if v.UpdatedAt != "" {
		return corestore.CheckMetadataTime("photo settings updated_at", v.UpdatedAt)
	}
	return nil
}

func validatePhotoReceiptMetadataRecord(v MetadataPhotoReceipt) error {
	limit := corestore.MaxBatchTagReceiptJSONBytes
	if slices.Contains([]string{"authored", "authored_undo", "authored_sidecar"}, v.Operation) {
		limit = maxPhotoAuthoredReceiptJSONBytes
	}
	if v.Type != metadataPhotoReceiptType || corestore.ValidateUUIDv4(v.ReceiptID) != nil || v.BeforeRevision < 0 || v.AfterRevision < 0 || len(v.BeforeJSON)+len(v.AfterJSON) > limit {
		return errors.New("invalid photo receipt metadata")
	}
	if v.Operation == "xmp_sync" {
		if v.AssetID == nil || corestore.ValidateUUIDv4(*v.AssetID) != nil || v.SettingsKey != nil || v.SetID != nil || v.BeforeRevision != 0 || v.AfterRevision != 1 || v.BeforeJSON != "null" {
			return errors.New("invalid XMP receipt identity")
		}
		_, err := DecodePhotoXMPReceipt([]byte(v.AfterJSON))
		if err != nil {
			return err
		}
		return corestore.CheckMetadataTime("photo receipt created_at", v.CreatedAt)
	}
	if v.Operation == "checkout_commit" {
		return validateCheckoutCommitReceipt(v)
	}
	if v.Operation == "face_decision" {
		if v.AssetID == nil || corestore.ValidateUUIDv4(*v.AssetID) != nil || v.SettingsKey != nil || v.SetID != nil || v.BeforeRevision != 0 || v.AfterRevision != 1 {
			return processingstore.ErrInvalidPhotoFace
		}
		_, err := DecodeFaceDecisionReceipt([]byte(v.BeforeJSON), []byte(v.AfterJSON), v.ReceiptID)
		if err != nil {
			return err
		}
		return corestore.CheckMetadataTime("photo receipt created_at", v.CreatedAt)
	}
	if slices.Contains([]string{"authored", "authored_undo", "authored_sidecar"}, v.Operation) {
		if v.AssetID != nil || v.SettingsKey != nil || v.SetID != nil || v.BeforeRevision != 0 || v.AfterRevision != 1 {
			return errors.New("invalid authored receipt identity")
		}
		r, err := DecodePhotoAuthoredReceipt([]byte(v.BeforeJSON), []byte(v.AfterJSON), v.ReceiptID)
		if err != nil {
			return err
		}
		if (v.Operation == "authored_undo") != (r.UndoOf != "") || (v.Operation == "authored_sidecar") != (r.Sidecar != nil) {
			return errors.New("authored receipt provenance differs from operation")
		}
		return corestore.CheckMetadataTime("photo receipt created_at", v.CreatedAt)
	}
	if len(v.BeforeJSON) > MaxPhotoReceiptBytes || len(v.AfterJSON) > MaxPhotoReceiptBytes {
		return errors.New("photo graph receipt too large")
	}
	switch v.Operation {
	case "set_create", "set_duplicate", "set_update", "set_add", "set_remove", "set_delete":
		if v.SetID == nil || corestore.ValidateUUIDv4(*v.SetID) != nil || v.AssetID != nil || v.SettingsKey != nil {
			return errors.New("invalid photo set receipt identity")
		}
	case "create", "promote", "attach", "detach", "hide", "unhide", "exclude", "display", "purge", "settings_recompute", "import", "trash", "restore":
		if v.AssetID == nil || v.SettingsKey != nil || v.SetID != nil {
			return errors.New("invalid photo receipt asset/settings identity")
		}
	case "settings":
		if v.AssetID != nil || v.SetID != nil || v.SettingsKey == nil || *v.SettingsKey != "library" {
			return errors.New("invalid photo settings receipt identity")
		}
	default:
		return fmt.Errorf("invalid photo receipt operation %q", v.Operation)
	}
	if v.AfterRevision != v.BeforeRevision+1 || (v.Operation == "create" || v.Operation == "set_create" || v.Operation == "set_duplicate") && v.BeforeRevision != 0 ||
		v.Operation != "create" && v.Operation != "promote" && v.Operation != "set_create" && v.Operation != "set_duplicate" && v.BeforeRevision < 1 {
		return errors.New("invalid photo receipt revision transition")
	}
	if v.AssetID != nil && corestore.ValidateUUIDv4(*v.AssetID) != nil {
		return errors.New("invalid photo receipt asset")
	}
	if !jsontext.Value(v.BeforeJSON).IsValid() || !jsontext.Value(v.AfterJSON).IsValid() {
		return errors.New("invalid photo receipt JSON")
	}
	return corestore.CheckMetadataTime("photo receipt created_at", v.CreatedAt)
}

func ValidatePhotoMetadataState(ctx context.Context, tx corestore.MetadataQuerier, version int, postgres bool) error {
	j := corestore.MetadataJSONDialect{Postgres: postgres}
	if err := validatePhotoGraph(ctx, tx, version); err != nil {
		return err
	}
	if version >= photoCheckoutsStorageSchemaVersion {
		var invalid int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM photo_files f LEFT JOIN provenance p ON p.identity=f.source_provenance_identity LEFT JOIN ingests i ON i.id=p.ingest_id
 WHERE f.source_provenance_identity IS NOT NULL AND (p.identity IS NULL OR p.node_id<>f.node_id OR `+(corestore.ProvenanceSQLDialect{Postgres: postgres}).Embedded("i.source_kind")+`)`).Scan(&invalid); err != nil {
			return err
		}
		if invalid != 0 {
			return errors.New("invalid photo source provenance reference")
		}
	}
	var orphans int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM photo_change_receipts r
		LEFT JOIN photo_assets a ON a.asset_id=r.asset_id
		WHERE (r.asset_id IS NOT NULL AND a.asset_id IS NULL)
		   OR (r.settings_key IS NOT NULL AND NOT EXISTS (SELECT 1 FROM photo_library_settings))`).Scan(&orphans); err != nil {
		return fmt.Errorf("checking photo receipt references: %w", err)
	}
	if orphans > 0 {
		return fmt.Errorf("%w: %d photo receipts reference missing assets or settings", vaultrecord.ErrInvalidPhotoAsset, orphans)
	}
	if version >= photoSetsStorageSchemaVersion {
		if err := validatePhotoSetGraph(ctx, tx); err != nil {
			return err
		}
	}
	for _, table := range PhotoMetadataTablesForSchema(version) {
		if err := table.ValidateRows(ctx, tx); err != nil {
			return fmt.Errorf("validating photo metadata: %w", err)
		}
	}
	if version >= photoCheckoutsStorageSchemaVersion {
		if err := validatePhotoCheckoutReferences(ctx, tx); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM photo_change_receipts r
 LEFT JOIN photo_checkouts c ON c.checkout_id=`+j.Text(j.ReceiptColumn("r"), "checkout_id")+`
 LEFT JOIN photo_checkout_entries e ON e.checkout_id=c.checkout_id AND e.file_id=`+j.Text(j.ReceiptColumn("r"), "file_id")+` AND e.asset_id=r.asset_id
 WHERE r.operation='checkout_commit' AND (c.checkout_id IS NULL OR e.file_id IS NULL)`).Scan(&orphans); err != nil {
			return fmt.Errorf("checking checkout commit receipt references: %w", err)
		}
		if orphans > 0 {
			return fmt.Errorf("%w: %d checkout commit receipts reference missing checkouts or entries", ErrInvalidPhotoCheckout, orphans)
		}
	}
	if version >= vaultrecord.PhotoAuthoredStorageSchemaVersion {
		if err := validatePhotoAuthoredReferences(ctx, tx, postgres); err != nil {
			return err
		}
	}
	if version >= vaultrecord.PhotoBurstStorageSchemaVersion {
		var behind bool
		if err := tx.QueryRowContext(ctx, `SELECT
 COALESCE((SELECT representative_sequence FROM photo_library_settings WHERE singleton=1),0) < COALESCE(MAX(rank),0)
 FROM (
 SELECT representative_rank AS rank FROM photo_assets
 UNION ALL
 SELECT `+j.Maximum()+`(COALESCE(`+j.Number("entry.value", "before")+`,0),COALESCE(`+j.Number("entry.value", "after")+`,0))
 FROM photo_change_receipts r, `+j.ReceiptArray("representatives")+` entry
 WHERE r.operation IN ('authored','authored_undo')
 )`).Scan(&behind); err != nil {
			return fmt.Errorf("checking photo representative sequence: %w", err)
		}
		if behind {
			return errors.New("photo representative sequence is below retained ranks")
		}
	}
	return nil
}

func validatePhotoAuthoredReferences(ctx context.Context, q corestore.MetadataQuerier, postgres bool) error {
	j := corestore.MetadataJSONDialect{Postgres: postgres}
	var invalid int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM photo_change_receipts r,
 `+j.ReceiptArray("after")+` entry
 LEFT JOIN photo_files f ON f.file_id=`+j.Text("entry.value", "file_id")+`
 WHERE r.operation IN ('authored','authored_undo','authored_sidecar')
 AND (f.file_id IS NULL OR f.node_id<>`+j.Number("entry.value", "node_id")+`)`).Scan(&invalid)
	if err != nil {
		return fmt.Errorf("checking authored receipt references: %w", err)
	}
	if invalid != 0 {
		return errors.New("authored receipts reference missing or different file nodes")
	}
	err = q.QueryRowContext(ctx, `SELECT COUNT(*) FROM photo_change_receipts r,
 `+j.ReceiptArray("representatives")+` entry
 LEFT JOIN photo_assets a ON a.asset_id=`+j.Text("entry.value", "asset_id")+`
 WHERE r.operation IN ('authored','authored_undo') AND a.asset_id IS NULL`).Scan(&invalid)
	if err != nil {
		return err
	}
	if invalid != 0 {
		return errors.New("representative receipts reference missing photo assets")
	}

	err = q.QueryRowContext(ctx, `SELECT COUNT(*) FROM photo_change_receipts r
 LEFT JOIN photo_files sidecar ON sidecar.file_id=`+j.Text(j.ReceiptColumn("r"), "sidecar.file_id")+`
 LEFT JOIN content_versions version ON version.version_id=`+j.Text(j.ReceiptColumn("r"), "sidecar.version_id")+`
 WHERE r.operation='authored_sidecar' AND
 (sidecar.file_id IS NULL OR sidecar.node_id<>`+j.Number(j.ReceiptColumn("r"), "sidecar.node_id")+`
 OR (version.version_id IS NOT NULL AND version.node_id<>`+j.Number(j.ReceiptColumn("r"), "sidecar.node_id")+`))`).Scan(&invalid)
	if err != nil {
		return err
	}
	if invalid != 0 {
		return errors.New("authored receipt sidecar provenance references missing or different nodes")
	}
	err = q.QueryRowContext(ctx, `SELECT COUNT(*) FROM photo_change_receipts r
 LEFT JOIN photo_change_receipts original ON original.receipt_id=`+j.Text(j.ReceiptColumn("r"), "undo_of")+`
 WHERE r.operation='authored_undo' AND (original.receipt_id IS NULL OR original.receipt_id=r.receipt_id OR original.operation NOT IN ('authored','authored_undo','authored_sidecar'))`).Scan(&invalid)
	if err != nil {
		return err
	}
	if invalid != 0 {
		return errors.New("authored undo references an invalid receipt")
	}
	// XMP receipts name their original's node and sidecar's, and number each
	// original's outcomes once. A live settled boundary must exist; Outside
	// snapshots retain their semantics after their bytes have been pruned.
	if err := q.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM photo_change_receipts r
 LEFT JOIN photo_files f ON f.file_id=`+j.Text(j.ReceiptColumn("r"), "file_id")+`
 LEFT JOIN photo_files sf ON sf.file_id=`+j.Text(j.ReceiptColumn("r"), "sync.sidecar.file_id")+`
 LEFT JOIN content_versions settled ON settled.version_id=`+j.Text(j.ReceiptColumn("r"), "sync.settled.version_id")+`
 WHERE r.operation='xmp_sync' AND (f.file_id IS NULL OR f.node_id<>`+j.Number(j.ReceiptColumn("r"), "node_id")+`
 OR `+j.Kind(j.ReceiptColumn("r"), "sync")+` IS NOT NULL AND sf.file_id IS NOT NULL AND sf.node_id<>`+j.Number(j.ReceiptColumn("r"), "sync.sidecar.node_id")+`
 OR sf.sidecar_of_file_id=f.file_id AND settled.version_id IS NULL
 OR settled.node_id<>`+j.Number(j.ReceiptColumn("r"), "sync.sidecar.node_id")+`
 OR EXISTS(SELECT 1 FROM `+j.ReceiptArray("sync.outside")+` o JOIN content_versions outside ON outside.version_id=`+j.Text("o.value", "version_id")+`
 WHERE outside.node_id<>`+j.Number(j.ReceiptColumn("r"), "sync.sidecar.node_id")+`)))`).Scan(&invalid); err != nil {
		return fmt.Errorf("checking XMP receipt references: %w", err)
	}
	if invalid != 0 {
		return errors.New("XMP receipts reference missing or different nodes")
	}
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT 1 FROM photo_change_receipts WHERE operation='xmp_sync'
 GROUP BY `+j.Text(j.ReceiptColumn(""), "file_id")+` HAVING count(*)>1)`).Scan(&invalid); err != nil {
		return fmt.Errorf("checking XMP receipt sequence: %w", err)
	}
	if invalid != 0 {
		return errors.New("multiple XMP receipts for one original")
	}
	return nil
}

func validatePhotoSetRecord(v metadataPhotoSet) error {
	if v.Type != "photo_set" || corestore.ValidateUUIDv4(v.ID) != nil || !validPhotoSetName(v.Name) || v.Revision < 1 {
		return errors.New("invalid photo set metadata")
	}
	if v.CoverAssetID != nil && corestore.ValidateUUIDv4(*v.CoverAssetID) != nil {
		return errors.New("invalid photo set cover")
	}
	if v.DeletedAt != nil {
		if err := corestore.CheckMetadataTime("photo set deleted_at", *v.DeletedAt); err != nil {
			return err
		}
	}
	if err := corestore.CheckMetadataTime("photo set created_at", v.CreatedAt); err != nil {
		return err
	}
	return corestore.CheckMetadataTime("photo set updated_at", v.UpdatedAt)
}

func validatePhotoSetMemberRecord(v metadataPhotoSetMember) error {
	if v.Type != "photo_set_member" || corestore.ValidateUUIDv4(v.SetID) != nil || corestore.ValidateUUIDv4(v.AssetID) != nil {
		return errors.New("invalid photo set member")
	}
	return corestore.CheckMetadataTime("photo set member added_at", v.AddedAt)
}

func validatePhotoSetGraph(ctx context.Context, q corestore.MetadataQuerier) error {
	var invalid int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM photo_sets s WHERE
 (s.deleted_at IS NOT NULL AND (s.cover_asset_id IS NOT NULL OR EXISTS(SELECT 1 FROM photo_set_members m WHERE m.set_id=s.set_id)))
 OR (s.cover_asset_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM photo_set_members m WHERE m.set_id=s.set_id AND m.asset_id=s.cover_asset_id))`).Scan(&invalid)
	if err != nil {
		return err
	}
	if invalid > 0 {
		return errors.New("invalid photo set membership or cover")
	}
	return nil
}

func PhotoMetadataTablesForSchema(version int) []corestore.MetadataRecordCodec {
	tables := PhotoMetadataTables
	if version < photoSetsStorageSchemaVersion {
		tables = photoMetadataTablesV28
	}
	tables = append([]corestore.MetadataRecordCodec(nil), tables...)
	for i, table := range tables {
		if version < vaultrecord.PhotoBurstStorageSchemaVersion && table.Kind() == MetadataPhotoSettingsType {
			tables[i] = photoSettingsBeforeBurstMetadata
		} else if version < corestore.PhotoSettingsOverridesStorageSchemaVersion && table.Kind() == MetadataPhotoSettingsType {
			tables[i] = photoSettingsBeforeOverridesMetadata
		}
		if version < vaultrecord.PhotoAuthoredStorageSchemaVersion && table.Kind() == MetadataPhotoFileType {
			tables[i] = photoFileBeforeAuthoredMetadata
		}
		if version < photoHiddenStorageSchemaVersion && table.Kind() == metadataPhotoAssetType {
			tables[i] = photoAssetMetadataBeforeHidden
		}
	}
	if version >= photoCheckoutsStorageSchemaVersion {
		tables = append(tables, PhotoCheckoutMetadataTables...)
	}
	if version >= corestore.PhotoSuggestionsStorageSchemaVersion {
		tables = append(tables, PhotoSuggestionMetadata)
	}
	if version >= photoSidecarDateStorageSchemaVersion {
		tables = append(tables, PhotoSidecarDateMetadata)
	}
	if version >= photoHiddenStorageSchemaVersion {
		return append(tables, PhotoHiddenMetadataTables...)
	}
	return tables
}

type metadataHiddenCredential struct {
	Type      string `json:"type"`
	Singleton int    `json:"-" db:"singleton"`
	Hash      string `json:"passcode_hash" db:"passcode_hash"`
}

type MetadataHiddenFailure struct {
	Type       string `json:"type"`
	ID         int64  `json:"failure_id" db:"failure_id"`
	OccurredAt string `json:"occurred_at" db:"occurred_at"`
}

type metadataHiddenLockout struct {
	Type        string `json:"type"`
	Singleton   int    `json:"-" db:"singleton"`
	LockedUntil string `json:"locked_until" db:"locked_until"`
}

var PhotoHiddenFailureMetadata = corestore.NewMetadataTable(corestore.MetadataTable[MetadataHiddenFailure]{Record: MetadataHiddenFailure{Type: "photo_hidden_failure"}, Table: "photo_hidden_failures", Suffix: "ORDER BY failure_id", Validate: func(v MetadataHiddenFailure) error {
	if v.ID < 1 {
		return errors.New("invalid hidden failure ID")
	}
	return corestore.CheckMetadataTime("hidden failure occurred_at", v.OccurredAt)
}, CheckExport: true})

var PhotoHiddenMetadataTables = []corestore.MetadataRecordCodec{
	corestore.NewMetadataTable(corestore.MetadataTable[metadataHiddenCredential]{Record: metadataHiddenCredential{Type: "photo_hidden_credential", Singleton: 1}, Table: "photo_hidden_credentials", Suffix: "WHERE singleton=1", Validate: func(v metadataHiddenCredential) error { _, _, err := HiddenHashParts(v.Hash); return err }, CheckExport: true}),
	PhotoHiddenFailureMetadata,
	corestore.NewMetadataTable(corestore.MetadataTable[metadataHiddenLockout]{Record: metadataHiddenLockout{Type: "photo_hidden_lockout", Singleton: 1}, Table: "photo_hidden_lockout", Suffix: "WHERE singleton=1", Validate: func(v metadataHiddenLockout) error {
		return corestore.CheckMetadataTime("hidden lockout locked_until", v.LockedUntil)
	}, CheckExport: true}),
}

var photoAssetMetadataBeforeHidden = corestore.NewMetadataTable(corestore.MetadataTable[metadataPhotoAssetBeforeHidden]{Record: metadataPhotoAssetBeforeHidden{Type: metadataPhotoAssetType}, Table: "photo_assets", Suffix: "ORDER BY asset_id", Validate: func(v metadataPhotoAssetBeforeHidden) error {
	return validatePhotoAssetMetadataRecord(metadataPhotoAsset{Type: v.Type, AssetID: v.AssetID, Kind: v.Kind, Revision: v.Revision, ExcludedAt: v.ExcludedAt, DisplayFileID: v.DisplayFileID, DisplayOverrideFileID: v.DisplayOverrideFileID, CreatedAt: v.CreatedAt, UpdatedAt: v.UpdatedAt})
}, CheckExport: true})

func importPhotoReceipt(ctx context.Context, tx *sql.Tx, v MetadataPhotoReceipt, postgres bool) error {
	if err := corestore.InsertMetadataRecord(ctx, tx, "photo_change_receipts", v, postgres); err != nil {
		return err
	}
	if postgres {
		version, err := PhotoReceiptFaceVersion(v.Operation, v.BeforeJSON)
		if err != nil {
			return err
		}
		query, err := PhotoReceiptQueryJSON(v.Operation, v.AfterJSON)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE photo_change_receipts SET face_version_id=$1,query_json=$2 WHERE receipt_id=$3`, NullableString(version), query, v.ReceiptID)
		return err
	}
	return nil
}

// PhotoReceiptFaceVersion: PostgreSQL JSON operators decode all strings in a receipt and reject NUL.
// Keep the structural lookup separate from the unmodified receipt evidence.
func PhotoReceiptFaceVersion(operation, before string) (string, error) {
	if operation != "face_decision" {
		return "", nil
	}
	var state PhotoFaceDecisionState
	if err := json.Unmarshal([]byte(before), &state); err != nil {
		return "", err
	}
	return state.VersionID, nil
}
