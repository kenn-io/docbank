package peoplestore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/vaultrecord"
	"go.kenn.io/kit/packstore"
)

func InsertSourceMetadataGenerationTx(ctx context.Context, tx *sql.Tx, generation photostore.SourceMetadataGeneration, pdfFacts string, idempotent bool) error {
	columns := "generation_id,source_sha256,contract_version,extractor_fingerprint,canonical_json,checksum,created_at"
	args := []any{generation.GenerationID, generation.SourceSHA256, generation.ContractVersion,
		generation.ExtractorFingerprint, generation.CanonicalJSON, generation.Checksum, generation.CreatedAt}
	if pdfFacts != "" {
		columns += ",pdf_query_facts"
		args = append(args, pdfFacts)
	}
	conflict := ""
	if idempotent {
		conflict = " ON CONFLICT(source_sha256,contract_version,extractor_fingerprint) DO NOTHING"
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO source_metadata_generations(`+columns+`) VALUES(`+corestore.NumberedPlaceholders(len(args), 0)+`)`+conflict, args...)
	return err
}

// SourceMetadataAttachmentFacts are attachment-scoped facts joined at read
// time. They deliberately are not copied into content-derived evidence.
type SourceMetadataAttachmentFacts struct {
	NodeID           int64  `json:"node_id"`
	ContentVersionID string `json:"content_version_id"`
	Filename         string `json:"filename,omitempty"`
	Extension        string `json:"extension,omitempty"`
	Path             string `json:"path,omitempty"`
	SourcePath       string `json:"source_path,omitempty"`
	IngestedAt       string `json:"ingested_at,omitempty"`
	FilesystemMTime  string `json:"filesystem_mtime,omitempty"`
}

// SourceMetadataView combines immutable byte-derived evidence with the
// attachment facts appropriate to the requested content version.
type SourceMetadataView struct {
	Version    corestore.ContentVersion
	Generation photostore.SourceMetadataGeneration
	Metadata   document.SourceMetadataV1
	Attachment SourceMetadataAttachmentFacts
}

// NodeSourceMetadataView binds a node, its path, and any active source
// metadata to one read snapshot.
type NodeSourceMetadataView struct {
	Node           corestore.Node
	Path           string
	SourceMetadata *SourceMetadataView
}

func SourceMetadataGenerationID(source, contract, fingerprint, checksum string) string {
	h := sha256.New()
	for _, value := range []string{source, contract, fingerprint, checksum} {
		_, _ = fmt.Fprintf(h, "%d:%s", len(value), value)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// PublishSourceMetadata validates and atomically publishes one immutable
// generation and selects it as the active head, including on republication.
// Fingerprints identify extractors but do not order them by age.
func (s *People) PublishSourceMetadata(
	ctx context.Context, sourceSHA256, extractorFingerprint string, canonical []byte,
) (photostore.SourceMetadataGeneration, error) {
	parsed, err := packstore.ParseHash(sourceSHA256)
	if err != nil || parsed.String() != sourceSHA256 {
		return photostore.SourceMetadataGeneration{}, errors.New("source metadata SHA-256 identity is invalid")
	}
	fingerprint, fingerprintErr := packstore.ParseHash(extractorFingerprint)
	if fingerprintErr != nil || fingerprint.String() != extractorFingerprint {
		return photostore.SourceMetadataGeneration{}, errors.New("source metadata extractor fingerprint is invalid")
	}
	metadata, checksum, err := document.DecodeSourceMetadataV1(canonical)
	if err != nil {
		return photostore.SourceMetadataGeneration{}, fmt.Errorf("validating source metadata: %w", err)
	}
	photoFields, err := photostore.PhotoTechnicalFieldsForMetadata(metadata)
	if err != nil {
		return photostore.SourceMetadataGeneration{}, fmt.Errorf("projecting photo technical metadata: %w", err)
	}
	var pdfFacts string
	if s.PostgresSchema != "" {
		pdfFacts, err = querystore.EncodePDFQueryFacts(metadata)
		if err != nil {
			return photostore.SourceMetadataGeneration{}, fmt.Errorf("projecting PDF query facts: %w", err)
		}
	}
	generation := photostore.SourceMetadataGeneration{
		SourceSHA256: sourceSHA256, ContractVersion: metadata.ContractVersion,
		ExtractorFingerprint: extractorFingerprint, CanonicalJSON: append([]byte(nil), canonical...),
		Checksum: checksum, CreatedAt: corestore.NowRFC3339(),
	}
	generation.GenerationID = SourceMetadataGenerationID(sourceSHA256, metadata.ContractVersion,
		extractorFingerprint, checksum)
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if execErr := InsertSourceMetadataGenerationTx(ctx, tx, generation, pdfFacts, true); execErr != nil {
			return fmt.Errorf("recording source metadata: %w", execErr)
		}
		var stored photostore.SourceMetadataGeneration
		if scanErr := tx.QueryRowContext(ctx, `SELECT generation_id,source_sha256,contract_version,
			extractor_fingerprint,canonical_json,checksum,created_at FROM source_metadata_generations
			WHERE source_sha256=$1 AND contract_version=$2 AND extractor_fingerprint=$3`,
			sourceSHA256, metadata.ContractVersion, extractorFingerprint).Scan(
			&stored.GenerationID, &stored.SourceSHA256, &stored.ContractVersion,
			&stored.ExtractorFingerprint, &stored.CanonicalJSON, &stored.Checksum, &stored.CreatedAt); scanErr != nil {
			return fmt.Errorf("reading source metadata generation: %w", scanErr)
		}
		if stored.GenerationID != generation.GenerationID || stored.Checksum != checksum ||
			!bytes.Equal(stored.CanonicalJSON, canonical) {
			return errors.New("source metadata extractor identity already has different evidence")
		}
		generation = stored
		inserted, err := s.InsertPhotoTechnicalMetadataTx(ctx, tx, generation.GenerationID, photoFields)
		if err != nil {
			return fmt.Errorf("recording photo technical metadata: %w", err)
		}
		var activeGeneration, activeChecksum string
		headErr := tx.QueryRowContext(ctx, `SELECT h.generation_id,g.checksum FROM source_metadata_heads h
			JOIN source_metadata_generations g ON g.generation_id=h.generation_id
			WHERE h.source_sha256=$1`, sourceSHA256).Scan(&activeGeneration, &activeChecksum)
		if headErr != nil && !errors.Is(headErr, sql.ErrNoRows) {
			return fmt.Errorf("reading active source metadata head: %w", headErr)
		}
		if activeGeneration == generation.GenerationID {
			if inserted {
				return s.RefreshSourceMetadataPhotosTx(ctx, tx, sourceSHA256)
			}
			return nil
		}
		if _, execErr := tx.ExecContext(ctx, `INSERT INTO source_metadata_heads(source_sha256,generation_id,published_at)
			VALUES($1,$2,$3) ON CONFLICT(source_sha256) DO UPDATE SET
			generation_id=excluded.generation_id,published_at=excluded.published_at`,
			sourceSHA256, generation.GenerationID, corestore.NowRFC3339()); execErr != nil {
			return execErr
		}
		if err := s.RefreshSourceMetadataPhotosTx(ctx, tx, sourceSHA256); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT version_id FROM content_versions WHERE blob_hash=$1`, sourceSHA256)
		if err != nil {
			return fmt.Errorf("reading source metadata versions: %w", err)
		}
		defer func() { _ = rows.Close() }()
		var versionIDs []string
		for rows.Next() {
			var versionID string
			if err := rows.Scan(&versionID); err != nil {
				return err
			}
			versionIDs = append(versionIDs, versionID)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if _, err = s.InvalidateDocumentEventsForVersionsTx(ctx, tx, versionIDs); err != nil {
			return err
		}
		if activeChecksum == generation.Checksum {
			return nil
		}
		return corestore.RecordProcessedTx(ctx, tx, "", sourceSHA256)
	})
	return generation, err
}

