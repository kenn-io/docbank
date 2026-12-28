package auditstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

// AuditEnrollmentPreview is the exact retention boundary a caller reviews
// before permanently enabling one audit scope in a vault.
type AuditEnrollmentPreview struct {
	InitialAuthority       bool
	VaultID                string
	ScopeID                string
	OperationID            string
	TargetNodeID           int64
	TargetPath             string
	BaselineDigest         string
	MemberCount            int
	FileCount              int
	DirectoryCount         int
	VersionCount           int
	LogicalVersionBytes    int64
	UniqueBlobs            int
	UniqueBlobBytes        int64
	UnresolvedTrashOrigins int
	VaultTopologyNodes     int
	VaultAttachmentRecords int
	AuthorityJSONBytes     int64
}

// AuditEnrollmentPlan carries the server-private, non-derivable inputs behind
// a preview. Its fields are intentionally opaque outside this package: callers
// may present the summary, but only Store can execute the exact plan.
type AuditEnrollmentPlan struct {
	Summary                 AuditEnrollmentPreview
	Input                   InitialAuditEnrollmentInput
	Initial                 bool
	AllocationGenesisDigest string
	AllocationHead          string
}

// Preview returns a copy of the plan's public retention inventory.
func (plan *AuditEnrollmentPlan) Preview() AuditEnrollmentPreview {
	if plan == nil {
		return AuditEnrollmentPreview{}
	}
	return plan.Summary
}

// AuditScopeStatus is one permanent scope and its current chain evidence.
type AuditScopeStatus struct {
	ID                string
	TargetNodeID      int64
	TargetPath        string
	TargetTrashed     bool
	EnableOperationID string
	BaselineDigest    string
	MemberCount       int
	EntryCount        int64
	ChainHead         string
}

// AuditMembershipStatus explains whether one inspected node is protected and
// which permanent scope/baseline bindings provide that protection.
type AuditMembershipStatus struct {
	NodeID          int64
	Path            string
	Trashed         bool
	Protected       bool
	ScopeIDs        []string
	BaselineDigests []string
}

// AuditStatus is the vault-wide audit authority plus optional node membership.
type AuditStatus struct {
	Enabled                    bool
	EnabledScopeID             string
	VaultID                    string
	LineageID                  string
	OperationSequenceHighWater int64
	AllocationEntryCount       int64
	AllocationHead             string
	Scopes                     []AuditScopeStatus
	Membership                 *AuditMembershipStatus
}

// PreviewInitialAudit derives the exact next permanent scope without writing
// it. The first scope creates vault authority; later scopes must be disjoint.
func (s *Audit) PreviewInitialAudit(
	ctx context.Context, targetNodeID int64, origin string, agentLabel *string,
) (*AuditEnrollmentPlan, error) {
	return s.previewInitialAudit(ctx, origin, agentLabel, func(_ *sql.Tx) (int64, error) {
		return targetNodeID, nil
	})
}

// PreviewInitialAuditPath resolves a live path and derives its exact
// enrollment boundary in the same database snapshot.
func (s *Audit) PreviewInitialAuditPath(
	ctx context.Context, path, origin string, agentLabel *string,
) (*AuditEnrollmentPlan, error) {
	return s.previewInitialAudit(ctx, origin, agentLabel, func(tx *sql.Tx) (int64, error) {
		node, err := s.NodeByPathIn(ctx, tx, path)
		return node.ID, err
	})
}

