package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/vaultrecord"
)

const (
	photoSuggestionAccepted  = "accepted"
	photoSuggestionDismissed = "dismissed"
)

var (
	ErrInvalidPhotoDescriptionResult  = errors.New("invalid photo description result")
	ErrInvalidPhotoSuggestionResponse = errors.New("invalid photo suggestion response")
	ErrPhotoSuggestionConflict        = errors.New("photo suggestion field is no longer pending")
)

// PhotoSuggestion holds pending description fields or a rotation correction.
// Rotation proposals use the content version as their transient ID.
type PhotoSuggestion struct {
	Rotation         *int                      `json:"rotation,omitempty" enum:"90,180,270"`
	RotationSource   string                    `json:"rotation_source,omitempty"`
	AssetID          string                    `json:"asset_id"`
	AssetRevision    int64                     `json:"asset_revision"`
	SourceRevision   int64                     `json:"source_revision"`
	NodeRevision     int64                     `json:"node_revision"`
	AuthoredReceipt  *PhotoAuthoredReceipt     `json:"authored_receipt,omitempty"`
	ID               string                    `json:"suggestion_id"`
	ContentVersionID string                    `json:"content_version_id"`
	Target           string                    `json:"target"`
	Value            document.PhotoDescription `json:"value"`
}

// photoRotationConfirmedSQL reports whether the owner confirmed the rotation
// of the photo that suggestion row s describes.
var photoRotationConfirmedSQL = `EXISTS(SELECT 1 FROM content_versions v JOIN photo_files f ON f.node_id=v.node_id WHERE v.version_id=s.content_version_id AND (f.confirmed_fields & ` + fmt.Sprint(vaultrecord.PhotoConfirmedRotation) + `)<>0)`

// photoSuggestionSettledSQL keeps automatic work settled once a row exists.
// Explicit work refreshes unresolved rotation or dismissed text. Restored pending
// fields still regenerate unless this producer was dismissed on that version.
// A restored row with dismissed or settled text waits only for rotation, so it
// settles once the owner confirms the rotation.
func photoSuggestionSettledSQL(version, producer string, explicit bool) string {
	filter := ""
	if explicit {
		filter = ` AND (s.producer_fingerprint=` + producer + ` OR (s.dismissed=0 AND ` + photoRotationConfirmedSQL + `))`
	}
	return `(EXISTS(SELECT 1 FROM photo_suggestions s WHERE s.content_version_id=` + version + filter + `)
 AND (NOT EXISTS(SELECT 1 FROM photo_suggestions s WHERE s.content_version_id=` + version + ` AND s.awaiting<>0 AND NOT ((s.dismissed<>0 OR s.text_settled<>0) AND ` + photoRotationConfirmedSQL + `))
  OR EXISTS(SELECT 1 FROM photo_suggestions s WHERE s.content_version_id=` + version + ` AND s.dismissed<>0 AND s.awaiting=0 AND s.producer_fingerprint=` + producer + `)))`
}

// photoDescriptionEligibility is the rule for a query that has joined the
// version's current node, display file, and asset.
const photoDescriptionEligibility = `a.kind='photo' AND ` + liveIncludedDisplayPredicate + ` AND a.hidden_at IS NULL`

