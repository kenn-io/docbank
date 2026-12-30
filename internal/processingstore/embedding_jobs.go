package processingstore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
)

var ErrEmbeddingJobFenced = errors.New("embedding job claim is fenced")

// EmbeddingJobMaxClaims is the foreground provider retry budget.
const EmbeddingJobMaxClaims = 3

// WatchRenditionChunkInputClass identifies the consent for unattended watch
// chunk submissions. The embedding job still has input kind rendition_chunk.
const WatchRenditionChunkInputClass = "watch_rendition_chunk"

const watchRenditionChunkInputClassesJSON = `["` + WatchRenditionChunkInputClass + `"]`

// AutomaticOriginalFileConsentClass authorizes vault-wide discovery to send
// eligible MP4 originals without matching manual original_file grants.
const AutomaticOriginalFileConsentClass = "original_file_automatic"

const automaticOriginalFileInputClassesJSON = `["` + AutomaticOriginalFileConsentClass + `"]`

// AutomaticOriginalFileDisclosureFingerprint scopes automatic video consent to
// the binding even when multiple bindings share one portable disclosure.
func AutomaticOriginalFileDisclosureFingerprint(binding document.EmbeddingBindingV1) string {
	return LengthPrefixedSHA256("docbank/automatic-original-file-disclosure/v1", binding.Name, binding.DisclosureFingerprint)
}

func embeddingJobDisclosureFingerprint(binding document.EmbeddingBindingV1, inputClass string) string {
	if inputClass == AutomaticOriginalFileConsentClass {
		return AutomaticOriginalFileDisclosureFingerprint(binding)
	}
	return binding.DisclosureFingerprint
}

// DirectEmbeddingGeneration identifies the exact original-file input to a binding.
func DirectEmbeddingGeneration(version corestore.ContentVersion, profileFingerprint,
	embeddingInputFingerprint string, binding document.EmbeddingBindingV1,
) EmbeddingInputGenerationRecord {
	id := LengthPrefixedSHA256("docbank/direct-file-input-generation/v1", version.ID, version.BlobHash,
		profileFingerprint, binding.Name, embeddingInputFingerprint)
	return EmbeddingInputGenerationRecord{
		ID:                           id,
		SourceVersionID:              version.ID,
		ProcessingProfileFingerprint: profileFingerprint,
		EvidenceFingerprint:          LengthPrefixedSHA256("docbank/direct-file-evidence/v1", version.BlobHash),
		TokenizerFingerprint:         LengthPrefixedSHA256("docbank/direct-file-tokenizer/v1", "none"),
		ChunkPolicyFingerprint:       embeddingInputFingerprint,
		FormatterFingerprint:         LengthPrefixedSHA256("docbank/direct-file-formatter/v1", binding.DocumentFormatter, binding.ModelInput.Fingerprint),
		GenerationChecksum:           version.BlobHash,
		Inputs:                       []EmbeddingInputReference{{ID: version.ID, RenderedChecksum: version.BlobHash}},
		CreatedAt:                    version.RecordedAt,
	}
}

type EmbeddingJobRequest struct {
	RetryUnavailable bool
	VectorSpaceID    string
	ContentVersionID string
	Profile          ProcessingProfileRecord
	BindingID        string
	Descriptor       document.EmbeddingDescriptor
	InputGeneration  EmbeddingInputGenerationRecord
	Authorization    ProviderOperationAuthorizationRequest
}

type EmbeddingJob struct{ ID string }

// EmbeddingJobStatus is the bounded provider-neutral state exposed to an
// aggregate processing service. It carries only the admitted authority needed
// to select sibling bindings, and excludes principals, source names, provider
// payloads, and complete receipts.
type EmbeddingJobStatus struct {
	ReusedRows                   int
	ProviderCalls                int
	ID                           string
	ContentVersionID             string
	ProfileFingerprint           string
	BindingID                    string
	Activation                   document.EmbeddingActivation
	State                        string
	FailureCode                  EmbeddingFailureCode
	ClaimCount                   int
	AuthorizationGrantID         string
	AuthorizationIncarnationID   string
	AuthorizationRevocationFence int64
	Satisfied                    bool
}

type EmbeddingJobClaim struct {
	AttemptID      string
	Owner          string
	Epoch          int64
	LeaseExpiresAt time.Time
}

type EmbeddingJobWork struct {
	VaultID                   string
	ContentVersionID          string
	ProcessingProfile         ProcessingProfileRecord
	Binding                   document.EmbeddingBindingV1
	Descriptor                document.EmbeddingDescriptor
	VectorSpaceID             string
	EmbeddingInputFingerprint string
	InputGeneration           EmbeddingInputGenerationRecord
	Inputs                    []document.EmbeddingInput
	Consent                   ProviderOperationAuthorizationRequest
	SourceBlobHash            string
	SourceBytes               int64
	SourceFilename            string
	SourceMediaType           string
}

// Automatic reports whether automatic video discovery authorized this work.
func (work EmbeddingJobWork) Automatic() bool {
	return work.Binding.InputKind == document.EmbeddingInputOriginalFile &&
		len(work.Consent.InputClasses) == 1 &&
		work.Consent.InputClasses[0] == AutomaticOriginalFileConsentClass
}

type EmbeddingAttemptReceipt struct {
	AttemptID           string
	ProviderFingerprint string
	ProfileFingerprint  string
	BindingID           string
	InputKind           document.EmbeddingInputKind
	Rows                int
	Dimensions          int
	ProviderCalls       int
	ReusedRows          int
	Retries             int
	Elapsed             time.Duration
	FailureCode         string
}

