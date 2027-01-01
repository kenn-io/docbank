package audithistory

import (
	"errors"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func ProvenanceVersionBindingAuditRecord(binding vaultrecord.ProvenanceVersionBinding) (audit.Record, error) {
	provenanceIdentity, err := audit.DigestHex(binding.ProvenanceIdentity)
	if err != nil {
		return audit.Record{}, err
	}
	contentVersionID, err := audit.UUID(binding.ContentVersionID)
	if err != nil {
		return audit.Record{}, err
	}
	observedAt, err := audit.Timestamp(binding.ObservedAt)
	if err != nil {
		return audit.Record{}, err
	}
	basisRef, err := audit.Text(binding.BasisRef)
	if err != nil {
		return audit.Record{}, err
	}
	return audit.Record{Kind: vaultrecord.MetadataProvenanceVersionBindingType, Fields: []audit.Field{
		{Name: "provenance_identity", Value: provenanceIdentity},
		{Name: "content_version_id", Value: contentVersionID},
		{Name: "observed_at", Value: observedAt},
		{Name: "basis_ref", Value: basisRef},
	}}, nil
}

func validateAuditedProvenanceVersionBinding(
	record audit.Record, provenanceIdentity, contentVersionID, observedAt string,
) error {
	if record.Kind != vaultrecord.MetadataProvenanceVersionBindingType {
		return errors.New("provenance binding attachment has the wrong record kind")
	}
	if err := requireAuditDigest(record, "provenance_identity", provenanceIdentity); err != nil {
		return errors.New("provenance binding does not identify its observed fact")
	}
	if err := requireAuditUUID(record, "content_version_id", contentVersionID); err != nil {
		return errors.New("provenance binding does not identify the exact observed version")
	}
	recordedObservedAt, err := AuditTimestampField(record, "observed_at")
	if err != nil || recordedObservedAt != observedAt {
		return errors.New("provenance binding observation time does not match its operation")
	}
	if err := RequireAuditText(record, "basis_ref", vaultrecord.ProvenanceVersionBindingBasis); err != nil {
		return errors.New("provenance binding has an invalid basis")
	}
	return nil
}
