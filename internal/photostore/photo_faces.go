package photostore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
)

var ErrPhotoFaceRejectionLimit = errors.New("face already has 1,000 rejected people")

var ErrPhotoFaceLimit = errors.New("photo version already has 1,000 faces or 1,000 depicted people")

// maxPhotoFaceRejections bounds the distinct people rejected for one face.
const maxPhotoFaceRejections = 1000

type photoFaceExistsError struct{}

func (photoFaceExistsError) Error() string {
	return "face ID is already in use with different face details"
}

func (photoFaceExistsError) Is(target error) bool { return target == corestore.ErrExists }

func validatePhotoFace(face processingstore.PhotoFace) error {
	if corestore.ValidateUUIDv4(face.FaceID) != nil || corestore.ValidateUUIDv4(face.ContentVersionID) != nil || face.Revision < 1 ||
		(face.AssertionID != "" && corestore.ValidateUUIDv4(face.AssertionID) != nil) {
		return processingstore.ErrInvalidPhotoFace
	}
	if face.DetectorFingerprint != "" && processingstore.ValidateCatalogSHA256(face.DetectorFingerprint, "detector fingerprint") != nil {
		return processingstore.ErrInvalidPhotoFace
	}
	if face.DetectorFingerprint == "" && (face.Roll != nil || face.Facing != nil || face.EyesOpen != nil || face.Smile != nil) {
		return processingstore.ErrInvalidPhotoFace
	}
	if (document.FaceObservation{Box: face.Box, Roll: face.Roll, Facing: face.Facing, EyesOpen: face.EyesOpen, Smile: face.Smile}).Validate() != nil {
		return processingstore.ErrInvalidPhotoFace
	}
	return corestore.CheckMetadataTime("face created_at", face.CreatedAt)
}

// FacePhotoQuery authorizes retained image or RAW versions through their live photo member.
func (s *Photos) FacePhotoQuery(ctx context.Context, q corestore.MetadataQuerier, versionID string) error {
	if corestore.ValidateUUIDv4(versionID) != nil {
		return processingstore.ErrInvalidPhotoFace
	}
	var assetID, role string
	var node corestore.Node
	err := q.QueryRowContext(ctx, `SELECT member.asset_id,member.role,n.id,n.name,COALESCE(cv.mime_type,'') FROM content_versions cv
 JOIN nodes n ON n.id=cv.node_id
 JOIN photo_files member ON member.node_id=cv.node_id
 JOIN photo_assets a ON a.asset_id=member.asset_id
 WHERE cv.version_id=$1 AND a.kind='photo' AND n.kind='file' AND member.role IN ('image','raw') AND `+processingstore.LiveIncludedDisplayPredicate, versionID).Scan(&assetID, &role, &node.ID, &node.Name, &node.MimeType)
	if errors.Is(err, sql.ErrNoRows) {
		return corestore.ErrNotFound
	}
	if err != nil {
		return err
	}
	if !validFacePhotoNode(role, node) {
		return corestore.ErrNotFound
	}
	_, err = s.photoAssetReadQuery(ctx, q, assetID)
	return err
}

type PhotoFacePerson struct {
	PersonID    string `json:"person_id" format:"uuid"`
	DisplayName string `json:"display_name"`
	State       string `json:"state"`
	// CreatedAt tells apart offered people who share a name.
	CreatedAt string `json:"created_at,omitzero"`
}

type PersonFacePreview struct {
	AssetID          string            `json:"asset_id" format:"uuid"`
	ContentVersionID string            `json:"content_version_id" format:"uuid"`
	GenerationID     string            `json:"generation_id"`
	Rotation         int               `json:"rotation"`
	Box              *document.FaceBox `json:"box,omitzero"`
}

type PersonFacePreviewPage struct {
	Items []PersonFacePreview `json:"items" maxItems:"3"`
}

const rejectedFaceMatchPredicate = `c.reason='face_match' AND c.state='rejected'`

