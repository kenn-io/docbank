package photostore

import (
	"database/sql"
	"fmt"

	"go.kenn.io/docbank/internal/corestore"
)

type StorageOperationState string

const StorageOperationQueued StorageOperationState = "queued"

const StorageOperationRunning StorageOperationState = "running"

func RequireOneStorageOperationRow(
	result sql.Result, err error, id, action string,
) error {
	if err != nil {
		return fmt.Errorf("%s storage operation %s: %w", action, id, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("reading %s storage operation %s result: %w", action, id, err)
	}
	if affected != 1 {
		return fmt.Errorf("%s storage operation %s: %w", action, id, corestore.ErrNotFound)
	}
	return nil
}