func (s *Processing) EnqueueEmbeddingJob(ctx context.Context, request EmbeddingJobRequest) (EmbeddingJob, error) {
	profile, err := NormalizeProcessingProfileRecord(request.Profile)
	if err != nil {
		return EmbeddingJob{}, fmt.Errorf("enqueueing embedding job: %w", err)
	}
	descriptor, err := document.NewEmbeddingDescriptor(request.Descriptor)
	if err != nil || !reflect.DeepEqual(descriptor, request.Descriptor) {
		return EmbeddingJob{}, errors.New("enqueueing embedding job: descriptor is not canonical")
	}
	binding, fingerprints, err := EmbeddingBindingFromProfile(profile, request.BindingID)
	if err != nil {
		return EmbeddingJob{}, err
	}
	if binding.Descriptor.Fingerprint != descriptor.Fingerprint || binding.Descriptor.ID != descriptor.ID ||
		request.InputGeneration.SourceVersionID != request.ContentVersionID ||
		request.InputGeneration.ProcessingProfileFingerprint != profile.Fingerprint {
		return EmbeddingJob{}, errors.New("enqueueing embedding job: immutable authority does not match binding")
	}
	authority, err := NormalizeConsentAuthority(request.Authorization)
	if err != nil || authority.Profile != profile.Fingerprint || len(authority.Inputs) == 0 ||
		authority.Disclosure != embeddingJobDisclosureFingerprint(binding, authority.Inputs[0]) {
		return EmbeddingJob{}, errors.New("enqueueing embedding job: consent does not match binding")
	}
	if slices.Contains(authority.Inputs, WatchRenditionChunkInputClass) &&
		(binding.InputKind != document.EmbeddingInputRenditionChunk || authority.InputsJSON != watchRenditionChunkInputClassesJSON) {
		return EmbeddingJob{}, errors.New("enqueueing embedding job: watch consent requires rendition chunks")
	}
	if slices.Contains(authority.Inputs, AutomaticOriginalFileConsentClass) &&
		(binding.InputKind != document.EmbeddingInputOriginalFile || authority.InputsJSON != automaticOriginalFileInputClassesJSON) {
		return EmbeddingJob{}, errors.New("enqueueing embedding job: automatic video consent requires original_file")
	}
	automaticVideo := binding.InputKind == document.EmbeddingInputOriginalFile && authority.InputsJSON == automaticOriginalFileInputClassesJSON
	if (binding.InputKind == document.EmbeddingInputRenditionChunk && authority.InputsJSON == watchRenditionChunkInputClassesJSON) || automaticVideo {
		// Keep the durable generation authority aligned with the consent lane
		// even when a caller builds the request directly instead of using the
		// processing service's automatic admission helper.
		request.InputGeneration.AdmissionOrigin = EmbeddingAdmissionOriginAutomaticWatch
	}
	vectorID := request.VectorSpaceID
	contract := EmbeddingVectorSpaceContractV1
	if vectorID == "" {
		vectorID = fingerprints.VectorSpace[binding.Name]
	}
	if vectorID != fingerprints.VectorSpace[binding.Name] {
		contract = EmbeddingVectorSpaceContractV2
	}
	space := EmbeddingVectorSpaceRecord{ID: vectorID,
		ContractVersion: contract, Descriptor: descriptor,
		ProviderDescriptor: descriptor.ID, ProviderRevision: descriptor.ModelRevision,
		DescriptorFingerprint: descriptor.Fingerprint, CompatibilityID: descriptor.CompatibilityID,
		Dimensions: descriptor.Dimension, Metric: descriptor.Metric, Normalization: descriptor.Normalization,
		ScalarEncoding: descriptor.ScalarEncoding, DocumentFormatter: descriptor.DocumentFormatter,
		QueryFormatter: descriptor.QueryFormatter, ModelInputFingerprint: descriptor.ModelInput.Fingerprint}
	if binding.InputKind == document.EmbeddingInputRenditionChunk {
		if len(request.InputGeneration.GenerationJSON) == 0 {
			return EmbeddingJob{}, errors.New("enqueueing embedding job: exact E2 generation is required")
		}
		record := EmbeddingSetRecord{BindingID: binding.Name, InputKind: binding.InputKind,
			ProcessingProfileFingerprint: profile.Fingerprint,
			EmbeddingInputFingerprint:    fingerprints.EmbeddingInput[binding.Name],
			VectorSpace:                  space, InputGeneration: request.InputGeneration}
		if err := validateEmbeddingBindingAuthority(record, binding, fingerprints); err != nil {
			return EmbeddingJob{}, fmt.Errorf("enqueueing embedding job: %w", err)
		}
	}
	now := corestore.Now().UTC().Format(corestore.TimestampLayout)
	generationProjection := request.InputGeneration
	generationProjection.GenerationJSON = nil
	generationProjection.EvidenceJSON = nil
	var jobID string
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		suppression, suppressionErr := loadEmbeddingPurgeSuppressionTx(ctx, tx,
			EmbeddingHeadKey{request.ContentVersionID, binding.Name, binding.InputKind}, profile.Fingerprint)
		if suppressionErr != nil && !errors.Is(suppressionErr, corestore.ErrNotFound) {
			return suppressionErr
		}
		if suppressionErr == nil && suppression.Active {
			return ErrEmbeddingJobFenced
		}
		if err := EnsureProcessingProfileTx(ctx, tx, profile, s.PostgresSchema != ""); err != nil {
			return err
		}
		if err := validateEmbeddingInputGeneration(request.InputGeneration); err != nil {
			return err
		}
		if err := insertVectorSpaceTx(ctx, tx, space, s.PostgresSchema != ""); err != nil {
			return err
		}
		if err := validateEmbeddingJobGenerationTx(ctx, tx, binding, request.InputGeneration); err != nil {
			return err
		}
		if automaticVideo {
			if err := validateAutomaticVideoEligibilityTx(ctx, tx, request.ContentVersionID, binding.MaxInputBytes, s.PostgresSchema != ""); err != nil {
				return err
			}
		}
		if err := InsertInputGenerationTx(ctx, tx, generationProjection, s.PostgresSchema != ""); err != nil {
			return err
		}
		authorization, err := AuthorizeProviderOperationTx(ctx, tx, s.Vault,
			request.Authorization, corestore.Now().UTC(), s.PostgresSchema != "")
		if err != nil {
			return err
		}
		if (binding.InputKind == document.EmbeddingInputRenditionChunk && authority.InputsJSON != watchRenditionChunkInputClassesJSON) ||
			(binding.InputKind == document.EmbeddingInputOriginalFile && !automaticVideo) {
			hasExplicit, err := embeddingHasExplicitRequestsTable(ctx, tx)
			if err != nil {
				return err
			}
			if hasExplicit {
				if _, err := tx.ExecContext(ctx, `INSERT INTO embedding_explicit_requests(generation_id,binding_id)
					VALUES($1,$2) ON CONFLICT DO NOTHING`, request.InputGeneration.ID, binding.Name); err != nil {
					return fmt.Errorf("recording explicit embedding request: %w", err)
				}
			}
		}
		jobID = embeddingJobID(s.Vault, request.ContentVersionID, profile.Fingerprint,
			binding.Name, binding.InputKind, request.InputGeneration.ID, authorization.GrantID,
			authorization.ProcessingIncarnationID, authorization.RevocationFence)
		satisfied, err := exactEmbeddingHeadExistsTx(ctx, tx, request.ContentVersionID,
			profile.Fingerprint, binding, request.InputGeneration.ID, space.ID)
		if err != nil {
			return err
		}
		initialState := "queued"
		if satisfied {
			initialState = "completed"
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO embedding_jobs(
			job_id,vault_uid,content_version_id,profile_fingerprint,binding_id,input_kind,
			generation_id,vector_space_id,principal,scope,authorization_grant_id,
			authorization_incarnation_id,authorization_revocation_fence,
			state,available_at,created_at,updated_at
		) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17) ON CONFLICT(job_id) DO NOTHING`,
			jobID, s.Vault, request.ContentVersionID, profile.Fingerprint, binding.Name,
			binding.InputKind, request.InputGeneration.ID, space.ID, corestore.StoredString(s.PostgresSchema != "", authority.Principal),
			corestore.StoredString(s.PostgresSchema != "", authority.Scope), authorization.GrantID, authorization.ProcessingIncarnationID,
			authorization.RevocationFence, initialState, now, now, now)
		if err != nil {
			return err
		}
		// A provider authorization failure may be retried only when this exact
		// authority-bound job is enqueued again after its original grant passes the
		// authorization check above. Revoked authority selects a different job
		// identity and cannot reopen this row.
		if _, err := tx.ExecContext(ctx, `UPDATE embedding_jobs SET state='queued',
			claim_owner=NULL,lease_expires_at=NULL,claim_count=0,available_at=$1,failure_code=NULL,updated_at=$2
			WHERE job_id=$3 AND state='failed' AND failure_code='authorization'`,
			now, now, jobID); err != nil {
			return err
		}
		if request.RetryUnavailable {
			if err := s.RequeueUnavailableEmbeddingJob(ctx, tx, jobID, now); err != nil {
				return err
			}
		}
		// Abandonment fences an attempt, not the retained intent. Reopen only
		// after rechecking current source authority in this transaction. The job
		// retains its admitted consent receipt, while the exact generation was
		// validated above. Keep claim epochs and retry counts so old workers stay
		// fenced and retry budgets stay bounded.
		if _, err := tx.ExecContext(ctx, `UPDATE embedding_jobs SET state='queued',
			failure_code=NULL,updated_at=$1 WHERE job_id=$2 AND state='abandoned'
			AND EXISTS(SELECT 1 FROM content_versions v JOIN nodes n ON n.id=v.node_id
			  AND n.current_version_id=v.version_id AND n.trashed_at IS NULL WHERE v.version_id=$3)`,
			now, jobID, request.ContentVersionID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE embedding_jobs SET claim_epoch=`+corestore.MetadataJSONDialect{Postgres: s.PostgresSchema != ""}.Maximum()+`(claim_epoch,
			COALESCE((SELECT MAX(fencing_token) FROM current_rendition_roots WHERE root_id=$1),0))
			WHERE job_id=$2`, corestore.StoredString(s.PostgresSchema != "", jobID), jobID)
		return err
	})
	return EmbeddingJob{ID: jobID}, err
}

