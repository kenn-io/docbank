package photostore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"path"
	"reflect"
	"slices"
	"strings"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/vaultrecord"
	"go.kenn.io/kit/packstore"
)

const (
	PhotoXMPStateNone        = "none"
	PhotoXMPStatePending     = "pending"
	PhotoXMPStateSynced      = "synced"
	PhotoXMPStateConflict    = "conflict"
	PhotoXMPStateUnavailable = "unavailable"
	PhotoXMPStateInvalid     = "invalid"
)

// PhotoXMPKeywordsBit marks keywords beside the authored field bits in sync plans.
const PhotoXMPKeywordsBit vaultrecord.PhotoAuthoredFields = 1 << 7

const MaxPhotoXMPKeywords = corestore.MaxBatchTagTargets * 100

type PhotoXMPRow struct {
	Field   string `json:"field"`
	Catalog string `json:"catalog"`
	Sidecar string `json:"sidecar"`
}

// photoXMPRefusalReserve is the room a refusal needs beside the history it keeps: its
// fields and a reason of at most maxPhotoXMPReasonBytes. A receipt that is not itself a
// refusal stays that much under the limit, so recording a refusal never fails.
const (
	photoXMPRefusalReserve = 4 << 10
	maxPhotoXMPReasonBytes = 1 << 10
	// PhotoXMPRemovalReserve holds the largest removal record: three texts of control
	// characters that JSON writes as six bytes each, and its fixed fields.
	PhotoXMPRemovalReserve = 3*6*vaultrecord.MaxPhotoAuthoredTextBytes + 1<<10
)

// keepInherited carries the copy forward while it can still yield and the
// receipt has room for it. Losing it only turns a replacement into a conflict.
func (r *PhotoXMPReceipt) keepInherited(latest *PhotoXMPReceipt, revision int64) {
	if r.Inherited == nil && latest != nil {
		r.Inherited = latest.Inherited
	}
	if r.Inherited == nil {
		return
	}
	data, err := json.Marshal(*r, json.Deterministic(true))
	// The receipt's before state is "null".
	if r.yielding(revision) == 0 || err != nil || len("null")+len(data) > photoXMPReceiptLimit(*r) {
		r.Inherited = nil
	}
}

// photoXMPReceiptLimit is the size a receipt may reach. Any receipt that is not a refusal
// leaves room for a refusal and for the largest removal record a later detach can write.
func photoXMPReceiptLimit(after any) int {
	r, ok := after.(PhotoXMPReceipt)
	if ok && (r.State == PhotoXMPStateInvalid || r.State == PhotoXMPStateUnavailable) {
		return corestore.MaxBatchTagReceiptJSONBytes
	}
	limit := corestore.MaxBatchTagReceiptJSONBytes - photoXMPRefusalReserve - PhotoXMPRemovalReserve
	if ok && r.Removed != nil {
		removed, _ := json.Marshal(r.Removed, json.Deterministic(true)) //nolint:errchkjson // validation refuses text that JSON cannot hold
		limit += len(removed) + len(`,"removed":`)
	}
	return limit
}

// boundPhotoXMPReason cuts a refusal reason to a size every receipt has room for.
func boundPhotoXMPReason(reason string) string {
	if len(reason) <= maxPhotoXMPReasonBytes {
		return reason
	}
	return strings.ToValidUTF8(reason[:maxPhotoXMPReasonBytes], "")
}

// photoXMPFold is what the copies compared before a conflict left in the plan.
// A choice resumes from it, so it shows and acts on the same catalog; it is
// used only while the inputs still match its token, which a retryable failure keeps.
type photoXMPFold struct {
	Catalog   vaultrecord.PhotoAuthored    `json:"catalog"`
	Keywords  []string                     `json:"keywords"`
	Outside   []vaultrecord.PhotoXMPSource `json:"outside,omitzero"`
	Suppliers []string                     `json:"suppliers,omitzero"`
	Token     string                       `json:"token"`
}

// PhotoXMPRemoval records decisions when the last sidecar was removed.
type PhotoXMPRemoval struct {
	Catalog            vaultrecord.PhotoAuthored `json:"catalog"`
	KeywordFingerprint string                    `json:"keyword_fingerprint"`
}

type PhotoXMPReceipt struct {
	Version          int                             `json:"version"`
	FileID           string                          `json:"file_id"`
	NodeID           int64                           `json:"node_id"`
	Token            string                          `json:"token"`
	State            string                          `json:"state"`
	Reason           string                          `json:"reason,omitzero"`
	Conflicts        vaultrecord.PhotoAuthoredFields `json:"conflicts,omitzero"`
	ConflictValues   *vaultrecord.PhotoAuthored      `json:"conflict_values,omitzero"`
	ConflictKeywords []string                        `json:"conflict_keywords,omitzero"`
	// ConflictPath is the outside source whose version conflicts, empty for Docbank's own.
	ConflictPath string `json:"conflict_path,omitzero"`
	// ConflictFileID is the sidecar file the conflict compares; no other file adopts it.
	ConflictFileID string                    `json:"conflict_file_id,omitzero"`
	Fold           *photoXMPFold             `json:"fold,omitzero"`
	Sync           *vaultrecord.PhotoXMPSync `json:"sync,omitzero"`
	Removed        *PhotoXMPRemoval          `json:"removed,omitzero"`
	// Inherited is what the file copied when it joined a photo.
	Inherited *photoXMPInherited `json:"inherited,omitzero"`
}

