package querystore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
)

// StageRenditionJobGeneration atomically creates the complete unreachable
// lexical generation, roots it to the claim epoch, and records its identity.
func (s *Query) StageRenditionJobGeneration(
	ctx context.Context, claim processingstore.RenditionJobClaim, generationID string, at time.Time,
) (processingstore.LexicalGeneration, error) {
	if err := processingstore.ValidateCatalogSHA256(generationID, "lexical generation ID"); err != nil {
		return processingstore.LexicalGeneration{}, err
	}
	var generation processingstore.LexicalGeneration
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		job, err := processingstore.RequireRenditionClaimTx(ctx, tx, claim, at)
		if err != nil {
			return err
		}
		if job.Phase != processingstore.RenditionPhaseBuildStaged &&
			job.Phase != processingstore.RenditionPhaseGenerationStaged {
			return errors.New("rendition job is not at the lexical generation phase")
		}
		generation, err = stageLexicalGenerationTx(ctx, tx, generationID, s.PostgresSchema != "")
		if err != nil {
			return err
		}
		return processingstore.RootRenditionJobGenerationTx(ctx, tx, job, claim, generation, at, s.PostgresSchema != "")
	})
	return generation, err
}

// PublishRenditionJob rechecks the egress grant and every waiter inside the
// same transaction that attaches authorized waiters and flips all rendition
// and lexical heads. It stages the final lexical generation under that writer
// lock. Revoked secondary waiters are rejected without exposing
// the successfully authorized waiters to a partial head flip.
func (s *Query) PublishRenditionJob(
	ctx context.Context, claim processingstore.RenditionJobClaim, at time.Time,
) (processingstore.RenditionJobPublication, error) {
	return s.publishRenditionJob(ctx, claim, nil, at)
}

// PublishPhotoDescription publishes a photo description job: the provider's
// answer becomes a suggestion instead of an attachment, subject to the same
// fenced claim and consent checks.
func (s *Query) PublishPhotoDescription(
	ctx context.Context, claim processingstore.RenditionJobClaim, result *document.RenditionResult, at time.Time,
) (processingstore.RenditionJobPublication, error) {
	if result == nil {
		return processingstore.RenditionJobPublication{}, photostore.ErrInvalidPhotoDescriptionResult
	}
	return s.publishRenditionJob(ctx, claim, result, at)
}

