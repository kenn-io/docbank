package photostore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
)

const PersonAssertionRoleDepicted = "depicted"

const PersonAssertionActionAssert = "assert"

const PersonAssertionActionWithdrawn = "withdrawn"

const PersonCandidateStateOpen = "open"

const PersonCandidateStateRejected = "rejected"

const PersonCandidateReasonFaceMatch = "face_match"

const MaxOpenPersonCandidates = 10000

const maxPersonCandidateEvidence = 16384

const MaxPersonAssertionNoteBytes = 1000

type PersonMatchCandidate struct {
	CandidateID, ActorKey, DisplayName, SuggestedPersonID, Reason string
	Evidence                                                      []byte
	EvidenceSHA256                                                string
	Revision                                                      int64
	OccurrenceCount                                               int64
	State, DecidedPersonID, CreatedAt, DecidedAt                  string
}

type PersonDocumentAssertion struct {
	PhotoMark                                                               bool `json:"PhotoMark,omitzero"`
	AssertionID, ContentVersionID, PersonID, Role, Action, Note, RecordedAt string
	Revision                                                                int64
}

type PersonCandidateOccurrence struct {
	ContentVersionID string `json:"content_version_id"`
	Role             string `json:"role"`
	EvidenceKind     string `json:"evidence_kind"`
	EvidenceID       string `json:"evidence_id"`
}

func normalizedCandidateOccurrences(values []PersonCandidateOccurrence) []PersonCandidateOccurrence {
	values = slices.Clone(values)
	key := func(value PersonCandidateOccurrence) string {
		return strings.Join([]string{value.ContentVersionID, value.Role, value.EvidenceKind, value.EvidenceID}, "\x00")
	}
	slices.SortFunc(values, func(left, right PersonCandidateOccurrence) int {
		return strings.Compare(key(left), key(right))
	})
	return slices.Compact(values)
}

func NormalizePersonCandidate(candidate PersonMatchCandidate) (PersonMatchCandidate, error) {
	invalid := func(detail string) (PersonMatchCandidate, error) {
		return PersonMatchCandidate{}, fmt.Errorf("%w: %s", ErrInvalidPerson, detail)
	}
	if candidate.CandidateID != "" && corestore.ValidateUUIDv4(candidate.CandidateID) != nil {
		return invalid("candidate id")
	}
	if !document.ValidPersonCandidateActorKey(candidate.ActorKey) || !document.ValidPersonIdentityText(candidate.ActorKey) ||
		!ValidPersonName(candidate.DisplayName) ||
		!slices.Contains([]string{"name_only", "identifier_conflict", "external_uid_conflict", "transfer_unresolved", PersonCandidateReasonFaceMatch}, candidate.Reason) ||
		(candidate.State != "" && candidate.State != PersonCandidateStateOpen) {
		return invalid("candidate fields")
	}
	if candidate.SuggestedPersonID != "" && corestore.ValidateUUIDv4(candidate.SuggestedPersonID) != nil {
		return invalid("suggested person id")
	}
	if len(candidate.Evidence) == 0 || len(candidate.Evidence) > maxPersonCandidateEvidence {
		return invalid("candidate evidence size")
	}
	var occurrences []PersonCandidateOccurrence
	if err := json.Unmarshal(candidate.Evidence, &occurrences, json.RejectUnknownMembers(true)); err != nil {
		return invalid("candidate evidence JSON")
	}
	occurrences = normalizedCandidateOccurrences(occurrences)
	if len(occurrences) == 0 {
		return invalid("candidate evidence is empty")
	}
	for _, occurrence := range occurrences {
		if (occurrence.Role == PersonAssertionRoleDepicted) != (candidate.Reason == PersonCandidateReasonFaceMatch) || candidate.Reason == PersonCandidateReasonFaceMatch && (occurrence.EvidenceKind != "face" || corestore.ValidateUUIDv4(occurrence.EvidenceID) != nil) || candidate.Reason != PersonCandidateReasonFaceMatch && occurrence.EvidenceKind == "face" {
			return invalid("depicted occurrence")
		}
		if corestore.ValidateUUIDv4(occurrence.ContentVersionID) != nil ||
			!document.ValidPersonRole(occurrence.Role) ||
			!slices.Contains(document.PersonEvidenceKinds(), document.PersonEvidenceKind(occurrence.EvidenceKind)) ||
			occurrence.EvidenceID == "" || len(occurrence.EvidenceID) > document.MaxPersonEvidenceIDBytes || !document.ValidPersonIdentityText(occurrence.EvidenceID) {
			return invalid("candidate occurrence")
		}
	}
	if candidate.Reason == PersonCandidateReasonFaceMatch && (!strings.HasPrefix(candidate.ActorKey, "face:") || !slices.ContainsFunc(occurrences, func(o PersonCandidateOccurrence) bool { return "face:"+o.EvidenceID == candidate.ActorKey })) {
		return invalid("face candidate actor")
	}
	if candidate.Reason == PersonCandidateReasonFaceMatch {
		candidate.ActorKey = "face:" + occurrences[0].EvidenceID
	}
	raw, err := canonical.Marshal(occurrences)
	if err != nil {
		return PersonMatchCandidate{}, err
	}
	if len(raw) > maxPersonCandidateEvidence {
		return invalid("canonical candidate evidence size")
	}
	digest := sha256.Sum256(raw)
	wantDigest := hex.EncodeToString(digest[:])
	if candidate.EvidenceSHA256 != "" && candidate.EvidenceSHA256 != wantDigest {
		return invalid("candidate evidence digest")
	}
	candidate.Evidence = raw
	candidate.EvidenceSHA256 = wantDigest
	candidate.OccurrenceCount = int64(len(occurrences))
	candidate.Revision = 1
	candidate.State = PersonCandidateStateOpen
	candidate.DecidedPersonID = ""
	candidate.DecidedAt = ""
	return candidate, nil
}

