package photostore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/vaultrecord"
)

const (
	PhotoKindPhoto = "photo"
	PhotoKindVideo = "video"

	PhotoRoleRAW     = "raw"
	PhotoRoleImage   = "image"
	PhotoRoleVideo   = "video"
	PhotoRoleSidecar = "sidecar"

	PhotoDisplayAsset   = "asset"
	PhotoDisplayVault   = "vault"
	PhotoDisplayDefault = "default"
	PhotoDisplayNone    = "none"
	PhotoMaxFiles       = 256
)

// PhotoSourceKind is the extension-level classification used by grouped
// camera imports. MIME sniffing cannot identify most RAW files reliably.
type PhotoSourceKind string

const (
	PhotoSourceUnsupported PhotoSourceKind = "unsupported"
	PhotoSourceRAW         PhotoSourceKind = "raw"
	PhotoSourceImage       PhotoSourceKind = "image"
	PhotoSourceVideo       PhotoSourceKind = "video"
	PhotoSourceSidecar     PhotoSourceKind = "sidecar"
)

// PhotoSource describes the stable policy for one source filename.
type PhotoSource struct {
	Kind      PhotoSourceKind
	MediaType string
	Role      string
	AssetKind string
}

var photoSourceExtensions = map[string]PhotoSource{
	".arw":  {Kind: PhotoSourceRAW, MediaType: "image/x-sony-arw", Role: PhotoRoleRAW, AssetKind: PhotoKindPhoto},
	".raf":  {Kind: PhotoSourceRAW, MediaType: "image/x-fuji-raf", Role: PhotoRoleRAW, AssetKind: PhotoKindPhoto},
	".dng":  {Kind: PhotoSourceRAW, MediaType: "image/x-adobe-dng", Role: PhotoRoleRAW, AssetKind: PhotoKindPhoto},
	".cr2":  {Kind: PhotoSourceRAW, MediaType: "image/x-canon-cr2", Role: PhotoRoleRAW, AssetKind: PhotoKindPhoto},
	".nef":  {Kind: PhotoSourceRAW, MediaType: "image/x-nikon-nef", Role: PhotoRoleRAW, AssetKind: PhotoKindPhoto},
	".cr3":  {Kind: PhotoSourceRAW, MediaType: "image/x-canon-cr3", Role: PhotoRoleRAW, AssetKind: PhotoKindPhoto},
	".orf":  {Kind: PhotoSourceRAW, MediaType: "image/x-olympus-orf", Role: PhotoRoleRAW, AssetKind: PhotoKindPhoto},
	".rw2":  {Kind: PhotoSourceRAW, MediaType: "image/x-panasonic-rw2", Role: PhotoRoleRAW, AssetKind: PhotoKindPhoto},
	".jpg":  {Kind: PhotoSourceImage, MediaType: "image/jpeg", Role: PhotoRoleImage, AssetKind: PhotoKindPhoto},
	".jpeg": {Kind: PhotoSourceImage, MediaType: "image/jpeg", Role: PhotoRoleImage, AssetKind: PhotoKindPhoto},
	".png":  {Kind: PhotoSourceImage, MediaType: "image/png", Role: PhotoRoleImage, AssetKind: PhotoKindPhoto},
	".gif":  {Kind: PhotoSourceImage, MediaType: "image/gif", Role: PhotoRoleImage, AssetKind: PhotoKindPhoto},
	".webp": {Kind: PhotoSourceImage, MediaType: "image/webp", Role: PhotoRoleImage, AssetKind: PhotoKindPhoto},
	".heic": {Kind: PhotoSourceImage, MediaType: "image/heic", Role: PhotoRoleImage, AssetKind: PhotoKindPhoto},
	".mp4":  {Kind: PhotoSourceVideo, MediaType: "video/mp4", Role: PhotoRoleVideo, AssetKind: PhotoKindVideo},
	".mov":  {Kind: PhotoSourceVideo, MediaType: "video/quicktime", Role: PhotoRoleVideo, AssetKind: PhotoKindVideo},
	".m4v":  {Kind: PhotoSourceVideo, MediaType: "video/x-m4v", Role: PhotoRoleVideo, AssetKind: PhotoKindVideo},
	".avi":  {Kind: PhotoSourceVideo, MediaType: "video/x-msvideo", Role: PhotoRoleVideo, AssetKind: PhotoKindVideo},
	".mpg":  {Kind: PhotoSourceVideo, MediaType: "video/mpeg", Role: PhotoRoleVideo, AssetKind: PhotoKindVideo},
	".xmp":  {Kind: PhotoSourceSidecar, MediaType: "application/rdf+xml", Role: PhotoRoleSidecar, AssetKind: PhotoKindPhoto},
}