type photoXMPInherited struct {
	// Revision is the one the copy left the file at.
	Revision int64                           `json:"revision"`
	Fields   vaultrecord.PhotoAuthoredFields `json:"fields"`
}

// yielding returns the copied fields the file's first outside XMP may
// replace: none once the file has changed or an outside XMP has been compared.
func (r *PhotoXMPReceipt) yielding(revision int64) vaultrecord.PhotoAuthoredFields {
	if r == nil || r.Inherited == nil || r.Inherited.Revision != revision || r.Sync != nil && len(r.Sync.Outside) > 0 {
		return 0
	}
	return r.Inherited.Fields
}

// unmarshalPhotoXMPReceipt decodes a receipt and refuses versions this build
// does not understand.
func unmarshalPhotoXMPReceipt(data []byte, r *PhotoXMPReceipt) error {
	if err := json.Unmarshal(data, r, json.RejectUnknownMembers(true)); err != nil {
		return fmt.Errorf("%w: decoding XMP receipt: %w", vaultrecord.ErrInvalidPhotoAsset, err)
	}
	if r.Version != 1 {
		return fmt.Errorf("%w: unsupported XMP receipt version %d", vaultrecord.ErrInvalidPhotoAsset, r.Version)
	}
	return nil
}

func DecodePhotoXMPReceipt(data []byte) (PhotoXMPReceipt, error) {
	var r PhotoXMPReceipt
	if len(data) > corestore.MaxBatchTagReceiptJSONBytes {
		return r, ErrPhotoEditReceiptLimit
	}
	if err := unmarshalPhotoXMPReceipt(data, &r); err != nil {
		return r, err
	}
	return r, validatePhotoXMPReceipt(r)
}

func validatePhotoXMPReceipt(r PhotoXMPReceipt) error {
	if corestore.ValidateUUIDv4(r.FileID) != nil || r.NodeID < 1 || len(r.Reason) > vaultrecord.MaxPhotoAuthoredTextBytes {
		return vaultrecord.ErrInvalidPhotoAsset
	}
	if !validPhotoXMPReceiptState(r.State) || r.State == PhotoXMPStateSynced && r.Sync == nil {
		return vaultrecord.ErrInvalidPhotoAsset
	}
	if err := validatePhotoXMPConflictReceipt(r); err != nil {
		return err
	}
	if r.Removed != nil && (vaultrecord.ValidatePhotoAuthored(r.Removed.Catalog) != nil || processingstore.ValidateCatalogSHA256(r.Removed.KeywordFingerprint, "removed keyword fingerprint") != nil) {
		return vaultrecord.ErrInvalidPhotoAsset
	}
	if r.Sync != nil {
		return validatePhotoXMPSync(*r.Sync)
	}
	return nil
}

func validPhotoXMPReceiptState(state string) bool {
	switch state {
	case PhotoXMPStateNone, PhotoXMPStatePending, PhotoXMPStateSynced, PhotoXMPStateConflict, PhotoXMPStateUnavailable, PhotoXMPStateInvalid:
		return true
	}
	return false
}

func validatePhotoXMPConflictReceipt(r PhotoXMPReceipt) error {
	conflict := r.Conflicts != 0
	if conflict != (r.ConflictValues != nil) || r.State == PhotoXMPStateConflict && !conflict {
		return vaultrecord.ErrInvalidPhotoAsset
	}
	if r.Conflicts&^(vaultrecord.PhotoConfirmedAll|PhotoXMPKeywordsBit) != 0 || r.ConflictPath != "" && !conflict || conflict && corestore.ValidateUUIDv4(r.ConflictFileID) != nil {
		return vaultrecord.ErrInvalidPhotoAsset
	}
	if r.Fold != nil && (!conflict || validatePhotoXMPFold(*r.Fold) != nil) {
		return vaultrecord.ErrInvalidPhotoAsset
	}
	if r.ConflictValues != nil && (vaultrecord.ValidatePhotoAuthoredValues(*r.ConflictValues) != nil || r.Conflicts&PhotoXMPKeywordsBit != 0 && ValidatePhotoXMPKeywords(r.ConflictKeywords) != nil) {
		return vaultrecord.ErrInvalidPhotoAsset
	}
	return nil
}

func validatePhotoXMPSync(sync vaultrecord.PhotoXMPSync) error {
	if validatePhotoXMPSnapshots(&sync.Settled, sync.Outside) != nil {
		return vaultrecord.ErrInvalidPhotoAsset
	}
	if sync.Settled.VersionID != sync.Sidecar.VersionID || sync.Sidecar.NodeID < 1 || corestore.ValidateUUIDv4(sync.Sidecar.FileID) != nil || corestore.ValidateUUIDv4(sync.Sidecar.VersionID) != nil {
		return vaultrecord.ErrInvalidPhotoAsset
	}
	if sync.ImportReceiptID != "" && corestore.ValidateUUIDv4(sync.ImportReceiptID) != nil || sync.WrittenVersion != "" && corestore.ValidateUUIDv4(sync.WrittenVersion) != nil {
		return vaultrecord.ErrInvalidPhotoAsset
	}
	return nil
}

