package auditstore

import (
	"errors"
	"fmt"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/corestore"
)

// AuditScopeEvidence is one verified scope-chain terminal.
type AuditScopeEvidence struct {
	ID         string
	EntryCount int64
	ChainHead  string
}

// AuditEvidence is the stable authority bundle produced after replay.
type AuditEvidence struct {
	Enabled                    bool
	VaultID                    string
	LineageID                  string
	OperationSequenceHighWater int64
	AllocationEntryCount       int64
	AllocationHead             string
	Scopes                     []AuditScopeEvidence
}

// AuditEvidenceProblem explains why current authority does not extend one
// externally recorded evidence bundle.
type AuditEvidenceProblem struct {
	Code    string
	ScopeID string
	Message string
}

// AuditEvidenceCheck is the exact-prefix proof for externally recorded audit
// evidence. Extends is true exactly when Problems is empty.
type AuditEvidenceCheck struct {
	Extends  bool
	Problems []AuditEvidenceProblem
}

// AuditVerification is one independently replayed audit snapshot plus the
// unique blobs whose bytes permanent history requires.
type AuditVerification struct {
	Evidence       AuditEvidence
	EvidenceCheck  *AuditEvidenceCheck
	ProtectedBlobs []BlobInfo
	ProtectedBytes int64 // unique raw bytes across ProtectedBlobs
}

// ValidateAuditEvidence rejects evidence that cannot represent a terminal
// allocation lineage plus a stable, sorted set of scope terminals.
func ValidateAuditEvidence(evidence AuditEvidence) error {
	if err := corestore.ValidateUUIDv4(evidence.VaultID); err != nil {
		return fmt.Errorf("vault ID: %w", err)
	}
	if err := corestore.ValidateUUIDv4(evidence.LineageID); err != nil {
		return fmt.Errorf("lineage ID: %w", err)
	}
	if evidence.OperationSequenceHighWater < 1 ||
		evidence.OperationSequenceHighWater != evidence.AllocationEntryCount {
		return errors.New("allocation count must equal the positive operation high-water mark")
	}
	if _, err := audit.DigestHex(evidence.AllocationHead); err != nil {
		return fmt.Errorf("allocation head: %w", err)
	}
	if len(evidence.Scopes) == 0 || len(evidence.Scopes) > audithistory.MaxAuditEvidenceScopes {
		return fmt.Errorf("audit evidence must contain between 1 and %d scopes",
			audithistory.MaxAuditEvidenceScopes)
	}
	previousScopeID := ""
	for index, scope := range evidence.Scopes {
		if err := corestore.ValidateUUIDv4(scope.ID); err != nil {
			return fmt.Errorf("scope %d ID: %w", index, err)
		}
		if scope.EntryCount < 1 || scope.EntryCount > evidence.AllocationEntryCount {
			return fmt.Errorf("scope %s entry count must be positive and no greater than allocation count",
				scope.ID)
		}
		if _, err := audit.DigestHex(scope.ChainHead); err != nil {
			return fmt.Errorf("scope %s chain head: %w", scope.ID, err)
		}
		if previousScopeID != "" && scope.ID <= previousScopeID {
			return errors.New("audit evidence scopes must be uniquely sorted by ID")
		}
		previousScopeID = scope.ID
	}
	return nil
}
