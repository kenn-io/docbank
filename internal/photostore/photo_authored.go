package photostore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func (f PhotoFile) Authored() vaultrecord.PhotoAuthored {
	return vaultrecord.PhotoAuthored{FlagOwner: f.flagOwner, Confirmed: f.Confirmed, Rating: f.Rating, Flag: f.Flag, Label: f.Label, Caption: f.Caption, Creator: f.Creator, Copyright: f.Copyright, Rotation: f.Rotation}
}

// PhotoAuthoredText returns a stored decision's text for a single authored field.
func PhotoAuthoredText(v vaultrecord.PhotoAuthored, bit vaultrecord.PhotoAuthoredFields) string {
	for _, field := range vaultrecord.PhotoAuthoredFieldList {
		if field.Bit == bit {
			return field.Text(&v)
		}
	}
	return ""
}

type PhotoAuthoredTarget struct {
	FileID   string
	Revision int64
	Patch    vaultrecord.PhotoAuthoredPatch
	// restore replaces the values and confirmation mask instead of applying Patch; undo uses it.
	restore *vaultrecord.PhotoAuthored
}

type PhotoAuthoredReceipt struct {
	ReceiptID       string                                 `json:"receipt_id" doc:"Empty for a no-op, with empty before and after arrays; no receipt is created."`
	Before          []vaultrecord.PhotoAuthoredSnapshot    `json:"before"`
	After           []vaultrecord.PhotoAuthoredSnapshot    `json:"after"`
	UndoOf          string                                 `json:"undo_of,omitzero"`
	Sidecar         *vaultrecord.PhotoSidecarProvenance    `json:"sidecar,omitzero"`
	Keywords        []PhotoKeywordDelta                    `json:"keywords,omitzero"`
	KeywordNodes    []PhotoKeywordNode                     `json:"keyword_nodes,omitzero"`
	Representatives []auditstore.PhotoRepresentativeChange `json:"representatives,omitzero"`
}

type PhotoAuthoredReceiptAfter struct {
	ReceiptID       string                                 `json:"receipt_id"`
	After           []vaultrecord.PhotoAuthoredSnapshot    `json:"after"`
	UndoOf          string                                 `json:"undo_of,omitzero"`
	Sidecar         *vaultrecord.PhotoSidecarProvenance    `json:"sidecar,omitzero"`
	Keywords        []PhotoKeywordDelta                    `json:"keywords,omitzero"`
	KeywordNodes    []PhotoKeywordNode                     `json:"keyword_nodes,omitzero"`
	Representatives []auditstore.PhotoRepresentativeChange `json:"representatives,omitzero"`
}

func (r PhotoAuthoredReceipt) AfterState() PhotoAuthoredReceiptAfter {
	return PhotoAuthoredReceiptAfter{r.ReceiptID, r.After, r.UndoOf, r.Sidecar, r.Keywords, r.KeywordNodes, r.Representatives}
}

const maxPhotoAuthoredReceiptJSONBytes = 2 << 20

// SetPhotoEditReceiptLimitForTest overrides the sidecar photo edit receipt
// byte limit for tests.
func (s *Photos) SetPhotoEditReceiptLimitForTest(limit int) {
	s.photoEditReceiptMaxBytes = limit
}

// photoAuthoredReceiptLimit keeps XMP imports bounded independently of large stack decisions.
func photoAuthoredReceiptLimit(sidecar *vaultrecord.PhotoSidecarProvenance) int {
	if sidecar != nil {
		return corestore.MaxBatchTagReceiptJSONBytes
	}
	return maxPhotoAuthoredReceiptJSONBytes
}

// checkPhotoAuthoredReceiptSize applies the store's sidecar receipt override.
func (s *Photos) checkPhotoAuthoredReceiptSize(r PhotoAuthoredReceipt) error {
	limit := photoAuthoredReceiptLimit(r.Sidecar)
	if r.Sidecar != nil && s.photoEditReceiptMaxBytes > 0 {
		limit = s.photoEditReceiptMaxBytes
	}
	return checkPhotoAuthoredReceiptSizeWithLimit(r, limit)
}

