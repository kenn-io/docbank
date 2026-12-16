package store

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
)

const emailRootPath = "1"

// StageEmailBodyBuild preserves the first completion time of a shared body build.
func (s *Store) StageEmailBodyBuild(ctx context.Context, record RenditionBuildRecord) error {
	normalized, err := normalizeRenditionBuildRecord(record)
	if err != nil {
		return fmt.Errorf("staging email body build: %w", err)
	}
	if normalized.VaultID != s.vaultID {
		return fmt.Errorf("staging email body build: vault %q does not match store vault %q", normalized.VaultID, s.vaultID)
	}
	return s.withStorageTx(ctx, func(tx *sql.Tx) error {
		var completedAt string
		err := tx.QueryRowContext(ctx, `SELECT completed_at FROM rendition_builds WHERE build_id=$1`, normalized.ID).Scan(&completedAt)
		if err == nil {
			normalized.CompletedAt = completedAt
		} else if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("reading email body completion: %w", err)
		}
		return stageRenditionBuildTx(ctx, tx, normalized, s.postgresSchema != "")
	})
}

func emailBodyProfileRecord(recipe document.EmailRecipeV1) (ProcessingProfileRecord, error) {
	profile, err := document.EmailBodyProfileV1(recipe)
	if err != nil {
		return ProcessingProfileRecord{}, err
	}
	canonical, fp, err := document.CanonicalProfile(profile)
	if err != nil {
		return ProcessingProfileRecord{}, err
	}
	return ProcessingProfileRecord{Fingerprint: fp.Profile, CanonicalProfile: jsontext.Value(canonical), RenditionRequestFingerprint: fp.RenditionRequest, EvidenceLexicalFingerprint: fp.EvidenceLexical, RetentionDisclosureFingerprint: fp.RetentionDisclosure, AttachmentPolicyFingerprint: profile.RetentionDisclosure.AttachmentPolicyFingerprint, ConsentFingerprint: profile.RetentionDisclosure.ConsentFingerprint, RenditionDisclosureFingerprint: profile.Rendition.DisclosureFingerprint, TrustBoundary: profile.RetentionDisclosure.TrustBoundary}, nil
}
func emailSelectedBody(v document.EmailV1) (*string, *document.EmailArtifactRefV1) {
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
	if path, body := emailSelectedBody(v); path != nil && body != nil {
		return *path, body.SHA256, body.Size
	}
	return emailRootPath, fmt.Sprintf("%x", sha256.Sum256(nil)), 0
}
func loadEmailBodyResult(ctx context.Context, q metadataQuerier, id string) (metadataEmailBodyResult, error) {
	var r metadataEmailBodyResult
	r.Type = "email_body_result"
	err := q.QueryRowContext(ctx, `SELECT email_attachment_id,body_recipe_fingerprint,state,part_path,rendition_attachment_id,reason FROM email_body_results WHERE email_attachment_id=$1`, id).Scan(&r.EmailAttachmentID, &r.BodyRecipeFingerprint, &r.State, &r.PartPath, &r.RenditionAttachmentID, &r.Reason)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}
func emailBodySuppressed(ctx context.Context, q metadataQuerier, v EmailMetadataView) (bool, error) {
	return emailVersionBodySuppressed(ctx, q, v.Version)
}

func emailVersionBodySuppressed(ctx context.Context, q metadataQuerier, version ContentVersion) (bool, error) {
	ids, err := pageMetadataKeys(ctx, q, `SELECT generation_id FROM email_attachments WHERE content_version_id=$1`, version.ID)
	if err != nil {
		return false, err
	}
	for _, id := range ids {
		_, evidence, err := loadEmailGeneration(ctx, q, id)
		if err != nil {
			return false, err
		}
		profile, err := emailBodyProfileRecord(evidence.Recipe)
		if err != nil {
			return false, err
		}
		suppressed, err := emailBodyProfileSuppressed(ctx, q, version, profile.Fingerprint)
		if err != nil || suppressed {
			return suppressed, err
		}
	}
	return false, nil
}

