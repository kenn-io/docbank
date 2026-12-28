package auditstore

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
)

const maxAuditHistoryPage = 500

// AuditEvent is one canonical node event projected for human and agent readers.
type AuditEvent struct {
	ID                        string
	OperationID               string
	OperationSequence         int64
	Ordinal                   int64
	NodeID                    int64
	Kind                      string
	ScopeID                   string
	RecordedAt                string
	Origin                    string
	AgentLabel                *string
	PriorNodeRevision         int64
	ResultingNodeRevision     int64
	PriorCurrentVersionID     *string
	ResultingCurrentVersionID *string
	SourceVersionID           *string
	TargetNodeID              *int64
	BaselineDigest            *string
	Attachment                *AuditAttachmentChange
	OldPath                   *AuditPathState
	NewPath                   *AuditPathState
}

// AuditPathState preserves both the canonical coordinate and its domain.
type AuditPathState struct {
	Path  string
	State string
}

// AuditAttachmentIdentity identifies one tag or provenance record without
// relying on its mutable display fields.
type AuditAttachmentIdentity struct {
	FileID       string
	TagID        string
	NodeID       int64
	ProvenanceID string
}

// AuditAttachmentState is the typed before/after state of one attached record.
// The enclosing change Kind determines which fields are present.
type AuditAttachmentState struct {
	Photo         *vaultrecord.PhotoAuthoredSnapshot
	TagID         string
	NodeID        int64
	TagName       string
	ProvenanceID  string
	IngestID      string
	OriginalPath  *string
	OriginalMTime *string
	Supersedes    *string
}

// AuditAttachmentChange makes tag and provenance events self-explanatory.
type AuditAttachmentChange struct {
	Kind     string
	Identity AuditAttachmentIdentity
	Before   *AuditAttachmentState
	After    *AuditAttachmentState
}

// AuditEventPage is a stable newest-first page for one audited node.
type AuditEventPage struct {
	Node       corestore.Node
	Path       string
	Items      []AuditEvent
	Total      int
	Limit      int
	Cursor     string
	NextCursor string
}

// AuditScopeEventPage is a stable newest-first page across one audit scope.
type AuditScopeEventPage struct {
	Scope      AuditScopeStatus
	Items      []AuditEvent
	Total      int
	Limit      int
	Cursor     string
	NextCursor string
}

type AuditHistoryCursor struct {
	NodeID   int64
	Sequence int64
	Ordinal  int64
	EventID  string
}

type AuditScopeHistoryCursor struct {
	ScopeID  string
	Sequence int64
	Ordinal  int64
	EventID  string
}

// AuditHistory returns one bounded page for a stable node ID, including trash.
func (s *Audit) AuditHistory(
	ctx context.Context, nodeID int64, limit int, cursor string,
) (AuditEventPage, error) {
	return s.auditHistorySnapshot(ctx, limit, cursor, func(tx *sql.Tx) (corestore.Node, error) {
		return corestore.NodeByIDTx(ctx, tx, nodeID)
	})
}

// AuditHistoryPath resolves one live path in the same snapshot as its history.
func (s *Audit) AuditHistoryPath(
	ctx context.Context, path string, limit int, cursor string,
) (AuditEventPage, error) {
	return s.auditHistorySnapshot(ctx, limit, cursor, func(tx *sql.Tx) (corestore.Node, error) {
		return s.NodeByPathIn(ctx, tx, path)
	})
}

// AuditScopeHistory returns one bounded page across a stable audit scope.
func (s *Audit) AuditScopeHistory(
	ctx context.Context, scopeID string, limit int, cursor string,
) (AuditScopeEventPage, error) {
	if limit < 1 || limit > maxAuditHistoryPage {
		return AuditScopeEventPage{}, fmt.Errorf(
			"audit history limit must be between 1 and %d", maxAuditHistoryPage,
		)
	}
	decoded, err := decodeAuditScopeHistoryCursor(cursor, scopeID)
	if err != nil {
		return AuditScopeEventPage{}, err
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return AuditScopeEventPage{}, fmt.Errorf("starting audit-scope-history snapshot: %w", err)
	}
	page, err := auditScopeHistoryPageTx(ctx, tx, scopeID, limit, cursor, decoded)
	if err != nil {
		_ = tx.Rollback()
		return AuditScopeEventPage{}, err
	}
	if err := tx.Commit(); err != nil {
		return AuditScopeEventPage{}, fmt.Errorf("closing audit-scope-history snapshot: %w", err)
	}
	return page, nil
}

