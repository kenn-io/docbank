package photostore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
)

func ExportLexicalGenerations(
	ctx context.Context, tx corestore.MetadataQuerier, write corestore.MetadataWrite,
) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT g.generation_id,g.segment_count,m.manifest_digest,g.built_at,
		       EXISTS(SELECT 1 FROM rendition_lexical_heads h
		              WHERE h.generation_id=g.generation_id)
		FROM rendition_lexical_generations g
		JOIN rendition_lexical_generation_manifests m ON m.generation_id=g.generation_id
		WHERE EXISTS(
		         SELECT 1 FROM rendition_lexical_heads h WHERE h.generation_id=g.generation_id
		      ) OR EXISTS(
		         SELECT 1 FROM rendition_jobs j
		         WHERE j.lexical_generation_id=g.generation_id
		           AND j.phase IN ('generation_staged','published')
		      ) OR EXISTS(
		         SELECT 1 FROM current_rendition_roots r
		         WHERE r.target_kind='lexical_generation' AND r.target_id=g.generation_id
		           AND r.root_kind IN ('retention','audit','job')
		      )
		ORDER BY g.generation_id`)
	if err != nil {
		return fmt.Errorf("exporting lexical generations: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var records []processingstore.MetadataLexicalGeneration
	for rows.Next() {
		record := processingstore.MetadataLexicalGeneration{Type: processingstore.MetadataLexicalGenerationType}
		if err := rows.Scan(&record.GenerationID, &record.SegmentCount,
			&record.ManifestDigest, &record.BuiltAt, &record.Headed); err != nil {
			return fmt.Errorf("scanning lexical generation metadata: %w", err)
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("exporting lexical generations: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("closing lexical generation metadata: %w", err)
	}
	for _, record := range records {
		record.BuildIDs, err = processingstore.LexicalGenerationBuildIDsQuery(ctx, tx, record.GenerationID)
		if err != nil {
			return err
		}
		segments, err := ReadLexicalManifestRowsTx(ctx, tx, record.GenerationID, "")
		if err != nil {
			return err
		}
		record.ManifestDigest = LexicalManifestDigest(segments)
		record.BuildDigest = LexicalBuildDigest(record.BuildIDs)
		if err := write(record); err != nil {
			return err
		}
	}
	return nil
}

// VerifyRenditionBlobAuthority verifies the relational and physical-catalog
// location authority for every retained rendition source and artifact,
// including staged builds that are not currently attached to a document
// version. VerifyRenditionBlobBytes separately reads and verifies each location.
func (s *Photos) VerifyRenditionBlobAuthority(ctx context.Context) error {
	return s.verifyRenditionBlobAuthority(ctx, false)
}

// VerifyRestoredRenditionBlobAuthority allows vector payload locations to be
// omitted during restore. All other physical catalog authority remains required.
func (s *Photos) VerifyRestoredRenditionBlobAuthority(ctx context.Context) error {
	return s.verifyRenditionBlobAuthority(ctx, true)
}

func (s *Photos) verifyRenditionBlobAuthority(ctx context.Context, allowMissingVectorPayloads bool) (retErr error) {
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("starting processing blob verification: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, tx.Rollback()) }()
	if err := ValidateProcessingMetadataState(ctx, tx, s.PostgresSchema != ""); err != nil {
		return fmt.Errorf("validating processing blob authority: %w", err)
	}
	if err := processingstore.ValidateEmbeddingMetadataState(ctx, tx); err != nil {
		return fmt.Errorf("validating embedding blob authority: %w", err)
	}
	if err := processingstore.VerifyRenditionBlobCatalogAuthority(ctx, tx, allowMissingVectorPayloads); err != nil {
		return fmt.Errorf("verifying processing blob authority: %w", err)
	}
	return nil
}

func ValidateProcessingMetadataState(ctx context.Context, tx corestore.MetadataQuerier, postgres bool) error {
	backedUpJobs := processingstore.BackedUpRenditionJobs(corestore.MetadataJSONDialect{Postgres: postgres})
	if err := processingstore.ValidateProcessingConsentState(ctx, tx); err != nil {
		return err
	}
	if err := processingstore.ValidateProcessingBlobReferences(ctx, tx); err != nil {
		return err
	}
	profileIDs, err := processingstore.LoadProcessingMetadataIDs(
		ctx, tx, "processing profile", `SELECT profile_fingerprint FROM processing_profiles ORDER BY profile_fingerprint`,
	)
	if err != nil {
		return err
	}
	for _, id := range profileIDs {
		profile, err := processingstore.LoadProcessingProfile(ctx, tx, id)
		if err != nil {
			return fmt.Errorf("reading processing profile %s: %w", id, err)
		}
		if _, err := processingstore.NormalizeProcessingProfileRecord(profile); err != nil {
			return fmt.Errorf("invalid processing profile %s: %w", id, err)
		}
	}
	if err := processingstore.ValidateRenditionJobExecutionProfiles(ctx, tx); err != nil {
		return err
	}

	buildIDs, err := processingstore.LoadProcessingMetadataIDs(
		ctx, tx, "rendition build", `SELECT build_id FROM rendition_builds ORDER BY build_id`,
	)
	if err != nil {
		return err
	}
	for _, id := range buildIDs {
		build, err := processingstore.LoadRenditionBuild(ctx, tx, id)
		if err != nil {
			return fmt.Errorf("reading rendition build %s: %w", id, err)
		}
		if _, err := processingstore.NormalizeRenditionBuildRecord(build); err != nil {
			return fmt.Errorf("invalid rendition build %s: %w", id, err)
		}
		if err := processingstore.ValidateRenditionBuildStateTx(ctx, tx, id); err != nil {
			return err
		}
	}

	checks := []struct {
		name  string
		query string
	}{
		{"rendition build belongs to another vault", `
			SELECT EXISTS(
			  SELECT 1 FROM rendition_builds b
			  WHERE b.vault_uid != (SELECT vault_uid FROM vault_metadata WHERE singleton=1)
			)`},
		{"rendition attachment profile identity disagrees", `
			SELECT EXISTS(
			  SELECT 1 FROM rendition_attachments a
			  JOIN processing_profiles p ON p.profile_fingerprint=a.profile_fingerprint
			  WHERE a.retention_disclosure_fingerprint != p.retention_disclosure_fingerprint
			     OR a.attachment_policy_fingerprint != p.attachment_policy_fingerprint
			     OR a.consent_fingerprint != p.consent_fingerprint
			     OR a.rendition_disclosure_fingerprint != p.rendition_disclosure_fingerprint
			     OR a.trust_boundary != p.trust_boundary
			)`},
		{"rendition attachment component identity disagrees", `
			SELECT EXISTS(
			  SELECT 1 FROM rendition_attachments a
			  JOIN processing_profiles p ON p.profile_fingerprint=a.profile_fingerprint
			  JOIN rendition_builds b ON b.build_id=a.build_id
			  WHERE b.rendition_request_fingerprint != p.rendition_request_fingerprint
			     OR b.evidence_lexical_fingerprint != p.evidence_lexical_fingerprint
			)`},
		{"rendition attachment source identity disagrees", `
			SELECT EXISTS(
			  SELECT 1 FROM rendition_attachments a
			  JOIN content_versions v ON v.version_id=a.content_version_id
			  JOIN rendition_builds b ON b.build_id=a.build_id
			  WHERE v.blob_hash != b.source_sha256 OR a.vault_uid != b.vault_uid
			)`},
		{"rendition head does not resolve through exact attachment", `
			SELECT EXISTS(
			  SELECT 1 FROM rendition_heads h
			  LEFT JOIN rendition_attachments a
			    ON a.attachment_id=h.attachment_id
			   AND a.content_version_id=h.content_version_id
			   AND a.profile_fingerprint=h.profile_fingerprint
			  WHERE a.attachment_id IS NULL
			)`},
		{"rendition job belongs to another vault", `
			SELECT EXISTS(
			  SELECT 1 FROM rendition_jobs j
			  WHERE j.vault_uid != (SELECT vault_uid FROM vault_metadata WHERE singleton=1)
			)`},
		{"rendition job waiter authority disagrees", `
			SELECT EXISTS(
			  SELECT 1 FROM rendition_job_waiters w
			  JOIN rendition_jobs j ON j.job_id=w.job_id
			  JOIN content_versions v ON v.version_id=w.content_version_id
			  JOIN processing_profiles p ON p.profile_fingerprint=w.profile_fingerprint
			  WHERE v.blob_hash != j.source_sha256
			     OR p.rendition_request_fingerprint != j.rendition_request_fingerprint
			     OR p.evidence_lexical_fingerprint != j.evidence_lexical_fingerprint
			     OR p.rendition_disclosure_fingerprint != w.disclosure_fingerprint
			)`},
		{"rendition job selected waiter is missing", `
			SELECT EXISTS(
			  SELECT 1 FROM rendition_jobs j
			  LEFT JOIN rendition_job_waiters w
			    ON w.waiter_id=j.selected_waiter_id AND w.job_id=j.job_id
			  WHERE j.selected_waiter_id IS NOT NULL AND w.waiter_id IS NULL
			)`},
		{"rendition job staged build is missing", `
			SELECT EXISTS(
			  SELECT 1 FROM rendition_jobs j
			  LEFT JOIN rendition_builds b ON b.build_id=j.job_id
			  WHERE j.phase IN ('build_staged','generation_staged','published')
			    AND b.build_id IS NULL AND ` + "j." + backedUpJobs + `
			)`},
	}
	for _, check := range checks {
		var failed bool
		if err := tx.QueryRowContext(ctx, check.query).Scan(&failed); err != nil {
			return fmt.Errorf("validating processing metadata (%s): %w", check.name, err)
		}
		if failed {
			return errors.New(check.name)
		}
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT attachment_id,vault_uid,content_version_id,build_id,profile_fingerprint,attached_at
		FROM rendition_attachments ORDER BY attachment_id`)
	if err != nil {
		return err
	}
	type attachmentPolicyBinding struct{ id, buildID, profileID string }
	bindings := make([]attachmentPolicyBinding, 0)
	for rows.Next() {
		var id, vaultID, contentVersionID, buildID, profileID, attachedAt string
		if err := rows.Scan(&id, &vaultID, &contentVersionID, &buildID, &profileID, &attachedAt); err != nil {
			_ = rows.Close()
			return err
		}
		if err := processingstore.ValidateCatalogSHA256(id, "rendition attachment ID"); err != nil {
			_ = rows.Close()
			return err
		}
		if err := corestore.CheckMetadataTime("rendition attachment attached_at", attachedAt); err != nil {
			_ = rows.Close()
			return err
		}
		bindings = append(bindings, attachmentPolicyBinding{id: id, buildID: buildID, profileID: profileID})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, binding := range bindings {
		profile, err := processingstore.LoadProcessingProfile(ctx, tx, binding.profileID)
		if err != nil {
			return err
		}
		build, err := processingstore.LoadRenditionBuild(ctx, tx, binding.buildID)
		if err != nil {
			return err
		}
		if err := processingstore.ValidateRenditionArtifactRolesForProfile(profile, build); err != nil {
			return fmt.Errorf("invalid restored rendition attachment: %w", err)
		}
		bindingPDF, err := processingstore.EmailPDFBinding(profile)
		if err != nil {
			return err
		}
		if bindingPDF != nil {
			attachment, err := processingstore.LoadRenditionAttachment(ctx, tx, binding.id)
			if err != nil {
				return err
			}
			if _, err := ValidateEmailPDFPublication(ctx, tx, attachment, build); err != nil {
				return fmt.Errorf("invalid restored email PDF attachment: %w", err)
			}
		}
	}
	rows, err = tx.QueryContext(ctx, `SELECT content_version_id,profile_fingerprint,attachment_id,published_at FROM rendition_heads`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var record corestore.RenditionHeadRecord
		if err := rows.Scan(&record.ContentVersionID, &record.ProcessingProfileFingerprint,
			&record.AttachmentID, &record.PublishedAt); err != nil {
			return err
		}
		if err := processingstore.ValidateRenditionHeadRecord(record); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	var missingJobGeneration bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM rendition_jobs j
		LEFT JOIN rendition_lexical_generations g
		  ON g.generation_id=j.lexical_generation_id
		WHERE (j.phase='generation_staged' AND j.lexical_generation_id IS NULL)
		   OR (j.lexical_generation_id IS NOT NULL AND g.generation_id IS NULL)
	)`).Scan(&missingJobGeneration); err != nil {
		return fmt.Errorf("validating rendition job staged generation: %w", err)
	}
	if missingJobGeneration {
		return errors.New("rendition job staged generation is missing")
	}
	var generationID string
	err = tx.QueryRowContext(ctx, `SELECT generation_id FROM rendition_lexical_heads
		WHERE singleton=1`).Scan(&generationID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("reading restored lexical head: %w", err)
	}
	if err == nil {
		if err := ValidateLexicalGenerationCoversCurrentHeadsTx(ctx, tx, generationID); err != nil {
			return err
		}
	}
	return processingstore.ValidateCurrentRenditionRootState(ctx, tx)
}
