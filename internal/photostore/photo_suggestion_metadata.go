package photostore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/vaultrecord"
	"slices"
)

// metadataPhotoSuggestion records what the owner decided about a description,
// never the generated text. A pending description with nothing decided is
// recorded too, so restore asks for it again. Awaiting is true while any text
// is still pending or already awaiting regeneration, and it carries through
// repeated restores. An awaiting row regenerates after restore and fills only
// the fields this record leaves open. A description with nothing pending is
// restored settled. A dismissed row may still await a rotation answer; its
// regenerated caption and tags stay dismissed. TextSettled marks a row with no
// text left to decide that was not dismissed, so it regenerates only rotation.
type metadataPhotoSuggestion struct {
	Type                string   `json:"type"`
	ID                  string   `json:"suggestion_id" db:"suggestion_id"`
	ContentVersionID    string   `json:"content_version_id" db:"content_version_id"`
	ProducerFingerprint string   `json:"producer_fingerprint" db:"producer_fingerprint"`
	Dismissed           bool     `json:"dismissed" db:"dismissed"`
	CaptionResolved     bool     `json:"caption_resolved" db:"caption_resolved"`
	ResolvedTags        []string `json:"resolved_tags" db:"resolved_tags_json,json"`
	Awaiting            bool     `json:"awaiting" db:"awaiting=1 OR (rotation IS NOT NULL AND rotation>0 AND NOT EXISTS(SELECT 1 FROM content_versions v JOIN photo_files f ON f.node_id=v.node_id WHERE v.version_id=photo_suggestions.content_version_id AND (f.confirmed_fields & confirmed_rotation)<>0)) OR caption<>'' OR tags_json<>'[]' OR visible_text<>''"`
	TextSettled         bool     `json:"text_settled" db:"text_settled=1 OR (dismissed=0 AND awaiting=0 AND caption='' AND tags_json='[]' AND visible_text='')"`
	CreatedAt           string   `json:"created_at" db:"created_at"`
}

var PhotoSuggestionMetadata = corestore.NewMetadataTable(corestore.MetadataTable[metadataPhotoSuggestion]{
	Record: metadataPhotoSuggestion{Type: "photo_suggestion"}, Table: "photo_suggestions",
	Suffix:   fmt.Sprintf("CROSS JOIN (SELECT %d AS confirmed_rotation) ORDER BY suggestion_id", vaultrecord.PhotoConfirmedRotation),
	Validate: validatePhotoSuggestionMetadata, CheckExport: true, Insert: insertPhotoSuggestionMetadata,
})

func validatePhotoSuggestionMetadata(value metadataPhotoSuggestion) error {
	if value.Type != "photo_suggestion" || corestore.ValidateUUIDv4(value.ID) != nil || corestore.ValidateUUIDv4(value.ContentVersionID) != nil {
		return errors.New("invalid photo suggestion record")
	}
	for i, name := range value.ResolvedTags {
		if normalized, err := vaultrecord.NormalizeTagName(name); err != nil || normalized != name || slices.Contains(value.ResolvedTags[:i], name) {
			return errors.Join(vaultrecord.ErrInvalidTag, err)
		}
	}
	if err := processingstore.ValidateCatalogSHA256(value.ProducerFingerprint, "suggestion producer"); err != nil {
		return err
	}
	return corestore.CheckMetadataTime("photo suggestion created_at", value.CreatedAt)
}

func insertPhotoSuggestionMetadata(ctx context.Context, tx *sql.Tx, value metadataPhotoSuggestion, postgres bool) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO photo_suggestions(suggestion_id,content_version_id,producer_fingerprint,dismissed,caption_resolved,resolved_tags_json,awaiting,text_settled,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		value.ID, value.ContentVersionID, value.ProducerFingerprint, corestore.BoolInt(value.Dismissed), corestore.BoolInt(value.CaptionResolved), corestore.MustCatalogJSON(value.ResolvedTags), corestore.BoolInt(value.Awaiting), corestore.BoolInt(value.TextSettled), value.CreatedAt)
	return err
}