func (s *Audit) previewInitialAudit(
	ctx context.Context, origin string, agentLabel *string,
	resolveTarget func(*sql.Tx) (int64, error),
) (*AuditEnrollmentPlan, error) {
	var plan *AuditEnrollmentPlan
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		targetNodeID, err := resolveTarget(tx)
		if err != nil {
			return err
		}
		if err := validateLiveAuditEnrollmentTarget(ctx, tx, targetNodeID); err != nil {
			return err
		}
		targetPath, err := corestore.PathOf(ctx, tx, targetNodeID)
		if err != nil {
			return err
		}
		counts, err := audithistory.AuditAuthorityCounts(ctx, tx)
		if err != nil {
			return err
		}
		if counts == [5]int64{} {
			input, err := NewInitialAuditEnrollmentInput(targetNodeID, origin, agentLabel)
			if err != nil {
				return err
			}
			set, err := s.BuildInitialAuditEnrollment(ctx, tx, input)
			if err != nil {
				return err
			}
			preview, err := summarizeInitialAuditEnrollment(s.Vault, set, targetPath)
			if err != nil {
				return err
			}
			plan = &AuditEnrollmentPlan{
				Summary: preview, Input: input, Initial: true,
				AllocationGenesisDigest: set.AllocationGenesisDigest,
			}
			return nil
		}
		if counts[0] != 1 || counts[1] < 1 || counts[2] < 1 || counts[3] < 1 || counts[4] < 8 {
			return errors.New("audit authority is incomplete")
		}
		if err := RequireAdditionalAuditScopeCapacity(counts[1]); err != nil {
			return err
		}
		authority, nodeSequence, err := s.loadAuditAuthorityTx(ctx, tx)
		if err != nil {
			return err
		}
		if err := audithistory.ValidateAuditAuthority(ctx, tx, s.Vault, nodeSequence); err != nil {
			return fmt.Errorf("validating existing audit authority: %w", err)
		}
		input, err := newAdditionalAuditEnrollmentInput(
			targetNodeID, origin, agentLabel, authority.LineageID,
		)
		if err != nil {
			return err
		}
		set, err := s.BuildAdditionalAuditEnrollment(ctx, tx, input)
		if err != nil {
			return err
		}
		preview, err := summarizeAdditionalAuditEnrollment(s.Vault, set, targetPath)
		if err != nil {
			return err
		}
		plan = &AuditEnrollmentPlan{
			Summary: preview, Input: input, AllocationHead: set.AllocationHead,
		}
		return nil
	})
	return plan, err
}

func RequireAdditionalAuditScopeCapacity(scopeCount int64) error {
	if scopeCount < 0 {
		return errors.New("audit authority has an invalid scope count")
	}
	if scopeCount >= int64(audithistory.MaxAuditEvidenceScopes) {
		return fmt.Errorf(
			"vault already has %d permanent audit scopes (maximum %d): %w",
			scopeCount, audithistory.MaxAuditEvidenceScopes, vaultrecord.ErrAuditScopeLimit,
		)
	}
	return nil
}

func RequireLiveAuditPreviewTarget(ctx context.Context, tx *sql.Tx, targetNodeID int64) error {
	err := validateLiveAuditEnrollmentTarget(ctx, tx, targetNodeID)
	if errors.Is(err, corestore.ErrNotFound) || errors.Is(err, corestore.ErrNotDir) {
		return corestore.ErrAuditPreviewStale
	}
	return err
}

func validateLiveAuditEnrollmentTarget(ctx context.Context, tx *sql.Tx, targetNodeID int64) error {
	target, err := corestore.NodeByIDTx(ctx, tx, targetNodeID)
	if err != nil {
		return fmt.Errorf("audit enrollment target %d: %w", targetNodeID, err)
	}
	if target.TrashedAt != nil {
		return fmt.Errorf("audit enrollment target %d is trashed: %w", targetNodeID, corestore.ErrNotFound)
	}
	if !target.IsDir() {
		return fmt.Errorf("audit enrollment target %d: %w", targetNodeID, corestore.ErrNotDir)
	}
	return nil
}

// AuditStatus reports current authority and optionally the sticky membership
// of one stable node from one consistent database snapshot.
func (s *Audit) AuditStatus(ctx context.Context, nodeID *int64) (AuditStatus, error) {
	return s.auditStatusSnapshot(ctx, func(_ *sql.Tx) (*int64, error) { return nodeID, nil })
}

// AuditStatusPath resolves one live path and its sticky membership in the same
// read snapshot as the vault-wide authority evidence.
func (s *Audit) AuditStatusPath(ctx context.Context, path string) (AuditStatus, error) {
	return s.auditStatusSnapshot(ctx, func(tx *sql.Tx) (*int64, error) {
		node, err := s.NodeByPathIn(ctx, tx, path)
		if err != nil {
			return nil, err
		}
		return &node.ID, nil
	})
}

func (s *Audit) auditStatusSnapshot(
	ctx context.Context, resolveNode func(*sql.Tx) (*int64, error),
) (AuditStatus, error) {
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return AuditStatus{}, fmt.Errorf("starting audit-status snapshot: %w", err)
	}
	nodeID, err := resolveNode(tx)
	if err != nil {
		_ = tx.Rollback()
		return AuditStatus{}, err
	}
	status, statusErr := AuditStatusTx(ctx, tx, s.Vault, nodeID)
	if statusErr != nil {
		_ = tx.Rollback()
		return AuditStatus{}, statusErr
	}
	if err := tx.Commit(); err != nil {
		return AuditStatus{}, fmt.Errorf("closing audit-status snapshot: %w", err)
	}
	return status, nil
}

