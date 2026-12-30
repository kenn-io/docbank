package photostore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/vaultrecord"
)

const MaxPhotoRejectsMove = 1000

const MaxPhotoRejectsMixed = 20

var errPhotoRejectsStale = fmt.Errorf("%w: preview rejects again", corestore.ErrStaleRevision)

type PhotoRejectsRequest struct {
	Query    query.Query
	Hidden   bool
	Coverage CoverageSelection
}

type PhotoRejectMember struct {
	FileID  string `json:"file_id"`
	Name    string `json:"name"`
	Flag    string `json:"flag"`
	InTrash bool   `json:"in_trash"`
}

type PhotoRejectMixed struct {
	AssetID string              `json:"asset_id"`
	Members []PhotoRejectMember `json:"members"`
}

type PhotoRejectsPreflight struct {
	SelectionLimit int                 `json:"selection_limit"`
	Targets        []PhotoRejectTarget `json:"targets"`
	Photos         int                 `json:"photos"`
	Files          int                 `json:"files"`
	Unchanged      int                 `json:"unchanged"`
	Mixed          []PhotoRejectMixed  `json:"mixed"`
	MixedCount     int                 `json:"mixed_count"`
}

type PhotoRejectTarget struct {
	AssetID        string `json:"asset_id" format:"uuid"`
	Revision       int64  `json:"revision" minimum:"1"`
	MemberRevision int64  `json:"member_revision" minimum:"1"`
}

// PhotoRejectsMoved lists the photos moved to trash.
type PhotoRejectsMoved struct {
	Moved []string `json:"moved"`
}

// MovePhotoRejects rechecks and trashes the previewed batch atomically.
func (s *Photos) MovePhotoRejects(
	ctx context.Context, hidden bool, targets []PhotoRejectTarget,
) (PhotoRejectsMoved, error) {
	s.PhotoPublicationTreeMu.Lock()
	defer s.PhotoPublicationTreeMu.Unlock()
	if err := validatePhotoRejectTargets(targets); err != nil {
		return PhotoRejectsMoved{}, err
	}
	out := PhotoRejectsMoved{Moved: []string{}}
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if hidden {
			if _, err := s.HiddenSession(ctx, tx); err != nil {
				return err
			}
		}
		audited, err := corestore.AuditAuthorityActiveTx(ctx, tx)
		if err != nil {
			return err
		}
		live := 0
		for _, target := range targets {
			asset, nodes, err := s.photoRejectForMoveTx(ctx, tx, hidden, target)
			if err != nil {
				return err
			}
			pending := 0
			for _, node := range nodes {
				if node.TrashedAt == nil {
					pending++
				}
			}
			if pending == 0 {
				return errPhotoRejectsStale
			}
			if live+pending > MaxPhotoRejectsMove {
				return fmt.Errorf("%w: at most %d live files", vaultrecord.ErrInvalidPhotoAsset, MaxPhotoRejectsMove)
			}
			live += pending
			if _, _, err := s.trashPhotoAssetTx(ctx, tx, asset, nodes, audited); err != nil {
				return err
			}
			out.Moved = append(out.Moved, asset.ID)
		}
		return nil
	})
	if err != nil {
		return PhotoRejectsMoved{}, err
	}
	return out, nil
}

func validatePhotoRejectTargets(targets []PhotoRejectTarget) error {
	seen := make(map[string]bool, len(targets))
	for _, target := range targets {
		if seen[target.AssetID] {
			return fmt.Errorf("%w: invalid rejects target %q", vaultrecord.ErrInvalidPhotoAsset, target.AssetID)
		}
		seen[target.AssetID] = true
	}
	return nil
}

// photoRejectForMoveTx rereads one previewed target and reports any change
// since the preview as stale.
func (s *Photos) photoRejectForMoveTx(
	ctx context.Context, tx *sql.Tx, hidden bool, target PhotoRejectTarget,
) (PhotoAsset, []corestore.Node, error) {
	asset, err := PhotoAssetByIDQuery(ctx, tx, target.AssetID)
	if errors.Is(err, corestore.ErrNotFound) {
		return PhotoAsset{}, nil, errPhotoRejectsStale
	}
	if err != nil {
		return PhotoAsset{}, nil, err
	}
	if asset.Revision < target.Revision || (asset.HiddenAt != nil) != hidden || asset.Revision != target.Revision && photoAssetSidecarOnlySinceTx(ctx, tx, asset.ID, target.Revision, asset.Revision) != nil {
		return PhotoAsset{}, nil, errPhotoRejectsStale
	}
	var memberRevision int64
	nodes := make([]corestore.Node, 0, len(asset.Files))
	for _, file := range asset.Files {
		if file.Role != PhotoRoleSidecar && file.Flag != "reject" {
			return PhotoAsset{}, nil, errPhotoRejectsStale
		}
		node, err := corestore.NodeByIDTx(ctx, tx, file.NodeID)
		if errors.Is(err, corestore.ErrNotFound) {
			return PhotoAsset{}, nil, errPhotoRejectsStale
		}
		if err != nil {
			return PhotoAsset{}, nil, err
		}
		if err := s.photoRejectSidecarReadTx(ctx, tx, file, node); err != nil {
			return PhotoAsset{}, nil, err
		}
		memberRevision += PhotoRejectRevision(file.Role, node.Revision)
		nodes = append(nodes, node)
	}
	// Content replacement and member trash advance node revisions independently.
	if memberRevision != target.MemberRevision {
		return PhotoAsset{}, nil, errPhotoRejectsStale
	}
	return asset, nodes, nil
}

