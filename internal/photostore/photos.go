package photostore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/vaultrecord"
	"slices"
	"sort"
)

const MaxPhotoReceiptBytes = 16 << 10

const photoAssetColumns = "asset_id, kind, revision, hidden_at, excluded_at, display_file_id, display_override_file_id, created_at, updated_at"
const photoFileMediaType = `, (SELECT v.mime_type FROM nodes n JOIN content_versions v ON v.version_id=n.current_version_id WHERE n.id=photo_files.node_id), (SELECT trashed_at IS NOT NULL FROM nodes WHERE id=photo_files.node_id)`
const photoFileColumns = "file_id, asset_id, node_id, role, sidecar_of_file_id, created_at, revision, rating, flag, label, caption, creator, copyright, rotation, confirmed_fields, flag_owner" + photoFileMediaType

func scanPhotoAsset(row corestore.Scanner) (PhotoAsset, error) {
	var asset PhotoAsset
	err := row.Scan(&asset.ID, &asset.Kind, &asset.Revision, &asset.HiddenAt, &asset.ExcludedAt, &asset.DisplayFileID, &asset.DisplayOverrideFileID, &asset.CreatedAt, &asset.UpdatedAt)
	return asset, err
}

func PhotoAssetByIDQuery(ctx context.Context, q corestore.MetadataQuerier, id string) (PhotoAsset, error) {
	if err := corestore.ValidateUUIDv4(id); err != nil {
		return PhotoAsset{}, fmt.Errorf("photo asset %q: %w", id, corestore.ErrNotFound)
	}
	asset, err := scanPhotoAsset(q.QueryRowContext(ctx, `SELECT `+photoAssetColumns+` FROM photo_assets WHERE asset_id=$1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return PhotoAsset{}, corestore.ErrNotFound
	} else if err != nil {
		return PhotoAsset{}, fmt.Errorf("reading photo asset %q: %w", id, err)
	}
	files, err := loadPhotoFiles(ctx, q, id)
	if err != nil {
		return PhotoAsset{}, err
	}
	asset.Files = files
	settings, err := PhotoSettingsTx(ctx, q)
	if err != nil {
		return PhotoAsset{}, err
	}
	return completePhotoAsset(asset, settings)
}

// StalePhotoDisplays: Older vaults could keep a trashed or non-previewable file as the display when
// a better alternative existed. Find multi-file photos whose stored display is
// trashed beside a live file, or is a non-previewable default beside a
// previewable one.
func StalePhotoDisplays(ctx context.Context, q corestore.MetadataQuerier) ([]string, error) {
	var ids []string
	err := corestore.QueryRows(ctx, q, `SELECT a.asset_id, COALESCE(v.mime_type,''), COALESCE(ov.mime_type,''),
       n.trashed_at IS NOT NULL AND o.trashed_at IS NULL,
       a.display_override_file_id IS NULL AND f.role IN ('raw','image')
  FROM (SELECT asset_id FROM photo_files
        WHERE asset_id IS NOT NULL AND role<>'sidecar'
        GROUP BY asset_id HAVING COUNT(*) > 1) candidates
  JOIN photo_assets a ON a.asset_id=candidates.asset_id
  JOIN photo_files f ON f.file_id=a.display_file_id AND f.asset_id=a.asset_id
  JOIN nodes n ON n.id=f.node_id
  JOIN content_versions v ON v.version_id=n.current_version_id
  JOIN photo_files other ON other.asset_id=a.asset_id AND other.file_id<>f.file_id
  JOIN nodes o ON o.id=other.node_id
  JOIN content_versions ov ON ov.version_id=o.current_version_id
  WHERE other.role<>'sidecar'
    AND (o.trashed_at IS NULL OR NOT EXISTS (
        SELECT 1 FROM photo_files m JOIN nodes mn ON mn.id=m.node_id
        WHERE m.asset_id=a.asset_id AND m.role<>'sidecar' AND mn.trashed_at IS NULL))
  ORDER BY a.asset_id`, nil, func(rows *sql.Rows) error {
		var id, mime, alternative string
		var trashedWithLive, defaulted bool
		if err := rows.Scan(&id, &mime, &alternative, &trashedWithLive, &defaulted); err != nil {
			return err
		}
		stale := trashedWithLive || defaulted && !PhotoPreviewable(mime) && PhotoPreviewable(alternative)
		if stale && (len(ids) == 0 || ids[len(ids)-1] != id) {
			ids = append(ids, id)
		}
		return nil
	})
	return ids, err
}

// RepairPhotoDisplays fixes display pointers stored by an earlier release. It
// reads every multi-file photo, so it is skipped once the re-projection that
// follows has recorded the current recipe.
func (s *Photos) RepairPhotoDisplays(ctx context.Context) error {
	if current, err := PhotoTechnicalRecipeCurrent(ctx, s.DB); err != nil || current {
		return err
	}
	return s.refreshPhotoDisplays(ctx)
}

func (s *Photos) refreshPhotoDisplays(ctx context.Context) error {
	ids, err := StalePhotoDisplays(ctx, s.DB)
	if err != nil || len(ids) == 0 {
		return err
	}
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error { return s.RefreshPhotoDisplaysTx(ctx, tx, ids, false) })
}

// RefreshPhotoDisplaysTx: Only live edits advance revisions and record receipts. Vault open and import repair stored pointers.
func (s *Photos) RefreshPhotoDisplaysTx(ctx context.Context, tx *sql.Tx, ids []string, liveEdit bool) error {
	if len(ids) == 0 {
		return nil
	}
	settings, err := PhotoSettingsTx(ctx, tx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		before, err := scanPhotoAsset(tx.QueryRowContext(ctx, `SELECT `+photoAssetColumns+` FROM photo_assets WHERE asset_id=$1`, id))
		if err != nil {
			return err
		}
		before.Files, err = loadPhotoFiles(ctx, tx, id)
		if err != nil {
			return err
		}
		after := before
		after.DisplayFileID = SelectPhotoDisplay(before.Files, settings.Preference, before.DisplayOverrideFileID).FileID
		if equalPhotoOptional(before.DisplayFileID, after.DisplayFileID) {
			continue
		}
		if liveEdit {
			if _, err := s.commitPhotoAssetTx(ctx, tx, before, before, "display"); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE photo_assets SET display_file_id=$1 WHERE asset_id=$2`, nullablePhotoString(after.DisplayFileID), id); err != nil {
			return err
		}
		if err := invalidatePhotoVectorMembershipTx(ctx, tx, s.PostgresSchema != "", before, after); err != nil {
			return err
		}
	}
	return nil
}

