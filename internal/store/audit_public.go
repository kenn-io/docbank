package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
)

// EnableInitialAudit commits a previously reviewed scope only when its
// baseline and allocation authority still exactly match current metadata.
func (s *Store) EnableInitialAudit(
	ctx context.Context, plan *auditstore.AuditEnrollmentPlan,
) (auditstore.AuditStatus, error) {
	if plan == nil || plan.Summary.VaultID != s.Vault || plan.Input.TargetNodeID <= 0 {
		return auditstore.AuditStatus{}, fmt.Errorf("invalid audit enrollment plan: %w", corestore.ErrAuditPreviewStale)
	}
	var status auditstore.AuditStatus
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if err := auditstore.RequireLiveAuditPreviewTarget(ctx, tx, plan.Input.TargetNodeID); err != nil {
			return err
		}
		if plan.Initial {
			if err := auditstore.RequireDormantAuditAuthority(ctx, tx); err != nil {
				return err
			}
			set, err := s.BuildInitialAuditEnrollment(ctx, tx, plan.Input)
			if err != nil {
				return err
			}
			if set.BaselineDigest != plan.Summary.BaselineDigest ||
				set.AllocationGenesisDigest != plan.AllocationGenesisDigest {
				return corestore.ErrAuditPreviewStale
			}
			if err := s.PersistInitialAuditEnrollment(ctx, tx, set); err != nil {
				return err
			}
			if err := s.validateMetadataState(ctx, tx, set.NodeSequence); err != nil {
				return fmt.Errorf("validating created audit authority: %w", err)
			}
		} else {
			set, err := s.BuildAdditionalAuditEnrollment(ctx, tx, plan.Input)
			if err != nil {
				if errors.Is(err, corestore.ErrAuditScopeOverlap) {
					return corestore.ErrAuditPreviewStale
				}
				return err
			}
			if set.BaselineDigest != plan.Summary.BaselineDigest ||
				set.AllocationHead != plan.AllocationHead {
				return corestore.ErrAuditPreviewStale
			}
			if err := s.PersistAdditionalAuditEnrollment(ctx, tx, set); err != nil {
				return err
			}
			if err := s.validateMetadataState(ctx, tx, set.NodeSequence); err != nil {
				return fmt.Errorf("validating additional audit scope: %w", err)
			}
		}
		var err error
		status, err = auditstore.AuditStatusTx(ctx, tx, s.Vault, nil)
		status.EnabledScopeID = plan.Input.ScopeID
		return err
	})
	return status, err
}