// PhotoSourceExtensions returns the sorted extensions accepted by photo imports.
// Browser policy generation reads this registry so both planners agree.
func PhotoSourceExtensions() []string {
	return slices.Sorted(maps.Keys(photoSourceExtensions))
}

// ClassifyPhotoSource classifies a source by its final extension. It returns
// unsupported for names that the grouped photo importer must leave alone.
func ClassifyPhotoSource(name string) PhotoSource {
	extension := strings.ToLower(filepath.Ext(name))
	source, ok := photoSourceExtensions[extension]
	if !ok {
		return PhotoSource{Kind: PhotoSourceUnsupported}
	}
	return source
}

// PhotoNodeFacts contains the identity and classification inputs used by the
// enrollment policy. It deliberately contains no copied bytes or hashes.
type PhotoNodeFacts struct {
	Node        corestore.Node
	MediaFamily string
	MediaType   string
	Qualifies   bool
	AssetKind   string
}

// PhotoFile is one role-bearing reference to an ordinary Docbank file node.
type PhotoFile struct {
	Trashed     bool `json:"-"`
	Previewable bool `json:"-"`
	flagOwner   string
	Confirmed   vaultrecord.PhotoAuthoredFields `json:"confirmed_fields"`
	Revision    int64                           `json:"revision"`
	Rating      int                             `json:"rating"`
	Flag        string                          `json:"flag"`
	Label       string                          `json:"label"`
	Caption     string                          `json:"caption"`
	Creator     string                          `json:"creator"`
	Copyright   string                          `json:"copyright"`
	Rotation    int                             `json:"rotation"`

	ID          string  `json:"id"`
	AssetID     string  `json:"asset_id"`
	NodeID      int64   `json:"node_id"`
	Role        string  `json:"role"`
	SidecarOfID *string `json:"sidecar_of_file_id,omitzero"`
	CreatedAt   string  `json:"created_at"`
}

// PhotoAsset is the store-owned photo grouping state. Files are bounded to
// keep inspection and receipts safe for daemon callers.
type PhotoAsset struct {
	Agreement             map[string]bool `json:"agreement"`
	ID                    string          `json:"id"`
	Kind                  string          `json:"kind"`
	Revision              int64           `json:"revision"`
	HiddenAt              *string         `json:"hidden_at,omitzero"`
	ExcludedAt            *string         `json:"excluded_at,omitzero"`
	DisplayFileID         *string         `json:"display_file_id,omitzero"`
	DisplayOverrideFileID *string         `json:"display_override_file_id,omitzero"`
	DisplaySource         string          `json:"display_source"`
	CreatedAt             string          `json:"created_at"`
	UpdatedAt             string          `json:"updated_at"`
	Files                 []PhotoFile     `json:"files"`
}

// PhotoSettings is the vault preference fence. A missing row is the virtual
// RAW preference at revision one; a stored nil preference is a reset value.
type PhotoSettings struct {
	BurstGapSeconds             int    `json:"burst_gap_seconds"`
	BackupIntervalSeconds       *int64 `json:"backup_interval_seconds,omitzero"`
	BackupKeepLast              *int   `json:"backup_keep_last,omitzero"`
	HiddenUnlockLifetimeSeconds *int64 `json:"hidden_unlock_lifetime_seconds,omitzero"`

	Preference *string `json:"preference,omitzero"`
	Revision   int64   `json:"revision"`
	UpdatedAt  string  `json:"updated_at"`
}

