package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/docbank/internal/query"
)

func (s *Store) latestIngestObservationMatchesTx(ctx context.Context, tx *sql.Tx, nodeID int64, run IngestRun, path, mtime, versionID string) (bool, error) {
	var matches bool
	err := tx.QueryRowContext(ctx, `WITH active AS (
  SELECT p.identity, p.original_path, COALESCE(p.original_mtime,'') AS mtime, i.source_kind, i.started_at
  FROM provenance p JOIN ingests i ON i.id=p.ingest_id
  WHERE p.node_id=$1 AND NOT EXISTS (SELECT 1 FROM provenance successor WHERE successor.supersedes=p.identity)),
latest AS (SELECT identity, started_at FROM active ORDER BY started_at DESC, identity DESC LIMIT 1)
SELECT EXISTS (SELECT 1 FROM active a, latest l
  WHERE a.source_kind=$2 AND a.original_path=$3 AND a.mtime=$4
    AND EXISTS (SELECT 1 FROM provenance_version_bindings b WHERE b.provenance_identity=a.identity AND b.content_version_id=$5)
    AND (a.identity=l.identity OR $6 <= l.started_at))`, nodeID,
		storedString(s.postgresSchema != "", run.record.SourceKind), storedString(s.postgresSchema != "", path), mtime, versionID, run.record.StartedAt).Scan(&matches)
	return matches, err
}

// RejectedIngestObservationError identifies a buffered observation that cannot be recorded.
type RejectedIngestObservationError struct {
	Path        string
	Err         error
	observation skippedIngestObservation
}

func (e *RejectedIngestObservationError) Error() string { return e.Err.Error() }
func (e *RejectedIngestObservationError) Unwrap() error { return e.Err }

func ingestObservationFact(run IngestRun, nodeID int64, path, mtime string) (metadataProvenance, error) {
	fact := metadataProvenance{Type: metadataProvenanceType, NodeID: nodeID, IngestID: run.ID(), OriginalPath: path}
	if mtime != "" {
		fact.OriginalMTime = &mtime
	}
	identity, err := provenanceIdentity(fact)
	fact.Identity = identity
	return fact, err
}

// IngestFileWithMembership performs one logical operational import. When the
// bytes already identify an existing node, it records that node as a member of
// run without creating a content version or reporting added content.
func (s *Store) IngestFileWithMembership(
	ctx context.Context, run IngestRun, parentID int64,
	name, blobHash string, size int64, mimeType, originalPath, originalMtime string,
	physical ...BlobPhysical,
) (Node, bool, error) {
	if err := requireOperationalIngestRun(run); err != nil {
		return Node{}, false, err
	}
	receipt, added, _, err := s.ingestFile(
		ctx, run, parentID, name, blobHash, size, mimeType, originalPath, originalMtime,
		ingestFileOptions{observeMembership: true}, physical...,
	)
	return receipt.Node, added, err
}

// IngestFileWithMembershipPlanned binds directory resolution and creation to
// the transaction that publishes the labeled filesystem observation.
func (s *Store) IngestFileWithMembershipPlanned(
	ctx context.Context, run IngestRun, plan IngestDirectoryPlan,
	name, blobHash string, size int64, mimeType, originalPath, originalMtime string,
	physical ...BlobPhysical,
) (Node, bool, IngestDirectoryResolution, error) {
	if err := requireOperationalIngestRun(run); err != nil {
		return Node{}, false, IngestDirectoryResolution{}, err
	}
	if run.initialLabel == nil {
		return Node{}, false, IngestDirectoryResolution{},
			errors.New("planned filesystem ingest requires an initial label")
	}
	receipt, added, resolution, err := s.ingestFile(
		ctx, run, 0, name, blobHash, size, mimeType, originalPath, originalMtime,
		ingestFileOptions{observeMembership: true, directoryPlan: &plan}, physical...,
	)
	return receipt.Node, added, resolution, err
}