func completePhotoAsset(asset PhotoAsset, settings PhotoSettings) (PhotoAsset, error) {
	if len(asset.Files) > PhotoMaxFiles {
		return PhotoAsset{}, vaultrecord.ErrInvalidPhotoAsset
	}
	asset.Agreement = photoAgreement(asset.Files)
	choice := SelectPhotoDisplay(asset.Files, settings.Preference, asset.DisplayOverrideFileID)
	asset.DisplaySource = choice.Source
	if !equalPhotoOptional(asset.DisplayFileID, choice.FileID) {
		return PhotoAsset{}, fmt.Errorf("%w: asset %s has a stale display pointer", vaultrecord.ErrInvalidPhotoAsset, asset.ID)
	}
	if err := ValidatePhotoAssetPointers(asset, asset.Files); err != nil {
		return PhotoAsset{}, err
	}
	return asset, nil
}

func PhotoSettingsTx(ctx context.Context, q corestore.MetadataQuerier) (PhotoSettings, error) {
	var settings PhotoSettings
	var preference sql.NullString
	err := q.QueryRowContext(ctx, `
		SELECT preference, revision, updated_at, COALESCE(burst_gap_seconds,2), backup_interval_seconds, backup_keep_last, hidden_unlock_lifetime_seconds
		FROM photo_library_settings WHERE singleton=1`).Scan(
		&preference, &settings.Revision, &settings.UpdatedAt, &settings.BurstGapSeconds, &settings.BackupIntervalSeconds, &settings.BackupKeepLast, &settings.HiddenUnlockLifetimeSeconds,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return PhotoSettings{Revision: 1, UpdatedAt: "", BurstGapSeconds: 2}, nil
	}
	if err != nil {
		return PhotoSettings{}, fmt.Errorf("reading photo settings: %w", err)
	}
	if preference.Valid {
		settings.Preference = new(preference.String)
	}
	if !PhotoPreferenceValid(settings.Preference) || settings.Revision < 1 || settings.BurstGapSeconds < 1 || settings.BurstGapSeconds > 30 {
		return PhotoSettings{}, fmt.Errorf("%w: invalid settings row", vaultrecord.ErrInvalidPhotoAsset)
	}
	return settings, nil
}

// PhotoAssetByID returns one bounded photo graph.
func (s *Photos) PhotoAssetByID(ctx context.Context, id string) (PhotoAsset, error) {
	var asset PhotoAsset
	if err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var err error
		asset, err = s.photoAssetReadQuery(ctx, tx, id)
		return err
	}); err != nil {
		return PhotoAsset{}, err
	}
	return asset, nil
}

// PhotoAssetForNode resolves the asset containing one ordinary file node.
func (s *Photos) PhotoAssetForNode(ctx context.Context, nodeID int64) (PhotoAsset, error) {
	if nodeID < 1 {
		return PhotoAsset{}, fmt.Errorf("invalid photo node: %w", corestore.ErrNotFound)
	}
	var asset PhotoAsset
	if err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var id string
		if err := tx.QueryRowContext(ctx, `SELECT asset_id FROM photo_files WHERE node_id=$1 AND asset_id IS NOT NULL`, nodeID).Scan(&id); errors.Is(err, sql.ErrNoRows) {
			return corestore.ErrNotFound
		} else if err != nil {
			return fmt.Errorf("finding photo asset for node %d: %w", nodeID, err)
		}
		var err error
		asset, err = s.photoAssetReadQuery(ctx, tx, id)
		return err
	}); err != nil {
		return PhotoAsset{}, err
	}
	return asset, nil
}

// PhotoAssetIDsForNodes resolves photo membership in one read transaction.
func (s *Photos) PhotoAssetIDsForNodes(ctx context.Context, nodeIDs []int64, collapseDuplicates bool) (map[int64]string, error) {
	ids := make(map[int64]string, len(nodeIDs))
	encoded, err := json.Marshal(nodeIDs)
	if err != nil {
		return nil, err
	}
	population := selectCompiledPopulation(CompiledQueryFragment{SQL: `n.id IN (SELECT value FROM json_each(?))`, Args: []any{string(encoded)}}, collapseDuplicates)
	err = s.WithReadTx(ctx, func(tx *sql.Tx) (retErr error) {
		rows, err := tx.QueryContext(ctx, `SELECT pf.node_id,pf.asset_id FROM photo_files pf JOIN (`+population.SQL+`) accepted ON accepted.node_id=pf.node_id WHERE pf.asset_id IS NOT NULL`, population.Args...)
		if err != nil {
			return err
		}
		defer func() { retErr = errors.Join(retErr, rows.Close()) }()
		for rows.Next() {
			var nodeID int64
			var assetID string
			if err := rows.Scan(&nodeID, &assetID); err != nil {
				return err
			}
			ids[nodeID] = assetID
		}
		return rows.Err()
	})
	return ids, err
}

// PhotoSettings returns the virtual or stored vault preference.
func (s *Photos) PhotoSettings(ctx context.Context) (PhotoSettings, error) {
	var settings PhotoSettings
	if err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var err error
		settings, err = PhotoSettingsTx(ctx, tx)
		return err
	}); err != nil {
		return PhotoSettings{}, err
	}
	return settings, nil
}

const maxPhotoReceiptMemberChanges = 32

type photoReceiptMember struct {
	FileID      string  `json:"file_id"`
	NodeID      int64   `json:"node_id"`
	Role        string  `json:"role"`
	SidecarOfID *string `json:"sidecar_of_file_id,omitzero"`
}

type photoReceiptMemberChange struct {
	FileID string              `json:"file_id"`
	Before *photoReceiptMember `json:"before,omitzero"`
	After  *photoReceiptMember `json:"after,omitzero"`
}

type photoReceiptAssetState struct {
	ID                    string                     `json:"id"`
	Kind                  string                     `json:"kind"`
	Revision              int64                      `json:"revision"`
	HiddenAt              *string                    `json:"hidden_at"`
	ExcludedAt            *string                    `json:"excluded_at"`
	DisplayFileID         *string                    `json:"display_file_id"`
	DisplayOverrideFileID *string                    `json:"display_override_file_id"`
	FileCount             int                        `json:"file_count"`
	ChangedMemberCount    int                        `json:"changed_member_count,omitzero"`
	MemberChanges         []photoReceiptMemberChange `json:"member_changes,omitzero"`
	ChangesTruncated      bool                       `json:"changes_truncated,omitzero"`
}

func photoReceiptMemberValue(file PhotoFile) *photoReceiptMember {
	return &photoReceiptMember{FileID: file.ID, NodeID: file.NodeID, Role: file.Role, SidecarOfID: file.SidecarOfID}
}

