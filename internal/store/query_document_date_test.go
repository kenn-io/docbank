package store

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/query"
)

func TestDocumentDateSearchPublishedEvent(t *testing.T) {
	t.Parallel()
	checkDocumentDateSearchPublishedEvent(t, newTestStore)
}

func checkDocumentDateSearchPublishedEvent(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	node, err := s.CreateFile(ctx, s.RootID(), "date-fixture.txt", fakeHash("a1"), 10, "text/plain")
	require.NoError(t, err)
	target := requireDocumentEventTarget(t, s, node.CurrentVersionID)
	record := documentEventRecord(t, s.VaultID(), node.CurrentVersionID, "d1")
	event := &record.Events[0]
	event.DateValue, event.Precision, event.TimezoneKind = "2020-03-05T01:30:00", "second", "offset"
	event.RawValue, event.ZoneText, event.OffsetSeconds = "2020-03-05T01:30:00+02:00", "+02:00", new(7200)
	event.AxisKey, err = document.EventAxisKey(event.DateValue, event.Precision, event.TimezoneKind, event.OffsetSeconds)
	require.NoError(t, err)
	event.UTCKey, _, err = document.EventUTCKey(event.DateValue, event.Precision, event.TimezoneKind, event.OffsetSeconds)
	require.NoError(t, err)
	event.EventID = document.DocumentEventID(s.VaultID(), node.CurrentVersionID, event.SourceKey, event.DateKind, event.DateValue, event.Precision, event.TimezoneKind, event.EvidenceSHA256)
	record.Primaries = nil
	for _, disclosure := range []string{"safe", "full"} {
		primary, ok := document.SelectPrimaryEvent(record.Events, record.DocumentKind, "vault", disclosure)
		require.True(t, ok)
		record.Primaries = append(record.Primaries, primary)
	}
	_, err = s.PublishDocumentEvents(ctx, target, DocumentEventsDeriverFingerprint, requireDocumentEventInputsSHA256(t, s, target), mustMarshalDocumentEvents(t, record))
	require.NoError(t, err)
	for _, tc := range []struct {
		text string
		want bool
	}{
		{"date:2020-03-04", true}, {"date:2020-03-05", false},
	} {
		compiled := compileFixtureQuery(t, s, tc.text, query.Filters{})
		ids := compiledFixtureIDs(t, s.db, compiled, "")
		if tc.want {
			require.Equal(t, []int64{node.ID}, ids)
		} else {
			require.Empty(t, ids)
		}
	}
}
func TestDocumentDateAllDayEventMatchesSecondDay(t *testing.T) {
	t.Parallel()
	checkDocumentDateAllDayEventMatchesSecondDay(t, newTestStore)
}

func checkDocumentDateAllDayEventMatchesSecondDay(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	node, err := s.CreateFile(ctx, s.RootID(), "calendar.ics", fakeHash("c1"), 10, "text/calendar")
	require.NoError(t, err)
	target := requireDocumentEventTarget(t, s, node.CurrentVersionID)
	record := documentEventRecord(t, s.VaultID(), node.CurrentVersionID, "c2")
	record.DocumentKind = "calendar"
	start := record.Events[0]
	start.SourceKey = "metadata/c2/calendar.event.e000001.start/0"
	start.DateKind, start.DateValue = "started", "2026-03-09"
	start.AxisKey = "2026-03-09T00:00:00.000000000"
	start.EventID = document.DocumentEventID(s.VaultID(), node.CurrentVersionID, start.SourceKey, start.DateKind, start.DateValue, start.Precision, start.TimezoneKind, start.EvidenceSHA256)
	end := start
	end.SourceKey = "metadata/c2/calendar.event.e000001.end/1"
	end.DateKind, end.DateValue = "ended", "2026-03-11"
	end.AxisKey = "2026-03-11T00:00:00.000000000"
	end.EventID = document.DocumentEventID(s.VaultID(), node.CurrentVersionID, end.SourceKey, end.DateKind, end.DateValue, end.Precision, end.TimezoneKind, end.EvidenceSHA256)
	record.Events = []document.DocumentEventV1{start, end}
	record.Primaries = nil
	for _, disclosure := range []string{"safe", "full"} {
		primary, ok := document.SelectPrimaryEvent(record.Events, record.DocumentKind, "vault", disclosure)
		require.True(t, ok)
		record.Primaries = append(record.Primaries, primary)
	}
	_, err = s.PublishDocumentEvents(ctx, target, DocumentEventsDeriverFingerprint, requireDocumentEventInputsSHA256(t, s, target), mustMarshalDocumentEvents(t, record))
	require.NoError(t, err)
	// Both days overlap the event, but their intersection is empty.
	for _, text := range []string{
		"date:2026-03-09 date:2026-03-10",
		"date:2026-03-09..2026-03-10 date:2026-03-11",
	} {
		compiled := compileFixtureQuery(t, s, text, query.Filters{})
		require.Empty(t, compiledFixtureIDs(t, s.db, compiled, ""))
	}
	value, err := query.Parse([]byte(`{"syntax":"advanced","text":"date:2026-03-09..2026-03-10","filters":{"document_date":{"from":"2026-03-10","to":"2026-03-11"}}}`))
	require.NoError(t, err)
	intersection, err := compileQuery(ctx, value, queryResolver{q: s.db, postgres: s.postgresSchema != ""})
	require.NoError(t, err)
	require.Equal(t, []int64{node.ID}, compiledFixtureIDs(t, s.db, intersection, ""))
	compiled := compileFixtureQuery(t, s, "date:2026-03-10 date_precision:day", query.Filters{})
	require.Equal(t, []int64{node.ID}, compiledFixtureIDs(t, s.db, compiled, ""))
	compiled = compileFixtureQuery(t, s, "date_kind:ended date:2026-03-10", query.Filters{})
	require.Empty(t, compiledFixtureIDs(t, s.db, compiled, ""))
	compiled = compileFixtureQuery(t, s, "date_kind:ended date:2026-03-11", query.Filters{})
	require.Equal(t, []int64{node.ID}, compiledFixtureIDs(t, s.db, compiled, ""))
}