// validatePhotoXMPSnapshots checks the settled snapshot, when there is one, and every source's.
func validatePhotoXMPSnapshots(settled *vaultrecord.PhotoXMPSnapshot, outside []vaultrecord.PhotoXMPSource) error {
	snapshots := []*vaultrecord.PhotoXMPSnapshot{}
	if settled != nil {
		snapshots = append(snapshots, settled)
	}
	paths := map[string]bool{}
	for i := range outside {
		path := outside[i].Path
		if path == "" || paths[path] {
			return vaultrecord.ErrInvalidPhotoAsset
		}
		paths[path] = true
		snapshots = append(snapshots, &outside[i].PhotoXMPSnapshot)
	}
	for _, s := range snapshots {
		if _, err := packstore.ParseHash(s.Digest); err != nil || corestore.ValidateUUIDv4(s.VersionID) != nil || s.SourceOrientation < 1 || s.SourceOrientation > 8 {
			return vaultrecord.ErrInvalidPhotoAsset
		}
		if vaultrecord.ValidatePhotoAuthored(s.Catalog) != nil || ValidatePhotoXMPKeywords(s.Keywords) != nil || validatePhotoXMPPacket(s.Packet) != nil {
			return vaultrecord.ErrInvalidPhotoAsset
		}
	}
	return nil
}

func validatePhotoXMPFold(f photoXMPFold) error {
	if vaultrecord.ValidatePhotoAuthored(f.Catalog) != nil || ValidatePhotoXMPKeywords(f.Keywords) != nil || slices.ContainsFunc(f.Suppliers, func(id string) bool { return corestore.ValidateUUIDv4(id) != nil }) {
		return vaultrecord.ErrInvalidPhotoAsset
	}
	return validatePhotoXMPSnapshots(nil, f.Outside)
}

func ValidatePhotoXMPKeywords(names []string) error {
	if names == nil || len(names) > MaxPhotoXMPKeywords || !slices.Equal(names, vaultrecord.PhotoXMPKeywords(names)) {
		return vaultrecord.ErrInvalidPhotoAsset
	}
	for _, name := range names {
		if len(name) > vaultrecord.MaxPhotoAuthoredTextBytes {
			return fmt.Errorf("XMP keyword exceeds %d UTF-8 bytes", vaultrecord.MaxPhotoAuthoredTextBytes)
		}
		canonical, err := vaultrecord.NormalizeTagName(name)
		if err != nil || canonical != name {
			return vaultrecord.ErrInvalidPhotoAsset
		}
		if err := vaultrecord.ValidatePhotoXMPText("keyword", name); err != nil {
			return err
		}
	}
	data, err := json.Marshal(names)
	if err != nil || len(data) > document.MaxSourceMetadataValueBytes {
		return fmt.Errorf("XMP keywords exceed %d encoded bytes", document.MaxSourceMetadataValueBytes)
	}
	return nil
}

// PhotoXMPChangedFields includes confirmation-only decisions, such as an explicit clear.
func PhotoXMPChangedFields(a, b vaultrecord.PhotoAuthored) vaultrecord.PhotoAuthoredFields {
	var mask vaultrecord.PhotoAuthoredFields
	for _, field := range vaultrecord.PhotoAuthoredFieldList {
		if !field.SameState(&a, &b) {
			mask |= field.Bit
		}
	}
	return mask
}

// PhotoXMPOrientation composes an EXIF orientation with a clockwise rotation.
func PhotoXMPOrientation(source, rotation int) int {
	clockwise := [9]int{0, 6, 7, 8, 5, 2, 3, 4, 1}
	if source < 1 || source > 8 {
		return 0
	}
	for range rotation / 90 {
		source = clockwise[source]
	}
	return source
}

// PhotoXMPState is the sync status of one original.
type PhotoXMPState struct {
	State           string        `json:"state" enum:"none,synced,pending,conflict,unavailable,invalid"`
	Reason          string        `json:"reason,omitzero"`
	Rows            []PhotoXMPRow `json:"rows,omitzero"`
	ConflictID      string        `json:"conflict_id,omitzero"`
	ImportReceiptID string        `json:"import_receipt_id,omitzero" doc:"The sidecar import that Undo can still reverse."`
}

// PhotoXMPCandidatesSQL: Candidate discovery narrows the shared view to assets queued by schema triggers.
const PhotoXMPCandidatesSQL = `photo_xmp_unsettled u CROSS JOIN photo_xmp_inputs f ON f.asset_id=u.asset_id`

func validatePhotoXMPPacket(p vaultrecord.PhotoXMPPacket) error {
	if (p.Present|p.Ignored)&^(vaultrecord.PhotoConfirmedAll|PhotoXMPKeywordsBit) != 0 || !p.Confirmed.Valid() {
		return vaultrecord.ErrInvalidPhotoAsset
	}
	return validatePhotoXMPPacketValues(p)
}

func validatePhotoXMPPacketValues(p vaultrecord.PhotoXMPPacket) error {
	if vaultrecord.ValidatePhotoAuthoredValues(p.PhotoAuthored) != nil || ValidatePhotoXMPKeywords(p.Keywords) != nil {
		return vaultrecord.ErrInvalidPhotoAsset
	}
	if p.Orientation < 0 || p.Orientation > 8 || p.Rotation != nil && !slices.Contains([]int{0, 90, 180, 270}, *p.Rotation) {
		return vaultrecord.ErrInvalidPhotoAsset
	}
	return nil
}