func photoAssetMemberChanges(before, after PhotoAsset) []photoReceiptMemberChange {
	beforeByID := make(map[string]PhotoFile, len(before.Files))
	afterByID := make(map[string]PhotoFile, len(after.Files))
	ids := make(map[string]struct{}, len(before.Files)+len(after.Files))
	for _, file := range before.Files {
		beforeByID[file.ID] = file
		ids[file.ID] = struct{}{}
	}
	for _, file := range after.Files {
		afterByID[file.ID] = file
		ids[file.ID] = struct{}{}
	}
	ordered := make([]string, 0, len(ids))
	for id := range ids {
		ordered = append(ordered, id)
	}
	sort.Strings(ordered)
	changes := make([]photoReceiptMemberChange, 0, len(ordered))
	for _, id := range ordered {
		beforeFile, hadBefore := beforeByID[id]
		afterFile, hadAfter := afterByID[id]
		if hadBefore && hadAfter && beforeFile.NodeID == afterFile.NodeID && beforeFile.Role == afterFile.Role && equalPhotoOptional(beforeFile.SidecarOfID, afterFile.SidecarOfID) {
			continue
		}
		change := photoReceiptMemberChange{FileID: id}
		if hadBefore {
			change.Before = photoReceiptMemberValue(beforeFile)
		}
		if hadAfter {
			change.After = photoReceiptMemberValue(afterFile)
		}
		changes = append(changes, change)
	}
	return changes
}

func PhotoAssetState(asset PhotoAsset, changes []photoReceiptMemberChange) any {
	state := photoReceiptAssetState{
		ID: asset.ID, Kind: asset.Kind, Revision: asset.Revision,
		HiddenAt: asset.HiddenAt, ExcludedAt: asset.ExcludedAt, DisplayFileID: asset.DisplayFileID,
		DisplayOverrideFileID: asset.DisplayOverrideFileID, FileCount: len(asset.Files),
		ChangedMemberCount: len(changes),
	}
	if len(changes) > maxPhotoReceiptMemberChanges {
		state.ChangesTruncated = true
		changes = changes[:maxPhotoReceiptMemberChanges]
	}
	state.MemberChanges = changes
	return state
}

func photoSettingsState(settings PhotoSettings) any {
	return struct {
		BurstGapSeconds             int     `json:"burst_gap_seconds"`
		Preference                  *string `json:"preference"`
		Revision                    int64   `json:"revision"`
		BackupIntervalSeconds       *int64  `json:"backup_interval_seconds,omitzero"`
		BackupKeepLast              *int    `json:"backup_keep_last,omitzero"`
		HiddenUnlockLifetimeSeconds *int64  `json:"hidden_unlock_lifetime_seconds,omitzero"`
	}{settings.BurstGapSeconds, settings.Preference, settings.Revision, settings.BackupIntervalSeconds, settings.BackupKeepLast, settings.HiddenUnlockLifetimeSeconds}
}

func marshalPhotoState(value any) (string, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("encoding photo receipt: %w", err)
	}
	if len(raw) > MaxPhotoReceiptBytes {
		return "", fmt.Errorf("%w: receipt state exceeds %d bytes", vaultrecord.ErrInvalidPhotoAsset, MaxPhotoReceiptBytes)
	}
	return string(raw), nil
}

// photoReceipt is one before/after decision. An asset receipt sets AssetID;
// the settings receipt sets SettingsKey.
type photoReceipt struct {
	ReceiptID      string
	Operation      string
	AssetID        string
	SetID          string
	SettingsKey    string
	BeforeRevision int64
	AfterRevision  int64
	Before         any
	After          any
}

func (s *Photos) writePhotoReceiptTx(ctx context.Context, tx *sql.Tx, receipt photoReceipt) error {
	marshal := marshalPhotoState
	if receipt.Operation == "xmp_sync" || receipt.Operation == "face_decision" || receipt.Operation == "authored" || receipt.Operation == "authored_undo" || receipt.Operation == "authored_sidecar" {
		marshal = func(v any) (string, error) {
			b, err := json.Marshal(v, json.Deterministic(true))
			return string(b), err
		}
	}
	beforeJSON, err := marshal(receipt.Before)
	if err != nil {
		return err
	}
	afterJSON, err := marshal(receipt.After)
	if err != nil {
		return err
	}
	if receipt.Operation == "face_decision" && len(beforeJSON)+len(afterJSON) > corestore.MaxBatchTagReceiptJSONBytes {
		return processingstore.ErrInvalidPhotoFace
	}
	if receipt.Operation == "xmp_sync" {
		if len(beforeJSON)+len(afterJSON) > photoXMPReceiptLimit(receipt.After) {
			return ErrPhotoEditReceiptLimit
		}
		if _, err := DecodePhotoXMPReceipt([]byte(afterJSON)); err != nil {
			return err
		}
	}
	receiptID := receipt.ReceiptID
	if receiptID == "" {
		receiptID, err = corestore.NewUUIDv4()
		if err != nil {
			return fmt.Errorf("allocating photo receipt: %w", err)
		}
	}
	if s.PostgresSchema != "" {
		query, err := PhotoReceiptQueryJSON(receipt.Operation, afterJSON)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO photo_change_receipts(receipt_id,operation,asset_id,settings_key,set_id,before_revision,after_revision,before_json,after_json,created_at,query_json) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, receiptID, receipt.Operation, nullablePhotoText(receipt.AssetID), nullablePhotoText(receipt.SettingsKey), nullablePhotoText(receipt.SetID), receipt.BeforeRevision, receipt.AfterRevision, beforeJSON, afterJSON, corestore.NowRFC3339(), query)
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO photo_change_receipts(
			receipt_id, operation, asset_id, settings_key, set_id, before_revision,
			after_revision, before_json, after_json, created_at
		) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, receiptID, receipt.Operation, nullablePhotoText(receipt.AssetID),
		nullablePhotoText(receipt.SettingsKey), nullablePhotoText(receipt.SetID), receipt.BeforeRevision, receipt.AfterRevision,
		beforeJSON, afterJSON, corestore.NowRFC3339()); err != nil {
		return fmt.Errorf("recording photo receipt: %w", err)
	}
	return nil
}