func photoDescriptionEligibleTx(ctx context.Context, q metadataQuerier, versionID string) (bool, error) {
	var eligible bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM content_versions v JOIN nodes n ON n.id=v.node_id JOIN photo_files f ON f.node_id=n.id JOIN photo_assets a ON a.asset_id=f.asset_id WHERE v.version_id=$1 AND n.current_version_id=v.version_id AND a.display_file_id=f.file_id AND `+photoDescriptionEligibility+`)`, versionID).Scan(&eligible)
	return eligible, err
}

// PhotoDescriptionEligible reports whether the version is a visible, included display photo.
func (s *Store) PhotoDescriptionEligible(ctx context.Context, versionID string) (bool, error) {
	return photoDescriptionEligibleTx(ctx, s.db, versionID)
}

// photoDescriptionSettled reports whether no description is wanted for the
// version from producer. Explicit applies the explicit-start predicate.
func (s *Store) photoDescriptionSettled(ctx context.Context, versionID, producer string, explicit bool) (bool, error) {
	return photoDescriptionSettledTx(ctx, s.db, versionID, producer, explicit)
}

func photoDescriptionSettledTx(ctx context.Context, q metadataQuerier, versionID, producer string, explicit bool) (bool, error) {
	var settled bool
	err := q.QueryRowContext(ctx, `SELECT `+photoSuggestionSettledSQL("$1", "$2", explicit), versionID, producer).Scan(&settled)
	return settled, err
}

// dropOwnedPhotoFieldsTx clears the caption equal to the authored caption and
// the tags already assigned to the version's photo. It reports false when the
// version has no photo file.
func dropOwnedPhotoFieldsTx(ctx context.Context, q metadataQuerier, version string, description *document.PhotoDescription) (bool, error) {
	var authored string
	if err := q.QueryRowContext(ctx, `SELECT f.caption FROM content_versions v JOIN photo_files f ON f.node_id=v.node_id WHERE v.version_id=$1`, version).Scan(&authored); errors.Is(err, sql.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	var assigned []string
	if err := queryRows(ctx, q, `SELECT t.name FROM content_versions v JOIN node_tags nt ON nt.node_id=v.node_id JOIN tags t ON t.id=nt.tag_id WHERE v.version_id=$1`, []any{version}, func(rows *sql.Rows) error {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		assigned = append(assigned, name)
		return nil
	}); err != nil {
		return false, err
	}
	if description.Caption == authored {
		description.Caption = ""
	}
	description.Tags = slices.DeleteFunc(description.Tags, func(tag string) bool { return slices.Contains(assigned, tag) })
	return true, nil
}

// publishPhotoSuggestionTx records the latest provider rotation and fills
// unsettled description fields. Authored values and restored decisions stay
// resolved. The description is already normalized.
func publishPhotoSuggestionTx(ctx context.Context, tx *sql.Tx, version, producer string, explicit bool, description document.PhotoDescription, at time.Time) error {
	// A new provider result replaces its previous orientation answer, including
	// uncertainty or an upright answer, without reopening settled caption work.
	if _, err := tx.ExecContext(ctx, `UPDATE photo_suggestions SET rotation=NULL WHERE content_version_id=$1`, version); err != nil {
		return err
	}
	// Explicit work can replace another producer's dismissal. Pending or
	// accepted text stays settled even when admission allowed a rotation refresh.
	textSettled := photoSuggestionSettledSQL("$1", "$2", false)
	if explicit {
		textSettled += ` AND EXISTS(SELECT 1 FROM photo_suggestions s WHERE s.content_version_id=$1 AND (s.dismissed=0 OR s.producer_fingerprint=$2))`
	}
	var settled bool
	if err := tx.QueryRowContext(ctx, `SELECT `+textSettled, version, producer).Scan(&settled); err != nil || settled {
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE photo_suggestions SET rotation=$1 WHERE id=(SELECT id FROM photo_suggestions WHERE content_version_id=$2 ORDER BY created_at DESC,id DESC LIMIT 1)`, description.Rotation, version)
		return err
	}
	if ok, err := dropOwnedPhotoFieldsTx(ctx, tx, version, &description); err != nil || !ok {
		return err
	}
	var awaiting int64
	var captionResolved, dismissed, settledText bool
	var resolvedJSON, owner string
	err := tx.QueryRowContext(ctx, `SELECT id,caption_resolved,dismissed,text_settled,resolved_tags_json,producer_fingerprint FROM photo_suggestions WHERE content_version_id=$1 AND awaiting<>0 ORDER BY producer_fingerprint=$2 DESC,id LIMIT 1`, version, producer).Scan(&awaiting, &captionResolved, &dismissed, &settledText, &resolvedJSON, &owner)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if dismissed && explicit && owner != producer {
		// An explicit request replaces another producer's restored dismissal.
		// That dismissal stays settled with its producer, and the reply becomes
		// a new suggestion, as it would before a backup.
		if _, err := tx.ExecContext(ctx, `UPDATE photo_suggestions SET awaiting=0 WHERE id=$1`, awaiting); err != nil {
			return err
		}
		awaiting, dismissed, captionResolved, resolvedJSON = 0, false, false, ""
	}
	var resolved []string
	if resolvedJSON != "" {
		if err := json.Unmarshal([]byte(resolvedJSON), &resolved); err != nil {
			return err
		}
	}
	if dismissed || settledText {
		description.Caption, description.Tags, description.VisibleText = "", []string{}, ""
	}
	if captionResolved {
		description.Caption = ""
	}
	description.Tags = slices.DeleteFunc(description.Tags, func(tag string) bool { return slices.Contains(resolved, tag) })
	tags, err := json.Marshal(description.Tags)
	if err != nil {
		return err
	}
	if awaiting != 0 {
		// Rotation-only regeneration preserves the original text producer.
		// Otherwise the regenerated text supersedes that producer's older row
		// while retaining the owner's restored decisions.
		if !dismissed && !settledText {
			owner = producer
			if _, err := tx.ExecContext(ctx, `DELETE FROM photo_suggestions WHERE content_version_id=$1 AND producer_fingerprint=$2 AND id<>$3`, version, producer, awaiting); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE photo_suggestions SET producer_fingerprint=$1,caption=$2,tags_json=$3,visible_text=$4,rotation=$5,awaiting=0 WHERE id=$6`, owner, description.Caption, string(tags), description.VisibleText, description.Rotation, awaiting)
	} else {
		var id string
		id, err = newUUIDv4()
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO photo_suggestions(suggestion_id,content_version_id,producer_fingerprint,caption,tags_json,visible_text,rotation,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, id, version, producer, description.Caption, string(tags), description.VisibleText, description.Rotation, at.UTC().Format(timestampLayout))
	}
	if err != nil || description.Caption == "" && len(description.Tags) == 0 && description.VisibleText == "" {
		return err
	}
	return recordProcessedTx(ctx, tx, version, "")
}

// normalizePhotoDescription gives tags their stored NFC identity and drops duplicates.
func normalizePhotoDescription(description document.PhotoDescription) (document.PhotoDescription, error) {
	normalized := make([]string, 0, len(description.Tags))
	for _, name := range description.Tags {
		name, err := vaultrecord.NormalizeTagName(name)
		if err != nil {
			return description, err
		}
		if !slices.Contains(normalized, name) {
			normalized = append(normalized, name)
		}
	}
	description.Tags = normalized
	return description, document.ValidatePhotoDescription(description)
}

// PhotoSuggestionResponse accepts selected pending fields or dismisses the rest.
type PhotoSuggestionResponse struct {
	AssetID        string   `json:"asset_id"`
	AssetRevision  int64    `json:"asset_revision"`
	SourceRevision int64    `json:"source_revision"`
	NodeRevision   int64    `json:"node_revision"`
	Response       string   `json:"response" enum:"accepted,dismissed"`
	Rotation       *int     `json:"rotation,omitempty" enum:"90,180,270" doc:"The clockwise angle shown in the rotation proposal, also supplied on dismissal."`
	Caption        bool     `json:"caption"`
	Tags           []string `json:"tags" maxItems:"64"`
}

type photoSuggestionRow struct {
	PhotoSuggestion

	id              int64
	producer        string
	dismissed       bool
	awaiting        bool
	captionResolved bool
	resolved        []string
	hidden          bool
}

const photoSuggestionRowSQL = `SELECT s.id,s.suggestion_id,s.content_version_id,s.producer_fingerprint,s.caption,s.tags_json,s.visible_text,s.dismissed,s.awaiting,s.caption_resolved,s.resolved_tags_json,
 f.file_id,f.revision,n.revision,a.asset_id,a.revision,a.hidden_at IS NOT NULL
 FROM photo_suggestions s JOIN content_versions v ON v.version_id=s.content_version_id
 JOIN nodes n ON n.id=v.node_id AND n.current_version_id=v.version_id AND n.trashed_at IS NULL
 JOIN photo_files f ON f.node_id=n.id JOIN photo_assets a ON a.asset_id=f.asset_id`

func scanPhotoSuggestion(row interface{ Scan(dest ...any) error }) (photoSuggestionRow, error) {
	var value photoSuggestionRow
	var tags, resolved string
	err := row.Scan(&value.id, &value.ID, &value.ContentVersionID, &value.producer, &value.Value.Caption, &tags, &value.Value.VisibleText,
		&value.dismissed, &value.awaiting, &value.captionResolved, &resolved,
		&value.Target, &value.SourceRevision, &value.NodeRevision, &value.AssetID, &value.AssetRevision, &value.hidden)
	if err != nil {
		return value, err
	}
	if err := json.Unmarshal([]byte(tags), &value.Value.Tags); err != nil {
		return value, err
	}
	return value, json.Unmarshal([]byte(resolved), &value.resolved)
}

// RespondPhotoSuggestion accepts the requested pending fields as authored
// values in the same transaction that clears them, or dismisses what remains.
func (s *Store) RespondPhotoSuggestion(ctx context.Context, id string, request PhotoSuggestionResponse) (PhotoSuggestion, error) {
	accepted := request.Response == photoSuggestionAccepted
	if !accepted && request.Response != photoSuggestionDismissed || request.Rotation == nil && accepted == (!request.Caption && len(request.Tags) == 0) {
		return PhotoSuggestion{}, ErrInvalidPhotoSuggestionResponse
	}
	var result PhotoSuggestion
	err := s.withStorageTx(ctx, func(tx *sql.Tx) error {
		if request.Rotation != nil {
			var err error
			result, err = s.respondPhotoRotationTx(ctx, tx, id, request)
			return err
		}
		row, err := scanPhotoSuggestion(tx.QueryRowContext(ctx, photoSuggestionRowSQL+` WHERE s.suggestion_id=$1`, id))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if row.hidden {
			if _, err := s.hiddenSession(ctx, tx); err != nil {
				return err
			}
		}
		if row.dismissed || row.awaiting && accepted {
			return ErrPhotoSuggestionConflict
		}
		if accepted {
			receipt, err := s.acceptPhotoSuggestionTx(ctx, tx, &row, request)
			if err != nil {
				return err
			}
			row.AuthoredReceipt = receipt
		} else {
			if request.AssetID != row.AssetID || request.AssetRevision != row.AssetRevision ||
				request.SourceRevision != row.SourceRevision || request.NodeRevision != row.NodeRevision {
				return ErrPhotoSuggestionConflict
			}
			row.Value, row.dismissed, row.awaiting = document.PhotoDescription{Tags: []string{}}, true, false
		}
		tags, err := json.Marshal(row.Value.Tags)
		if err != nil {
			return err
		}
		resolved, err := json.Marshal(row.resolved)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE photo_suggestions SET caption=$1,tags_json=$2,visible_text=$3,dismissed=$4,awaiting=$5,caption_resolved=$6,resolved_tags_json=$7 WHERE id=$8`,
			row.Value.Caption, string(tags), row.Value.VisibleText, boolInt(row.dismissed), boolInt(row.awaiting), boolInt(row.captionResolved), string(resolved), row.id); err != nil {
			return err
		}
		// The response carries the revisions the accepted edit just produced.
		current, err := scanPhotoSuggestion(tx.QueryRowContext(ctx, photoSuggestionRowSQL+` WHERE s.id=$1`, row.id))
		current.AuthoredReceipt = row.AuthoredReceipt
		result = current.PhotoSuggestion
		return err
	})
	return result, err
}