func (s *Photos) RetainPersonCandidate(ctx context.Context, tx *sql.Tx, candidate PersonMatchCandidate, terminal bool) (PersonMatchCandidate, bool, error) {
	if tx == nil {
		return PersonMatchCandidate{}, false, fmt.Errorf("%w: nil candidate transaction", ErrInvalidPerson)
	}
	candidate, err := NormalizePersonCandidate(candidate)
	if err != nil {
		return PersonMatchCandidate{}, false, err
	}
	if candidate.SuggestedPersonID != "" {
		if terminal {
			var exists bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM persons WHERE person_id=$1)`, candidate.SuggestedPersonID).Scan(&exists); err != nil {
				return PersonMatchCandidate{}, false, err
			}
			if !exists {
				return PersonMatchCandidate{}, false, corestore.ErrNotFound
			}
		} else {
			resolved, err := ResolveActiveCandidatePersonTx(ctx, tx, candidate.SuggestedPersonID)
			if err != nil {
				return PersonMatchCandidate{}, false, err
			}
			candidate.SuggestedPersonID = resolved
		}
	}

	existing, err := PersonCandidateByIdentityTx(ctx, tx, candidate)
	if err == nil {
		return existing, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return PersonMatchCandidate{}, false, err
	}
	var openCount int64
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM person_match_candidates WHERE state='open'`).Scan(&openCount); err != nil {
		return PersonMatchCandidate{}, false, err
	}
	if !terminal && openCount >= s.OpenPersonCandidateLimit() {
		return PersonMatchCandidate{}, false, nil
	}
	if candidate.CandidateID == "" {
		candidate.CandidateID, err = corestore.NewUUIDv4()
		if err != nil {
			return PersonMatchCandidate{}, false, err
		}
	}
	candidate.CreatedAt = corestore.NowRFC3339()
	conflict := `(actor_key,reason,evidence_sha256) WHERE suggested_person_id IS NULL`
	if candidate.SuggestedPersonID != "" {
		conflict = `(actor_key,suggested_person_id,reason,evidence_sha256) WHERE suggested_person_id IS NOT NULL`
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO person_match_candidates(
		candidate_id,actor_key,display_name,suggested_person_id,reason,evidence_json,evidence_sha256,
		occurrence_count,revision,state,decided_person_id,created_at,decided_at
	) VALUES($1,$2,$3,$4,$5,$6,$7,$8,1,'open',NULL,$9,NULL) ON CONFLICT `+conflict+` DO NOTHING`,
		candidate.CandidateID, candidate.ActorKey, corestore.StoredString(s.PostgresSchema != "", candidate.DisplayName),
		NullableString(candidate.SuggestedPersonID), candidate.Reason, candidate.Evidence,
		candidate.EvidenceSHA256, candidate.OccurrenceCount, candidate.CreatedAt)
	if err != nil {
		return PersonMatchCandidate{}, false, err
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return PersonMatchCandidate{}, false, err
	}
	if inserted == 0 {
		existing, err := PersonCandidateByIdentityTx(ctx, tx, candidate)
		return existing, err == nil, err
	}
	if s.PostgresSchema != "" && candidate.Reason == PersonCandidateReasonFaceMatch {
		// SQLite owns this projection through its released insert trigger.
		_, err := tx.ExecContext(ctx, `INSERT INTO person_candidate_faces(candidate_id,face_id,content_version_id)
			SELECT $1,e.value->>'evidence_id',e.value->>'content_version_id'
			FROM jsonb_array_elements(CAST($2 AS jsonb)) e(value)
			WHERE e.value->>'evidence_kind'='face' ON CONFLICT DO NOTHING`, candidate.CandidateID, string(candidate.Evidence))
		if err != nil {
			return PersonMatchCandidate{}, false, fmt.Errorf("recording candidate face membership: %w", err)
		}
	}
	return candidate, true, nil
}

func (s *Photos) OpenPersonCandidateLimit() int64 {
	if s.MaxOpenPersonCandidates > 0 {
		return int64(s.MaxOpenPersonCandidates)
	}
	return MaxOpenPersonCandidates
}

func (s *Photos) CountOpenPersonCandidates(ctx context.Context, q corestore.MetadataQuerier) (int64, bool, error) {
	var count int64
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM person_match_candidates WHERE state='open'`).Scan(&count); err != nil {
		return 0, false, err
	}
	return count, count >= s.OpenPersonCandidateLimit(), nil
}