func (s *Photos) photoXMPStateTx(ctx context.Context, tx *sql.Tx, f PhotoFile, undo bool) (PhotoXMPState, error) {
	w, err := s.LoadPhotoXMPWorkTx(ctx, tx, f.ID)
	if err != nil {
		return PhotoXMPState{}, err
	}
	if w.receiptErr {
		return PhotoXMPState{State: PhotoXMPStateUnavailable, Reason: photoXMPReceiptReason}, nil
	}
	latest, receiptID := w.Receipt, w.receiptID
	r := PhotoXMPState{State: PhotoXMPStateNone}
	if latest != nil {
		r.State, r.Reason = latest.State, latest.Reason
	}
	eligible := w.eligible
	if eligible && !w.settled {
		r.State, r.Reason = PhotoXMPStatePending, ""
		if !w.extracted {
			r.Reason = photoXMPExtractionReason
		}
	}
	if latest != nil && latest.State == PhotoXMPStatePending && r.Reason == "" {
		r.Reason = latest.Reason
	}
	if w.Conflicts != 0 {
		r.Rows, r.ConflictID = w.conflictRows(), receiptID
	}
	if !undo || latest == nil || latest.Sync == nil || latest.Sync.ImportReceiptID == "" {
		return r, nil
	}
	imported, err := LoadPhotoAuthoredReceipt(ctx, tx, latest.Sync.ImportReceiptID)
	if errors.Is(err, corestore.ErrNotFound) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	for _, fence := range imported.KeywordNodes {
		node, err := corestore.NodeByIDQuery(ctx, tx, fence.NodeID)
		if err != nil {
			return r, err
		}
		if node.Revision != fence.AfterRevision {
			return r, nil
		}
	}
	for _, after := range imported.After {
		if after.FileID == f.ID && after.Revision == f.Revision {
			r.ImportReceiptID = imported.ReceiptID
		}
	}
	return r, nil
}

// PhotoXMPSidecar is a live packet attached to an original.
type PhotoXMPSidecar struct {
	FileID  string
	Node    corestore.Node
	audited bool
}

// PhotoXMPWork holds every input of one original's sync decision. Publication
// reloads it in its own transaction and refuses a plan made from other inputs.
type PhotoXMPWork struct {
	Original           PhotoFile
	Node               corestore.Node
	Keywords           []string
	KeywordFingerprint string
	Orientation        int
	// ClaimExtension is the delivered original's extension, which a new sidecar claims.
	ClaimExtension string
	Sidecar        *PhotoXMPSidecar
	History        *vaultrecord.PhotoXMPSync
	Removal        *PhotoXMPRemoval
	Conflicts      vaultrecord.PhotoAuthoredFields
	ConflictPath   string
	// Heads are the outside sources with a version the receipt has not seen,
	// oldest observation first.
	Heads []PhotoXMPHead

	inherited vaultrecord.PhotoAuthoredFields
	// fold is what the copies before the open conflict left, while its inputs are unchanged.
	fold                         *photoXMPFold
	token                        string
	receiptID                    string
	settled, extracted, eligible bool
	occupied                     bool
	keywordError                 string
	auditActive, audited         bool
	members, sidecars            int
	Receipt                      *PhotoXMPReceipt `json:"-"`
	receiptErr                   bool
}