// acceptPhotoSuggestionTx applies the requested fields through the authored
// batch and moves them from pending to resolved on row.
func (s *Store) acceptPhotoSuggestionTx(ctx context.Context, tx *sql.Tx, row *photoSuggestionRow, request PhotoSuggestionResponse) (*PhotoAuthoredReceipt, error) {
	if request.Caption && row.Value.Caption == "" {
		return nil, ErrPhotoSuggestionConflict
	}
	for _, tag := range request.Tags {
		if !slices.Contains(row.Value.Tags, tag) {
			return nil, ErrPhotoSuggestionConflict
		}
	}
	edit := PhotoAuthoredBatch{Targets: []PhotoAuthoredEditTarget{{AssetID: request.AssetID, AssetRevision: request.AssetRevision, FileID: row.Target, Revision: request.SourceRevision, NodeRevision: request.NodeRevision}}}
	edit.Patch.Rotation = request.Rotation
	if request.Caption {
		edit.Patch.Caption = &row.Value.Caption
	}
	targets, loaded, err := s.photoAuthoredBatchTargetsTx(ctx, tx, edit, photoAuthoredTargetChecks{requireNodeRevision: true, hiddenUnlocked: row.hidden})
	if errors.Is(err, ErrStaleRevision) || errors.Is(err, ErrNotFound) || errors.Is(err, vaultrecord.ErrInvalidPhotoAsset) {
		return nil, ErrPhotoSuggestionConflict
	}
	if err != nil {
		return nil, err
	}
	for _, tag := range request.Tags {
		created, err := s.suggestedTagTx(ctx, tx, tag)
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(edit.Keywords, func(edit PhotoKeywordEdit) bool { return edit.TagID == created }) {
			edit.Keywords = append(edit.Keywords, PhotoKeywordEdit{TagID: created, Assign: true})
		}
	}
	receipt, err := s.applyPhotoAuthoredBatchTx(ctx, tx, edit, targets, loaded)
	if errors.Is(err, ErrStaleRevision) || errors.Is(err, vaultrecord.ErrInvalidPhotoAsset) {
		return nil, ErrPhotoSuggestionConflict
	}
	if err != nil {
		return nil, err
	}
	if request.Caption {
		row.Value.Caption, row.captionResolved = "", true
	}
	row.Value.Tags = slices.DeleteFunc(row.Value.Tags, func(tag string) bool { return slices.Contains(request.Tags, tag) })
	for _, tag := range request.Tags {
		if !slices.Contains(row.resolved, tag) {
			row.resolved = append(row.resolved, tag)
		}
	}
	if receipt.ReceiptID == "" {
		return nil, nil //nolint:nilnil // A nil receipt is the canonical result of an edit that changed nothing.
	}
	return &receipt, nil
}