func emailBodyProfileSuppressed(
	ctx context.Context, q metadataQuerier, version ContentVersion, profileFingerprint string,
) (bool, error) {
	var yes bool
	// The version/profile fence survives deleting the body association and build.
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM derivative_purge_suppressions WHERE source_sha256=$1 AND profile_fingerprint=$2 AND active=1)`, version.BlobHash, derivativeAttachmentSuppressionScope(version.ID, profileFingerprint)).Scan(&yes)
	return yes, err
}
func validateEmailBodyShape(v EmailMetadataView, r metadataEmailBodyResult) error {
	recipe, err := document.EmailBodyRecipeFingerprint(v.Evidence.Recipe)
	if err != nil {
		return err
	}
	if r.EmailAttachmentID != v.Attachment.ID || r.BodyRecipeFingerprint != recipe {
		return fmt.Errorf("%w: body attachment or recipe mismatch", ErrEmailCorrupt)
	}
	selected, body := emailSelectedBody(v.Evidence)
	switch r.State {
	case "available":
		path, _, _ := EmailBodyAuthority(v.Evidence)
		if v.Evidence.Inventory == nil || r.PartPath == nil || *r.PartPath != path || r.RenditionAttachmentID == nil {
			return fmt.Errorf("%w: available body selection", ErrEmailCorrupt)
		}
		if r.Reason != nil {
			switch *r.Reason {
			case "no_supported_body":
				if selected != nil {
					return fmt.Errorf("%w: absent body implication", ErrEmailCorrupt)
				}
			case "empty_body", "body_text_limit", "body_render_limit", "unsupported_body":
				if selected == nil || body == nil {
					return fmt.Errorf("%w: unavailable selected body", ErrEmailCorrupt)
				}
			default:
				return fmt.Errorf("%w: unknown body reason", ErrEmailCorrupt)
			}
		}
	case "unavailable":
		if r.RenditionAttachmentID != nil || r.Reason == nil {
			return fmt.Errorf("%w: unavailable body shape", ErrEmailCorrupt)
		}
		switch *r.Reason {
		case "inventory_unavailable":
			if v.Evidence.Inventory != nil || r.PartPath != nil {
				return fmt.Errorf("%w: inventory unavailable implication", ErrEmailCorrupt)
			}
		case "no_supported_body":
			if v.Evidence.Inventory == nil || selected != nil || r.PartPath != nil {
				return fmt.Errorf("%w: absent body implication", ErrEmailCorrupt)
			}
		case "empty_body", "body_text_limit", "body_render_limit", "unsupported_body":
			if selected == nil || body == nil || r.PartPath == nil || *r.PartPath != *selected {
				return fmt.Errorf("%w: unavailable selected body", ErrEmailCorrupt)
			}
		default:
			return fmt.Errorf("%w: unknown body reason", ErrEmailCorrupt)
		}
	default:
		return fmt.Errorf("%w: unknown body state", ErrEmailCorrupt)
	}
	return nil
}
func validateEmailBodyResult(ctx context.Context, q metadataQuerier, v EmailMetadataView) error {
	r, err := loadEmailBodyResult(ctx, q, v.Attachment.ID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := validateEmailBodyShape(v, r); err != nil {
		return err
	}
	if r.State == "available" {
		a, err := loadRenditionAttachment(ctx, q, *r.RenditionAttachmentID)
		if err != nil {
			return err
		}
		profile, err := emailBodyProfileRecord(v.Evidence.Recipe)
		if err != nil {
			return err
		}
		if a.ContentVersionID != v.Version.ID || !reflect.DeepEqual(a.Profile, profile) {
			return fmt.Errorf("%w: body rendition source/profile", ErrEmailCorrupt)
		}
		build, err := loadRenditionBuild(ctx, q, a.BuildID)
		if err != nil {
			return err
		}
		if err := validateEmailBodyBuild(v, build); err != nil {
			return err
		}
	}
	return nil
}
func emailBodySearch(ctx context.Context, q metadataQuerier, v EmailMetadataView) (EmailBodySearch, error) {
	unavailable := func(reason string) EmailBodySearch { return EmailBodySearch{State: "unavailable", Reason: new(reason)} }
	if err := validateEmailBodyResult(ctx, q, v); err != nil {
		return EmailBodySearch{}, err
	}
	suppressed, err := emailBodySuppressed(ctx, q, v)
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
	r, err := loadEmailBodyResult(ctx, q, v.Attachment.ID)
	if errors.Is(err, ErrNotFound) {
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
	err = q.QueryRowContext(ctx, `SELECT a.build_id,EXISTS(SELECT 1 FROM rendition_heads h JOIN email_heads eh ON eh.content_version_id=h.content_version_id JOIN rendition_lexical_generation_builds gb ON gb.build_id=a.build_id JOIN rendition_lexical_heads lh ON lh.generation_id=gb.generation_id WHERE h.attachment_id=a.attachment_id AND eh.attachment_id=$1) FROM rendition_attachments a WHERE a.attachment_id=$2`, v.Attachment.ID, *r.RenditionAttachmentID).Scan(&buildID, &serving)
	if err != nil {
		return EmailBodySearch{}, err
	}
	if !serving {
		return pending()
	}
	return EmailBodySearch{State: "available", RenditionBuildID: new(buildID), RenditionAttachmentID: r.RenditionAttachmentID, Reason: r.Reason}, nil
}
func selectedEmailAttachment(ctx context.Context, q metadataQuerier, id string) (EmailMetadataView, error) {
	a, err := loadEmailAttachment(ctx, q, id)
	if err != nil {
		return EmailMetadataView{}, err
	}
	v, err := emailVersion(ctx, q, a.ContentVersionID)
	if err != nil {
		return EmailMetadataView{}, err
	}
	view, err := emailMetadataView(ctx, q, v, "")
	if err != nil {
		return view, err
	}
	if view.Attachment.ID != id {
		return view, fmt.Errorf("%w: email attachment is no longer selected", ErrEmailCorrupt)
	}
	suppressed, err := emailBodySuppressed(ctx, q, view)
	if err != nil {
		return view, err
	}
	if suppressed {
		return view, ErrEmailDerivativeSuppressed
	}
	return view, nil
}
func insertEmailBodyResult(ctx context.Context, tx *sql.Tx, versionID string, r metadataEmailBodyResult) error {
	old, err := loadEmailBodyResult(ctx, tx, r.EmailAttachmentID)
	if err == nil {
		if !reflect.DeepEqual(old, r) {
			return fmt.Errorf("%w: conflicting permanent body result", ErrEmailCorrupt)
		}
		return nil
	}
	if !errors.Is(err, ErrNotFound) {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO email_body_results(email_attachment_id,body_recipe_fingerprint,state,part_path,rendition_attachment_id,reason) VALUES($1,$2,$3,$4,$5,$6)`, r.EmailAttachmentID, r.BodyRecipeFingerprint, r.State, r.PartPath, r.RenditionAttachmentID, r.Reason)
	// Available bodies emit through rendition-head publication.
	if err == nil && r.RenditionAttachmentID == nil {
		return recordProcessedTx(ctx, tx, versionID, "")
	}
	return err
}
func (s *Store) RecordEmailBodyUnavailable(ctx context.Context, emailAttachmentID, bodyRecipeFingerprint string, partPath *string, reason string) error {
	return s.withStorageTx(ctx, func(tx *sql.Tx) error {
		v, err := selectedEmailAttachment(ctx, tx, emailAttachmentID)
		if err != nil {
			return err
		}
		r := metadataEmailBodyResult{Type: "email_body_result", EmailAttachmentID: emailAttachmentID, BodyRecipeFingerprint: bodyRecipeFingerprint, State: "unavailable", PartPath: partPath, Reason: new(reason)}
		if err := validateEmailBodyShape(v, r); err != nil {
			return err
		}
		if err := s.deleteSupersededEmailBodyHeads(ctx, tx, v.Version.ID, emailAttachmentID); err != nil {
			return err
		}
		return insertEmailBodyResult(ctx, tx, v.Version.ID, r)
	})
}