func auditScopeHistoryPageTx(
	ctx context.Context, tx *sql.Tx, scopeID string, limit int, rawCursor string,
	cursor AuditScopeHistoryCursor,
) (AuditScopeEventPage, error) {
	scope, err := auditScopeStatusByIDTx(ctx, tx, scopeID)
	if err != nil {
		return AuditScopeEventPage{}, err
	}
	page := AuditScopeEventPage{
		Scope: scope, Items: make([]AuditEvent, 0, limit), Limit: limit, Cursor: rawCursor,
	}
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM audit_records WHERE kind='event' AND scope_id=$1`, scopeID,
	).Scan(&page.Total); err != nil {
		return AuditScopeEventPage{}, fmt.Errorf("counting audit scope %s history: %w", scopeID, err)
	}
	page.Items, err = auditHistoryEventsTx(ctx, tx, AuditScopeHistoryPageSQL,
		AuditScopeHistoryCursorPageSQL, scopeID, limit, cursor.Sequence, cursor.Ordinal, cursor.EventID)
	if err != nil {
		return AuditScopeEventPage{}, fmt.Errorf("listing audit scope %s history: %w", scopeID, err)
	}
	if len(page.Items) > limit {
		page.Items = page.Items[:limit]
		last := page.Items[len(page.Items)-1]
		page.NextCursor = EncodeAuditScopeHistoryCursor(AuditScopeHistoryCursor{
			ScopeID: scopeID, Sequence: last.OperationSequence,
			Ordinal: last.Ordinal, EventID: last.ID,
		})
	}
	return page, nil
}

func auditScopeStatusByIDTx(
	ctx context.Context, tx *sql.Tx, scopeID string,
) (AuditScopeStatus, error) {
	var scope AuditScopeStatus
	err := tx.QueryRowContext(ctx, `SELECT s.scope_id,s.target_node_id,
		s.enable_operation_id,b.digest,s.entry_count,s.chain_head,COUNT(m.node_id)
		FROM audit_scopes s
		JOIN audit_baselines b ON b.scope_id=s.scope_id AND b.operation_id=s.enable_operation_id
		JOIN audit_memberships m ON m.scope_id=s.scope_id
		WHERE s.scope_id=$1
		GROUP BY s.scope_id,s.target_node_id,s.enable_operation_id,b.digest,
			s.entry_count,s.chain_head`, scopeID).Scan(
		&scope.ID, &scope.TargetNodeID, &scope.EnableOperationID,
		&scope.BaselineDigest, &scope.EntryCount, &scope.ChainHead, &scope.MemberCount,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return AuditScopeStatus{}, fmt.Errorf("audit scope %s: %w", scopeID, corestore.ErrNotFound)
	}
	if err != nil {
		return AuditScopeStatus{}, fmt.Errorf("reading audit scope %s: %w", scopeID, err)
	}
	target, err := corestore.NodeByIDTx(ctx, tx, scope.TargetNodeID)
	if err != nil {
		return AuditScopeStatus{}, err
	}
	scope.TargetTrashed = target.TrashedAt != nil
	if !scope.TargetTrashed {
		scope.TargetPath, err = corestore.PathOf(ctx, tx, scope.TargetNodeID)
		if err != nil {
			return AuditScopeStatus{}, err
		}
	}
	return scope, nil
}

func (s *Audit) auditHistorySnapshot(
	ctx context.Context,
	limit int,
	cursor string,
	resolve func(*sql.Tx) (corestore.Node, error),
) (AuditEventPage, error) {
	if limit < 1 || limit > maxAuditHistoryPage {
		return AuditEventPage{}, fmt.Errorf(
			"audit history limit must be between 1 and %d", maxAuditHistoryPage,
		)
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return AuditEventPage{}, fmt.Errorf("starting audit-history snapshot: %w", err)
	}
	node, err := resolve(tx)
	if err != nil {
		_ = tx.Rollback()
		return AuditEventPage{}, err
	}
	page, err := auditHistoryPageTx(ctx, tx, node, limit, cursor)
	if err != nil {
		_ = tx.Rollback()
		return AuditEventPage{}, err
	}
	if node.TrashedAt == nil {
		page.Path, err = corestore.PathOf(ctx, tx, node.ID)
		if err != nil {
			_ = tx.Rollback()
			return AuditEventPage{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return AuditEventPage{}, fmt.Errorf("closing audit-history snapshot: %w", err)
	}
	return page, nil
}

func auditHistoryPageTx(
	ctx context.Context, tx *sql.Tx, node corestore.Node, limit int, rawCursor string,
) (AuditEventPage, error) {
	var memberships int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM audit_memberships WHERE node_id=$1`, node.ID,
	).Scan(&memberships); err != nil {
		return AuditEventPage{}, fmt.Errorf("checking audit membership for node %d: %w", node.ID, err)
	}
	if memberships == 0 {
		return AuditEventPage{}, fmt.Errorf("node %d: %w", node.ID, corestore.ErrAuditNotEnrolled)
	}
	cursor, err := decodeAuditHistoryCursor(rawCursor, node.ID)
	if err != nil {
		return AuditEventPage{}, err
	}
	page := AuditEventPage{
		Node: node, Items: make([]AuditEvent, 0, limit), Limit: limit, Cursor: rawCursor,
	}
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM audit_records WHERE kind='event' AND node_id=$1`, node.ID,
	).Scan(&page.Total); err != nil {
		return AuditEventPage{}, fmt.Errorf("counting audit history for node %d: %w", node.ID, err)
	}
	page.Items, err = auditHistoryEventsTx(ctx, tx, AuditNodeHistoryPageSQL,
		AuditNodeHistoryCursorPageSQL, node.ID, limit, cursor.Sequence, cursor.Ordinal, cursor.EventID)
	if err != nil {
		return AuditEventPage{}, fmt.Errorf("listing audit history for node %d: %w", node.ID, err)
	}
	if len(page.Items) > limit {
		page.Items = page.Items[:limit]
		last := page.Items[len(page.Items)-1]
		page.NextCursor = EncodeAuditHistoryCursor(AuditHistoryCursor{
			NodeID: node.ID, Sequence: last.OperationSequence,
			Ordinal: last.Ordinal, EventID: last.ID,
		})
	}
	return page, nil
}

func projectAuditEvent(raw []byte, sequence int64) (AuditEvent, error) {
	wrapper, err := audit.UnmarshalJSONRecord(raw)
	if err != nil {
		return AuditEvent{}, fmt.Errorf("decoding stored audit event: %w", err)
	}
	event, err := audithistory.AuditNestedField(wrapper, audithistory.AuditEventField)
	if err != nil {
		return AuditEvent{}, err
	}
	result := AuditEvent{OperationSequence: sequence}
	if result.ID, err = audithistory.AuditDigestField(event, "event_id"); err != nil {
		return AuditEvent{}, err
	}
	if result.OperationID, err = audithistory.AuditUUIDField(event, audithistory.AuditOperationIDField); err != nil {
		return AuditEvent{}, err
	}
	if result.Ordinal, err = audithistory.AuditInt64UnsignedField(event, audithistory.AuditEventOrdinalField); err != nil {
		return AuditEvent{}, err
	}
	if result.NodeID, err = audithistory.AuditInt64UnsignedField(event, vaultrecord.MetadataNodeIDField); err != nil {
		return AuditEvent{}, err
	}
	if result.Kind, err = audithistory.AuditTextField(event, "event_kind"); err != nil {
		return AuditEvent{}, err
	}
	if result.ScopeID, err = audithistory.AuditUUIDField(event, audithistory.AuditScopeIDField); err != nil {
		return AuditEvent{}, err
	}
	if result.RecordedAt, err = audithistory.AuditTimestampField(event, audithistory.AuditRecordedAtField); err != nil {
		return AuditEvent{}, err
	}
	if result.Origin, err = audithistory.AuditTextField(event, audithistory.AuditOriginField); err != nil {
		return AuditEvent{}, err
	}
	if result.AgentLabel, err = auditOptionalTextField(event, auditAgentLabelField); err != nil {
		return AuditEvent{}, err
	}
	if result.PriorNodeRevision, err = audithistory.AuditInt64UnsignedField(event, "prior_node_revision"); err != nil {
		return AuditEvent{}, err
	}
	if result.ResultingNodeRevision, err = audithistory.AuditInt64UnsignedField(event, "resulting_node_revision"); err != nil {
		return AuditEvent{}, err
	}
	if result.PriorCurrentVersionID, err = audithistory.AuditOptionalUUIDField(event, "prior_current_version_id"); err != nil {
		return AuditEvent{}, err
	}
	if result.ResultingCurrentVersionID, err = audithistory.AuditOptionalUUIDField(event, "resulting_current_version_id"); err != nil {
		return AuditEvent{}, err
	}
	if result.SourceVersionID, err = audithistory.AuditOptionalUUIDField(event, audithistory.AuditSourceVersionIDField); err != nil {
		return AuditEvent{}, err
	}
	if result.TargetNodeID, err = auditOptionalNodeIDField(event, audithistory.AuditTargetNodeIDField); err != nil {
		return AuditEvent{}, err
	}
	if result.BaselineDigest, err = audithistory.AuditOptionalDigestField(event, audithistory.AuditBaselineDigestField); err != nil {
		return AuditEvent{}, err
	}
	if result.Attachment, err = projectAuditAttachment(event); err != nil {
		return AuditEvent{}, err
	}
	if result.Kind == "node_path" {
		if result.OldPath, err = auditEventPathField(event, audithistory.AuditPreField); err != nil {
			return AuditEvent{}, err
		}
		if result.NewPath, err = auditEventPathField(event, audithistory.AuditPostField); err != nil {
			return AuditEvent{}, err
		}
	}
	return result, nil
}

func auditOptionalTextField(record audit.Record, name string) (*string, error) {
	value, err := audithistory.AuditField(record, name)
	if err != nil {
		return nil, err
	}
	if value.IsAbsent() {
		return nil, nil //nolint:nilnil // A nil pointer is the canonical absent optional text.
	}
	result, ok := value.TextValue()
	if !ok {
		return nil, fmt.Errorf("audit field %s.%s is not optional text", record.Kind, name)
	}
	return &result, nil
}

func auditOptionalNodeIDField(record audit.Record, name string) (*int64, error) {
	value, err := audithistory.AuditField(record, name)
	if err != nil {
		return nil, err
	}
	if value.IsAbsent() {
		return nil, nil //nolint:nilnil // A nil pointer is the canonical absent optional node ID.
	}
	result, ok := value.UnsignedValue()
	if !ok || result == 0 || result > math.MaxInt64 {
		return nil, fmt.Errorf("audit field %s.%s is not an optional node ID", record.Kind, name)
	}
	signed := int64(result)
	return &signed, nil
}

func projectAuditAttachment(event audit.Record) (*AuditAttachmentChange, error) {
	kind, err := auditOptionalTextField(event, "attachment_kind")
	if err != nil {
		return nil, err
	}
	identity, err := auditOptionalNestedField(event, "attachment_identity")
	if err != nil {
		return nil, err
	}
	if kind == nil {
		if identity != nil {
			return nil, errors.New("audit event has an identity without an attachment kind")
		}
		return nil, nil //nolint:nilnil // A nil pointer is the canonical absent attachment.
	}
	if identity == nil {
		return nil, errors.New("audit attachment lacks its stable identity")
	}
	before, err := auditOptionalNestedField(event, audithistory.AuditPreField)
	if err != nil {
		return nil, err
	}
	after, err := auditOptionalNestedField(event, audithistory.AuditPostField)
	if err != nil {
		return nil, err
	}
	result := &AuditAttachmentChange{Kind: *kind}
	if result.Identity, err = projectAuditAttachmentIdentity(*kind, *identity); err != nil {
		return nil, err
	}
	if result.Before, err = projectAuditAttachmentState(*kind, before); err != nil {
		return nil, err
	}
	if result.After, err = projectAuditAttachmentState(*kind, after); err != nil {
		return nil, err
	}
	if *kind == "photo_authored" {
		if result.After != nil {
			result.Identity.NodeID = result.After.NodeID
		} else if result.Before != nil {
			result.Identity.NodeID = result.Before.NodeID
		}
	}
	return result, nil
}

func projectAuditAttachmentIdentity(
	kind string, record audit.Record,
) (AuditAttachmentIdentity, error) {
	var result AuditAttachmentIdentity
	var err error
	switch kind {
	case "photo_authored":
		if record.Kind != "photo_authored_identity" {
			return result, vaultrecord.ErrInvalidPhotoAsset
		}
		result.FileID, err = audithistory.AuditUUIDField(record, "file_id")
	case audithistory.AuditTagDefinitionKind:
		if record.Kind != "tag_definition_identity" {
			return result, fmt.Errorf("tag-definition identity has kind %q", record.Kind)
		}
		result.TagID, err = audithistory.AuditUUIDField(record, "tag_id")
	case audithistory.AuditTagAssignmentKind:
		if record.Kind != "tag_assignment_identity" {
			return result, fmt.Errorf("tag-assignment identity has kind %q", record.Kind)
		}
		if result.TagID, err = audithistory.AuditUUIDField(record, "tag_id"); err == nil {
			result.NodeID, err = audithistory.AuditInt64UnsignedField(record, vaultrecord.MetadataNodeIDField)
		}
	case "provenance":
		if record.Kind != "provenance_identity_ref" {
			return result, fmt.Errorf("provenance identity has kind %q", record.Kind)
		}
		result.ProvenanceID, err = audithistory.AuditDigestField(record, "identity")
	default:
		return result, fmt.Errorf("unsupported audit attachment kind %q", kind)
	}
	return result, err
}

func projectAuditAttachmentState(
	kind string, record *audit.Record,
) (*AuditAttachmentState, error) {
	if record == nil {
		return nil, nil //nolint:nilnil // A nil pointer is the canonical absent attachment state.
	}
	if record.Kind != kind {
		return nil, fmt.Errorf("audit %s attachment state has kind %q", kind, record.Kind)
	}
	result := &AuditAttachmentState{}
	var err error
	switch kind {
	case "photo_authored":
		var snapshot vaultrecord.PhotoAuthoredSnapshot
		snapshot, err = audithistory.PhotoAuthoredFromAudit(*record)
		result.Photo = &snapshot
		result.NodeID = snapshot.NodeID
	case audithistory.AuditTagDefinitionKind:
		if result.TagID, err = audithistory.AuditUUIDField(*record, "tag_id"); err == nil {
			result.TagName, err = audithistory.AuditTextField(*record, "name")
		}
	case audithistory.AuditTagAssignmentKind:
		if result.TagID, err = audithistory.AuditUUIDField(*record, "tag_id"); err == nil {
			result.NodeID, err = audithistory.AuditInt64UnsignedField(*record, vaultrecord.MetadataNodeIDField)
		}
	case "provenance":
		if result.ProvenanceID, err = audithistory.AuditDigestField(*record, "identity"); err != nil {
			break
		}
		if result.NodeID, err = audithistory.AuditInt64UnsignedField(*record, vaultrecord.MetadataNodeIDField); err != nil {
			break
		}
		if result.IngestID, err = audithistory.AuditUUIDField(*record, "ingest_id"); err != nil {
			break
		}
		if result.OriginalPath, err = auditOptionalBytesField(*record, "original_path"); err != nil {
			break
		}
		if result.OriginalMTime, err = audithistory.AuditOptionalTimestampField(*record, "original_mtime"); err != nil {
			break
		}
		result.Supersedes, err = audithistory.AuditOptionalDigestField(*record, "supersedes")
	default:
		return nil, fmt.Errorf("unsupported audit attachment kind %q", kind)
	}
	if err != nil {
		return nil, err
	}
	return result, nil
}

func auditOptionalNestedField(record audit.Record, name string) (*audit.Record, error) {
	value, err := audithistory.AuditField(record, name)
	if err != nil {
		return nil, err
	}
	if value.IsAbsent() {
		return nil, nil //nolint:nilnil // A nil pointer is the canonical absent nested record.
	}
	result, ok := value.RecordValue()
	if !ok {
		return nil, fmt.Errorf("audit field %s.%s is not an optional record", record.Kind, name)
	}
	return &result, nil
}

func auditOptionalBytesField(record audit.Record, name string) (*string, error) {
	value, err := audithistory.AuditField(record, name)
	if err != nil {
		return nil, err
	}
	if value.IsAbsent() {
		return nil, nil //nolint:nilnil // A nil pointer is the canonical absent byte string.
	}
	result, ok := value.BytesValue()
	if !ok || !utf8.Valid(result) {
		return nil, fmt.Errorf("audit field %s.%s is not optional UTF-8 bytes", record.Kind, name)
	}
	text := string(result)
	return &text, nil
}

func auditEventPathField(record audit.Record, name string) (*AuditPathState, error) {
	state, err := audithistory.AuditNestedField(record, name)
	if err != nil {
		return nil, err
	}
	if state.Kind != audithistory.AuditPathStateKind {
		return nil, fmt.Errorf("audit field %s.%s is not a path state", record.Kind, name)
	}
	value, err := audithistory.AuditField(state, audithistory.AuditPathField)
	if err != nil {
		return nil, err
	}
	path, ok := value.BytesValue()
	if !ok {
		return nil, fmt.Errorf("audit field %s.%s is not a byte path", state.Kind, audithistory.AuditPathField)
	}
	stateValue, err := audithistory.AuditTextField(state, audithistory.AuditStateField)
	if err != nil {
		return nil, err
	}
	result := AuditPathState{Path: string(path), State: stateValue}
	if err := ValidateAuditPathState(result.Path, result.State); err != nil {
		return nil, err
	}
	return &result, nil
}

// ValidateAuditPathState checks the canonical coordinate domain used by an
// audit path event. It deliberately does not use host-filesystem path rules.
func ValidateAuditPathState(path, state string) error {
	if !utf8.ValidString(path) {
		return errors.New("audit path is not valid UTF-8")
	}
	switch state {
	case "live":
		if validAuditLiveCoordinate(path) {
			return nil
		}
	case "trash":
		if validAuditTrashCoordinate(path) {
			return nil
		}
	}
	return fmt.Errorf("audit path %q is not canonical for state %q", path, state)
}

func validAuditLiveCoordinate(path string) bool {
	if path == "/" {
		return true
	}
	return strings.HasPrefix(path, "/") && validAuditPathComponents(path[1:])
}

func validAuditTrashCoordinate(path string) bool {
	const knownPrefix = "@trash/known/"
	const unknownPrefix = "@trash/unknown/"
	if after, ok := strings.CutPrefix(path, knownPrefix); ok {
		return validAuditPathComponents(after)
	}
	if !strings.HasPrefix(path, unknownPrefix) {
		return false
	}
	remainder := strings.TrimPrefix(path, unknownPrefix)
	parts := strings.Split(remainder, "/")
	if len(parts) == 0 || parts[0] == "" || (len(parts[0]) > 1 && parts[0][0] == '0') {
		return false
	}
	id, err := strconv.ParseUint(parts[0], 10, 64)
	if err != nil || id == 0 || id > math.MaxInt64 {
		return false
	}
	return len(parts) == 1 || validAuditPathComponents(strings.Join(parts[1:], "/"))
}

func validAuditPathComponents(path string) bool {
	if path == "" || strings.HasSuffix(path, "/") {
		return false
	}
	for component := range strings.SplitSeq(path, "/") {
		if component == "" || component == "." || component == ".." ||
			strings.ContainsRune(component, 0) {
			return false
		}
	}
	return true
}

// ValidateAuditHistoryCursor checks that an opaque cursor belongs to nodeID.
func ValidateAuditHistoryCursor(raw string, nodeID int64) error {
	_, err := decodeAuditHistoryCursor(raw, nodeID)
	return err
}

func decodeAuditHistoryCursor(raw string, nodeID int64) (AuditHistoryCursor, error) {
	if raw == "" {
		return AuditHistoryCursor{}, nil
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(raw)
	if err != nil {
		return AuditHistoryCursor{}, fmt.Errorf("%w: malformed encoding", corestore.ErrInvalidAuditCursor)
	}
	parts := strings.Split(string(decoded), ":")
	if len(parts) != 4 {
		return AuditHistoryCursor{}, fmt.Errorf("%w: malformed fields", corestore.ErrInvalidAuditCursor)
	}
	parsedNodeID, nodeErr := strconv.ParseInt(parts[0], 10, 64)
	sequence, sequenceErr := strconv.ParseInt(parts[1], 10, 64)
	ordinal, ordinalErr := strconv.ParseInt(parts[2], 10, 64)
	if nodeErr != nil || sequenceErr != nil || ordinalErr != nil ||
		parsedNodeID != nodeID || nodeID < 1 || sequence < 1 || ordinal < 0 ||
		audithistory.ValidateAuditDigest("history event", parts[3]) != nil {
		return AuditHistoryCursor{}, fmt.Errorf("%w: invalid or mismatched fields", corestore.ErrInvalidAuditCursor)
	}
	return AuditHistoryCursor{
		NodeID: parsedNodeID, Sequence: sequence, Ordinal: ordinal, EventID: parts[3],
	}, nil
}

func EncodeAuditHistoryCursor(cursor AuditHistoryCursor) string {
	raw := fmt.Sprintf("%d:%d:%d:%s",
		cursor.NodeID, cursor.Sequence, cursor.Ordinal, cursor.EventID)
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// ValidateAuditScopeHistoryCursor checks that an opaque cursor belongs to scopeID.
func ValidateAuditScopeHistoryCursor(raw, scopeID string) error {
	_, err := decodeAuditScopeHistoryCursor(raw, scopeID)
	return err
}

func decodeAuditScopeHistoryCursor(raw, scopeID string) (AuditScopeHistoryCursor, error) {
	if err := corestore.ValidateUUIDv4(scopeID); err != nil {
		return AuditScopeHistoryCursor{}, fmt.Errorf("%w: invalid scope ID", corestore.ErrInvalidAuditCursor)
	}
	if raw == "" {
		return AuditScopeHistoryCursor{}, nil
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(raw)
	if err != nil {
		return AuditScopeHistoryCursor{}, fmt.Errorf("%w: malformed encoding", corestore.ErrInvalidAuditCursor)
	}
	parts := strings.Split(string(decoded), ":")
	if len(parts) != 4 {
		return AuditScopeHistoryCursor{}, fmt.Errorf("%w: malformed fields", corestore.ErrInvalidAuditCursor)
	}
	sequence, sequenceErr := strconv.ParseInt(parts[1], 10, 64)
	ordinal, ordinalErr := strconv.ParseInt(parts[2], 10, 64)
	if parts[0] != scopeID || sequenceErr != nil || ordinalErr != nil ||
		sequence < 1 || ordinal < 0 || audithistory.ValidateAuditDigest("history event", parts[3]) != nil {
		return AuditScopeHistoryCursor{}, fmt.Errorf("%w: invalid or mismatched fields", corestore.ErrInvalidAuditCursor)
	}
	return AuditScopeHistoryCursor{
		ScopeID: scopeID, Sequence: sequence, Ordinal: ordinal, EventID: parts[3],
	}, nil
}

func EncodeAuditScopeHistoryCursor(cursor AuditScopeHistoryCursor) string {
	raw := fmt.Sprintf("%s:%d:%d:%s",
		cursor.ScopeID, cursor.Sequence, cursor.Ordinal, cursor.EventID)
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

const AuditScopeHistoryPageSQL = `SELECT record_json,operation_sequence FROM audit_records
	WHERE kind='event' AND scope_id=$1
	ORDER BY operation_sequence DESC,event_ordinal DESC,event_id DESC LIMIT $2`
const AuditScopeHistoryCursorPageSQL = `SELECT record_json,operation_sequence FROM audit_records
	WHERE kind='event' AND scope_id=$1 AND (operation_sequence,event_ordinal,event_id)<($2,$3,$4)
	ORDER BY operation_sequence DESC,event_ordinal DESC,event_id DESC LIMIT $5`
const AuditNodeHistoryPageSQL = `SELECT record_json,operation_sequence FROM audit_records
	WHERE kind='event' AND node_id=$1
	ORDER BY operation_sequence DESC,event_ordinal DESC,event_id DESC LIMIT $2`
const AuditNodeHistoryCursorPageSQL = `SELECT record_json,operation_sequence FROM audit_records
	WHERE kind='event' AND node_id=$1 AND (operation_sequence,event_ordinal,event_id)<($2,$3,$4)
	ORDER BY operation_sequence DESC,event_ordinal DESC,event_id DESC LIMIT $5`

func auditHistoryEventsTx(
	ctx context.Context, tx *sql.Tx, firstQuery, cursorQuery string,
	id any, limit int, sequence, ordinal int64, eventID string,
) ([]AuditEvent, error) {
	query, args := firstQuery, []any{id, limit + 1}
	if sequence != 0 {
		query, args = cursorQuery, []any{id, sequence, ordinal, eventID, limit + 1}
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := make([]AuditEvent, 0, limit+1)
	for rows.Next() {
		var raw string
		var sequence int64
		if err := rows.Scan(&raw, &sequence); err != nil {
			return nil, fmt.Errorf("scanning audit history: %w", err)
		}
		event, err := projectAuditEvent([]byte(raw), sequence)
		if err != nil {
			return nil, err
		}
		items = append(items, event)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}
