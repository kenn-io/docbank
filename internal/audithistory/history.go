package audithistory

import (
	"fmt"

	"go.kenn.io/docbank/internal/audit"
)

func AuditTimestampField(record audit.Record, name string) (string, error) {
	value, err := AuditField(record, name)
	if err != nil {
		return "", err
	}
	result, ok := value.TimestampValue()
	if !ok {
		return "", fmt.Errorf("audit field %s.%s is not a timestamp", record.Kind, name)
	}
	return result, nil
}

func AuditOptionalDigestField(record audit.Record, name string) (*string, error) {
	value, err := AuditField(record, name)
	if err != nil {
		return nil, err
	}
	if value.IsAbsent() {
		return nil, nil //nolint:nilnil // A nil pointer is the canonical absent optional digest.
	}
	result, ok := value.DigestValue()
	if !ok {
		return nil, fmt.Errorf("audit field %s.%s is not an optional digest", record.Kind, name)
	}
	return &result, nil
}

func AuditOptionalTimestampField(record audit.Record, name string) (*string, error) {
	value, err := AuditField(record, name)
	if err != nil {
		return nil, err
	}
	if value.IsAbsent() {
		return nil, nil //nolint:nilnil // A nil pointer is the canonical absent timestamp.
	}
	result, ok := value.TimestampValue()
	if !ok {
		return nil, fmt.Errorf("audit field %s.%s is not an optional timestamp", record.Kind, name)
	}
	return &result, nil
}