func checkPhotoAuthoredReceiptSizeWithLimit(r PhotoAuthoredReceipt, limit int) error {
	before, after := slices.Clone(r.Before), slices.Clone(r.After)
	for i := range before {
		before[i].Revision = math.MaxInt64
		after[i].Revision = math.MaxInt64
	}
	const id = "00000000-0000-4000-8000-000000000000"
	// Reserve revision digits and receipt references equally for an edit and its inverse.
	state := PhotoAuthoredReceiptAfter{id, after, id, &vaultrecord.PhotoSidecarProvenance{NodeID: math.MaxInt64, VersionID: id, FileID: id}, r.Keywords, slices.Clone(r.KeywordNodes), slices.Clone(r.Representatives)}
	for i := range state.KeywordNodes {
		state.KeywordNodes[i].AfterRevision = math.MaxInt64
	}
	rank := int64(math.MaxInt64)
	for i := range state.Representatives {
		state.Representatives[i] = auditstore.PhotoRepresentativeChange{AssetID: r.Representatives[i].AssetID, BeforeRevision: math.MaxInt64, AfterRevision: math.MaxInt64, Before: &rank, After: &rank}
	}
	b, err := json.Marshal(before, json.Deterministic(true))
	if err != nil {
		return err
	}
	a, err := json.Marshal(state, json.Deterministic(true))
	if err != nil {
		return err
	}
	if len(b)+len(a) > limit {
		return ErrPhotoEditReceiptLimit
	}
	return nil
}

func DecodePhotoAuthoredReceipt(beforeJSON, afterJSON []byte, id string) (PhotoAuthoredReceipt, error) {
	var r PhotoAuthoredReceipt
	if len(beforeJSON)+len(afterJSON) > maxPhotoAuthoredReceiptJSONBytes {
		return r, vaultrecord.ErrInvalidPhotoAsset
	}
	var after PhotoAuthoredReceiptAfter
	if err := json.Unmarshal(afterJSON, &after, json.RejectUnknownMembers(true)); err != nil {
		return r, err
	}
	r = PhotoAuthoredReceipt{ReceiptID: after.ReceiptID, After: after.After, UndoOf: after.UndoOf, Sidecar: after.Sidecar, Keywords: after.Keywords, KeywordNodes: after.KeywordNodes, Representatives: after.Representatives}
	if err := json.Unmarshal(beforeJSON, &r.Before, json.RejectUnknownMembers(true)); err != nil {
		return r, err
	}
	if err := validatePhotoAuthoredReceipt(r, id); err != nil {
		return r, err
	}
	canonicalBefore, err := json.Marshal(r.Before, json.Deterministic(true))
	if err != nil {
		return r, err
	}
	canonicalAfter, err := json.Marshal(r.AfterState(), json.Deterministic(true))
	if err != nil {
		return r, err
	}
	values := []jsontext.Value{jsontext.Value(beforeJSON).Clone(), jsontext.Value(afterJSON).Clone(), canonicalBefore, canonicalAfter}
	for i := range values {
		if err := values[i].Canonicalize(jsontext.CanonicalizeRawInts(false)); err != nil {
			return r, err
		}
	}
	if len(beforeJSON)+len(afterJSON) > photoAuthoredReceiptLimit(r.Sidecar) || !bytes.Equal(values[0], values[2]) || !bytes.Equal(values[1], values[3]) {
		return r, vaultrecord.ErrInvalidPhotoAsset
	}
	return r, nil
}

func photoAgreement(files []PhotoFile) map[string]bool {
	result := make(map[string]bool, len(vaultrecord.PhotoAuthoredFieldList))
	for _, field := range vaultrecord.PhotoAuthoredFieldList {
		result[field.Name] = true
	}
	var first *vaultrecord.PhotoAuthored
	for _, f := range files {
		if f.Role == PhotoRoleSidecar {
			continue
		}
		v := f.Authored()
		if first == nil {
			first = &v
			continue
		}
		for _, field := range vaultrecord.PhotoAuthoredFieldList {
			result[field.Name] = result[field.Name] && field.Equal(&v, first)
		}
	}
	return result
}

