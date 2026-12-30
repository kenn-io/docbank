package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/auditstore"
)

// InitializeAuditAuthority creates the first authority in one store call.
// Public callers use the preview-bound path in audit_public.go instead.
func (s *Store) InitializeAuditAuthority(
	ctx context.Context, targetNodeID int64, origin string, agentLabel *string,
) (auditstore.InitialAuditEnrollmentResult, error) {
	input, err := auditstore.NewInitialAuditEnrollmentInput(targetNodeID, origin, agentLabel)
	if err != nil {
		return auditstore.InitialAuditEnrollmentResult{}, err
	}
	return s.InitializeAuditAuthorityWithInput(ctx, input)
}

func (s *Store) InitializeAuditAuthorityWithInput(
	ctx context.Context, input auditstore.InitialAuditEnrollmentInput,
) (auditstore.InitialAuditEnrollmentResult, error) {
	var result auditstore.InitialAuditEnrollmentResult
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		counts, err := audithistory.AuditAuthorityCounts(ctx, tx)
		if err != nil {
			return err
		}
		for _, count := range counts {
			if count != 0 {
				return errors.New("audit authority is already initialized or incomplete")
			}
		}
		set, err := s.BuildInitialAuditEnrollment(ctx, tx, input)
		if err != nil {
			return err
		}
		if err := s.PersistInitialAuditEnrollment(ctx, tx, set); err != nil {
			return err
		}
		if err := s.ValidateMetadataState(ctx, tx, set.NodeSequence); err != nil {
			return fmt.Errorf("validating created audit authority: %w", err)
		}
		result = auditstore.InitialAuditEnrollmentResult{
			ScopeID:        input.ScopeID,
			OperationID:    input.OperationID,
			BaselineDigest: set.BaselineDigest,
			MemberCount:    len(set.Members),
		}
		return nil
	})
	return result, err
}