func TestDocumentDateSortKeepsPendingFileLast(t *testing.T) {
	t.Parallel()
	checkDocumentDateSortKeepsPendingFileLast(t, newTestStore)
}

func checkDocumentDateSortKeepsPendingFileLast(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	indexed, err := s.CreateFile(ctx, s.RootID(), "indexed.txt", fakeHash("f1"), 1, "text/plain")
	require.NoError(t, err)
	driveDocumentEventWorker(t, s)
	pending, err := s.CreateFile(ctx, s.RootID(), "pending.txt", fakeHash("f2"), 1, "text/plain")
	require.NoError(t, err)
	service := NewQuerySnapshotService(s)
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	for _, direction := range []string{"asc", "desc"} {
		value := snapshotTestQuery(t, `{"sort":{"field":"document_date","direction":"`+direction+`"}}`)
		page, err := service.Create(ctx, "owner", SnapshotRequest{Query: value})
		require.NoError(t, err)
		require.Len(t, page.Rows, 2)
		require.Equal(t, indexed.ID, page.Rows[0].NodeID)
		require.Equal(t, pending.ID, page.Rows[1].NodeID)
	}
}
func TestDocumentDateScopeMatchesOneVisibleClaim(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	node, err := s.CreateFile(ctx, s.RootID(), "fixture.txt", fakeHash("a1"), 10, "text/plain")
	require.NoError(t, err)
	target := requireDocumentEventTarget(t, s, node.CurrentVersionID)
	record := documentEventRecord(t, s.VaultID(), node.CurrentVersionID, "d1")
	authored := record.Events[0]
	authored.SourceKey += "/authored"
	authored.DateKind = "authored"
	authored.DateValue = "2020-03-04"
	authored.AxisKey = "2020-03-04T00:00:00.000000000"
	authored.EventID = document.DocumentEventID(s.VaultID(), node.CurrentVersionID, authored.SourceKey, authored.DateKind, authored.DateValue, authored.Precision, authored.TimezoneKind, authored.EvidenceSHA256)
	record.Events = append(record.Events, authored)
	coarse := authored
	coarse.SourceKey += "/month"
	coarse.DateKind, coarse.DateValue, coarse.Precision = "modified", "2020-03", "month"
	coarse.AxisKey = "2020-03-01T00:00:00.000000000"
	coarse.EventID = document.DocumentEventID(s.VaultID(), node.CurrentVersionID, coarse.SourceKey, coarse.DateKind, coarse.DateValue, coarse.Precision, coarse.TimezoneKind, coarse.EvidenceSHA256)
	record.Events = append(record.Events, coarse)
	record.Primaries = nil
	for _, disclosure := range []string{"safe", "full"} {
		primary, ok := document.SelectPrimaryEvent(record.Events, record.DocumentKind, "vault", disclosure)
		require.True(t, ok)
		record.Primaries = append(record.Primaries, primary)
	}
	_, err = s.PublishDocumentEvents(ctx, target, DocumentEventsDeriverFingerprint, requireDocumentEventInputsSHA256(t, s, target), mustMarshalDocumentEvents(t, record))
	require.NoError(t, err)
	compiled := compileFixtureQuery(t, s, "date_kind:authored date:2019-03-04", query.Filters{})
	require.Empty(t, compiledFixtureIDs(t, s.db, compiled, ""))
	compiled = compileFixtureQuery(t, s, "date_kind:authored date:2020-03-04 date_precision:day", query.Filters{})
	require.Equal(t, []int64{node.ID}, compiledFixtureIDs(t, s.db, compiled, ""))
	compiled = compileFixtureQuery(t, s, "date_kind:authored date:2020-03-04 date_precision:coarse", query.Filters{})
	require.Empty(t, compiledFixtureIDs(t, s.db, compiled, ""))
	// All kinds in the AND scope are alternatives, whether selected in the
	// structured filter or written in the expression. A range still has to
	// match one visible claim of a selected kind.
	filter := query.Filters{DocumentDate: &query.DocumentDateFilter{
		From: "2020-03-04", To: "2020-03-04", Kinds: []string{"created"},
	}}
	compiled = compileFixtureQuery(t, s, "date:2020-03-04", filter)
	require.Empty(t, compiledFixtureIDs(t, s.db, compiled, ""))
	for _, text := range []string{
		"date_kind:authored date:2020-03-04",
		"date_kind:created date_kind:authored date:2020-03-04",
		"date_kind:authored date_kind:authored date:2020-03-04",
	} {
		compiled = compileFixtureQuery(t, s, text, filter)
		require.Equal(t, []int64{node.ID}, compiledFixtureIDs(t, s.db, compiled, ""))
	}
	filter.DocumentDate.Kinds = []string{"created", "authored"}
	compiled = compileFixtureQuery(t, s, "date:2020-03-04", filter)
	require.Equal(t, []int64{node.ID}, compiledFixtureIDs(t, s.db, compiled, ""))
	compiled = compileFixtureQuery(t, s, "date_kind:modified date:2020-03-04 date:2020-03-05", query.Filters{})
	require.Empty(t, compiledFixtureIDs(t, s.db, compiled, ""))
	compiled = compileFixtureQuery(t, s, "date_kind:modified date:2020-03-04..2020-03-07 date:2020-03-05", query.Filters{})
	require.Equal(t, []int64{node.ID}, compiledFixtureIDs(t, s.db, compiled, ""))
}
