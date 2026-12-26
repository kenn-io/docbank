package audithistory

import (
	"cmp"
	"slices"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func SortAuditTopologyRecords(records []audit.Record) error {
	type keyedRecord struct {
		id     uint64
		record audit.Record
	}
	keyed := make([]keyedRecord, len(records))
	for index, record := range records {
		id, err := AuditUnsignedField(record, vaultrecord.MetadataNodeIDField)
		if err != nil {
			return err
		}
		keyed[index] = keyedRecord{id: id, record: record}
	}
	slices.SortFunc(keyed, func(left, right keyedRecord) int { return cmp.Compare(left.id, right.id) })
	for index := range keyed {
		records[index] = keyed[index].record
	}
	return nil
}