// ActiveSourceMetadata returns the selected generation for one retained blob.
func (s *People) ActiveSourceMetadata(ctx context.Context, sourceSHA256 string) (photostore.SourceMetadataGeneration, document.SourceMetadataV1, error) {
	return photostore.ActiveSourceMetadata(ctx, s.DB, sourceSHA256)
}

// MissingSourceMetadataTargetsAfter returns the next ordered page after one
// SHA-256 cursor so permanently failing originals cannot pin the first batch.
func (s *People) MissingSourceMetadataTargetsAfter(
	ctx context.Context, fingerprint, afterSHA256 string, limit int,
) ([]photostore.SourceMetadataTarget, error) {
	if limit < 1 || limit > 1000 {
		return nil, errors.New("source metadata backfill limit must be between 1 and 1000")
	}
	if afterSHA256 != "" {
		if err := processingstore.ValidateCatalogSHA256(afterSHA256, "source metadata backfill cursor"); err != nil {
			return nil, err
		}
	}
	// Shared originals need one retention check, not a join for each version.
	rows, err := s.DB.QueryContext(ctx, `SELECT b.hash,b.size FROM blobs b
		WHERE b.hash>$1
			AND NOT EXISTS (SELECT 1 FROM source_metadata_generations g
				WHERE g.source_sha256=b.hash AND g.contract_version=$2
					AND g.extractor_fingerprint=$3 AND g.generation_id IS NOT NULL)
			AND EXISTS (SELECT 1 FROM content_versions v WHERE v.blob_hash=b.hash)
		ORDER BY b.hash LIMIT $4`,
		afterSHA256, document.SourceMetadataContractV1, fingerprint, limit)
	if err != nil {
		return nil, fmt.Errorf("listing missing source metadata: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var targets []photostore.SourceMetadataTarget
	for rows.Next() {
		var target photostore.SourceMetadataTarget
		if err := rows.Scan(&target.SourceSHA256, &target.Size); err != nil {
			return nil, err
		}
		targets = append(targets, target)
	}
	return targets, rows.Err()
}

// ContentVersionSourceMetadata joins active evidence with attachment facts for
// an authenticated content-version detail read.
func (s *People) ContentVersionSourceMetadata(ctx context.Context, versionID string) (SourceMetadataView, error) {
	if err := corestore.ValidateUUIDv4(versionID); err != nil {
		return SourceMetadataView{}, fmt.Errorf("content version %q: %w", versionID, corestore.ErrNotFound)
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return SourceMetadataView{}, fmt.Errorf("starting source-metadata snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	version, err := corestore.ScanContentVersion(tx.QueryRowContext(ctx,
		`SELECT `+corestore.ContentVersionCols+` FROM content_versions WHERE version_id = $1`, versionID))
	if err != nil {
		return SourceMetadataView{}, fmt.Errorf("content version %q: %w", versionID, err)
	}
	node, err := corestore.NodeByIDTx(ctx, tx, version.NodeID)
	if err != nil {
		return SourceMetadataView{}, err
	}
	view, err := sourceMetadataViewForVersion(ctx, tx, version, node, "")
	if err != nil {
		return SourceMetadataView{}, err
	}
	if err := tx.Commit(); err != nil {
		return SourceMetadataView{}, fmt.Errorf("closing source-metadata snapshot: %w", err)
	}
	return view, nil
}

// sourceMetadataViewForVersion joins the active generation for the version's
// bytes with attachment facts. livePath is the node's current path when the
// caller already computed it; an empty value is computed here for a live
// current version.
func sourceMetadataViewForVersion(
	ctx context.Context, q corestore.MetadataQuerier, version corestore.ContentVersion, node corestore.Node, livePath string,
) (SourceMetadataView, error) {
	generation, metadata, err := photostore.ActiveSourceMetadata(ctx, q, version.BlobHash)
	if err != nil {
		return SourceMetadataView{}, err
	}
	facts := SourceMetadataAttachmentFacts{NodeID: node.ID, ContentVersionID: version.ID}
	if version.ID == node.CurrentVersionID && node.TrashedAt == nil {
		facts.Filename = node.Name
		facts.Extension = strings.ToLower(filepath.Ext(node.Name))
		facts.Path = livePath
		if facts.Path == "" {
			facts.Path, err = corestore.PathOf(ctx, q, node.ID)
			if err != nil {
				return SourceMetadataView{}, err
			}
		}
		var sourceKind string
		err = q.QueryRowContext(ctx, `SELECT p.original_path,COALESCE(p.original_mtime,''),i.started_at,i.source_kind
			FROM provenance p JOIN ingests i ON i.id=p.ingest_id WHERE p.node_id=$1
			AND NOT EXISTS(SELECT 1 FROM provenance successor WHERE successor.supersedes=p.identity)
			ORDER BY `+corestore.LatestProvenanceOrderSQL+` LIMIT 1`, node.ID).Scan(
			&facts.SourcePath, &facts.FilesystemMTime, &facts.IngestedAt, &sourceKind)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return SourceMetadataView{}, fmt.Errorf("reading source-metadata provenance: %w", err)
		}
		if sourceKind == "url" {
			facts.SourcePath = vaultrecord.SourceURLPath(facts.SourcePath)
		}
	}
	return SourceMetadataView{
		Version: version, Generation: generation, Metadata: metadata, Attachment: facts,
	}, nil
}

// NodeSourceMetadataViewByID returns one node detail from a single read snapshot.
func (s *People) NodeSourceMetadataViewByID(ctx context.Context, id int64) (NodeSourceMetadataView, error) {
	return s.NodeSourceMetadataView(ctx, func(tx *sql.Tx) (corestore.Node, error) {
		return corestore.NodeByIDTx(ctx, tx, id)
	})
}

// NodeSourceMetadataViewByPath resolves a live path and returns one node detail
// from a single read snapshot.
func (s *People) NodeSourceMetadataViewByPath(ctx context.Context, path string) (NodeSourceMetadataView, error) {
	return s.NodeSourceMetadataView(ctx, func(tx *sql.Tx) (corestore.Node, error) {
		return s.NodeByPathIn(ctx, tx, path)
	})
}

func (s *People) NodeSourceMetadataView(
	ctx context.Context, resolve func(*sql.Tx) (corestore.Node, error),
) (NodeSourceMetadataView, error) {
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return NodeSourceMetadataView{}, fmt.Errorf("starting node source-metadata snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	node, err := resolve(tx)
	if err != nil {
		return NodeSourceMetadataView{}, err
	}
	nodeView, err := corestore.NodeViewForNode(ctx, tx, node)
	if err != nil {
		return NodeSourceMetadataView{}, err
	}
	view := NodeSourceMetadataView{Node: nodeView.Node, Path: nodeView.Path}
	if !node.IsDir() && node.CurrentVersionID != "" {
		version, versionErr := corestore.ScanContentVersion(tx.QueryRowContext(ctx,
			`SELECT `+corestore.ContentVersionCols+` FROM content_versions WHERE version_id = $1 AND node_id = $2`,
			node.CurrentVersionID, node.ID))
		if versionErr != nil {
			return NodeSourceMetadataView{}, versionErr
		}
		metadata, metadataErr := sourceMetadataViewForVersion(ctx, tx, version, node, nodeView.Path)
		if metadataErr == nil {
			view.SourceMetadata = &metadata
		} else if !errors.Is(metadataErr, corestore.ErrNotFound) && !errors.Is(metadataErr, photostore.ErrSourceMetadataCorrupt) {
			return NodeSourceMetadataView{}, metadataErr
		}
	}
	if err := tx.Commit(); err != nil {
		return NodeSourceMetadataView{}, fmt.Errorf("closing node source-metadata snapshot: %w", err)
	}
	return view, nil
}
