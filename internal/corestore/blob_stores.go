package corestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const (
	BlobStoreKindFilesystem    = "filesystem"
	BlobStoreRolePrimary       = "primary"
	BlobStoreLifecycleActive   = "active"
	BlobStoreLifecycleDraining = "draining"
	PrimaryBlobStoreName       = "primary"
	PrimaryBlobStoreBinding    = "builtin-primary"
)

// BlobStore is one stable physical-store identity in the local placement
// catalog. Binding names refer to machine-local configuration; their resolved
// paths or credentials never enter SQLite.
type BlobStore struct {
	ID             string
	Name           string
	Kind           string
	Role           string
	Lifecycle      string
	Binding        string
	OwnershipEpoch string
	CreatedAt      time.Time
}

func EnsurePrimaryBlobStoreTx(ctx context.Context, tx *sql.Tx) (BlobStore, error) {
	store, err := PrimaryBlobStoreTx(ctx, tx)
	if err == nil {
		return store, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return BlobStore{}, err
	}
	id, err := NewUUIDv4()
	if err != nil {
		return BlobStore{}, fmt.Errorf("creating primary blob-store identity: %w", err)
	}
	epoch, err := NewUUIDv4()
	if err != nil {
		return BlobStore{}, fmt.Errorf("creating primary ownership epoch: %w", err)
	}
	createdAt := NowRFC3339()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO blob_stores(
			store_id, name, kind, role, lifecycle, binding, ownership_epoch, created_at
		) VALUES($1, $2, $3, $4, $5, $6, $7, $8)`,
		id, PrimaryBlobStoreName, BlobStoreKindFilesystem, BlobStoreRolePrimary,
		BlobStoreLifecycleActive, PrimaryBlobStoreBinding, epoch, createdAt,
	); err != nil {
		return BlobStore{}, fmt.Errorf("creating primary blob store: %w", err)
	}
	return BlobStore{
		ID: id, Name: PrimaryBlobStoreName, Kind: BlobStoreKindFilesystem,
		Role: BlobStoreRolePrimary, Lifecycle: BlobStoreLifecycleActive,
		Binding: PrimaryBlobStoreBinding, OwnershipEpoch: epoch,
		CreatedAt: ParseStoredTime(createdAt),
	}, nil
}

func PrimaryBlobStoreTx(ctx context.Context, tx *sql.Tx) (BlobStore, error) {
	return ScanBlobStore(tx.QueryRowContext(ctx, `
		SELECT store_id, name, kind, role, lifecycle, binding, ownership_epoch, created_at
		FROM blob_stores WHERE role = $1`, BlobStoreRolePrimary))
}

// PrimaryBlobStore returns the fixed local filesystem store.
func (s *Core) PrimaryBlobStore(ctx context.Context) (BlobStore, error) {
	store, err := ScanBlobStore(s.DB.QueryRowContext(ctx, `
		SELECT store_id, name, kind, role, lifecycle, binding, ownership_epoch, created_at
		FROM blob_stores WHERE role = $1`, BlobStoreRolePrimary))
	if errors.Is(err, sql.ErrNoRows) {
		return BlobStore{}, errors.New("primary blob store is missing")
	}
	return store, err
}

func ScanBlobStore(row Scanner) (BlobStore, error) {
	var store BlobStore
	var createdAt string
	if err := row.Scan(
		&store.ID, &store.Name, &store.Kind, &store.Role, &store.Lifecycle,
		&store.Binding, &store.OwnershipEpoch, &createdAt,
	); err != nil {
		return BlobStore{}, err
	}
	if err := ValidateUUIDv4(store.ID); err != nil {
		return BlobStore{}, fmt.Errorf("validating blob-store identity: %w", err)
	}
	if err := ValidateUUIDv4(store.OwnershipEpoch); err != nil {
		return BlobStore{}, fmt.Errorf("validating blob-store ownership epoch: %w", err)
	}
	created, err := time.Parse(TimestampLayout, createdAt)
	if err != nil {
		return BlobStore{}, fmt.Errorf("parsing blob-store creation time: %w", err)
	}
	store.CreatedAt = created
	if store.Name == "" || store.Kind == "" || store.Role == "" ||
		store.Lifecycle == "" || store.Binding == "" {
		return BlobStore{}, errors.New("blob store has an empty required field")
	}
	return store, nil
}

func ParseStoredTime(raw string) time.Time {
	value, _ := time.Parse(TimestampLayout, raw)
	return value
}