// suggestedTagTx returns the ID of the tag named name, creating it when
// missing. Tags match by exact NFC name, as they do everywhere else, so a case
// variant of an existing tag becomes its own tag.
func (s *Store) suggestedTagTx(ctx context.Context, tx *sql.Tx, name string) (string, error) {
	var id string
	err := tx.QueryRowContext(ctx, `SELECT id FROM tags WHERE name=$1`, name).Scan(&id)
	if !errors.Is(err, sql.ErrNoRows) {
		return id, err
	}
	if id, err = newUUIDv4(); err != nil {
		return "", fmt.Errorf("allocating tag ID: %w", err)
	}
	return id, s.createTagTx(ctx, tx, vaultrecord.Tag{ID: id, Name: name, Revision: 1})
}

// photoSuggestionsQuery lists the pending description of an asset's displayed photo.
func (s *Store) photoSuggestionsQuery(ctx context.Context, q *sql.Tx, assetID string) ([]PhotoSuggestion, error) {
	out := []PhotoSuggestion{}
	err := queryRows(ctx, q, photoSuggestionRowSQL+` WHERE a.asset_id=$1 AND a.display_file_id=f.file_id AND s.dismissed=0 AND s.awaiting=0
 AND (s.caption<>'' OR s.tags_json<>'[]' OR s.visible_text<>'') ORDER BY s.created_at,s.suggestion_id`, []any{assetID}, func(rows *sql.Rows) error {
		row, err := scanPhotoSuggestion(rows)
		if err != nil {
			return err
		}
		out = append(out, row.PhotoSuggestion)
		return nil
	})
	if err != nil {
		return nil, err
	}
	// The owner may have typed or assigned a suggested value since it was stored.
	for i := range out {
		if _, err := dropOwnedPhotoFieldsTx(ctx, q, out[i].ContentVersionID, &out[i].Value); err != nil {
			return nil, err
		}
	}
	out = slices.DeleteFunc(out, func(suggestion PhotoSuggestion) bool {
		value := suggestion.Value
		return value.Caption == "" && len(value.Tags) == 0 && value.VisibleText == ""
	})
	rotation, err := s.photoRotationSuggestionTx(ctx, q, assetID)
	if err != nil {
		return nil, err
	}
	if rotation.Rotation != nil {
		out = append(out, rotation)
	}
	return out, nil
}

