package peoplestore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/canonical"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/querystore"
)

var ErrPersonMergeConflict = errors.New("person merge conflict")

// ErrPersonMergeTooLarge reports a merge whose survivor would exceed a person
// bound or whose moved records exceed the merge receipt limit.
var ErrPersonMergeTooLarge = errors.New("person merge too large")

type PersonMergeMoved struct {
	FaceCandidates         []PersonMergeFaceCandidate         `json:"face_candidates,omitzero"`
	DeduplicatedAssertions []PersonMergeDeduplicatedAssertion `json:"deduplicated_assertions"`
	AssertionIDs           []string                           `json:"assertion_ids"`
	SupersededCandidates   []string                           `json:"superseded_candidate_ids"`
	IdentityIDs            []string                           `json:"identity_ids"`
	DeduplicatedIdentities []PersonMergeDeduplicatedIdentity  `json:"deduplicated_identities"`
	ExternalUIDs           []PersonExternalUID                `json:"external_uids"`
	AssignmentIDs          []string                           `json:"assignment_ids"`
}

type PersonMergeDeduplicatedAssertion struct {
	Assertion           photostore.PersonDocumentAssertion `json:"assertion"`
	RetainedAssertionID string                             `json:"retained_assertion_id"`
}

type PersonMergeDeduplicatedIdentity struct {
	IdentityID         string `json:"identity_id"`
	Kind               string `json:"kind"`
	ValueNormalized    string `json:"value_normalized"`
	ValueDisplay       string `json:"value_display"`
	ScopeKind          string `json:"scope_kind"`
	ScopeValue         string `json:"scope_value"`
	Normalization      string `json:"normalization"`
	Origin             string `json:"origin"`
	EvidenceKind       string `json:"evidence_kind"`
	EvidenceID         string `json:"evidence_id"`
	Confidence         string `json:"confidence"`
	RecordedAt         string `json:"recorded_at"`
	RetainedIdentityID string `json:"retained_identity_id"`
}

type PersonExternalUID struct {
	System    string `json:"system"`
	ArchiveID string `json:"archive_id"`
	UID       string `json:"uid"`
}

type PersonMergeReceipt struct {
	MergeID, OperationID, RequestSHA256           string
	SurvivorPersonID, AbsorbedPersonID            string
	AbsorbedDisplayName                           string
	Moved                                         PersonMergeMoved
	SurvivorRevisionBefore, SurvivorRevisionAfter int64
	CreatedAt                                     string
}

type PersonSplitReceipt struct {
	OperationID, SourcePersonID, NewPersonID string
	// SourceRevisionAfter is derived from the fenced request so stored receipts keep their shape.
	SourceRevisionAfter int64    `json:"-"`
	MovedAssertionIDs   []string `json:"MovedAssertionIDs,omitzero"`
	MovedIdentityIDs    []string
	CreatedAt           string
}

type PersonSplitRequest struct {
	PersonID, OperationID, DisplayName string
	Revision                           int64
	IdentityIDs, AssignmentIDs         []string
	AssertionIDs                       []string `json:"AssertionIDs,omitzero"`
	External                           []PersonExternalUID
}

func ValidatePersonSplitRequest(request PersonSplitRequest) error {
	if corestore.ValidateUUIDv4(request.PersonID) != nil || corestore.ValidateUUIDv4(request.OperationID) != nil || request.Revision < 1 ||
		len(request.AssertionIDs) > 1000 || len(request.IdentityIDs)+len(request.AssignmentIDs)+len(request.External)+len(request.AssertionIDs) == 0 {
		return fmt.Errorf("%w: split requires fenced explicit membership", photostore.ErrInvalidPerson)
	}
	for _, ids := range [][]string{request.IdentityIDs, request.AssignmentIDs, request.AssertionIDs} {
		seen := map[string]bool{}
		for _, id := range ids {
			if corestore.ValidateUUIDv4(id) != nil || seen[id] {
				return fmt.Errorf("%w: invalid or repeated split identity", photostore.ErrInvalidPerson)
			}
			seen[id] = true
		}
	}
	seenExternal := map[string]bool{}
	for _, identity := range request.External {
		key := identity.System + "\x00" + identity.ArchiveID + "\x00" + identity.UID
		if !validExternalTuple(identity.System, identity.ArchiveID, identity.UID) || seenExternal[key] {
			return fmt.Errorf("%w: invalid or repeated split external identity", photostore.ErrInvalidPerson)
		}
		seenExternal[key] = true
	}
	return nil
}

