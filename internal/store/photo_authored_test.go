package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"

	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func TestPhotoAuthoredReceiptShapeValidation(t *testing.T) {
	t.Parallel()
	const id = "40000000-0000-4000-8000-000000000001"
	before := vaultrecord.PhotoAuthoredSnapshot{FileID: id, NodeID: 1<<53 + 1, Revision: 1}
	after := before
	after.Revision++
	r := photostore.PhotoAuthoredReceipt{ReceiptID: id, Before: []vaultrecord.PhotoAuthoredSnapshot{before}, After: []vaultrecord.PhotoAuthoredSnapshot{after}}
	beforeJSON, err := json.Marshal(r.Before, json.Deterministic(true))
	require.NoError(t, err)
	afterJSON, err := json.Marshal(r.AfterState(), json.Deterministic(true))
	require.NoError(t, err)
	_, err = photostore.DecodePhotoAuthoredReceipt(beforeJSON, afterJSON, id)
	require.NoError(t, err)
	var beforeFields []map[string]jsontext.Value
	var afterFields map[string]jsontext.Value
	require.NoError(t, json.Unmarshal(beforeJSON, &beforeFields))
	require.NoError(t, json.Unmarshal(afterJSON, &afterFields))
	reorderedBefore, err := json.Marshal(beforeFields, json.Deterministic(true), jsontext.ReorderRawObjects(true), jsontext.Multiline(true))
	require.NoError(t, err)
	reorderedAfter, err := json.Marshal(afterFields, json.Deterministic(true), jsontext.ReorderRawObjects(true), jsontext.Multiline(true))
	require.NoError(t, err)
	reorderedAfter = bytes.ReplaceAll(reorderedAfter, []byte(`"rating"`), []byte(`"rat\u0069ng"`))
	decoded, err := photostore.DecodePhotoAuthoredReceipt(reorderedBefore, reorderedAfter, id)
	require.NoError(t, err)
	assert.Equal(t, r, decoded)
	type testCase struct {
		name        string
		receipt     photostore.PhotoAuthoredReceipt
		side, field string
		null, valid bool
	}
	var cases []testCase
	for _, side := range []string{"before", "after"} {
		for _, field := range []string{"values", "rating"} {
			for _, null := range []bool{false, true} {
				cases = append(cases, testCase{name: fmt.Sprintf("%s/%s/null=%t", side, field, null), receipt: r, side: side, field: field, null: null})
			}
		}
	}
	file := vaultrecord.PhotoAuthoredSnapshot{FileID: id, NodeID: 1, Revision: 2}
	for _, mode := range []string{"unchanged", "fence only", "delta only", "other node", "sidecar", "keyword"} {
		receipt := photostore.PhotoAuthoredReceipt{ReceiptID: id, Before: []vaultrecord.PhotoAuthoredSnapshot{file}, After: []vaultrecord.PhotoAuthoredSnapshot{file}}
		if mode != "unchanged" && mode != "delta only" {
			receipt.KeywordNodes = []photostore.PhotoKeywordNode{{NodeID: 1, AfterRevision: 3}}
		}
		if mode != "unchanged" && mode != "fence only" {
			receipt.Keywords = []photostore.PhotoKeywordDelta{{NodeID: 1, TagID: id, Before: false, After: true}}
		}
		if mode == "other node" {
			receipt.KeywordNodes[0].NodeID = 2
			receipt.Keywords[0].NodeID = 2
		}
		if mode == "sidecar" {
			receipt.Sidecar = &vaultrecord.PhotoSidecarProvenance{NodeID: 2, VersionID: id, FileID: "40000000-0000-4000-8000-000000000002"}
		}
		cases = append(cases, testCase{name: mode, receipt: receipt, valid: mode == "keyword" || mode == "sidecar"})
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			b, err := json.Marshal(test.receipt.Before, json.Deterministic(true))
			require.NoError(t, err)
			a, err := json.Marshal(test.receipt.AfterState(), json.Deterministic(true))
			require.NoError(t, err)
			if test.field != "" {
				side, field, null := test.side, test.field, test.null
				var snapshots []map[string]jsontext.Value
				var state map[string]jsontext.Value
				if side == "before" {
					require.NoError(t, json.Unmarshal(b, &snapshots))
				} else {
					require.NoError(t, json.Unmarshal(a, &state))
					require.NoError(t, json.Unmarshal(state["after"], &snapshots))
				}
				values := snapshots[0]
				if field != "values" {
					rawValues := values["values"]
					values = nil
					require.NoError(t, json.Unmarshal(rawValues, &values))
				}
				if null {
					values[field] = jsontext.Value(`null`)
				} else {
					delete(values, field)
				}
				var encodeErr error
				if field != "values" {
					snapshots[0]["values"], encodeErr = json.Marshal(values, json.Deterministic(true))
					require.NoError(t, encodeErr)
				}
				if side == "before" {
					b, encodeErr = json.Marshal(snapshots, json.Deterministic(true))
				} else {
					state["after"], encodeErr = json.Marshal(snapshots, json.Deterministic(true))
					require.NoError(t, encodeErr)
					a, encodeErr = json.Marshal(state, json.Deterministic(true))
				}
				require.NoError(t, encodeErr)
			}
			_, err = photostore.DecodePhotoAuthoredReceipt(b, a, id)
			if test.valid {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, vaultrecord.ErrInvalidPhotoAsset)
			}
		})
	}
}