func nullablePhotoText(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func equalPhotoOptional[T comparable](left, right *T) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func inferPhotoRole(facts PhotoNodeFacts) string {
	switch facts.AssetKind {
	case PhotoKindVideo:
		return PhotoRoleVideo
	case PhotoKindPhoto:
		return PhotoRoleImage
	default:
		return PhotoRoleRAW
	}
}

func scanPhotoFile(row corestore.Scanner) (PhotoFile, error) {
	var file PhotoFile
	var mediaType sql.NullString
	err := row.Scan(&file.ID, &file.AssetID, &file.NodeID, &file.Role, &file.SidecarOfID, &file.CreatedAt, &file.Revision, &file.Rating, &file.Flag, &file.Label, &file.Caption, &file.Creator, &file.Copyright, &file.Rotation, &file.Confirmed, &file.flagOwner, &mediaType, &file.Trashed)
	file.Previewable = PhotoPreviewable(mediaType.String)
	return file, err
}

func loadPhotoFiles(ctx context.Context, q corestore.MetadataQuerier, assetID string) ([]PhotoFile, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT `+photoFileColumns+`
		FROM photo_files WHERE asset_id=$1 ORDER BY file_id LIMIT $2`, assetID, PhotoMaxFiles+1)
	if err != nil {
		return nil, fmt.Errorf("listing photo files: %w", err)
	}
	defer func() { _ = rows.Close() }()
	files := make([]PhotoFile, 0)
	for rows.Next() {
		file, err := scanPhotoFile(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning photo file: %w", err)
		}
		files = append(files, file)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing photo files: %w", err)
	}
	if len(files) > PhotoMaxFiles {
		return nil, fmt.Errorf("%w: asset has more than %d files", vaultrecord.ErrInvalidPhotoAsset, PhotoMaxFiles)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return files, nil
}

func nullablePhotoString(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

// InsertPhotoFileTx allocates the member's file ID; member.ID is ignored.
func (s *Photos) InsertPhotoFileTx(ctx context.Context, tx *sql.Tx, member PhotoFile) error {
	if err := photoRoleValidOrError(member.Role); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE photo_files SET asset_id=$1,role=$2,sidecar_of_file_id=$3 WHERE node_id=$4 AND asset_id IS NULL`, member.AssetID, member.Role, nullablePhotoString(member.SidecarOfID), member.NodeID)
	if err != nil {
		return s.classifyPhotoFileInsertError(err)
	}
	if count, err := result.RowsAffected(); err != nil {
		return err
	} else if count != 0 {
		return s.refreshPhotoMemberTx(ctx, tx, member)
	}
	fileID, err := corestore.NewDisplayUUID("photo-file")
	if err != nil {
		return fmt.Errorf("allocating photo file ID: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO photo_files(file_id,asset_id,node_id,role,sidecar_of_file_id,created_at,source_provenance_identity)
		VALUES($1,$2,$3,$4,$5,$6,(SELECT p.identity FROM provenance p JOIN ingests i ON i.id=p.ingest_id
 WHERE p.node_id=$7 AND NOT (`+(corestore.ProvenanceSQLDialect{Postgres: s.PostgresSchema != ""}).Embedded("i.source_kind")+`) AND NOT EXISTS(SELECT 1 FROM provenance successor WHERE successor.supersedes=p.identity)
 ORDER BY `+photoSourceObservedSQL+`,i.started_at,i.id,p.original_path,p.identity LIMIT 1))`, fileID, member.AssetID, member.NodeID, member.Role,
		nullablePhotoString(member.SidecarOfID), member.CreatedAt, member.NodeID); err != nil {
		return s.classifyPhotoFileInsertError(err)
	}
	return s.refreshPhotoMemberTx(ctx, tx, member)
}

func photoRoleValidOrError(role string) error {
	if !PhotoRoleValid(role) {
		return fmt.Errorf("%w: unknown role %q", vaultrecord.ErrInvalidPhotoAsset, role)
	}
	return nil
}

func (s *Photos) classifyPhotoFileInsertError(err error) error {
	if s.IsUniqueViolation(err) {
		return fmt.Errorf("%w: node is already owned or file identity conflicts", corestore.ErrPhotoNodeOwned)
	}
	return fmt.Errorf("creating photo file: %w", err)
}

func (s *Photos) photoAssetReadQuery(ctx context.Context, q corestore.MetadataQuerier, assetID string) (PhotoAsset, error) {
	asset, err := PhotoAssetByIDQuery(ctx, q, assetID)
	if err != nil {
		return PhotoAsset{}, err
	}
	if asset.HiddenAt != nil {
		if _, err := s.HiddenSession(ctx, q); err != nil {
			return PhotoAsset{}, err
		}
	}
	return asset, nil
}

// photoMutationDriftTx accepts a revision that only sidecar-only steps have passed, for the
// decisions that leave membership alone. Attach, detach, and promote need the exact one.
func photoMutationDriftTx(ctx context.Context, tx *sql.Tx, assetID string, seen, current int64, operation string) error {
	if !slices.Contains([]string{"trash", "hide", "unhide", "display", "exclude"}, operation) {
		return corestore.ErrStaleRevision
	}
	return photoAssetSidecarOnlySinceTx(ctx, tx, assetID, seen, current)
}

func (s *Photos) photoAssetForMutationTx(ctx context.Context, tx *sql.Tx, assetID string, revision int64, operation string) (PhotoAsset, error) {
	asset, err := s.photoAssetReadQuery(ctx, tx, assetID)
	if err != nil {
		return PhotoAsset{}, err
	}
	if revision < 1 || asset.Revision < revision || asset.Revision != revision && photoMutationDriftTx(ctx, tx, assetID, revision, asset.Revision, operation) != nil {
		return PhotoAsset{}, fmt.Errorf("asset %s at revision %d, expected %d: %w", assetID, asset.Revision, revision, corestore.ErrStaleRevision)
	}
	return asset, nil
}

func photoNodeForMutationTx(ctx context.Context, tx *sql.Tx, nodeID int64) (corestore.Node, PhotoNodeFacts, error) {
	node, err := corestore.NodeByIDTx(ctx, tx, nodeID)
	if err != nil {
		return corestore.Node{}, PhotoNodeFacts{}, err
	}
	if node.Kind != vaultrecord.NodeKindFile || node.TrashedAt != nil {
		return corestore.Node{}, PhotoNodeFacts{}, fmt.Errorf("node %d: %w", nodeID, corestore.ErrPhotoNodeNotEligible)
	}
	return node, PhotoFactsOf(node), nil
}

// photoAssetCreateTx creates a singleton asset on an explicit request and
// reports every refusal as an error.
func (s *Photos) photoAssetCreateTx(ctx context.Context, tx *sql.Tx, nodeID int64, explicitRole, explicitKind string) (PhotoAsset, error) {
	_, facts, err := photoNodeForMutationTx(ctx, tx, nodeID)
	if err != nil {
		return PhotoAsset{}, err
	}
	if owner, owned, err := photoAssetOwningNodeTx(ctx, tx, nodeID); err != nil {
		return PhotoAsset{}, err
	} else if owned {
		return PhotoAsset{}, s.photoOwnershipError(ctx, tx, owner, fmt.Errorf("node %d belongs to asset %s: %w", nodeID, owner, corestore.ErrPhotoNodeOwned))
	}
	role := explicitRole
	if role == "" {
		role = inferPhotoRole(facts)
	}
	if explicitRole == "" && !facts.Qualifies {
		return PhotoAsset{}, fmt.Errorf("node %d: %w", nodeID, corestore.ErrPhotoNodeNotEligible)
	}
	if role == PhotoRoleSidecar {
		return PhotoAsset{}, fmt.Errorf("%w: sidecars require a same-asset raw target", vaultrecord.ErrInvalidPhotoAsset)
	}
	kind := explicitKind
	if kind == "" {
		kind = facts.AssetKind
	}
	if kind == "" && role == PhotoRoleVideo {
		kind = PhotoKindVideo
	}
	if kind == "" {
		kind = PhotoKindPhoto
	}
	if !photoKindValid(kind) {
		return PhotoAsset{}, fmt.Errorf("%w: unknown kind %q", vaultrecord.ErrInvalidPhotoAsset, kind)
	}
	if err := validatePhotoFileForAsset(kind, role, facts); err != nil {
		return PhotoAsset{}, err
	}
	return s.InsertPhotoAssetTx(ctx, tx, nodeID, role, kind)
}

// InsertPhotoAssetTx writes a singleton asset for a node whose eligibility,
// role, and kind the caller has already settled.
func (s *Photos) InsertPhotoAssetTx(ctx context.Context, tx *sql.Tx, nodeID int64, role, kind string) (PhotoAsset, error) {
	now := corestore.NowRFC3339()
	assetID, err := corestore.NewDisplayUUID("photo")
	if err != nil {
		return PhotoAsset{}, fmt.Errorf("allocating photo asset ID: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO photo_assets(asset_id,kind,revision,created_at,updated_at)
		VALUES($1,$2,1,$3,$4)`, assetID, kind, now, now); err != nil {
		return PhotoAsset{}, fmt.Errorf("creating photo asset: %w", err)
	}
	if err := s.InsertPhotoFileTx(ctx, tx, PhotoFile{AssetID: assetID, NodeID: nodeID, Role: role, CreatedAt: now}); err != nil {
		return PhotoAsset{}, err
	}
	files, err := loadPhotoFiles(ctx, tx, assetID)
	if err != nil {
		return PhotoAsset{}, err
	}
	asset := PhotoAsset{ID: assetID, Kind: kind, Revision: 1, CreatedAt: now, UpdatedAt: now, Files: files, Agreement: photoAgreement(files)}
	settings, err := PhotoSettingsTx(ctx, tx)
	if err != nil {
		return PhotoAsset{}, err
	}
	choice := SelectPhotoDisplay(asset.Files, settings.Preference, nil)
	if _, err := tx.ExecContext(ctx, `UPDATE photo_assets SET display_file_id=$1 WHERE asset_id=$2`, nullablePhotoString(choice.FileID), assetID); err != nil {
		return PhotoAsset{}, fmt.Errorf("selecting initial photo display: %w", err)
	}
	asset.DisplayFileID, asset.DisplaySource = choice.FileID, choice.Source
	if err := invalidatePhotoVectorMembershipTx(ctx, tx, s.PostgresSchema != "", PhotoAsset{}, asset); err != nil {
		return PhotoAsset{}, err
	}
	if err := ValidatePhotoAssetPointers(asset, asset.Files); err != nil {
		return PhotoAsset{}, err
	}
	return asset, nil
}

// CreatePhotoAsset creates a singleton asset for one eligible node. A role and
// kind are optional only for callers that explicitly classify a RAW node.
func (s *Photos) CreatePhotoAsset(ctx context.Context, nodeID int64, role, kind string) (PhotoAsset, error) {
	if role != "" && !PhotoRoleValid(role) {
		return PhotoAsset{}, fmt.Errorf("%w: unknown create role %q", vaultrecord.ErrInvalidPhotoAsset, role)
	}
	if kind != "" && !photoKindValid(kind) {
		return PhotoAsset{}, fmt.Errorf("%w: unknown create kind %q", vaultrecord.ErrInvalidPhotoAsset, kind)
	}
	var result PhotoAsset
	err := s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		var err error
		result, err = s.createPhotoAssetWithReceiptTx(ctx, tx, nodeID, role, kind, "create")
		return err
	})
	if err != nil {
		return PhotoAsset{}, err
	}
	return result, nil
}