// PhotoDetachOptions controls the only destructive dependent-member action.
// A photo source with sidecars is refused unless ClearDependentSidecars is explicit.
type PhotoDetachOptions struct {
	ClearDependentSidecars bool
}

type PhotoDisplayChoice struct {
	FileID *string
	Source string
}

func ClassifyPhotoMedia(mediaType, filename string) (family, normalized string, qualifies bool, kind string) {
	family = query.ClassifyMedia(mediaType, filename)
	normalized = query.NormalizeMediaType(mediaType)
	switch {
	case family == "image":
		return family, normalized, true, PhotoKindPhoto
	case family == "audio_video" && strings.HasPrefix(normalized, "video/"):
		return family, normalized, true, PhotoKindVideo
	default:
		return family, normalized, false, ""
	}
}

func PhotoFactsOf(n corestore.Node) PhotoNodeFacts {
	family, mediaType, qualifies, kind := ClassifyPhotoMedia(n.MimeType, n.Name)
	return PhotoNodeFacts{Node: n, MediaFamily: family, MediaType: mediaType, Qualifies: qualifies, AssetKind: kind}
}

func PhotoRoleValid(role string) bool {
	switch role {
	case PhotoRoleRAW, PhotoRoleImage, PhotoRoleVideo, PhotoRoleSidecar:
		return true
	default:
		return false
	}
}

func photoKindValid(kind string) bool {
	return kind == PhotoKindPhoto || kind == PhotoKindVideo
}

func isPhotoCameraRawMedia(mediaType string) bool {
	for _, source := range photoSourceExtensions {
		if source.Kind == PhotoSourceRAW && source.MediaType == mediaType {
			return true
		}
	}
	return false
}

func PhotoSidecarTargetRole(role string) bool {
	return role == PhotoRoleRAW || role == PhotoRoleImage
}

// isVideoExtension reports whether the format catalog types a filename's
// extension as video, for files stored with a generic MIME type.
func isVideoExtension(name string) bool {
	extension := query.FilenameExtension(name)
	for _, format := range document.FormatMetadataCatalog() {
		if strings.HasPrefix(format.MediaType, "video/") && slices.Contains(format.Extensions, extension) {
			return true
		}
	}
	return false
}

func validatePhotoRoleForNode(role string, facts PhotoNodeFacts) error {
	if !PhotoRoleValid(role) {
		return fmt.Errorf("%w: unknown role %q", vaultrecord.ErrInvalidPhotoAsset, role)
	}
	if role == PhotoRoleSidecar {
		return nil
	}
	if role == PhotoRoleRAW {
		if facts.Qualifies && !isPhotoCameraRawMedia(facts.MediaType) {
			return fmt.Errorf("%w: raw role cannot label classified %s media", vaultrecord.ErrInvalidPhotoAsset, facts.AssetKind)
		}
		return nil
	}
	if role == PhotoRoleVideo && facts.MediaType == "" && isVideoExtension(facts.Node.Name) {
		return nil
	}
	if !facts.Qualifies {
		return fmt.Errorf("%w: node %d does not have a photo media type", corestore.ErrPhotoNodeNotEligible, facts.Node.ID)
	}
	if role == PhotoRoleImage && facts.AssetKind != PhotoKindPhoto {
		return fmt.Errorf("%w: image role needs image media", vaultrecord.ErrInvalidPhotoAsset)
	}
	if role == PhotoRoleVideo && facts.AssetKind != PhotoKindVideo {
		return fmt.Errorf("%w: video role needs video media", vaultrecord.ErrInvalidPhotoAsset)
	}
	return nil
}

func validatePhotoFileForAsset(kind, role string, facts PhotoNodeFacts) error {
	if err := validatePhotoRoleForAsset(kind, role); err != nil {
		return err
	}
	if err := validatePhotoRoleForNode(role, facts); err != nil {
		return err
	}
	if facts.Qualifies && role != PhotoRoleSidecar && kind != facts.AssetKind {
		return fmt.Errorf("%w: node media does not match asset kind", vaultrecord.ErrInvalidPhotoAsset)
	}
	return nil
}

