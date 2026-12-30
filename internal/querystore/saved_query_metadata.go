package querystore

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"go.kenn.io/docbank/internal/corestore"
)

type metadataSavedQuery struct {
	Type        string `json:"type"`
	ID          string `json:"saved_query_id" db:"id"`
	Name        string `json:"name" db:"name"`
	Description string `json:"description" db:"description"`
	Kind        string `json:"kind" db:"kind"`
	Payload     []byte `json:"payload" format:"byte" db:"payload"`
	Fingerprint string `json:"fingerprint" db:"fingerprint"`
	Revision    int64  `json:"revision" db:"revision"`
	CreatedAt   string `json:"created_at" db:"created_at"`
	UpdatedAt   string `json:"updated_at" db:"updated_at"`
}

var SavedQueryMetadata = corestore.NewMetadataTable(corestore.MetadataTable[metadataSavedQuery]{
	Record: metadataSavedQuery{Type: MetadataSavedQueryType}, Table: "saved_queries",
	Insert: importSavedQuery, Suffix: "ORDER BY id", Validate: validateSavedQueryMetadataRecord, CheckExport: true})

func validateSavedQueryMetadataRecord(record metadataSavedQuery) error {
	if record.Type != MetadataSavedQueryType || record.Revision < 1 {
		return errors.New("invalid saved query record")
	}
	if err := corestore.ValidateUUIDv4(record.ID); err != nil {
		return fmt.Errorf("invalid saved query ID: %w", err)
	}
	name, err := normalizeLabelName(record.Name, ErrInvalidSavedQuery)
	if err != nil {
		return err
	}
	if name != record.Name {
		return errors.New("saved query name is not canonical NFC")
	}
	if err := validateSavedQueryDescription(record.Description); err != nil {
		return err
	}
	canonical, fingerprint, err := canonicalizeSavedQueryPayload(record.Kind, record.Payload)
	if err != nil {
		return err
	}
	if !bytes.Equal(canonical, record.Payload) {
		return errors.New("saved query payload is not canonical")
	}
	if record.Fingerprint != fingerprint {
		return errors.New("saved query fingerprint does not match canonical payload")
	}
	if err := corestore.CheckMetadataTime("saved query created_at", record.CreatedAt); err != nil {
		return err
	}
	if err := corestore.CheckMetadataTime("saved query updated_at", record.UpdatedAt); err != nil {
		return err
	}
	if record.UpdatedAt < record.CreatedAt {
		return errors.New("saved query updated_at precedes created_at")
	}
	return nil
}

func importSavedQuery(ctx context.Context, tx *sql.Tx, r metadataSavedQuery, postgres bool) error {
	return insertSavedQueryTx(ctx, tx, SavedQuery{ID: r.ID, Name: r.Name, Description: r.Description, Kind: r.Kind, Payload: r.Payload, Fingerprint: r.Fingerprint, Revision: r.Revision, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}, postgres)
}