func NewInitialAuditEnrollmentInput(
	targetNodeID int64, origin string, agentLabel *string,
) (InitialAuditEnrollmentInput, error) {
	scopeID, err := corestore.NewUUIDv4()
	if err != nil {
		return InitialAuditEnrollmentInput{}, err
	}
	operationID, err := corestore.NewUUIDv4()
	if err != nil {
		return InitialAuditEnrollmentInput{}, err
	}
	lineageID, err := corestore.NewUUIDv4()
	if err != nil {
		return InitialAuditEnrollmentInput{}, err
	}
	return InitialAuditEnrollmentInput{
		TargetNodeID: targetNodeID, ScopeID: scopeID, OperationID: operationID,
		LineageID: lineageID, RecordedAt: corestore.NowRFC3339(), Origin: origin,
		agentLabel: agentLabel,
	}, nil
}

func newAdditionalAuditEnrollmentInput(
	targetNodeID int64, origin string, agentLabel *string, lineageID string,
) (InitialAuditEnrollmentInput, error) {
	input, err := NewInitialAuditEnrollmentInput(targetNodeID, origin, agentLabel)
	if err != nil {
		return InitialAuditEnrollmentInput{}, err
	}
	input.LineageID = lineageID
	return input, nil
}

func RequireDormantAuditAuthority(ctx context.Context, tx corestore.MetadataQuerier) error {
	counts, err := audithistory.AuditAuthorityCounts(ctx, tx)
	if err != nil {
		return err
	}
	if counts == [5]int64{} {
		return nil
	}
	if counts[0] == 1 && counts[1] > 0 {
		return corestore.ErrAuditAlreadyEnabled
	}
	return errors.New("audit authority is incomplete")
}

func summarizeInitialAuditEnrollment(
	vaultID string, set InitialAuditEnrollmentSet, targetPath string,
) (AuditEnrollmentPreview, error) {
	if len(set.records) != 7 {
		return AuditEnrollmentPreview{}, errors.New("initial audit enrollment has an invalid record set")
	}
	topology, err := audithistory.AuditRecordListField(set.records[0], "nodes")
	if err != nil {
		return AuditEnrollmentPreview{}, err
	}
	attachments, err := audithistory.AuditRecordListField(set.records[1], "records")
	if err != nil {
		return AuditEnrollmentPreview{}, err
	}
	jsonBytes, err := initialAuditMetadataJSONBytes(set)
	if err != nil {
		return AuditEnrollmentPreview{}, err
	}
	return summarizeAuditEnrollment(
		vaultID, set.input, set.Members, set.records[3], targetPath,
		true, len(topology), len(attachments), jsonBytes,
	)
}

func summarizeAdditionalAuditEnrollment(
	vaultID string, set AdditionalAuditEnrollmentSet, targetPath string,
) (AuditEnrollmentPreview, error) {
	if len(set.records) != 4 {
		return AuditEnrollmentPreview{}, errors.New("additional audit enrollment has an invalid record set")
	}
	jsonBytes, err := additionalAuditMetadataJSONBytes(set)
	if err != nil {
		return AuditEnrollmentPreview{}, err
	}
	return summarizeAuditEnrollment(
		vaultID, set.input, set.members, set.records[0], targetPath,
		false, 0, 0, jsonBytes,
	)
}