func validatePhotoRoleForAsset(kind, role string) error {
	if !PhotoRoleValid(role) {
		return fmt.Errorf("%w: unknown role %q", vaultrecord.ErrInvalidPhotoAsset, role)
	}
	if role == PhotoRoleImage && kind != PhotoKindPhoto ||
		role == PhotoRoleVideo && kind != PhotoKindVideo ||
		(role == PhotoRoleRAW || role == PhotoRoleSidecar) && kind != PhotoKindPhoto {
		return fmt.Errorf("%w: role %s does not match asset kind %s", vaultrecord.ErrInvalidPhotoAsset, role, kind)
	}
	return nil
}

func PhotoPreviewable(mediaType string) bool {
	return query.VisualPreviewFormat(mediaType) != ""
}

func SelectPhotoDisplay(files []PhotoFile, preference *string, override *string) PhotoDisplayChoice {
	hasLive := slices.ContainsFunc(files, func(f PhotoFile) bool {
		return !f.Trashed && f.Role != PhotoRoleSidecar
	})
	if override != nil {
		for _, file := range files {
			// A trashed choice gives way to a live file until it is restored.
			if file.ID == *override && file.Role != PhotoRoleSidecar && (!file.Trashed || !hasLive) {
				id := file.ID
				return PhotoDisplayChoice{FileID: &id, Source: PhotoDisplayAsset}
			}
		}
	}
	roles := []string{PhotoRoleRAW, PhotoRoleImage, PhotoRoleVideo}
	source := PhotoDisplayDefault
	if preference != nil {
		source = PhotoDisplayVault
		if *preference == "image" {
			roles = []string{PhotoRoleImage, PhotoRoleRAW, PhotoRoleVideo}
		}
	}
	best := firstPhotoDisplay(files, roles, false, hasLive)
	if best == nil {
		return PhotoDisplayChoice{Source: PhotoDisplayNone}
	}
	if best.Role != PhotoRoleVideo && !best.Previewable {
		if preview := firstPhotoDisplay(files, roles[:2], true, hasLive); preview != nil {
			best = preview
		}
	}
	id := best.ID
	return PhotoDisplayChoice{FileID: &id, Source: source}
}

func firstPhotoDisplay(files []PhotoFile, roles []string, previewOnly, liveOnly bool) *PhotoFile {
	for _, role := range roles {
		var best *PhotoFile
		for i := range files {
			f := &files[i]
			if f.Role != role || previewOnly && !f.Previewable || liveOnly && f.Trashed {
				continue
			}
			if best == nil || f.ID < best.ID {
				best = f
			}
		}
		if best != nil {
			return best
		}
	}
	return nil
}

