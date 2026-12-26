package audithistory

import (
	"context"
	"errors"
	"fmt"
	"math"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/vaultrecord"
)

const auditPriorCurrentVersionIDField = "prior_current_version_id"

const auditResultingCurrentVersionIDField = "resulting_current_version_id"

func PhotoAuthoredAuditRecord(s vaultrecord.PhotoAuthoredSnapshot) (audit.Record, error) {
	if err := vaultrecord.ValidatePhotoAuthored(s.Values); err != nil {
		return audit.Record{}, err
	}
	file, err := audit.UUID(s.FileID)
	if err != nil {
		return audit.Record{}, err
	}
	node, err := PositiveAuditNodeID(s.NodeID)
	if err != nil {
		return audit.Record{}, err
	}
	revision, err := PositiveAuditRevision(s.Revision)
	if err != nil {
		return audit.Record{}, err
	}
	v := s.Values
	rating, rotation := v.Rating, v.Rotation
	fields := []audit.Field{{Name: "file_id", Value: file}, {Name: "node_id", Value: audit.Unsigned(node)}, {Name: "revision", Value: audit.Unsigned(revision)}, {Name: "rating", Value: audit.Unsigned(uint64(rating))}} //nolint:gosec // ValidatePhotoAuthored bounds rating to 0 through 5.
	for _, f := range []struct{ name, value string }{{"flag", v.Flag}, {"label", v.Label}, {"caption", v.Caption}, {"creator", v.Creator}, {"copyright", v.Copyright}, {"flag_owner", v.FlagOwner}} {
		text, err := audit.Text(f.value)
		if err != nil {
			return audit.Record{}, err
		}
		fields = append(fields, audit.Field{Name: f.name, Value: text})
	}
	fields = append(fields,
		audit.Field{Name: "rotation", Value: audit.Unsigned(uint64(rotation))}, //nolint:gosec // ValidatePhotoAuthored bounds rotation to 0 through 270.
		audit.Field{Name: "confirmed_fields", Value: audit.Unsigned(uint64(v.Confirmed))},
	)
	return audit.Record{Kind: "photo_authored", Fields: fields}, nil
}

func PhotoAuthoredFromAudit(r audit.Record) (vaultrecord.PhotoAuthoredSnapshot, error) {
	var s vaultrecord.PhotoAuthoredSnapshot
	var err error
	if r.Kind != "photo_authored" {
		return s, vaultrecord.ErrInvalidPhotoAsset
	}
	if s.FileID, err = AuditUUIDField(r, "file_id"); err != nil {
		return s, err
	}
	if s.NodeID, err = AuditInt64UnsignedField(r, "node_id"); err != nil {
		return s, err
	}
	if s.Revision, err = AuditInt64UnsignedField(r, "revision"); err != nil {
		return s, err
	}
	rating, err := AuditUnsignedField(r, "rating")
	if err != nil || rating > 5 {
		return s, vaultrecord.ErrInvalidPhotoAsset
	}
	s.Values.Rating = int(rating)
	confirmed, err := AuditUnsignedField(r, "confirmed_fields")
	if err != nil || confirmed > math.MaxUint8 {
		return s, vaultrecord.ErrInvalidPhotoAsset
	}
	s.Values.Confirmed = vaultrecord.PhotoAuthoredFields(confirmed)
	rotation, err := AuditUnsignedField(r, "rotation")
	if err != nil || rotation > 270 {
		return s, vaultrecord.ErrInvalidPhotoAsset
	}
	s.Values.Rotation = int(rotation)
	for _, f := range []struct {
		name  string
		value *string
	}{{"flag", &s.Values.Flag}, {"label", &s.Values.Label}, {"caption", &s.Values.Caption}, {"creator", &s.Values.Creator}, {"copyright", &s.Values.Copyright}, {"flag_owner", &s.Values.FlagOwner}} {
		*f.value, err = AuditTextField(r, f.name)
		if err != nil {
			return s, err
		}
	}
	if s.NodeID < 1 || s.Revision < 1 {
		return s, vaultrecord.ErrInvalidPhotoAsset
	}
	return s, vaultrecord.ValidatePhotoAuthored(s.Values)
}

func appendAuditPhotoAuthored(ctx context.Context, q metadataQuerier, records *[]audit.Record) error {
	rows, err := q.QueryContext(ctx, `SELECT file_id,node_id,revision,rating,flag,label,caption,creator,copyright,rotation,confirmed_fields,flag_owner FROM photo_files WHERE role<>'sidecar' ORDER BY file_id`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var s vaultrecord.PhotoAuthoredSnapshot
		v := &s.Values
		if err := rows.Scan(&s.FileID, &s.NodeID, &s.Revision, &v.Rating, &v.Flag, &v.Label, &v.Caption, &v.Creator, &v.Copyright, &v.Rotation, &v.Confirmed, &v.FlagOwner); err != nil {
			return err
		}
		r, err := PhotoAuthoredAuditRecord(s)
		if err != nil {
			return err
		}
		*records = append(*records, r)
	}
	return rows.Err()
}