func TestPhotoAuthoredCompleteManyFileReceipt(t *testing.T) {
	t.Parallel()
	t.Run("snapshot overflow", func(t *testing.T) {
		s := newTestStore(t)
		ctx := t.Context()
		targets := []photostore.PhotoAuthoredTarget{}
		for i := range 80 {
			node := mustFile(t, s, s.RootID(), fmt.Sprintf("photo-%d.jpg", i), fakeHash("b2"), 4, "image/jpeg")
			asset := mustAssetOf(t, s, node.ID)
			f := asset.Files[0]
			targets = append(targets, photostore.PhotoAuthoredTarget{FileID: f.ID, Revision: 1, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(4)}})
		}
		receipt := mustEditAuthored(t, s, targets)
		require.Len(t, receipt.After, 80)
		stored, err := photostore.LoadPhotoAuthoredReceipt(ctx, s.DB, receipt.ReceiptID)
		require.NoError(t, err)
		assert.Equal(t, receipt, stored)
		text := strings.Repeat("x", vaultrecord.MaxPhotoAuthoredTextBytes)
		for i := range targets {
			targets[i].Revision = 2
			targets[i].Patch = vaultrecord.PhotoAuthoredPatch{Caption: &text}
		}
		large := mustEditAuthored(t, s, targets)
		for i := range targets {
			targets[i].Revision = 3
			targets[i].Patch = vaultrecord.PhotoAuthoredPatch{Rating: new(3)}
		}
		_, err = editPhotoAuthored(ctx, s, targets)
		require.ErrorIs(t, err, photostore.ErrPhotoEditReceiptLimit)
		current := mustPhotoFile(t, s, targets[0].FileID)
		assert.Equal(t, int64(3), current.Revision)
		stored, err = photostore.LoadPhotoAuthoredReceipt(ctx, s.DB, large.ReceiptID)
		require.NoError(t, err)
		assert.Len(t, stored.After, 80)
		var afterJSON string
		require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT after_json FROM photo_change_receipts WHERE receipt_id=?`, large.ReceiptID).Scan(&afterJSON))
		assert.NotContains(t, afterJSON, `"before"`)
		largeUndo := mustUndoAuthored(t, s, large.ReceiptID)
		for _, a := range largeUndo.After {
			assert.Empty(t, a.Values.Caption)
		}
		redo := mustUndoAuthored(t, s, largeUndo.ReceiptID)
		for _, a := range redo.After {
			assert.Equal(t, text, a.Values.Caption)
		}
	})
	t.Run("keyword delta overflow", func(t *testing.T) {
		s := newTestStore(t)
		ctx := t.Context()
		receipt := photostore.PhotoAuthoredReceipt{}
		nodes := map[int64]corestore.Node{}
		var changes []photostore.PhotoKeywordDelta
		for i := range 500 {
			nodeID := int64(i + 1)
			file := vaultrecord.PhotoAuthoredSnapshot{FileID: fmt.Sprintf("40000000-0000-4000-8000-%012d", i), NodeID: nodeID, Revision: 1}
			receipt.Before = append(receipt.Before, file)
			receipt.After = append(receipt.After, file)
			nodes[nodeID] = corestore.Node{ID: nodeID, Revision: 1}
			for tag := range 100 {
				changes = append(changes, photostore.PhotoKeywordDelta{NodeID: nodeID, TagID: fmt.Sprintf("50000000-0000-4000-8000-%012d", tag), After: true})
			}
		}
		err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
			return s.ApplyPhotoKeywordsTx(ctx, tx, &receipt, photostore.PhotoKeywordPlan{Changes: changes, States: map[string]photostore.PhotoKeywordState{}}, nodes)
		})
		require.ErrorIs(t, err, photostore.ErrPhotoEditReceiptLimit)
	})
}

func TestPhotoAuthoredReleasedJSONLDefaults(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	node := mustFile(t, s, s.RootID(), "photo.jpg", fakeHash("a1"), 4, "image/jpeg")
	asset := mustAssetOf(t, s, node.ID)
	var backup bytes.Buffer
	require.NoError(t, s.ExportMetadata(ctx, &backup))
	for _, test := range []string{"released defaults", "unconfirmed value"} {
		t.Run(test, func(t *testing.T) {
			lines := bytes.Split(backup.Bytes(), []byte{'\n'})
			for i, line := range lines {
				if bytes.Contains(line, []byte(`"type":"photo_file"`)) {
					switch test {
					case "unconfirmed value":
						lines[i] = bytes.Replace(line, []byte(`"rating":0`), []byte(`"rating":3`), 1)
					default:
						f := asset.Files[0]
						old := photostore.MetadataPhotoFileBeforeAuthored{Type: photostore.MetadataPhotoFileType, FileID: f.ID, AssetID: f.AssetID, NodeID: f.NodeID, Role: f.Role, SidecarOfID: f.SidecarOfID, CreatedAt: f.CreatedAt}
						var err error
						lines[i], err = json.Marshal(old, json.Deterministic(true))
						require.NoError(t, err)
					}
				}
			}
			restored := newTestStore(t)
			err := restored.ImportMetadata(ctx, bytes.NewReader(bytes.Join(lines, []byte{'\n'})))
			if test != "released defaults" {
				require.ErrorContains(t, err, "invalid authored photo decision")
				_, err = restored.NodeByID(ctx, node.ID)
				require.ErrorIs(t, err, corestore.ErrNotFound)
				return
			}
			require.NoError(t, err)
			got := mustAsset(t, restored, asset.ID)
			assert.Equal(t, asset.Files, got.Files)
		})
	}
}

func TestPhotoAuthoredLegacyAuditDefaults(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	auditFolder := mustDir(t, s, s.RootID(), "Audited")
	photoFolder := mustDir(t, s, s.RootID(), "Photos")
	node := mustFile(t, s, photoFolder.ID, "photo.jpg", fakeHash("a1"), 4, "image/jpeg")
	asset := mustAssetOf(t, s, node.ID)
	file := asset.Files[0]
	mustExec(t, s.DB, `DELETE FROM photo_change_receipts WHERE asset_id=?`, asset.ID)
	mustExec(t, s.DB, `DELETE FROM photo_assets WHERE asset_id=?`, asset.ID)
	seedInitialAuditAuthority(t, s, auditFolder.ID)
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `INSERT INTO photo_assets(asset_id,kind,revision,display_file_id,created_at,updated_at) VALUES(?,?,?,?,?,?)`, asset.ID, asset.Kind, asset.Revision, file.ID, asset.CreatedAt, asset.UpdatedAt); err != nil {
			return err
		}
		_, err := tx.ExecContext(t.Context(), `INSERT INTO photo_files(file_id,asset_id,node_id,role,created_at) VALUES(?,?,?,?,?)`, file.ID, asset.ID, file.NodeID, file.Role, file.CreatedAt)
		return err
	}))
	require.NoError(t, s.ValidateMetadata(ctx))
	plan, err := s.PreviewInitialAudit(ctx, photoFolder.ID, "cli", nil)
	require.NoError(t, err)
	_, err = s.EnableInitialAudit(ctx, plan)
	require.NoError(t, err)
	human := mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: file.ID, Revision: 1, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(0)}}})
	require.NotEmpty(t, human.ReceiptID)
	require.NoError(t, s.ValidateMetadata(ctx))
	mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: file.ID, Revision: 2, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(5)}}})
	require.NoError(t, s.ValidateMetadata(ctx))
}

func TestPhotoAuthoredEnrollmentRetainsOutsideScopeCaption(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	scope := mustDir(t, s, s.RootID(), "Audited")
	node := browsePhotoNode(t, s, "outside.jpg", fakeHash("a1"), "image/jpeg")
	asset := mustAssetOf(t, s, node.ID)
	mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: asset.Files[0].ID, Revision: 1, Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("Outside-scope caption")}}})
	seedInitialAuditAuthority(t, s, scope.ID)
	records, err := audithistory.LoadInitialAuditRecords(ctx, s.DB)
	require.NoError(t, err)
	genesis, err := audithistory.AuditRecordListField(records["attached_metadata_genesis"][0].Record, "records")
	require.NoError(t, err)
	var photos []audit.Record
	for _, record := range genesis {
		if record.Kind == "photo_authored" {
			photos = append(photos, record)
		}
	}
	require.Len(t, photos, 1)
	retained, err := audithistory.PhotoAuthoredFromAudit(photos[0])
	require.NoError(t, err)
	assert.Equal(t, node.ID, retained.NodeID)
	assert.Equal(t, "Outside-scope caption", retained.Values.Caption)
	baseline, err := audithistory.AuditRecordListField(records["enrollment_baseline"][0].Record, "attachments")
	require.NoError(t, err)
	for _, record := range baseline {
		assert.NotEqual(t, "photo_authored", record.Kind)
	}
}

func TestPhotoAuthoredAuditRoundTripAndRollback(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	asset := authoredPair(t, s)
	seedInitialAuditAuthority(t, s, s.RootID())
	targets := []photostore.PhotoAuthoredTarget{}
	for _, f := range asset.Files {
		targets = append(targets, photostore.PhotoAuthoredTarget{FileID: f.ID, Revision: 1, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(5)}})
	}
	mustEditAuthored(t, s, targets)
	require.NoError(t, s.ValidateMetadata(ctx))
	history, err := s.AuditHistory(ctx, asset.Files[0].NodeID, 10, "")
	require.NoError(t, err)
	require.NotNil(t, history.Items[0].Attachment)
	require.NotNil(t, history.Items[0].Attachment.After.Photo)
	cleared := mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: targets[0].FileID, Revision: 2, Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("")}}})
	require.Len(t, cleared.After, 1)
	assert.Equal(t, vaultrecord.PhotoConfirmedRating, cleared.Before[0].Values.Confirmed)
	assert.Equal(t, vaultrecord.PhotoConfirmedRating|vaultrecord.PhotoConfirmedCaption, cleared.After[0].Values.Confirmed)
	currentAsset := mustAsset(t, s, asset.ID)
	assert.True(t, currentAsset.Agreement["caption"])
	restored := restoredFromExport(t, s)
	current := mustPhotoFile(t, restored, targets[0].FileID)
	assert.Equal(t, cleared.After[0].Values, current.Authored())
	undo := mustUndoAuthored(t, restored, cleared.ReceiptID)
	assert.Equal(t, vaultrecord.PhotoConfirmedRating, undo.After[0].Values.Confirmed)
	redo := mustUndoAuthored(t, restored, undo.ReceiptID)
	assert.Equal(t, cleared.After[0].Values, redo.After[0].Values)
	require.NoError(t, restored.ValidateMetadata(ctx))
	mustExec(t, s.DB, `CREATE TRIGGER reject_photo_audit BEFORE UPDATE ON audit_scopes BEGIN SELECT RAISE(ABORT,'forced photo audit failure'); END`)
	targets[0].Revision = 3
	targets[0].Patch.Rating = new(4)
	_, err = editPhotoAuthored(ctx, s, targets[:1])
	require.ErrorContains(t, err, "forced photo audit failure")
	current = mustPhotoFile(t, s, targets[0].FileID)
	assert.Equal(t, int64(3), current.Revision)
	assert.Equal(t, 5, current.Rating)
}

func authoredSidecar(t *testing.T, s *Store) (*Store, photostore.PhotoAsset, photostore.PhotoFile, corestore.Node) {
	t.Helper()
	asset := authoredPair(t, s)
	file := fileByRole(asset.Files, photostore.PhotoRoleRAW)
	sidecar := mustFile(t, s, s.RootID(), "capture.xmp", fakeHash("c3"), 4, "application/rdf+xml")
	asset = mustAttach(t, s, asset.ID, asset.Revision, sidecar.ID, photostore.PhotoRoleSidecar, &file.ID)
	return s, asset, file, sidecar
}

func TestPhotoAuthoredRestoreRejectsDifferentReceiptNode(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"different", "missing detached", "missing sidecar"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			s := newTestStore(t)
			ctx := t.Context()
			asset := authoredPair(t, s)
			f := asset.Files[0]
			var receipt photostore.PhotoAuthoredReceipt
			var err error
			missingFile := f.ID
			if strings.HasPrefix(mode, "missing sidecar") {
				sidecar, createErr := s.CreateFile(ctx, s.RootID(), "capture.xmp", fakeHash("c3"), 4, "application/rdf+xml")
				require.NoError(t, createErr)
				asset = mustAttach(t, s, asset.ID, asset.Revision, sidecar.ID, photostore.PhotoRoleSidecar, &f.ID)
				receipt = importXMP(t, s, f.ID, vaultrecord.PhotoAuthored{Rating: 4, Confirmed: vaultrecord.PhotoConfirmedRating})
				missingFile = receipt.Sidecar.FileID
				_, err = s.DetachPhotoFile(ctx, asset.ID, asset.Revision, missingFile, photostore.PhotoDetachOptions{})
			} else {
				receipt, err = editPhotoAuthored(ctx, s, []photostore.PhotoAuthoredTarget{{FileID: f.ID, Revision: 1, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(4)}}})
			}
			require.NoError(t, err)
			if mode == "missing detached" {
				mustDetach(t, s, asset.ID, asset.Revision, f.ID, photostore.PhotoDetachOptions{})
			}
			var backup bytes.Buffer
			require.NoError(t, s.ExportMetadata(ctx, &backup))
			lines := bytes.Split(backup.Bytes(), []byte{'\n'})
			for i, line := range lines {
				if mode == "different" && bytes.Contains(line, []byte(receipt.ReceiptID)) {
					lines[i] = bytes.ReplaceAll(line, []byte(`\"node_id\":`+strconv.FormatInt(f.NodeID, 10)), []byte(`\"node_id\":1`))
				}
				if (mode == "missing detached" || mode == "missing sidecar") && bytes.Contains(line, []byte(`"type":"photo_file"`)) && bytes.Contains(line, []byte(missingFile)) {
					lines[i] = nil
				}
			}
			restored := newTestStore(t)
			err = restored.ImportMetadata(ctx, bytes.NewReader(bytes.Join(lines, []byte{'\n'})))
			if strings.HasPrefix(mode, "missing sidecar") {
				require.ErrorContains(t, err, "sidecar provenance references missing or different nodes")
			} else {
				require.ErrorContains(t, err, "missing or different file nodes")
			}
		})
	}
}