func summarizeAuditEnrollment(
	vaultID string, input InitialAuditEnrollmentInput, members []uint64,
	baseline audit.Record, targetPath string, initial bool,
	topologyCount, attachmentCount int, jsonBytes int64,
) (AuditEnrollmentPreview, error) {
	baselineNodes, err := audithistory.AuditRecordListField(baseline, "nodes")
	if err != nil {
		return AuditEnrollmentPreview{}, err
	}
	versions, err := audithistory.AuditRecordListField(baseline, "versions")
	if err != nil {
		return AuditEnrollmentPreview{}, err
	}
	preview := AuditEnrollmentPreview{
		InitialAuthority: initial,
		VaultID:          vaultID, ScopeID: input.ScopeID,
		OperationID: input.OperationID, TargetNodeID: input.TargetNodeID,
		TargetPath: targetPath, MemberCount: len(members), VersionCount: len(versions),
		VaultTopologyNodes: topologyCount, VaultAttachmentRecords: attachmentCount,
		AuthorityJSONBytes: jsonBytes,
	}
	digest, err := audithistory.HashAuditRecord(baseline)
	if err != nil {
		return AuditEnrollmentPreview{}, err
	}
	preview.BaselineDigest = digest.Text
	memberSet := audithistory.AuditMemberSet(members)
	for _, node := range baselineNodes {
		nodeID, err := audithistory.AuditUnsignedField(node, vaultrecord.MetadataNodeIDField)
		if err != nil {
			return AuditEnrollmentPreview{}, err
		}
		if !memberSet[nodeID] {
			continue
		}
		kind, err := audithistory.AuditTextField(node, "node_kind")
		if err != nil {
			return AuditEnrollmentPreview{}, err
		}
		switch kind {
		case vaultrecord.NodeKindDir:
			preview.DirectoryCount++
		case "file":
			preview.FileCount++
		default:
			return AuditEnrollmentPreview{}, fmt.Errorf("audit preview contains node kind %q", kind)
		}
		origin, ok := audit.FieldValue(node, audithistory.AuditOriginField)
		if ok && !origin.IsAbsent() {
			record, nested := origin.RecordValue()
			if !nested {
				return AuditEnrollmentPreview{}, errors.New("audit preview contains invalid trash origin")
			}
			if record.Kind == "unknown_origin" {
				preview.UnresolvedTrashOrigins++
			}
		}
	}
	unique := make(map[string]int64)
	for _, version := range versions {
		size, err := audithistory.AuditUnsignedField(version, vaultrecord.MetadataSizeField)
		if err != nil || size > math.MaxInt64 {
			return AuditEnrollmentPreview{}, errors.New("audit preview contains invalid version size")
		}
		if preview.LogicalVersionBytes > math.MaxInt64-int64(size) {
			return AuditEnrollmentPreview{}, errors.New("audit preview logical size overflows int64")
		}
		preview.LogicalVersionBytes += int64(size)
		hash, err := audithistory.AuditDigestField(version, vaultrecord.ColumnBlobHash)
		if err != nil {
			return AuditEnrollmentPreview{}, err
		}
		if prior, exists := unique[hash]; exists && prior != int64(size) {
			return AuditEnrollmentPreview{}, errors.New("audit preview contains inconsistent blob sizes")
		}
		unique[hash] = int64(size)
	}
	preview.UniqueBlobs = len(unique)
	for _, size := range unique {
		if preview.UniqueBlobBytes > math.MaxInt64-size {
			return AuditEnrollmentPreview{}, errors.New("audit preview unique size overflows int64")
		}
		preview.UniqueBlobBytes += size
	}
	return preview, nil
}

type metadataByteCounter struct{ total int64 }

func (counter *metadataByteCounter) Write(p []byte) (int, error) {
	size := int64(len(p))
	if counter.total > math.MaxInt64-size {
		return 0, errors.New("audit preview metadata size overflows int64")
	}
	counter.total += size
	return len(p), nil
}

func initialAuditMetadataJSONBytes(set InitialAuditEnrollmentSet) (int64, error) {
	if set.input.TargetNodeID <= 0 {
		return 0, errors.New("audit preview target node ID must be positive")
	}
	counter := new(metadataByteCounter)
	write := NewMetadataJSONWriter(counter)
	input := set.input
	targetNodeID, err := audithistory.PositiveAuditNodeID(input.TargetNodeID)
	if err != nil {
		return 0, err
	}
	if err := write(MetadataAuditAuthority{
		Type: MetadataAuditAuthorityType, LineageID: input.LineageID,
		OperationSequenceHighWater: 1,
		AllocationGenesisDigest:    set.AllocationGenesisDigest,
		AllocationEntryCount:       1, AllocationHead: set.allocationHead,
	}); err != nil {
		return 0, err
	}
	if err := write(MetadataAuditScope{
		Type: MetadataAuditScopeType, ScopeID: input.ScopeID,
		TargetNodeID: targetNodeID, EnableOperationID: input.OperationID,
		EntryCount: 1, ChainHead: set.scopeHead,
	}); err != nil {
		return 0, err
	}
	for _, member := range set.Members {
		if err := write(MetadataAuditMembership{
			Type: MetadataAuditMembershipType, ScopeID: input.ScopeID,
			NodeID: member, BaselineDigest: set.BaselineDigest,
		}); err != nil {
			return 0, err
		}
	}
	for _, record := range set.records {
		if err := writeProjectedAuditRecord(write, record); err != nil {
			return 0, err
		}
	}
	return counter.total, nil
}

