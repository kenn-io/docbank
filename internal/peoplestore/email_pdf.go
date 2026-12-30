package peoplestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
)

// EmailPDFReceipts discovers retained PDFs even when their renderer is absent
// or has changed. Every entry is revalidated against its exact source.
func (s *People) EmailPDFReceipts(ctx context.Context, versionID string) (_ []photostore.EmailPDFReceipt, retErr error) {
	defer func() { retErr = corestore.PreserveCanceledDBError(ctx, retErr) }()
	if err := corestore.ValidateUUIDv4(versionID); err != nil {
		return nil, fmt.Errorf("content version %q: %w", versionID, corestore.ErrNotFound)
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := corestore.ScanContentVersion(tx.QueryRowContext(ctx,
		`SELECT `+corestore.ContentVersionCols+` FROM content_versions WHERE version_id=$1`, versionID)); err != nil {
		return nil, fmt.Errorf("content version %q: %w", versionID, err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT a.profile_fingerprint FROM rendition_attachments a JOIN rendition_artifacts r ON r.build_id=a.build_id WHERE a.content_version_id=$1 AND r.role=$2 ORDER BY a.profile_fingerprint`, versionID, string(document.EvidenceArtifactPDF))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var profiles []string
	for rows.Next() {
		var profile string
		if err := rows.Scan(&profile); err != nil {
			_ = rows.Close()
			return nil, err
		}
		profiles = append(profiles, profile)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	out := make([]photostore.EmailPDFReceipt, 0, len(profiles))
	for _, profile := range profiles {
		r, err := LoadEmailPDFReceipt(ctx, tx, versionID, profile)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

// EmailPDFReceipt resolves only an exact retained attachment. A PDF has no
// rendition serving head: it cannot replace body/FTS authority.
func (s *People) EmailPDFReceipt(ctx context.Context, versionID, profileFingerprint string) (_ photostore.EmailPDFReceipt, retErr error) {
	defer func() { retErr = corestore.PreserveCanceledDBError(ctx, retErr) }()
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return photostore.EmailPDFReceipt{}, err
	}
	defer func() { _ = tx.Rollback() }()
	return LoadEmailPDFReceipt(ctx, tx, versionID, profileFingerprint)
}

// LoadEmailPDFReceipt also serves export sealing inside its existing transaction.
func LoadEmailPDFReceipt(ctx context.Context, q corestore.MetadataQuerier, versionID, profileFingerprint string) (photostore.EmailPDFReceipt, error) {
	var id string
	err := q.QueryRowContext(ctx, `SELECT attachment_id FROM rendition_attachments WHERE content_version_id=$1 AND profile_fingerprint=$2 ORDER BY attached_at,attachment_id LIMIT 1`, versionID, profileFingerprint).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return photostore.EmailPDFReceipt{}, corestore.ErrNotFound
	}
	if err != nil {
		return photostore.EmailPDFReceipt{}, err
	}
	a, err := processingstore.LoadRenditionAttachment(ctx, q, id)
	if err != nil {
		return photostore.EmailPDFReceipt{}, err
	}
	b, err := processingstore.LoadRenditionBuild(ctx, q, a.BuildID)
	if err != nil {
		return photostore.EmailPDFReceipt{}, err
	}
	if err := processingstore.ValidateRenditionArtifactRolesForProfile(a.Profile, b); err != nil {
		return photostore.EmailPDFReceipt{}, err
	}
	r, err := photostore.ValidateEmailPDFPublication(ctx, q, a, b)
	if err != nil {
		return photostore.EmailPDFReceipt{}, err
	}
	if r == nil {
		return photostore.EmailPDFReceipt{}, corestore.ErrNotFound
	}
	return *r, nil
}