func TestPhotoAuthoredRegroupingPreservesAuthority(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	restore := func(t *testing.T, s *Store) *Store {
		t.Helper()
		restored := restoredFromExport(t, s)
		require.NoError(t, restored.ValidateMetadata(ctx))
		return restored
	}
	t.Run("file", func(t *testing.T) {
		s := newTestStore(t)
		asset := authoredPair(t, s)
		f := fileByRole(asset.Files, photostore.PhotoRoleRAW)
		receipt := mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: f.ID, Revision: 1, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(5), Caption: new("River"), Creator: new("Example photographer")}}})
		for range 2 {
			asset = mustDetach(t, s, asset.ID, asset.Revision, f.ID, photostore.PhotoDetachOptions{})
			_, err := s.PhotoAssetForNode(ctx, f.NodeID)
			require.ErrorIs(t, err, corestore.ErrNotFound)
			retained := mustPhotoFile(t, s, f.ID)
			assert.Empty(t, retained.AssetID)
			assert.Equal(t, int64(2), retained.Revision)
			assert.Equal(t, 5, retained.Rating)
			assert.Equal(t, f.CreatedAt, retained.CreatedAt)
			restored := restore(t, s)
			retainedRestore := mustPhotoFile(t, restored, f.ID)
			assert.Equal(t, retained, retainedRestore)
			seedInitialAuditAuthority(t, restored, restored.RootID())
			require.NoError(t, restored.ValidateMetadata(ctx))
			asset = mustAttach(t, s, asset.ID, asset.Revision, f.NodeID, photostore.PhotoRoleRAW, nil)
			assert.Equal(t, f.ID, fileByRole(asset.Files, photostore.PhotoRoleRAW).ID)
		}
		mustDetach(t, s, asset.ID, asset.Revision, f.ID, photostore.PhotoDetachOptions{})
		promoted := mustPromote(t, s, f.NodeID, nil, photostore.PhotoRoleRAW, photostore.PhotoKindPhoto)
		assert.Equal(t, f.ID, promoted.Files[0].ID)
		assert.Equal(t, 5, promoted.Files[0].Rating)
		assert.Equal(t, int64(2), promoted.Files[0].Revision)
		mustUndoAuthored(t, s, receipt.ReceiptID)
	})
	t.Run("sidecar", func(t *testing.T) {
		s, asset, raw, sidecar := authoredSidecar(t, newTestStore(t))
		receipt := importXMP(t, s, raw.ID, vaultrecord.PhotoAuthored{Rating: 4, Confirmed: vaultrecord.PhotoConfirmedRating})
		asset = mustDetach(t, s, asset.ID, asset.Revision, receipt.Sidecar.FileID, photostore.PhotoDetachOptions{})
		mustReplace(t, s, sidecar.ID, sidecar.Revision, fakeHash("d4"), 4, "image/jpeg")
		mustAttach(t, s, asset.ID, asset.Revision, sidecar.ID, photostore.PhotoRoleImage, nil)
		require.NoError(t, s.ValidateMetadata(ctx))
		restore(t, s)
	})
}

