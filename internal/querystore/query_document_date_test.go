package querystore_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/query"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkDocumentDateSearchPublishedEvent(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	node := storetest.MustFile(t, s, s.RootID(), "date-fixture.txt", storetest.FakeHash("a1"), 10, "text/plain")
	target := storetest.RequireDocumentEventTarget(t, s, node.CurrentVersionID)
	record := storetest.DocumentEventRecord(t, s.VaultID(), node.CurrentVersionID, "d1")
	event := &record.Events[0]
	event.DateValue, event.Precision, event.TimezoneKind = "2020-03-05T01:30:00", "second", "offset"
	event.RawValue, event.ZoneText, event.OffsetSeconds = "2020-03-05T01:30:00+02:00", "+02:00", new(7200)
	var err error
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
	_, err = s.PublishDocumentEvents(ctx, target, querystore.DocumentEventsDeriverFingerprint, storetest.RequireDocumentEventInputsSHA256(t, s, target), storetest.MustMarshalDocumentEvents(t, record))
	require.NoError(t, err)
	for _, tc := range []struct {
		text string
		want bool
	}{
		{"date:2020-03-04", true}, {"date:2020-03-05", false},
	} {
		compiled := storetest.CompileFixtureQuery(t, s, tc.text, query.Filters{})
		ids := storetest.CompiledFixtureIDs(t, s.DB, compiled, "")
		if tc.want {
			require.Equal(t, []int64{node.ID}, ids)
		} else {
			require.Empty(t, ids)
		}
	}
}
func checkDocumentDateAllDayEventMatchesSecondDay(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	node := storetest.MustFile(t, s, s.RootID(), "calendar.ics", storetest.FakeHash("c1"), 10, "text/calendar")
	target := storetest.RequireDocumentEventTarget(t, s, node.CurrentVersionID)
	record := storetest.DocumentEventRecord(t, s.VaultID(), node.CurrentVersionID, "c2")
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
	_, err := s.PublishDocumentEvents(ctx, target, querystore.DocumentEventsDeriverFingerprint, storetest.RequireDocumentEventInputsSHA256(t, s, target), storetest.MustMarshalDocumentEvents(t, record))
	require.NoError(t, err)
	// Both days overlap the event, but their intersection is empty.
	for _, text := range []string{
		"date:2026-03-09 date:2026-03-10",
		"date:2026-03-09..2026-03-10 date:2026-03-11",
	} {
		compiled := storetest.CompileFixtureQuery(t, s, text, query.Filters{})
		require.Empty(t, storetest.CompiledFixtureIDs(t, s.DB, compiled, ""))
	}
	value, err := query.Parse([]byte(`{"syntax":"advanced","text":"date:2026-03-09..2026-03-10","filters":{"document_date":{"from":"2026-03-10","to":"2026-03-11"}}}`))
	require.NoError(t, err)
	intersection, err := querystore.CompileQuery(ctx, value, querystore.QueryResolver{Q: s.DB, Postgres: s.PostgresSchema != ""})
	require.NoError(t, err)
	require.Equal(t, []int64{node.ID}, storetest.CompiledFixtureIDs(t, s.DB, intersection, ""))
	compiled := storetest.CompileFixtureQuery(t, s, "date:2026-03-10 date_precision:day", query.Filters{})
	require.Equal(t, []int64{node.ID}, storetest.CompiledFixtureIDs(t, s.DB, compiled, ""))
	compiled = storetest.CompileFixtureQuery(t, s, "date_kind:ended date:2026-03-10", query.Filters{})
	require.Empty(t, storetest.CompiledFixtureIDs(t, s.DB, compiled, ""))
	compiled = storetest.CompileFixtureQuery(t, s, "date_kind:ended date:2026-03-11", query.Filters{})
	require.Equal(t, []int64{node.ID}, storetest.CompiledFixtureIDs(t, s.DB, compiled, ""))
}

