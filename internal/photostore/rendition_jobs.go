package photostore

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
)

// EnqueueRenditionJob creates or joins the one immutable source/profile build.
func (s *Photos) EnqueueRenditionJob(
	ctx context.Context, request processingstore.RenditionJobRequest,
) (processingstore.RenditionJob, processingstore.RenditionJobWaiter, error) {
	profile, err := processingstore.NormalizeProcessingProfileRecord(request.Profile)
	if err != nil {
		return processingstore.RenditionJob{}, processingstore.RenditionJobWaiter{}, fmt.Errorf("%w: %w", processingstore.ErrInvalidRenditionJobRequest, err)
	}
	policy, err := processingstore.NormalizeCapturedArtifactPolicyV1(request.CapturedArtifactPolicy)
	if err != nil {
		return processingstore.RenditionJob{}, processingstore.RenditionJobWaiter{}, fmt.Errorf("%w: %w", processingstore.ErrInvalidRenditionJobRequest, err)
	}
	executionJSON, executionFingerprint, err := document.CanonicalRenditionExecutionIdentityV1(
		request.ExecutionIdentity)
	if err != nil {
		return processingstore.RenditionJob{}, processingstore.RenditionJobWaiter{}, fmt.Errorf(
			"%w: execution identity: %w", processingstore.ErrInvalidRenditionJobRequest, err)
	}
	var executableProfile document.ProcessingProfileV1
	if err := json.Unmarshal(
		profile.CanonicalProfile, &executableProfile, json.RejectUnknownMembers(true)); err != nil ||
		executableProfile.Rendition == nil {
		return processingstore.RenditionJob{}, processingstore.RenditionJobWaiter{}, fmt.Errorf(
			"%w: profile has no executable rendition binding", processingstore.ErrInvalidRenditionJobRequest)
	}
	if err := document.ValidateRenditionExecutionProfileV1(
		request.ExecutionIdentity, executableProfile); err != nil {
		return processingstore.RenditionJob{}, processingstore.RenditionJobWaiter{}, fmt.Errorf(
			"%w: execution identity does not match immutable profile", processingstore.ErrInvalidRenditionJobRequest)
	}
	if err := processingstore.ValidateCapturedArtifactPolicyForProfile(policy, executableProfile); err != nil {
		return processingstore.RenditionJob{}, processingstore.RenditionJobWaiter{}, fmt.Errorf(
			"%w: captured artifact policy: %w", processingstore.ErrInvalidRenditionJobRequest, err)
	}
	authority, err := processingstore.NormalizeConsentAuthority(request.Authorization)
	if err != nil {
		return processingstore.RenditionJob{}, processingstore.RenditionJobWaiter{}, fmt.Errorf("%w: %w", processingstore.ErrInvalidRenditionJobRequest, err)
	}
	if authority.Profile != profile.Fingerprint ||
		authority.Disclosure != profile.RenditionDisclosureFingerprint {
		return processingstore.RenditionJob{}, processingstore.RenditionJobWaiter{}, fmt.Errorf(
			"%w: authorization does not match the exact profile disclosure", processingstore.ErrInvalidRenditionJobRequest)
	}
	if err := processingstore.ValidateRenditionWaiterInputClasses(authority.Inputs, request.ExecutionIdentity.Upload.InputKind); err != nil {
		return processingstore.RenditionJob{}, processingstore.RenditionJobWaiter{}, fmt.Errorf("%w: %w", processingstore.ErrInvalidRenditionJobRequest, err)
	}
	if !slices.Equal(authority.Retained, policy.RetainedRoles()) {
		return processingstore.RenditionJob{}, processingstore.RenditionJobWaiter{}, fmt.Errorf(
			"%w: authorization retained artifact classes do not match captured policy", processingstore.ErrInvalidRenditionJobRequest)
	}
	if err := corestore.ValidateUUIDv4(request.ContentVersionID); err != nil {
		return processingstore.RenditionJob{}, processingstore.RenditionJobWaiter{}, fmt.Errorf(
			"enqueueing rendition job: content version: %w", corestore.ErrNotFound)
	}

	var job processingstore.RenditionJob
	var waiter processingstore.RenditionJobWaiter
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		var sourceSHA256, filename string
		var currentSource, liveSource bool
		if err := tx.QueryRowContext(ctx,
			`SELECT v.blob_hash,n.name,n.current_version_id=v.version_id,n.trashed_at IS NULL
			 FROM content_versions v JOIN nodes n ON n.id=v.node_id WHERE v.version_id=$1`, request.ContentVersionID,
		).Scan(&sourceSHA256, &filename, &currentSource, &liveSource); errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("content version: %w", corestore.ErrNotFound)
		} else if err != nil {
			return fmt.Errorf("reading content version: %w", err)
		}
		// PDFs retain exact historical versions without publishing serving heads.
		if !liveSource || !currentSource && executableProfile.Rendition.EmailPDF == nil ||
			request.ExecutionIdentity.Authorization.DiscloseFilename &&
				request.ExecutionIdentity.Upload.Filename != filename {
			return processingstore.ErrRenditionJobStaleAuthority
		}
		derived := request.ExecutionIdentity.Upload.InputKind == document.RenditionInputDerivedUpload
		if derived {
			if inputErr := processingstore.PhotoDescriptionInputTx(ctx, tx, request.ExecutionIdentity, request.ContentVersionID, sourceSHA256); inputErr != nil {
				return inputErr
			}
		} else if binding := request.ExecutionIdentity.Upload.InputBinding; binding != "" {
			visible, err := processingstore.MediaInputBindingVisibleForSourceTx(
				ctx, tx, request.Authorization.Principal, binding, sourceSHA256, s.PostgresSchema != "")
			if err != nil {
				return err
			}
			if !visible {
				return processingstore.ErrRenditionJobStaleAuthority
			}
		}
		if err := processingstore.EnsureProcessingProfileTx(ctx, tx, profile, s.PostgresSchema != ""); err != nil {
			return err
		}
		policyFingerprint := processingstore.DigestCatalogJSON(policy.Canonical)
		jobID := processingstore.RenditionSharedBuildID(s.Vault, sourceSHA256,
			profile.RenditionRequestFingerprint, profile.EvidenceLexicalFingerprint,
			policyFingerprint, executionFingerprint)
		if !derived && request.ExecutionIdentity.Upload.SHA256 != sourceSHA256 ||
			request.ExecutionIdentity.Authorization.SourceSHA256 != sourceSHA256 {
			return fmt.Errorf("%w: rendition execution identity does not match exact source authority", processingstore.ErrRenditionJobStaleAuthority)
		}
		if request.ExecutionIdentity.Upload.InputKind == document.RenditionInputOriginalFile {
			err := func() (retErr error) {
				heldSQL := `j.state IN ('queued','running','retry_wait') AND (j.provider_resume_handle IS NOT NULL AND j.execution_snapshot_json IS NOT NULL OR ` + s.DoclingRecordingSQL() + `)`
				rows, err := tx.QueryContext(ctx, `SELECT j.job_id,j.execution_identity_json,j.execution_identity_fingerprint,
 `+heldSQL+` AS held
 FROM rendition_jobs j
 WHERE j.source_sha256=$1 AND j.rendition_request_fingerprint=$2
 AND j.evidence_lexical_fingerprint=$3 AND j.captured_artifact_policy_fingerprint=$4
 AND (EXISTS(SELECT 1 FROM rendition_heads h JOIN rendition_attachments a ON a.attachment_id=h.attachment_id
   WHERE h.content_version_id=$5 AND a.build_id=j.job_id)
  OR `+heldSQL+`
   AND NOT EXISTS(SELECT 1 FROM rendition_jobs WHERE job_id=$6 AND state<>'failed'))
 ORDER BY held,j.job_id`,
					sourceSHA256, profile.RenditionRequestFingerprint, profile.EvidenceLexicalFingerprint,
					policyFingerprint, request.ContentVersionID, jobID)
				if err != nil {
					return err
				}
				defer func() { retErr = errors.Join(retErr, rows.Close()) }()
				for rows.Next() {
					var retainedID, retainedJSON, retainedFingerprint string
					var held bool
					if err := rows.Scan(&retainedID, &retainedJSON, &retainedFingerprint, &held); err != nil {
						return err
					}
					stored, err := document.ParseRenditionExecutionIdentityV1([]byte(retainedJSON))
					if err != nil {
						return err
					}
					stored.Upload.CapabilityRecordChecksum, stored.Upload.ProviderMetadataChecksum = request.ExecutionIdentity.Upload.CapabilityRecordChecksum, request.ExecutionIdentity.Upload.ProviderMetadataChecksum
					stored.Authorization.CapabilityRecordChecksum, stored.Authorization.ProviderMetadataChecksum = request.ExecutionIdentity.Authorization.CapabilityRecordChecksum, request.ExecutionIdentity.Authorization.ProviderMetadataChecksum
					stored.Upload.Rereads = "" // a reread of the head's build must not match it
					_, matchingFingerprint, err := document.CanonicalRenditionExecutionIdentityV1(stored)
					if err != nil {
						return err
					}
					if matchingFingerprint == executionFingerprint {
						if held {
							return processingstore.ErrRenditionJobUnfinished
						}
						jobID, executionJSON, executionFingerprint = retainedID, jsontext.Value(retainedJSON), retainedFingerprint
						break
					}
				}
				return rows.Err()
			}()
			if err != nil {
				return fmt.Errorf("checking retained rendition execution: %w", err)
			}
		}
		buildSuppressed, err := processingstore.DerivativeBuildSuppressedTx(ctx, tx, sourceSHA256, jobID)
		if err != nil {
			return fmt.Errorf("checking rendition job build suppression: %w", err)
		}
		attachmentSuppressed, err := processingstore.DerivativeAttachmentSuppressedTx(
			ctx, tx, sourceSHA256, request.ContentVersionID, profile.Fingerprint, jobID)
		if err != nil {
			return fmt.Errorf("checking rendition job attachment suppression: %w", err)
		}
		if buildSuppressed || attachmentSuppressed {
			return fmt.Errorf("rendition job has active derivative purge authority: %w",
				processingstore.ErrRenditionJobStaleAuthority)
		}
		nowTime := corestore.Now().UTC()
		now := nowTime.Format(corestore.TimestampLayout)
		admissionAuthorization, err := processingstore.AuthorizeProviderOperationTx(
			ctx, tx, s.Vault, request.Authorization, nowTime, s.PostgresSchema != "")
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO rendition_jobs(
				job_id,vault_uid,source_sha256,rendition_request_fingerprint,
				evidence_lexical_fingerprint,captured_artifact_policy_fingerprint,
				execution_identity_fingerprint,execution_identity_json,
				captured_artifact_policy_json,state,phase,available_at,created_at,updated_at
			) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,'queued','queued',$10,$11,$12)
			ON CONFLICT(job_id) DO NOTHING`,
			jobID, s.Vault, sourceSHA256, profile.RenditionRequestFingerprint,
			profile.EvidenceLexicalFingerprint, policyFingerprint, executionFingerprint,
			string(executionJSON), string(policy.Canonical),
			now, now, now); err != nil {
			return fmt.Errorf("creating rendition job: %w", err)
		}
		var storedExecution string
		if err := tx.QueryRowContext(ctx, `SELECT execution_identity_fingerprint
			FROM rendition_jobs WHERE job_id=$1`, jobID).Scan(&storedExecution); err != nil {
			return fmt.Errorf("reading shared rendition job identity: %w", err)
		}
		if storedExecution != executionFingerprint {
			return errors.New("shared rendition build has an incompatible execution identity")
		}
		if _, err := tx.ExecContext(ctx, `UPDATE rendition_jobs SET claim_epoch=`+corestore.MetadataJSONDialect{Postgres: s.PostgresSchema != ""}.Maximum()+`(
			claim_epoch,COALESCE((SELECT MAX(fencing_token) FROM current_rendition_roots
			WHERE root_id IN ($1,$2)),0)) WHERE job_id=$3`,
			corestore.StoredString(s.PostgresSchema != "", processingstore.RenditionJobRootID("build", jobID)), corestore.StoredString(s.PostgresSchema != "", processingstore.RenditionJobRootID("generation", jobID)),
			jobID); err != nil {
			return fmt.Errorf("synchronizing rendition job fencing epoch: %w", err)
		}
		// A new authorization may reopen only an explicitly safe authority
		// failure. Resolve that transition before adding a waiter so terminal
		// builds cannot retain a waiter that no worker is allowed to service.
		if _, err := tx.ExecContext(ctx, `UPDATE rendition_jobs SET
			state='queued',claim_owner=NULL,lease_expires_at=NULL,available_at=$1,
			provider_started=0,provider_resume_handle=NULL,selected_waiter_id=NULL,
			authorization_grant_id=NULL,authorization_incarnation_id=NULL,
			authorization_revocation_fence=NULL,failure_code=NULL,updated_at=$2
			WHERE job_id=$3 AND state='failed'
			  AND phase IN ('queued','build_staged','generation_staged')
			  AND failure_code IN ('consent','stale_authority','pdf_password_required')`, now, now, jobID); err != nil {
			return fmt.Errorf("requeueing safe rendition authority failure: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE rendition_jobs SET
			state='queued',claim_owner=NULL,lease_expires_at=NULL,available_at=$1,
			selected_waiter_id=NULL,authorization_grant_id=NULL,
			authorization_incarnation_id=NULL,authorization_revocation_fence=NULL,
			failure_code=NULL,updated_at=$2
			WHERE job_id=$3 AND state='failed' AND phase='provider'
			  AND provider_resume_handle IS NOT NULL AND execution_snapshot_json IS NOT NULL
			  AND failure_code IN ('consent','stale_authority')`, now, now, jobID); err != nil {
			return fmt.Errorf("requeueing sealed rendition resume after authority failure: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE rendition_jobs SET
			state='queued',phase='queued',claim_owner=NULL,lease_expires_at=NULL,available_at=$1,
			provider_started=0,provider_resume_handle=NULL,execution_snapshot_json=NULL,selected_waiter_id=NULL,
			authorization_grant_id=NULL,authorization_incarnation_id=NULL,authorization_revocation_fence=NULL,
			failure_code=NULL,updated_at=$2
			WHERE job_id=$3 AND state='failed' AND phase='provider' AND failure_code='provider_task_failed'`, now, now, jobID); err != nil {
			return fmt.Errorf("requeueing retained worker task: %w", err)
		}
		if request.ExplicitStart {
			if _, err := tx.ExecContext(ctx, processingstore.RequeueRenditionSQL+`,provider_attempts=0
				WHERE job_id=$2 AND (
					(state='failed' AND phase IN ('queued','provider')
					 AND failure_code IN ('terminal','provider_authentication','unsupported_input','provider_rejected'))
					OR ($3 AND provider_resume_handle IS NULL AND (
						state='operator_required' OR
						(state='failed' AND phase='provider' AND failure_code='consent')
					))
				)`, now, jobID, request.RetryUnknownOutcome); err != nil {
				return fmt.Errorf("requeueing failed rendition on request: %w", err)
			}
		}
		var state processingstore.RenditionJobState
		var failure sql.NullString
		if err := tx.QueryRowContext(ctx,
			`SELECT state,failure_code FROM rendition_jobs WHERE job_id=$1`, jobID).Scan(&state, &failure); err != nil {
			return fmt.Errorf("checking rendition job join state: %w", err)
		}
		switch state {
		case processingstore.RenditionJobOperatorRequired:
			return processingstore.ErrRenditionJobOperatorRequired
		case processingstore.RenditionJobFailed:
			code, characters, limit, valid := processingstore.DecodeRenditionFailure(processingstore.RenditionFailureCode(failure.String))
			if !valid {
				return errors.New("rendition job has invalid durable status")
			}
			return &processingstore.RenditionJobFailedError{Code: code, Characters: characters, CharacterLimit: limit}
		case processingstore.RenditionJobQueued, processingstore.RenditionJobRunning, processingstore.RenditionJobRetryWait,
			processingstore.RenditionJobCompleted:
		}
		waiterID := processingstore.RenditionScopedID("waiter", jobID, request.ContentVersionID,
			profile.Fingerprint, authority.Principal, authority.Scope, authority.Disclosure,
			authority.InputsJSON, authority.RetainedJSON, admissionAuthorization.GrantID,
			admissionAuthorization.ProcessingIncarnationID,
			strconv.FormatInt(admissionAuthorization.RevocationFence, 10))
		attachmentID := processingstore.RenditionAttachmentID(jobID, request.ContentVersionID,
			profile.Fingerprint)
		waiterResult, err := tx.ExecContext(ctx, `
			INSERT INTO rendition_job_waiters(
				waiter_id,job_id,content_version_id,profile_fingerprint,principal,scope,
				disclosure_fingerprint,input_classes_json,retained_classes_json,
				authorization_grant_id,authorization_incarnation_id,authorization_revocation_fence,
				state,failure_code,
				attachment_id,created_at,updated_at
			) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,'waiting',NULL,$13,$14,$15)
			ON CONFLICT(waiter_id) DO UPDATE SET
				state='waiting',failure_code=NULL,updated_at=excluded.updated_at`,
			waiterID, jobID, request.ContentVersionID, profile.Fingerprint,
			corestore.StoredString(s.PostgresSchema != "", authority.Principal), corestore.StoredString(s.PostgresSchema != "", authority.Scope), authority.Disclosure,
			authority.InputsJSON, authority.RetainedJSON, admissionAuthorization.GrantID,
			admissionAuthorization.ProcessingIncarnationID,
			admissionAuthorization.RevocationFence, attachmentID, now, now)
		if err != nil {
			return fmt.Errorf("joining rendition job: %w", err)
		}
		if derived && request.ExplicitStart && request.ExecutionIdentity.Authorization.ProviderID != document.FaceDetectionProviderID {
			if _, err := tx.ExecContext(ctx, `INSERT INTO photo_description_explicit_waiters(waiter_id) VALUES($1) ON CONFLICT DO NOTHING`, waiterID); err != nil {
				return fmt.Errorf("recording explicit start: %w", err)
			}
		}
		if _, err := waiterResult.RowsAffected(); err != nil {
			return fmt.Errorf("checking rendition job waiter: %w", err)
		}
		if derived {
			// A waiter that an explicit start created stays explicit when an automatic request joins it.
			explicit := request.ExplicitStart
			if !explicit && request.ExecutionIdentity.Authorization.ProviderID != document.FaceDetectionProviderID {
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM photo_description_explicit_waiters WHERE waiter_id=$1)`, waiterID).Scan(&explicit); err != nil {
					return fmt.Errorf("reading explicit start: %w", err)
				}
			}
			var joinErr error
			job, waiter, joinErr = joinPhotoDescriptionTx(ctx, tx, jobID, waiterID, request.ContentVersionID, profile.RenditionRequestFingerprint, explicit, now, request.ExecutionIdentity.Authorization.ProviderID == document.FaceDetectionProviderID)
			return joinErr
		}
		var alreadyActive bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
				SELECT 1 FROM rendition_heads h
				JOIN rendition_attachments a ON a.attachment_id=h.attachment_id
				WHERE h.content_version_id=$1 AND h.profile_fingerprint=$2
				  AND a.attachment_id=$3 AND a.build_id=$4
			)`, request.ContentVersionID, profile.Fingerprint, attachmentID, jobID).Scan(
			&alreadyActive); err != nil {
			return fmt.Errorf("checking active rendition waiter: %w", err)
		}
		if binding, err := processingstore.EmailPDFBinding(profile); err != nil {
			return err
		} else if binding != nil {
			attachment, err := processingstore.LoadRenditionAttachment(ctx, tx, attachmentID)
			if err == nil {
				build, err := processingstore.LoadRenditionBuild(ctx, tx, jobID)
				if err != nil {
					return err
				}
				if _, err = ValidateEmailPDFPublication(ctx, tx, attachment, build); err != nil {
					return err
				}
				alreadyActive = true
			} else if !errors.Is(err, corestore.ErrNotFound) {
				return err
			}
		}
		if alreadyActive {
			if _, err := tx.ExecContext(ctx, `UPDATE rendition_job_waiters
					SET state='published',failure_code=NULL,updated_at=$1 WHERE waiter_id=$2`, now, waiterID); err != nil {
				return fmt.Errorf("joining active rendition waiter: %w", err)
			}
		} else {
			build, buildErr := processingstore.LoadRenditionBuild(ctx, tx, jobID)
			if buildErr != nil && !errors.Is(buildErr, corestore.ErrNotFound) {
				return fmt.Errorf("checking reusable rendition build: %w", buildErr)
			}
			if buildErr == nil && (build.SourceSHA256 != sourceSHA256 ||
				build.RenditionRequestFingerprint != profile.RenditionRequestFingerprint ||
				build.EvidenceLexicalFingerprint != profile.EvidenceLexicalFingerprint ||
				build.CapturedArtifactPolicyFingerprint != policyFingerprint) {
				return errors.New("reusable rendition build identity drifted")
			}
			if buildErr == nil {
				result, err := tx.ExecContext(ctx, `UPDATE rendition_jobs SET
					state='queued',phase='build_staged',claim_owner=NULL,lease_expires_at=NULL,
					claim_epoch=claim_epoch+1,available_at=$1,provider_started=0,
					provider_resume_handle=NULL,selected_waiter_id=NULL,
					authorization_grant_id=NULL,authorization_incarnation_id=NULL,
					authorization_revocation_fence=NULL,lexical_generation_id=NULL,
					failure_code=NULL,updated_at=$2
					WHERE job_id=$3 AND state IN ('queued','completed')`, now, now, jobID)
				if err != nil {
					return fmt.Errorf("reusing completed rendition build for waiter: %w", err)
				}
				reused, err := result.RowsAffected()
				if err != nil {
					return fmt.Errorf("checking reusable rendition job transition: %w", err)
				}
				if reused != 0 {
					var rootEpoch int64
					if err := tx.QueryRowContext(ctx,
						`SELECT claim_epoch FROM rendition_jobs WHERE job_id=$1`, jobID,
					).Scan(&rootEpoch); err != nil {
						return fmt.Errorf("reading reusable rendition job epoch: %w", err)
					}
					if err := processingstore.PutCurrentRenditionRootTx(ctx, tx, processingstore.CurrentRenditionRoot{
						ID: processingstore.RenditionJobRootID("build", jobID), Kind: processingstore.RenditionRootJob,
						TargetKind: processingstore.RenditionRootBuild, TargetID: jobID,
						FencingToken: rootEpoch, RecordedAt: now,
					}, s.PostgresSchema != ""); err != nil {
						return fmt.Errorf("rooting reusable rendition build: %w", err)
					}
				}
			} else {
				if _, err := tx.ExecContext(ctx, `UPDATE rendition_jobs SET
					state='queued',phase='queued',claim_owner=NULL,lease_expires_at=NULL,
					claim_epoch=claim_epoch+1,available_at=$1,provider_started=0,
					provider_resume_handle=NULL,selected_waiter_id=NULL,
					authorization_grant_id=NULL,authorization_incarnation_id=NULL,
					authorization_revocation_fence=NULL,lexical_generation_id=NULL,
					failure_code=NULL,updated_at=$2 WHERE job_id=$3 AND state='completed'`,
					now, now, jobID); err != nil {
					return fmt.Errorf("restarting collected completed rendition job: %w", err)
				}
			}
		}
		var readErr error
		job, readErr = processingstore.LoadRenditionJobTx(ctx, tx, jobID)
		if readErr != nil {
			return readErr
		}
		waiter, readErr = processingstore.LoadRenditionJobWaiterTx(ctx, tx, waiterID)
		return readErr
	})
	if err != nil {
		return processingstore.RenditionJob{}, processingstore.RenditionJobWaiter{}, fmt.Errorf("enqueueing rendition job: %w", err)
	}
	if job.State == processingstore.RenditionJobQueued {
		s.RenditionQueue.Notify()
	}
	return job, waiter, nil
}