func TestPhotoAuthoredPurgeRemovesReceipts(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"attached", "detached", "rollback"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			s := newTestStore(t)
			ctx := t.Context()
			asset := authoredPair(t, s)
			raw := fileByRole(asset.Files, photostore.PhotoRoleRAW)
			jpg := fileByRole(asset.Files, photostore.PhotoRoleImage)
			seed, err := editPhotoAuthored(ctx, s, []photostore.PhotoAuthoredTarget{
				{FileID: raw.ID, Revision: 1, Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("Deleted caption"), Creator: new("Deleted creator"), Copyright: new("Deleted copyright")}},
			})
			require.NoError(t, err)
			receipt, err := editPhotoAuthored(ctx, s, []photostore.PhotoAuthoredTarget{
				{FileID: raw.ID, Revision: 2, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(4)}},
				{FileID: jpg.ID, Revision: 1, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(4)}},
			})
			require.NoError(t, err)
			require.Len(t, receipt.After, 2)
			undo := mustUndoAuthored(t, s, receipt.ReceiptID)
			redo := mustUndoAuthored(t, s, undo.ReceiptID)
			other := mustFile(t, s, s.RootID(), "unrelated.jpg", fakeHash("d4"), 4, "image/jpeg")
			otherAsset := mustAssetOf(t, s, other.ID)
			unrelated := mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: otherAsset.Files[0].ID, Revision: 1, Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("Retained caption")}}})
			if mode == "attached" {
				_, err = s.TrashPhotoAsset(ctx, asset.ID, asset.Revision)
			} else {
				mustDetach(t, s, asset.ID, asset.Revision, raw.ID, photostore.PhotoDetachOptions{})
				node, nodeErr := s.NodeByID(ctx, raw.NodeID)
				require.NoError(t, nodeErr)
				_, _, err = s.Trash(ctx, node.ID, node.Revision)
			}
			require.NoError(t, err)
			if mode == "rollback" {
				mustExec(t, s.DB, `CREATE TRIGGER reject_authored_purge BEFORE DELETE ON nodes BEGIN SELECT RAISE(ABORT,'forced purge failure'); END`)
				_, err = s.TrashEmpty(ctx, 0, true)
				require.ErrorContains(t, err, "forced purge failure")
				for _, id := range []string{seed.ReceiptID, receipt.ReceiptID, undo.ReceiptID, redo.ReceiptID} {
					_, err = photostore.LoadPhotoAuthoredReceipt(ctx, s.DB, id)
					require.NoError(t, err)
				}
				mustExec(t, s.DB, `DROP TRIGGER reject_authored_purge`)
			}
			_, err = s.TrashEmpty(ctx, 0, true)
			require.NoError(t, err)
			for _, id := range []string{seed.ReceiptID, receipt.ReceiptID, undo.ReceiptID, redo.ReceiptID} {
				_, err = photostore.LoadPhotoAuthoredReceipt(ctx, s.DB, id)
				require.ErrorIs(t, err, corestore.ErrNotFound)
			}
			if mode != "attached" {
				_ = mustPhotoFile(t, s, jpg.ID)
			}
			_, err = photostore.LoadPhotoAuthoredReceipt(ctx, s.DB, unrelated.ReceiptID)
			require.NoError(t, err)
			require.NoError(t, s.ValidateMetadata(ctx))
			var backup bytes.Buffer
			require.NoError(t, s.ExportMetadata(ctx, &backup))
			for _, text := range []string{"Deleted caption", "Deleted creator", "Deleted copyright"} {
				assert.NotContains(t, backup.String(), text)
			}
			restored := newTestStore(t)
			require.NoError(t, restored.ImportMetadata(ctx, bytes.NewReader(backup.Bytes())))
			mustUndoAuthored(t, restored, unrelated.ReceiptID)
		})
	}
}