func (s *Photos) createPhotoAssetWithReceiptTx(ctx context.Context, tx *sql.Tx, nodeID int64, role, kind, operation string) (PhotoAsset, error) {
	result, err := s.photoAssetCreateTx(ctx, tx, nodeID, role, kind)
	if err != nil {
		return PhotoAsset{}, err
	}
	changes := photoAssetMemberChanges(PhotoAsset{}, result)
	if err := s.writePhotoReceiptTx(ctx, tx, photoReceipt{
		Operation: operation, AssetID: result.ID, AfterRevision: result.Revision,
		Before: PhotoAssetState(PhotoAsset{}, changes), After: PhotoAssetState(result, changes),
	}); err != nil {
		return PhotoAsset{}, err
	}
	return result, ValidatePhotoAssetGraph(ctx, tx, result.ID)
}

// photoMutation edits a loaded asset in place. It returns false for a
// canonical no-op, which keeps the revision and writes no receipt.
type photoMutation func(tx *sql.Tx, asset *PhotoAsset) (bool, error)

// mutatePhotoAssetTx applies one revisioned decision to an existing asset:
// check the revision, run the edit, recompute display, advance the revision
// once, write the receipt, and validate the asset's graph.
func (s *Photos) mutatePhotoAssetTx(ctx context.Context, tx *sql.Tx, assetID string, revision int64, operation string, edit photoMutation) (PhotoAsset, error) {
	asset, err := s.photoAssetForMutationTx(ctx, tx, assetID, revision, operation)
	if err != nil {
		return PhotoAsset{}, err
	}
	before := asset
	changed, err := edit(tx, &asset)
	if err != nil {
		return PhotoAsset{}, err
	}
	if !changed {
		return asset, nil
	}
	result, err := s.commitPhotoAssetTx(ctx, tx, before, asset, operation)
	if err != nil {
		return PhotoAsset{}, err
	}
	for _, file := range before.Files {
		if err := s.RefreshPhotoTimelineTx(ctx, tx, file.NodeID); err != nil {
			return PhotoAsset{}, err
		}
	}
	if err := s.RefreshPhotoAssetWorkTx(ctx, tx, result.ID); err != nil {
		return PhotoAsset{}, err
	}
	return result, ValidatePhotoAssetGraph(ctx, tx, result.ID)
}

func (s *Photos) mutatePhotoAsset(ctx context.Context, assetID string, revision int64, operation string, edit photoMutation) (PhotoAsset, error) {
	unlock, err := s.lockPhotoPublication(ctx, assetID)
	if err != nil {
		return PhotoAsset{}, err
	}
	defer unlock()
	var result PhotoAsset
	err = s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		var err error
		result, err = s.mutatePhotoAssetTx(ctx, tx, assetID, revision, operation, edit)
		return err
	})
	if err != nil {
		return PhotoAsset{}, err
	}
	return result, nil
}