func (s *People) MergePersons(ctx context.Context, survivorID, absorbedID, operationID string, survivorRevision, absorbedRevision int64) (PersonMergeReceipt, error) {
	if survivorID == absorbedID || corestore.ValidateUUIDv4(survivorID) != nil || corestore.ValidateUUIDv4(absorbedID) != nil || corestore.ValidateUUIDv4(operationID) != nil || survivorRevision < 1 || absorbedRevision < 1 {
		return PersonMergeReceipt{}, fmt.Errorf("%w: invalid person merge identity or revision", photostore.ErrInvalidPerson)
	}
	requestHash, err := photostore.RequestDigest([]any{survivorID, absorbedID, operationID, survivorRevision, absorbedRevision})
	if err != nil {
		return PersonMergeReceipt{}, err
	}
	var receipt PersonMergeReceipt
	err = s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		stored, err := personMergeReceiptTx(ctx, tx, operationID)
		replayed, found, err := corestore.ReplayReceipt(stored, err, stored.RequestSHA256 == requestHash, ErrPersonMergeConflict)
		if err != nil {
			return err
		}
		if found {
			if visible, _ := ctx.Value(visiblePersonContextKey{}).(bool); visible {
				survivorID, err := photostore.ResolvePersonIDTx(ctx, tx, replayed.SurvivorPersonID)
				if err != nil {
					return err
				}
				if err := s.FenceVisiblePeopleTx(ctx, tx, survivorID); err != nil {
					return err
				}
			}
			receipt = replayed
			return nil
		}
		if err := s.FenceVisiblePeopleTx(ctx, tx, survivorID, absorbedID); err != nil {
			return err
		}
		if err := s.fenceBrowserMergeHiddenTx(ctx, tx, survivorID, absorbedID); err != nil {
			return err
		}
		if err := photostore.FencePersonTx(ctx, tx, survivorID, survivorRevision); err != nil {
			return err
		}
		if err := photostore.FencePersonTx(ctx, tx, absorbedID, absorbedRevision); err != nil {
			return err
		}
		var absorbedName string
		if err := tx.QueryRowContext(ctx, `SELECT display_name FROM persons WHERE person_id=$1`, absorbedID).Scan(&absorbedName); err != nil {
			return err
		}
		if err := s.checkFaceMergeConflictsTx(ctx, tx, survivorID, absorbedID); err != nil {
			return err
		}
		if err := validatePersonMergeBoundsTx(ctx, tx, survivorID, absorbedID); err != nil {
			return err
		}
		moved, err := collectPersonMergeMovedTx(ctx, tx, survivorID, absorbedID)
		if err != nil {
			return err
		}
		moved.FaceCandidates, err = moveFaceCandidatesTx(ctx, tx, survivorID, absorbedID)
		if err != nil {
			return err
		}
		movedRaw, err := canonical.Marshal(moved)
		if err != nil {
			return err
		}
		if len(movedRaw) > document.MaxPersonMergeMovedBytes {
			return ErrPersonMergeTooLarge
		}
		if err := photostore.AdvancePersonBindingEpochTx(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM person_identities WHERE person_id=$1 AND EXISTS(SELECT 1 FROM person_identities keep WHERE keep.person_id=$2 AND keep.kind=person_identities.kind AND keep.value_normalized=person_identities.value_normalized AND (person_identities.kind='name_alias' OR (keep.scope_kind=person_identities.scope_kind AND keep.scope_value=person_identities.scope_value)))`, absorbedID, survivorID); err != nil {
			return err
		}
		now := corestore.NowRFC3339()
		if _, err := tx.ExecContext(ctx, `UPDATE person_identities SET person_id=$1 WHERE person_id=$2`, survivorID, absorbedID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE person_external_identities SET person_id=$1,updated_at=$2 WHERE person_id=$3`, survivorID, now, absorbedID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE custodian_assignments SET person_id=$1,revision=revision+1 WHERE person_id=$2`, survivorID, absorbedID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, personMergeFaceRevisionSQL, survivorID, absorbedID, survivorID, absorbedID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE person_document_assertions SET action=COALESCE((SELECT other.action FROM person_document_assertions other WHERE other.person_id IN ($1,$2) AND other.person_id<>person_document_assertions.person_id AND other.content_version_id=person_document_assertions.content_version_id AND other.role=person_document_assertions.role AND other.action<>'withdrawn'),action),revision=revision+1 WHERE person_id IN ($3,$4) AND action='withdrawn'`, survivorID, absorbedID, survivorID, absorbedID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE persons SET key_face_id=COALESCE(key_face_id,(SELECT key_face_id FROM persons WHERE person_id=$1)) WHERE person_id=$2`, absorbedID, survivorID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE photo_faces SET assertion_id=(SELECT keep.assertion_id FROM person_document_assertions old JOIN person_document_assertions keep ON keep.person_id=$1 AND keep.content_version_id=old.content_version_id AND keep.role=old.role AND keep.action=old.action WHERE old.assertion_id=photo_faces.assertion_id) WHERE assertion_id IN (SELECT old.assertion_id FROM person_document_assertions old JOIN person_document_assertions keep ON keep.person_id=$2 AND keep.content_version_id=old.content_version_id AND keep.role=old.role AND keep.action=old.action WHERE old.person_id=$3)`, survivorID, survivorID, absorbedID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE person_document_assertions SET photo_mark=1,revision=revision+1 WHERE person_id=$1 AND photo_mark=0 AND EXISTS(SELECT 1 FROM person_document_assertions other WHERE other.person_id=$2 AND other.content_version_id=person_document_assertions.content_version_id AND other.role=person_document_assertions.role AND other.photo_mark=1)`, survivorID, absorbedID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM person_document_assertions WHERE person_id=$1 AND EXISTS(
			SELECT 1 FROM person_document_assertions keep WHERE keep.person_id=$2
			AND keep.content_version_id=person_document_assertions.content_version_id
			AND keep.role=person_document_assertions.role AND keep.action=person_document_assertions.action
		)`, absorbedID, survivorID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE person_document_assertions SET person_id=$1,revision=revision+1 WHERE person_id=$2`, survivorID, absorbedID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE person_match_candidates SET decided_person_id=$1,revision=revision+1 WHERE decided_person_id=$2`, survivorID, absorbedID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE person_match_candidates SET state='superseded',revision=revision+1 WHERE suggested_person_id=$1 AND state='open'`, absorbedID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE person_aliases SET surviving_person_id=$1 WHERE surviving_person_id=$2`, survivorID, absorbedID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM persons WHERE person_id=$1`, absorbedID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO person_aliases(retired_person_id,surviving_person_id,reason,retired_at) VALUES($1,$2,$3,$4)`, absorbedID, survivorID, "merged", now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE persons SET revision=revision+1,updated_at=$1 WHERE person_id=$2`, now, survivorID); err != nil {
			return err
		}
		mergeID, err := corestore.NewUUIDv4()
		if err != nil {
			return err
		}
		receipt = PersonMergeReceipt{MergeID: mergeID, OperationID: operationID, RequestSHA256: requestHash,
			SurvivorPersonID: survivorID, AbsorbedPersonID: absorbedID, AbsorbedDisplayName: absorbedName,
			Moved: moved, SurvivorRevisionBefore: survivorRevision, SurvivorRevisionAfter: survivorRevision + 1, CreatedAt: now}
		_, err = tx.ExecContext(ctx, `INSERT INTO person_merges(merge_id,operation_id,request_sha256,survivor_person_id,absorbed_person_id,absorbed_display_name,moved_json,survivor_revision_before,survivor_revision_after,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, mergeID, operationID, requestHash, survivorID, absorbedID, corestore.StoredString(s.PostgresSchema != "", absorbedName), movedRaw, survivorRevision, survivorRevision+1, now)
		return err
	})
	return receipt, err
}