func (s *Processing) EmbeddingJobByID(ctx context.Context, id string) (EmbeddingJobStatus, error) {
	if err := ValidateCatalogSHA256(id, "embedding job ID"); err != nil {
		return EmbeddingJobStatus{}, fmt.Errorf("embedding job: %w", corestore.ErrNotFound)
	}
	var status EmbeddingJobStatus
	var failure, receipt sql.NullString
	err := s.DB.QueryRowContext(ctx, `SELECT j.job_id,j.content_version_id,j.profile_fingerprint,j.binding_id,j.state,j.failure_code,j.claim_count,
		j.authorization_grant_id,j.authorization_incarnation_id,j.authorization_revocation_fence,j.receipt_json,
		`+embeddingJobSatisfiedSQL+`
		FROM embedding_jobs j WHERE j.job_id=$1`, id).Scan(&status.ID, &status.ContentVersionID,
		&status.ProfileFingerprint, &status.BindingID, &status.State, &failure, &status.ClaimCount,
		&status.AuthorizationGrantID,
		&status.AuthorizationIncarnationID, &status.AuthorizationRevocationFence, &receipt, &status.Satisfied)
	if errors.Is(err, sql.ErrNoRows) {
		return EmbeddingJobStatus{}, corestore.ErrNotFound
	}
	if err != nil {
		return EmbeddingJobStatus{}, fmt.Errorf("reading embedding job status: %w", err)
	}
	status.ReusedRows, status.ProviderCalls = receiptCounts(receipt)
	if failure.Valid {
		status.FailureCode = EmbeddingFailureCode(failure.String)
	}
	profile, err := LoadProcessingProfile(ctx, s.DB, status.ProfileFingerprint)
	if err != nil {
		return EmbeddingJobStatus{}, err
	}
	binding, _, err := EmbeddingBindingFromProfile(profile, status.BindingID)
	if err != nil {
		return EmbeddingJobStatus{}, err
	}
	status.Activation = binding.Activation
	return status, nil
}

// EmbeddingJobsForVersionProfile excludes chunk jobs for superseded renditions.
func (s *Processing) EmbeddingJobsForVersionProfile(ctx context.Context, versionID,
	profileFingerprint string,
) ([]EmbeddingJobStatus, error) {
	return s.embeddingJobsForVersionProfile(ctx, versionID, profileFingerprint, "", false)
}

// EmbeddingJobsForVersionProfileConsentSet returns only jobs admitted by the
// independently scoped grants recorded with one reviewed processing request.
func (s *Processing) EmbeddingJobsForVersionProfileConsentSet(ctx context.Context, versionID,
	profileFingerprint, admittedGrantID string,
) ([]EmbeddingJobStatus, error) {
	return s.embeddingJobsForVersionProfile(ctx, versionID, profileFingerprint,
		admittedGrantID, true)
}

func (s *Processing) embeddingJobsForVersionProfile(ctx context.Context, versionID,
	profileFingerprint, admittedGrantID string, filterAuthority bool,
) ([]EmbeddingJobStatus, error) {
	if err := corestore.ValidateUUIDv4(versionID); err != nil {
		return nil, corestore.ErrNotFound
	}
	if err := ValidateCatalogSHA256(profileFingerprint, "processing profile fingerprint"); err != nil {
		return nil, corestore.ErrNotFound
	}
	if filterAuthority {
		if err := corestore.ValidateUUIDv4(admittedGrantID); err != nil {
			return nil, corestore.ErrNotFound
		}
	}
	profile, err := LoadProcessingProfile(ctx, s.DB, profileFingerprint)
	if err != nil {
		return nil, err
	}
	query := `SELECT j.job_id,j.content_version_id,j.profile_fingerprint,j.binding_id,j.state,j.failure_code,j.claim_count,
		j.authorization_grant_id,j.authorization_incarnation_id,j.authorization_revocation_fence,j.receipt_json,
		` + embeddingJobSatisfiedSQL + `
		FROM embedding_jobs j JOIN embedding_input_generations g ON g.generation_id=j.generation_id
		WHERE j.content_version_id=$1 AND j.profile_fingerprint=$2
		AND (j.input_kind IN ('original_file','image') OR EXISTS (
			SELECT 1 FROM rendition_heads h WHERE h.content_version_id=j.content_version_id
			AND h.profile_fingerprint=j.profile_fingerprint AND h.attachment_id=g.attachment_id
		))`
	args := []any{versionID, profileFingerprint}
	if filterAuthority {
		query += ` AND EXISTS(
			SELECT 1 FROM processing_consent_grants anchor
			JOIN processing_consent_grants member
			  ON member.consent_set_id=anchor.consent_set_id
			WHERE anchor.grant_id=$3 AND member.grant_id=j.authorization_grant_id
		)`
		args = append(args, admittedGrantID)
	}
	query += ` ORDER BY j.binding_id,j.job_id`
	rows, err := s.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var result []EmbeddingJobStatus
	for rows.Next() {
		var status EmbeddingJobStatus
		var failure, receipt sql.NullString
		if err := rows.Scan(&status.ID, &status.ContentVersionID, &status.ProfileFingerprint,
			&status.BindingID, &status.State, &failure, &status.ClaimCount, &status.AuthorizationGrantID,
			&status.AuthorizationIncarnationID,
			&status.AuthorizationRevocationFence, &receipt, &status.Satisfied); err != nil {
			return nil, err
		}
		status.ReusedRows, status.ProviderCalls = receiptCounts(receipt)
		if failure.Valid {
			status.FailureCode = EmbeddingFailureCode(failure.String)
		}
		binding, _, err := EmbeddingBindingFromProfile(profile, status.BindingID)
		if err != nil {
			return nil, err
		}
		status.Activation = binding.Activation
		result = append(result, status)
	}
	return result, rows.Err()
}

func (s *Processing) ClaimNextEmbeddingWork(ctx context.Context, owner string, at time.Time,
	lease time.Duration, fingerprints []string,
) (EmbeddingJobClaim, EmbeddingJobWork, bool, error) {
	return s.claimEmbeddingWork(ctx, "", owner, at, lease, fingerprints, nil)
}

// ClaimNextEmbeddingWorkExcluding skips jobs whose prior claims await release.
func (s *Processing) ClaimNextEmbeddingWorkExcluding(ctx context.Context, owner string, at time.Time,
	lease time.Duration, fingerprints, excluded []string,
) (EmbeddingJobClaim, EmbeddingJobWork, bool, error) {
	return s.claimEmbeddingWork(ctx, "", owner, at, lease, fingerprints, excluded)
}

