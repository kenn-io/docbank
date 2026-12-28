package report

import (
	"context"
	"strings"
	"testing"
)

func TestDateFieldsMapNativeAuthorityFromNamespace(t *testing.T) {
	root := NewBudget(1 << 20)
	defer func() { _ = root.Close() }()
	identity := Identity{NodeID: 1, VersionID: "v1", SHA256: strings.Repeat("a", 64)}
	fields := []RawDateField{
		{Document: identity, Namespace: "email", SourceField: "Date", Key: "email.sent", Raw: "Tue, 2 Jan 2024 03:04:05 -0700", Normalized: "2024-01-02T03:04:05-07:00", Precision: "second", GenerationID: "g1", GenerationSHA256: strings.Repeat("b", 64)},
		{Document: identity, Namespace: "pdf.info", SourceField: "CreationDate", Key: "created", Raw: "D:20240102", Normalized: "2024-01-02", Precision: "date", GenerationID: "g1", GenerationSHA256: strings.Repeat("b", 64)},
		{Document: identity, Namespace: "office.core", SourceField: "created", Key: "created", Raw: "2024-01-02", Normalized: "2024-01-02", Precision: "date", GenerationID: "g1", GenerationSHA256: strings.Repeat("b", 64)},
		{Document: identity, Namespace: "image.exif", SourceField: "DateTimeOriginal", Key: "created", Raw: "2024:01:02 03:04:05", Normalized: "2024-01-02T03:04:05", Precision: "second", GenerationID: "g1", GenerationSHA256: strings.Repeat("b", 64)},
		{Document: identity, Namespace: "custom", SourceField: "created", Key: "created", Raw: "2020-01-01", Normalized: "2020-01-01", Precision: "date", GenerationID: "g1", GenerationSHA256: strings.Repeat("b", 64)},
	}
	wantRoles := []string{"sent", "created", "created", "captured", "unclassified"}
	wantClasses := []string{"native", "native", "native", "native", "source_metadata"}
	for _, key := range []string{"document", "sent", "received", "created"} {
		fields = append(fields, RawDateField{Document: identity, Namespace: "loadfile", Key: "loadfile.date." + key, SourceField: "Custom column", Raw: "2024-01-02", Normalized: "2024-01-02", Precision: "date", GenerationID: "g1", GenerationSHA256: strings.Repeat("b", 64)})
		wantClasses = append(wantClasses, "source_metadata")
	}
	wantRoles = append(wantRoles, "document_date", "sent", "received", "created")
	got, err := AdaptDateFields(context.Background(), root, fields)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(fields) {
		t.Fatalf("candidate count=%d", len(got))
	}
	for i, candidate := range got {
		if candidate.Role != wantRoles[i] || candidate.SourceClass != wantClasses[i] || candidate.ID == "" || candidate.Raw != fields[i].Raw {
			t.Fatalf("candidate %d=%+v", i, candidate)
		}
	}
}

func TestDateFieldsKeepRejectedRawTimestamp(t *testing.T) {
	root := NewBudget(1 << 20)
	defer func() { _ = root.Close() }()
	got, err := AdaptDateFields(context.Background(), root, []RawDateField{{
		Document:  Identity{NodeID: 1, VersionID: "v1"},
		Namespace: "pdf.info", SourceField: "CreationDate", Key: "created",
		Raw: "D:20240230", Normalized: "2024-02-30", Precision: "date",
		GenerationID: "g1", GenerationSHA256: strings.Repeat("b", 64),
	}})
	if err != nil || len(got) != 1 || got[0].Rejection == "" || got[0].Raw != "D:20240230" {
		t.Fatalf("candidates=%+v err=%v", got, err)
	}
}

func TestDateFieldsRejectSensitiveUnfilteredEvidence(t *testing.T) {
	root := NewBudget(1 << 20)
	defer func() { _ = root.Close() }()
	_, err := AdaptDateFields(context.Background(), root, []RawDateField{{
		Namespace: "email", SourceField: "Date", Key: "email.sent", Raw: "private", Sensitive: true,
	}})
	if err == nil {
		t.Fatal("accepted date evidence that had not passed disclosure filtering")
	}
}

func TestDateFieldsNamedTimezone(t *testing.T) {
	root := NewBudget(1 << 20)
	defer func() { _ = root.Close() }()
	field := RawDateField{
		Document:  Identity{NodeID: 1, VersionID: "v1"},
		Namespace: "loadfile", SourceField: "DATESENT", Key: "loadfile.date.sent",
		Raw: "2024-03-05T23:30", Normalized: "2024-03-05T23:30", Precision: "minute", Timezone: "America/New_York",
		GenerationID: "g1", GenerationSHA256: strings.Repeat("b", 64),
	}
	got, err := AdaptDateFields(t.Context(), root, []RawDateField{field})
	if err != nil || len(got) != 1 || got[0].Rejection != "" {
		t.Fatalf("candidates=%+v err=%v", got, err)
	}
	for zone, want := range map[string]string{"America/New_Yrok": "invalid_calendar_date", "omitted": "invalid_calendar_date", "": "timezone_omitted"} {
		field.Timezone = zone
		got, err = AdaptDateFields(t.Context(), root, []RawDateField{field})
		if err != nil || len(got) != 1 || got[0].Rejection != want {
			t.Fatalf("zone=%q candidates=%+v err=%v", zone, got, err)
		}
	}
}

func TestDateFieldsRejectYearOnly(t *testing.T) {
	for value, want := range map[string]string{"2024": "year_only_date", "": "missing_date_value", "oops": "invalid_calendar_date"} {
		root := NewBudget(1 << 20)
		got, err := AdaptDateFields(t.Context(), root, []RawDateField{{
			Document:  Identity{NodeID: 1, VersionID: "v1"},
			Namespace: "media.id3", SourceField: "TYER", Key: "created",
			Raw: value, Normalized: value, Precision: "year",
			GenerationID: "g1", GenerationSHA256: strings.Repeat("b", 64),
		}})
		_ = root.Close()
		if err != nil || len(got) != 1 || got[0].Rejection != want || got[0].Raw != value {
			t.Errorf("value=%q candidates=%+v err=%v, want %q", value, got, err, want)
		}
	}
}

func TestCalendarFileIsDatedByOneEventStart(t *testing.T) {
	root := NewBudget(1 << 20)
	defer func() { _ = root.Close() }()
	identity := Identity{NodeID: 1, VersionID: "v1", SHA256: strings.Repeat("a", 64)}
	event := func(key, source, raw, normalized, zone string) RawDateField {
		return RawDateField{Document: identity, Namespace: "calendar", SourceField: source, Key: key,
			Raw: raw, Normalized: normalized, Timezone: zone,
			GenerationID: "g1", GenerationSHA256: strings.Repeat("b", 64)}
	}
	candidates, err := AdaptDateFields(t.Context(), root, []RawDateField{
		event("calendar.event.e000001.end", "DTEND", "20240611", "2024-06-11", "omitted"),
		event("calendar.event.e000001.start.raw", "DTSTART;TZID=Asia/Tokyo", "20240610T010000", "", ""),
		event("calendar.event.e000002.start", "DTSTART", "20240801T090000Z", "2024-08-01T09:00:00Z", "utc"),
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := SelectDate("calendar", candidates, nil, Request{Timezone: "UTC"})
	// 01:00 in Tokyo is still the previous day in UTC.
	if err != nil || got.Date != "2024-06-09" || got.CandidateID != candidates[1].ID {
		t.Fatalf("selection=%+v err=%v candidates=%+v", got, err, candidates)
	}
}