func (s *People) fenceBrowserMergeHiddenTx(ctx context.Context, tx *sql.Tx, survivorID, absorbedID string) error {
	if visible, _ := ctx.Value(visiblePersonContextKey{}).(bool); !visible {
		return nil
	}
	if _, err := s.HiddenSession(ctx, tx); !errors.Is(err, photostore.ErrHiddenLocked) {
		return err
	}
	var hidden bool
	if err := tx.QueryRowContext(ctx, `WITH `+querystore.CollectionMembershipSQL(s.PostgresSchema != "")+`
	SELECT EXISTS(SELECT 1 FROM (
		SELECT content_version_id FROM person_document_assertions WHERE person_id IN ($1,$2)
		UNION
		SELECT e.content_version_id FROM person_candidate_faces e JOIN person_match_candidates c ON c.candidate_id=e.candidate_id WHERE c.suggested_person_id IN ($3,$4)
		UNION
		SELECT content_version_id FROM custodian_assignments WHERE person_id IN ($5,$6) AND scope_kind='document'
		UNION
		SELECT n.current_version_id FROM custodian_assignments ca JOIN collection_members cm ON cm.ingest_id=ca.ingest_id JOIN nodes n ON n.id=cm.node_id
		WHERE ca.person_id IN ($7,$8) AND ca.scope_kind='collection'
		UNION
		SELECT m.content_version_id FROM custodian_assignments ca JOIN packages p ON p.package_id=ca.package_id
		JOIN collection_snapshot_members m ON m.snapshot_id=p.snapshot_id
		WHERE ca.person_id IN ($9,$10) AND ca.scope_kind='package' AND (ca.package_record_id='' OR EXISTS(
			SELECT 1 FROM package_records r WHERE r.package_id=p.package_id AND r.row_id=ca.package_record_id AND r.occurrence_id=m.occurrence_id))
		UNION
		SELECT r.content_version_id FROM custodian_assignments ca JOIN package_import_receipts r ON r.package_id=ca.package_id
		WHERE ca.person_id IN ($11,$12) AND ca.scope_kind='package' AND (ca.package_record_id='' OR ca.package_record_id=r.record_key)
		UNION
		SELECT n.current_version_id FROM custodian_assignments ca JOIN packages p ON p.package_id=ca.package_id
		JOIN collection_members cm ON cm.ingest_id=p.ingest_id JOIN nodes n ON n.id=cm.node_id
		WHERE ca.person_id IN ($13,$14) AND ca.scope_kind='package' AND ca.package_record_id='' AND p.snapshot_id IS NULL
	) affected WHERE NOT `+photostore.PersonVersionVisibleSQL("affected.content_version_id")+`)`, survivorID, absorbedID, survivorID, absorbedID, survivorID, absorbedID, survivorID, absorbedID, survivorID, absorbedID, survivorID, absorbedID, survivorID, absorbedID).Scan(&hidden); err != nil {
		return err
	}
	if hidden {
		return fmt.Errorf("%w: unlock Hidden and retry the merge", photostore.ErrHiddenLocked)
	}
	return nil
}