// inheritPhotoDecisionsOnJoinTx copies the decisions of the file shown before
// to each RAW or image that just joined.
func (s *Photos) inheritPhotoDecisionsOnJoinTx(ctx context.Context, tx *sql.Tx, before PhotoAsset, after []PhotoFile) error {
	if before.DisplayFileID == nil {
		return nil
	}
	shown, ok := PhotoFileByID(after, *before.DisplayFileID)
	if !ok {
		return nil
	}
	for _, file := range after {
		if _, ok := PhotoFileByID(before.Files, file.ID); ok || !PhotoSidecarTargetRole(file.Role) {
			continue
		}
		if err := s.inheritPhotoAuthoredTx(ctx, tx, shown, file); err != nil {
			return err
		}
	}
	return nil
}

// commitPhotoAssetTx persists an edited asset: it reloads members, drops an
// override that no longer names a member, recomputes the display choice,
// advances the revision once, and records the before and after states.
func (s *Photos) commitPhotoAssetTx(ctx context.Context, tx *sql.Tx, before, asset PhotoAsset, operation string) (PhotoAsset, error) {
	files, err := loadPhotoFiles(ctx, tx, asset.ID)
	if err != nil {
		return PhotoAsset{}, err
	}
	if err := s.inheritPhotoDecisionsOnJoinTx(ctx, tx, before, files); err != nil {
		return PhotoAsset{}, err
	}
	asset.Files = files
	asset.Agreement = photoAgreement(files)
	if asset.DisplayOverrideFileID != nil {
		if _, ok := PhotoFileByID(files, *asset.DisplayOverrideFileID); !ok {
			asset.DisplayOverrideFileID = nil
		}
	}
	settings, err := PhotoSettingsTx(ctx, tx)
	if err != nil {
		return PhotoAsset{}, err
	}
	choice := SelectPhotoDisplay(files, settings.Preference, asset.DisplayOverrideFileID)
	asset.DisplayFileID, asset.DisplaySource = choice.FileID, choice.Source
	asset.Revision++
	if _, err := tx.ExecContext(ctx, `
		UPDATE photo_assets SET hidden_at=$1, excluded_at=$2, display_file_id=$3, display_override_file_id=$4,
			revision=$5, updated_at=$6 WHERE asset_id=$7`,
		nullablePhotoString(asset.HiddenAt), nullablePhotoString(asset.ExcludedAt), nullablePhotoString(asset.DisplayFileID),
		nullablePhotoString(asset.DisplayOverrideFileID), asset.Revision, corestore.NowRFC3339(), asset.ID); err != nil {
		return PhotoAsset{}, fmt.Errorf("updating photo asset %s: %w", asset.ID, err)
	}
	result, err := PhotoAssetByIDQuery(ctx, tx, asset.ID)
	if err != nil {
		return PhotoAsset{}, err
	}
	if err := invalidatePhotoVectorMembershipTx(ctx, tx, s.PostgresSchema != "", before, result); err != nil {
		return PhotoAsset{}, err
	}
	changes := photoAssetMemberChanges(before, result)
	if err := s.writePhotoReceiptTx(ctx, tx, photoReceipt{
		Operation: operation, AssetID: asset.ID, BeforeRevision: before.Revision,
		AfterRevision: result.Revision, Before: PhotoAssetState(before, changes),
		After: PhotoAssetState(result, changes),
	}); err != nil {
		return PhotoAsset{}, err
	}
	return result, nil
}

func (s *Photos) photoOwnershipError(ctx context.Context, tx *sql.Tx, owner string, conflict error) error {
	if _, err := s.photoAssetReadQuery(ctx, tx, owner); err != nil {
		return err
	}
	return conflict
}

func photoAssetOwningNodeTx(ctx context.Context, tx *sql.Tx, nodeID int64) (string, bool, error) {
	var assetID string
	err := tx.QueryRowContext(ctx, `SELECT asset_id FROM photo_files WHERE node_id=$1 AND asset_id IS NOT NULL`, nodeID).Scan(&assetID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("checking photo node ownership: %w", err)
	}
	return assetID, true, nil
}

// PromotePhotoNode creates an explicitly requested asset for a live file. An
// already-owned asset requires its current revision and clears exclusion; an
// unowned node starts at revision one without a prior asset revision.
func (s *Photos) PromotePhotoNode(ctx context.Context, nodeID int64, expectedRevision *int64, role, kind string) (PhotoAsset, error) {
	if expectedRevision != nil && *expectedRevision < 1 {
		return PhotoAsset{}, fmt.Errorf("%w: revision must be positive", corestore.ErrStaleRevision)
	}
	if role != "" && !PhotoRoleValid(role) {
		return PhotoAsset{}, fmt.Errorf("%w: unknown promote role %q", vaultrecord.ErrInvalidPhotoAsset, role)
	}
	if kind != "" && !photoKindValid(kind) {
		return PhotoAsset{}, fmt.Errorf("%w: unknown promote kind %q", vaultrecord.ErrInvalidPhotoAsset, kind)
	}
	var result PhotoAsset
	err := s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		ownedID, owned, err := photoAssetOwningNodeTx(ctx, tx, nodeID)
		if err != nil {
			return err
		}
		if !owned {
			if expectedRevision != nil {
				return fmt.Errorf("node %d does not own an asset at expected revision %d: %w", nodeID, *expectedRevision, corestore.ErrStaleRevision)
			}
			result, err = s.createPhotoAssetWithReceiptTx(ctx, tx, nodeID, role, kind, "promote")
			return err
		}
		if expectedRevision == nil {
			return s.photoOwnershipError(ctx, tx, ownedID, fmt.Errorf("node %d already belongs to asset %s and needs its revision: %w", nodeID, ownedID, corestore.ErrStaleRevision))
		}
		result, err = s.mutatePhotoAssetTx(ctx, tx, ownedID, *expectedRevision, "promote", func(tx *sql.Tx, asset *PhotoAsset) (bool, error) {
			for _, file := range asset.Files {
				if file.NodeID == nodeID && role != "" && file.Role != role {
					return false, fmt.Errorf("%w: existing member role is %s, requested %s", vaultrecord.ErrInvalidPhotoAsset, file.Role, role)
				}
			}
			if kind != "" && asset.Kind != kind {
				return false, fmt.Errorf("%w: existing asset kind is %s, requested %s", vaultrecord.ErrInvalidPhotoAsset, asset.Kind, kind)
			}
			if _, _, err := photoNodeForMutationTx(ctx, tx, nodeID); err != nil {
				return false, err
			}
			if asset.ExcludedAt == nil {
				return false, nil
			}
			asset.ExcludedAt = nil
			return true, nil
		})
		return err
	})
	if err != nil {
		return PhotoAsset{}, err
	}
	return result, nil
}