func (s *Photos) LoadPhotoXMPWorkTx(ctx context.Context, tx corestore.MetadataQuerier, id string) (PhotoXMPWork, error) {
	receiptTable, receiptFile := s.PhotoXMPReceiptLookupSQL()
	d := corestore.MetadataJSONDialect{Postgres: s.PostgresSchema != ""}
	f, err := PhotoFileByIDQuery(ctx, tx, id)
	if err != nil {
		return PhotoXMPWork{}, err
	}
	n, err := corestore.NodeByIDQuery(ctx, tx, f.NodeID)
	if err != nil {
		return PhotoXMPWork{}, err
	}
	w := PhotoXMPWork{Original: f, Node: n}
	if !PhotoSidecarTargetRole(f.Role) || f.AssetID == "" {
		return w, nil
	}
	var pending bool
	err = tx.QueryRowContext(ctx, `SELECT token,extracted,eligible,pending,orientation,members,occupied,audit_active,audited
 FROM photo_xmp_inputs WHERE file_id=$1`, id).Scan(
		&w.token, &w.extracted, &w.eligible, &pending, &w.Orientation, &w.members, &w.occupied, &w.auditActive, &w.audited)
	if err != nil {
		return w, err
	}
	var data []byte
	err = tx.QueryRowContext(ctx, `SELECT after_json,receipt_id FROM `+receiptTable+` WHERE operation='xmp_sync' AND `+receiptFile+`=$1`, f.ID).Scan(&data, &w.receiptID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return w, err
	}
	if err == nil {
		receipt, err := DecodePhotoXMPReceipt(data)
		w.Receipt, w.receiptErr = &receipt, err != nil
	}
	w.settled = !pending
	sc := new(PhotoXMPSidecar)
	sc.Node, err = corestore.ScanNode(tx.QueryRowContext(ctx, `SELECT `+corestore.NodeCols+`,sf.file_id,EXISTS(SELECT 1 FROM audit_memberships WHERE node_id=n.id), (SELECT count(*) FROM photo_files cf JOIN nodes cn ON cn.id=cf.node_id WHERE cf.sidecar_of_file_id=sf.sidecar_of_file_id AND cf.asset_id=sf.asset_id AND cn.trashed_at IS NULL) FROM `+corestore.NodeFrom+` JOIN photo_files sf ON sf.node_id=n.id WHERE sf.sidecar_of_file_id=$1 AND sf.asset_id=$2
 ORDER BY n.trashed_at IS NOT NULL,sf.file_id=COALESCE((SELECT `+d.Text(d.ReceiptColumn(""), "sync.sidecar.file_id")+` FROM `+receiptTable+` WHERE operation='xmp_sync' AND `+receiptFile+`=$3), '') DESC,n.id LIMIT 1`, f.ID, f.AssetID, f.ID), &sc.FileID, &sc.audited, &w.sidecars)
	if err == nil {
		if sc.Node.TrashedAt == nil {
			w.Sidecar = sc
		}
	} else if !errors.Is(err, corestore.ErrNotFound) {
		return w, err
	}
	if w.Sidecar == nil {
		if w.ClaimExtension, err = s.PhotoDeliveredExtensionTx(ctx, tx, f, n); err != nil {
			return w, err
		}
	}

	w.Keywords, w.KeywordFingerprint, err = PhotoKeywordNames(ctx, tx, n.ID)
	if err != nil && !errors.Is(err, bundle.ErrLimit) {
		return w, err
	}
	if err == nil {
		err = ValidatePhotoXMPKeywords(w.Keywords)
	}
	if err != nil {
		w.Keywords, w.keywordError = []string{}, err.Error()
	}
	if w.Receipt != nil {
		w.Removal = w.Receipt.Removed
		w.inherited = w.Receipt.yielding(f.Revision)
		w = w.openConflict()
		if w.Receipt.Sync != nil && (w.Sidecar == nil || w.Receipt.Sync.Sidecar.FileID == w.Sidecar.FileID) {
			w.History = w.Receipt.Sync
		}
	}
	return w, nil
}

// PhotoDeliveredExtensionTx is the extension of the name checkout delivers an original under.
func (s *Photos) PhotoDeliveredExtensionTx(ctx context.Context, q corestore.MetadataQuerier, f PhotoFile, n corestore.Node) (string, error) {
	assets, err := json.Marshal([]string{f.AssetID})
	if err != nil {
		return "", err
	}
	sources, err := s.photoSourcesTx(ctx, q, string(assets), true)
	return strings.TrimPrefix(path.Ext(photoDeliveredName(sources, f.ID, n.Name)), "."), err
}

// openConflict adopts the receipt's choice binding and fold when the sidecar is the file
// the conflict compares, or none is attached.
func (w PhotoXMPWork) openConflict() PhotoXMPWork {
	if r := w.Receipt; w.Sidecar == nil || w.Sidecar.FileID == r.ConflictFileID {
		w.Conflicts, w.ConflictPath, w.fold = r.Conflicts, r.ConflictPath, w.foldFor(r.Fold)
	}
	return w
}

// foldFor returns the fold while the inputs still match the token it was made against.
func (w PhotoXMPWork) foldFor(f *photoXMPFold) *photoXMPFold {
	if w.Sidecar != nil && f != nil && f.Token == w.token {
		return f
	}
	return nil
}

// catalog is what a choice acts on: the catalog after the copies compared so far.
func (w PhotoXMPWork) catalog() (vaultrecord.PhotoAuthored, []string) {
	if w.fold != nil {
		return w.fold.Catalog, w.fold.Keywords
	}
	return w.Original.Authored(), w.Keywords
}

// outside lists the sources' packets, as the compared copies left them.
func (w PhotoXMPWork) outside() []vaultrecord.PhotoXMPSource {
	switch {
	case w.fold != nil:
		return w.fold.Outside
	case w.History != nil:
		return w.History.Outside
	}
	return nil
}

func (w PhotoXMPWork) conflictRows() []PhotoXMPRow {
	catalog, keywords := w.catalog()
	return PhotoXMPConflictRows(catalog, keywords, vaultrecord.PhotoXMPPacket{PhotoAuthored: *w.Receipt.ConflictValues, Keywords: w.Receipt.ConflictKeywords}, w.Receipt.Conflicts)
}

// loadPhotoXMPSyncWorkTx also lists the sources a sync must compare; status
// does not need them.
func (s *Photos) loadPhotoXMPSyncWorkTx(ctx context.Context, tx *sql.Tx, id string) (w PhotoXMPWork, err error) {
	if w, err = s.LoadPhotoXMPWorkTx(ctx, tx, id); err == nil && w.Sidecar != nil {
		w.Heads, err = s.photoXMPHeadsTx(ctx, tx, w)
	}
	return
}

func photoXMPSourceIndex(entries []vaultrecord.PhotoXMPSource, path string) int {
	return slices.IndexFunc(entries, func(s vaultrecord.PhotoXMPSource) bool { return s.Path == path })
}