// photoRejectSidecarReadTx refuses a linked sidecar whose current version sync has not read yet,
// since an outside edit there may clear the reject. The worker's own writes and settled versions pass.
func (s *Photos) photoRejectSidecarReadTx(ctx context.Context, tx *sql.Tx, file PhotoFile, node corestore.Node) error {
	if file.Role != PhotoRoleSidecar || file.SidecarOfID == nil {
		return nil
	}
	d := corestore.MetadataJSONDialect{Postgres: s.PostgresSchema != ""}
	table := "photo_change_receipts r" + photoIndexHint("photo_change_receipts_xmp_file", d.Postgres)
	receipt := d.ReceiptColumn("r")
	var unread bool
	err := tx.QueryRowContext(ctx, `SELECT i.pending AND COALESCE(`+d.Text(receipt, "sync.sidecar.version_id")+`,'')<>$1 FROM photo_xmp_inputs i
 LEFT JOIN `+table+` ON r.operation='xmp_sync' AND `+d.IndexedText(receipt, "file_id")+`=i.file_id
 WHERE i.file_id=$2`, node.CurrentVersionID, *file.SidecarOfID).Scan(&unread)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !unread {
		return nil
	}
	if err != nil {
		return err
	}
	return errPhotoRejectsStale
}

// PhotoRejectRevision counts originals only: the sync worker rewrites sidecars after a preview.
func PhotoRejectRevision(role string, revision int64) int64 {
	if role == PhotoRoleSidecar {
		return 0
	}
	return revision
}

// RejectedPhotoMember is one member of an asset with a rejected original.
type RejectedPhotoMember struct {
	AssetID       string
	AssetRevision int64
	FileID        string
	Role          string
	Flag          string
	NodeRevision  int64
	TrashedAt     *string
	Name          string
}

// PhotoRejectsSelect: Only assets with rejected originals need member classification in Go.
const PhotoRejectsSelect = `SELECT a.asset_id,a.revision,COALESCE(member.file_id,''),
 COALESCE(member.role,''),COALESCE(member.flag,''),COALESCE(mn.revision,0),mn.trashed_at,
 COALESCE(mn.name,'') FROM ` + PhotoBrowseDisplayFrom + `
 JOIN photo_files member ON member.asset_id=a.asset_id AND EXISTS (
  SELECT 1 FROM photo_files rejected WHERE rejected.asset_id=a.asset_id
  AND rejected.role<>'sidecar' AND rejected.flag='reject')
 LEFT JOIN nodes mn ON mn.id=member.node_id`

// PhotoRejectsBatch classifies scoped assets and fills one bounded move batch.
type PhotoRejectsBatch struct {
	Out   PhotoRejectsPreflight
	files int
}

func NewPhotoRejectsBatch() *PhotoRejectsBatch {
	return &PhotoRejectsBatch{Out: PhotoRejectsPreflight{
		Mixed: []PhotoRejectMixed{}, Targets: []PhotoRejectTarget{}, SelectionLimit: query.MaxIDValues,
	}}
}

// Add classifies one asset's members and fills the move budget with rejects.
func (b *PhotoRejectsBatch) Add(members []RejectedPhotoMember) {
	if len(members) == 0 {
		return
	}
	var memberRevision int64
	originals, rejected, live := 0, 0, 0
	for _, member := range members {
		memberRevision += PhotoRejectRevision(member.Role, member.NodeRevision)
		if member.TrashedAt == nil {
			live++
		}
		if member.Role != PhotoRoleSidecar {
			originals++
			if member.Flag == "reject" {
				rejected++
			}
		}
	}
	if rejected != originals {
		b.addMixed(members)
		return
	}
	b.Out.Photos++
	b.Out.Files += live
	b.addRejected(members, memberRevision, live)
}

func (b *PhotoRejectsBatch) addRejected(members []RejectedPhotoMember, memberRevision int64, live int) {
	if b.files+live <= MaxPhotoRejectsMove {
		b.files += live
		b.Out.Targets = append(b.Out.Targets, PhotoRejectTarget{AssetID: members[0].AssetID, Revision: members[0].AssetRevision, MemberRevision: memberRevision})
	}
}

func (b *PhotoRejectsBatch) addMixed(members []RejectedPhotoMember) {
	b.Out.MixedCount++
	if len(b.Out.Mixed) >= MaxPhotoRejectsMixed {
		return
	}
	mixed := PhotoRejectMixed{AssetID: members[0].AssetID, Members: []PhotoRejectMember{}}
	for _, member := range members {
		if member.Role != PhotoRoleSidecar {
			mixed.Members = append(mixed.Members, PhotoRejectMember{
				FileID: member.FileID, Name: member.Name, Flag: member.Flag, InTrash: member.TrashedAt != nil,
			})
		}
	}
	b.Out.Mixed = append(b.Out.Mixed, mixed)
}