// IngestFileExactPlanned is the exact-create form of a planned labeled
// filesystem import.
func (s *Store) IngestFileExactPlanned(
	ctx context.Context, run IngestRun, plan IngestDirectoryPlan,
	name, blobHash string, size int64, mimeType, originalPath, originalMtime string,
	physical ...BlobPhysical,
) (Node, IngestDirectoryResolution, error) {
	if err := requireOperationalIngestRun(run); err != nil {
		return Node{}, IngestDirectoryResolution{}, err
	}
	if run.initialLabel == nil {
		return Node{}, IngestDirectoryResolution{},
			errors.New("planned filesystem ingest requires an initial label")
	}
	receipt, _, resolution, err := s.ingestFile(
		ctx, run, 0, name, blobHash, size, mimeType, originalPath, originalMtime,
		ingestFileOptions{exact: true, directoryPlan: &plan}, physical...,
	)
	return receipt.Node, resolution, err
}

func requireOperationalIngestRun(run IngestRun) error {
	// Watch imports require the dedicated APIs that maintain source cursors.
	if run.operationalWatch || query.IsEmbeddedSourceKind(run.record.SourceKind) {
		return fmt.Errorf("operational ingest observation rejects source kind %q", run.record.SourceKind)
	}
	return nil
}

// observeOperationalIngestTx publishes one operational membership fact and
// advances the node observation. The caller admits the run in this transaction.
// Identical facts are idempotent within a run.
func (s *Store) observeOperationalIngestTx(
	ctx context.Context, tx *sql.Tx, run IngestRun, prior Node, fact metadataProvenance, ingestAdded bool, observedVersionID string,
) (Node, error) {
	if err := requireOperationalIngestRun(run); err != nil {
		return Node{}, err
	}
	if err := validateProvenanceRecord(fact); err != nil {
		return Node{}, fmt.Errorf("validating operational ingest observation: %w", err)
	}
	var exists bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM provenance WHERE identity=$1)`, fact.Identity,
	).Scan(&exists); err != nil {
		return Node{}, fmt.Errorf("checking operational ingest observation: %w", err)
	}
	if exists {
		return prior, nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO provenance(
		identity,node_id,ingest_id,original_path,original_mtime,supersedes
	) VALUES($1,$2,$3,$4,$5,NULL)`, fact.Identity, fact.NodeID, fact.IngestID,
		storedString(s.postgresSchema != "", fact.OriginalPath), fact.OriginalMTime); err != nil {
		return Node{}, fmt.Errorf("recording operational ingest observation: %w", err)
	}
	operation, err := newContentVersionOperation()
	if err != nil {
		return Node{}, err
	}
	var binding *ProvenanceVersionBinding
	if observedVersionID != "" {
		binding = &ProvenanceVersionBinding{ProvenanceIdentity: fact.Identity, ContentVersionID: observedVersionID,
			ObservedAt: operation.recordedAt, BasisRef: provenanceVersionBindingBasis}
		if err := s.bindProvenanceVersionTx(ctx, tx, *binding); err != nil {
			return Node{}, fmt.Errorf("binding operational ingest observation: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE photo_files SET source_provenance_identity=$1 WHERE node_id=$2 AND source_provenance_identity IS NULL`, fact.Identity, prior.ID); err != nil {
		return Node{}, fmt.Errorf("recording first photo source: %w", err)
	}
	if err := bumpRevisionTx(ctx, tx, prior.ID, operation.recordedAt); err != nil {
		return Node{}, err
	}
	resulting, err := nodeByIDTx(ctx, tx, prior.ID)
	if err != nil {
		return Node{}, err
	}
	if err := s.refreshPhotoTimelineTx(ctx, tx, prior.ID); err != nil {
		return Node{}, fmt.Errorf("refreshing observed photo timeline: %w", err)
	}
	if err := s.refreshNodePhotoWorkTx(ctx, tx, resulting, &prior); err != nil {
		return Node{}, fmt.Errorf("refreshing observed photo export: %w", err)
	}
	active, err := auditAuthorityActiveTx(ctx, tx)
	if err != nil {
		return Node{}, err
	}
	if active {
		authority, scopes, nodeSequence, err := s.loadAuditedNodeAuthority(ctx, tx, prior.ID)
		if err != nil {
			return Node{}, err
		}
		if err := persistAuditedIngestObservation(
			ctx, tx, s.vaultID, operation.operationID, operation.recordedAt,
			nodeSequence, authority, scopes, prior, resulting, run.record, fact, binding, ingestAdded,
		); err != nil {
			return Node{}, err
		}
	}
	return resulting, nil
}
