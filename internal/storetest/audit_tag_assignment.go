package storetest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func NewAuditedTagStore(t *testing.T) (*store.Store, vaultrecord.Tag, corestore.Node) {
	t.Helper()
	s := New(t)
	SeedMetadataRoundTrip(t, s)
	tag := MustTag(t, s, "reviewed")
	projects := MustNodeAt(t, s, "/Projects")
	report := MustNodeAt(t, s, "/Projects/report.txt")
	SeedInitialAuditAuthority(t, s, projects.ID)
	return s, tag, report
}

func AuditEventKindForSequence(t *testing.T, s *store.Store, sequence int64) string {
	t.Helper()
	records, err := audithistory.LoadInitialAuditRecords(t.Context(), s.DB)
	require.NoError(t, err)
	mutations, err := audithistory.AuditRecordsByOptionalSequence(records["canonical_mutation"], sequence)
	require.NoError(t, err)
	events, err := audithistory.AuditRecordListField(mutations[sequence].Record, "events")
	require.NoError(t, err)
	require.Len(t, events, 1)
	kind, err := audithistory.AuditTextField(events[0], "event_kind")
	require.NoError(t, err)
	return kind
}
