package photostore

type MetadataEmailBodyResult struct {
	Type                  string  `json:"type"`
	EmailAttachmentID     string  `json:"email_attachment_id" db:"email_attachment_id"`
	BodyRecipeFingerprint string  `json:"body_recipe_fingerprint" db:"body_recipe_fingerprint"`
	State                 string  `json:"state" db:"state"`
	PartPath              *string `json:"part_path" db:"part_path"`
	RenditionAttachmentID *string `json:"rendition_attachment_id" db:"rendition_attachment_id"`
	Reason                *string `json:"reason" db:"reason"`
}