const (
	photoXMPExtractionReason = "Source metadata has not been extracted. If the source bytes are missing, restore them. Extraction and XMP sync retry automatically."
	photoXMPReceiptReason    = "The saved XMP sync receipt could not be read."
	photoXMPOccupiedReason   = "The sidecar name is already occupied. Rename or trash that file to resume sync."
)

// classify decides every outcome that needs no sidecar bytes. Pending means
// the worker must read and merge the packet; an empty state waits for
// extraction.
func (w PhotoXMPWork) classify() (string, string) {
	r := w.Receipt
	catalogUnchanged := w.Removal != nil && w.Original.Authored() == w.Removal.Catalog && w.KeywordFingerprint == w.Removal.KeywordFingerprint
	switch {
	case !w.eligible:
		return PhotoXMPStateNone, ""
	case w.Sidecar == nil && r != nil && r.Conflicts != 0:
		return PhotoXMPStateUnavailable, "The conflicting sidecar is detached or trashed. Restore or reattach it to choose."
	case w.Sidecar == nil && (r == nil || r.Sync == nil) && w.Original.Authored().Confirmed == 0 && len(w.Keywords) == 0 && w.keywordError == "":
		return PhotoXMPStateNone, ""
	case w.Sidecar == nil && catalogUnchanged:
		// The person removed the sidecar Docbank last synced; a later decision reopens sync.
		return PhotoXMPStateNone, ""
	case w.auditActive && !w.audited:
		return PhotoXMPStateUnavailable, "The photo is outside the active audit scope."
	case w.auditActive && w.Sidecar == nil:
		return PhotoXMPStateUnavailable, "Audit authority blocks creating a sidecar attachment."
	case w.auditActive && !w.Sidecar.audited:
		return PhotoXMPStateUnavailable, "The sidecar is outside the active audit scope."
	case w.sidecars > 1:
		return PhotoXMPStateInvalid, "More than one XMP sidecar is attached to this original. Detach or trash all but one to resume sync."
	case w.keywordError != "":
		return PhotoXMPStateInvalid, "Catalog keywords: " + w.keywordError + ". Shorten or remove keywords to resume sync."
	case !w.extracted:
		return "", photoXMPExtractionReason
	case w.Sidecar == nil && w.members >= PhotoMaxFiles:
		return PhotoXMPStateInvalid, "This photo has 256 members. Detach a member so sync can create a sidecar."
	case w.Sidecar == nil && w.occupied:
		return PhotoXMPStateInvalid, photoXMPOccupiedReason
	}
	return PhotoXMPStatePending, ""
}

// ClassifyPhotoXMP settles an unsettled original that needs no sidecar bytes
// and reports whether the worker must still merge it.
func (s *Photos) ClassifyPhotoXMP(ctx context.Context, id string) (w PhotoXMPWork, run bool, err error) {
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		w, err = s.resumeDetachedPhotoXMPTx(ctx, tx, id)
		if err != nil || !w.eligible || w.settled || w.receiptErr {
			return err
		}
		state, reason := w.classify()
		if run = state == PhotoXMPStatePending; run || state == "" {
			return nil
		}
		outcome := PhotoXMPReceipt{State: state, Reason: reason}
		return s.SettlePhotoXMPTx(ctx, tx, w, outcome)
	})
	return
}

