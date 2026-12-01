package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/docbank/internal/query"
)

// UnchangedIngest captures the version and source observed by a filesystem scan.
type UnchangedIngest struct {
	NodeID    int64
	VersionID string
	Path      string
	Mtime     string
}

// HasIngestSource reports whether this folder has evidence for this source.
func (s *Store) HasIngestSource(ctx context.Context, run IngestRun, parentID int64, path string) (bool, error) {
	operational := requireOperationalIngestRun(run) == nil
	if run.initialLabel != nil || !operational {
		return false, nil
	}
	var exists bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM provenance p JOIN nodes n ON n.id=p.node_id
		JOIN ingests i ON i.id=p.ingest_id
		WHERE p.original_path=$1 AND n.parent_id=$2 AND n.trashed_at IS NULL
		AND i.source_kind=$3 AND i.source_desc=$4
	)`, storedString(s.postgresSchema != "", path), parentID,
		storedString(s.postgresSchema != "", run.record.SourceKind), storedString(s.postgresSchema != "", run.record.SourceDesc)).Scan(&exists)
	return exists, err
}

// UnchangedIngestSource checks a source without publishing a run.
func (s *Store) UnchangedIngestSource(ctx context.Context, run IngestRun, parentID int64, name string, replacementID int64, blobHash string, size int64, path, mtime string) (observation UnchangedIngest, unchanged bool, err error) {
	name, err = NormalizeName(name)
	if err != nil {
		return observation, false, err
	}
	err = s.withReadTx(ctx, func(tx *sql.Tx) error {
		id := replacementID
		if id == 0 {
			var err error
			id, err = findIngestMatchTx(ctx, tx, parentID, name, blobHash, run.record.SourceKind, path)
			if err != nil || id == 0 {
				return err
			}
		}
		node, err := nodeByIDTx(ctx, tx, id)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if node.TrashedAt != nil || node.IsDir() || node.BlobHash != blobHash || node.Size != size {
			return nil
		}
		unchanged, err = activeProvenanceMatchesTx(ctx, tx, id, run.record.SourceKind, run.record.SourceDesc, path, mtime, true)
		if unchanged {
			observation = UnchangedIngest{NodeID: id, VersionID: node.CurrentVersionID, Path: path, Mtime: mtime}
		}
		return err
	})
	return observation, unchanged, err
}

// StaleIngestObservationError identifies a buffered observation whose version changed.
type StaleIngestObservationError struct{ Observation UnchangedIngest }

func (e *StaleIngestObservationError) Error() string {
	return fmt.Sprintf("stale observation %s: %v", e.Observation.Path, ErrStaleRevision)
}
func (e *StaleIngestObservationError) Unwrap() error { return ErrStaleRevision }

// RejectedIngestObservationError identifies a deferred observation that cannot be recorded.
type RejectedIngestObservationError struct {
	Observation UnchangedIngest
	Err         error
}

func (e *RejectedIngestObservationError) Error() string { return e.Err.Error() }
func (e *RejectedIngestObservationError) Unwrap() error { return e.Err }

// ObserveUnchangedIngest records an observation while its version remains current.
func (s *Store) ObserveUnchangedIngest(ctx context.Context, run IngestRun, observation UnchangedIngest) error {
	return s.withStorageTx(ctx, func(tx *sql.Tx) error {
		return s.observeUnchangedIngestTx(ctx, tx, run, observation)
	})
}

func (s *Store) observeDeferredIngestTx(ctx context.Context, tx *sql.Tx, run IngestRun) error {
	for _, observation := range run.deferred {
		if err := s.observeUnchangedIngestTx(ctx, tx, run, observation); err != nil {
			if errors.Is(err, ErrStaleRevision) || errors.Is(err, ErrAuditMutationUnsupported) {
				return &RejectedIngestObservationError{Observation: observation, Err: err}
			}
			return err
		}
	}
	return nil
}

func (s *Store) observeUnchangedIngestTx(ctx context.Context, tx *sql.Tx, run IngestRun, observation UnchangedIngest) error {
	var mtime *string
	if observation.Mtime != "" {
		mtime = &observation.Mtime
	}
	fact := metadataProvenance{Type: metadataProvenanceType, NodeID: observation.NodeID, IngestID: run.ID(), OriginalPath: observation.Path, OriginalMTime: mtime}
	identity, err := provenanceIdentity(fact)
	if err != nil {
		return err
	}
	fact.Identity = identity
	if err := validateProvenanceRecord(fact); err != nil {
		return err
	}
	node, err := nodeByIDTx(ctx, tx, observation.NodeID)
	if errors.Is(err, ErrNotFound) {
		return &StaleIngestObservationError{observation}
	}
	if err != nil {
		return err
	}
	if node.TrashedAt != nil || node.IsDir() || node.CurrentVersionID != observation.VersionID {
		return &StaleIngestObservationError{observation}
	}
	added, err := s.ensureIngestRunForMutationTx(ctx, tx, run)
	if err != nil {
		return err
	}
	active, err := auditAuthorityActiveTx(ctx, tx)
	if err != nil {
		return err
	}
	if active {
		_, err = s.observeOperationalIngestTx(ctx, tx, run, node, fact, added, observation.VersionID)
		return err
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM provenance WHERE identity=$1)`, fact.Identity).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO provenance(identity,node_id,ingest_id,original_path,original_mtime,supersedes) VALUES($1,$2,$3,$4,$5,NULL)`, fact.Identity, fact.NodeID, fact.IngestID, storedString(s.postgresSchema != "", fact.OriginalPath), fact.OriginalMTime); err != nil {
		return err
	}
	operation, err := newContentVersionOperation()
	if err != nil {
		return err
	}
	binding := ProvenanceVersionBinding{ProvenanceIdentity: fact.Identity, ContentVersionID: observation.VersionID, ObservedAt: operation.recordedAt, BasisRef: provenanceVersionBindingBasis}
	return s.bindProvenanceVersionTxWithEvents(ctx, tx, binding, false)
}

// IngestFileWithMembership performs one logical operational import. When the
// bytes already identify an existing node, it records new source evidence as
// membership without creating a content version or reporting added content.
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
