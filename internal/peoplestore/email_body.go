package peoplestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
)

// StageEmailBodyBuild preserves the first completion time of a shared body build.
func (s *People) StageEmailBodyBuild(ctx context.Context, record processingstore.RenditionBuildRecord) error {
	normalized, err := processingstore.NormalizeRenditionBuildRecord(record)
	if err != nil {
		return fmt.Errorf("staging email body build: %w", err)
	}
	if normalized.VaultID != s.Vault {
		return fmt.Errorf("staging email body build: vault %q does not match store vault %q", normalized.VaultID, s.Vault)
	}
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		var completedAt string
		err := tx.QueryRowContext(ctx, `SELECT completed_at FROM rendition_builds WHERE build_id=$1`, normalized.ID).Scan(&completedAt)
		if err == nil {
			normalized.CompletedAt = completedAt
		} else if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("reading email body completion: %w", err)
		}
		return processingstore.StageRenditionBuildTx(ctx, tx, normalized, s.PostgresSchema != "")
	})
}

func selectedEmailAttachment(ctx context.Context, q corestore.MetadataQuerier, id string) (photostore.EmailMetadataView, error) {
	a, err := photostore.LoadEmailAttachment(ctx, q, id)
	if err != nil {
		return photostore.EmailMetadataView{}, err
	}
	v, err := photostore.EmailVersion(ctx, q, a.ContentVersionID)
	if err != nil {
		return photostore.EmailMetadataView{}, err
	}
	view, err := photostore.LoadEmailMetadataView(ctx, q, v, "")
	if err != nil {
		return view, err
	}
	if view.Attachment.ID != id {
		return view, fmt.Errorf("%w: email attachment is no longer selected", processingstore.ErrEmailCorrupt)
	}
	suppressed, err := photostore.EmailBodySuppressed(ctx, q, view)
	if err != nil {
		return view, err
	}
	if suppressed {
		return view, photostore.ErrEmailDerivativeSuppressed
	}
	return view, nil
}

func insertEmailBodyResult(ctx context.Context, tx *sql.Tx, versionID string, r photostore.MetadataEmailBodyResult) error {
	old, err := photostore.LoadEmailBodyResult(ctx, tx, r.EmailAttachmentID)
	if err == nil {
		if !reflect.DeepEqual(old, r) {
			return fmt.Errorf("%w: conflicting permanent body result", processingstore.ErrEmailCorrupt)
		}
		return nil
	}
	if !errors.Is(err, corestore.ErrNotFound) {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO email_body_results(email_attachment_id,body_recipe_fingerprint,state,part_path,rendition_attachment_id,reason) VALUES($1,$2,$3,$4,$5,$6)`, r.EmailAttachmentID, r.BodyRecipeFingerprint, r.State, r.PartPath, r.RenditionAttachmentID, r.Reason)
	// Available bodies emit through rendition-head publication.
	if err == nil && r.RenditionAttachmentID == nil {
		return corestore.RecordProcessedTx(ctx, tx, versionID, "")
	}
	return err
}

func (s *People) RecordEmailBodyUnavailable(ctx context.Context, emailAttachmentID, bodyRecipeFingerprint string, partPath *string, reason string) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		v, err := selectedEmailAttachment(ctx, tx, emailAttachmentID)
		if err != nil {
			return err
		}
		r := photostore.MetadataEmailBodyResult{Type: "email_body_result", EmailAttachmentID: emailAttachmentID, BodyRecipeFingerprint: bodyRecipeFingerprint, State: "unavailable", PartPath: partPath, Reason: new(reason)}
		if err := photostore.ValidateEmailBodyShape(v, r); err != nil {
			return err
		}
		return insertEmailBodyResult(ctx, tx, v.Version.ID, r)
	})
}

// PublishEmailBody uses the ordinary rendition publisher's transaction so the
// exact email association, selected rendition, and complete lexical projection
// either become visible together or remain unchanged. It returns the lexical
// generation that now serves the body.
func (s *People) PublishEmailBody(ctx context.Context, p EmailBodyPublication) (processingstore.LexicalGeneration, error) {
	var generation processingstore.LexicalGeneration
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		v, err := selectedEmailAttachment(ctx, tx, p.EmailAttachmentID)
		if err != nil {
			return err
		}
		a, err := processingstore.NormalizeRenditionAttachmentRecord(p.RenditionAttachment)
		if err != nil {
			return err
		}
		profile, err := photostore.EmailBodyProfileRecord(v.Evidence.Recipe)
		if err != nil {
			return err
		}
		if a.VaultID != s.VaultID() || a.ContentVersionID != v.Version.ID || !reflect.DeepEqual(a.Profile, profile) {
			return fmt.Errorf("%w: body rendition attachment source/profile", processingstore.ErrEmailCorrupt)
		}
		r := photostore.MetadataEmailBodyResult{Type: "email_body_result", EmailAttachmentID: p.EmailAttachmentID, BodyRecipeFingerprint: p.BodyRecipeFingerprint, State: "available", PartPath: new(p.PartPath), RenditionAttachmentID: new(a.ID)}
		if err := photostore.ValidateEmailBodyShape(v, r); err != nil {
			return err
		}
		build, err := processingstore.LoadRenditionBuild(ctx, tx, a.BuildID)
		if err != nil {
			return err
		}
		if err := photostore.ValidateEmailBodyBuild(v, build); err != nil {
			return err
		}
		prior, err := photostore.LoadEmailBodyResult(ctx, tx, p.EmailAttachmentID)
		if err == nil && !reflect.DeepEqual(prior, r) {
			return fmt.Errorf("%w: conflicting permanent body result", processingstore.ErrEmailCorrupt)
		}
		if err != nil && !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		if err := s.MigrateBeforeFirstLexicalHeadTx(ctx, tx); err != nil {
			return err
		}
		generation, err = querystore.ExtendLexicalHeadTx(ctx, tx, []string{a.BuildID}, s.PostgresSchema != "")
		if err != nil {
			return err
		}
		if err := s.PublishRenditionAttachmentsAndLexicalHeadsTx(ctx, tx, []querystore.RenditionPublicationPair{{Attachment: a, Head: p.RenditionHead}}, generation.ID, nil); err != nil {
			return err
		}
		return insertEmailBodyResult(ctx, tx, v.Version.ID, r)
	})
	if err != nil {
		return processingstore.LexicalGeneration{}, err
	}
	return generation, nil
}
