package audithistory

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAuditScopeRecordsRejectsUntrustedEntryCountWithoutPreallocation(t *testing.T) {
	t.Parallel()
	_, err := AuditScopeRecordsByScope(nil, []InitialAuditScope{{
		ScopeID:    "11111111-1111-4111-8111-111111111111",
		EntryCount: math.MaxInt64,
	}})
	require.ErrorContains(t, err, "scope chain")
}