// ClaimEmbeddingWork claims only the requested job using the queue's runtime,
// lease, retry, and publication fences.
func (s *Processing) ClaimEmbeddingWork(ctx context.Context, jobID, owner string, at time.Time,
	lease time.Duration, fingerprints []string,
) (EmbeddingJobClaim, EmbeddingJobWork, bool, error) {
	if err := ValidateCatalogSHA256(jobID, "embedding job ID"); err != nil {
		return EmbeddingJobClaim{}, EmbeddingJobWork{}, false, err
	}
	return s.claimEmbeddingWork(ctx, jobID, owner, at, lease, fingerprints, nil)
}

func (s *Processing) claimEmbeddingWork(ctx context.Context, jobID, owner string, at time.Time, lease time.Duration, fingerprints, excluded []string) (EmbeddingJobClaim, EmbeddingJobWork, bool, error) {
	if !validRenditionWorkerOwner(owner) || at.IsZero() || lease <= 0 || len(fingerprints) == 0 {
		return EmbeddingJobClaim{}, EmbeddingJobWork{}, false, errors.New("embedding claim is invalid")
	}
	executable, err := json.Marshal(fingerprints)
	if err != nil {
		return EmbeddingJobClaim{}, EmbeddingJobWork{}, false, err
	}
	exclusions, err := json.Marshal(append([]string{}, excluded...))
	if err != nil {
		return EmbeddingJobClaim{}, EmbeddingJobWork{}, false, err
	}
	var claim EmbeddingJobClaim
	var work EmbeddingJobWork
	found := false
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		spaces, err := EmbeddingExecutableSpaces(ctx, tx, fingerprints)
		if err != nil {
			return err
		}
		var claimedID string
		args := []any{jobID, jobID, at.UTC().Format(corestore.TimestampLayout), at.UTC().Format(corestore.TimestampLayout), at.UTC().Format(corestore.TimestampLayout), string(spaces), string(executable), string(exclusions)}
		for {
			var state string
			var count int
			var expiredEpoch int64
			err := tx.QueryRowContext(ctx, s.EmbeddingClaimSQL(jobID != ""), args...).Scan(&claimedID, &state, &count, &expiredEpoch)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if state != "running" || count < EmbeddingJobMaxClaims {
				break
			}
			// No live attempt remains to report a result. Retire only the
			// disposable job; an expired lease cannot publish catalog failure
			// authority or fabricate a receipt for an interrupted provider call.
			if _, err := tx.ExecContext(ctx, `UPDATE embedding_jobs
				SET state='retry_wait',failure_code=$1,claim_owner=NULL,lease_expires_at=NULL,updated_at=$2,available_at=$3
				WHERE job_id=$4 AND state='running' AND claim_epoch=$5`,
				EmbeddingFailureProviderUnavailable, at.UTC().Format(corestore.TimestampLayout), at.UTC().Add(embeddingRetryDelay(count)).Format(corestore.TimestampLayout), claimedID, expiredEpoch); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE current_rendition_roots SET active=0,released_at=$1
				WHERE root_id=$2 AND fencing_token=$3 AND active=1`, at.UTC().Format(corestore.TimestampLayout), corestore.StoredString(s.PostgresSchema != "", claimedID), expiredEpoch); err != nil {
				return err
			}
		}

		var epoch int64
		if err := tx.QueryRowContext(ctx, `SELECT 1+`+corestore.MetadataJSONDialect{Postgres: s.PostgresSchema != ""}.Maximum()+`(j.claim_epoch,
            COALESCE((SELECT max(claim_epoch) FROM embedding_jobs WHERE content_version_id=j.content_version_id AND profile_fingerprint=j.profile_fingerprint AND binding_id=j.binding_id AND input_kind=j.input_kind),0),
            COALESCE((SELECT fencing_token FROM embedding_heads WHERE content_version_id=j.content_version_id AND profile_fingerprint=j.profile_fingerprint AND binding_id=j.binding_id AND input_kind=j.input_kind),0),
            COALESCE((SELECT fencing_token FROM embedding_failures WHERE content_version_id=j.content_version_id AND profile_fingerprint=j.profile_fingerprint AND binding_id=j.binding_id AND input_kind=j.input_kind),0))
            FROM embedding_jobs j WHERE job_id=$1`, claimedID).Scan(&epoch); err != nil {
			return err
		}
		expires := at.UTC().Add(lease)
		if _, err := tx.ExecContext(ctx, `UPDATE embedding_jobs SET state='running',claim_count=claim_count+1,claim_owner=$1,claim_epoch=$2,lease_expires_at=$3,updated_at=$4 WHERE job_id=$5`,
			corestore.StoredString(s.PostgresSchema != "", owner), epoch, expires.Format(corestore.TimestampLayout), at.UTC().Format(corestore.TimestampLayout), claimedID); err != nil {
			return err
		}
		work, err = loadEmbeddingJobWorkTx(ctx, tx, s.Vault, claimedID)
		if err != nil {
			return err
		}
		root := CurrentRenditionRoot{ID: claimedID, Kind: RenditionRootWorkerLease,
			TargetKind: RenditionRootEmbeddingGeneration, TargetID: work.InputGeneration.ID,
			FencingToken: epoch, RecordedAt: at.UTC().Format(corestore.TimestampLayout), ExpiresAt: expires.Format(corestore.TimestampLayout)}
		if err := PutCurrentRenditionRootTx(ctx, tx, root, s.PostgresSchema != ""); err != nil {
			return err
		}
		claim = EmbeddingJobClaim{AttemptID: claimedID, Owner: owner, Epoch: epoch, LeaseExpiresAt: expires}
		found = true
		return nil
	})
	return claim, work, found, err
}

// EmbeddingExecutableSpaces narrows the indexed job scan to plausible spaces.
// The claim query still matches each job's binding to an executable descriptor;
// enqueueing already checks the binding's authority over its selected space.
func EmbeddingExecutableSpaces(ctx context.Context, tx *sql.Tx, fingerprints []string) ([]byte, error) {
	rows, err := tx.QueryContext(ctx, `SELECT canonical_profile FROM processing_profiles`)
	if err != nil {
		return nil, err
	}
	defer func(rows *sql.Rows) { _ = rows.Close() }(rows)
	var bindings []document.EmbeddingBindingV1
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			_ = rows.Close()
			return nil, err
		}
		var profile document.ProcessingProfileV1
		if err := json.Unmarshal(raw, &profile); err != nil {
			_ = rows.Close()
			return nil, err
		}
		for _, binding := range profile.Embeddings {
			if slices.Contains(fingerprints, binding.Descriptor.Fingerprint) {
				bindings = append(bindings, binding)
			}
		}
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows, err = tx.QueryContext(ctx, `SELECT vector_space_id,contract_version,descriptor_json FROM embedding_vector_spaces`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	spaces := []string{}
	for rows.Next() {
		var id, contract string
		var raw []byte
		if err := rows.Scan(&id, &contract, &raw); err != nil {
			return nil, err
		}
		var descriptor document.EmbeddingDescriptor
		if err := json.Unmarshal(raw, &descriptor); err != nil {
			return nil, err
		}
		if slices.ContainsFunc(bindings, func(binding document.EmbeddingBindingV1) bool {
			return descriptor.Fingerprint == binding.Descriptor.Fingerprint || contract == EmbeddingVectorSpaceContractV2 &&
				descriptor.ID == binding.Descriptor.ID && descriptor.Model == binding.Model && descriptor.CompatibilityID == binding.CompatibilityID &&
				descriptor.Dimension == binding.Dimensions && descriptor.Metric == binding.Metric && descriptor.Normalization == binding.Normalization &&
				descriptor.ScalarEncoding == binding.ScalarEncoding && descriptor.DocumentFormatter == binding.DocumentFormatter &&
				descriptor.QueryFormatter == binding.QueryFormatter && descriptor.ModelInput.Fingerprint == binding.ModelInput.Fingerprint
		}) {
			spaces = append(spaces, id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return json.Marshal(spaces)
}

func (s *Processing) EmbeddingClaimSQL(targeted bool) string {
	d := corestore.MetadataJSONDialect{Postgres: s.PostgresSchema != ""}
	jobs := "embedding_jobs j"
	watchFilter := ""
	if !targeted {
		if !d.Postgres {
			jobs += " INDEXED BY embedding_jobs_vector_state_ready"
		}
		// Watch-consent jobs must only execute through a watch lane that
		// verifies current watch routing, never through global worker claims.
		watchFilter = ` AND NOT ` + embeddingJobWatchConsentSQL
	}
	return `SELECT j.job_id,j.state,j.claim_count,j.claim_epoch FROM ` + jobs + `
			WHERE ($1='' OR j.job_id=$2)
			AND (j.state IN ('queued','retry_wait','running') OR (j.state='failed' AND j.failure_code='provider_unavailable')) AND j.available_at<=$3
			AND (j.state<>'running' OR j.lease_expires_at<=$4)
			  AND NOT EXISTS(SELECT 1 FROM current_rendition_roots r WHERE r.root_id=` + corestore.StoredStringSQL(s.PostgresSchema != "", "j.job_id") + `
			    AND r.active=1 AND r.expires_at>$5)
			  AND NOT EXISTS(SELECT 1 FROM embedding_jobs peer
			    WHERE peer.generation_id=j.generation_id AND peer.job_id<>j.job_id
			      AND peer.content_version_id=j.content_version_id AND peer.profile_fingerprint=j.profile_fingerprint
			      AND peer.binding_id=j.binding_id AND peer.input_kind=j.input_kind
			      AND peer.vector_space_id=j.vector_space_id
			      AND ((peer.state='running' AND peer.lease_expires_at>$4)
			        OR EXISTS(SELECT 1 FROM current_rendition_roots r
			          WHERE r.root_id=` + corestore.StoredStringSQL(s.PostgresSchema != "", "peer.job_id") + `
			            AND r.active=1 AND r.expires_at>$5))
			      AND EXISTS(SELECT 1 FROM processing_consent_grants g
			        JOIN current_processing_incarnation c ON c.incarnation_id=g.incarnation_id
			        WHERE g.grant_id=peer.authorization_grant_id
			          AND g.incarnation_id=peer.authorization_incarnation_id
			          AND (g.expires_at IS NULL OR g.expires_at>$4)
			          AND NOT EXISTS(SELECT 1 FROM processing_consent_revocations rv
			            WHERE rv.vault_uid=g.vault_uid AND rv.incarnation_id=g.incarnation_id
			              AND rv.principal=g.principal AND rv.scope=g.scope
			              AND rv.fence>peer.authorization_revocation_fence)))
			AND ` + s.embeddingJobEligibleSQL("$7", "$6") + watchFilter + `
			AND j.job_id NOT IN (SELECT value FROM ` + d.ArrayValues("$8") + `)
			ORDER BY j.available_at,j.job_id LIMIT 1`
}

const embeddingJobWatchConsentSQL = `EXISTS(SELECT 1 FROM processing_consent_grants g
		WHERE g.grant_id=j.authorization_grant_id AND g.input_classes_json='` + watchRenditionChunkInputClassesJSON + `')`

const embeddingJobSatisfiedSQL = `EXISTS(SELECT 1 FROM embedding_heads h
		JOIN embedding_sets s ON s.embedding_set_id=h.embedding_set_id
		WHERE h.content_version_id=j.content_version_id AND h.profile_fingerprint=j.profile_fingerprint
		  AND h.binding_id=j.binding_id
		  AND h.input_kind=j.input_kind AND s.profile_fingerprint=j.profile_fingerprint
		  AND s.input_generation_id=j.generation_id AND s.vector_space_id=j.vector_space_id)`

// embeddingJobEligibleSQL selects jobs j whose head is not yet published and
// whose binding has an executable descriptor among the JSON array in arg.
func (s *Processing) embeddingJobEligibleSQL(arg, spaceArg string) string {
	d := corestore.MetadataJSONDialect{Postgres: s.PostgresSchema != ""}
	bindings := "json_each(CAST(p.canonical_profile AS TEXT),'$.embeddings') b"
	if d.Postgres {
		bindings = "jsonb_array_elements(p.embedding_bindings_json::jsonb) AS b(value)"
	}
	spaces := `SELECT value FROM ` + d.ArrayValues(spaceArg)
	spaceFilter := `j.vector_space_id IN (` + spaces + `)`
	if d.Postgres {
		spaceFilter = `j.vector_space_id = ANY(ARRAY(` + spaces + `))`
	}
	return spaceFilter + ` AND NOT ` + embeddingJobSatisfiedSQL + `
	AND EXISTS(SELECT 1 FROM processing_profiles p, ` + bindings + `
	  WHERE p.profile_fingerprint=j.profile_fingerprint
	    AND ` + d.Text("b.value", "name") + `=j.binding_id AND ` + d.Text("b.value", "input_kind") + `=j.input_kind
	    AND ` + d.Text("b.value", "descriptor.fingerprint") + ` IN (SELECT value FROM ` + d.ArrayValues(arg) + `))`
}

// EmbeddingProviderRetryPending reports whether an executable job is waiting
// for a retry after the embedding provider was unavailable.
func (s *Processing) EmbeddingProviderRetryPending(ctx context.Context, fingerprints []string) (bool, error) {
	executable, err := json.Marshal(fingerprints)
	if err != nil {
		return false, err
	}
	var pending bool
	err = s.WithReadTx(ctx, func(tx *sql.Tx) error {
		spaces, err := EmbeddingExecutableSpaces(ctx, tx, fingerprints)
		if err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, s.EmbeddingProviderRetryPendingSQL(), string(spaces), string(executable)).Scan(&pending)
	})
	return pending, err
}

func (s *Processing) EmbeddingProviderRetryPendingSQL() string {
	return `SELECT EXISTS(SELECT 1 FROM (SELECT j.* FROM embedding_jobs j
		WHERE j.state IN ('failed','retry_wait','running') AND j.failure_code='provider_unavailable'
		AND ` + s.embeddingJobEligibleSQL("$2", "$1") + `
		AND NOT ` + embeddingJobWatchConsentSQL + `
		ORDER BY j.vector_space_id,j.failure_code,j.state LIMIT 9223372036854775807 OFFSET 0) j
		WHERE EXISTS(SELECT 1 FROM content_versions v JOIN nodes n ON n.id=v.node_id
		AND n.current_version_id=v.version_id AND n.trashed_at IS NULL WHERE v.version_id=j.content_version_id))`
}

func (s *Processing) RenewEmbeddingWork(ctx context.Context, claim EmbeddingJobClaim, at time.Time, lease time.Duration) (EmbeddingJobClaim, error) {
	expires := at.UTC().Add(lease)
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE embedding_jobs SET lease_expires_at=$1,updated_at=$2
			WHERE job_id=$3 AND state='running' AND claim_owner=$4 AND claim_epoch=$5 AND lease_expires_at>$6`, expires.Format(corestore.TimestampLayout),
			at.UTC().Format(corestore.TimestampLayout), claim.AttemptID, corestore.StoredString(s.PostgresSchema != "", claim.Owner), claim.Epoch, at.UTC().Format(corestore.TimestampLayout))
		if err != nil {
			return err
		}
		count, _ := result.RowsAffected()
		if count != 1 {
			return ErrEmbeddingJobFenced
		}
		result, err = tx.ExecContext(ctx, `UPDATE current_rendition_roots SET expires_at=$1,recorded_at=$2
			WHERE root_id=$3 AND root_kind=$4 AND fencing_token=$5 AND active=1 AND expires_at>$6`, expires.Format(corestore.TimestampLayout),
			at.UTC().Format(corestore.TimestampLayout), corestore.StoredString(s.PostgresSchema != "", claim.AttemptID), RenditionRootWorkerLease, claim.Epoch,
			at.UTC().Format(corestore.TimestampLayout))
		if err != nil {
			return err
		}
		count, _ = result.RowsAffected()
		if count != 1 {
			return ErrEmbeddingJobFenced
		}
		return nil
	})
	claim.LeaseExpiresAt = expires
	return claim, err
}