func personMergeReceiptTx(ctx context.Context, tx *sql.Tx, operationID string) (PersonMergeReceipt, error) {
	var receipt PersonMergeReceipt
	var movedRaw []byte
	err := tx.QueryRowContext(ctx, `SELECT merge_id,operation_id,request_sha256,survivor_person_id,absorbed_person_id,absorbed_display_name,moved_json,survivor_revision_before,survivor_revision_after,created_at FROM person_merges WHERE operation_id=$1`, operationID).Scan(&receipt.MergeID, &receipt.OperationID, &receipt.RequestSHA256, &receipt.SurvivorPersonID, &receipt.AbsorbedPersonID, &receipt.AbsorbedDisplayName, &movedRaw, &receipt.SurvivorRevisionBefore, &receipt.SurvivorRevisionAfter, &receipt.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return PersonMergeReceipt{}, corestore.ErrNotFound
	}
	if err != nil {
		return PersonMergeReceipt{}, err
	}
	if err := json.Unmarshal(movedRaw, &receipt.Moved, json.RejectUnknownMembers(true)); err != nil {
		return PersonMergeReceipt{}, err
	}
	return receipt, nil
}

func collectPersonMergeMovedTx(ctx context.Context, tx *sql.Tx, survivorID, absorbedID string) (PersonMergeMoved, error) {
	moved := PersonMergeMoved{
		IdentityIDs: []string{}, DeduplicatedIdentities: []PersonMergeDeduplicatedIdentity{},
		ExternalUIDs: []PersonExternalUID{}, AssignmentIDs: []string{},
		AssertionIDs: []string{}, SupersededCandidates: []string{},
	}
	queries := []struct {
		query string
		dst   *[]string
	}{
		{`SELECT identity_id FROM person_identities WHERE person_id=$1 ORDER BY identity_id`, &moved.IdentityIDs},
		{`SELECT assignment_id FROM custodian_assignments WHERE person_id=$1 ORDER BY assignment_id`, &moved.AssignmentIDs},
		{`SELECT assertion_id FROM person_document_assertions WHERE person_id=$1 ORDER BY assertion_id`, &moved.AssertionIDs},
		{`SELECT candidate_id FROM person_match_candidates WHERE suggested_person_id=$1 AND state='open' ORDER BY candidate_id`, &moved.SupersededCandidates},
	}
	for _, item := range queries {
		values, err := collectPersonMergeColumnTx(ctx, tx, item.query, absorbedID)
		if err != nil {
			return PersonMergeMoved{}, err
		}
		*item.dst = append(*item.dst, values...)
	}
	var err error
	moved.ExternalUIDs, err = collectPersonExternalUIDsTx(ctx, tx, absorbedID)
	if err != nil {
		return PersonMergeMoved{}, err
	}
	moved.DeduplicatedAssertions, err = collectPersonMergeDeduplicatedAssertionsTx(ctx, tx, survivorID, absorbedID)
	if err != nil {
		return PersonMergeMoved{}, err
	}
	moved.DeduplicatedIdentities, err = collectPersonMergeDeduplicatedIdentitiesTx(ctx, tx, survivorID, absorbedID)
	if err != nil {
		return PersonMergeMoved{}, err
	}
	return moved, nil
}