// AttachPhotoFile adds an ordinary node to an existing asset.
func (s *Photos) AttachPhotoFile(ctx context.Context, assetID string, revision, nodeID int64, role string, sidecar *string) (PhotoAsset, error) {
	if nodeID < 1 {
		return PhotoAsset{}, fmt.Errorf("%w: node_id must be positive", vaultrecord.ErrInvalidPhotoAsset)
	}
	if role != "" && !PhotoRoleValid(role) {
		return PhotoAsset{}, fmt.Errorf("%w: unknown role %q", vaultrecord.ErrInvalidPhotoAsset, role)
	}
	return s.mutatePhotoAsset(ctx, assetID, revision, "attach", func(tx *sql.Tx, asset *PhotoAsset) (bool, error) {
		node, facts, err := photoNodeForMutationTx(ctx, tx, nodeID)
		if err != nil {
			return false, err
		}
		if ownedID, owned, err := photoAssetOwningNodeTx(ctx, tx, nodeID); err != nil {
			return false, err
		} else if owned {
			return false, s.photoOwnershipError(ctx, tx, ownedID, fmt.Errorf("node %d belongs to asset %s: %w", nodeID, ownedID, corestore.ErrPhotoNodeOwned))
		}
		if role == "" {
			if !facts.Qualifies {
				return false, fmt.Errorf("node %d: %w", nodeID, corestore.ErrPhotoNodeNotEligible)
			}
			role = inferPhotoRole(facts)
		}
		if err := validatePhotoFileForAsset(asset.Kind, role, facts); err != nil {
			return false, err
		}
		if role == PhotoRoleSidecar {
			if sidecar == nil {
				return false, fmt.Errorf("%w: sidecar requires a RAW or image target", vaultrecord.ErrInvalidPhotoAsset)
			}
			target, ok := PhotoFileByID(asset.Files, *sidecar)
			if !ok {
				return false, fmt.Errorf("%w: sidecar target not found", vaultrecord.ErrInvalidPhotoAsset)
			}
			if !PhotoSidecarTargetRole(target.Role) {
				return false, fmt.Errorf("%w: sidecar target must be a same-asset RAW or image", vaultrecord.ErrInvalidPhotoAsset)
			}
		} else if sidecar != nil {
			return false, fmt.Errorf("%w: only sidecars may point to RAW or image files", vaultrecord.ErrInvalidPhotoAsset)
		}
		return true, s.InsertPhotoFileTx(ctx, tx, PhotoFile{
			AssetID: asset.ID, NodeID: node.ID, Role: role, SidecarOfID: sidecar, CreatedAt: corestore.NowRFC3339(),
		})
	})
}