func (s *Processing) ValidateEmbeddingWork(ctx context.Context, claim EmbeddingJobClaim, work EmbeddingJobWork, at time.Time) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		return ValidateEmbeddingWorkTx(ctx, tx, s.Vault, claim, work, at, s.PostgresSchema != "")
	})
}

func ValidateEmbeddingWorkTx(ctx context.Context, tx *sql.Tx, vaultID string, claim EmbeddingJobClaim, work EmbeddingJobWork, at time.Time, postgres bool) error {
	if err := RequireEmbeddingWorkerLeaseTx(ctx, tx, claim.AttemptID, claim.Epoch, work.InputGeneration.ID, at, postgres); err != nil {
		if errors.Is(err, ErrCurrentRenditionRootFenced) {
			return ErrEmbeddingJobFenced
		}
		return err
	}
	current, err := loadEmbeddingJobWorkTx(ctx, tx, vaultID, claim.AttemptID)
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, corestore.ErrNotFound) {
		return ErrEmbeddingJobFenced
	}
	if err != nil {
		return err
	}
	if work.Descriptor.Fingerprint != current.Binding.Descriptor.Fingerprint ||
		!SameEmbeddingVectorSemantics(current.Descriptor, work.Descriptor) {
		return ErrEmbeddingJobFenced
	}
	current.Descriptor = work.Descriptor
	if work.Binding.InputKind == document.EmbeddingInputFace {
		if err := validateFaceEmbeddingGenerationTx(ctx, tx, work.InputGeneration, work.Binding.Name); err != nil {
			if errors.Is(err, corestore.ErrNotFound) {
				return ErrEmbeddingJobFenced
			}
			return err
		}
	}
	if work.Binding.InputKind == document.EmbeddingInputImage {
		if err := validateImageEmbeddingGenerationTx(ctx, tx, work.InputGeneration, work.Binding.Name); err != nil {
			return err
		}
	}
	if !reflect.DeepEqual(current, work) {
		return ErrEmbeddingJobFenced
	}
	var eligible bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM content_versions v
		JOIN nodes n ON n.id=v.node_id AND n.current_version_id=v.version_id AND n.trashed_at IS NULL
		WHERE v.version_id=$1)`, work.ContentVersionID).Scan(&eligible); err != nil {
		return err
	}
	if !eligible {
		return ErrEmbeddingJobFenced
	}
	if work.Automatic() {
		return validateAutomaticVideoEligibilityTx(ctx, tx, work.ContentVersionID, work.Binding.MaxInputBytes, postgres)
	}
	eligible, err = embeddingGenerationCurrentTx(ctx, tx, work.InputGeneration, work.ProcessingProfile.Fingerprint)
	if err != nil {
		return err
	}
	if !eligible {
		return ErrEmbeddingJobFenced
	}
	return nil
}

// BeginEmbeddingProviderEgress rechecks the claim and consent under the shared
// provider fence. The caller must close the fence when Embed returns.
func (s *Processing) BeginEmbeddingProviderEgress(ctx context.Context, claim EmbeddingJobClaim, work EmbeddingJobWork, prior *ProviderOperationAuthorization, at time.Time) (ProviderOperationAuthorization, *ProviderEgressFence, error) {
	if err := s.ProviderEgressMu.RLock(ctx); err != nil {
		return ProviderOperationAuthorization{}, nil, err
	}
	fence := &ProviderEgressFence{release: s.ProviderEgressMu.RUnlock}
	var auth ProviderOperationAuthorization
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if err := ValidateEmbeddingWorkTx(ctx, tx, s.Vault, claim, work, at, s.PostgresSchema != ""); err != nil {
			return err
		}
		request := work.Consent
		if request.PriorAuthorization == nil {
			return ErrEmbeddingJobFenced
		}
		if prior != nil && !sameProviderAuthorizationAuthority(*request.PriorAuthorization, *prior) {
			return ErrEmbeddingJobFenced
		}
		var err error
		auth, err = AuthorizeProviderOperationTx(ctx, tx, s.Vault, request, corestore.Now().UTC(), s.PostgresSchema != "")
		return err
	})
	if err != nil {
		fence.Close()
		return ProviderOperationAuthorization{}, nil, err
	}
	return auth, fence, nil
}

// ReleaseEmbeddingWork makes a stopped attempt immediately claimable again.
// Completed jobs and claims owned by a successor are left unchanged, even if
// the stopped attempt's lease has expired.
func (s *Processing) ReleaseEmbeddingWork(ctx context.Context, claim EmbeddingJobClaim, at time.Time) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE embedding_jobs
			SET state='queued',claim_owner=NULL,lease_expires_at=NULL,claim_count=claim_count-1,available_at=$1,updated_at=$2
			WHERE job_id=$3 AND state='running' AND claim_owner=$4 AND claim_epoch=$5`,
			at.UTC().Format(corestore.TimestampLayout), at.UTC().Format(corestore.TimestampLayout),
			claim.AttemptID, corestore.StoredString(s.PostgresSchema != "", claim.Owner), claim.Epoch)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil || changed == 0 {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE current_rendition_roots SET active=0,released_at=$1
			WHERE root_id=$2 AND fencing_token=$3 AND active=1`, at.UTC().Format(corestore.TimestampLayout), corestore.StoredString(s.PostgresSchema != "", claim.AttemptID), claim.Epoch)
		return err
	})
}

// AbandonEmbeddingWork retires disposable work without publishing a failure
// against authority that no longer belongs to this claim. A successor claim
// (or an expired or already completed job) is never changed.
func (s *Processing) AbandonEmbeddingWork(ctx context.Context, claim EmbeddingJobClaim, at time.Time) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE embedding_jobs
			SET state='abandoned',claim_owner=NULL,lease_expires_at=NULL,updated_at=$1
			WHERE job_id=$2 AND state='running' AND claim_owner=$3 AND claim_epoch=$4 AND lease_expires_at>$5`,
			at.UTC().Format(corestore.TimestampLayout), claim.AttemptID, corestore.StoredString(s.PostgresSchema != "", claim.Owner), claim.Epoch, at.UTC().Format(corestore.TimestampLayout))
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil || changed == 0 {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE current_rendition_roots SET active=0,released_at=$1
			WHERE root_id=$2 AND fencing_token=$3 AND active=1`, at.UTC().Format(corestore.TimestampLayout), corestore.StoredString(s.PostgresSchema != "", claim.AttemptID), claim.Epoch)
		return err
	})
}

func (s *Processing) FailEmbeddingWork(ctx context.Context, claim EmbeddingJobClaim, work EmbeddingJobWork, code EmbeddingFailureCode, receipt EmbeddingAttemptReceipt, at time.Time) error {
	state, available := "failed", at.UTC()
	var claims int
	if err := s.DB.QueryRowContext(ctx, `SELECT claim_count FROM embedding_jobs WHERE job_id=$1`, claim.AttemptID).Scan(&claims); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrEmbeddingJobFenced
		}
		return err
	}
	if code == EmbeddingFailureProviderUnavailable {
		state, available = "retry_wait", at.UTC().Add(embeddingRetryDelay(claims))
	}
	receipt.ReusedRows = 0 // a failed attempt publishes no rows
	return s.finishEmbeddingWork(ctx, claim, work, state, code, receipt, at, available)
}

func embeddingRetryDelay(claims int) time.Duration {
	if claims >= 5 {
		return 10 * time.Minute
	}
	return time.Minute * time.Duration(1<<max(claims-1, 0))
}

// PublishEmbeddingWork publishes the exact claimed set and completes its job in
// one transaction. Neither the visible head nor completed state can stand alone.
func (s *Processing) PublishEmbeddingWork(ctx context.Context, claim EmbeddingJobClaim, work EmbeddingJobWork,
	head EmbeddingHeadRecord, prior ProviderOperationAuthorization, receipt EmbeddingAttemptReceipt, at time.Time,
) error {
	if err := validateEmbeddingHeadRecord(head); err != nil {
		return err
	}
	if head.Key != (EmbeddingHeadKey{work.ContentVersionID, work.Binding.Name, work.Binding.InputKind}) ||
		head.ProcessingProfileFingerprint != work.ProcessingProfile.Fingerprint || head.VectorSpaceID != work.VectorSpaceID ||
		head.FencingToken != claim.Epoch {
		return ErrEmbeddingJobFenced
	}
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if err := ValidateEmbeddingWorkTx(ctx, tx, s.Vault, claim, work, at, s.PostgresSchema != ""); err != nil {
			return err
		}
		if _, err := publishEmbeddingHeadWithLeaseTx(ctx, tx, s.Vault, head, work.Consent, prior, claim.AttemptID, claim.Epoch, at, s.PostgresSchema != ""); err != nil {
			return err
		}
		return finishEmbeddingWorkTx(ctx, tx, s.Vault, claim, work, "completed", "", receipt, at, at, s.PostgresSchema != "")
	})
}

func (s *Processing) finishEmbeddingWork(ctx context.Context, claim EmbeddingJobClaim, work EmbeddingJobWork, state string,
	code EmbeddingFailureCode, receipt EmbeddingAttemptReceipt, at, available time.Time,
) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		return finishEmbeddingWorkTx(ctx, tx, s.Vault, claim, work, state, code, receipt, at, available, s.PostgresSchema != "")
	})
}

func receiptCounts(value sql.NullString) (int, int) {
	var receipt EmbeddingAttemptReceipt
	if value.Valid {
		_ = json.Unmarshal([]byte(value.String), &receipt)
	}
	return receipt.ReusedRows, receipt.ProviderCalls
}

func finishEmbeddingWorkTx(ctx context.Context, tx *sql.Tx, vaultID string, claim EmbeddingJobClaim, work EmbeddingJobWork, state string,
	code EmbeddingFailureCode, receipt EmbeddingAttemptReceipt, at, available time.Time, postgres bool,
) error {
	var previous sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT receipt_json FROM embedding_jobs WHERE job_id=$1`, claim.AttemptID).Scan(&previous); err != nil {
		return err
	}
	_, calls := receiptCounts(previous)
	receipt.ProviderCalls += calls
	encoded, err := json.Marshal(struct {
		AttemptID, ProviderFingerprint, ProfileFingerprint, BindingID, InputKind, FailureCode string
		Rows, Dimensions, ProviderCalls, ReusedRows, Retries                                  int
		ElapsedNanoseconds                                                                    int64
	}{receipt.AttemptID, receipt.ProviderFingerprint, receipt.ProfileFingerprint, receipt.BindingID,
		string(receipt.InputKind), receipt.FailureCode, receipt.Rows, receipt.Dimensions,
		receipt.ProviderCalls, receipt.ReusedRows, receipt.Retries, receipt.Elapsed.Nanoseconds()})
	if err != nil {
		return err
	}
	if code != "" {
		if err := ValidateEmbeddingWorkTx(ctx, tx, vaultID, claim, work, at, postgres); err != nil {
			return err
		}
	}
	result, err := tx.ExecContext(ctx, `UPDATE embedding_jobs SET state=$1,claim_owner=NULL,lease_expires_at=NULL,
			available_at=$2,failure_code=NULLIF($3,''),receipt_json=$4,updated_at=$5
			WHERE job_id=$6 AND state='running' AND claim_owner=$7 AND claim_epoch=$8 AND lease_expires_at>$9`, state,
		available.UTC().Format(corestore.TimestampLayout), code, string(encoded), at.UTC().Format(corestore.TimestampLayout),
		claim.AttemptID, corestore.StoredString(postgres, claim.Owner), claim.Epoch, at.UTC().Format(corestore.TimestampLayout))
	if err != nil {
		return err
	}
	count, _ := result.RowsAffected()
	if count != 1 {
		return ErrEmbeddingJobFenced
	}
	if code != "" {
		failure := EmbeddingFailureRecord{ContentVersionID: work.ContentVersionID,
			ProcessingProfileFingerprint: work.ProcessingProfile.Fingerprint, BindingID: work.Binding.Name,
			InputKind: work.Binding.InputKind, FailureCode: code, FailedAt: at.UTC().Format(corestore.TimestampLayout),
			FencingToken: claim.Epoch, AttachmentID: work.InputGeneration.AttachmentID}
		if err := validateEmbeddingFailureRecord(failure); err != nil {
			return err
		}
		if err := recordEmbeddingFailureTx(ctx, tx, failure); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE current_rendition_roots SET active=0,released_at=$1
			WHERE root_id=$2 AND fencing_token=$3 AND active=1`, at.UTC().Format(corestore.TimestampLayout), corestore.StoredString(postgres, claim.AttemptID), claim.Epoch)
	return err
}

func loadEmbeddingJobWorkTx(ctx context.Context, tx *sql.Tx, vaultID, jobID string) (EmbeddingJobWork, error) {
	var versionID, profileID, bindingID, generationID, spaceID, principal, scope string
	var grantID, incarnationID, grantInputs string
	var revocationFence int64
	err := tx.QueryRowContext(ctx, `SELECT j.content_version_id,j.profile_fingerprint,j.binding_id,j.generation_id,
		j.vector_space_id,j.principal,j.scope,j.authorization_grant_id,j.authorization_incarnation_id,
		j.authorization_revocation_fence,COALESCE(g.input_classes_json,'')
		FROM embedding_jobs j LEFT JOIN processing_consent_grants g ON g.grant_id=j.authorization_grant_id
		WHERE j.job_id=$1`, jobID).Scan(
		&versionID, &profileID, &bindingID, &generationID, &spaceID, &principal, &scope,
		&grantID, &incarnationID, &revocationFence, &grantInputs)
	if err != nil {
		return EmbeddingJobWork{}, err
	}
	profile, err := LoadProcessingProfile(ctx, tx, profileID)
	if err != nil {
		return EmbeddingJobWork{}, err
	}
	binding, fingerprints, err := EmbeddingBindingFromProfile(profile, bindingID)
	if err != nil {
		return EmbeddingJobWork{}, err
	}
	generation, err := LoadInputGenerationTx(ctx, tx, generationID)
	if err != nil {
		return EmbeddingJobWork{}, err
	}
	space, err := LoadVectorSpaceTx(ctx, tx, spaceID)
	if err != nil {
		return EmbeddingJobWork{}, err
	}
	var sourceHash, filename, mediaType string
	var sourceBytes int64
	if err := tx.QueryRowContext(ctx, `SELECT v.blob_hash,v.size,n.name,COALESCE(v.mime_type,'')
		FROM content_versions v JOIN nodes n ON n.id=v.node_id WHERE v.version_id=$1`, versionID).
		Scan(&sourceHash, &sourceBytes, &filename, &mediaType); err != nil {
		return EmbeddingJobWork{}, err
	}
	inputClass := string(binding.InputKind)
	disclosure := binding.DisclosureFingerprint
	if binding.InputKind == document.EmbeddingInputRenditionChunk && grantInputs == watchRenditionChunkInputClassesJSON {
		inputClass = WatchRenditionChunkInputClass
	} else if binding.InputKind == document.EmbeddingInputOriginalFile && grantInputs == automaticOriginalFileInputClassesJSON {
		inputClass = AutomaticOriginalFileConsentClass
		disclosure = AutomaticOriginalFileDisclosureFingerprint(binding)
	}
	return EmbeddingJobWork{VaultID: vaultID, ContentVersionID: versionID, ProcessingProfile: profile,
		Binding: binding, Descriptor: space.Descriptor, VectorSpaceID: spaceID,
		EmbeddingInputFingerprint: fingerprints.EmbeddingInput[binding.Name], InputGeneration: generation,
		SourceBlobHash: sourceHash, SourceBytes: sourceBytes, SourceFilename: filename, SourceMediaType: mediaType,
		Consent: ProviderOperationAuthorizationRequest{Principal: principal, Scope: scope,
			ProfileFingerprint: profileID, DisclosureFingerprint: disclosure,
			InputClasses: []string{inputClass}, RetainedArtifactClasses: []string{"embedding_vector_set"},
			PriorAuthorization: &ProviderOperationAuthorization{GrantID: grantID,
				ProcessingIncarnationID: incarnationID, RevocationFence: revocationFence}}}, nil
}

func sameProviderAuthorizationAuthority(left, right ProviderOperationAuthorization) bool {
	return left.GrantID == right.GrantID &&
		left.ProcessingIncarnationID == right.ProcessingIncarnationID &&
		left.RevocationFence == right.RevocationFence
}

func EmbeddingBindingFromProfile(profile ProcessingProfileRecord, name string) (document.EmbeddingBindingV1, document.FingerprintSet, error) {
	var value document.ProcessingProfileV1
	if err := json.Unmarshal(profile.CanonicalProfile, &value); err != nil {
		return document.EmbeddingBindingV1{}, document.FingerprintSet{}, err
	}
	_, fingerprints, err := document.CanonicalProfile(value)
	if err != nil {
		return document.EmbeddingBindingV1{}, document.FingerprintSet{}, err
	}
	for _, binding := range value.Embeddings {
		if binding.Name == name {
			return binding, fingerprints, nil
		}
	}
	return document.EmbeddingBindingV1{}, document.FingerprintSet{}, corestore.ErrNotFound
}

func validateEmbeddingJobGenerationTx(ctx context.Context, tx *sql.Tx, binding document.EmbeddingBindingV1, generation EmbeddingInputGenerationRecord) error {
	var sourceHash string
	if err := tx.QueryRowContext(ctx, `SELECT v.blob_hash FROM content_versions v
		JOIN nodes n ON n.id=v.node_id AND n.current_version_id=v.version_id AND n.trashed_at IS NULL
		WHERE v.version_id=$1`, generation.SourceVersionID).Scan(&sourceHash); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrEmbeddingJobFenced
		}
		return err
	}
	if binding.InputKind == document.EmbeddingInputFace {
		return validateFaceEmbeddingGenerationTx(ctx, tx, generation, binding.Name)
	}
	if binding.InputKind == document.EmbeddingInputImage {
		return validateImageEmbeddingGenerationTx(ctx, tx, generation, binding.Name)
	}
	if binding.InputKind == document.EmbeddingInputOriginalFile {
		if generation.ChunkPolicyFingerprint == ImageEmbeddingPolicyFingerprint() || generation.GenerationChecksum != sourceHash || len(generation.Inputs) != 1 ||
			generation.Inputs[0] != (EmbeddingInputReference{ID: generation.SourceVersionID, RenderedChecksum: sourceHash}) {
			return errors.New("direct embedding generation does not name exact source")
		}
		return nil
	}
	if generation.AttachmentID == "" || generation.GenerationBlobHash == "" {
		return errors.New("chunk embedding generation is not materialized")
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM rendition_attachments a
		JOIN rendition_heads h ON h.content_version_id=a.content_version_id
		 AND h.profile_fingerprint=a.profile_fingerprint AND h.attachment_id=a.attachment_id
		WHERE a.attachment_id=$1 AND a.content_version_id=$2 AND a.profile_fingerprint=$3`,
		generation.AttachmentID, generation.SourceVersionID, generation.ProcessingProfileFingerprint).Scan(&count); err != nil || count != 1 {
		return errors.New("chunk embedding generation attachment is stale")
	}
	return nil
}