// photoDescriptionTargetsSQL lists one page of versions wanting a description,
// in version order after the cursor. It walks the ready grid previews in index
// order and checks each one, settled or not, until the page fills. A page with
// many targets costs about its own length; an empty page examines every ready
// preview after the cursor, which is the library for an idle pass. SQLite CROSS
// JOINs keep that order; PostgreSQL chooses its join order. Arguments: cursor,
// recipe, producer, restored only, profile, face provider ID, detection, limit.
// Active work for the same task excludes a photo across profiles, so providers run one task on it at a time.
func (s *Store) photoDescriptionTargetsSQL(settled string) string {
	d := metadataJSONDialect{postgres: s.postgresSchema != ""}
	join := "CROSS JOIN"
	if d.postgres {
		join = "JOIN"
	}
	return `SELECT ` + contentVersionCols + ` FROM content_versions WHERE version_id IN (
 SELECT v.version_id FROM visual_preview_generations g
 ` + join + ` content_versions v ON v.version_id=g.content_version_id AND v.blob_hash=g.source_sha256
 ` + join + ` nodes n ON n.id=v.node_id AND n.current_version_id=v.version_id
 ` + join + ` photo_files f ON f.node_id=n.id
 ` + join + ` photo_assets a ON a.asset_id=f.asset_id AND a.display_file_id=f.file_id
 WHERE g.content_version_id>$1 AND g.recipe_fingerprint=$2 AND ` + photoDescriptionEligibility + ` AND g.state='ready' AND NOT ` + settled + `
 AND (NOT $4 OR EXISTS(SELECT 1 FROM photo_suggestions s WHERE s.content_version_id=g.content_version_id AND s.awaiting<>0))
 AND NOT EXISTS(SELECT 1 FROM rendition_job_waiters w JOIN rendition_jobs j ON j.job_id=w.job_id WHERE w.content_version_id=v.version_id
  AND (w.profile_fingerprint=$5 AND (w.state='waiting' AND NOT (j.state='failed' AND j.failure_code IN ('consent','stale_authority'))
    OR w.state='rejected' AND w.failure_code IN ('terminal','ambiguous'))
   OR w.state='waiting' AND j.state IN ('queued','retry_wait','running') AND NOT ` + d.originalFileWaiter() + ` AND (` + d.text("j.execution_identity_json", "authorization.provider_id") + `=$6)=$7))
 ORDER BY g.content_version_id LIMIT $8) ORDER BY version_id`
}

