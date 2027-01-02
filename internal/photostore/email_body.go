package photostore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"reflect"
	"slices"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
)

const emailRootPath = "1"

func EmailBodyProfileRecord(recipe document.EmailRecipeV1) (processingstore.ProcessingProfileRecord, error) {
	profile, err := document.EmailBodyProfileV1(recipe)
	if err != nil {
		return processingstore.ProcessingProfileRecord{}, err
	}
	canonical, fp, err := document.CanonicalProfile(profile)
	if err != nil {
		return processingstore.ProcessingProfileRecord{}, err
	}
	return processingstore.ProcessingProfileRecord{Fingerprint: fp.Profile, CanonicalProfile: jsontext.Value(canonical), RenditionRequestFingerprint: fp.RenditionRequest, EvidenceLexicalFingerprint: fp.EvidenceLexical, RetentionDisclosureFingerprint: fp.RetentionDisclosure, AttachmentPolicyFingerprint: profile.RetentionDisclosure.AttachmentPolicyFingerprint, ConsentFingerprint: profile.RetentionDisclosure.ConsentFingerprint, RenditionDisclosureFingerprint: profile.Rendition.DisclosureFingerprint, TrustBoundary: profile.RetentionDisclosure.TrustBoundary}, nil
}

func EmailSelectedBody(v document.EmailV1) (*string, *document.EmailArtifactRefV1) {
	if v.Inventory == nil {
		return nil, nil
	}
	for _, m := range v.Inventory.Messages {
		if m.Path != emailRootPath || m.SelectedBodyPath == nil {
			continue
		}
		for _, p := range v.Inventory.Parts {
			if p.Path == *m.SelectedBodyPath {
				return m.SelectedBodyPath, p.BodyUTF8
			}
		}
	}
	return nil, nil
}

// EmailBodyAuthority names the part, digest, and size an email body build binds
// to: the selected body when it has text authority, else the root part with an
// empty body, so a message is searchable by its sender and subject alone.
func EmailBodyAuthority(v document.EmailV1) (string, string, int64) {
	if path, body := EmailSelectedBody(v); path != nil && body != nil {
		return *path, body.SHA256, body.Size
	}
	return emailRootPath, fmt.Sprintf("%x", sha256.Sum256(nil)), 0
}

func LoadEmailBodyResult(ctx context.Context, q corestore.MetadataQuerier, id string) (MetadataEmailBodyResult, error) {
	var r MetadataEmailBodyResult
	r.Type = "email_body_result"
	err := q.QueryRowContext(ctx, `SELECT email_attachment_id,body_recipe_fingerprint,state,part_path,rendition_attachment_id,reason FROM email_body_results WHERE email_attachment_id=$1`, id).Scan(&r.EmailAttachmentID, &r.BodyRecipeFingerprint, &r.State, &r.PartPath, &r.RenditionAttachmentID, &r.Reason)
	if errors.Is(err, sql.ErrNoRows) {
		return r, corestore.ErrNotFound
	}
	return r, err
}

func EmailBodySuppressed(ctx context.Context, q corestore.MetadataQuerier, v EmailMetadataView) (bool, error) {
	profile, err := EmailBodyProfileRecord(v.Evidence.Recipe)
	if err != nil {
		return false, err
	}
	return EmailBodyProfileSuppressed(ctx, q, v.Version, profile.Fingerprint)
}