func embeddingJobID(vaultID, versionID, profileID, bindingID string, inputKind document.EmbeddingInputKind,
	generationID, grantID, incarnationID string, revocationFence int64,
) string {
	values := []any{vaultID, versionID, profileID, bindingID, inputKind, generationID, grantID, incarnationID, revocationFence}
	hash := sha256.New()
	for _, value := range values {
		_, _ = fmt.Fprint(hash, value, "\x00")
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// RequeueUnavailableEmbeddingJob: Requeue retains the cumulative claim count, fencing epoch, and provider warning.
func (s *Processing) RequeueUnavailableEmbeddingJob(ctx context.Context, tx *sql.Tx, jobID, now string) error {
	query := `UPDATE embedding_jobs SET state='retry_wait',claim_owner=NULL,lease_expires_at=NULL,
	available_at=?,updated_at=? WHERE job_id=? AND state IN ('failed','retry_wait') AND failure_code='provider_unavailable'`
	if s.PostgresSchema != "" {
		query = `UPDATE embedding_jobs SET state='retry_wait',claim_owner=NULL,lease_expires_at=NULL,
		available_at=$1,updated_at=$2 WHERE job_id=$3 AND state IN ('failed','retry_wait') AND failure_code='provider_unavailable'`
	}
	_, err := tx.ExecContext(ctx, query, now, now, jobID)
	return err
}

// CompleteUnmatchedFaceWork retains a completed attempt without publishing empty vectors.
func (s *Processing) CompleteUnmatchedFaceWork(ctx context.Context, claim EmbeddingJobClaim, work EmbeddingJobWork, receipt EmbeddingAttemptReceipt, at time.Time) error {
	if work.Binding.InputKind != document.EmbeddingInputFace {
		return ErrEmbeddingJobFenced
	}
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if err := ValidateEmbeddingWorkTx(ctx, tx, s.Vault, claim, work, at, s.PostgresSchema != ""); err != nil {
			return err
		}
		return finishEmbeddingWorkTx(ctx, tx, s.Vault, claim, work, "completed", "", receipt, at, at, s.PostgresSchema != "")
	})
}