func TestPhotoAuthoredExpressionBrowse(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	asset := authoredPair(t, s)
	raw := fileByRole(asset.Files, photostore.PhotoRoleRAW)
	jpg := fileByRole(asset.Files, photostore.PhotoRoleImage)
	mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: raw.ID, Revision: 1, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(5), Flag: new("pick")}}})
	mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: jpg.ID, Revision: 1, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(1), Label: new("red")}}})
	for _, stage := range []string{"raw", "raw with sidecar", "image preference with sidecar"} {
		if stage == "raw with sidecar" {
			sidecar := browsePhotoNode(t, s, "capture.xmp", fakeHash("c3"), "application/rdf+xml")
			asset = mustAttach(t, s, asset.ID, asset.Revision, sidecar.ID, photostore.PhotoRoleSidecar, &raw.ID)
		}
		if stage == "image preference with sidecar" {
			mustSetPhotoSettings(t, s, 1, photostore.PhotoSettingsUpdate{Preference: new("image")})
		}
		displayed := browsePhotoPage(t, s, `{}`).Items
		require.Len(t, displayed, 1)
		if stage == "image preference with sidecar" {
			assert.Equal(t, 1, displayed[0].Rating)
			assert.Empty(t, displayed[0].Flag)
		} else {
			assert.Equal(t, 5, displayed[0].Rating)
			assert.Equal(t, "pick", displayed[0].Flag)
		}
		rawMatch, imageMatch := 1, 0
		if stage == "image preference with sidecar" {
			rawMatch, imageMatch = 0, 1
		}
		for _, tc := range []struct {
			text string
			want int
		}{
			{`rating:5`, rawMatch}, {`rating:1`, imageMatch}, {`rating:4`, 0},
			{`rating_min:3`, rawMatch},
			{`rating_max:3`, imageMatch},
			{`rating_min:3 AND rating_max:3`, 0},
			{`flag:pick`, rawMatch}, {`label:red`, imageMatch},
			{`NOT rating:5`, imageMatch}, {`NOT rating:4`, 1},
			{`rating:5 AND label:red`, 0}, {`rating:1 AND label:red`, imageMatch},
		} {
			q := snapshotTestQuery(t, `{"syntax":"advanced"}`)
			q.Text = tc.text
			for _, collapse := range []bool{false, true} {
				q.Filters.CollapseDuplicates = collapse
				page, err := s.ListPhotoAssets(t.Context(), photostore.PhotoBrowseRequest{Query: q}, nil)
				require.NoError(t, err, stage, tc.text)
				assert.Len(t, page.Items, tc.want, stage, tc.text)
			}
		}
		page := browsePhotoPage(t, s, `{"filters":{"flags":[""]}}`)
		assert.Len(t, page.Items, imageMatch, stage)

		if stage != "raw" {
			text := `extension:xmp AND rating:1 AND NOT flag:pick`
			assert.Len(t, browsePhotoPage(t, s, `{"syntax":"advanced","text":`+strconv.Quote(text)+`}`).Items, imageMatch)
		}
	}
	asset = mustAsset(t, s, asset.ID)
	mustDetach(t, s, asset.ID, asset.Revision, raw.ID, photostore.PhotoDetachOptions{ClearDependentSidecars: true})
	snapshot, err := s.MaterializeQuerySnapshot(t.Context(), querystore.SnapshotRequest{Query: snapshotTestQuery(t, `{"syntax":"advanced","text":"rating:5"}`)})
	require.NoError(t, err)
	require.Len(t, snapshot.Rows, 1)
	assert.Equal(t, raw.NodeID, snapshot.Rows[0].NodeID)
	snapshot, err = s.MaterializeQuerySnapshot(t.Context(), querystore.SnapshotRequest{Query: snapshotTestQuery(t, `{"syntax":"advanced","text":"NOT rating:5"}`)})
	require.NoError(t, err)
	require.Len(t, snapshot.Rows, 2)
	assert.NotContains(t, []int64{snapshot.Rows[0].NodeID, snapshot.Rows[1].NodeID}, raw.NodeID)
}