func collectPersonExternalUIDsTx(ctx context.Context, tx *sql.Tx, personID string) (_ []PersonExternalUID, retErr error) {
	rows, err := tx.QueryContext(ctx, `SELECT system,archive_id,uid FROM person_external_identities WHERE person_id=$1 ORDER BY system,archive_id,uid`, personID)
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()
	values := []PersonExternalUID{}
	for rows.Next() {
		var value PersonExternalUID
		if err := rows.Scan(&value.System, &value.ArchiveID, &value.UID); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

func collectPersonMergeDeduplicatedAssertionsTx(ctx context.Context, tx *sql.Tx, survivorID, absorbedID string) (_ []PersonMergeDeduplicatedAssertion, retErr error) {
	rows, err := tx.QueryContext(ctx, `SELECT a.assertion_id,a.content_version_id,a.person_id,a.role,a.action,a.note,a.recorded_at,a.revision,a.photo_mark,k.assertion_id
		FROM person_document_assertions a JOIN person_document_assertions k
		ON k.person_id=$1 AND k.content_version_id=a.content_version_id AND k.role=a.role AND (k.action=a.action OR k.action='withdrawn' OR a.action='withdrawn')
		WHERE a.person_id=$2 ORDER BY a.assertion_id`, survivorID, absorbedID)
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()
	values := []PersonMergeDeduplicatedAssertion{}
	for rows.Next() {
		var value PersonMergeDeduplicatedAssertion
		a := &value.Assertion
		if err := rows.Scan(&a.AssertionID, &a.ContentVersionID, &a.PersonID, &a.Role, &a.Action, &a.Note, &a.RecordedAt, &a.Revision, &a.PhotoMark, &value.RetainedAssertionID); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

func collectPersonMergeDeduplicatedIdentitiesTx(ctx context.Context, tx *sql.Tx, survivorID, absorbedID string) (_ []PersonMergeDeduplicatedIdentity, retErr error) {
	rows, err := tx.QueryContext(ctx, `SELECT a.identity_id,a.kind,a.value_normalized,a.value_display,
		a.scope_kind,a.scope_value,a.normalization,a.origin,a.evidence_kind,a.evidence_id,a.confidence,a.recorded_at,k.identity_id
		FROM person_identities a JOIN person_identities k
		  ON k.person_id=$1 AND k.kind=a.kind AND k.value_normalized=a.value_normalized
		 AND (a.kind='name_alias' OR (k.scope_kind=a.scope_kind AND k.scope_value=a.scope_value))
		WHERE a.person_id=$2 ORDER BY a.identity_id,k.identity_id`, survivorID, absorbedID)
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()
	values := []PersonMergeDeduplicatedIdentity{}
	for rows.Next() {
		var value PersonMergeDeduplicatedIdentity
		if err := rows.Scan(&value.IdentityID, &value.Kind, &value.ValueNormalized, &value.ValueDisplay,
			&value.ScopeKind, &value.ScopeValue, &value.Normalization, &value.Origin, &value.EvidenceKind,
			&value.EvidenceID, &value.Confidence, &value.RecordedAt, &value.RetainedIdentityID); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

func collectPersonMergeColumnTx(ctx context.Context, tx *sql.Tx, query, personID string) (_ []string, retErr error) {
	rows, err := tx.QueryContext(ctx, query, personID)
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()
	values := []string{}
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

func validatePersonMergeBoundsTx(ctx context.Context, tx *sql.Tx, survivorID, absorbedID string) error {
	var identities, external int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM (
		SELECT kind,CASE WHEN kind='name_alias' THEN '' ELSE scope_kind END AS normalized_scope_kind,
		CASE WHEN kind='name_alias' THEN '' ELSE scope_value END AS normalized_scope_value,value_normalized
		FROM person_identities WHERE person_id IN ($1,$2)
		GROUP BY kind,normalized_scope_kind,normalized_scope_value,value_normalized)`, survivorID, absorbedID).Scan(&identities); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM person_external_identities WHERE person_id IN ($1,$2)`, survivorID, absorbedID).Scan(&external); err != nil {
		return err
	}
	if identities > document.MaxPersonIdentitiesPerPerson || external > document.MaxPersonExternalIdentities {
		return ErrPersonMergeTooLarge
	}
	// Each moved ID appears in the receipt as a quoted JSON string, so the sum
	// of their lengths plus quotes is a lower bound on the receipt size. Reject
	// before collecting IDs that cannot fit.
	var movedBytes int
	if err := tx.QueryRowContext(ctx, `SELECT
		COALESCE((SELECT SUM(length(identity_id)+2) FROM person_identities WHERE person_id=$1),0)
		+ COALESCE((SELECT SUM(length(assignment_id)+2) FROM custodian_assignments WHERE person_id=$2),0)
		+ COALESCE((SELECT SUM(length(assertion_id)+2) FROM person_document_assertions WHERE person_id=$3),0)
		+ COALESCE((SELECT SUM(length(candidate_id)+2) FROM person_match_candidates
			WHERE suggested_person_id=$4 AND (state='open' OR reason='face_match')),0)`,
		absorbedID, absorbedID, absorbedID, absorbedID).Scan(&movedBytes); err != nil {
		return err
	}
	if movedBytes > document.MaxPersonMergeMovedBytes {
		return ErrPersonMergeTooLarge
	}
	var conflict bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM person_document_assertions a
		JOIN person_document_assertions s ON s.person_id=$1 AND a.person_id=$2
		AND s.content_version_id=a.content_version_id AND s.role=a.role AND s.action<>a.action AND s.action<>'withdrawn' AND a.action<>'withdrawn')`, survivorID, absorbedID).Scan(&conflict); err != nil {
		return err
	}
	if conflict {
		return ErrPersonMergeConflict
	}
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM person_external_identities
		WHERE person_id IN ($1,$2) AND uid_state='current' GROUP BY system,archive_id HAVING COUNT(*)>1)`, survivorID, absorbedID).Scan(&conflict); err != nil {
		return err
	}
	if conflict {
		return ErrPersonMergeConflict
	}
	return nil
}

func (s *People) SplitPerson(ctx context.Context, request PersonSplitRequest) (PersonSplitReceipt, error) {
	if err := ValidatePersonSplitRequest(request); err != nil || !photostore.ValidPersonName(request.DisplayName) {
		if err == nil {
			err = photostore.ErrInvalidPerson
		}
		return PersonSplitReceipt{}, err
	}
	requestHash, err := photostore.RequestDigest(request)
	if err != nil {
		return PersonSplitReceipt{}, err
	}
	var receipt PersonSplitReceipt
	err = s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		var storedHash string
		var raw []byte
		err := tx.QueryRowContext(ctx, `SELECT request_sha256,receipt_json FROM person_splits WHERE operation_id=$1`, request.OperationID).Scan(&storedHash, &raw)
		raw, found, err := corestore.ReplayReceipt(raw, err, storedHash == requestHash, ErrPersonMergeConflict)
		if err != nil {
			return err
		}
		if found {
			if err := json.Unmarshal(raw, &receipt, json.RejectUnknownMembers(true)); err != nil {
				return err
			}
			receipt.SourceRevisionAfter = request.Revision + 1
			return nil
		}
		if err := photostore.FencePersonTx(ctx, tx, request.PersonID, request.Revision); err != nil {
			return err
		}
		for _, selection := range []struct {
			table, column string
			ids           []string
		}{
			{"person_identities", "identity_id", request.IdentityIDs},
			{"custodian_assignments", "assignment_id", request.AssignmentIDs},
			{"person_document_assertions", "assertion_id", request.AssertionIDs},
		} {
			for _, id := range selection.ids {
				if selection.table == "person_document_assertions" {
					a, err := photostore.PersonAssertionByIDTx(ctx, tx, id)
					if errors.Is(err, sql.ErrNoRows) {
						return ErrPersonMergeConflict
					}
					if err != nil {
						return err
					}
					if a.Role == "depicted" {
						if err = s.FacePhotoQuery(ctx, tx, a.ContentVersionID); err != nil {
							return err
						}
					}
				}
				var exists bool
				query := fmt.Sprintf(`SELECT EXISTS(SELECT 1 FROM %s WHERE person_id=$1 AND %s=$2)`, selection.table, selection.column)
				if err := tx.QueryRowContext(ctx, query, request.PersonID, id).Scan(&exists); err != nil || !exists {
					if err != nil {
						return err
					}
					return ErrPersonMergeConflict
				}
			}
		}
		for _, external := range request.External {
			var exists bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM person_external_identities WHERE person_id=$1 AND system=$2 AND archive_id=$3 AND uid=$4)`, request.PersonID, external.System, external.ArchiveID, external.UID).Scan(&exists); err != nil || !exists {
				if err != nil {
					return err
				}
				return ErrPersonMergeConflict
			}
		}
		newID, err := corestore.NewUUIDv4()
		if err != nil {
			return err
		}
		now := corestore.NowRFC3339()
		if _, err := tx.ExecContext(ctx, `INSERT INTO persons(person_id,display_name,display_name_folded,origin,state,created_at,updated_at) VALUES($1,$2,$3,'operator','curated',$4,$5)`, newID, corestore.StoredString(s.PostgresSchema != "", request.DisplayName), corestore.StoredString(s.PostgresSchema != "", document.FoldPersonName(request.DisplayName)), now, now); err != nil {
			return err
		}
		for _, selection := range []struct {
			table, column string
			ids           []string
		}{
			{"person_identities", "identity_id", request.IdentityIDs},
			{"custodian_assignments", "assignment_id", request.AssignmentIDs},
			{"person_document_assertions", "assertion_id", request.AssertionIDs},
		} {
			for _, id := range selection.ids {
				query := fmt.Sprintf(`UPDATE %s SET person_id=$1 WHERE person_id=$2 AND %s=$3`, selection.table, selection.column)
				if selection.table == "person_document_assertions" {
					query = `UPDATE person_document_assertions SET person_id=$1,revision=revision+1 WHERE person_id=$2 AND assertion_id=$3`
					if _, err := tx.ExecContext(ctx, `UPDATE photo_faces SET revision=revision+1 WHERE assertion_id=$1`, id); err != nil {
						return err
					}
				}
				if selection.table == "custodian_assignments" {
					query = `UPDATE custodian_assignments SET person_id=$1,revision=revision+1 WHERE person_id=$2 AND assignment_id=$3`
				}
				if _, err := tx.ExecContext(ctx, query, newID, request.PersonID, id); err != nil {
					return err
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE persons SET key_face_id=(SELECT p.key_face_id FROM persons p JOIN photo_faces f ON f.face_id=p.key_face_id JOIN person_document_assertions a ON a.assertion_id=f.assertion_id WHERE p.person_id=$1 AND a.person_id=$2) WHERE person_id=$3`, request.PersonID, newID, newID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE persons SET key_face_id=NULL WHERE person_id=$1 AND key_face_id=(SELECT key_face_id FROM persons WHERE person_id=$2)`, request.PersonID, newID); err != nil {
			return err
		}
		for _, external := range request.External {
			if _, err := tx.ExecContext(ctx, `UPDATE person_external_identities SET person_id=$1,updated_at=$2 WHERE person_id=$3 AND system=$4 AND archive_id=$5 AND uid=$6`, newID, now, request.PersonID, external.System, external.ArchiveID, external.UID); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE persons SET revision=revision+1,updated_at=$1 WHERE person_id=$2`, now, request.PersonID); err != nil {
			return err
		}
		if err := photostore.AdvancePersonBindingEpochTx(ctx, tx); err != nil {
			return err
		}
		receipt = PersonSplitReceipt{OperationID: request.OperationID, SourcePersonID: request.PersonID, NewPersonID: newID, SourceRevisionAfter: request.Revision + 1, MovedIdentityIDs: slices.Clone(request.IdentityIDs), MovedAssertionIDs: slices.Clone(request.AssertionIDs), CreatedAt: now}
		raw, err = canonical.Marshal(receipt)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO person_splits(operation_id,request_sha256,receipt_json,created_at) VALUES($1,$2,$3,$4)`, request.OperationID, requestHash, raw, now)
		return err
	})
	return receipt, err
}

// UNION deduplicates face-version pairs referenced by assignments and candidates.
const personMergeFaceRevisionSQL = `UPDATE photo_faces SET revision=revision+1 WHERE EXISTS (
 SELECT 1 FROM (
  SELECT face_id,content_version_id FROM photo_faces WHERE assertion_id IN (SELECT assertion_id FROM person_document_assertions WHERE person_id IN ($1,$2))
  UNION
  SELECT e.face_id,e.content_version_id FROM person_candidate_faces e JOIN person_match_candidates c ON c.candidate_id=e.candidate_id WHERE c.suggested_person_id IN ($3,$4)
 ) affected WHERE affected.face_id=photo_faces.face_id AND affected.content_version_id=photo_faces.content_version_id
)`
