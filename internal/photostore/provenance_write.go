package photostore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

// AppendNodeProvenance appends one immutable origin assertion and advances
// the target node revision in the same metadata transaction.
func (s *Photos) AppendNodeProvenance(
	ctx context.Context, input corestore.ProvenanceAppendInput,
) (corestore.ProvenanceAppendResult, error) {
	if input.NodeID < 1 {
		return corestore.ProvenanceAppendResult{}, fmt.Errorf("provenance node ID must be positive: %w", corestore.ErrNotFound)
	}
	if input.IfRevision < 1 && input.IfRevision != corestore.UnconditionalRev {
		return corestore.ProvenanceAppendResult{}, errors.New("provenance revision must be positive")
	}
	mtime := ""
	if input.OriginalMTime != nil {
		if *input.OriginalMTime == "" {
			return corestore.ProvenanceAppendResult{}, fmt.Errorf("%w: timestamp must not be empty", corestore.ErrInvalidProvenanceTime)
		}
		mtime = *input.OriginalMTime
	}
	if err := validateProvenanceSourceFields(
		input.SourceKind, input.SourceDescription, input.OriginalPath, mtime,
	); err != nil {
		return corestore.ProvenanceAppendResult{}, err
	}
	if input.Supersedes != nil && *input.Supersedes == "" {
		return corestore.ProvenanceAppendResult{}, fmt.Errorf("superseded provenance identity is empty: %w", corestore.ErrProvenanceMismatch)
	}
	run, err := s.BeginCallerSuppliedIngest(ctx, input.SourceKind, input.SourceDescription)
	if err != nil {
		return corestore.ProvenanceAppendResult{}, err
	}
	var result corestore.ProvenanceAppendResult
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		prior, err := corestore.NodeByIDTx(ctx, tx, input.NodeID)
		if err != nil {
			return err
		}
		if prior.IsDir() {
			return fmt.Errorf("node %d: %w", input.NodeID, corestore.ErrNotFile)
		}
		if input.IfRevision != corestore.UnconditionalRev && prior.Revision != input.IfRevision {
			return fmt.Errorf("node %d at revision %d, expected %d: %w",
				input.NodeID, prior.Revision, input.IfRevision, corestore.ErrStaleRevision)
		}
		if input.Supersedes != nil {
			if err := corestore.ValidateProvenancePredecessorTx(ctx, tx, input.NodeID, *input.Supersedes); err != nil {
				return err
			}
		}
		activeAudit, err := corestore.AuditAuthorityActiveTx(ctx, tx)
		if err != nil {
			return err
		}
		if _, err := s.EnsureIngestRunTx(ctx, tx, run); err != nil {
			return err
		}
		provenance := corestore.MetadataProvenance{
			Type: vaultrecord.MetadataProvenanceType, NodeID: input.NodeID, IngestID: run.Record.ID,
			OriginalPath: input.OriginalPath, OriginalMTime: input.OriginalMTime,
			Supersedes: input.Supersedes,
		}
		provenance.Identity, err = corestore.ProvenanceIdentity(provenance)
		if err != nil {
			return fmt.Errorf("identifying appended provenance: %w", err)
		}
		if err := ValidateProvenanceRecord(provenance); err != nil {
			return fmt.Errorf("validating appended provenance: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO provenance(
			identity,node_id,ingest_id,original_path,original_mtime,supersedes)
			VALUES($1,$2,$3,$4,$5,$6)`, provenance.Identity, provenance.NodeID, provenance.IngestID,
			corestore.StoredString(s.PostgresSchema != "", provenance.OriginalPath), auditstore.NullString(provenance.OriginalMTime), auditstore.NullString(provenance.Supersedes)); err != nil {
			return fmt.Errorf("recording appended provenance: %w", err)
		}
		if provenance.Supersedes != nil {
			if err := s.InvalidateSupersededProvenanceEventsTx(ctx, tx, *provenance.Supersedes); err != nil {
				return err
			}
		}
		if err := corestore.BumpRevisionTx(ctx, tx, input.NodeID, run.Record.StartedAt); err != nil {
			return err
		}
		result.Node, err = corestore.NodeByIDTx(ctx, tx, input.NodeID)
		if err != nil {
			return err
		}
		if result.Node.TrashedAt == nil {
			result.Path, err = corestore.PathOf(ctx, tx, input.NodeID)
			if err != nil {
				return err
			}
		}
		result.Fact = corestore.ProvenanceFact{
			Identity: provenance.Identity, NodeID: provenance.NodeID, IngestID: run.Record.ID,
			IngestStartedAt: run.Record.StartedAt, SourceKind: input.SourceKind,
			SourceDescription: input.SourceDescription, OriginalPath: input.OriginalPath,
			OriginalMTime: input.OriginalMTime, Supersedes: input.Supersedes, Active: true,
		}
		if provenance.Supersedes != nil {
			if err := s.RefreshPhotoTimelineTx(ctx, tx, input.NodeID); err != nil {
				return fmt.Errorf("refreshing corrected photo timeline: %w", err)
			}
		}
		if err := s.RefreshNodePhotoWorkTx(ctx, tx, result.Node, &prior); err != nil {
			return fmt.Errorf("refreshing provenance photo export: %w", err)
		}
		if !activeAudit {
			return nil
		}
		authority, scopes, nodeSequence, err := s.LoadAuditedNodeAuthority(ctx, tx, input.NodeID)
		if err != nil {
			return err
		}
		return auditstore.PersistAuditedProvenanceAppend(ctx, tx, s.Vault, run.Record.ID,
			run.Record.StartedAt, nodeSequence, authority, scopes, prior, result.Node, run.Record, provenance)
	})
	if err != nil {
		return corestore.ProvenanceAppendResult{}, err
	}
	return result, nil
}
