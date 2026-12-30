package api

import (
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
)

type Person struct {
	PersonID               string `json:"person_id" format:"uuid"`
	DisplayName            string `json:"display_name"`
	Origin                 string `json:"origin"`
	State                  string `json:"state"`
	Revision               int64  `json:"revision" minimum:"1"`
	CreatedAt              string `json:"created_at" format:"date-time"`
	UpdatedAt              string `json:"updated_at" format:"date-time"`
	ReachedThroughPersonID string `json:"reached_through_person_id,omitzero" format:"uuid"`
}

type PersonIdentity struct {
	IdentityID      string `json:"identity_id" format:"uuid"`
	Kind            string `json:"kind"`
	ValueDisplay    string `json:"value_display"`
	ValueNormalized string `json:"value_normalized"`
	ScopeKind       string `json:"scope_kind,omitzero"`
	ScopeValue      string `json:"scope_value,omitzero"`
	Normalization   string `json:"normalization"`
	Origin          string `json:"origin"`
	EvidenceKind    string `json:"evidence_kind"`
	EvidenceID      string `json:"evidence_id"`
	Confidence      string `json:"confidence"`
	RecordedAt      string `json:"recorded_at" format:"date-time"`
}

type PersonExternalIdentity struct {
	System              string `json:"system"`
	ArchiveID           string `json:"archive_id"`
	UID                 string `json:"uid"`
	UIDKind             string `json:"uid_kind"`
	UIDState            string `json:"uid_state"`
	LastSeenRevision    *int64 `json:"last_seen_revision,omitzero"`
	DisplayNameSnapshot string `json:"display_name_snapshot"`
	LinkedAt            string `json:"linked_at" format:"date-time"`
	UpdatedAt           string `json:"updated_at" format:"date-time"`
}

type PersonDetail struct {
	Person

	AssertionsNextCursor string                   `json:"assertions_next_cursor,omitzero" format:"uuid"`
	AssertionsTruncated  bool                     `json:"assertions_truncated"`
	KeyFaceID            string                   `json:"key_face_id,omitzero" format:"uuid"`
	Assertions           []PhotoPersonAssertion   `json:"assertions" maxItems:"1000"`
	Identities           []PersonIdentity         `json:"identities" maxItems:"200"`
	ExternalIdentities   []PersonExternalIdentity `json:"external_identities" maxItems:"64"`
}

type CreatePersonRequest struct {
	DisplayName string `json:"display_name" minLength:"1"`
}

type RenamePersonRequest struct {
	DisplayName string `json:"display_name" minLength:"1"`
}

type MergePersonRequest struct {
	AbsorbedPersonID string `json:"absorbed_person_id" format:"uuid"`
	AbsorbedRevision int64  `json:"absorbed_revision" minimum:"1"`
	OperationID      string `json:"operation_id" format:"uuid"`
}

type PersonExternalUID struct {
	System    string `json:"system"`
	ArchiveID string `json:"archive_id"`
	UID       string `json:"uid"`
}

type SplitPersonRequest struct {
	AssertionIDs       []string            `json:"assertion_ids,omitzero" maxItems:"1000"`
	OperationID        string              `json:"operation_id" format:"uuid"`
	DisplayName        string              `json:"display_name" minLength:"1"`
	IdentityIDs        []string            `json:"identity_ids,omitzero" maxItems:"200"`
	AssignmentIDs      []string            `json:"assignment_ids,omitzero"`
	ExternalIdentities []PersonExternalUID `json:"external_identities,omitzero" maxItems:"64"`
}

type PersonMergeMovedCounts struct {
	Assertions             int `json:"assertions"`
	DeduplicatedAssertions int `json:"deduplicated_assertions"`
	SupersededCandidates   int `json:"superseded_candidates"`
	Identities             int `json:"identities"`
	DeduplicatedIdentities int `json:"deduplicated_identities"`
	ExternalUIDs           int `json:"external_uids"`
	CustodianAssignments   int `json:"custodian_assignments"`
}

type PersonMergeReceipt struct {
	MergeID                string                 `json:"merge_id" format:"uuid"`
	OperationID            string                 `json:"operation_id" format:"uuid"`
	SurvivorPersonID       string                 `json:"survivor_person_id" format:"uuid"`
	AbsorbedPersonID       string                 `json:"absorbed_person_id" format:"uuid"`
	AbsorbedDisplayName    string                 `json:"absorbed_display_name"`
	SurvivorRevisionBefore int64                  `json:"survivor_revision_before" minimum:"1"`
	SurvivorRevisionAfter  int64                  `json:"survivor_revision_after" minimum:"1"`
	CreatedAt              string                 `json:"created_at" format:"date-time"`
	Moved                  PersonMergeMovedCounts `json:"moved"`
}