// PhotoDescriptionTargets lists displayed photos in version order after the
// cursor that want a description from profile, whose descriptions carry the
// producer fingerprint: eligible, with a ready grid preview, no suggestion row,
// and no waiting request or terminal failure. A restored row awaiting
// regeneration also wants one unless that producer was dismissed on it.
// RestoredOnly lists only those restored photos.
func (s *Store) PhotoDescriptionTargets(ctx context.Context, profile, producer, after string, limit int, restoredOnly, detection bool) ([]ContentVersion, error) {
	result := []ContentVersion{}
	settled := photoSuggestionSettledSQL("g.content_version_id", "$3", false)
	if detection {
		settled = `EXISTS(SELECT 1 FROM photo_face_scans WHERE content_version_id=g.content_version_id AND detector_fingerprint=$3)`
	}
	fingerprints, err := document.CurrentPhotoQualityFingerprints()
	if err != nil {
		return nil, err
	}
	err = queryRows(ctx, s.db, s.photoDescriptionTargetsSQL(settled), []any{after, fingerprints.GridRecipe, producer, restoredOnly, profile, document.FaceDetectionProviderID, detection, limit}, func(rows *sql.Rows) error {
		version, err := scanContentVersion(rows)
		if err != nil {
			return err
		}
		result = append(result, version)
		return nil
	})
	return result, err
}

