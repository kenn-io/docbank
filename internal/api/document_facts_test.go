package api

import (
	"encoding/json/v2"
	"maps"
	"reflect"
	"slices"
	"testing"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
)

func TestWhenFieldTable(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		claim document.DocumentEventV1
		want  string
	}{
		{"offset", document.DocumentEventV1{DateKind: "sent", Precision: "minute", DateValue: "2026-03-10T09:12", TimezoneKind: "offset", ZoneText: "-04:00", UTCKey: "2026-03-10T13:12:00.000000000Z", OffsetSeconds: new(-14400)}, `{"state":"exact","precision":"minute","at":"2026-03-10T13:12:00Z","local":"2026-03-10T09:12:00","zone_state":"offset","source_zone":"-04:00","source_offset_seconds":-14400}`},
		{"producer UTC", document.DocumentEventV1{Precision: "second", DateValue: "2026-03-10T23:50:00", TimezoneKind: "utc", ZoneText: "Z", UTCKey: "2026-03-10T23:50:00.000000000Z"}, `{"state":"exact","precision":"second","at":"2026-03-10T23:50:00Z","local":"2026-03-10T23:50:00","zone_state":"utc","source_zone":"Z","source_offset_seconds":0}`},
		{"omitted", document.DocumentEventV1{Precision: "minute", DateValue: "2026-03-10T09:12", TimezoneKind: "omitted", ZoneText: "-0000"}, `{"state":"floating","precision":"minute","local":"2026-03-10T09:12:00","zone_state":"omitted"}`},
		{"named zone", document.DocumentEventV1{Precision: "second", DateValue: "2026-03-10T09:12:00", TimezoneKind: "named", ZoneText: "America/New_York"}, `{"state":"floating","precision":"second","local":"2026-03-10T09:12:00","zone_state":"named","source_zone":"America/New_York"}`},
		{"hour", document.DocumentEventV1{Precision: "hour", DateValue: "2026-03-10T09", TimezoneKind: "omitted"}, `{"state":"floating","precision":"hour","local":"2026-03-10T09:00:00","zone_state":"omitted"}`},
		{"missing named zone", document.DocumentEventV1{Precision: "second", DateValue: "2026-03-10T09:12:00", TimezoneKind: "named"}, `{"state":"floating","precision":"second","local":"2026-03-10T09:12:00","zone_state":"omitted"}`},
		{"date", document.DocumentEventV1{Precision: "date", DateValue: "2026-03-10"}, `{"state":"date","precision":"date","date":"2026-03-10"}`},
		{"month", document.DocumentEventV1{DateKind: "imported", Precision: "month", DateValue: "2026-03"}, `{"state":"coarse","precision":"month","period":"2026-03"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw, err := json.Marshal(whenFromClaim(tc.claim))
			if err != nil {
				t.Fatal(err)
			}
			var got, want map[string]any
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(tc.want), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("got %s; want %s", raw, tc.want)
			}
		})
	}
}

func TestVersionDatesProjectionUsesSelectedDisclosure(t *testing.T) {
	t.Parallel()
	sent := document.DocumentEventV1{EventID: "sent", DateKind: "sent", Precision: "date", DateValue: "2026-03-10", Actors: []document.DocumentEventActorV1{{Role: "sender"}, {Role: "blind_copy", Sensitive: true}}}
	created := document.DocumentEventV1{EventID: "created", DateKind: "created", Precision: "date", DateValue: "2026-03-09"}
	f := peoplestore.DocumentDateFacts{Version: corestore.ContentVersion{ID: "version", NodeID: 1}, State: "published", View: peoplestore.DocumentEventView{Events: document.DocumentEventsV1{DocumentKind: "email", Events: []document.DocumentEventV1{sent, created}, Primaries: []document.DocumentEventPrimaryV1{{EventID: "created", ScopeClass: "vault", Disclosure: "safe"}, {EventID: "sent", ScopeClass: "vault", Disclosure: "full"}}}}}
	safe := versionDatesAPI(f, "safe")
	if len(safe.Claims) != 1 || safe.Claims[0].EventID != "created" || !safe.Claims[0].Primary {
		t.Fatalf("safe = %+v", safe)
	}
	full := versionDatesAPI(f, "full")
	if len(full.Claims) != 2 || !full.Claims[0].Primary {
		t.Fatalf("full = %+v", full)
	}
	if safe.Claims[0].When.PlacedBy == nil || safe.Claims[0].When.PlacedBy.EventID != "created" || safe.Claims[0].When.PlacedBy.Fallback || full.Claims[0].When.PlacedBy == nil || full.Claims[0].When.PlacedBy.EventID != "sent" || full.Claims[1].When.PlacedBy != nil {
		t.Fatalf("primary placement: safe=%+v full=%+v", safe.Claims, full.Claims)
	}
	event := document.DocumentEventV1{EventID: "fallback", DateKind: "imported", Precision: "date", DateValue: "2026-03-09"}
	facts := peoplestore.DocumentDateFacts{State: "published", View: peoplestore.DocumentEventView{Events: document.DocumentEventsV1{Events: []document.DocumentEventV1{event}, Primaries: []document.DocumentEventPrimaryV1{{EventID: "fallback", ScopeClass: "vault", Disclosure: "safe", RuleID: "primary-rule/v1"}}}}}
	placed := versionDatesAPI(facts, "safe").Claims[0].When.PlacedBy
	if placed == nil || !placed.Fallback || placed.Source != "imported" || placed.Rule != "primary-rule/v1" {
		t.Fatalf("fallback placement = %+v", placed)
	}
}

func TestVersionPeopleProjectionHidesUnsupportedPeople(t *testing.T) {
	t.Parallel()
	f := peoplestore.DocumentPeopleFacts{Version: corestore.ContentVersion{ID: "version", NodeID: 1}, State: "published", Persons: map[string]peoplestore.FactPerson{"visible": {Person: photostore.Person{PersonID: "visible", DisplayName: "Visible"}, Visible: true}, "hidden": {Person: photostore.Person{PersonID: "hidden", DisplayName: "Hidden", State: "provisional"}}}, Edges: []document.DocumentPersonEdgeV1{{PersonID: "visible", Role: "author"}, {PersonID: "hidden", Role: "author"}, {PersonID: "visible", Role: "blind_copy", Sensitive: true}}, Assertions: []photostore.PersonDocumentAssertion{{PersonID: "hidden", Role: "author"}}, Unresolved: []peoplestore.UnresolvedPersonOccurrence{{Role: "blind_copy", Label: "Blind", CandidateIDs: []string{"candidate"}}, {Role: "author", Label: "Recipient", EvidenceID: "source-a", CandidateIDs: []string{"candidate", "candidate-b"}}}}
	f.Persons["visible"] = peoplestore.FactPerson{Person: photostore.Person{PersonID: "visible", DisplayName: "Private Bcc", State: "provisional", Origin: "derived"}, Visible: true}
	f.Edges[0].RawLabel = "Public Author"
	// The store supplies already-filtered candidate occurrences for safe reads.
	safeFacts := f
	safeFacts.Persons = maps.Clone(f.Persons)
	safeFacts.Edges = slices.Clone(f.Edges[:2])
	safeFacts.Unresolved = f.Unresolved[1:]
	safe := versionPeopleAPI(safeFacts, true)
	if len(safe.Edges) != 1 || safe.Edges[0].PersonID != "visible" || len(safe.Assertions) != 0 || len(safe.Unresolved) != 1 || safe.Unresolved[0].Role != "author" || safe.Unresolved[0].RawLabel != "Recipient" {
		t.Fatalf("safe: %+v", safe)
	}
	if got := safe.Unresolved[0]; got.EvidenceID != "source-a" || !slices.Equal(got.CandidateIDs, []string{"candidate", "candidate-b"}) {
		t.Fatalf("unresolved evidence and matches: %+v", got)
	}
	// Only explicit assignments may use a provisional derived catalog name in safe reads.
	for _, tc := range []struct {
		name, evidence, basis, label, want string
	}{
		{"automatic", "source_metadata", "identifier_match", "Public Author", "Public Author"},
		{"automatic empty label", "source_metadata", "identifier_match", "", ""},
		{"operator assertion", "operator_assertion", "operator_assigned", "", "Private Bcc"},
		{"operator custodian", "custodian_assignment", "operator_assigned", "Assigned Label", "Private Bcc"},
		{"inferred custodian", "custodian_assignment", "package_column", "Package Label", "Package Label"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			edgeFacts := safeFacts
			edgeFacts.Edges = []document.DocumentPersonEdgeV1{{PersonID: "visible", EvidenceKind: tc.evidence, Basis: tc.basis, RawLabel: tc.label}}
			got := versionPeopleAPI(edgeFacts, true)
			if len(got.Edges) != 1 || got.Edges[0].DisplayName != tc.want || got.Edges[0].RawLabel != tc.label {
				t.Fatalf("safe edges = %+v; want name %q and label %q", got.Edges, tc.want, tc.label)
			}
		})
	}
	curatedFacts := safeFacts
	curatedFacts.Persons = maps.Clone(safeFacts.Persons)
	curatedFacts.Persons["visible"] = peoplestore.FactPerson{Person: photostore.Person{PersonID: "visible", DisplayName: "Confirmed Name", State: "curated", Origin: "derived"}, Visible: true}
	if got := versionPeopleAPI(curatedFacts, true).Edges[0].DisplayName; got != "Confirmed Name" {
		t.Fatalf("curated name = %q", got)
	}
	fullFacts := f
	fullFacts.Persons = maps.Clone(f.Persons)
	fullFacts.Persons["hidden"] = peoplestore.FactPerson{Person: photostore.Person{PersonID: "hidden", DisplayName: "Hidden"}, Visible: true}
	full := versionPeopleAPI(fullFacts, false)
	if len(full.Edges) != 3 || len(full.Assertions) != 1 || full.Assertions[0].DisplayName != "Hidden" || len(full.Unresolved) != 2 {
		t.Fatalf("full: %+v", full)
	}
	unknownFacts := peoplestore.DocumentPeopleFacts{Unresolved: []peoplestore.UnresolvedPersonOccurrence{{Role: "author", Label: "Unknown"}}}
	raw, err := json.Marshal(versionPeopleAPI(unknownFacts, true).Unresolved)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `[{"raw_label":"Unknown","role":"author","evidence_kind":"","evidence_id":""}]` {
		t.Fatalf("unresolved = %s", raw)
	}
}