func checkDocumentDateSortKeepsPendingFileLast(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	indexed := storetest.MustFile(t, s, s.RootID(), "indexed.txt", storetest.FakeHash("f1"), 1, "text/plain")
	storetest.DriveDocumentEventWorker(t, s)
	pending := storetest.MustFile(t, s, s.RootID(), "pending.txt", storetest.FakeHash("f2"), 1, "text/plain")
	service := querystore.NewQuerySnapshotService(s.Query)
	t.Cleanup(func() { require.NoError(t, service.Close()) })
	for _, direction := range []string{"asc", "desc"} {
		value := storetest.SnapshotTestQuery(t, `{"sort":{"field":"document_date","direction":"`+direction+`"}}`)
		page, err := service.Create(ctx, "owner", querystore.SnapshotRequest{Query: value})
		require.NoError(t, err)
		require.Len(t, page.Rows, 2)
		require.Equal(t, indexed.ID, page.Rows[0].NodeID)
		require.Equal(t, pending.ID, page.Rows[1].NodeID)
	}
}
func TestDocumentDateScopeMatchesOneVisibleClaim(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	node := storetest.MustFile(t, s, s.RootID(), "fixture.txt", storetest.FakeHash("a1"), 10, "text/plain")
	target := storetest.RequireDocumentEventTarget(t, s, node.CurrentVersionID)
	record := storetest.DocumentEventRecord(t, s.VaultID(), node.CurrentVersionID, "d1")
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
	_, err := s.PublishDocumentEvents(ctx, target, querystore.DocumentEventsDeriverFingerprint, storetest.RequireDocumentEventInputsSHA256(t, s, target), storetest.MustMarshalDocumentEvents(t, record))
	require.NoError(t, err)
	compiled := storetest.CompileFixtureQuery(t, s, "date_kind:authored date:2019-03-04", query.Filters{})
	require.Empty(t, storetest.CompiledFixtureIDs(t, s.DB, compiled, ""))
	compiled = storetest.CompileFixtureQuery(t, s, "date_kind:authored date:2020-03-04 date_precision:day", query.Filters{})
	require.Equal(t, []int64{node.ID}, storetest.CompiledFixtureIDs(t, s.DB, compiled, ""))
	compiled = storetest.CompileFixtureQuery(t, s, "date_kind:authored date:2020-03-04 date_precision:coarse", query.Filters{})
	require.Empty(t, storetest.CompiledFixtureIDs(t, s.DB, compiled, ""))
	// All kinds in the AND scope are alternatives, whether selected in the
	// structured filter or written in the expression. A range still has to
	// match one visible claim of a selected kind.
	filter := query.Filters{DocumentDate: &query.DocumentDateFilter{
		From: "2020-03-04", To: "2020-03-04", Kinds: []string{"created"},
	}}
	compiled = storetest.CompileFixtureQuery(t, s, "date:2020-03-04", filter)
	require.Empty(t, storetest.CompiledFixtureIDs(t, s.DB, compiled, ""))
	for _, text := range []string{
		"date_kind:authored date:2020-03-04",
		"date_kind:created date_kind:authored date:2020-03-04",
		"date_kind:authored date_kind:authored date:2020-03-04",
	} {
		compiled = storetest.CompileFixtureQuery(t, s, text, filter)
		require.Equal(t, []int64{node.ID}, storetest.CompiledFixtureIDs(t, s.DB, compiled, ""))
	}
	filter.DocumentDate.Kinds = []string{"created", "authored"}
	compiled = storetest.CompileFixtureQuery(t, s, "date:2020-03-04", filter)
	require.Equal(t, []int64{node.ID}, storetest.CompiledFixtureIDs(t, s.DB, compiled, ""))
	compiled = storetest.CompileFixtureQuery(t, s, "date_kind:modified date:2020-03-04 date:2020-03-05", query.Filters{})
	require.Empty(t, storetest.CompiledFixtureIDs(t, s.DB, compiled, ""))
	compiled = storetest.CompileFixtureQuery(t, s, "date_kind:modified date:2020-03-04..2020-03-07 date:2020-03-05", query.Filters{})
	require.Equal(t, []int64{node.ID}, storetest.CompiledFixtureIDs(t, s.DB, compiled, ""))
}