// UnclaimedPhotoDescriptionWaiters counts waiting photos that consume admission
// slots: those a worker can claim now. A retry still in its backoff holds none.
func (s *Store) UnclaimedPhotoDescriptionWaiters(ctx context.Context, profile string, now time.Time) (int, error) {
	var count int
	at := now.UTC().Format(timestampLayout)
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM rendition_job_waiters w JOIN rendition_jobs j ON j.job_id=w.job_id WHERE w.profile_fingerprint=$1 AND w.state='waiting' AND (j.state='queued' OR j.state='retry_wait' AND j.available_at<=$2 OR j.state='running' AND j.lease_expires_at<=$3)`, profile, at, at).Scan(&count)
	return count, err
}

// PhotoDescriptionInputBinding scopes a description job to one content version
// and the verified preview it uploads. Identical bytes in another version never
// share a result. Automatic and explicit requests for the same version share one
// job; each waiter records which kind it is.
func PhotoDescriptionInputBinding(versionID, previewChecksum string) string {
	digest := sha256.Sum256([]byte("docbank:photo-description-input:v1\x00" + versionID + "\x00" + previewChecksum))
	return hex.EncodeToString(digest[:])
}

// photoDescriptionInputTx confirms the version is still eligible and its ready
// grid preview is the one the job's binding names.
func photoDescriptionInputTx(ctx context.Context, tx *sql.Tx, execution document.RenditionExecutionIdentityV1, versionID, sourceSHA256 string) error {
	if execution.Authorization.ProviderID == document.FaceDetectionProviderID {
		if err := requireLogicalMutationSupported(ctx, tx); err != nil {
			return err
		}
	}
	fingerprints, err := document.CurrentPhotoQualityFingerprints()
	if err != nil {
		return err
	}
	var checksum string
	err = tx.QueryRowContext(ctx, `SELECT g.checksum FROM visual_preview_generations g WHERE g.content_version_id=$1 AND g.recipe_fingerprint=$2 AND g.source_sha256=$3 AND g.state='ready'`, versionID, fingerprints.GridRecipe, sourceSHA256).Scan(&checksum)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrRenditionJobStaleAuthority
	}
	if err != nil {
		return err
	}
	eligible, err := photoDescriptionEligibleTx(ctx, tx, versionID)
	if err != nil {
		return err
	}
	if !eligible || PhotoDescriptionInputBinding(versionID, checksum) != execution.Upload.InputBinding {
		return ErrRenditionJobStaleAuthority
	}
	return nil
}

// joinPhotoDescriptionTx finishes a description request's admission. A settled
// version publishes its waiter with no job and no provider call; otherwise the
// job runs, reopening if an earlier run completed without a stored result.
func joinPhotoDescriptionTx(ctx context.Context, tx *sql.Tx, jobID, waiterID, version, producer string, explicit bool, now string, detection bool) (RenditionJob, RenditionJobWaiter, error) {
	var settled bool
	var err error
	if detection {
		settled, err = faceScanSettledTx(ctx, tx, version, producer)
	} else {
		settled, err = photoDescriptionSettledTx(ctx, tx, version, producer, explicit)
	}
	if err != nil {
		return RenditionJob{}, RenditionJobWaiter{}, err
	}
	if settled {
		if _, err := tx.ExecContext(ctx, `UPDATE rendition_job_waiters SET state='published',failure_code=NULL,updated_at=$1 WHERE waiter_id=$2`, now, waiterID); err != nil {
			return RenditionJob{}, RenditionJobWaiter{}, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE rendition_jobs SET state='completed',phase='published',updated_at=$1 WHERE job_id=$2 AND state='queued' AND NOT EXISTS(SELECT 1 FROM rendition_job_waiters WHERE job_id=$3 AND state='waiting')`, now, jobID, jobID); err != nil {
			return RenditionJob{}, RenditionJobWaiter{}, err
		}
	} else if _, err := tx.ExecContext(ctx, `UPDATE rendition_jobs SET state='queued',phase='queued',claim_owner=NULL,lease_expires_at=NULL,available_at=$1,
 provider_started=0,provider_resume_handle=NULL,execution_snapshot_json=NULL,selected_waiter_id=NULL,authorization_grant_id=NULL,
 authorization_incarnation_id=NULL,authorization_revocation_fence=NULL,failure_code=NULL,updated_at=$2 WHERE job_id=$3 AND state='completed'`, now, now, jobID); err != nil {
		return RenditionJob{}, RenditionJobWaiter{}, err
	}
	job, err := loadRenditionJobTx(ctx, tx, jobID)
	if err != nil {
		return RenditionJob{}, RenditionJobWaiter{}, err
	}
	waiter, err := loadRenditionJobWaiterTx(ctx, tx, waiterID)
	return job, waiter, err
}
