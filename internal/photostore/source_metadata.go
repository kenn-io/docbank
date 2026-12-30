package photostore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
)

// SourceMetadataGeneration is immutable local evidence extracted from one
// exact original blob by one versioned extractor.
type SourceMetadataGeneration struct {
	GenerationID         string
	SourceSHA256         string
	ContractVersion      string
	ExtractorFingerprint string
	CanonicalJSON        []byte
	Checksum             string
	CreatedAt            string
}

// ErrSourceMetadataCorrupt means a stored source-metadata generation no
// longer matches its own canonical checksum. Node reads omit the evidence
// rather than fail; verification reports the corrupt row.
var ErrSourceMetadataCorrupt = errors.New("stored source metadata failed canonical checksum validation")

// SourceMetadataTarget is one retained original missing a generation from the
// current extractor.
type SourceMetadataTarget struct {
	SourceSHA256 string
	Size         int64
}

func ActiveSourceMetadata(
	ctx context.Context, q corestore.MetadataQuerier, sourceSHA256 string,
) (SourceMetadataGeneration, document.SourceMetadataV1, error) {
	var generation SourceMetadataGeneration
	err := q.QueryRowContext(ctx, `SELECT g.generation_id,g.source_sha256,g.contract_version,
		g.extractor_fingerprint,g.canonical_json,g.checksum,g.created_at
		FROM source_metadata_heads h JOIN source_metadata_generations g ON g.generation_id=h.generation_id
		WHERE h.source_sha256=$1`, sourceSHA256).Scan(&generation.GenerationID, &generation.SourceSHA256,
		&generation.ContractVersion, &generation.ExtractorFingerprint, &generation.CanonicalJSON,
		&generation.Checksum, &generation.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return SourceMetadataGeneration{}, document.SourceMetadataV1{}, corestore.ErrNotFound
	}
	if err != nil {
		return SourceMetadataGeneration{}, document.SourceMetadataV1{}, fmt.Errorf("reading active source metadata: %w", err)
	}
	metadata, err := document.DecodeSourceMetadataGenerationV1(generation.CanonicalJSON, generation.ContractVersion, generation.Checksum)
	if err != nil {
		return SourceMetadataGeneration{}, document.SourceMetadataV1{}, fmt.Errorf(
			"source metadata generation %s: %w", generation.GenerationID, ErrSourceMetadataCorrupt)
	}
	return generation, metadata, nil
}
