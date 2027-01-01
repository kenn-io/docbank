package querystore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
)

// ProcessingMetadataTables exports the processing records in dependency order.
var ProcessingMetadataTables = processingMetadataTablesForDialect(corestore.MetadataJSONDialect{})

var PostgresProcessingMetadataTables = processingMetadataTablesForDialect(corestore.MetadataJSONDialect{Postgres: true})

func processingMetadataTablesForDialect(d corestore.MetadataJSONDialect) []corestore.MetadataRecordCodec {
	return []corestore.MetadataRecordCodec{
		corestore.NewMetadataTable(corestore.MetadataTable[processingstore.MetadataProcessingIncarnation]{
			Record: processingstore.MetadataProcessingIncarnation{Type: processingstore.MetadataProcessingIncarnationType}, Table: "processing_incarnations",
			Suffix: `i WHERE EXISTS(SELECT 1 FROM processing_consent_grants g WHERE g.incarnation_id=i.incarnation_id)
			OR EXISTS(SELECT 1 FROM processing_consent_revocations r WHERE r.incarnation_id=i.incarnation_id)
			ORDER BY i.incarnation_id`,
			Validate: processingstore.ValidateMetadataProcessingIncarnation,
			Insert:   processingstore.ImportMetadataProcessingIncarnation}),
		processingstore.ProcessingConsentRevocationMetadata, processingstore.ProcessingConsentGrantMetadata,
		corestore.NewMetadataTable(corestore.MetadataTable[processingstore.MetadataProcessingProfile]{
			Record: processingstore.MetadataProcessingProfile{Type: processingstore.MetadataProcessingProfileType}, Table: "processing_profiles",
			Suffix: "ORDER BY profile_fingerprint", Insert: processingstore.ImportMetadataProcessingProfile}),
		corestore.NewMetadataTable(corestore.MetadataTable[processingstore.MetadataRenditionBuild]{
			Record: processingstore.MetadataRenditionBuild{Type: processingstore.MetadataRenditionBuildType}, Table: "rendition_builds",
			Suffix: "ORDER BY build_id", Validate: processingstore.ValidateMetadataRenditionBuild}),
		corestore.NewMetadataTable(corestore.MetadataTable[processingstore.MetadataRenditionArtifact]{
			Record: processingstore.MetadataRenditionArtifact{Type: processingstore.MetadataRenditionArtifactType, State: processingstore.RenditionArtifactVerified},
			Table:  "rendition_artifacts", Suffix: "ORDER BY build_id,artifact_id", Validate: processingstore.ValidateMetadataRenditionArtifact}),
		corestore.NewMetadataTable(corestore.MetadataTable[processingstore.MetadataRenditionUnit]{
			Record: processingstore.MetadataRenditionUnit{Type: processingstore.MetadataRenditionUnitType}, Table: "rendition_units",
			Suffix: "ORDER BY build_id,unit_order,unit_id", Validate: processingstore.ValidateMetadataRenditionUnit}),
		corestore.NewMetadataTable(corestore.MetadataTable[processingstore.MetadataRenditionSegment]{
			Record: processingstore.MetadataRenditionSegment{Type: processingstore.MetadataRenditionSegmentType}, Table: "rendition_lexical_segments",
			Suffix: "ORDER BY build_id,segment_order,segment_id", Validate: processingstore.ValidateMetadataRenditionSegment}),
		corestore.NewMetadataTable(corestore.MetadataTable[processingstore.MetadataRenditionAttachment]{
			Record: processingstore.MetadataRenditionAttachment{Type: processingstore.MetadataRenditionAttachType}, Table: "rendition_attachments",
			Suffix: "ORDER BY content_version_id,profile_fingerprint,attachment_id", Validate: processingstore.ValidateMetadataRenditionAttachment}),
		corestore.NewMetadataTable(corestore.MetadataTable[processingstore.MetadataRenditionHead]{
			Record: processingstore.MetadataRenditionHead{Type: processingstore.MetadataRenditionHeadType}, Table: "rendition_heads",
			Suffix: "ORDER BY content_version_id,profile_fingerprint",
			Validate: func(value processingstore.MetadataRenditionHead) error {
				return processingstore.ValidateRenditionHeadRecord(corestore.RenditionHeadRecord{
					ContentVersionID:             value.ContentVersionID,
					ProcessingProfileFingerprint: value.ProcessingProfileFingerprint,
					AttachmentID:                 value.AttachmentID, PublishedAt: value.PublishedAt,
				})
			},
			Insert: processingstore.ImportMetadataRenditionHead}),
		// The lexical generation writes five tables, which the pristine check counts
		// in its existence-gated loop.
		corestore.NewMetadataTable(corestore.MetadataTable[processingstore.MetadataLexicalGeneration]{
			Record:    processingstore.MetadataLexicalGeneration{Type: processingstore.MetadataLexicalGenerationType},
			ExportAll: photostore.ExportLexicalGenerations, Insert: restoreLexicalGenerationTx}),
		corestore.NewMetadataTable(corestore.MetadataTable[processingstore.MetadataRenditionJob]{
			Record: processingstore.MetadataRenditionJob{Type: processingstore.MetadataRenditionJobType}, Table: "rendition_jobs",
			Validate: processingstore.ValidateMetadataRenditionJob, ExportAll: func(ctx context.Context, q corestore.MetadataQuerier, write corestore.MetadataWrite) error {
				return processingstore.ExportRenditionJobs(ctx, q, write, d)
			}, Insert: processingstore.ImportMetadataRenditionJob}),
		corestore.NewMetadataTable(corestore.MetadataTable[processingstore.MetadataRenditionJobWaiter]{
			Record: processingstore.MetadataRenditionJobWaiter{Type: processingstore.MetadataRenditionJobWaiterType}, Table: "rendition_job_waiters",
			Suffix: "WHERE " + processingstore.BackedUpRenditionJobs(d) + " ORDER BY job_id,waiter_id", CheckExport: true,
			Validate: func(value processingstore.MetadataRenditionJobWaiter) error {
				_, err := processingstore.ValidateMetadataRenditionJobWaiter(value)
				return err
			},
			Insert: processingstore.ImportMetadataRenditionJobWaiter}),
	}
}