// validatePhotoGraph checks every asset. Import and settings fan-out use it;
// single-asset mutations use ValidatePhotoAssetGraph.
func validatePhotoGraph(ctx context.Context, q corestore.MetadataQuerier, version int) error {
	var invalid int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM photo_files f LEFT JOIN nodes n ON n.id=f.node_id WHERE f.asset_id IS NULL AND (f.sidecar_of_file_id IS NOT NULL OR n.kind IS DISTINCT FROM 'file' OR n.current_version_id IS NULL)`).Scan(&invalid); err != nil {
		return err
	}
	if invalid != 0 {
		return vaultrecord.ErrInvalidPhotoAsset
	}
	return validatePhotoGraphWhere(ctx, q, version, "")
}

func ValidatePhotoAssetGraph(ctx context.Context, q corestore.MetadataQuerier, assetID string) error {
	return validatePhotoGraphWhere(ctx, q, vaultrecord.CurrentStorageSchemaVersion, "WHERE a.asset_id=$1", assetID)
}

func validatePhotoGraphWhere(ctx context.Context, q corestore.MetadataQuerier, version int, where string, args ...any) error {
	rows, err := q.QueryContext(ctx, `
		SELECT a.asset_id, a.kind, a.revision, a.display_file_id,
		       a.display_override_file_id, f.file_id, f.asset_id, f.node_id,
		       f.role, f.sidecar_of_file_id, f.created_at, n.kind, n.name,
		       v.version_id, COALESCE(v.mime_type, ''), n.trashed_at IS NOT NULL
		FROM photo_assets a
		LEFT JOIN photo_files f ON f.asset_id=a.asset_id
		LEFT JOIN nodes n ON n.id=f.node_id
		LEFT JOIN content_versions v ON v.version_id=n.current_version_id
		`+where+`
		ORDER BY a.asset_id, f.file_id`, args...)
	if err != nil {
		return fmt.Errorf("reading photo graph: %w", err)
	}
	defer func() { _ = rows.Close() }()
	type graphAsset struct {
		asset PhotoAsset
		files []PhotoFile
	}
	assets := map[string]*graphAsset{}
	for rows.Next() {
		var (
			assetID, kind                                    string
			revision                                         int64
			display, override                                sql.NullString
			fileID, fileAsset, role, created                 string
			trashed                                          bool
			nodeKind, nodeName, versionID, mediaType         sql.NullString
			nodeID                                           int64
			nodeIDNull                                       sql.NullInt64
			sidecar                                          sql.NullString
			fileIDNull, fileAssetNull, roleNull, createdNull sql.NullString
		)
		if err := rows.Scan(&assetID, &kind, &revision, &display, &override, &fileIDNull, &fileAssetNull, &nodeIDNull, &roleNull, &sidecar, &createdNull, &nodeKind, &nodeName, &versionID, &mediaType, &trashed); err != nil {
			return fmt.Errorf("scanning photo graph: %w", err)
		}
		entry := assets[assetID]
		if entry == nil {
			entry = &graphAsset{asset: PhotoAsset{ID: assetID, Kind: kind, Revision: revision}}
			if display.Valid {
				entry.asset.DisplayFileID = new(display.String)
			}
			if override.Valid {
				entry.asset.DisplayOverrideFileID = new(override.String)
			}
			assets[assetID] = entry
		}
		if !fileIDNull.Valid {
			continue
		}
		fileID, fileAsset, role, created, nodeID = fileIDNull.String, fileAssetNull.String, roleNull.String, createdNull.String, nodeIDNull.Int64
		if corestore.ValidateUUIDv4(fileID) != nil || fileAsset != assetID || corestore.ValidateUUIDv4(fileAsset) != nil ||
			nodeID <= 0 || !PhotoRoleValid(role) {
			return fmt.Errorf("%w: malformed member %s", vaultrecord.ErrInvalidPhotoAsset, fileID)
		}
		if !nodeKind.Valid {
			return fmt.Errorf("%w: member %s references a missing node", vaultrecord.ErrInvalidPhotoAsset, fileID)
		}
		if nodeKind.String != vaultrecord.NodeKindFile || !nodeName.Valid || !versionID.Valid || !mediaType.Valid {
			return fmt.Errorf("%w: member %s does not reference a file node", vaultrecord.ErrInvalidPhotoAsset, fileID)
		}
		if err := validatePhotoRoleForAsset(kind, role); err != nil {
			return fmt.Errorf("member %s: %w", fileID, err)
		}
		file := PhotoFile{Trashed: trashed, Previewable: PhotoPreviewable(mediaType.String), ID: fileID, AssetID: fileAsset, NodeID: nodeID, Role: role, CreatedAt: created}
		if sidecar.Valid {
			if corestore.ValidateUUIDv4(sidecar.String) != nil {
				return fmt.Errorf("%w: malformed sidecar pointer %s", vaultrecord.ErrInvalidPhotoAsset, fileID)
			}
			file.SidecarOfID = new(sidecar.String)
		}
		entry.files = append(entry.files, file)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("reading photo graph: %w", err)
	}
	// Graph validation also reads released schemas. Only the display preference
	// affects membership pointers; settings codecs validate the rest by version.
	var stored sql.NullString
	err = q.QueryRowContext(ctx, `SELECT preference FROM photo_library_settings WHERE singleton=1`).Scan(&stored)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var preference *string
	if stored.Valid {
		preference = new(stored.String)
	}
	if !PhotoPreferenceValid(preference) {
		return vaultrecord.ErrInvalidPhotoAsset
	}
	for assetID, entry := range assets {
		if corestore.ValidateUUIDv4(assetID) != nil || !photoKindValid(entry.asset.Kind) || entry.asset.Revision < 1 || len(entry.files) > PhotoMaxFiles {
			return fmt.Errorf("%w: asset %s", vaultrecord.ErrInvalidPhotoAsset, assetID)
		}
		choice := SelectPhotoDisplay(entry.files, preference, entry.asset.DisplayOverrideFileID)
		if version >= vaultrecord.CurrentStorageSchemaVersion && !equalPhotoOptional(entry.asset.DisplayFileID, choice.FileID) {
			return fmt.Errorf("%w: asset %s has a stale display pointer", vaultrecord.ErrInvalidPhotoAsset, assetID)
		}
		if err := ValidatePhotoAssetPointers(entry.asset, entry.files); err != nil {
			return err
		}
	}
	return nil
}

func ValidatePhotoAssetPointers(asset PhotoAsset, files []PhotoFile) error {
	byID := make(map[string]PhotoFile, len(files))
	for _, file := range files {
		if _, exists := byID[file.ID]; exists {
			return fmt.Errorf("%w: duplicate file %s", vaultrecord.ErrInvalidPhotoAsset, file.ID)
		}
		byID[file.ID] = file
		if file.Role == PhotoRoleSidecar && file.SidecarOfID == nil {
			return fmt.Errorf("%w: sidecar %s must point to a same-asset source", vaultrecord.ErrInvalidPhotoAsset, file.ID)
		}
		if file.SidecarOfID != nil {
			target, ok := byID[*file.SidecarOfID]
			if !ok {
				for _, candidate := range files {
					if candidate.ID == *file.SidecarOfID {
						target, ok = candidate, true
						break
					}
				}
			}
			if file.Role != PhotoRoleSidecar || !ok || target.AssetID != asset.ID || !PhotoSidecarTargetRole(target.Role) {
				return fmt.Errorf("%w: sidecar %s must point to a same-asset RAW or image", vaultrecord.ErrInvalidPhotoAsset, file.ID)
			}
		}
	}
	for _, pointer := range []*string{asset.DisplayFileID, asset.DisplayOverrideFileID} {
		if pointer == nil {
			continue
		}
		file, ok := byID[*pointer]
		if !ok || file.Role == PhotoRoleSidecar {
			return fmt.Errorf("%w: display pointer %s is not a member", vaultrecord.ErrInvalidPhotoAsset, *pointer)
		}
	}
	return nil
}

func PhotoPreferenceValid(preference *string) bool {
	return preference == nil || *preference == "raw" || *preference == "image"
}

// ValidatePhotoSettings checks the writable overrides independently of config defaults.
func ValidatePhotoSettings(settings PhotoSettings) error {
	if !PhotoPreferenceValid(settings.Preference) {
		return fmt.Errorf("%w: invalid preference", vaultrecord.ErrInvalidPhotoAsset)
	}
	if v := settings.BackupIntervalSeconds; v != nil && (*v < 0 || *v > math.MaxInt64/int64(time.Second)) {
		return fmt.Errorf("%w: backup interval must be between 0 and %d seconds", vaultrecord.ErrInvalidPhotoAsset, math.MaxInt64/int64(time.Second))
	}
	if v := settings.BackupKeepLast; v != nil && *v < 1 {
		return fmt.Errorf("%w: backup keep_last must be positive", vaultrecord.ErrInvalidPhotoAsset)
	}
	if v := settings.HiddenUnlockLifetimeSeconds; v != nil && (*v < 1 || *v > 86400) {
		return fmt.Errorf("%w: hidden unlock lifetime must be whole seconds from 1s through 24h", vaultrecord.ErrInvalidPhotoAsset)
	}
	return nil
}
