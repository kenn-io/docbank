package storetest

import (
	"context"
	"reflect"
	"testing"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func AuthoredSidecar(t *testing.T, s *store.Store) (*store.Store, photostore.PhotoAsset, photostore.PhotoFile, corestore.Node) {
	t.Helper()
	asset := AuthoredPair(t, s)
	file := FileByRole(asset.Files, photostore.PhotoRoleRAW)
	sidecar := MustFile(t, s, s.RootID(), "capture.xmp", FakeHash("c3"), 4, "application/rdf+xml")
	asset = MustAttach(t, s, asset.ID, asset.Revision, sidecar.ID, photostore.PhotoRoleSidecar, &file.ID)
	return s, asset, file, sidecar
}

func EditPhotoAuthored(ctx context.Context, s *store.Store, targets []photostore.PhotoAuthoredTarget) (photostore.PhotoAuthoredReceipt, error) {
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
