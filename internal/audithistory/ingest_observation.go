package audithistory

import (
	"errors"
	"fmt"
	"unicode/utf8"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func auditedMutationFirstEventKind(mutation audit.Record) (string, error) {
	events, err := AuditRecordListField(mutation, "events")
	if err != nil || len(events) == 0 {
		return "", errors.New("attached-metadata mutation must contain an event")
	}
	return AuditTextField(events[0], "event_kind")
}

func (replay *AuditedHistoryReplay) ValidateIngestObservationDelta(
	mutation audit.Record, operationID string,
	deltaRecords map[string]StoredAuditRecord, usedDeltas map[string]bool,
) (ReplayedProvenanceMutation, error) {
	digest, err := AuditDigestField(mutation, "attached_metadata_change_digest")
	if err != nil {
		return ReplayedProvenanceMutation{}, err
	}
	delta, ok := deltaRecords[digest]
	if !ok || usedDeltas[digest] {
		return ReplayedProvenanceMutation{}, errors.New("ingest observation lacks one unique attached-metadata delta")
	}
	if err := requireAuditUUID(delta.Record, AuditOperationIDField, operationID); err != nil {
		return ReplayedProvenanceMutation{}, err
	}
	changes, err := AuditRecordListField(delta.Record, "changes")
	if err != nil || len(changes) < 1 || len(changes) > 3 {
		return ReplayedProvenanceMutation{}, errors.New("ingest observation must contain one fact and optional ingest and binding")
	}
	var provenance, ingest, binding audit.Record
	for _, change := range changes {
		post, err := ValidateAuditedIngestAddition(change)
		if err != nil {
			return ReplayedProvenanceMutation{}, err
		}
		switch post.Kind {
		case vaultrecord.MetadataProvenanceType:
			if provenance.Kind != "" {
				return ReplayedProvenanceMutation{}, errors.New("ingest observation repeats its fact change")
			}
			provenance = post
		case vaultrecord.MetadataIngestType:
			if ingest.Kind != "" {
				return ReplayedProvenanceMutation{}, errors.New("ingest observation repeats its ingest change")
			}
			ingest = post
		case vaultrecord.MetadataProvenanceVersionBindingType:
			if binding.Kind != "" {
				return ReplayedProvenanceMutation{}, errors.New("ingest observation repeats its binding change")
			}
			binding = post
		default:
			return ReplayedProvenanceMutation{}, fmt.Errorf(
				"ingest observation carries unsupported attachment %q", post.Kind,
			)
		}
	}
	if provenance.Kind == "" {
		return ReplayedProvenanceMutation{}, errors.New("ingest observation lacks its fact change")
	}
	ingestID, err := AuditUUIDField(provenance, "ingest_id")
	if err != nil {
		return ReplayedProvenanceMutation{}, err
	}
	ingestAdded := ingest.Kind != ""
	if ingestAdded {
		if err := requireAuditUUID(ingest, "ingest_id", ingestID); err != nil {
			return ReplayedProvenanceMutation{}, err
		}
		key, err := AttachedAuditKey(ingest)
		if err != nil {
			return ReplayedProvenanceMutation{}, err
		}
		if _, exists := replay.Attachments[key]; exists {
			return ReplayedProvenanceMutation{}, errors.New("ingest observation reuses ingest identity")
		}
	} else {
		ingest, err = replay.ingestAttachment(ingestID)
		if err != nil {
			return ReplayedProvenanceMutation{}, err
		}
	}
	if err := validateReplayedOperationalIngest(ingest); err != nil {
		return ReplayedProvenanceMutation{}, err
	}
	if err := validateReplayedProvenance(provenance, ingestID); err != nil {
		return ReplayedProvenanceMutation{}, err
	}
	if supersedes, err := AuditOptionalDigestField(provenance, "supersedes"); err != nil {
		return ReplayedProvenanceMutation{}, err
	} else if supersedes != nil {
		return ReplayedProvenanceMutation{}, errors.New("ingest observation cannot supersede provenance")
	}
	nodeID, err := AuditUnsignedField(provenance, vaultrecord.MetadataNodeIDField)
	if err != nil || !replay.memberSet[nodeID] {
		return ReplayedProvenanceMutation{}, fmt.Errorf("ingest observation targets unaudited node %d", nodeID)
	}
	topologyIndex, ok := replay.TopologyIndex[nodeID]
	if !ok {
		return ReplayedProvenanceMutation{}, fmt.Errorf("ingest observation target %d is absent from topology", nodeID)
	}
	topology := replay.Topology[topologyIndex]
	state, err := AuditTextField(topology, AuditStateField)
	if err != nil {
		return ReplayedProvenanceMutation{}, err
	}
	if state != AuditNodeStateLive {
		return ReplayedProvenanceMutation{}, fmt.Errorf(
			"ingest observation targets non-live node %d", nodeID,
		)
	}
	nodeKind, err := AuditTextField(topology, "node_kind")
	if err != nil {
		return ReplayedProvenanceMutation{}, err
	}
	if nodeKind != vaultrecord.NodeKindFile {
		return ReplayedProvenanceMutation{}, fmt.Errorf("ingest observation targets non-file node %d", nodeID)
	}
	key, err := AttachedAuditKey(provenance)
	if err != nil {
		return ReplayedProvenanceMutation{}, err
	}
	if _, exists := replay.Attachments[key]; exists {
		return ReplayedProvenanceMutation{}, errors.New("ingest observation reuses provenance identity")
	}
	if binding.Kind != "" {
		bindingKey, err := AttachedAuditKey(binding)
		if err != nil {
			return ReplayedProvenanceMutation{}, err
		}
		if _, exists := replay.Attachments[bindingKey]; exists {
			return ReplayedProvenanceMutation{}, errors.New("ingest observation reuses binding identity")
		}
		provenanceIdentity, err := AuditDigestField(provenance, "identity")
		if err != nil {
			return ReplayedProvenanceMutation{}, err
		}
		state := replay.States[nodeID]
		contentVersionID, err := AuditUUIDField(state, auditCurrentVersionIDField)
		if err != nil {
			return ReplayedProvenanceMutation{}, err
		}
		observedAt, err := AuditTimestampField(mutation, AuditRecordedAtField)
		if err != nil {
			return ReplayedProvenanceMutation{}, err
		}
		if err := validateAuditedProvenanceVersionBinding(
			binding, provenanceIdentity, contentVersionID, observedAt,
		); err != nil {
			return ReplayedProvenanceMutation{}, err
		}
	}
	usedDeltas[digest] = true
	return ReplayedProvenanceMutation{
		nodeID: nodeID, ingest: ingest, provenance: provenance, binding: binding,
		digest: digest, ingestAdded: ingestAdded, eventKind: "ingest_observe",
	}, nil
}

func validateReplayedOperationalIngest(record audit.Record) error {
	if record.Kind != vaultrecord.MetadataIngestType {
		return errors.New("ingest observation has the wrong ingest record kind")
	}
	if _, err := AuditUUIDField(record, "ingest_id"); err != nil {
		return err
	}
	if _, err := AuditTimestampField(record, "started_at"); err != nil {
		return err
	}
	sourceKind, err := AuditTextField(record, "source_kind")
	if err != nil {
		return err
	}
	if sourceKind == "" || query.IsEmbeddedSourceKind(sourceKind) {
		return errors.New("ingest observation requires an operational source kind")
	}
	description, err := AuditField(record, "source_desc")
	if err != nil {
		return err
	}
	if value, ok := description.BytesValue(); !ok || len(value) == 0 || !utf8.Valid(value) {
		return errors.New("ingest observation has invalid source description")
	}
	return nil
}