func (replay *AuditedHistoryReplay) applyPhotoAuthored(vaultID string, mutation, allocation StoredAuditRecord, scopeIDs []string, scopeEntries map[string]StoredAuditRecord, deltas, events map[string]StoredAuditRecord, usedDeltas, usedEvents map[string]bool) error {
	operationID, err := replay.validateAttachmentMutation(vaultID, mutation.Record)
	if err != nil {
		return err
	}
	change, digest, err := validateAttachmentDelta(mutation.Record, operationID, deltas, usedDeltas)
	if err != nil {
		return err
	}
	if err := RequireAuditText(change, "record_kind", "photo_authored"); err != nil {
		return err
	}
	pre, err := AuditNestedField(change, AuditPreField)
	if err != nil {
		return err
	}
	post, err := AuditNestedField(change, AuditPostField)
	if err != nil {
		return err
	}
	b, err := PhotoAuthoredFromAudit(pre)
	if err != nil {
		return err
	}
	a, err := PhotoAuthoredFromAudit(post)
	if err != nil {
		return err
	}
	if b.FileID != a.FileID || b.NodeID != a.NodeID || a.Revision != b.Revision+1 {
		return errors.New("photo audit alters identity or skips a revision")
	}
	key, err := AttachedAuditKey(pre)
	if err != nil {
		return err
	}
	current, exists := replay.Attachments[key]
	if !exists && b.Revision == 1 && b.Values == (vaultrecord.PhotoAuthored{}) {
		// Schema 28 enrolled files before authored decisions existed.
		current = pre
	}
	if !AuditRecordEqual(current, pre) {
		return errors.New("photo audit prior values differ from replay")
	}
	identity, err := AttachedAuditIdentity(pre)
	if err != nil {
		return err
	}
	stored, err := AuditNestedField(change, "stable_identity")
	if err != nil || !AuditRecordEqual(identity, stored) {
		return errors.New("photo audit identity differs from delta")
	}
	nodeID, err := PositiveAuditNodeID(b.NodeID)
	if err != nil {
		return err
	}
	expectedScopes := []replayedAuditedTagCandidate{}
	for id, scope := range replay.scopes {
		if scope.memberSet[nodeID] {
			expectedScopes = append(expectedScopes, replayedAuditedTagCandidate{nodeID: nodeID, scopeID: id})
		}
	}
	if err := requireAuditedTagScopeFanout("photo edit", scopeIDs, expectedScopes); err != nil {
		return err
	}
	list, err := AuditRecordListField(mutation.Record, "events")
	if err != nil || len(list) != len(scopeIDs) {
		return errors.New("photo audit event count differs from scope count")
	}
	ordinal := uint64(0)
	for i, event := range list {
		if err := validateAuditEventWrapper(operationID, ordinal, event, events, usedEvents); err != nil {
			return err
		}
		scopeID, err := AuditUUIDField(event, AuditScopeIDField)
		if err != nil {
			return err
		}
		if scopeID != scopeIDs[i] {
			return errors.New("photo audit scope ordering differs")
		}
		if err := requireMatchingEventEnvelope(mutation.Record, event); err != nil {
			return err
		}
		if err := requireAuditUnsigned(event, vaultrecord.MetadataNodeIDField, nodeID); err != nil {
			return err
		}
		if err := RequireAuditText(event, "event_kind", "photo_authored"); err != nil {
			return err
		}
		if err := RequireAuditText(event, "attachment_kind", "photo_authored"); err != nil {
			return err
		}
		eid, err := AuditNestedField(event, "attachment_identity")
		if err != nil || !AuditRecordEqual(eid, identity) {
			return errors.New("photo event identity differs")
		}
		for _, field := range []string{AuditPreField, AuditPostField} {
			want, err := AuditNestedField(change, field)
			if err != nil {
				return err
			}
			got, err := AuditNestedField(event, field)
			if err != nil || !AuditRecordEqual(want, got) {
				return errors.New("photo event values differ from delta")
			}
		}
		ordinal++
		if err := replay.validateAttachmentEventState(event, nodeID); err != nil {
			return err
		}
		if err := requireAuditAbsentFields(event, "target_node_id", "source_version_id", AuditTopologyDeltaField, "baseline_digest"); err != nil {
			return err
		}
	}
	if err := replay.validateMemberStateChanges(mutation.Record, []uint64{nodeID}); err != nil {
		return err
	}
	if err := requireAuditUnsigned(mutation.Record, AuditAttachedMetadataChangeCountField, 1); err != nil {
		return err
	}
	if err := replay.advanceScopes(vaultID, mutation, scopeIDs, scopeEntries); err != nil {
		return err
	}
	if err := replay.advanceAllocation(vaultID, operationID, mutation, allocation, digest, 1); err != nil {
		return err
	}
	usedDeltas[digest] = true
	if err := replay.applyTagAssignmentState(ReplayedTagAssignment{nodeID: nodeID, assignment: post, assign: true}, mutation.Record); err != nil {
		return fmt.Errorf("applying photo audit: %w", err)
	}
	return nil
}