type PersonSplitReceipt struct {
	MovedAssertionIDs   []string `json:"moved_assertion_ids,omitzero" maxItems:"1000"`
	OperationID         string   `json:"operation_id" format:"uuid"`
	SourcePersonID      string   `json:"source_person_id" format:"uuid"`
	NewPersonID         string   `json:"new_person_id" format:"uuid"`
	SourceRevisionAfter int64    `json:"source_revision_after" minimum:"1"`
	MovedIdentityIDs    []string `json:"moved_identity_ids"`
	CreatedAt           string   `json:"created_at" format:"date-time"`
}

type personOutput struct {
	ETag string `header:"ETag"`
	Body Person
}

type personDetailOutput struct {
	ETag string `header:"ETag"`
	Body PersonDetail
}

type personMergeOutput struct {
	ETag string `header:"ETag"`
	Body PersonMergeReceipt
}

type personSplitOutput struct {
	ETag string `header:"ETag"`
	Body PersonSplitReceipt
}

func fromStorePerson(value photostore.Person, reachedThrough string) Person {
	return Person{PersonID: value.PersonID, DisplayName: value.DisplayName, Origin: value.Origin, State: value.State,
		Revision: value.Revision, CreatedAt: value.CreatedAt, UpdatedAt: value.UpdatedAt, ReachedThroughPersonID: reachedThrough}
}

func fromStorePersonIdentity(value peoplestore.PersonIdentity) PersonIdentity {
	return PersonIdentity{IdentityID: value.IdentityID, Kind: value.Kind, ValueDisplay: value.ValueDisplay,
		ValueNormalized: value.ValueNormalized, ScopeKind: value.ScopeKind, ScopeValue: value.ScopeValue,
		Normalization: value.Normalization, Origin: value.Origin, EvidenceKind: value.EvidenceKind,
		EvidenceID: value.EvidenceID, Confidence: value.Confidence, RecordedAt: value.RecordedAt}
}

func fromStorePersonExternalIdentity(value peoplestore.PersonExternalIdentity) PersonExternalIdentity {
	return PersonExternalIdentity{System: value.System, ArchiveID: value.ArchiveID, UID: value.UID, UIDKind: value.UIDKind,
		UIDState: value.UIDState, LastSeenRevision: value.LastSeenRevision, DisplayNameSnapshot: value.DisplayNameSnapshot,
		LinkedAt: value.LinkedAt, UpdatedAt: value.UpdatedAt}
}

func fromStorePersonDetail(value peoplestore.PersonDetail) PersonDetail {
	out := PersonDetail{AssertionsNextCursor: value.AssertionsNextCursor, AssertionsTruncated: value.AssertionsTruncated, KeyFaceID: value.KeyFaceID, Assertions: make([]PhotoPersonAssertion, 0, len(value.Assertions)), Person: fromStorePerson(value.Person, value.ReachedThrough), Identities: make([]PersonIdentity, 0, len(value.Identities)), ExternalIdentities: make([]PersonExternalIdentity, 0, len(value.External))}
	for _, a := range value.Assertions {
		out.Assertions = append(out.Assertions, photoAssertion(a))
	}
	for _, identity := range value.Identities {
		out.Identities = append(out.Identities, fromStorePersonIdentity(identity))
	}
	for _, identity := range value.External {
		out.ExternalIdentities = append(out.ExternalIdentities, fromStorePersonExternalIdentity(identity))
	}
	return out
}

func fromStorePersonMergeReceipt(value peoplestore.PersonMergeReceipt) PersonMergeReceipt {
	return PersonMergeReceipt{MergeID: value.MergeID, OperationID: value.OperationID, SurvivorPersonID: value.SurvivorPersonID,
		AbsorbedPersonID: value.AbsorbedPersonID, AbsorbedDisplayName: value.AbsorbedDisplayName,
		SurvivorRevisionBefore: value.SurvivorRevisionBefore, SurvivorRevisionAfter: value.SurvivorRevisionAfter,
		CreatedAt: value.CreatedAt, Moved: PersonMergeMovedCounts{Assertions: len(value.Moved.AssertionIDs),
			DeduplicatedAssertions: len(value.Moved.DeduplicatedAssertions), SupersededCandidates: len(value.Moved.SupersededCandidates),
			Identities: len(value.Moved.IdentityIDs), DeduplicatedIdentities: len(value.Moved.DeduplicatedIdentities),
			ExternalUIDs: len(value.Moved.ExternalUIDs), CustodianAssignments: len(value.Moved.AssignmentIDs)}}
}

func fromStorePersonSplitReceipt(value peoplestore.PersonSplitReceipt) PersonSplitReceipt {
	return PersonSplitReceipt{OperationID: value.OperationID, SourcePersonID: value.SourcePersonID, NewPersonID: value.NewPersonID, SourceRevisionAfter: value.SourceRevisionAfter,
		MovedAssertionIDs: append([]string(nil), value.MovedAssertionIDs...), MovedIdentityIDs: append([]string{}, value.MovedIdentityIDs...), CreatedAt: value.CreatedAt}
}

type PersonAssertionPage struct {
	HiddenCookie string
	Cursor       string
	Limit        int
}