func (s *Store) deleteSupersededEmailBodyHeads(ctx context.Context, tx *sql.Tx, versionID, emailAttachmentID string) error {
	_, err := deleteRenditionHeadsTx(ctx, tx, s.postgresSchema != "", `attachment_id IN (
 SELECT b.rendition_attachment_id FROM email_body_results b JOIN email_attachments a ON a.attachment_id=b.email_attachment_id
 WHERE a.content_version_id=$1 AND a.attachment_id<>$2)`, versionID, emailAttachmentID)
	return err
}

// validateEmailBodyBuild binds the local receipt to independently loaded MIME
// and rendition authority. A well-formed receipt alone grants no association.
func validateEmailBodyBuild(v EmailMetadataView, build RenditionBuildRecord) error {
	receipt, _, err := document.DecodeEmailBodyReceiptV1(build.ProviderReceipt)
	if err != nil {
		return fmt.Errorf("%w: body receipt: %w", ErrEmailCorrupt, err)
	}
	path, bodySHA256, bodySize := EmailBodyAuthority(v.Evidence)
	recipe, err := document.EmailBodyRecipeFingerprint(v.Evidence.Recipe)
	if err != nil {
		return err
	}
	if v.Evidence.Inventory == nil || receipt.SourceSHA256 != v.Version.BlobHash || receipt.SourceSize != v.Version.Size || build.SourceSHA256 != v.Version.BlobHash || receipt.EmailGenerationID != v.Generation.ID || receipt.EmailChecksum != v.Generation.Checksum || receipt.PartPath != path || receipt.BodySHA256 != bodySHA256 || receipt.BodySize != bodySize || receipt.BodyRecipeFingerprint != recipe || receipt.EvidenceChecksum != build.EvidenceChecksum || receipt.RenditionChecksum != build.RenditionChecksum || receipt.MarkdownChecksum != build.MarkdownChecksum {
		return fmt.Errorf("%w: body receipt differs from selected MIME or rendition authority", ErrEmailCorrupt)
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
		return fmt.Errorf("%w: body build operation identity", ErrEmailCorrupt)
	}
	if build.Truncated || build.PartialSuccess || !slices.Equal(build.Warnings, []string{"degraded_provenance"}) || build.Completeness != document.EvidenceDegradedProvenance {
		return fmt.Errorf("%w: body rendition must be complete derived text", ErrEmailCorrupt)
	}
	roles := map[string]string{"normalized_evidence": build.EvidenceChecksum, "sanitized_markdown": build.MarkdownChecksum}
	if len(build.Artifacts) != len(roles) {
		return fmt.Errorf("%w: body rendition artifact set", ErrEmailCorrupt)
	}
	for _, a := range build.Artifacts {
		hash, ok := roles[a.Role]
		if !ok || a.Checksum != hash || a.BlobHash != hash || a.Size < 1 || a.State != RenditionArtifactVerified {
			return fmt.Errorf("%w: body rendition artifact identity", ErrEmailCorrupt)
		}
		delete(roles, a.Role)
	}
	return nil
}