// InvalidateFaceDecisionPeopleTx marks stale the photo versions a face decision covers, and the
// documents that found the review queue full, since closing a suggestion frees a place in it.
func InvalidateFaceDecisionPeopleTx(ctx context.Context, tx *sql.Tx, versionIDs ...string) error {
	waiting, err := processingstore.StringColumnTx(ctx, tx, "documents waiting for review queue space",
		`SELECT content_version_id FROM document_people_heads WHERE candidate_overflow>0`)
	if err != nil {
		return err
	}
	return corestore.InvalidateDocumentPeopleForVersionsTx(ctx, tx, append(waiting, versionIDs...))
}

func ValidatePersonAssertion(assertion PersonDocumentAssertion) error {
	if assertion.PhotoMark && (assertion.Role != PersonAssertionRoleDepicted || assertion.Action != PersonAssertionActionAssert) {
		return ErrInvalidPerson
	}
	if assertion.AssertionID != "" && corestore.ValidateUUIDv4(assertion.AssertionID) != nil {
		return ErrInvalidPerson
	}
	if corestore.ValidateUUIDv4(assertion.ContentVersionID) != nil || corestore.ValidateUUIDv4(assertion.PersonID) != nil || assertion.Revision < 1 ||
		!document.ValidPersonRole(assertion.Role) ||
		(!slices.Contains([]string{PersonAssertionActionAssert, "suppress"}, assertion.Action) && (assertion.Role != PersonAssertionRoleDepicted || assertion.Action != PersonAssertionActionWithdrawn)) ||
		len(assertion.Note) > MaxPersonAssertionNoteBytes || !utf8.ValidString(assertion.Note) {
		return ErrInvalidPerson
	}
	return nil
}