// photoFileLookupColumns matches scanPhotoFile and reads a file without an asset as an empty asset ID.
const photoFileLookupColumns = `file_id,COALESCE(asset_id,''),node_id,role,sidecar_of_file_id,created_at,revision,rating,flag,label,caption,creator,copyright,rotation,confirmed_fields,flag_owner` + photoFileMediaType

func PhotoFileByIDQuery(ctx context.Context, q corestore.MetadataQuerier, id string) (PhotoFile, error) {
	f, err := scanPhotoFile(q.QueryRowContext(ctx, `SELECT `+photoFileLookupColumns+` FROM photo_files WHERE file_id=$1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return f, corestore.ErrNotFound
	}
	return f, err
}

// photoAuthoredApply configures applyPhotoAuthoredValuesTx.
type photoAuthoredApply struct {
	undoOf  string
	sidecar *vaultrecord.PhotoSidecarProvenance
	// force keeps unchanged targets in the receipt and advances the revision of
	// every target whose asset has another changed target.
	force bool
	// loaded supplies already-checked files and nodes. Files read from the
	// database are added to it, and written node revisions are refreshed in it.
	loaded      map[string]PhotoAuthoredLoaded
	returnFlags bool
}

func (s *Photos) applyPhotoAuthoredValuesTx(ctx context.Context, tx *sql.Tx, targets []PhotoAuthoredTarget, opts photoAuthoredApply) (PhotoAuthoredReceipt, error) {
	result := PhotoAuthoredReceipt{UndoOf: opts.undoOf, Sidecar: opts.sidecar, Before: []vaultrecord.PhotoAuthoredSnapshot{}, After: []vaultrecord.PhotoAuthoredSnapshot{}}
	if len(targets) < 1 {
		return result, vaultrecord.ErrInvalidPhotoAsset
	}
	nodes, err := s.planPhotoAuthoredTx(ctx, tx, targets, opts, &result)
	if err != nil {
		return result, err
	}
	if len(result.After) == 0 {
		return PhotoAuthoredReceipt{Before: []vaultrecord.PhotoAuthoredSnapshot{}, After: []vaultrecord.PhotoAuthoredSnapshot{}}, nil
	}
	id, err := corestore.NewUUIDv4()
	if err != nil {
		return result, err
	}
	result.ReceiptID = id
	if err := s.writePhotoAuthoredValuesTx(ctx, tx, result, nodes, opts.loaded); err != nil {
		return result, err
	}
	return result, nil
}

// planPhotoAuthoredTx appends each target's before and after snapshot to result
// in file ID order and returns the matching nodes.
func (s *Photos) planPhotoAuthoredTx(ctx context.Context, tx *sql.Tx, targets []PhotoAuthoredTarget, opts photoAuthoredApply, result *PhotoAuthoredReceipt) ([]corestore.Node, error) {
	targets = slices.Clone(targets)
	slices.SortFunc(targets, func(a, b PhotoAuthoredTarget) int { return strings.Compare(a.FileID, b.FileID) })
	nodes := []corestore.Node{}
	assets := []string{}
	changedAssets := map[string]bool{}
	for i, t := range targets {
		if corestore.ValidateUUIDv4(t.FileID) != nil || t.Revision < 1 || i > 0 && targets[i-1].FileID == t.FileID {
			return nodes, vaultrecord.ErrInvalidPhotoAsset
		}
		f, node, err := s.loadPhotoAuthoredTargetTx(ctx, tx, t.FileID, opts)
		if err != nil {
			return nodes, err
		}
		v, err := photoAuthoredTargetValues(t, f, node)
		if err != nil {
			return nodes, err
		}
		if opts.returnFlags && (v.Flag != f.Flag || f.Confirmed&vaultrecord.PhotoConfirmedFlag == 0 || f.flagOwner != "") {
			v.FlagOwner = "return"
		}
		if v == f.Authored() && !opts.force {
			continue
		}
		if f.Revision == math.MaxInt64 || node.Revision == math.MaxInt64 {
			return nodes, vaultrecord.ErrInvalidPhotoAsset
		}
		before := vaultrecord.PhotoAuthoredSnapshot{FileID: f.ID, NodeID: f.NodeID, Revision: f.Revision, Values: f.Authored()}
		after := before
		if v != f.Authored() {
			after.Revision++
		}
		after.Values = v
		result.Before = append(result.Before, before)
		result.After = append(result.After, after)
		assets = append(assets, f.AssetID)
		if after.Revision != before.Revision {
			changedAssets[f.AssetID] = true
		}
		nodes = append(nodes, node)
	}
	if opts.force && photoAuthoredChanged(*result) {
		for i := range result.After {
			if result.After[i].Revision == result.Before[i].Revision && assets[i] != "" && changedAssets[assets[i]] {
				result.After[i].Revision++
			}
		}
	}
	return nodes, nil
}

func (s *Photos) loadPhotoAuthoredTargetTx(ctx context.Context, tx *sql.Tx, fileID string, opts photoAuthoredApply) (PhotoFile, corestore.Node, error) {
	if snapshot, ok := opts.loaded[fileID]; ok {
		return snapshot.file, snapshot.node, nil
	}
	f, err := PhotoFileByIDQuery(ctx, tx, fileID)
	if err != nil {
		return f, corestore.Node{}, err
	}
	node, err := corestore.NodeByIDQuery(ctx, tx, f.NodeID)
	if err != nil {
		return f, node, err
	}
	if opts.sidecar == nil && f.AssetID != "" {
		if err := s.photoAuthoredAccessTx(ctx, tx, f.AssetID); err != nil {
			return f, node, err
		}
	}
	if opts.loaded != nil {
		opts.loaded[f.ID] = PhotoAuthoredLoaded{f, node}
	}
	return f, node, nil
}

// photoAuthoredTargetValues returns the values target t gives file f after
// checking that f is a current, live, editable member.
func photoAuthoredTargetValues(t PhotoAuthoredTarget, f PhotoFile, node corestore.Node) (vaultrecord.PhotoAuthored, error) {
	if f.Revision != t.Revision {
		return vaultrecord.PhotoAuthored{}, corestore.ErrStaleRevision
	}
	if f.Role == PhotoRoleSidecar {
		return vaultrecord.PhotoAuthored{}, vaultrecord.ErrInvalidPhotoAsset
	}
	if node.TrashedAt != nil {
		return vaultrecord.PhotoAuthored{}, corestore.ErrNotFound
	}
	var v vaultrecord.PhotoAuthored
	if t.restore != nil {
		v = *t.restore
	} else {
		v = t.Patch.Apply(f.Authored())
	}

	if t.restore == nil {
		if err := t.Patch.ValidateText(); err != nil {
			return v, err
		}
	}
	return v, vaultrecord.ValidatePhotoAuthored(v)
}

// writePhotoAuthoredValuesTx stores each changed snapshot in result and audits it.
func (s *Photos) writePhotoAuthoredValuesTx(ctx context.Context, tx *sql.Tx, result PhotoAuthoredReceipt, nodes []corestore.Node, loaded map[string]PhotoAuthoredLoaded) error {
	active, err := corestore.AuditAuthorityActiveTx(ctx, tx)
	if err != nil {
		return err
	}
	now := corestore.NowRFC3339()
	for i, a := range result.After {
		v := a.Values
		if a.Revision == result.Before[i].Revision {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE photo_files SET revision=$1,rating=$2,flag=$3,label=$4,caption=$5,creator=$6,copyright=$7,rotation=$8,confirmed_fields=$9,flag_owner=$10 WHERE file_id=$11`, a.Revision, v.Rating, v.Flag, v.Label, v.Caption, v.Creator, v.Copyright, v.Rotation, v.Confirmed, v.FlagOwner, a.FileID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE nodes SET revision=revision+1,modified_at=$1 WHERE id=$2`, now, a.NodeID); err != nil {
			return err
		}
		if err := s.RefreshNodePhotoWorkTx(ctx, tx, nodes[i], nil); err != nil {
			return err
		}
		if snapshot, ok := loaded[a.FileID]; ok {
			snapshot.node.Revision++
			snapshot.node.ModifiedAt = now
			loaded[a.FileID] = snapshot
		}
		if active {
			if err := s.PersistPhotoAuthoredAuditTx(ctx, tx, nodes[i], result.Before[i], a, now); err != nil {
				return err
			}
		}
	}
	return nil
}

// persistPhotoRepresentativeReceiptTx records a choice that changes no file.
func (s *Photos) persistPhotoRepresentativeReceiptTx(ctx context.Context, tx *sql.Tx, result PhotoAuthoredReceipt) (PhotoAuthoredReceipt, error) {
	result.Before, result.After = []vaultrecord.PhotoAuthoredSnapshot{}, []vaultrecord.PhotoAuthoredSnapshot{}
	var err error
	if result.ReceiptID, err = corestore.NewUUIDv4(); err != nil {
		return result, err
	}
	if err := s.checkPhotoAuthoredReceiptSize(result); err != nil {
		return result, err
	}
	return result, s.persistPhotoAuthoredReceiptTx(ctx, tx, result)
}

func (s *Photos) persistPhotoAuthoredReceiptTx(ctx context.Context, tx *sql.Tx, result PhotoAuthoredReceipt) error {
	operation := "authored"
	if result.UndoOf != "" {
		operation = "authored_undo"
	}
	if result.Sidecar != nil {
		operation = "authored_sidecar"
	}
	return s.writePhotoReceiptTx(ctx, tx, photoReceipt{ReceiptID: result.ReceiptID, Operation: operation, BeforeRevision: 0, AfterRevision: 1, Before: result.Before, After: result.AfterState()})
}

// inheritPhotoAuthoredTx gives target the source's decisions for the fields it
// has none of. A RAW or image yields them to its first XMP sidecar.
func (s *Photos) inheritPhotoAuthoredTx(ctx context.Context, tx *sql.Tx, source, target PhotoFile) error {
	missing := source.Confirmed &^ target.Confirmed
	if missing == 0 {
		return nil
	}
	values := vaultrecord.PhotoXMPOverlay(target.Authored(), source.Authored(), missing)
	if missing&vaultrecord.PhotoConfirmedFlag != 0 {
		values.FlagOwner = source.flagOwner
	}
	node, err := corestore.NodeByIDQuery(ctx, tx, target.NodeID)
	if err != nil {
		return err
	}
	// Supplying the file as loaded lets an import into a locked hidden photo through.
	if _, err := s.applyPhotoAuthoredValuesTx(ctx, tx, []PhotoAuthoredTarget{{FileID: target.ID, Revision: target.Revision, restore: &values}},
		photoAuthoredApply{loaded: map[string]PhotoAuthoredLoaded{target.ID: {target, node}}}); err != nil {
		return err
	}
	if !PhotoSidecarTargetRole(target.Role) {
		return nil
	}
	return s.recordPhotoXMPInheritedTx(ctx, tx, target, missing)
}

// photoAuthoredAccessTx keeps a person's edits and undo of hidden photos behind the unlock session.
func (s *Photos) photoAuthoredAccessTx(ctx context.Context, tx *sql.Tx, assetID string) error {
	var hidden bool
	if err := tx.QueryRowContext(ctx, `SELECT hidden_at IS NOT NULL FROM photo_assets WHERE asset_id=$1`, assetID).Scan(&hidden); err != nil {
		return fmt.Errorf("reading hidden state of photo asset %s: %w", assetID, err)
	}
	if !hidden {
		return nil
	}
	_, err := s.HiddenSession(ctx, tx)
	return err
}

func (s *Photos) UndoPhotoAuthored(ctx context.Context, id string) (PhotoAuthoredReceipt, error) {
	var result PhotoAuthoredReceipt
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		receipt, err := LoadPhotoAuthoredReceipt(ctx, tx, id)
		if err != nil {
			return err
		}
		for _, fence := range receipt.KeywordNodes {
			node, err := corestore.NodeByIDQuery(ctx, tx, fence.NodeID)
			if err != nil {
				return err
			}
			if node.Revision != fence.AfterRevision {
				return corestore.ErrStaleRevision
			}
		}
		targets := make([]PhotoAuthoredTarget, len(receipt.After))
		for i, a := range receipt.After {
			targets[i] = PhotoAuthoredTarget{FileID: a.FileID, Revision: a.Revision, restore: &receipt.Before[i].Values}
		}
		loaded := map[string]PhotoAuthoredLoaded{}
		result = PhotoAuthoredReceipt{UndoOf: id, Before: []vaultrecord.PhotoAuthoredSnapshot{}, After: []vaultrecord.PhotoAuthoredSnapshot{}}
		if len(targets) > 0 {
			result, err = s.applyPhotoAuthoredValuesTx(ctx, tx, targets, photoAuthoredApply{undoOf: id, force: true, loaded: loaded})
			if err != nil {
				return err
			}
		}
		priorBurst, err := audithistory.PhotoBurstSettingsTx(ctx, tx)
		if err != nil {
			return err
		}
		// A representative choice returns only while its asset still has the revision the choice wrote.
		for _, change := range receipt.Representatives {
			if err := s.photoAuthoredAccessTx(ctx, tx, change.AssetID); err != nil {
				return err
			}
			restored, err := s.setPhotoRepresentativeTx(ctx, tx, change.AssetID, change.AfterRevision, change.Before)
			if err != nil {
				return err
			}
			result.Representatives = append(result.Representatives, restored)
		}
		if err := s.AuditPhotoBurstTx(ctx, tx, priorBurst, result.Representatives); err != nil {
			return err
		}
		if result.ReceiptID == "" && len(result.Representatives) > 0 {
			if result.ReceiptID, err = corestore.NewUUIDv4(); err != nil {
				return err
			}
		}
		changes := slices.Clone(receipt.Keywords)
		for i := range changes {
			changes[i].Before, changes[i].After = changes[i].After, changes[i].Before
		}
		nodes := map[int64]corestore.Node{}
		for _, snapshot := range loaded {
			nodes[snapshot.node.ID] = snapshot.node
		}
		plan := PhotoKeywordPlan{Changes: changes, States: map[string]PhotoKeywordState{}}
		for group := range photoKeywordGroups(changes) {
			tagID := group[0].TagID
			tagTargets := make([]corestore.BatchTagTarget, 0, len(group))
			for _, change := range group {
				node := nodes[change.NodeID]
				tagTargets = append(tagTargets, corestore.BatchTagTarget{NodeID: node.ID, Revision: node.Revision})
			}
			states, err := corestore.LoadBatchTagTargetsTx(ctx, tx, tagID, tagTargets)
			if err != nil {
				return err
			}
			tag, err := corestore.TagByIDQuery(ctx, tx, tagID)
			if errors.Is(err, corestore.ErrNotFound) {
				return fmt.Errorf("keyword no longer exists; reload metadata before undoing: %w", corestore.ErrStaleRevision)
			}
			if err != nil {
				return err
			}
			plan.States[tagID] = PhotoKeywordState{tag, states}
		}
		return s.ApplyPhotoKeywordsTx(ctx, tx, &result, plan, nodes)
	})
	return result, err
}

func LoadPhotoAuthoredReceipt(ctx context.Context, q corestore.MetadataQuerier, id string) (PhotoAuthoredReceipt, error) {
	var encoded []byte
	var before []byte
	var operation string
	err := q.QueryRowContext(ctx, `SELECT operation,before_json,after_json FROM photo_change_receipts WHERE receipt_id=$1`, id).Scan(&operation, &before, &encoded)
	if errors.Is(err, sql.ErrNoRows) {
		return PhotoAuthoredReceipt{}, corestore.ErrNotFound
	}
	if err != nil {
		return PhotoAuthoredReceipt{}, err
	}
	if !slices.Contains([]string{"authored", "authored_undo", "authored_sidecar"}, operation) {
		return PhotoAuthoredReceipt{}, vaultrecord.ErrInvalidPhotoAsset
	}
	return DecodePhotoAuthoredReceipt(before, encoded, id)
}

func validatePhotoAuthoredReceipt(r PhotoAuthoredReceipt, id string) error {
	if r.ReceiptID != id || corestore.ValidateUUIDv4(id) != nil || len(r.Before) < 1 && len(r.Representatives) == 0 || len(r.Before) > MaxPhotoStackTargets || len(r.Before) != len(r.After) || r.UndoOf != "" && corestore.ValidateUUIDv4(r.UndoOf) != nil {
		return vaultrecord.ErrInvalidPhotoAsset
	}
	if r.Sidecar != nil && (r.Sidecar.NodeID < 1 || corestore.ValidateUUIDv4(r.Sidecar.VersionID) != nil || corestore.ValidateUUIDv4(r.Sidecar.FileID) != nil || r.UndoOf != "") {
		return vaultrecord.ErrInvalidPhotoAsset
	}
	if err := validatePhotoKeywords(r); err != nil {
		return err
	}
	if len(r.Representatives) > MaxPhotoStackFrames || r.Sidecar != nil && len(r.Representatives) > 0 {
		return vaultrecord.ErrInvalidPhotoAsset
	}
	for i, change := range r.Representatives {
		if corestore.ValidateUUIDv4(change.AssetID) != nil || i > 0 && r.Representatives[i-1].AssetID >= change.AssetID || change.BeforeRevision < 1 || change.AfterRevision != change.BeforeRevision+1 ||
			change.Before != nil && *change.Before < 1 || change.After != nil && *change.After < 1 || (change.Before == nil) == (change.After == nil) && (change.Before == nil || *change.Before == *change.After) {
			return vaultrecord.ErrInvalidPhotoAsset
		}
	}
	keywordNodes := make(map[int64]bool, len(r.KeywordNodes))
	for _, fence := range r.KeywordNodes {
		keywordNodes[fence.NodeID] = true
	}
	for i, b := range r.Before {
		a := r.After[i]
		if corestore.ValidateUUIDv4(b.FileID) != nil || b.NodeID < 1 || b.Revision < 1 || b.Revision == math.MaxInt64 || a.FileID != b.FileID || a.NodeID != b.NodeID || (a.Revision != b.Revision+1 && (a.Revision != b.Revision || a.Values != b.Values || !keywordNodes[b.NodeID])) || i > 0 && r.Before[i-1].FileID >= b.FileID {
			return vaultrecord.ErrInvalidPhotoAsset
		}
		if err := vaultrecord.ValidatePhotoAuthored(b.Values); err != nil {
			return err
		}
		if err := vaultrecord.ValidatePhotoAuthored(a.Values); err != nil {
			return err
		}
	}
	return checkPhotoAuthoredReceiptSizeWithLimit(r, photoAuthoredReceiptLimit(r.Sidecar))
}

func ValidatePhotoXMPAuthored(v vaultrecord.PhotoAuthored) error {
	for _, field := range []struct{ name, text string }{{"caption", v.Caption}, {"creator", v.Creator}, {"copyright", v.Copyright}} {
		if err := vaultrecord.ValidatePhotoXMPText(field.name, field.text); err != nil {
			return err
		}
	}
	return nil
}
