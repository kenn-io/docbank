package peoplestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
)

var ErrPersonCandidateDecided = errors.New("person candidate is no longer open")

type CandidateDecision struct {
	FaceIDs                       []string
	CandidateID, Action, PersonID string
	DisplayName                   string
	FaceOnly                      bool
	ExpectedRevision              int64
}

// OpenPersonCandidate returns the existing or newly retained candidate. The
// boolean is false only when a new evidence set cannot be retained because the
// bounded open queue is full.
func (s *People) OpenPersonCandidate(
	ctx context.Context, tx *sql.Tx, candidate photostore.PersonMatchCandidate,
) (photostore.PersonMatchCandidate, bool, error) {
	return s.RetainPersonCandidate(ctx, tx, candidate, false)
}

func (s *People) PersonCandidates(ctx context.Context, state string, limit, offset int) ([]photostore.PersonMatchCandidate, int64, error) {
	if state == "" {
		state = photostore.PersonCandidateStateOpen
	}
	if limit == 0 {
		limit = 100
	}
	if !slices.Contains([]string{photostore.PersonCandidateStateOpen, "linked", photostore.PersonCandidateStateRejected, "superseded"}, state) || limit < 1 || limit > 250 || offset < 0 {
		return nil, 0, photostore.ErrInvalidPerson
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, 0, fmt.Errorf("starting person candidate page snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	visible, err := s.PersonCandidateVisibility(ctx, tx)
	if err != nil {
		return nil, 0, err
	}
	var total int64
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM person_match_candidates WHERE state=$1 AND `+visible, state).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT candidate_id,actor_key,display_name,
		COALESCE(suggested_person_id,''),reason,evidence_json,evidence_sha256,revision,occurrence_count,
		state,COALESCE(decided_person_id,''),created_at,COALESCE(decided_at,'')
		FROM person_match_candidates WHERE state=$1 AND `+visible+` ORDER BY created_at,candidate_id LIMIT $2 OFFSET $3`, state, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	candidates := make([]photostore.PersonMatchCandidate, 0)
	for rows.Next() {
		candidate, err := photostore.ScanPersonCandidate(rows)
		if err != nil {
			return nil, 0, err
		}
		candidates = append(candidates, candidate)
	}
	return candidates, total, rows.Err()
}

// SetMaxOpenPersonCandidatesForTest overrides the open person candidate cap for tests.
func (s *People) SetMaxOpenPersonCandidatesForTest(limit int) {
	s.MaxOpenPersonCandidates = limit
}

func (s *People) OpenPersonCandidateCount(ctx context.Context) (int64, bool, error) {
	var count int64
	var full bool
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		visible, e := s.PersonCandidateVisibility(ctx, tx)
		if e != nil {
			return e
		}
		var global int64
		e = tx.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(CASE WHEN `+visible+` THEN 1 ELSE 0 END),0) FROM person_match_candidates WHERE state='open'`).Scan(&global, &count)
		full = global >= s.OpenPersonCandidateLimit()
		return e
	})
	return count, full, err
}

func (s *People) DecidePersonCandidate(ctx context.Context, reader processingstore.RenditionBlobReader, decision CandidateDecision) (photostore.PersonMatchCandidate, error) {
	if corestore.ValidateUUIDv4(decision.CandidateID) != nil || decision.ExpectedRevision < 1 ||
		!slices.Contains([]string{"link", photostore.FaceDecisionReject, "new_person"}, decision.Action) ||
		(decision.Action == "link") != (decision.PersonID != "") ||
		(decision.PersonID != "" && corestore.ValidateUUIDv4(decision.PersonID) != nil) {
		return photostore.PersonMatchCandidate{}, photostore.ErrInvalidPerson
	}
	if decision.FaceOnly && decision.Action == "new_person" && decision.DisplayName == "" {
		return photostore.PersonMatchCandidate{}, photostore.ErrInvalidPerson
	}
	if decision.DisplayName != "" && (decision.Action != "new_person" || !photostore.ValidPersonName(decision.DisplayName)) {
		return photostore.PersonMatchCandidate{}, photostore.ErrInvalidPerson
	}
	selected := make(map[string]bool, len(decision.FaceIDs))
	if decision.FaceIDs != nil && (!decision.FaceOnly || decision.Action == photostore.FaceDecisionReject || len(decision.FaceIDs) == 0 || len(decision.FaceIDs) > 48) {
		return photostore.PersonMatchCandidate{}, photostore.ErrInvalidPerson
	}
	for _, id := range decision.FaceIDs {
		if corestore.ValidateUUIDv4(id) != nil || selected[id] {
			return photostore.PersonMatchCandidate{}, photostore.ErrInvalidPerson
		}
		selected[id] = true
	}
	var decided photostore.PersonMatchCandidate
	err := s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		candidate, err := photostore.PersonCandidateByIDTx(ctx, tx, decision.CandidateID)
		if err != nil {
			return err
		}
		if decision.FaceOnly && candidate.Reason != photostore.PersonCandidateReasonFaceMatch {
			return corestore.ErrNotFound
		}
		allowed, err := s.AuthorizedFaceCandidatesTx(ctx, tx, reader, []string{candidate.CandidateID})
		if err != nil {
			return err
		}
		if !allowed[candidate.CandidateID] {
			// Preserve the general candidate API's locked-photo response.
			if !decision.FaceOnly {
				occurrences, err := photostore.DecodeStoredCandidateEvidence(candidate.Evidence)
				if err != nil {
					return err
				}
				for _, occurrence := range occurrences {
					if err := s.FacePhotoQuery(ctx, tx, occurrence.ContentVersionID); err != nil {
						return err
					}
				}
			}
			return corestore.ErrNotFound
		}
		if candidate.State != photostore.PersonCandidateStateOpen {
			return ErrPersonCandidateDecided
		}
		if candidate.Revision != decision.ExpectedRevision {
			return corestore.ErrStaleRevision
		}
		var occurrences []photostore.PersonCandidateOccurrence
		if candidate.Reason == photostore.PersonCandidateReasonFaceMatch || decision.Action != photostore.FaceDecisionReject {
			occurrences, err = photostore.DecodeStoredCandidateEvidence(candidate.Evidence)
			if err != nil {
				return err
			}
		}
		if len(selected) > 0 {
			available := make(map[string]bool, len(occurrences))
			for _, occurrence := range occurrences {
				available[occurrence.EvidenceID] = true
			}
			for id := range selected {
				if !available[id] {
					return photostore.ErrInvalidPerson
				}
			}
		}
		if candidate.Reason == photostore.PersonCandidateReasonFaceMatch {
			activeOccurrences := occurrences[:0]
			for _, occurrence := range occurrences {
				if len(selected) > 0 && !selected[occurrence.EvidenceID] {
					continue
				}
				if err := requireCandidateVersionTx(ctx, tx, occurrence.ContentVersionID); errors.Is(err, corestore.ErrNotFound) {
					continue
				} else if err != nil {
					return err
				}
				var excluded bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM photo_faces f JOIN person_document_assertions a ON a.assertion_id=f.assertion_id AND a.action='assert' WHERE f.face_id=$1 AND f.content_version_id=$2) OR `+photostore.FaceSuggestionDecided("$1", "$2", "$3"), occurrence.EvidenceID, occurrence.ContentVersionID, candidate.SuggestedPersonID).Scan(&excluded); err != nil {
					return err
				}
				if excluded && decision.FaceOnly && decision.Action != photostore.FaceDecisionReject {
					continue
				}
				check := s.FacePhotoQuery
				if decision.FaceOnly {
					check = s.CurrentFacePhotoQuery
				}
				if e := check(ctx, tx, occurrence.ContentVersionID); decision.FaceOnly && errors.Is(e, corestore.ErrNotFound) {
					continue
				} else if e != nil {
					return e
				}
				activeOccurrences = append(activeOccurrences, occurrence)
			}
			occurrences = activeOccurrences
			if len(occurrences) == 0 && decision.Action != photostore.FaceDecisionReject {
				return corestore.ErrNotFound
			}
			for _, o := range occurrences {
				if e := requireFaceOccurrenceTx(ctx, tx, o); e != nil {
					return e
				}
				if decision.Action == photostore.FaceDecisionReject && candidate.SuggestedPersonID != "" {
					var assigned bool
					if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM photo_faces f JOIN person_document_assertions a ON a.assertion_id=f.assertion_id WHERE f.face_id=$1 AND f.content_version_id=$2 AND a.person_id=COALESCE((SELECT surviving_person_id FROM person_aliases WHERE retired_person_id=$3),$4))`, o.EvidenceID, o.ContentVersionID, candidate.SuggestedPersonID, candidate.SuggestedPersonID).Scan(&assigned); err != nil {
						return err
					}
					if assigned {
						return photostore.ErrPersonIdentityConflict
					}
				}
				if _, e := tx.ExecContext(ctx, `UPDATE photo_faces SET revision=revision+1 WHERE face_id=$1 AND content_version_id=$2`, o.EvidenceID, o.ContentVersionID); e != nil {
					return e
				}
			}
		}
		personID := ""
		switch decision.Action {
		case "link":
			if personID, err = photostore.ResolveActiveCandidatePersonTx(ctx, tx, decision.PersonID); err == nil {
				err = s.FenceVisiblePeopleTx(ctx, tx, personID)
			}
		case "new_person":
			name := candidate.DisplayName
			if decision.DisplayName != "" {
				name = decision.DisplayName
			}
			personID, err = s.createCandidatePersonTx(ctx, tx, name)
		}
		if err == nil && personID != "" {
			err = materializeCandidateAssertionsTx(ctx, tx, personID, occurrences)
		}
		if err != nil {
			return err
		}
		state := photostore.PersonCandidateStateRejected
		if personID != "" {
			state = "linked"
		}
		now := corestore.NowRFC3339()
		result, err := tx.ExecContext(ctx, `UPDATE person_match_candidates SET state=$1,decided_person_id=$2,decided_at=$3,revision=revision+1 WHERE candidate_id=$4 AND revision=$5 AND state='open'`,
			state, photostore.NullableString(personID), now, candidate.CandidateID, candidate.Revision)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if changed != 1 {
			return corestore.ErrStaleRevision
		}
		if candidate.Reason == photostore.PersonCandidateReasonFaceMatch && personID != "" {
			for _, occurrence := range occurrences {
				before, err := s.FaceDecisionStateTx(ctx, tx, occurrence.ContentVersionID, occurrence.EvidenceID, []string{personID}, true)
				if err != nil {
					return err
				}
				if err := s.ClearNamedFaceCandidatesTx(ctx, tx, &before, occurrence.EvidenceID, personID, photostore.FaceDecisionName); err != nil {
					return err
				}
			}
		}
		if candidate.Reason == photostore.PersonCandidateReasonFaceMatch && state == photostore.PersonCandidateStateRejected {
			if err := photostore.RequirePhotoFaceRejectionBound(ctx, tx, "", "", candidate.CandidateID, s.PhotoFaceRejectionLimit()); err != nil {
				return err
			}
		}
		if candidate.Reason == photostore.PersonCandidateReasonFaceMatch {
			versions := make([]string, 0, len(occurrences))
			for _, occurrence := range occurrences {
				versions = append(versions, occurrence.ContentVersionID)
			}
			err = photostore.InvalidateFaceDecisionPeopleTx(ctx, tx, versions...)
		} else {
			err = photostore.AdvancePersonBindingEpochTx(ctx, tx)
		}
		if err != nil {
			return err
		}
		decided, err = photostore.PersonCandidateByIDTx(ctx, tx, candidate.CandidateID)
		return err
	})
	return decided, err
}

func (s *People) AssertDocumentPerson(ctx context.Context, assertion photostore.PersonDocumentAssertion) (photostore.PersonDocumentAssertion, error) {
	assertion.PhotoMark = assertion.Role == photostore.PersonAssertionRoleDepicted && assertion.Action == photostore.PersonAssertionActionAssert
	if err := photostore.ValidatePersonAssertion(assertion); err != nil {
		return photostore.PersonDocumentAssertion{}, err
	}
	var saved photostore.PersonDocumentAssertion
	err := s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		if assertion.Role == photostore.PersonAssertionRoleDepicted {
			if err := s.FacePhotoQuery(ctx, tx, assertion.ContentVersionID); err != nil {
				return err
			}
		}
		personID, err := photostore.ResolveActiveCandidatePersonTx(ctx, tx, assertion.PersonID)
		if err != nil {
			return err
		}
		assertion.PersonID = personID
		if err := requireCandidateVersionTx(ctx, tx, assertion.ContentVersionID); err != nil {
			return err
		}
		existing, err := photostore.PersonAssertionByIdentityTx(ctx, tx, assertion.ContentVersionID, assertion.PersonID, assertion.Role)
		switch {
		case err == nil:
			if existing.Action == photostore.PersonAssertionActionWithdrawn && assertion.Action != photostore.PersonAssertionActionWithdrawn {
				if err := photostore.RequirePhotoAssertionCapacity(ctx, tx, assertion.ContentVersionID, assertion.Role, existing.AssertionID); err != nil {
					return err
				}
			}
			if assertion.AssertionID != "" && assertion.AssertionID != existing.AssertionID {
				return photostore.ErrInvalidPerson
			}
			if assertion.Revision != existing.Revision {
				return corestore.ErrStaleRevision
			}
			result, err := tx.ExecContext(ctx, `UPDATE person_document_assertions SET action=$1,note=$2,photo_mark=$3,revision=revision+1 WHERE assertion_id=$4 AND revision=$5`,
				assertion.Action, corestore.StoredString(s.PostgresSchema != "", assertion.Note), corestore.BoolInt(assertion.PhotoMark), existing.AssertionID, existing.Revision)
			if err != nil {
				return err
			}
			changed, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if changed != 1 {
				return corestore.ErrStaleRevision
			}
			assertion.AssertionID = existing.AssertionID
		case errors.Is(err, sql.ErrNoRows):
			if err := photostore.RequirePhotoAssertionCapacity(ctx, tx, assertion.ContentVersionID, assertion.Role, ""); err != nil {
				return err
			}
			if assertion.Revision != 1 {
				return corestore.ErrStaleRevision
			}
			if assertion.AssertionID == "" {
				assertion.AssertionID, err = corestore.NewUUIDv4()
				if err != nil {
					return err
				}
			}
			assertion.RecordedAt = corestore.NowRFC3339()
			_, err = tx.ExecContext(ctx, `INSERT INTO person_document_assertions(assertion_id,content_version_id,person_id,role,action,note,recorded_at,revision) VALUES($1,$2,$3,$4,$5,$6,$7,1)`,
				assertion.AssertionID, assertion.ContentVersionID, assertion.PersonID, assertion.Role,
				assertion.Action, corestore.StoredString(s.PostgresSchema != "", assertion.Note), assertion.RecordedAt)
			if err != nil {
				return err
			}
		default:
			return err
		}
		if assertion.Role == photostore.PersonAssertionRoleDepicted {
			if _, err = tx.ExecContext(ctx, `UPDATE person_document_assertions SET photo_mark=$1 WHERE assertion_id=$2`, corestore.BoolInt(assertion.PhotoMark), assertion.AssertionID); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `UPDATE photo_faces SET revision=revision+1 WHERE assertion_id=$1`, assertion.AssertionID); err != nil {
				return err
			}
			if assertion.Action != photostore.PersonAssertionActionAssert {
				if _, err = tx.ExecContext(ctx, `UPDATE persons SET key_face_id=NULL,revision=revision+1,updated_at=$1 WHERE key_face_id IN (SELECT face_id FROM photo_faces WHERE assertion_id=$2)`, corestore.NowRFC3339(), assertion.AssertionID); err != nil {
					return err
				}
			}
		}
		if err := corestore.InvalidateDocumentPeopleForVersionsTx(ctx, tx, []string{assertion.ContentVersionID}); err != nil {
			return err
		}
		saved, err = photostore.PersonAssertionByIDTx(ctx, tx, assertion.AssertionID)
		return err
	})
	return saved, err
}

func (s *People) DocumentPersonAssertions(ctx context.Context, contentVersionID string) ([]photostore.PersonDocumentAssertion, error) {
	if corestore.ValidateUUIDv4(contentVersionID) != nil {
		return nil, photostore.ErrInvalidPerson
	}
	return documentPersonAssertionsTx(ctx, s.DB, contentVersionID)
}

func documentPersonAssertionsTx(ctx context.Context, q corestore.MetadataQuerier, contentVersionID string) ([]photostore.PersonDocumentAssertion, error) {
	rows, err := q.QueryContext(ctx, `SELECT assertion_id,content_version_id,person_id,role,action,note,recorded_at,revision,photo_mark FROM person_document_assertions WHERE content_version_id=$1 ORDER BY role,person_id,assertion_id`, contentVersionID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	assertions := make([]photostore.PersonDocumentAssertion, 0)
	for rows.Next() {
		assertion, err := photostore.ScanMarkedPersonAssertion(rows)
		if err != nil {
			return nil, err
		}
		assertions = append(assertions, assertion)
	}
	return assertions, rows.Err()
}

func (s *People) createCandidatePersonTx(ctx context.Context, tx *sql.Tx, displayName string) (string, error) {
	person, err := s.CreatePersonTx(ctx, tx, displayName, "operator")
	return person.PersonID, err
}

func materializeCandidateAssertionsTx(
	ctx context.Context, tx *sql.Tx, personID string, occurrences []photostore.PersonCandidateOccurrence,
) error {
	for _, occurrence := range occurrences {
		if err := requireCandidateVersionTx(ctx, tx, occurrence.ContentVersionID); errors.Is(err, corestore.ErrNotFound) {
			continue
		} else if err != nil {
			return err
		}
		assertion, _, err := photostore.EnsurePersonAssertionTx(ctx, tx, occurrence.ContentVersionID, personID, occurrence.Role)
		if err != nil {
			return err
		}
		if err := attachCandidateFaceTx(ctx, tx, occurrence, assertion.AssertionID); err != nil {
			return err
		}
	}
	return nil
}

func requireCandidateVersionTx(ctx context.Context, tx *sql.Tx, versionID string) error {
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM content_versions WHERE version_id=$1)`, versionID).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return corestore.ErrNotFound
	}
	return nil
}

