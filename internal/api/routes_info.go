package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
)

func registerInfoRoute(api huma.API, d Deps) {
	type identityOutput struct{ Body VaultIdentity }
	huma.Register(api, huma.Operation{
		OperationID: "vaultIdentity", Method: http.MethodGet, Path: "/api/v1/vault",
		Summary: "Identify the selected vault",
	}, func(ctx context.Context, _ *struct{}) (*identityOutput, error) {
		return &identityOutput{Body: VaultIdentity{VaultID: d.Store.VaultID()}}, nil
	})

	type infoOutput struct{ Body VaultInfo }
	huma.Register(api, huma.Operation{
		OperationID: "vaultInfo", Method: http.MethodGet, Path: "/api/v1/info",
		Summary: "Identify the selected vault and summarize its contents",
	}, func(ctx context.Context, _ *struct{}) (*infoOutput, error) {
		info, err := readVaultInfo(ctx, d)
		if err != nil {
			return nil, err
		}
		return &infoOutput{Body: info}, nil
	})
}

func readVaultInfo(ctx context.Context, d Deps) (VaultInfo, error) {
	logical, err := d.Store.Info(ctx)
	if err != nil {
		return VaultInfo{}, storageReportError("reading vault summary", err)
	}
	physical, err := d.Blobs.Stats(ctx)
	if err != nil {
		return VaultInfo{}, storageReportError("measuring physical storage", err)
	}
	stores, err := storageStoreStatuses(ctx, d, false)
	if err != nil {
		return VaultInfo{}, storageReportError("reading blob-store status", err)
	}
	return VaultInfo{
		VaultID: logical.VaultID, VaultPath: d.VaultRoot,
		LiveFiles: logical.LiveFiles, LiveDirectories: logical.LiveDirectories,
		TrashedNodes: logical.TrashedNodes, ContentVersions: logical.ContentVersions,
		LogicalVersionBytes: logical.LogicalVersionBytes,
		TrackedBlobs:        logical.TrackedBlobs, TrackedBlobBytes: logical.TrackedBlobBytes,
		Storage: StorageStatus{
			LooseBlobs: physical.LooseBlobs, LooseBytes: physical.LooseBytes,
			Packs: physical.Packs, PackStoredBytes: physical.PackStoredBytes,
			PackedBlobs: physical.PackedBlobs, PackedRawBytes: physical.PackedRawBytes,
			PackedStoredBytes: physical.PackedStoredBytes,
			DeadPackedBytes:   physical.DeadPackedBytes,
			Stores:            stores,
		},
	}, nil
}