// FaceSuggestionDecided matches an owner's dismissal of a face, or rejection of it for person.
func FaceSuggestionDecided(face, version, person string) string {
	return `EXISTS(SELECT 1 FROM person_match_candidates c JOIN person_candidate_faces rejected ON rejected.candidate_id=c.candidate_id WHERE rejected.face_id=` + face + ` AND rejected.content_version_id=` + version + ` AND ` + rejectedFaceMatchPredicate + ` AND c.occurrence_count=1 AND (c.suggested_person_id IS NULL OR c.suggested_person_id=` + person + `))`
}

// PersonFaceCropOrder chooses a ready crop, then its area and stable IDs.
// The SQL multiplication mirrors document.FaceBox.Area.
const PersonFaceCropOrder = `(g.state='ready' AND g.output_blob_hash IS NOT NULL) DESC,
 face.width*face.height DESC,cv.version_id,face.face_id`

// Only the join spelling differs; compute the fixed fragment once.
var personFacePreviewDisplayPostgres = strings.ReplaceAll(PhotoBrowseDisplayFrom, "CROSS JOIN", "JOIN")

func (s *Photos) personFacePreviewsQuery(hidden bool) string {
	join := "CROSS JOIN"
	if s.PostgresSchema != "" {
		join = "JOIN"
	}
	display := PhotoBrowseDisplayFrom
	if s.PostgresSchema != "" {
		display = personFacePreviewDisplayPostgres
	}
	return `WITH linked AS NOT MATERIALIZED (
 SELECT member.asset_id,boxed_face.face_id
 FROM person_document_assertions assertion
 ` + join + ` content_versions cv ON cv.version_id=assertion.content_version_id
 ` + join + ` nodes source_node ON source_node.id=cv.node_id
 ` + join + ` photo_files member ON member.node_id=source_node.id
  AND ` + CurrentPhotoSourcePredicate("member", "source_node", "cv.version_id") + `
 JOIN persons person ON person.person_id=assertion.person_id AND person.state<>'retired'
 LEFT JOIN photo_faces boxed_face ON boxed_face.assertion_id=assertion.assertion_id
  AND boxed_face.content_version_id=assertion.content_version_id
 WHERE assertion.person_id=$1 AND assertion.role='depicted' AND assertion.action='assert'
 ), linked_assets AS MATERIALIZED (
 SELECT asset_id,MAX(CASE WHEN face_id IS NOT NULL THEN 1 ELSE 0 END) has_box FROM linked GROUP BY asset_id
 ), asset_page AS MATERIALIZED (
 SELECT a.asset_id,COALESCE(pl.sort_key,'') sort_key
 FROM linked_assets CROSS JOIN ` + display + `
 WHERE a.asset_id=linked_assets.asset_id AND ` + PhotoBrowseLiveDisplay + ` AND ` + PhotoVisibilityPredicate(hidden) + `
 ORDER BY linked_assets.has_box DESC,COALESCE(pl.sort_key,'') DESC,a.asset_id ASC LIMIT 3
 ), candidates AS (
 SELECT asset_page.asset_id,cv.version_id,member.rotation,face.x,face.y,face.width,face.height,
 asset_page.sort_key,COALESCE(g.generation_id,'') generation_id,
 CASE WHEN g.state='ready' AND g.output_blob_hash IS NOT NULL THEN 1 ELSE 0 END ready,
 ROW_NUMBER() OVER (PARTITION BY asset_page.asset_id ORDER BY
 (face.width IS NOT NULL) DESC,` + PersonFaceCropOrder + `) crop_rank
 FROM asset_page ` + join + ` photo_files member ON member.asset_id=asset_page.asset_id
 ` + join + ` nodes source_node ON source_node.id=member.node_id
 ` + join + ` content_versions cv ON cv.node_id=source_node.id AND ` + CurrentPhotoSourcePredicate("member", "source_node", "cv.version_id") + `
 ` + join + ` person_document_assertions assertion ON assertion.content_version_id=cv.version_id
  AND assertion.person_id=$1 AND assertion.role='depicted' AND assertion.action='assert'
 LEFT JOIN photo_faces face ON face.assertion_id=assertion.assertion_id AND face.content_version_id=cv.version_id
 LEFT JOIN visual_preview_generations g ON g.content_version_id=cv.version_id AND g.recipe_fingerprint=$2
 )
 SELECT asset_id,version_id,rotation,x,y,width,height,CASE WHEN ready=1 THEN generation_id ELSE '' END
 FROM candidates WHERE crop_rank=1 ORDER BY sort_key DESC,asset_id ASC`
}