// resumeDetachedPhotoXMPTx reuses a generated sidecar when a later edit reopens
// sync and that original's detached file still occupies the generated name.
func (s *Photos) resumeDetachedPhotoXMPTx(ctx context.Context, tx *sql.Tx, id string) (PhotoXMPWork, error) {
	w, err := s.loadPhotoXMPSyncWorkTx(ctx, tx, id)
	if err != nil || w.settled || w.receiptErr || w.Removal == nil || w.History == nil {
		return w, err
	}
	if _, reason := w.classify(); reason != photoXMPOccupiedReason {
		return w, nil
	}
	sidecar := w.History.Sidecar
	var detached bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM photo_files f JOIN nodes n ON n.id=f.node_id
 WHERE f.file_id=$1 AND n.id=$2 AND f.asset_id IS NULL AND n.trashed_at IS NULL
 AND n.parent_id=$3 AND n.name=$4 AND EXISTS(SELECT 1 FROM provenance p JOIN ingests i ON i.id=p.ingest_id
 WHERE p.node_id=n.id AND i.source_kind=$5 AND p.original_path=$6))`,
		sidecar.FileID, sidecar.NodeID, w.Node.ParentID, w.Node.Name+".xmp", corestore.StoredString(s.PostgresSchema != "", vaultrecord.CallerSuppliedSourceKindPrefix+"photo-xmp"), corestore.StoredString(s.PostgresSchema != "", "docbank:xmp:"+w.Original.ID)).Scan(&detached)
	if err != nil || !detached {
		return w, err
	}
	before, err := PhotoAssetByIDQuery(ctx, tx, w.Original.AssetID)
	if err != nil {
		return w, err
	}
	if err := s.InsertPhotoFileTx(ctx, tx, PhotoFile{AssetID: before.ID, NodeID: sidecar.NodeID, Role: PhotoRoleSidecar, SidecarOfID: &w.Original.ID}); err != nil {
		return w, err
	}
	if _, err := s.commitPhotoAssetTx(ctx, tx, before, before, "attach"); err != nil {
		return w, err
	}
	if err := ValidatePhotoAssetGraph(ctx, tx, before.ID); err != nil {
		return w, err
	}
	return s.loadPhotoXMPSyncWorkTx(ctx, tx, id)
}

// SettlePhotoXMPTx records the outcome atomically.
func (s *Photos) SettlePhotoXMPTx(ctx context.Context, tx *sql.Tx, w PhotoXMPWork, outcome PhotoXMPReceipt) error {
	if w.receiptErr {
		return vaultrecord.ErrInvalidPhotoAsset
	}
	outcome.Version, outcome.FileID, outcome.NodeID = 1, w.Original.ID, w.Original.NodeID
	if latest := w.Receipt; latest != nil {
		if outcome.Sync == nil {
			outcome.Sync = latest.Sync
		}
		if outcome.Removed == nil && outcome.State != PhotoXMPStateSynced {
			outcome.Removed = latest.Removed
		}
		if latest.Conflicts != 0 && outcome.State != PhotoXMPStateSynced && outcome.State != PhotoXMPStateConflict {
			outcome.Conflicts, outcome.ConflictKeywords, outcome.ConflictValues, outcome.ConflictPath, outcome.ConflictFileID, outcome.Fold = latest.Conflicts, latest.ConflictKeywords, latest.ConflictValues, latest.ConflictPath, latest.ConflictFileID, latest.Fold
		}
	}
	// Imports and new versions change the inputs inside this same transaction.
	var revision int64
	if err := tx.QueryRowContext(ctx, `SELECT token,(SELECT revision FROM photo_files WHERE file_id=$1) FROM photo_xmp_inputs WHERE file_id=$1`, w.Original.ID).Scan(&outcome.Token, &revision); err != nil {
		return err
	}
	if outcome.State == PhotoXMPStatePending {
		outcome.Token = ""
	}
	outcome.keepInherited(w.Receipt, revision)
	if reflect.DeepEqual(w.Receipt, &outcome) {
		return nil
	}
	if err := s.deletePhotoXMPReceiptTx(ctx, tx, w.Original.ID); err != nil {
		return err
	}
	if err := s.writePhotoReceiptTx(ctx, tx, photoReceipt{AssetID: w.Original.AssetID, Operation: "xmp_sync", AfterRevision: 1, After: outcome}); err != nil {
		return err
	}
	return s.RefreshPhotoAssetWorkTx(ctx, tx, w.Original.AssetID)
}

func (s *Photos) deletePhotoXMPReceiptTx(ctx context.Context, tx *sql.Tx, fileID string) error {
	receiptTable, receiptFile := s.PhotoXMPReceiptLookupSQL()
	_, err := tx.ExecContext(ctx, `DELETE FROM `+receiptTable+` WHERE operation='xmp_sync' AND `+receiptFile+`=$1`, fileID)
	return err
}

// PhotoXMPConflict loads a recorded conflict for a person's choice.
func (s *Photos) PhotoXMPConflict(ctx context.Context, id, conflictID string) (w PhotoXMPWork, err error) {
	err = s.WithReadTx(ctx, func(tx *sql.Tx) error {
		w, err = s.loadPhotoXMPSyncWorkTx(ctx, tx, id)
		if errors.Is(err, corestore.ErrNotFound) || err == nil && w.Original.AssetID == "" {
			return corestore.ErrStaleRevision
		}
		if err != nil {
			return err
		}
		if err := s.photoAuthoredAccessTx(ctx, tx, w.Original.AssetID); err != nil {
			return err
		}
		return w.conflict(conflictID)
	})
	return
}

func (w PhotoXMPWork) conflict(id string) error {
	if !w.eligible || !w.settled || w.Receipt == nil || w.Receipt.State != PhotoXMPStateConflict || w.receiptID != id {
		return corestore.ErrStaleRevision
	}
	return nil
}

// The queue is keyed by asset, so a cursor seeks it and a page reads only the assets it returns.
const photoXMPTargetsQuery = `SELECT f.file_id,f.node_id,f.asset_id FROM ` + PhotoXMPCandidatesSQL + `
 WHERE u.asset_id>=$1 AND f.eligible AND f.pending AND f.extracted AND (f.asset_id>$1 OR f.file_id>$2)
 ORDER BY u.asset_id,f.file_id LIMIT $3`

// PhotoXMPTargetsAfter pages unsettled originals in the daemon's existing pages;
// after is a PhotoSidecarTarget's Cursor, or empty for the first page.
func (s *Photos) PhotoXMPTargetsAfter(ctx context.Context, after string, limit int) ([]PhotoSidecarTarget, error) {
	if limit < 1 || limit > corestore.MaxBatchTagTargets {
		return nil, vaultrecord.ErrInvalidPhotoAsset
	}
	assetID, fileID, _ := strings.Cut(after, "|")
	result := []PhotoSidecarTarget{}
	query := photoXMPTargetsQuery
	if s.PostgresSchema != "" {
		// SQLite's CROSS JOIN fixes the candidate queue as the outer loop.
		// PostgreSQL uses its ordinary JOIN spelling and planner.
		query = strings.Replace(query, "CROSS JOIN", "JOIN", 1)
	}
	err := corestore.QueryRows(ctx, s.DB, query, []any{assetID, fileID, limit}, func(rows *sql.Rows) error {
		var t PhotoSidecarTarget
		if err := rows.Scan(&t.FileID, &t.NodeID, &t.AssetID); err != nil {
			return err
		}
		result = append(result, t)
		return nil
	})
	return result, err
}

type PhotoSidecarTarget struct {
	FileID  string
	NodeID  int64
	AssetID string
}

// Cursor orders targets by asset, then original.
func (t PhotoSidecarTarget) Cursor() string { return t.AssetID + "|" + t.FileID }

// photoXMPRemembersTx reports whether an original has decisions, keywords, or a
// sync receipt to remember; any other has nothing to record at removal.
func (s *Photos) photoXMPRemembersTx(ctx context.Context, tx *sql.Tx, fileID string) (remembers bool, err error) {
	receiptTable, receiptFile := s.PhotoXMPReceiptLookupSQL()
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM photo_files f WHERE f.file_id=$1 AND f.asset_id IS NOT NULL AND (f.confirmed_fields<>0
 OR EXISTS(SELECT 1 FROM node_tags t WHERE t.node_id=f.node_id)
 OR EXISTS(SELECT 1 FROM `+receiptTable+` WHERE operation='xmp_sync' AND `+receiptFile+`=f.file_id)))`, fileID).Scan(&remembers)
	return
}