// Projection rebuilds also read released schemas without photo ownership metadata.
func scanPersonAssertion(row corestore.Scanner) (photostore.PersonDocumentAssertion, error) {
	var assertion photostore.PersonDocumentAssertion
	err := row.Scan(&assertion.AssertionID, &assertion.ContentVersionID, &assertion.PersonID, &assertion.Role, &assertion.Action, &assertion.Note, &assertion.RecordedAt, &assertion.Revision)
	return assertion, err
}

func requireFaceOccurrenceTx(ctx context.Context, tx *sql.Tx, occurrence photostore.PersonCandidateOccurrence) error {
	if occurrence.Role != photostore.PersonAssertionRoleDepicted || corestore.ValidateUUIDv4(occurrence.EvidenceID) != nil {
		return photostore.ErrInvalidPerson
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM photo_faces WHERE face_id=$1 AND content_version_id=$2)`, occurrence.EvidenceID, occurrence.ContentVersionID).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return processingstore.ErrInvalidPhotoFace
	}
	return nil
}

func attachCandidateFaceTx(ctx context.Context, tx *sql.Tx, occurrence photostore.PersonCandidateOccurrence, assertionID string) error {
	if occurrence.EvidenceKind != "face" {
		return nil
	}
	var existing string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(assertion_id,'') FROM photo_faces WHERE face_id=$1 AND content_version_id=$2`, occurrence.EvidenceID, occurrence.ContentVersionID).Scan(&existing); err != nil {
		return err
	}
	if existing != "" && existing != assertionID {
		return photostore.ErrPersonIdentityConflict
	}
	if existing == assertionID {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE photo_faces SET assertion_id=$1,revision=revision+1 WHERE face_id=$2 AND content_version_id=$3`, assertionID, occurrence.EvidenceID, occurrence.ContentVersionID)
	return err
}

// VersionCandidate contains only the evidence for the requested version.
type VersionCandidate struct {
	CandidateID, ActorKey, State, DecidedPersonID string
	Occurrences                                   []photostore.PersonCandidateOccurrence
}

func (s *People) PeopleCandidatesForVersion(ctx context.Context, q corestore.MetadataQuerier, versionID string, actorKeys []string) ([]VersionCandidate, error) {
	// Each emitted occurrence must match a fresh actor. Deduplicate keys before
	// querying both index partitions, including decisions for these occurrences.
	keys := make([]string, 0, len(actorKeys))
	seen := make(map[string]bool, len(actorKeys))
	for _, key := range actorKeys {
		if !seen[key] && document.ValidPersonIdentityText(key) {
			seen[key] = true
			keys = append(keys, key)
		}
	}
	type orderedCandidate struct {
		VersionCandidate

		createdAt string
	}
	var candidates []orderedCandidate
	// Keep the parameter count portable across SQLite builds and PostgreSQL.
	for start := 0; start < len(keys); start += 400 {
		chunk := keys[start:min(start+400, len(keys))]
		args := make([]any, len(chunk)+1)
		placeholders := make([]string, len(chunk))
		for i, key := range chunk {
			args[i] = key
			placeholders[i] = fmt.Sprintf("$%d", i+1)
		}
		args[len(chunk)] = versionID
		versionParam := fmt.Sprintf("$%d", len(args))
		membership := `EXISTS (SELECT 1 FROM json_each(CAST(c.evidence_json AS TEXT)) o WHERE json_extract(o.value, '$.content_version_id') = ` + versionParam + `)`
		if s.PostgresSchema != "" {
			membership = `EXISTS (SELECT 1 FROM jsonb_array_elements(convert_from(c.evidence_json,'UTF8')::jsonb) o(value) WHERE o.value->>'content_version_id' = ` + versionParam + `)`
		}
		filter := `c.reason<>'face_match' AND c.actor_key IN (` + strings.Join(placeholders, ",") + `) AND ` + membership
		selectCandidates := `SELECT c.candidate_id,c.actor_key,c.state,COALESCE(a.surviving_person_id,c.decided_person_id,''),c.evidence_json,c.created_at
			FROM person_match_candidates c LEFT JOIN person_aliases a ON a.retired_person_id=c.decided_person_id WHERE `
		query := selectCandidates + `c.suggested_person_id IS NULL AND ` + filter +
			` UNION ALL ` + selectCandidates + `c.suggested_person_id IS NOT NULL AND ` + filter
		err := func() error {
			rows, err := q.QueryContext(ctx, query, args...)
			if err != nil {
				return err
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var c orderedCandidate
				var raw []byte
				if err := rows.Scan(&c.CandidateID, &c.ActorKey, &c.State, &c.DecidedPersonID, &raw, &c.createdAt); err != nil {
					return err
				}
				occurrences, err := photostore.DecodeStoredCandidateEvidence(raw)
				if err != nil {
					return err
				}
				for _, occurrence := range occurrences {
					if occurrence.ContentVersionID == versionID {
						c.Occurrences = append(c.Occurrences, occurrence)
					}
				}
				if len(c.Occurrences) > 0 {
					candidates = append(candidates, c)
				}
			}
			return rows.Err()
		}()
		if err != nil {
			return nil, err
		}
	}
	slices.SortFunc(candidates, func(a, b orderedCandidate) int {
		if n := strings.Compare(a.createdAt, b.createdAt); n != 0 {
			return n
		}
		return strings.Compare(a.CandidateID, b.CandidateID)
	})
	result := make([]VersionCandidate, 0, len(candidates))
	for _, c := range candidates {
		result = append(result, c.VersionCandidate)
	}
	return result, nil
}