func EmailBodyProfileSuppressed(
	ctx context.Context, q corestore.MetadataQuerier, version corestore.ContentVersion, profileFingerprint string,
) (bool, error) {
	var yes bool
	// The version/profile fence survives deleting the body association and build.
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM derivative_purge_suppressions WHERE source_sha256=$1 AND profile_fingerprint=$2 AND active=1)`, version.BlobHash, processingstore.DerivativeAttachmentSuppressionScope(version.ID, profileFingerprint)).Scan(&yes)
	return yes, err
}

func ValidateEmailBodyShape(v EmailMetadataView, r MetadataEmailBodyResult) error {
	recipe, err := document.EmailBodyRecipeFingerprint(v.Evidence.Recipe)
	if err != nil {
		return err
	}
	if r.EmailAttachmentID != v.Attachment.ID || r.BodyRecipeFingerprint != recipe {
		return fmt.Errorf("%w: body attachment or recipe mismatch", processingstore.ErrEmailCorrupt)
	}
	selected, body := EmailSelectedBody(v.Evidence)
	switch r.State {
	case "available":
		path, _, _ := EmailBodyAuthority(v.Evidence)
		if v.Evidence.Inventory == nil || r.PartPath == nil || *r.PartPath != path || r.RenditionAttachmentID == nil || r.Reason != nil {
			return fmt.Errorf("%w: available body selection", processingstore.ErrEmailCorrupt)
		}
	case "unavailable":
		if r.RenditionAttachmentID != nil || r.Reason == nil {
			return fmt.Errorf("%w: unavailable body shape", processingstore.ErrEmailCorrupt)
		}
		switch *r.Reason {
		case "inventory_unavailable":
			if v.Evidence.Inventory != nil || r.PartPath != nil {
				return fmt.Errorf("%w: inventory unavailable implication", processingstore.ErrEmailCorrupt)
			}
		case "no_supported_body":
			if v.Evidence.Inventory == nil || selected != nil || r.PartPath != nil {
				return fmt.Errorf("%w: absent body implication", processingstore.ErrEmailCorrupt)
			}
		case "empty_body", "body_text_limit", "body_render_limit", "unsupported_body":
			if selected == nil || body == nil || r.PartPath == nil || *r.PartPath != *selected {
				return fmt.Errorf("%w: unavailable selected body", processingstore.ErrEmailCorrupt)
			}
		default:
			return fmt.Errorf("%w: unknown body reason", processingstore.ErrEmailCorrupt)
		}
	default:
		return fmt.Errorf("%w: unknown body state", processingstore.ErrEmailCorrupt)
	}
	return nil
}

func ValidateEmailBodyResult(ctx context.Context, q corestore.MetadataQuerier, v EmailMetadataView) error {
	r, err := LoadEmailBodyResult(ctx, q, v.Attachment.ID)
	if errors.Is(err, corestore.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := ValidateEmailBodyShape(v, r); err != nil {
		return err
	}
	if r.State == "available" {
		a, err := processingstore.LoadRenditionAttachment(ctx, q, *r.RenditionAttachmentID)
		if err != nil {
			return err
		}
		profile, err := EmailBodyProfileRecord(v.Evidence.Recipe)
		if err != nil {
			return err
		}
		if a.ContentVersionID != v.Version.ID || !reflect.DeepEqual(a.Profile, profile) {
			return fmt.Errorf("%w: body rendition source/profile", processingstore.ErrEmailCorrupt)
		}
		build, err := processingstore.LoadRenditionBuild(ctx, q, a.BuildID)
		if err != nil {
			return err
		}
		if err := ValidateEmailBodyBuild(v, build); err != nil {
			return err
		}
	}
	return nil
}

// EmailBodySearchSQL checks whether the selected rendition serves this email.
const EmailBodySearchSQL = `SELECT a.build_id,EXISTS(SELECT 1 FROM rendition_heads h JOIN email_heads eh ON eh.content_version_id=h.content_version_id JOIN rendition_lexical_generation_builds gb ON gb.build_id=a.build_id JOIN rendition_lexical_heads lh ON lh.generation_id=gb.generation_id WHERE h.content_version_id=a.content_version_id AND h.profile_fingerprint=a.profile_fingerprint AND h.attachment_id=a.attachment_id AND eh.attachment_id=$1) FROM rendition_attachments a WHERE a.attachment_id=$2`

func emailBodySearch(ctx context.Context, q corestore.MetadataQuerier, v EmailMetadataView) (EmailBodySearch, error) {
	unavailable := func(reason string) EmailBodySearch { return EmailBodySearch{State: "unavailable", Reason: new(reason)} }
	if err := ValidateEmailBodyResult(ctx, q, v); err != nil {
		return EmailBodySearch{}, err
	}
	suppressed, err := EmailBodySuppressed(ctx, q, v)
	if err != nil {
		return EmailBodySearch{}, err
	}
	if suppressed {
		return unavailable("derivative_purged"), nil
	}
	pending := func() (EmailBodySearch, error) {
		var selected bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM email_heads WHERE content_version_id=$1 AND attachment_id=$2)`, v.Version.ID, v.Attachment.ID).Scan(&selected); err != nil {
			return EmailBodySearch{}, err
		}
		if selected {
			return EmailBodySearch{State: "pending"}, nil
		}
		return unavailable("superseded"), nil
	}
	r, err := LoadEmailBodyResult(ctx, q, v.Attachment.ID)
	if errors.Is(err, corestore.ErrNotFound) {
		if v.Evidence.Inventory == nil {
			return unavailable("inventory_unavailable"), nil
		}
		return pending()
	}
	if err != nil {
		return EmailBodySearch{}, err
	}
	if r.State == "unavailable" {
		return unavailable(*r.Reason), nil
	}
	var buildID string
	var serving bool
	err = q.QueryRowContext(ctx, EmailBodySearchSQL, v.Attachment.ID, *r.RenditionAttachmentID).Scan(&buildID, &serving)
	if err != nil {
		return EmailBodySearch{}, err
	}
	if !serving {
		return pending()
	}
	return EmailBodySearch{State: "available", RenditionBuildID: new(buildID), RenditionAttachmentID: r.RenditionAttachmentID}, nil
}