// recordPhotoXMPDetachedTx captures decisions at removal, so later edits reopen
// sync even when the worker never saw the attached packet.
// Detach captures before membership changes; trash records only after the last live sidecar disappears.
func (s *Photos) recordPhotoXMPDetachedTx(ctx context.Context, tx *sql.Tx, fileID string, beforeDetach bool) error {
	if remembers, err := s.photoXMPRemembersTx(ctx, tx, fileID); err != nil || !remembers {
		return err
	}
	w, err := s.LoadPhotoXMPWorkTx(ctx, tx, fileID)
	if err != nil || w.Sidecar != nil && !beforeDetach || w.Original.AssetID == "" {
		return err
	}
	state := PhotoXMPStateNone
	if w.Receipt != nil && w.Receipt.Conflicts != 0 {
		state = PhotoXMPStateUnavailable
	}
	outcome := PhotoXMPReceipt{State: state, Removed: &PhotoXMPRemoval{Catalog: w.Original.Authored(), KeywordFingerprint: w.KeywordFingerprint}}
	return s.SettlePhotoXMPTx(ctx, tx, w, outcome)
}

// recordPhotoXMPInheritedTx remembers the fields the file copied, along with any
// an earlier copy left yielding at the revision the file had before this one.
func (s *Photos) recordPhotoXMPInheritedTx(ctx context.Context, tx *sql.Tx, before PhotoFile, fields vaultrecord.PhotoAuthoredFields) error {
	w, err := s.LoadPhotoXMPWorkTx(ctx, tx, before.ID)
	if err != nil || w.receiptErr {
		return err
	}
	copied := &photoXMPInherited{Revision: w.Original.Revision, Fields: fields | w.Receipt.yielding(before.Revision)}
	return s.SettlePhotoXMPTx(ctx, tx, w, PhotoXMPReceipt{State: PhotoXMPStatePending, Inherited: copied})
}

// PhotoXMPConflictRows derives display values; receipts retain semantic keys only.
func PhotoXMPConflictRows(catalog vaultrecord.PhotoAuthored, keywords []string, sidecar vaultrecord.PhotoXMPPacket, mask vaultrecord.PhotoAuthoredFields) []PhotoXMPRow {
	rows := []PhotoXMPRow{}
	for _, field := range vaultrecord.PhotoAuthoredFieldList {
		if mask&field.Bit == 0 {
			continue
		}
		rows = append(rows, PhotoXMPRow{Field: strings.ToUpper(field.Name[:1]) + field.Name[1:], Catalog: field.Text(&catalog), Sidecar: field.Text(&sidecar.PhotoAuthored)})
	}
	if mask&PhotoXMPKeywordsBit != 0 {
		rows = append(rows, PhotoXMPRow{Field: "Keywords", Catalog: quotedPhotoXMPKeywords(keywords), Sidecar: quotedPhotoXMPKeywords(sidecar.Keywords)})
	}
	return rows
}

// quotedPhotoXMPKeywords keeps one keyword holding a comma apart from two keywords.
// strconv.Quote would escape the joiners that some scripts and emoji need.
func quotedPhotoXMPKeywords(keywords []string) string {
	escape := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	quoted := make([]string, len(keywords))
	for i, keyword := range keywords {
		quoted[i] = `"` + escape.Replace(keyword) + `"`
	}
	return strings.Join(quoted, ", ")
}

// PhotoXMPReceiptLookupSQL preserves SQLite's required partial-index hint and
// uses PostgreSQL's projected expression index for the same file lookup.
func (s *Photos) PhotoXMPReceiptLookupSQL() (table, file string) {
	if s.PostgresSchema != "" {
		return "photo_change_receipts", "(query_json::jsonb ->> 'file_id')"
	}
	return "photo_change_receipts INDEXED BY photo_change_receipts_xmp_file", "CAST(json_extract(after_json,'$.file_id') AS TEXT)"
}