// PersonFacePreviews returns up to three exact source versions in timeline order.
func (s *Photos) PersonFacePreviews(ctx context.Context, personID, gridRecipe string, hidden bool) (PersonFacePreviewPage, error) {
	page := PersonFacePreviewPage{Items: []PersonFacePreview{}}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		if hidden {
			if _, err := s.HiddenSession(ctx, tx); err != nil {
				return err
			}
		}
		// Bound the asset page before expanding and ranking its crop candidates.
		rows, err := tx.QueryContext(ctx, s.personFacePreviewsQuery(hidden), personID, gridRecipe)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var preview PersonFacePreview
			var x, y, width, height sql.NullFloat64
			if err := rows.Scan(&preview.AssetID, &preview.ContentVersionID, &preview.Rotation, &x, &y, &width, &height, &preview.GenerationID); err != nil {
				return err
			}
			if width.Valid {
				preview.Box = &document.FaceBox{X: x.Float64, Y: y.Float64, Width: width.Float64, Height: height.Float64}
			}
			page.Items = append(page.Items, preview)
		}
		return rows.Err()
	})
	return page, err
}

// PhotoFacePeople reads faces, assertions, and their people in one snapshot. It
// also returns people marked on any other version, current or earlier, of the
// photo's image or RAW files with no mark decision since, on that file or on the
// requested version.
func (s *Photos) PhotoFacePeople(ctx context.Context, versionID string) ([]processingstore.PhotoFace, []PersonDocumentAssertion, []PhotoFacePerson, []PhotoFacePerson, error) {
	people := make([]PhotoFacePerson, 0)
	var earlier []PhotoFacePerson
	var faces []processingstore.PhotoFace
	assertions := make([]PersonDocumentAssertion, 0)
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		if err := s.FacePhotoQuery(ctx, tx, versionID); err != nil {
			return err
		}
		var err error
		faces, err = processingstore.PhotoFacesQuery(ctx, tx, versionID)
		if err == nil {
			err = s.readFaceDecisionsTx(ctx, tx, faces)
		}
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT a.assertion_id,a.content_version_id,a.person_id,a.role,a.action,a.note,a.recorded_at,a.revision,a.photo_mark,p.display_name,p.state FROM person_document_assertions a JOIN persons p ON p.person_id=a.person_id WHERE a.content_version_id=$1 AND a.role='depicted' AND (a.action='assert' OR EXISTS(SELECT 1 FROM photo_faces f WHERE f.assertion_id=a.assertion_id)) ORDER BY a.person_id,a.assertion_id LIMIT $2`, versionID, document.MaxPhotoRecordsPerVersion+1)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var assertion PersonDocumentAssertion
			var person PhotoFacePerson
			if err := rows.Scan(&assertion.AssertionID, &assertion.ContentVersionID, &assertion.PersonID, &assertion.Role,
				&assertion.Action, &assertion.Note, &assertion.RecordedAt, &assertion.Revision, &assertion.PhotoMark,
				&person.DisplayName, &person.State); err != nil {
				return err
			}
			if len(assertions) == document.MaxPhotoRecordsPerVersion {
				return processingstore.ErrInvalidPhotoFace
			}
			assertions = append(assertions, assertion)
			person.PersonID = assertion.PersonID
			if len(people) == 0 || people[len(people)-1].PersonID != person.PersonID {
				people = append(people, person)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		earlier, err = s.earlierPhotoPeopleTx(ctx, tx, versionID)
		return err
	})
	return faces, assertions, people, earlier, err
}

func (s *Photos) earlierPhotoPeopleTx(ctx context.Context, tx *sql.Tx, versionID string) ([]PhotoFacePerson, error) {
	join := s.PeopleJoin()
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT p.person_id,p.display_name,p.state,p.created_at,p.display_name_folded FROM content_versions shown
 `+join+` nodes viewed ON viewed.id=shown.node_id AND viewed.current_version_id=shown.version_id `+join+` photo_files member ON member.node_id=viewed.id `+join+` photo_files held ON held.asset_id=member.asset_id AND held.role IN ('image','raw')
 `+join+` nodes n ON n.id=held.node_id AND n.trashed_at IS NULL `+join+` content_versions earlier ON earlier.node_id=n.id AND earlier.version_id<>shown.version_id
 `+join+` person_document_assertions a ON a.content_version_id=earlier.version_id AND a.role='depicted' AND a.action='assert' `+join+` persons p ON p.person_id=a.person_id AND p.state<>$1
 WHERE shown.version_id=$2 AND NOT EXISTS(SELECT 1 FROM content_versions later
  `+join+` person_document_assertions decided ON decided.content_version_id=later.version_id AND decided.person_id=a.person_id AND decided.role='depicted'
  WHERE later.version_id=shown.version_id OR later.node_id=earlier.node_id AND later.node_revision>earlier.node_revision)
 ORDER BY p.display_name_folded,p.person_id LIMIT $3`, PersonStateRetired, versionID, document.MaxPhotoRecordsPerVersion)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var people []PhotoFacePerson
	for rows.Next() {
		var person PhotoFacePerson
		var folded string
		if err := rows.Scan(&person.PersonID, &person.DisplayName, &person.State, &person.CreatedAt, &folded); err != nil {
			return nil, err
		}
		people = append(people, person)
	}
	return people, rows.Err()
}