// DetachPhotoFile removes one member. Dependent sidecars are removed only
// when ClearDependentSidecars is explicit; otherwise a photo source is refused.
func (s *Photos) DetachPhotoFile(ctx context.Context, assetID string, revision int64, fileID string, options PhotoDetachOptions) (PhotoAsset, error) {
	if fileID == "" {
		return PhotoAsset{}, fmt.Errorf("%w: file_id is required", vaultrecord.ErrInvalidPhotoAsset)
	}
	return s.mutatePhotoAsset(ctx, assetID, revision, "detach", func(tx *sql.Tx, asset *PhotoAsset) (bool, error) {
		file, ok := PhotoFileByID(asset.Files, fileID)
		if !ok {
			return false, corestore.ErrNotFound
		}
		if file.SidecarOfID != nil {
			if err := s.recordPhotoXMPDetachedTx(ctx, tx, *file.SidecarOfID, true); err != nil {
				return false, err
			}
		}
		if PhotoSidecarTargetRole(file.Role) {
			dependents := 0
			for _, member := range asset.Files {
				if member.SidecarOfID != nil && *member.SidecarOfID == fileID {
					dependents++
				}
			}
			if dependents > 0 && !options.ClearDependentSidecars {
				return false, fmt.Errorf("%w: photo source has dependent sidecars", vaultrecord.ErrInvalidPhotoAsset)
			}
			if dependents > 0 {
				if err := s.recordPhotoXMPDetachedTx(ctx, tx, fileID, true); err != nil {
					return false, err
				}
			}
			if _, err := tx.ExecContext(ctx, `UPDATE photo_files SET asset_id=NULL,sidecar_of_file_id=NULL WHERE asset_id=$1 AND sidecar_of_file_id=$2`, asset.ID, fileID); err != nil {
				return false, err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE photo_files SET asset_id=NULL,sidecar_of_file_id=NULL WHERE file_id=$1 AND asset_id=$2`, fileID, asset.ID); err != nil {
			return false, err
		}
		return true, nil
	})
}

// SetPhotoAssetExcluded sets or clears an asset's exclusion marker.
func (s *Photos) SetPhotoAssetExcluded(ctx context.Context, assetID string, revision int64, excluded bool) (PhotoAsset, error) {
	return s.mutatePhotoAsset(ctx, assetID, revision, "exclude", func(_ *sql.Tx, asset *PhotoAsset) (bool, error) {
		if (asset.ExcludedAt != nil) == excluded {
			return false, nil
		}
		asset.ExcludedAt = nil
		if excluded {
			asset.ExcludedAt = new(corestore.NowRFC3339())
		}
		return true, nil
	})
}

// SetPhotoDisplay sets an asset override. A nil file ID inherits the vault
// setting.
func (s *Photos) SetPhotoDisplay(ctx context.Context, assetID string, revision int64, override *string) (PhotoAsset, error) {
	return s.mutatePhotoAsset(ctx, assetID, revision, "display", func(_ *sql.Tx, asset *PhotoAsset) (bool, error) {
		if override != nil {
			file, ok := PhotoFileByID(asset.Files, *override)
			if !ok {
				return false, fmt.Errorf("%w: display override is not an asset member", vaultrecord.ErrInvalidPhotoAsset)
			}
			if file.Role == PhotoRoleSidecar {
				return false, fmt.Errorf("%w: sidecars cannot display", vaultrecord.ErrInvalidPhotoAsset)
			}
		}
		if equalPhotoOptional(asset.DisplayOverrideFileID, override) {
			return false, nil
		}
		asset.DisplayOverrideFileID = override
		return true, nil
	})
}

func PhotoFileByID(files []PhotoFile, id string) (PhotoFile, bool) {
	for _, file := range files {
		if file.ID == id {
			return file, true
		}
	}
	return PhotoFile{}, false
}

// PhotoSettingsUpdate keeps omitted overrides. Reset flags restore inheritance.
// An empty update resets the display preference.
type PhotoSettingsUpdate struct {
	BurstGapSeconds             *int
	Preference                  *string
	ResetPreference             bool
	BackupIntervalSeconds       *int64
	ResetBackupInterval         bool
	BackupKeepLast              *int
	ResetBackupKeepLast         bool
	HiddenUnlockLifetimeSeconds *int64
	ResetHiddenUnlockLifetime   bool
	ValidateSchedule            func(PhotoSettings) error
}

// SetPhotoSettings applies one update with one revision and receipt. Only
// preference changes recompute and validate the photo graph.
func (s *Photos) SetPhotoSettings(ctx context.Context, revision int64, update PhotoSettingsUpdate) (PhotoSettings, error) {
	if revision < 1 {
		return PhotoSettings{}, fmt.Errorf("%w: revision must be positive", corestore.ErrStaleRevision)
	}
	if update.ResetPreference && update.Preference != nil || update.ResetBackupInterval && update.BackupIntervalSeconds != nil || update.ResetBackupKeepLast && update.BackupKeepLast != nil || update.ResetHiddenUnlockLifetime && update.HiddenUnlockLifetimeSeconds != nil {
		return PhotoSettings{}, fmt.Errorf("%w: a setting cannot be set and reset together", vaultrecord.ErrInvalidPhotoAsset)
	}
	if gap := update.BurstGapSeconds; gap != nil && (*gap < 1 || *gap > 30) {
		return PhotoSettings{}, fmt.Errorf("%w: burst gap must be 1 to 30 seconds", vaultrecord.ErrInvalidPhotoAsset)
	}
	var result PhotoSettings
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		current, err := PhotoSettingsTx(ctx, tx)
		if err != nil {
			return err
		}
		if current.Revision != revision {
			return fmt.Errorf("photo settings at revision %d, expected %d: %w", current.Revision, revision, corestore.ErrStaleRevision)
		}
		next := current
		if update.BurstGapSeconds != nil {
			next.BurstGapSeconds = *update.BurstGapSeconds
		}
		if update.Preference != nil || update.ResetPreference || update.BurstGapSeconds == nil && update.BackupIntervalSeconds == nil && update.BackupKeepLast == nil && update.HiddenUnlockLifetimeSeconds == nil && !update.ResetBackupInterval && !update.ResetBackupKeepLast && !update.ResetHiddenUnlockLifetime {
			next.Preference = update.Preference
		}
		if update.BackupIntervalSeconds != nil || update.ResetBackupInterval {
			next.BackupIntervalSeconds = update.BackupIntervalSeconds
		}
		if update.BackupKeepLast != nil || update.ResetBackupKeepLast {
			next.BackupKeepLast = update.BackupKeepLast
		}
		if update.HiddenUnlockLifetimeSeconds != nil || update.ResetHiddenUnlockLifetime {
			next.HiddenUnlockLifetimeSeconds = update.HiddenUnlockLifetimeSeconds
		}
		if err := ValidatePhotoSettings(next); err != nil {
			return err
		}
		if update.ValidateSchedule != nil && (!equalPhotoOptional(current.BackupIntervalSeconds, next.BackupIntervalSeconds) || !equalPhotoOptional(current.BackupKeepLast, next.BackupKeepLast)) {
			if err := update.ValidateSchedule(next); err != nil {
				return err
			}
		}
		if next.BurstGapSeconds == current.BurstGapSeconds && equalPhotoOptional(current.Preference, next.Preference) && equalPhotoOptional(current.BackupIntervalSeconds, next.BackupIntervalSeconds) && equalPhotoOptional(current.BackupKeepLast, next.BackupKeepLast) && equalPhotoOptional(current.HiddenUnlockLifetimeSeconds, next.HiddenUnlockLifetimeSeconds) {
			result = current
			return nil
		}
		active, err := corestore.AuditAuthorityActiveTx(ctx, tx)
		if err != nil {
			return err
		}
		if active && !equalPhotoOptional(current.Preference, next.Preference) {
			return fmt.Errorf("%w: display preference cannot be changed in an audited vault; set the burst gap without a preference", corestore.ErrAuditMutationUnsupported)
		}
		priorBurst, err := audithistory.PhotoBurstSettingsTx(ctx, tx)
		if err != nil {
			return err
		}
		// Read assets before the new preference is visible; reads resolve the display choice.
		var assets []PhotoAsset
		if !equalPhotoOptional(current.Preference, next.Preference) {
			if assets, err = allPhotoAssetsTx(ctx, tx); err != nil {
				return err
			}
		}
		next.Revision, next.UpdatedAt = current.Revision+1, corestore.NowRFC3339()
		if _, err := tx.ExecContext(ctx, `INSERT INTO photo_library_settings(singleton,preference,revision,updated_at,burst_gap_seconds,backup_interval_seconds,backup_keep_last,hidden_unlock_lifetime_seconds) VALUES(1,$1,$2,$3,$4,$5,$6,$7) ON CONFLICT(singleton) DO UPDATE SET preference=excluded.preference,revision=excluded.revision,updated_at=excluded.updated_at,burst_gap_seconds=excluded.burst_gap_seconds,backup_interval_seconds=excluded.backup_interval_seconds,backup_keep_last=excluded.backup_keep_last,hidden_unlock_lifetime_seconds=excluded.hidden_unlock_lifetime_seconds`, nullablePhotoString(next.Preference), next.Revision, next.UpdatedAt, next.BurstGapSeconds, next.BackupIntervalSeconds, next.BackupKeepLast, next.HiddenUnlockLifetimeSeconds); err != nil {
			return err
		}
		if err := s.writePhotoReceiptTx(ctx, tx, photoReceipt{
			Operation: "settings", SettingsKey: "library", BeforeRevision: current.Revision,
			AfterRevision: next.Revision, Before: photoSettingsState(current),
			After: photoSettingsState(next),
		}); err != nil {
			return err
		}
		if err := s.AuditPhotoBurstTx(ctx, tx, priorBurst, nil); err != nil {
			return err
		}
		result = next
		if assets == nil {
			return nil
		}
		for _, asset := range assets {
			choice := SelectPhotoDisplay(asset.Files, next.Preference, asset.DisplayOverrideFileID)
			if equalPhotoOptional(asset.DisplayFileID, choice.FileID) {
				continue
			}
			if _, err := s.commitPhotoAssetTx(ctx, tx, asset, asset, "settings_recompute"); err != nil {
				return err
			}
			if err := s.RefreshPhotoAssetWorkTx(ctx, tx, asset.ID); err != nil {
				return err
			}
		}
		return validatePhotoGraph(ctx, tx, vaultrecord.CurrentStorageSchemaVersion)
	})
	if err != nil {
		return PhotoSettings{}, err
	}
	return result, nil
}

func allPhotoAssetsTx(ctx context.Context, tx *sql.Tx) ([]PhotoAsset, error) {
	rows, err := tx.QueryContext(ctx, `SELECT asset_id FROM photo_assets ORDER BY asset_id`)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close() //nolint:sqlclosecheck // close before returning the scan error.
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	assets := make([]PhotoAsset, 0, len(ids))
	for _, id := range ids {
		asset, err := PhotoAssetByIDQuery(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		assets = append(assets, asset)
	}
	return assets, nil
}
