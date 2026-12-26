package audithistory

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func TestPhotoAuthoredAuditRejectsUnsupportedConfirmationBits(t *testing.T) {
	t.Parallel()
	snapshot := vaultrecord.PhotoAuthoredSnapshot{FileID: "40000000-0000-4000-8000-000000000001", NodeID: 1, Revision: 1}
	for _, confirmed := range []uint64{128, 256} {
		record, err := PhotoAuthoredAuditRecord(snapshot)
		require.NoError(t, err)
		for i := range record.Fields {
			if record.Fields[i].Name == "confirmed_fields" {
				record.Fields[i].Value = audit.Unsigned(confirmed)
			}
		}
		_, err = PhotoAuthoredFromAudit(record)
		require.ErrorIs(t, err, vaultrecord.ErrInvalidPhotoAsset)
	}
}