func InsertPhotoFaceTx(ctx context.Context, tx *sql.Tx, face processingstore.PhotoFace) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO photo_faces(face_id,content_version_id,x,y,width,height,revision,assertion_id,created_at,roll,facing,eyes_open,smile,detector_fingerprint) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`, face.FaceID, face.ContentVersionID, face.Box.X, face.Box.Y, face.Box.Width, face.Box.Height, face.Revision, NullableString(face.AssertionID), face.CreatedAt, face.Roll, face.Facing, nullableBoolInt(face.EyesOpen), nullableBoolInt(face.Smile), NullableString(face.DetectorFingerprint))
	return err
}

// assertDepictedPersonTx creates or reuses the shared depicted edge for an active person.
// An existing suppressed edge requires an explicit assertion edit.
func assertDepictedPersonTx(ctx context.Context, tx *sql.Tx, versionID, personID string) (PersonDocumentAssertion, error) {
	resolved, err := ResolveActiveCandidatePersonTx(ctx, tx, personID)
	if err != nil {
		return PersonDocumentAssertion{}, err
	}
	assertion, changed, err := EnsurePersonAssertionTx(ctx, tx, versionID, resolved, "depicted")
	if err == nil && changed {
		err = corestore.InvalidateDocumentPeopleForVersionsTx(ctx, tx, []string{versionID})
	}
	return assertion, err
}

func (s *Photos) CurrentFacePhotoQuery(ctx context.Context, q corestore.MetadataQuerier, versionID string) error {
	var current bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM content_versions v JOIN nodes n ON n.id=v.node_id WHERE v.version_id=$1 AND n.current_version_id=v.version_id)`, versionID).Scan(&current); err != nil {
		return err
	}
	if !current {
		return corestore.ErrNotFound
	}
	return s.FacePhotoQuery(ctx, q, versionID)
}

