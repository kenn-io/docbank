package processingstore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"go.kenn.io/docbank/internal/corestore"
)

type EmbeddingOrphanCollection struct {
	InputGenerations int
	VectorSets       int
	Payloads         []string
}

// CollectOrphanEmbeddingArtifactsTx is the shared terminal collection path
// for explicit purge and ordinary derivative GC. Sets own membership; active
// roots can retain either immutable artifact independently.
func (s *Processing) CollectOrphanEmbeddingArtifactsTx(
	ctx context.Context, tx *sql.Tx, asOf string, generationIDs, vectorIDs []string,
) (_ EmbeddingOrphanCollection, retErr error) {
	d := corestore.MetadataJSONDialect{Postgres: s.PostgresSchema != ""}
	var result EmbeddingOrphanCollection
	generations, err := json.Marshal(generationIDs)
	if err != nil {
		return result, err
	}
	vectors, err := json.Marshal(vectorIDs)
	if err != nil {
		return result, err
	}

	// Failed attempts may never stage a set. Once their source authority is
	// superseded, their terminal rows must not keep orphan inputs alive.
	// A current but trashed version remains restorable, so trash alone is
	// deliberately not a reason to discard its work.
	if _, err := tx.ExecContext(ctx, `DELETE FROM embedding_jobs AS j
		WHERE ($1 OR j.generation_id IN (SELECT value FROM `+d.ArrayValues("$2")+`)) AND j.state IN ('completed','failed','abandoned')
		AND EXISTS (SELECT 1 FROM embedding_input_generations g WHERE g.generation_id=j.generation_id
		    AND NOT EXISTS (SELECT 1 FROM embedding_sets s WHERE s.input_generation_id=g.generation_id)
		    AND NOT EXISTS (SELECT 1 FROM content_versions v JOIN nodes n ON n.current_version_id=v.version_id
		        WHERE v.version_id=g.source_version_id AND (g.attachment_id IS NULL OR EXISTS (
		            SELECT 1 FROM rendition_heads h WHERE h.content_version_id=g.source_version_id
		            AND h.profile_fingerprint=g.profile_fingerprint AND h.attachment_id=g.attachment_id))))`, generationIDs == nil, string(generations)); err != nil {
		return result, fmt.Errorf("collecting superseded terminal embedding jobs: %w", err)
	}
	generationRows, err := tx.QueryContext(ctx, `DELETE FROM embedding_input_generations AS g
		WHERE ($1 OR g.generation_id IN (SELECT value FROM `+d.ArrayValues("$2")+`)) AND NOT EXISTS (SELECT 1 FROM embedding_jobs j WHERE j.generation_id=g.generation_id) AND NOT EXISTS (
			SELECT 1 FROM embedding_sets s WHERE s.input_generation_id=g.generation_id
		) AND NOT EXISTS (
			SELECT 1 FROM current_rendition_roots r
			WHERE r.target_kind='embedding_input_generation' AND r.target_id=g.generation_id
			  AND r.active=1 AND (r.expires_at IS NULL OR r.expires_at>$3)
		) RETURNING COALESCE(generation_blob_hash,''),evidence_fingerprint`, generationIDs == nil, string(generations), asOf)
	if err != nil {
		return result, fmt.Errorf("collecting orphan embedding input generations: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, generationRows.Close()) }()
	for generationRows.Next() {
		var blobHash, evidenceHash string
		if err := generationRows.Scan(&blobHash, &evidenceHash); err != nil {
			return result, fmt.Errorf("scanning collected embedding input generation: %w", err)
		}
		result.InputGenerations++
		if blobHash != "" {
			result.Payloads = append(result.Payloads, blobHash, evidenceHash)
		}
	}
	if err := generationRows.Err(); err != nil {
		return result, fmt.Errorf("collecting orphan embedding input generations: %w", err)
	}
	if err := generationRows.Close(); err != nil {
		return result, fmt.Errorf("closing collected embedding input generations: %w", err)
	}

	vectorRows, err := tx.QueryContext(ctx, `DELETE FROM embedding_vector_sets AS v
		WHERE ($1 OR v.vector_set_id IN (SELECT value FROM `+d.ArrayValues("$2")+`)) AND NOT EXISTS (
			SELECT 1 FROM embedding_sets s WHERE s.vector_set_id=v.vector_set_id
		) AND NOT EXISTS (
			SELECT 1 FROM current_rendition_roots r
			WHERE r.active=1 AND (r.expires_at IS NULL OR r.expires_at>$3) AND (
				(r.target_kind='embedding_vector_set' AND r.target_id=v.vector_set_id) OR
				(r.target_kind='embedding_payload' AND r.target_id=v.payload_blob_hash)
			)
		) RETURNING vector_set_id, payload_blob_hash`, vectorIDs == nil, string(vectors), asOf)
	if err != nil {
		return result, fmt.Errorf("collecting orphan embedding vector sets: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, vectorRows.Close()) }()
	var deletedVectorSetIDs []string
	for vectorRows.Next() {
		var vectorSetID, payloadHash string
		if err := vectorRows.Scan(&vectorSetID, &payloadHash); err != nil {
			return result, fmt.Errorf("scanning collected embedding vector set: %w", err)
		}
		result.VectorSets++
		deletedVectorSetIDs = append(deletedVectorSetIDs, vectorSetID)
		result.Payloads = append(result.Payloads, payloadHash)
	}
	if err := vectorRows.Err(); err != nil {
		return result, fmt.Errorf("collecting orphan embedding vector sets: %w", err)
	}
	if err := vectorRows.Close(); err != nil {
		return result, fmt.Errorf("closing collected embedding vector sets: %w", err)
	}

	if len(deletedVectorSetIDs) > 0 {
		// Deleting canonical vector sets cascades to embedding_vector_rows.
		// Bump revision on any generation referencing those sets and clear any
		// affected head checksum so active leased readers observe
		// ErrVectorIndexSourceStale instead of missing catalog rows.
		deletedSetsJSON, err := json.Marshal(deletedVectorSetIDs)
		if err != nil {
			return result, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE vector_index_generations
			SET revision = revision + 1
			WHERE generation_id IN (
				SELECT DISTINCT generation_id FROM vector_index_sets
				WHERE vector_set_id IN (SELECT value FROM `+d.ArrayValues("$1")+`)
			)`, string(deletedSetsJSON)); err != nil {
			return result, fmt.Errorf("fencing vector index generations for purged vector sets: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE vector_index_heads
			SET source_manifest_checksum = ''
			WHERE generation_id IN (
				SELECT DISTINCT generation_id FROM vector_index_sets
				WHERE vector_set_id IN (SELECT value FROM `+d.ArrayValues("$1")+`)
			)`, string(deletedSetsJSON)); err != nil {
			return result, fmt.Errorf("invalidating vector index heads for purged vector sets: %w", err)
		}
	}

	if generationIDs == nil {
		if _, err := tx.ExecContext(ctx, `DELETE FROM embedding_vector_spaces AS v
		WHERE NOT EXISTS (SELECT 1 FROM embedding_jobs j WHERE j.vector_space_id=v.vector_space_id)
		  AND NOT EXISTS (SELECT 1 FROM embedding_sets s WHERE s.vector_space_id=v.vector_space_id)
		  AND NOT EXISTS (SELECT 1 FROM embedding_vector_sets s WHERE s.vector_space_id=v.vector_space_id)
		  AND NOT EXISTS (SELECT 1 FROM vector_index_generations g WHERE g.vector_space_id=v.vector_space_id)`); err != nil {
			return result, fmt.Errorf("collecting orphan embedding vector spaces: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM vector_index_unsupported_spaces
		WHERE NOT EXISTS (SELECT 1 FROM embedding_vector_spaces v WHERE v.vector_space_id=vector_index_unsupported_spaces.vector_space_id)`); err != nil {
			return result, fmt.Errorf("collecting orphan unsupported vector spaces: %w", err)
		}
	}
	payloads, err := json.Marshal(result.Payloads)
	if err != nil {
		return result, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM current_rendition_roots WHERE
 (target_kind='embedding_input_generation' AND ($1 OR target_id IN (SELECT value FROM `+d.ArrayValues("$2")+`)) AND NOT EXISTS (SELECT 1 FROM embedding_input_generations g WHERE g.generation_id=target_id)) OR
 (target_kind='embedding_vector_set' AND ($3 OR target_id IN (SELECT value FROM `+d.ArrayValues("$4")+`)) AND NOT EXISTS (SELECT 1 FROM embedding_vector_sets v WHERE v.vector_set_id=target_id)) OR
 (target_kind='embedding_payload' AND ($5 OR target_id IN (SELECT value FROM `+d.ArrayValues("$6")+`)) AND NOT EXISTS (SELECT 1 FROM embedding_vector_sets v WHERE v.payload_blob_hash=target_id))`,
		generationIDs == nil, string(generations), vectorIDs == nil, string(vectors), vectorIDs == nil, string(payloads)); err != nil {
		return result, fmt.Errorf("removing collected embedding roots: %w", err)
	}

	return result, nil
}