func additionalAuditMetadataJSONBytes(set AdditionalAuditEnrollmentSet) (int64, error) {
	input := set.input
	targetNodeID, err := audithistory.PositiveAuditNodeID(input.TargetNodeID)
	if err != nil {
		return 0, err
	}
	nextSequence, err := nextAuditInteger("operation sequence", set.authority.sequence)
	if err != nil {
		return 0, err
	}
	nextCount, err := nextAuditInteger("allocation entry count", set.authority.allocationCount)
	if err != nil {
		return 0, err
	}
	auditNextSequence, err := audithistory.PositiveAuditInteger("operation sequence", nextSequence)
	if err != nil {
		return 0, err
	}
	auditNextCount, err := audithistory.PositiveAuditInteger("allocation entry count", nextCount)
	if err != nil {
		return 0, err
	}
	if set.authority.sequence < 1 || set.authority.allocationCount < 1 {
		return 0, errors.New("additional audit enrollment has invalid authority counters")
	}
	oldCounter := new(metadataByteCounter)
	if err := NewMetadataJSONWriter(oldCounter)(MetadataAuditAuthority{
		Type: MetadataAuditAuthorityType, LineageID: set.authority.LineageID,
		OperationSequenceHighWater: uint64(set.authority.sequence),
		AllocationGenesisDigest:    set.authority.genesisDigest,
		AllocationEntryCount:       uint64(set.authority.allocationCount),
		AllocationHead:             set.authority.allocationHead,
	}); err != nil {
		return 0, err
	}
	counter := new(metadataByteCounter)
	write := NewMetadataJSONWriter(counter)
	if err := write(MetadataAuditAuthority{
		Type: MetadataAuditAuthorityType, LineageID: set.authority.LineageID,
		OperationSequenceHighWater: auditNextSequence,
		AllocationGenesisDigest:    set.authority.genesisDigest,
		AllocationEntryCount:       auditNextCount, AllocationHead: set.AllocationHead,
	}); err != nil {
		return 0, err
	}
	if err := write(MetadataAuditScope{
		Type: MetadataAuditScopeType, ScopeID: input.ScopeID,
		TargetNodeID: targetNodeID, EnableOperationID: input.OperationID,
		EntryCount: 1, ChainHead: set.scopeHead,
	}); err != nil {
		return 0, err
	}
	for _, member := range set.members {
		if err := write(MetadataAuditMembership{
			Type: MetadataAuditMembershipType, ScopeID: input.ScopeID,
			NodeID: member, BaselineDigest: set.BaselineDigest,
		}); err != nil {
			return 0, err
		}
	}
	for _, record := range set.records {
		if err := writeProjectedAuditRecord(write, record); err != nil {
			return 0, err
		}
	}
	if counter.total <= oldCounter.total {
		return 0, errors.New("additional audit enrollment does not grow metadata")
	}
	return counter.total - oldCounter.total, nil
}