// CreatePhotoFace records a manual face box, optionally naming its person.
// Repeating a face ID with the same version and box returns the saved face.
func (s *Photos) CreatePhotoFace(ctx context.Context, versionID, faceID string, box document.FaceBox, personID string) (processingstore.PhotoFace, *PersonDocumentAssertion, error) {
	if corestore.ValidateUUIDv4(faceID) != nil || box.Validate() != nil || (personID != "" && corestore.ValidateUUIDv4(personID) != nil) {
		return processingstore.PhotoFace{}, nil, processingstore.ErrInvalidPhotoFace
	}
	var face processingstore.PhotoFace
	var assertion *PersonDocumentAssertion
	err := s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		if err := s.CurrentFacePhotoQuery(ctx, tx, versionID); err != nil {
			return err
		}
		existing, err := processingstore.ScanPhotoFace(tx.QueryRowContext(ctx, `SELECT `+processingstore.PhotoFaceColumns+` FROM photo_faces WHERE face_id=$1`, faceID))
		if err == nil {
			if existing.ContentVersionID != versionID || existing.Box != box {
				return photoFaceExistsError{}
			}
			face, assertion, err = replayPhotoFaceTx(ctx, tx, existing, personID)
			if err == nil {
				items := []processingstore.PhotoFace{face}
				err = s.readFaceDecisionsTx(ctx, tx, items)
				face = items[0]
			}
			return err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM photo_faces WHERE content_version_id=$1`, versionID).Scan(&count); err != nil {
			return err
		}
		if count >= document.MaxPhotoRecordsPerVersion {
			return ErrPhotoFaceLimit
		}
		face = processingstore.PhotoFace{FaceID: faceID, ContentVersionID: versionID, Box: box, Revision: 1, CreatedAt: corestore.NowRFC3339()}
		if personID != "" {
			saved, err := assertDepictedPersonTx(ctx, tx, versionID, personID)
			if err != nil {
				return err
			}
			assertion = &saved
			face.AssertionID = saved.AssertionID
		}
		return InsertPhotoFaceTx(ctx, tx, face)
	})
	return face, assertion, err
}

// replayPhotoFaceTx returns an existing face without changing its decision.
// A named face replays without requiring its person to remain active. Merge
// receipts survive retirement and link an absorbed ID to the saved person.
func replayPhotoFaceTx(ctx context.Context, tx *sql.Tx, existing processingstore.PhotoFace, personID string) (processingstore.PhotoFace, *PersonDocumentAssertion, error) {
	if existing.AssertionID != "" {
		saved, err := PersonAssertionByIDTx(ctx, tx, existing.AssertionID)
		if err != nil {
			return processingstore.PhotoFace{}, nil, err
		}
		if personID != "" && personID != saved.PersonID {
			var merged bool
			if err := tx.QueryRowContext(ctx, `WITH RECURSIVE chain(person_id) AS (
 SELECT survivor_person_id FROM person_merges WHERE absorbed_person_id=$1 UNION SELECT m.survivor_person_id FROM person_merges m JOIN chain c ON m.absorbed_person_id=c.person_id
) SELECT EXISTS(SELECT 1 FROM chain WHERE person_id=$2)`, personID, saved.PersonID).Scan(&merged); err != nil {
				return processingstore.PhotoFace{}, nil, err
			}
			if !merged {
				return processingstore.PhotoFace{}, nil, photoFaceExistsError{}
			}
		}
		return existing, &saved, nil
	}
	if personID == "" {
		return existing, nil, nil
	}
	return processingstore.PhotoFace{}, nil, photoFaceExistsError{}
}

// MarkPersonInPhoto records a depicted edge without an invented face box.
func (s *Photos) MarkPersonInPhoto(ctx context.Context, versionID, personID, personName string) (PersonDocumentAssertion, error) {
	if personID == "" || (personName != "" && !ValidPersonName(personName)) {
		return PersonDocumentAssertion{}, processingstore.ErrInvalidPhotoFace
	}
	if personID != "" && corestore.ValidateUUIDv4(personID) != nil {
		return PersonDocumentAssertion{}, ErrInvalidPerson
	}
	var assertion PersonDocumentAssertion
	err := s.WithLogicalTx(ctx, func(tx *sql.Tx) error {
		if err := s.CurrentFacePhotoQuery(ctx, tx, versionID); err != nil {
			return err
		}
		if personName != "" {
			var name, state string
			err := tx.QueryRowContext(ctx, `SELECT display_name,state FROM persons WHERE person_id=$1`, personID).Scan(&name, &state)
			if errors.Is(err, sql.ErrNoRows) {
				_, err = s.createPersonWithIDTx(ctx, tx, personID, personName, "operator")
			} else if err == nil {
				if state == PersonStateRetired {
					return corestore.ErrNotFound
				}
				if name != personName {
					return processingstore.ErrInvalidPhotoFace
				}
			}
			if err != nil {
				return err
			}
		}
		var err error
		assertion, err = assertDepictedPersonTx(ctx, tx, versionID, personID)
		if err == nil && !assertion.PhotoMark {
			_, err = tx.ExecContext(ctx, `UPDATE person_document_assertions SET photo_mark=1,revision=revision+1 WHERE assertion_id=$1`, assertion.AssertionID)
			if err == nil {
				assertion.PhotoMark = true
				assertion.Revision++
				err = corestore.InvalidateDocumentPeopleForVersionsTx(ctx, tx, []string{versionID})
			}
		}
		return err
	})
	return assertion, err
}

func validatePhotoFaceReferences(ctx context.Context, q corestore.MetadataQuerier) error {
	var invalid bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM photo_faces f LEFT JOIN content_versions v ON v.version_id=f.content_version_id LEFT JOIN person_document_assertions a ON a.assertion_id=f.assertion_id WHERE v.version_id IS NULL OR (f.assertion_id IS NOT NULL AND (a.assertion_id IS NULL OR NOT (a.content_version_id=f.content_version_id AND a.role='depicted'))))
 OR EXISTS(SELECT 1 FROM person_document_assertions a WHERE a.role='depicted' AND (a.action<>'withdrawn' OR EXISTS(SELECT 1 FROM photo_faces f WHERE f.assertion_id=a.assertion_id)) GROUP BY a.content_version_id HAVING COUNT(*)>$1)
 OR EXISTS(SELECT 1 FROM photo_faces GROUP BY content_version_id HAVING COUNT(*)>$2)`, document.MaxPhotoRecordsPerVersion, document.MaxPhotoRecordsPerVersion).Scan(&invalid)
	if err != nil {
		return fmt.Errorf("checking face references: %w", err)
	}
	if invalid {
		return processingstore.ErrInvalidPhotoFace
	}
	return nil
}

