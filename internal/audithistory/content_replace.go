package audithistory

import (
	"fmt"
)

func PositiveAuditRevision(value int64) (uint64, error) {
	return PositiveAuditInteger("content revision", value)
}

func PositiveAuditInteger(name string, value int64) (uint64, error) {
	if value <= 0 {
		return 0, fmt.Errorf("audit %s must be positive, got %d", name, value)
	}
	return uint64(value), nil
}