func TestPhotoAuthoredHiddenEditsRequireUnlock(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	asset := authoredPair(t, s)
	visible := albumAsset(t, s, "visible.jpg")
	require.NoError(t, s.SetupPhotoHidden(ctx, "synthetic-passcode"))
	unlocked := unlockedContext(ctx, t, s, "synthetic-passcode")
	t.Run("prepare exact visibility", func(t *testing.T) {
		q, err := query.Parse([]byte(`{}`))
		require.NoError(t, err)
		_, err = s.PreparePhotoAuthored(ctx, photostore.PhotoSetSelection{Query: &q, Hidden: true})
		require.ErrorIs(t, err, photostore.ErrHiddenLocked)
		_, err = s.PreparePhotoAuthored(ctx, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}, Hidden: true, SkipUnavailable: true})
		require.ErrorIs(t, err, photostore.ErrHiddenLocked)
		for _, hidden := range []bool{true, false} {
			asset, err = s.SetPhotoAssetHidden(unlocked, asset.ID, asset.Revision, hidden)
			require.NoError(t, err)
			_, err = s.PreparePhotoAuthored(unlocked, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}, Hidden: !hidden})
			require.ErrorIs(t, err, corestore.ErrNotFound)
			recovered, err := s.PreparePhotoAuthored(unlocked, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}, Hidden: !hidden, SkipUnavailable: true})
			require.NoError(t, err)
			require.Empty(t, recovered.Targets)
			prepared, err := s.PreparePhotoAuthored(unlocked, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}, Hidden: hidden})
			require.NoError(t, err)
			require.Len(t, prepared.Targets, 2)
			if hidden {
				for _, isHidden := range []bool{true, false} {
					prepared, err := s.PreparePhotoAuthored(unlocked, photostore.PhotoSetSelection{Query: &q, Hidden: isHidden})
					require.NoError(t, err)
					require.Len(t, prepared.Assets, 1)
					expected := visible
					if isHidden {
						expected = asset
					}
					require.Equal(t, expected.ID, prepared.Assets[0].ID)
					for _, target := range prepared.Targets {
						require.Equal(t, expected.ID, target.AssetID)
					}
				}
			}
		}
	})
	t.Run("edit and undo require unlock", func(t *testing.T) {
		var err error
		asset, err = s.SetPhotoAssetHidden(unlocked, asset.ID, asset.Revision, true)
		require.NoError(t, err)
		targets := preparedPhotoTargets(unlocked, t, s, photostore.PhotoSetSelection{AssetIDs: []string{asset.ID}, Hidden: true})
		request := photostore.PhotoAuthoredBatch{Targets: targets[:1], Patch: vaultrecord.PhotoAuthoredPatch{Caption: new("Private caption")}}
		_, err = s.EditPhotoAuthoredBatch(ctx, request)
		require.ErrorIs(t, err, photostore.ErrHiddenLocked)
		current := mustPhotoFile(t, s, request.Targets[0].FileID)
		assert.Equal(t, int64(1), current.Revision)
		assert.Empty(t, current.Caption)
		receipt, err := s.EditPhotoAuthoredBatch(unlocked, request)
		require.NoError(t, err)
		_, err = s.UndoPhotoAuthored(ctx, receipt.ReceiptID)
		require.ErrorIs(t, err, photostore.ErrHiddenLocked)
		_, err = s.UndoPhotoAuthored(unlocked, receipt.ReceiptID)
		require.NoError(t, err)
		current = mustPhotoFile(t, s, request.Targets[0].FileID)
		assert.Equal(t, int64(3), current.Revision)
		assert.Empty(t, current.Caption)
	})
}