func RequirePhotoAssertionCapacity(ctx context.Context, q corestore.MetadataQuerier, versionID, role, existingAssertionID string) error {
	if role != "depicted" {
		return nil
	}
	count, err := photoAssertionCount(ctx, q, versionID, existingAssertionID)
	if err != nil {
		return err
	}
	if count >= document.MaxPhotoRecordsPerVersion {
		return ErrPhotoFaceLimit
	}
	return nil
}

func validFacePhotoNode(role string, node corestore.Node) bool {
	facts := PhotoFactsOf(node)
	return validatePhotoFileForAsset(PhotoKindPhoto, role, facts) == nil && (role != PhotoRoleRAW || facts.MediaType == "" || facts.MediaType == "application/octet-stream" || isPhotoCameraRawMedia(facts.MediaType))
}

func photoAssertionCount(ctx context.Context, q corestore.MetadataQuerier, versionID, existingAssertionID string) (int, error) {
	var count int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM person_document_assertions a WHERE a.content_version_id=$1 AND a.role='depicted' AND a.assertion_id<>$2 AND (a.action<>'withdrawn' OR EXISTS(SELECT 1 FROM photo_faces f WHERE f.assertion_id=a.assertion_id))`, versionID, existingAssertionID).Scan(&count)
	return count, err
}

// nullableBoolInt preserves unknown detector observations separately from false.
func nullableBoolInt(value *bool) *int {
	if value == nil {
		return nil
	}
	return new(corestore.BoolInt(*value))
}

// FacePhotoPreviewSource authorizes the exact current source of a visible face.
func (s *Photos) FacePhotoPreviewSource(ctx context.Context, assetID, versionID, faceID string) error {
	return s.WithReadTx(ctx, func(tx *sql.Tx) error { return s.facePhotoPreviewSourceTx(ctx, tx, assetID, versionID, faceID) })
}

func (s *Photos) facePhotoPreviewSourceTx(ctx context.Context, tx *sql.Tx, assetID, versionID, faceID string) error {
	if corestore.ValidateUUIDv4(assetID) != nil || corestore.ValidateUUIDv4(faceID) != nil {
		return corestore.ErrNotFound
	}
	if err := s.CurrentFacePhotoQuery(ctx, tx, versionID); err != nil {
		return err
	}
	var found bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM photo_faces face JOIN content_versions v ON v.version_id=face.content_version_id JOIN photo_files f ON f.node_id=v.node_id WHERE face.face_id=$1 AND face.content_version_id=$2 AND f.asset_id=$3)`, faceID, versionID, assetID).Scan(&found)
	if err != nil {
		return err
	}
	if !found {
		return corestore.ErrNotFound
	}
	return nil
}