// PublishEmailBody uses the ordinary rendition publisher's transaction so the
// exact email association, selected rendition, and complete lexical projection
// either become visible together or remain unchanged. It returns the lexical
// generation that now serves the body.
func (s *Store) PublishEmailBody(ctx context.Context, p EmailBodyPublication) (LexicalGeneration, error) {
	var generation LexicalGeneration
	err := s.withStorageTx(ctx, func(tx *sql.Tx) error {
		v, err := selectedEmailAttachment(ctx, tx, p.EmailAttachmentID)
		if err != nil {
			return err
		}
		a, err := normalizeRenditionAttachmentRecord(p.RenditionAttachment)
		if err != nil {
			return err
		}
		profile, err := emailBodyProfileRecord(v.Evidence.Recipe)
		if err != nil {
			return err
		}
		if a.VaultID != s.VaultID() || a.ContentVersionID != v.Version.ID || !reflect.DeepEqual(a.Profile, profile) {
			return fmt.Errorf("%w: body rendition attachment source/profile", ErrEmailCorrupt)
		}
		r := metadataEmailBodyResult{Type: "email_body_result", EmailAttachmentID: p.EmailAttachmentID, BodyRecipeFingerprint: p.BodyRecipeFingerprint, State: "available", PartPath: new(p.PartPath), RenditionAttachmentID: new(a.ID)}
		if p.Reason != "" {
			r.Reason = new(p.Reason)
		}
		if err := validateEmailBodyShape(v, r); err != nil {
			return err
		}
		build, err := loadRenditionBuild(ctx, tx, a.BuildID)
		if err != nil {
			return err
		}
		if err := validateEmailBodyBuild(v, build); err != nil {
			return err
		}
		prior, err := loadEmailBodyResult(ctx, tx, p.EmailAttachmentID)
		if err == nil && !reflect.DeepEqual(prior, r) {
			return fmt.Errorf("%w: conflicting permanent body result", ErrEmailCorrupt)
		}
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if err := s.deleteSupersededEmailBodyHeads(ctx, tx, v.Version.ID, p.EmailAttachmentID); err != nil {
			return err
		}
		generation, err = extendLexicalHeadTx(ctx, tx, []string{a.BuildID}, s.postgresSchema != "")
		if err != nil {
			return err
		}
		if err := s.publishRenditionAttachmentsAndLexicalHeadsTx(ctx, tx, []renditionPublicationPair{{attachment: a, head: p.RenditionHead}}, generation.ID, nil); err != nil {
			return err
		}
		return insertEmailBodyResult(ctx, tx, v.Version.ID, r)
	})
	if err != nil {
		return LexicalGeneration{}, err
	}
	return generation, nil
}