// ValidateEmailBodyBuild binds the local receipt to independently loaded MIME
// and rendition authority. A well-formed receipt alone grants no association.
func ValidateEmailBodyBuild(v EmailMetadataView, build processingstore.RenditionBuildRecord) error {
	receipt, _, err := document.DecodeEmailBodyReceiptV1(build.ProviderReceipt)
	if err != nil {
		return fmt.Errorf("%w: body receipt: %w", processingstore.ErrEmailCorrupt, err)
	}
	path, bodySHA256, bodySize := EmailBodyAuthority(v.Evidence)
	recipe, err := document.EmailBodyRecipeFingerprint(v.Evidence.Recipe)
	if err != nil {
		return err
	}
	if v.Evidence.Inventory == nil || receipt.SourceSHA256 != v.Version.BlobHash || receipt.SourceSize != v.Version.Size || build.SourceSHA256 != v.Version.BlobHash || receipt.EmailGenerationID != v.Generation.ID || receipt.EmailChecksum != v.Generation.Checksum || receipt.PartPath != path || receipt.BodySHA256 != bodySHA256 || receipt.BodySize != bodySize || receipt.BodyRecipeFingerprint != recipe || receipt.EvidenceChecksum != build.EvidenceChecksum || receipt.RenditionChecksum != build.RenditionChecksum || receipt.MarkdownChecksum != build.MarkdownChecksum {
		return fmt.Errorf("%w: body receipt differs from selected MIME or rendition authority", processingstore.ErrEmailCorrupt)
	}
	id, err := document.EmailBodyBuildID(receipt)
	if err != nil {
		return err
	}
	operation, err := document.EmailBodyOperationID(recipe)
	if err != nil {
		return err
	}
	authorization, err := document.EmailBodyAuthorizationChecksum(v.Version.BlobHash, v.Version.Size, recipe)
	if err != nil {
		return err
	}
	if id != build.ID || operation != build.ProviderOperationID || authorization != build.AuthorizationChecksum {
		return fmt.Errorf("%w: body build operation identity", processingstore.ErrEmailCorrupt)
	}
	if build.Truncated || build.PartialSuccess || !slices.Equal(build.Warnings, []string{"degraded_provenance"}) || build.Completeness != document.EvidenceDegradedProvenance {
		return fmt.Errorf("%w: body rendition must be complete derived text", processingstore.ErrEmailCorrupt)
	}
	roles := map[string]string{"normalized_evidence": build.EvidenceChecksum, "sanitized_markdown": build.MarkdownChecksum}
	if len(build.Artifacts) != len(roles) {
		return fmt.Errorf("%w: body rendition artifact set", processingstore.ErrEmailCorrupt)
	}
	for _, a := range build.Artifacts {
		hash, ok := roles[a.Role]
		if !ok || a.Checksum != hash || a.BlobHash != hash || a.Size < 1 || a.State != processingstore.RenditionArtifactVerified {
			return fmt.Errorf("%w: body rendition artifact identity", processingstore.ErrEmailCorrupt)
		}
		delete(roles, a.Role)
	}
	return nil
}