func TestPhotoAuthoredRestoreRejectsDecidedRevisionOne(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	node := mustFile(t, s, s.RootID(), "photo.jpg", fakeHash("a1"), 4, "image/jpeg")
	mustAssetOf(t, s, node.ID)
	var backup bytes.Buffer
	require.NoError(t, s.ExportMetadata(ctx, &backup))
	for _, c := range []struct {
		revision int64
		rating   int
		valid    bool
	}{{1, 4, false}, {1, 0, false}, {2, 4, true}} {
		t.Run(fmt.Sprintf("revision=%d rating=%d", c.revision, c.rating), func(t *testing.T) {
			lines := bytes.Split(backup.Bytes(), []byte{'\n'})
			for i, line := range lines {
				if bytes.Contains(line, []byte(`"type":"photo_file"`)) {
					var record photostore.MetadataPhotoFile
					require.NoError(t, json.Unmarshal(line, &record))
					record.Revision, record.Rating, record.Confirmed = c.revision, c.rating, vaultrecord.PhotoConfirmedRating
					var err error
					lines[i], err = json.Marshal(record, json.Deterministic(true))
					require.NoError(t, err)
				}
			}
			restored := newTestStore(t)
			err := restored.ImportMetadata(ctx, bytes.NewReader(bytes.Join(lines, []byte{'\n'})))
			if c.valid {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "photo file at revision 1 has authored decisions")
			}
		})
	}
}

