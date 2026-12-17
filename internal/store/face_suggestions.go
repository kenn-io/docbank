package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/docbank/document"
)

type FaceSuggestionFace struct {
	PhotoFace

	PersonID        string             `json:"person_id,omitzero"`
	PersonName      string             `json:"person_name,omitzero"`
	PhotoRecordedAt string             `json:"photo_recorded_at"`
	Preview         *PersonFacePreview `json:"preview"`
	Hidden          bool               `json:"hidden"`
	MatchingAssetID string             `json:"-"`
}
type FaceSuggestionSet struct {
	Set   EmbeddingSetRecord
	Faces []FaceSuggestionFace
}

func (s *Store) faceSuggestionInputsTx(ctx context.Context, tx *sql.Tx, faceID, candidates, versionFilter string, args []any) ([]FaceSuggestionSet, error) {
	d := metadataJSONDialect{s.postgresSchema != ""}
	versions := `SELECT h.content_version_id FROM embedding_heads h WHERE h.input_kind='face'`
	if versionFilter != "" {
		versions += ` AND (` + versionFilter + `)`
	}
	if faceID != "" {
		namedPeople := ""
		if candidates != "" {
			namedPeople = " AND pa.person_id IN (SELECT persons.person_id FROM persons WHERE " + candidates + "persons.state<>'retired')"
		}
		versions += ` AND (EXISTS(SELECT 1 FROM photo_faces named JOIN person_document_assertions pa ON pa.assertion_id=named.assertion_id AND pa.action='assert' JOIN persons p ON p.person_id=pa.person_id AND p.state<>'retired' WHERE named.content_version_id=h.content_version_id` + namedPeople + `) OR h.content_version_id=(SELECT content_version_id FROM photo_faces WHERE face_id=$` + strconv.Itoa(len(args)+1) + `))`
		args = append(args, faceID)
	}
	ids, err := stringColumnTx(ctx, tx, "face vector heads", `SELECT h.embedding_set_id FROM embedding_heads h JOIN embedding_sets es ON es.embedding_set_id=h.embedding_set_id WHERE h.input_kind='face' AND h.content_version_id IN (`+versions+`) ORDER BY h.embedding_set_id`, args...)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+photoFaceColumns+` FROM photo_faces WHERE content_version_id IN (`+versions+`) ORDER BY face_id`, args...)
	if err != nil {
		return nil, err
	}
	defer func(rows *sql.Rows) { _ = rows.Close() }(rows)
	var faces []PhotoFace
	for rows.Next() {
		face, err := scanPhotoFace(rows)
		if err != nil {
			return nil, err
		}
		faces = append(faces, face)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.readFaceDecisionsQuery(ctx, tx, faces, ` AND f.content_version_id IN (`+versions+`)`, args...); err != nil {
		return nil, err
	}
	metadata := map[string]FaceSuggestionFace{}
	rows, err = tx.QueryContext(ctx, `SELECT f.face_id,v.recorded_at,COALESCE(p.person_id,''),COALESCE(p.display_name,''),a.hidden_at IS NOT NULL,member.asset_id FROM photo_faces f JOIN content_versions v ON v.version_id=f.content_version_id JOIN photo_files member ON member.node_id=v.node_id JOIN photo_assets a ON a.asset_id=member.asset_id LEFT JOIN person_document_assertions assertion ON assertion.assertion_id=f.assertion_id AND assertion.action='assert' LEFT JOIN persons p ON p.person_id=assertion.person_id AND p.state<>'retired' WHERE f.content_version_id IN (`+versions+`) ORDER BY f.face_id`, args...)
	if err != nil {
		return nil, err
	}
	defer func(rows *sql.Rows) { _ = rows.Close() }(rows)
	for rows.Next() {
		var face FaceSuggestionFace
		if err := rows.Scan(&face.FaceID, &face.PhotoRecordedAt, &face.PersonID, &face.PersonName, &face.Hidden, &face.MatchingAssetID); err != nil {
			return nil, err
		}
		metadata[face.FaceID] = face
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	byVersion := map[string][]PhotoFace{}
	for _, face := range faces {
		f := metadata[face.FaceID]
		f.PhotoFace = face
		metadata[face.FaceID] = f
		byVersion[face.ContentVersionID] = append(byVersion[face.ContentVersionID], face)
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	quality, err := document.CurrentPhotoQualityFingerprints()
	if err != nil {
		return nil, err
	}
	records, err := loadEmbeddingSetsTx(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	type eligibility struct{ attached, live bool }
	eligible := map[string]eligibility{}
	err = queryRows(ctx, tx, `SELECT es.embedding_set_id,`+embeddingAttachmentEligibilitySQL("es.content_version_id", "es.profile_fingerprint", "g.attachment_id")+`,EXISTS(SELECT 1 FROM content_versions v JOIN nodes n ON n.id=v.node_id JOIN photo_files f ON f.node_id=n.id JOIN photo_assets a ON a.asset_id=f.asset_id WHERE v.version_id=es.content_version_id AND n.current_version_id=v.version_id AND `+liveFaceEmbeddingSourcePredicate+`)
 FROM embedding_sets es JOIN embedding_input_generations g ON g.generation_id=es.input_generation_id WHERE es.embedding_set_id IN (SELECT value FROM `+d.arrayValues("$1")+`)`, []any{string(encoded)}, func(rows *sql.Rows) error {
		var id string
		var e eligibility
		if err := rows.Scan(&id, &e.attached, &e.live); err != nil {
			return err
		}
		eligible[id] = e
		return nil
	})
	if err != nil {
		return nil, err
	}
	result := make([]FaceSuggestionSet, 0, len(ids))
	for _, id := range ids {
		r, ok := records[id]
		if !ok {
			continue
		}
		g := r.InputGeneration
		e := eligible[id]
		if err := validateEmbeddingSetRecord(r); err != nil {
			return nil, err
		}
		if !e.live {
			continue
		}
		if err := validateFaceEmbeddingGeneration(g, r.BindingID); err != nil {
			return nil, err
		}
		if e.attached {
			item := FaceSuggestionSet{Set: r}
			for _, face := range byVersion[r.ContentVersionID] {
				item.Faces = append(item.Faces, metadata[face.FaceID])
			}
			result = append(result, item)
		}
	}
	versionIDs := make([]string, 0, len(result))
	for _, item := range result {
		versionIDs = append(versionIDs, item.Set.ContentVersionID)
	}
	encoded, err = json.Marshal(versionIDs)
	if err != nil {
		return nil, err
	}
	previewRows, err := tx.QueryContext(ctx, `SELECT `+visualPreviewGenerationColumns+` FROM visual_preview_generations WHERE recipe_fingerprint=$1 AND content_version_id IN (SELECT value FROM `+d.arrayValues("$2")+`)`, quality.GridRecipe, string(encoded))
	if err != nil {
		return nil, err
	}
	defer func() { _ = previewRows.Close() }()
	previews := map[string]VisualPreviewGeneration{}
	for previewRows.Next() {
		preview, err := scanVisualPreviewGeneration(previewRows)
		if err != nil {
			return nil, err
		}
		previews[preview.ContentVersionID] = preview
	}
	if err := previewRows.Err(); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(result, func(item FaceSuggestionSet) bool {
		preview, found := previews[item.Set.ContentVersionID]
		return !found || !faceEmbeddingPreviewCurrent(item.Set.InputGeneration, byVersion[item.Set.ContentVersionID], preview)
	}), nil
}

// ReplaceFaceSuggestions opens new groups and leaves every existing candidate's decision alone.
// The captured input signature fences publication and queue admission in one transaction.
func (s *Store) ReplaceFaceSuggestions(ctx context.Context, captured FaceMatchingSnapshot, candidates []PersonMatchCandidate) error {
	return s.withLogicalTx(ctx, func(tx *sql.Tx) error {
		snapshot, err := s.faceMatchingInputsTx(ctx, tx)
		if err != nil {
			return err
		}
		versions := make(map[string]bool, len(captured.Sets))
		for _, item := range captured.Sets {
			versions[item.Set.ContentVersionID] = true
		}
		signature, err := snapshot.signature(versions)
		if err != nil {
			return err
		}
		if signature != captured.Signature {
			return ErrStaleRevision
		}
		for _, c := range candidates {
			opened, retained, err := s.retainPersonCandidate(ctx, tx, c, false)
			if errors.Is(err, ErrPersonRetired) || errors.Is(err, ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if !retained {
				break
			}
			if opened.State == "linked" {
				var named bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM person_candidate_faces e JOIN photo_faces f ON f.face_id=e.face_id AND f.content_version_id=e.content_version_id WHERE e.candidate_id=$1 AND f.assertion_id IS NOT NULL)`, opened.CandidateID).Scan(&named); err != nil {
					return err
				}
				if named {
					continue
				}
			}
			if opened.State == "superseded" || opened.State == "linked" {
				_, full, err := s.openPersonCandidateCount(ctx, tx)
				if err != nil {
					return err
				}
				if full {
					break
				}
				if _, err := tx.ExecContext(ctx, `UPDATE person_match_candidates SET state='open',decided_at=NULL,decided_person_id=NULL,revision=revision+1 WHERE candidate_id=$1`, opened.CandidateID); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

type FaceCandidate struct {
	CandidateID       string               `json:"candidate_id"`
	DisplayName       string               `json:"display_name"`
	SuggestedPersonID string               `json:"suggested_person_id,omitzero"`
	Revision          int64                `json:"revision"`
	Faces             []FaceSuggestionFace `json:"faces"`
}

// faceCandidatePhotoCountSQL counts reviewable assets without applying Hidden
// authorization or depending on embedding payloads.
func faceCandidatePhotoCountSQL() string {
	return `(SELECT COUNT(*) FROM (SELECT DISTINCT a.asset_id FROM person_candidate_faces e JOIN photo_faces f ON f.face_id=e.face_id AND f.content_version_id=e.content_version_id JOIN content_versions cv ON cv.version_id=f.content_version_id JOIN nodes n ON n.id=cv.node_id JOIN photo_files pf ON pf.node_id=n.id JOIN photo_assets a ON a.asset_id=pf.asset_id WHERE e.candidate_id=person_match_candidates.candidate_id AND f.assertion_id IS NULL AND a.kind='photo' AND a.excluded_at IS NULL AND ` + currentPhotoSourcePredicate("pf", "n", "f.content_version_id") + ` AND NOT ` + faceSuggestionDecided("f.face_id", "f.content_version_id", "person_match_candidates.suggested_person_id") + ` LIMIT 3) eligible_photos)`
}

// FaceSuggestionQueueFull frees obsolete unnamed cards only when admission is
// blocked. Eligible cards, decisions and cards a face decision receipt can undo
// remain untouched.
func (s *Store) FaceSuggestionQueueFull(ctx context.Context) (full bool, err error) {
	var obsolete []string
	err = s.withReadTx(ctx, func(tx *sql.Tx) (err error) {
		if _, full, err = s.openPersonCandidateCount(ctx, tx); err != nil || !full {
			return err
		}
		obsolete, err = s.obsoleteFaceCandidatesTx(ctx, tx)
		return err
	})
	if err != nil || !full || len(obsolete) == 0 {
		return full, err
	}
	err = s.withLogicalTx(ctx, func(tx *sql.Tx) (err error) {
		if _, full, err = s.openPersonCandidateCount(ctx, tx); err != nil || !full {
			return err
		}
		if err = s.supersedeObsoleteFaceCandidatesTx(ctx, tx); err != nil {
			return err
		}
		_, full, err = s.openPersonCandidateCount(ctx, tx)
		return err
	})
	return full, err
}

// obsoleteFaceCandidatesTx lists open unnamed cards below three photos that no
// face decision receipt can undo. One pass decodes the raw receipts in Go on both
// engines, so imported and escaped evidence needs no stored projection, and only
// obsolete IDs are held in memory.
func (s *Store) obsoleteFaceCandidatesTx(ctx context.Context, tx *sql.Tx) ([]string, error) {
	obsolete, err := stringColumnTx(ctx, tx, "obsolete face candidates", `SELECT candidate_id FROM person_match_candidates WHERE state='open' AND reason='face_match' AND suggested_person_id IS NULL AND `+faceCandidatePhotoCountSQL()+` < 3 ORDER BY candidate_id`)
	if err != nil || len(obsolete) == 0 {
		return nil, err
	}
	unprotected := make(map[string]bool, len(obsolete))
	for _, id := range obsolete {
		unprotected[id] = true
	}
	rows, err := tx.QueryContext(ctx, `SELECT receipt_id,before_json,after_json FROM photo_change_receipts WHERE operation='face_decision'`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		var before, after []byte
		if err := rows.Scan(&id, &before, &after); err != nil {
			return nil, err
		}
		receipt, err := decodeFaceDecisionReceipt(before, after, id)
		if err != nil {
			return nil, err
		}
		for _, c := range receipt.After.Candidates {
			delete(unprotected, c.CandidateID)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(obsolete, func(id string) bool { return !unprotected[id] }), nil
}

// supersedeObsoleteFaceCandidatesTx recomputes the set inside the write
// transaction, so a card an undo receipt now protects is never superseded.
func (s *Store) supersedeObsoleteFaceCandidatesTx(ctx context.Context, tx *sql.Tx) error {
	obsolete, err := s.obsoleteFaceCandidatesTx(ctx, tx)
	if err != nil || len(obsolete) == 0 {
		return err
	}
	encoded, err := stringListJSON(obsolete)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE person_match_candidates SET state='superseded',decided_at=NULL,decided_person_id=NULL,revision=revision+1 WHERE state='open' AND candidate_id IN (SELECT value FROM `+(metadataJSONDialect{s.postgresSchema != ""}).arrayValues("$1")+`)`, encoded)
	return err
}

func (s *Store) FaceCandidates(ctx context.Context, reader RenditionBlobReader, limit, offset int) ([]FaceCandidate, int64, error) {
	if limit < 1 || limit > 250 || offset < 0 || offset > 10000 {
		return nil, 0, ErrInvalidPerson
	}
	result := []FaceCandidate{}
	var total int64
	err := s.withReadTx(ctx, func(tx *sql.Tx) error {
		visible, err := s.personCandidateVisibility(ctx, tx)
		if err != nil {
			return err
		}
		_, hiddenErr := s.hiddenSession(ctx, tx)
		if hiddenErr != nil && !errors.Is(hiddenErr, ErrHiddenLocked) {
			return hiddenErr
		}
		hideLocked := hiddenErr != nil
		visible += ` AND (suggested_person_id IS NULL OR EXISTS(SELECT 1 FROM persons candidate_person WHERE candidate_person.person_id=COALESCE((SELECT surviving_person_id FROM person_aliases WHERE retired_person_id=person_match_candidates.suggested_person_id),person_match_candidates.suggested_person_id) AND candidate_person.state<>'retired' AND ` + personVisibleSQL("candidate_person.person_id", 1) + `))`
		locked := 0
		if hideLocked {
			locked = 1
		}
		args := []any{1, locked}
		// Mirror hasThreePhotos: count distinct live photo assets, not file members.
		visible += ` AND ` + faceCandidatePhotoCountSQL() + ` >= CASE WHEN person_match_candidates.suggested_person_id IS NULL THEN 3 ELSE 1 END`
		ids, err := stringColumnTx(ctx, tx, "face candidates", `SELECT candidate_id FROM person_match_candidates WHERE state='open' AND reason='face_match' AND `+visible+` ORDER BY created_at,candidate_id`, args...)
		if err != nil {
			return err
		}
		allowed, err := s.authorizedFaceCandidatesTx(ctx, tx, reader, ids)
		if err != nil {
			return err
		}
		ids = slices.DeleteFunc(ids, func(id string) bool { return !allowed[id] })
		total = int64(len(ids))
		start := min(offset, len(ids))
		ids = ids[start:min(start+limit, len(ids))]
		quality, err := document.CurrentPhotoQualityFingerprints()
		if err != nil {
			return err
		}
		for _, id := range ids {
			c, err := personCandidateByIDTx(ctx, tx, id)
			if err != nil {
				return err
			}
			item := FaceCandidate{CandidateID: c.CandidateID, DisplayName: c.DisplayName, SuggestedPersonID: c.SuggestedPersonID, Revision: c.Revision, Faces: []FaceSuggestionFace{}}
			if c.SuggestedPersonID != "" {
				item.SuggestedPersonID, err = resolveActiveCandidatePersonTx(ctx, tx, c.SuggestedPersonID)
				if err != nil {
					return err
				}
				if err := tx.QueryRowContext(ctx, `SELECT display_name FROM persons WHERE person_id=$1`, item.SuggestedPersonID).Scan(&item.DisplayName); err != nil {
					return err
				}
			}
			occurrences, err := decodeStoredCandidateEvidence(c.Evidence)
			if err != nil {
				return err
			}
			for _, o := range occurrences {
				if err := s.currentFacePhotoQuery(ctx, tx, o.ContentVersionID); errors.Is(err, ErrNotFound) {
					continue
				} else if err != nil {
					return err
				}
				f, err := scanPhotoFace(tx.QueryRowContext(ctx, `SELECT `+photoFaceColumns+` FROM photo_faces WHERE face_id=$1 AND content_version_id=$2`, o.EvidenceID, o.ContentVersionID))
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				if err != nil {
					return err
				}
				decisionFaces := []PhotoFace{f}
				if err := s.readFaceDecisionsTx(ctx, tx, decisionFaces); err != nil {
					return err
				}
				f = decisionFaces[0]
				if f.Dismissed || slices.Contains(f.RejectedPersonIDs, c.SuggestedPersonID) {
					continue
				}
				if f.AssertionID != "" {
					continue
				}
				face := FaceSuggestionFace{PhotoFace: f, Preview: &PersonFacePreview{ContentVersionID: o.ContentVersionID, Box: new(f.Box)}}
				if err := tx.QueryRowContext(ctx, `SELECT cv.recorded_at,pf.asset_id,pf.rotation,(a.hidden_at IS NOT NULL) FROM content_versions cv JOIN photo_files pf ON pf.node_id=cv.node_id JOIN photo_assets a ON a.asset_id=pf.asset_id WHERE cv.version_id=$1`, o.ContentVersionID).Scan(&face.PhotoRecordedAt, &face.Preview.AssetID, &face.Preview.Rotation, &face.Hidden); err != nil {
					return err
				}
				preview, err := visualPreviewGenerationByRecipeTx(ctx, tx, o.ContentVersionID, quality.GridRecipe)
				if err == nil {
					face.Preview.GenerationID = preview.GenerationID
				} else if !errors.Is(err, ErrNotFound) {
					return err
				}
				item.Faces = append(item.Faces, face)
			}
			slices.SortFunc(item.Faces, func(a, b FaceSuggestionFace) int {
				if item.SuggestedPersonID == "" {
					if order := cmp.Compare(b.Box.Area(), a.Box.Area()); order != 0 {
						return order
					}
				}
				if a.PhotoRecordedAt < b.PhotoRecordedAt {
					return -1
				}
				if a.PhotoRecordedAt > b.PhotoRecordedAt {
					return 1
				}
				return strings.Compare(a.FaceID, b.FaceID)
			})
			result = append(result, item)
		}
		return nil
	})
	return result, total, err
}

// NewFaceCandidate retains the canonical face evidence within the existing bound.
func NewFaceCandidate(faces []FaceSuggestionFace, person, name string) (PersonMatchCandidate, error) {
	occurrences := make([]PersonCandidateOccurrence, len(faces))
	for i, f := range faces {
		occurrences[i] = PersonCandidateOccurrence{ContentVersionID: f.ContentVersionID, Role: "depicted", EvidenceKind: "face", EvidenceID: f.FaceID}
	}
	if len(occurrences) == 0 {
		return PersonMatchCandidate{}, ErrInvalidPhotoFace
	}
	raw, err := json.Marshal(occurrences)
	if err != nil {
		return PersonMatchCandidate{}, err
	}
	if name == "" {
		name = "Unnamed person"
	}
	return PersonMatchCandidate{ActorKey: "face:" + occurrences[0].EvidenceID, DisplayName: name, SuggestedPersonID: person, Reason: personCandidateReasonFaceMatch, Evidence: raw, OccurrenceCount: int64(len(occurrences))}, nil
}