func (s *Query) publishRenditionJob(
	ctx context.Context, claim processingstore.RenditionJobClaim, result *document.RenditionResult, at time.Time,
) (processingstore.RenditionJobPublication, error) {
	if result != nil && (len(result.Artifacts) != 1 || result.Artifacts[0].Role != document.EvidenceArtifactStructured) {
		return processingstore.RenditionJobPublication{}, photostore.ErrInvalidPhotoDescriptionResult
	}
	publication := processingstore.RenditionJobPublication{JobID: claim.JobID}
	var publicationErr error
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		job, err := processingstore.RequireRenditionClaimTx(ctx, tx, claim, at)
		if err != nil {
			return err
		}
		if result == nil {
			if job.Phase != processingstore.RenditionPhaseBuildStaged && job.Phase != processingstore.RenditionPhaseGenerationStaged {
				return errors.New("rendition job is not ready for publication")
			}
		} else if job.Phase != processingstore.RenditionPhaseProvider {
			return errors.New("rendition job is not ready for publication")
		}
		var generationID string
		var providerStarted bool
		var selectedWaiter, grantID, incarnationID sql.NullString
		var revocationFence sql.NullInt64
		var executionIdentityJSON string
		if err := tx.QueryRowContext(ctx, `
			SELECT COALESCE(lexical_generation_id,''),provider_started,selected_waiter_id,authorization_grant_id,
			       authorization_incarnation_id,authorization_revocation_fence,execution_identity_json
			FROM rendition_jobs WHERE job_id=$1`, claim.JobID).Scan(
			&generationID, &providerStarted, &selectedWaiter, &grantID, &incarnationID,
			&revocationFence, &executionIdentityJSON); err != nil {
			return fmt.Errorf("reading rendition publication authority: %w", err)
		}
		var executionIdentity document.RenditionExecutionIdentityV1
		if err := json.Unmarshal([]byte(executionIdentityJSON), &executionIdentity,
			json.RejectUnknownMembers(true)); err != nil {
			return fmt.Errorf("decoding rendition publication identity: %w", err)
		}
		derived := executionIdentity.Upload.InputKind == document.RenditionInputDerivedUpload
		if (result != nil) != derived {
			return processingstore.ErrInvalidRenditionJobRequest
		}
		if providerStarted {
			if !selectedWaiter.Valid || !grantID.Valid || !incarnationID.Valid ||
				!revocationFence.Valid {
				return errors.New("rendition publication lacks provider authorization authority")
			}
			prior := processingstore.ProviderOperationAuthorization{
				GrantID: grantID.String, ProcessingIncarnationID: incarnationID.String,
				RevocationFence: revocationFence.Int64,
			}
			providerRequest, err := processingstore.RenditionWaiterAuthorizationTx(
				ctx, tx, job, selectedWaiter.String)
			if derived && errors.Is(err, corestore.ErrNotFound) {
				// The selected waiter is gone, but the provider answered under
				// its grant: that grant alone decides whether the answer stands.
				err = processingstore.AuthorizeStoredEgressTx(ctx, tx, s.Vault, prior, at.UTC(), s.PostgresSchema != "")
			} else if err == nil {
				providerRequest.PriorAuthorization = &prior
				_, err = processingstore.AuthorizeProviderOperationTx(ctx, tx, s.Vault, providerRequest, at.UTC(), s.PostgresSchema != "")
			}
			if err != nil && !errors.Is(err, processingstore.ErrRenditionJobStaleAuthority) &&
				!errors.Is(err, processingstore.ErrProcessingConsentRequired) &&
				!errors.Is(err, processingstore.ErrProcessingConsentExpired) &&
				!errors.Is(err, processingstore.ErrProcessingConsentRevoked) {
				return err
			}
			publicationErr = err
		}

		waiterIDs, err := processingstore.RenditionWaitingIDsTx(ctx, tx, claim.JobID)
		if err != nil {
			return err
		}
		authorized := make([]processingstore.RenditionJobWaiterAuthority, 0, len(waiterIDs))
		type rejectedWaiter struct {
			id   string
			code processingstore.RenditionFailureCode
		}
		rejected := make([]rejectedWaiter, 0)
		for _, waiterID := range waiterIDs {
			request, err := processingstore.RenditionWaiterAuthorizationTx(ctx, tx, job, waiterID)
			if err == nil && executionIdentity.Upload.InputBinding != "" && !derived {
				var visible bool
				visible, err = processingstore.MediaInputBindingVisibleForSourceTx(ctx, tx, request.Principal,
					executionIdentity.Upload.InputBinding, job.SourceSHA256, s.PostgresSchema != "")
				if err == nil && !visible {
					err = processingstore.ErrRenditionJobStaleAuthority
				}
			}
			if err == nil {
				if waiterID == selectedWaiter.String && publicationErr != nil {
					// A fresh grant cannot replace the authority used for provider egress.
					err = publicationErr
				} else {
					_, err = processingstore.AuthorizeProviderOperationTx(ctx, tx, s.Vault, request, at.UTC(), s.PostgresSchema != "")
				}
			}
			if err != nil {
				code := processingstore.RenditionFailureConsent
				if errors.Is(err, processingstore.ErrRenditionJobStaleAuthority) {
					code = processingstore.RenditionFailureStaleAuthority
				} else if !errors.Is(err, processingstore.ErrProcessingConsentRequired) &&
					!errors.Is(err, processingstore.ErrProcessingConsentExpired) &&
					!errors.Is(err, processingstore.ErrProcessingConsentRevoked) {
					return err
				}
				rejected = append(rejected, rejectedWaiter{waiterID, code})
				continue
			}
			waiter, err := processingstore.LoadRenditionJobWaiterTx(ctx, tx, waiterID)
			if err != nil {
				return err
			}
			profile, err := processingstore.LoadProcessingProfile(ctx, tx, waiter.ProfileFingerprint)
			if err != nil {
				return err
			}
			authorized = append(authorized, processingstore.RenditionJobWaiterAuthority{Waiter: waiter, Profile: profile})
		}
		publishedAt := at.UTC().Format(corestore.TimestampLayout)
		for _, waiter := range rejected {
			if _, err := tx.ExecContext(ctx, `UPDATE rendition_job_waiters
				SET state='rejected',failure_code=$1,updated_at=$2 WHERE waiter_id=$3`,
				waiter.code, publishedAt, waiter.id); err != nil {
				return fmt.Errorf("rejecting rendition waiter: %w", err)
			}
		}
		// Commit rejection records before reporting an authorization failure.
		if publicationErr != nil {
			return nil //nolint:nilerr // Return publicationErr after the rejection records commit.
		}
		if len(authorized) == 0 {
			publicationErr = processingstore.ErrProcessingConsentRequired
			return nil
		}
		if derived {
			version := authorized[0].Waiter.ContentVersionID
			if executionIdentity.Authorization.ProviderID == document.FaceDetectionProviderID {
				var detection document.FaceDetection
				if err := json.Unmarshal(result.Artifacts[0].Payload, &detection, json.RejectUnknownMembers(true)); err != nil || detection.Faces == nil {
					return photostore.ErrInvalidPhotoDescriptionResult
				}
				if err := s.PublishFaceDetectionTx(ctx, tx, version, job.RenditionRequestFingerprint, detection, at); err != nil {
					return err
				}
			} else {
				// One answer serves every waiter; an explicit one may replace a dismissal.
				var explicit bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM photo_description_explicit_waiters e JOIN rendition_job_waiters w ON w.waiter_id=e.waiter_id
 WHERE w.job_id=$1 AND w.state='waiting')`, claim.JobID).Scan(&explicit); err != nil {
					return err
				}
				var description document.PhotoDescription
				if err := json.Unmarshal(result.Artifacts[0].Payload, &description, json.RejectUnknownMembers(true)); err != nil {
					return fmt.Errorf("%w: %w", photostore.ErrInvalidPhotoDescriptionResult, err)
				}
				description, err = photostore.NormalizePhotoDescription(description)
				if err != nil {
					return fmt.Errorf("%w: %w", photostore.ErrInvalidPhotoDescriptionResult, err)
				}
				if err := photostore.PublishPhotoSuggestionTx(ctx, tx, version, job.RenditionRequestFingerprint, explicit, description, at); err != nil {
					return err
				}
			}
		} else {
			published, err := HasPublishedLexicalHeadTx(ctx, tx)
			if err != nil {
				return err
			}
			if !published {
				if _, err := s.MigrateLegacyPlainTextTx(ctx, tx, ""); err != nil {
					return err
				}
			}
			// Capture the final manifest under the publication writer lock so
			// another publisher cannot make it stale before the head flip.
			generation, err := ExtendLexicalHeadTx(ctx, tx, []string{job.ID}, s.PostgresSchema != "")
			if err != nil {
				return err
			}
			if err := processingstore.RootRenditionJobGenerationTx(ctx, tx, job, claim, generation, at, s.PostgresSchema != ""); err != nil {
				return err
			}
			generationID = generation.ID
			pairs := make([]RenditionPublicationPair, 0, len(authorized))
			for _, authority := range authorized {
				attachment := processingstore.RenditionAttachmentRecord{
					ID: authority.Waiter.AttachmentID, VaultID: s.Vault,
					ContentVersionID: authority.Waiter.ContentVersionID,
					BuildID:          claim.JobID, Profile: authority.Profile, AttachedAt: publishedAt,
				}
				head := corestore.RenditionHeadRecord{
					ContentVersionID:             authority.Waiter.ContentVersionID,
					ProcessingProfileFingerprint: authority.Waiter.ProfileFingerprint,
					AttachmentID:                 authority.Waiter.AttachmentID, PublishedAt: publishedAt,
				}
				pairs = append(pairs, RenditionPublicationPair{Attachment: attachment, Head: head})
			}
			if err := s.PublishRenditionAttachmentsAndLexicalHeadsTx(
				ctx, tx, pairs, generationID, nil); err != nil {
				return err
			}
		}
		for _, authority := range authorized {
			if _, err := tx.ExecContext(ctx, `UPDATE rendition_job_waiters
				SET state='published',failure_code=NULL,updated_at=$1 WHERE waiter_id=$2`,
				publishedAt, authority.Waiter.ID); err != nil {
				return fmt.Errorf("publishing rendition waiter: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE rendition_jobs SET
			state='completed',phase='published',claim_owner=NULL,lease_expires_at=NULL,
			selected_waiter_id=NULL,authorization_grant_id=NULL,
			authorization_incarnation_id=NULL,authorization_revocation_fence=NULL,
			failure_code=NULL,updated_at=$1 WHERE job_id=$2 AND claim_epoch=$3`,
			publishedAt, claim.JobID, claim.Epoch); err != nil {
			return fmt.Errorf("completing rendition job: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE current_rendition_roots
			SET active=0,released_at=$1 WHERE root_id IN ($2,$3) AND fencing_token=$4 AND active=1`,
			publishedAt, corestore.StoredString(s.PostgresSchema != "", processingstore.RenditionJobRootID("build", claim.JobID)),
			corestore.StoredString(s.PostgresSchema != "", processingstore.RenditionJobRootID("generation", claim.JobID)), claim.Epoch); err != nil {
			return fmt.Errorf("releasing rendition job roots: %w", err)
		}
		publication.LexicalGenerationID = generationID
		publication.PublishedWaiterCount = len(authorized)
		publication.RejectedWaiterCount = len(rejected)
		return nil
	})
	if err != nil {
		return processingstore.RenditionJobPublication{}, err
	}
	if publicationErr != nil {
		return processingstore.RenditionJobPublication{}, publicationErr
	}
	return publication, nil
}
