package audithistory

import (
	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func IngestAuditRecord(ingest vaultrecord.MetadataIngest) (audit.Record, error) {
	id, err := audit.UUID(ingest.ID)
	if err != nil {
		return audit.Record{}, err
	}
	startedAt, err := audit.Timestamp(ingest.StartedAt)
	if err != nil {
		return audit.Record{}, err
	}
	sourceKind, err := audit.Text(ingest.SourceKind)
	if err != nil {
		return audit.Record{}, err
	}
	return audit.Record{Kind: vaultrecord.MetadataIngestType, Fields: []audit.Field{
		{Name: "ingest_id", Value: id},
		{Name: "started_at", Value: startedAt},
		{Name: "source_kind", Value: sourceKind},
		{Name: "source_desc", Value: audit.Bytes([]byte(ingest.SourceDesc))},
	}}, nil
}