func ResolveActiveCandidatePersonTx(ctx context.Context, tx *sql.Tx, personID string) (string, error) {
	resolved, err := ResolvePersonIDTx(ctx, tx, personID)
	if err != nil {
		return "", err
	}
	var state string
	if err := tx.QueryRowContext(ctx, `SELECT state FROM persons WHERE person_id=$1`, resolved).Scan(&state); err != nil {
		return "", err
	}
	if state == PersonStateRetired {
		return "", ErrPersonRetired
	}
	return resolved, nil
}

func DecodeStoredCandidateEvidence(raw []byte) ([]PersonCandidateOccurrence, error) {
	var occurrences []PersonCandidateOccurrence
	if err := json.Unmarshal(raw, &occurrences, json.RejectUnknownMembers(true)); err != nil {
		return nil, fmt.Errorf("decoding candidate evidence: %w", err)
	}
	if len(occurrences) == 0 {
		return nil, errors.New("decoding candidate evidence: empty occurrence set")
	}
	return occurrences, nil
}

func PersonCandidateByIdentityTx(ctx context.Context, tx *sql.Tx, candidate PersonMatchCandidate) (PersonMatchCandidate, error) {
	query := `SELECT candidate_id,actor_key,display_name,COALESCE(suggested_person_id,''),reason,
		evidence_json,evidence_sha256,revision,occurrence_count,state,COALESCE(decided_person_id,''),
		created_at,COALESCE(decided_at,'') FROM person_match_candidates
		WHERE actor_key=$1 AND suggested_person_id IS NULL AND reason=$2 AND evidence_sha256=$3`
	args := []any{candidate.ActorKey, candidate.Reason, candidate.EvidenceSHA256}
	if candidate.SuggestedPersonID != "" {
		query = `SELECT candidate_id,actor_key,display_name,COALESCE(suggested_person_id,''),reason,
			evidence_json,evidence_sha256,revision,occurrence_count,state,COALESCE(decided_person_id,''),
			created_at,COALESCE(decided_at,'') FROM person_match_candidates
			WHERE actor_key=$1 AND suggested_person_id=$2 AND reason=$3 AND evidence_sha256=$4`
		args = []any{candidate.ActorKey, candidate.SuggestedPersonID, candidate.Reason, candidate.EvidenceSHA256}
	}
	return ScanPersonCandidate(tx.QueryRowContext(ctx, query, args...))
}

func PersonCandidateByIDTx(ctx context.Context, tx *sql.Tx, candidateID string) (PersonMatchCandidate, error) {
	candidate, err := ScanPersonCandidate(tx.QueryRowContext(ctx, `SELECT candidate_id,actor_key,display_name,
		COALESCE(suggested_person_id,''),reason,evidence_json,evidence_sha256,revision,occurrence_count,
		state,COALESCE(decided_person_id,''),created_at,COALESCE(decided_at,'')
		FROM person_match_candidates WHERE candidate_id=$1`, candidateID))
	if errors.Is(err, sql.ErrNoRows) {
		return PersonMatchCandidate{}, corestore.ErrNotFound
	}
	return candidate, err
}

func ScanPersonCandidate(row corestore.Scanner) (PersonMatchCandidate, error) {
	var candidate PersonMatchCandidate
	err := row.Scan(&candidate.CandidateID, &candidate.ActorKey, &candidate.DisplayName, &candidate.SuggestedPersonID,
		&candidate.Reason, &candidate.Evidence, &candidate.EvidenceSHA256, &candidate.Revision,
		&candidate.OccurrenceCount, &candidate.State, &candidate.DecidedPersonID, &candidate.CreatedAt, &candidate.DecidedAt)
	return candidate, err
}

