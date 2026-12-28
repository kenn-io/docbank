package photostore

import (
	"context"
	"database/sql"
	"fmt"

	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
)

func installAuditedContentVersionTx(
	ctx context.Context, tx *sql.Tx, store *Photos, node corestore.Node,
	blobHash string, size int64, mimeType, transitionKind string, sourceVersionID *string,
	physical ...corestore.BlobPhysical,
) (corestore.Node, corestore.ContentVersion, error) {
	if transitionKind != "content_replace" && transitionKind != "content_revert" {
		return corestore.Node{}, corestore.ContentVersion{}, fmt.Errorf(
			"unsupported audited content transition %q", transitionKind,
		)
	}
	if (transitionKind == "content_revert") != (sourceVersionID != nil) {
		return corestore.Node{}, corestore.ContentVersion{}, fmt.Errorf(
			"audited %s has inconsistent source-version authority", transitionKind,
		)
	}
	authority, scopes, nodeSequence, err := store.LoadAuditedNodeAuthority(ctx, tx, node.ID)
	if err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, err
	}
	operation, err := corestore.NewContentVersionOperation()
	if err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, err
	}
	if transitionKind == "content_replace" {
		if err := store.EnsureBlobTx(ctx, tx, blobHash, size, physical...); err != nil {
			return corestore.Node{}, corestore.ContentVersion{}, err
		}
	}
	prior, err := corestore.ScanContentVersion(tx.QueryRowContext(ctx,
		`SELECT `+corestore.ContentVersionCols+` FROM content_versions WHERE version_id=$1`,
		node.CurrentVersionID,
	))
	if err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, fmt.Errorf("reading audited prior content: %w", err)
	}
	updated, version, err := store.installContentVersionWithOperationTx(
		ctx, tx, node, blobHash, size, mimeType, transitionKind, sourceVersionID, operation,
	)
	if err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, err
	}
	if err := auditstore.PersistAuditedContentTransition(
		ctx, tx, store.Vault, nodeSequence, authority, scopes,
		node, updated, prior, version,
	); err != nil {
		return corestore.Node{}, corestore.ContentVersion{}, err
	}
	return updated, version, nil
}