func restoreLexicalGenerationTx(
	ctx context.Context, tx *sql.Tx, value processingstore.MetadataLexicalGeneration,
	postgres bool,
) error {
	if err := processingstore.ValidateMetadataLexicalGeneration(value); err != nil {
		return err
	}
	segments := make([]photostore.LexicalManifestRow, 0, value.SegmentCount)
	for _, buildID := range value.BuildIDs {
		buildSegments, err := photostore.ReadCatalogLexicalManifestRowsTx(ctx, tx, buildID)
		if err != nil {
			return err
		}
		segments = append(segments, buildSegments...)
	}
	if len(segments) != value.SegmentCount ||
		photostore.LexicalManifestDigest(segments) != value.ManifestDigest ||
		photostore.LexicalBuildDigest(value.BuildIDs) != value.BuildDigest {
		return fmt.Errorf("restored lexical generation %s has a different immutable manifest",
			value.GenerationID)
	}
	if _, err := extendLexicalStreamTx(ctx, tx, uuid.New().String(), processingstore.LexicalGeneration{}, value.BuildIDs, segments, value.GenerationID, value.BuiltAt, postgres); err != nil {
		return fmt.Errorf("restoring lexical generation %s: %w", value.GenerationID, err)
	}
	if value.Headed {
		if _, err := tx.ExecContext(ctx, `INSERT INTO rendition_lexical_heads(
			singleton,generation_id) VALUES(1,$1)`, value.GenerationID); err != nil {
			return fmt.Errorf("restoring lexical generation %s head: %w", value.GenerationID, err)
		}
	}
	return nil
}

// RebuildRenditionLexicalProjection reconstructs the excluded FTS projection
// solely from restored catalog rows. No provider or network access is involved.
func (s *Query) RebuildRenditionLexicalProjection(ctx context.Context) error {
	var generationID string
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		var activeGenerationID string
		err := tx.QueryRowContext(ctx, `SELECT generation_id
			FROM rendition_lexical_heads WHERE singleton=1`).Scan(&activeGenerationID)
		if err == nil {
			if _, err := loadAndValidateLexicalGenerationTx(ctx, tx, activeGenerationID); err != nil {
				return fmt.Errorf("validating restored lexical projection: %w", err)
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("reading restored lexical projection head: %w", err)
		}
		var heads int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM rendition_heads`).Scan(&heads); err != nil {
			return fmt.Errorf("counting rendition heads for lexical rebuild: %w", err)
		}
		if heads == 0 {
			return nil
		}
		rows, err := photostore.ReadCatalogLexicalManifestRowsTx(ctx, tx, "")
		if err != nil {
			return err
		}
		buildIDs, err := LexicalCatalogBuildIDsTx(ctx, tx)
		if err != nil {
			return err
		}
		generationID = LexicalReplacementGenerationID(rows, buildIDs)
		return nil
	})
	if err != nil || generationID == "" {
		return err
	}
	if _, err := s.StageLexicalGeneration(ctx, generationID); err != nil {
		return fmt.Errorf("rebuilding restored lexical projection: %w", err)
	}
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if err := s.PublishLexicalHeadTx(ctx, tx, generationID); err != nil {
			return fmt.Errorf("publishing rebuilt lexical projection: %w", err)
		}
		return nil
	})
}