func PersonAssertionByIdentityTx(ctx context.Context, tx *sql.Tx, versionID, personID, role string) (PersonDocumentAssertion, error) {
	return ScanMarkedPersonAssertion(tx.QueryRowContext(ctx, `SELECT assertion_id,content_version_id,person_id,role,action,note,recorded_at,revision,photo_mark FROM person_document_assertions WHERE content_version_id=$1 AND person_id=$2 AND role=$3`, versionID, personID, role))
}

func PersonAssertionByIDTx(ctx context.Context, tx *sql.Tx, assertionID string) (PersonDocumentAssertion, error) {
	return ScanMarkedPersonAssertion(tx.QueryRowContext(ctx, `SELECT assertion_id,content_version_id,person_id,role,action,note,recorded_at,revision,photo_mark FROM person_document_assertions WHERE assertion_id=$1`, assertionID))
}

func ScanMarkedPersonAssertion(row corestore.Scanner) (PersonDocumentAssertion, error) {
	var assertion PersonDocumentAssertion
	err := row.Scan(&assertion.AssertionID, &assertion.ContentVersionID, &assertion.PersonID, &assertion.Role,
		&assertion.Action, &assertion.Note, &assertion.RecordedAt, &assertion.Revision, &assertion.PhotoMark)
	return assertion, err
}

func EnsurePersonAssertionTx(ctx context.Context, tx *sql.Tx, versionID, personID, role string) (PersonDocumentAssertion, bool, error) {
	existing, err := PersonAssertionByIdentityTx(ctx, tx, versionID, personID, role)
	if err == nil {
		if existing.Action == PersonAssertionActionWithdrawn {
			if err := RequirePhotoAssertionCapacity(ctx, tx, versionID, role, existing.AssertionID); err != nil {
				return PersonDocumentAssertion{}, false, err
			}
			if _, err = tx.ExecContext(ctx, `UPDATE person_document_assertions SET action='assert',revision=revision+1 WHERE assertion_id=$1`, existing.AssertionID); err != nil {
				return PersonDocumentAssertion{}, false, err
			}
			if _, err = tx.ExecContext(ctx, `UPDATE photo_faces SET revision=revision+1 WHERE assertion_id=$1`, existing.AssertionID); err != nil {
				return PersonDocumentAssertion{}, false, err
			}
			existing.Action = PersonAssertionActionAssert
			existing.Revision++
			return existing, true, nil
		} else if existing.Action != PersonAssertionActionAssert {
			return PersonDocumentAssertion{}, false, ErrPersonIdentityConflict
		}
		return existing, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return PersonDocumentAssertion{}, false, err
	}
	if err := RequirePhotoAssertionCapacity(ctx, tx, versionID, role, ""); err != nil {
		return PersonDocumentAssertion{}, false, err
	}
	id, err := corestore.NewUUIDv4()
	if err != nil {
		return PersonDocumentAssertion{}, false, err
	}
	assertion := PersonDocumentAssertion{AssertionID: id, ContentVersionID: versionID, PersonID: personID, Role: role, Action: PersonAssertionActionAssert, Revision: 1, RecordedAt: corestore.NowRFC3339()}
	_, err = tx.ExecContext(ctx, `INSERT INTO person_document_assertions(assertion_id,content_version_id,person_id,role,action,note,recorded_at,revision) VALUES($1,$2,$3,$4,'assert','',$5,1)`, id, versionID, personID, role, assertion.RecordedAt)
	return assertion, true, err
}

func (s *Photos) PersonCandidateVisibility(ctx context.Context, q corestore.MetadataQuerier) (string, error) {
	if _, err := s.HiddenSession(ctx, q); err == nil {
		return "1=1", nil
	} else if !errors.Is(err, ErrHiddenLocked) {
		return "", err
	}
	return personCandidateVisibleSQL, nil
}

var personCandidateVisibleSQL = `NOT EXISTS(SELECT 1 FROM person_candidate_faces e WHERE e.candidate_id=person_match_candidates.candidate_id AND NOT (` + PersonVersionVisibleSQL("e.content_version_id") + `))`
