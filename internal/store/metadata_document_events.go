package store

import (
	"context"
	"errors"
	"fmt"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
	"go.kenn.io/kit/packstore"
)

type MetadataProvenanceVersionBinding struct {
	Type               string `json:"type"`
	ProvenanceIdentity string `json:"provenance_identity" db:"provenance_identity"`
	ContentVersionID   string `json:"content_version_id" db:"content_version_id"`
	ObservedAt         string `json:"observed_at" db:"observed_at"`
	BasisRef           string `json:"basis_ref" db:"basis_ref"`
}

var provenanceVersionBindingMetadata = corestore.NewMetadataTable(corestore.MetadataTable[MetadataProvenanceVersionBinding]{
	Record: MetadataProvenanceVersionBinding{Type: vaultrecord.MetadataProvenanceVersionBindingType},
	Table:  "provenance_version_bindings", Suffix: "ORDER BY provenance_identity,content_version_id",
	Validate: validateProvenanceVersionBindingRecord, CheckExport: true})

func validateProvenanceVersionBindingRecord(record MetadataProvenanceVersionBinding) error {
	if record.Type != vaultrecord.MetadataProvenanceVersionBindingType {
		return errors.New("invalid provenance version binding record")
	}
	if _, err := packstore.ParseHash(record.ProvenanceIdentity); err != nil {
		return fmt.Errorf("invalid provenance binding identity: %w", err)
	}
	if err := corestore.ValidateUUIDv4(record.ContentVersionID); err != nil {
		return fmt.Errorf("invalid provenance binding content version ID: %w", err)
	}
	if err := corestore.CheckMetadataTime("provenance binding observed_at", record.ObservedAt); err != nil {
		return err
	}
	if record.BasisRef != vaultrecord.ProvenanceVersionBindingBasis {
		return fmt.Errorf("invalid provenance binding basis %q", record.BasisRef)
	}
	return nil
}

func validateProvenanceVersionBindingRelations(ctx context.Context, tx corestore.MetadataQuerier) error {
	var invalid bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM provenance_version_bindings b
		JOIN provenance p ON p.identity=b.provenance_identity
		JOIN content_versions cv ON cv.version_id=b.content_version_id
		WHERE p.node_id != cv.node_id
	)`).Scan(&invalid); err != nil {
		return fmt.Errorf("validating provenance version binding relations: %w", err)
	}
	if invalid {
		return errors.New("provenance binding and content version belong to different nodes")
	}
	return nil
}