func AuditStatusTx(
	ctx context.Context, tx *sql.Tx, vaultID string, nodeID *int64,
) (AuditStatus, error) {
	status := AuditStatus{VaultID: vaultID, Scopes: []AuditScopeStatus{}}
	err := tx.QueryRowContext(ctx, `SELECT lineage_id,operation_sequence_high_water,
		allocation_entry_count,allocation_head FROM audit_authority WHERE singleton=1`).Scan(
		&status.LineageID, &status.OperationSequenceHighWater,
		&status.AllocationEntryCount, &status.AllocationHead,
	)
	if errors.Is(err, sql.ErrNoRows) {
		if err := RequireDormantAuditAuthority(ctx, tx); err != nil {
			return AuditStatus{}, err
		}
		if nodeID != nil {
			membership, err := auditMembershipStatusTx(ctx, tx, *nodeID)
			if err != nil {
				return AuditStatus{}, err
			}
			status.Membership = &membership
		}
		return status, nil
	}
	if err != nil {
		return AuditStatus{}, fmt.Errorf("reading audit authority status: %w", err)
	}
	status.Enabled = true
	rows, err := tx.QueryContext(ctx, `SELECT s.scope_id,s.target_node_id,
		s.enable_operation_id,b.digest,s.entry_count,s.chain_head,
		COUNT(m.node_id)
		FROM audit_scopes s
		JOIN audit_baselines b ON b.scope_id=s.scope_id AND b.operation_id=s.enable_operation_id
		JOIN audit_memberships m ON m.scope_id=s.scope_id
		GROUP BY s.scope_id,s.target_node_id,s.enable_operation_id,b.digest,
			s.entry_count,s.chain_head ORDER BY s.scope_id`)
	if err != nil {
		return AuditStatus{}, fmt.Errorf("reading audit scope status: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var scope AuditScopeStatus
		if err := rows.Scan(&scope.ID, &scope.TargetNodeID, &scope.EnableOperationID,
			&scope.BaselineDigest, &scope.EntryCount, &scope.ChainHead,
			&scope.MemberCount); err != nil {
			return AuditStatus{}, fmt.Errorf("scanning audit scope status: %w", err)
		}
		status.Scopes = append(status.Scopes, scope)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return AuditStatus{}, fmt.Errorf("reading audit scope status: %w", err)
	}
	if err := rows.Close(); err != nil {
		return AuditStatus{}, fmt.Errorf("closing audit scope status: %w", err)
	}
	if len(status.Scopes) == 0 {
		return AuditStatus{}, errors.New("audit authority lacks a scope")
	}
	for index := range status.Scopes {
		scope := &status.Scopes[index]
		target, err := corestore.NodeByIDTx(ctx, tx, scope.TargetNodeID)
		if err != nil {
			return AuditStatus{}, err
		}
		scope.TargetTrashed = target.TrashedAt != nil
		if !scope.TargetTrashed {
			scope.TargetPath, err = corestore.PathOf(ctx, tx, scope.TargetNodeID)
			if err != nil {
				return AuditStatus{}, err
			}
		}
	}
	if nodeID != nil {
		membership, err := auditMembershipStatusTx(ctx, tx, *nodeID)
		if err != nil {
			return AuditStatus{}, err
		}
		status.Membership = &membership
	}
	return status, nil
}

func auditMembershipStatusTx(
	ctx context.Context, tx *sql.Tx, nodeID int64,
) (AuditMembershipStatus, error) {
	node, err := corestore.NodeByIDTx(ctx, tx, nodeID)
	if err != nil {
		return AuditMembershipStatus{}, err
	}
	status := AuditMembershipStatus{
		NodeID: nodeID, Trashed: node.TrashedAt != nil,
		ScopeIDs: []string{}, BaselineDigests: []string{},
	}
	if !status.Trashed {
		status.Path, err = corestore.PathOf(ctx, tx, nodeID)
		if err != nil {
			return AuditMembershipStatus{}, err
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT scope_id,baseline_digest
		FROM audit_memberships WHERE node_id=$1 ORDER BY scope_id`, nodeID)
	if err != nil {
		return AuditMembershipStatus{}, fmt.Errorf("reading node audit membership: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var scopeID, digest string
		if err := rows.Scan(&scopeID, &digest); err != nil {
			return AuditMembershipStatus{}, fmt.Errorf("scanning node audit membership: %w", err)
		}
		status.ScopeIDs = append(status.ScopeIDs, scopeID)
		status.BaselineDigests = append(status.BaselineDigests, digest)
	}
	if err := rows.Err(); err != nil {
		return AuditMembershipStatus{}, fmt.Errorf("reading node audit membership: %w", err)
	}
	status.Protected = len(status.ScopeIDs) != 0
	if !slices.IsSorted(status.ScopeIDs) {
		return AuditMembershipStatus{}, errors.New("audit membership scopes are not ordered")
	}
	return status, nil
}

func writeProjectedAuditRecord(write corestore.MetadataWrite, record audit.Record) error {
	digest, err := audithistory.HashAuditRecord(record)
	if err != nil {
		return err
	}
	recordJSON, err := audit.MarshalJSONRecord(record)
	if err != nil {
		return fmt.Errorf("encoding projected %s audit record: %w", record.Kind, err)
	}
	if err := write(audithistory.MetadataAuditRecord{
		Type: vaultrecord.MetadataAuditRecordType, Digest: digest.Text, Record: recordJSON,
	}); err != nil {
		return err
	}
	if record.Kind == "canonical_mutation" {
		events, err := audithistory.AuditRecordListField(record, "events")
		if err != nil {
			return err
		}
		for _, event := range events {
			if err := writeProjectedAuditRecord(write, auditEventWrapper(event)); err != nil {
				return err
			}
		}
	}
	return nil
}