func editPhotoAuthored(ctx context.Context, s *Store, targets []photostore.PhotoAuthoredTarget) (photostore.PhotoAuthoredReceipt, error) {
	request := photostore.PhotoAuthoredBatch{Patch: targets[0].Patch}
	for _, target := range targets {
		if !reflect.DeepEqual(target.Patch, request.Patch) {
			return photostore.PhotoAuthoredReceipt{}, vaultrecord.ErrInvalidPhotoAsset
		}
		file, err := photostore.PhotoFileByIDQuery(ctx, s.DB, target.FileID)
		if err != nil {
			return photostore.PhotoAuthoredReceipt{}, err
		}
		asset, err := s.PhotoAssetByID(ctx, file.AssetID)
		if err != nil {
			return photostore.PhotoAuthoredReceipt{}, err
		}
		node, err := s.NodeByID(ctx, file.NodeID)
		if err != nil {
			return photostore.PhotoAuthoredReceipt{}, err
		}
		request.Targets = append(request.Targets, photostore.PhotoAuthoredEditTarget{AssetID: file.AssetID, AssetRevision: asset.Revision, FileID: file.ID, Revision: target.Revision, NodeRevision: node.Revision})
	}
	return s.EditPhotoAuthoredBatch(ctx, request)
}

func TestPhotoAuthoredRejectsXMLCharacters(t *testing.T) {
	t.Parallel()
	require.ErrorIs(t, vaultrecord.ValidatePhotoAuthoredValues(vaultrecord.PhotoAuthored{Caption: string([]byte{0xff})}), vaultrecord.ErrInvalidPhotoAsset)
	s := newTestStore(t)
	f := authoredPair(t, s).Files[0]
	for _, field := range []string{"caption", "creator", "copyright"} {
		patch := vaultrecord.PhotoAuthoredPatch{}
		for _, descriptor := range vaultrecord.PhotoAuthoredFieldList {
			if descriptor.Name == field {
				descriptor.SetPatch(&patch, &vaultrecord.PhotoAuthored{Caption: "caption\x01", Creator: "creator\ufffe", Copyright: "copyright\uffff"})
			}
		}
		_, err := editPhotoAuthored(t.Context(), s, []photostore.PhotoAuthoredTarget{{FileID: f.ID, Revision: f.Revision, Patch: patch}})
		require.ErrorContains(t, err, field+" contains XML character U+")
	}
	current := mustPhotoFile(t, s, f.ID)
	assert.Empty(t, current.Caption)
	// Simulate a value accepted by an older build, before XMP authoring checks.
	mustExec(t, s.DB, `UPDATE photo_files SET caption=?,confirmed_fields=?,revision=2 WHERE file_id=?`, "legacy\x01", vaultrecord.PhotoConfirmedCaption, f.ID)
	mustExec(t, s.DB, `UPDATE nodes SET revision=revision+1,modified_at=? WHERE id=?`, corestore.NowRFC3339(), f.NodeID)
	edit := mustEditAuthored(t, s, []photostore.PhotoAuthoredTarget{{FileID: f.ID, Revision: 2, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(4)}}})
	current = mustPhotoFile(t, s, f.ID)
	assert.Equal(t, "legacy\x01", current.Caption)
	mustUndoAuthored(t, s, edit.ReceiptID)
	current = mustPhotoFile(t, s, f.ID)
	assert.Equal(t, "legacy\x01", current.Caption)
	assert.Zero(t, current.Rating)
	var backup bytes.Buffer
	require.NoError(t, s.ExportMetadata(t.Context(), &backup))
	restored := newTestStore(t)
	require.NoError(t, restored.ImportMetadata(t.Context(), bytes.NewReader(backup.Bytes())))
	current = mustPhotoFile(t, restored, f.ID)
	assert.Equal(t, "legacy\x01", current.Caption)
	data := bytes.ReplaceAll(backup.Bytes(), []byte(`legacy\u0001`), []byte(`legacy\u0000`))
	require.ErrorContains(t, newTestStore(t).ImportMetadata(t.Context(), bytes.NewReader(data)), "invalid authored photo text")
}
