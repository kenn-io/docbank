package audithistory

import (
	"encoding/hex"
	"fmt"

	"go.kenn.io/docbank/internal/audit"
)

type AuditRecordHash struct {
	Text  string
	Value audit.Value
}

func HashAuditRecord(record audit.Record) (AuditRecordHash, error) {
	digest, err := audit.Hash(record)
	if err != nil {
		return AuditRecordHash{}, fmt.Errorf("hashing %s audit record: %w", record.Kind, err)
	}
	return AuditRecordHash{Text: hex.EncodeToString(digest[:]), Value: audit.Digest(digest)}, nil
}
