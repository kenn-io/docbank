package photostore

import (
	"bytes"
	"errors"
	"slices"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
)

const MetadataPersonCandidateType = "person_match_candidate"

type MetadataPersonMatchCandidate struct {
	Type              string  `json:"type"`
	CandidateID       string  `json:"candidate_id" db:"candidate_id"`
	ActorKey          string  `json:"actor_key" db:"actor_key"`
	DisplayName       string  `json:"display_name" db:"display_name,bytes"`
	SuggestedPersonID *string `json:"suggested_person_id" db:"suggested_person_id"`
	Reason            string  `json:"reason" db:"reason"`
	EvidenceJSON      []byte  `json:"evidence_json" db:"evidence_json"`
	EvidenceSHA256    string  `json:"evidence_sha256" db:"evidence_sha256"`
	OccurrenceCount   int64   `json:"occurrence_count" db:"occurrence_count"`
	Revision          int64   `json:"revision" db:"revision"`
	State             string  `json:"state" db:"state"`
	DecidedPersonID   *string `json:"decided_person_id" db:"decided_person_id"`
	CreatedAt         string  `json:"created_at" db:"created_at"`
	DecidedAt         *string `json:"decided_at" db:"decided_at"`
}

func ValidateMetadataPersonCandidate(r MetadataPersonMatchCandidate) error {
	if r.Type != MetadataPersonCandidateType || corestore.ValidateUUIDv4(r.CandidateID) != nil || r.Revision < 1 ||
		!document.ValidPersonCandidateActorKey(r.ActorKey) || !document.ValidPersonIdentityText(r.ActorKey) || !ValidPersonName(r.DisplayName) ||
		!slices.Contains([]string{PersonCandidateStateOpen, "linked", PersonCandidateStateRejected, "superseded"}, r.State) ||
		len(r.EvidenceJSON) == 0 || len(r.EvidenceJSON) > maxPersonCandidateEvidence || r.OccurrenceCount < 1 {
		return errors.New("invalid person candidate metadata")
	}
	if r.SuggestedPersonID != nil && corestore.ValidateUUIDv4(*r.SuggestedPersonID) != nil ||
		r.DecidedPersonID != nil && corestore.ValidateUUIDv4(*r.DecidedPersonID) != nil {
		return errors.New("invalid person candidate person reference")
	}
	normalized, err := NormalizePersonCandidate(PersonMatchCandidate{
		ActorKey: r.ActorKey, DisplayName: r.DisplayName, Reason: r.Reason,
		Evidence: r.EvidenceJSON, EvidenceSHA256: r.EvidenceSHA256,
	})
	if err != nil || normalized.OccurrenceCount != r.OccurrenceCount ||
		normalized.EvidenceSHA256 != r.EvidenceSHA256 || !bytes.Equal(normalized.Evidence, r.EvidenceJSON) {
		return errors.New("invalid person candidate evidence")
	}
	if r.State == PersonCandidateStateOpen && (r.DecidedPersonID != nil || r.DecidedAt != nil) ||
		r.State == "linked" && (r.DecidedPersonID == nil || r.DecidedAt == nil) ||
		r.State == PersonCandidateStateRejected && (r.DecidedPersonID != nil || r.DecidedAt == nil) ||
		r.State == "superseded" && (r.DecidedPersonID != nil || r.DecidedAt != nil) {
		return errors.New("invalid person candidate decision state")
	}
	if err := corestore.CheckMetadataTime("person candidate created_at", r.CreatedAt); err != nil {
		return err
	}
	if r.DecidedAt != nil {
		return corestore.CheckMetadataTime("person candidate decided_at", *r.DecidedAt)
	}
	return nil
}
