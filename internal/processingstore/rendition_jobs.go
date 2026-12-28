package processingstore

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
)

// RenditionProviderAttemptLimit includes the initial submission.
const RenditionProviderAttemptLimit = 3

// RenditionJobState is the bounded durable execution state exposed to
// aggregate status. Provider bodies and source data are never job status.
type RenditionJobState string

const RenditionJobQueued RenditionJobState = "queued"

const RenditionJobRunning RenditionJobState = "running"

const RenditionJobRetryWait RenditionJobState = "retry_wait"

const RenditionJobOperatorRequired RenditionJobState = "operator_required"

const RenditionJobFailed RenditionJobState = "failed"

const RenditionJobCompleted RenditionJobState = "completed"

// RenditionJobPhase records only provider-neutral durable boundaries.
type RenditionJobPhase string

const RenditionPhaseQueued RenditionJobPhase = "queued"

const RenditionPhaseProvider RenditionJobPhase = "provider"

const RenditionPhaseBuildStaged RenditionJobPhase = "build_staged"

const RenditionPhaseGenerationStaged RenditionJobPhase = "generation_staged"

const RenditionPhasePublished RenditionJobPhase = "published"

// RenditionFailureCode is a bounded aggregate classification. It deliberately
// cannot carry provider text, paths, source bytes, or credentials.
type RenditionFailureCode string

const RenditionFailureTransient RenditionFailureCode = "transient"

const RenditionFailureTerminal RenditionFailureCode = "terminal"

const RenditionFailureAmbiguous RenditionFailureCode = "ambiguous"

const RenditionFailureConsent RenditionFailureCode = "consent"

const RenditionFailureStaleAuthority RenditionFailureCode = "stale_authority"

const RenditionFailurePDFPasswordRequired RenditionFailureCode = "pdf_password_required"

const RenditionFailureProviderTaskFailed RenditionFailureCode = "provider_task_failed"

// RenditionFailureProviderAuthentication and the next three name a cause
// the user can fix.
const RenditionFailureProviderAuthentication RenditionFailureCode = "provider_authentication"

const RenditionFailureUnsupportedInput RenditionFailureCode = "unsupported_input"

const RenditionFailureDocumentCharsExceeded RenditionFailureCode = "document_chars_exceeded"

const RenditionFailureProviderRejected RenditionFailureCode = "provider_rejected"

var ErrInvalidRenditionJobRequest = errors.New("invalid rendition job request")

var ErrRenditionJobLeaseHeld = errors.New("rendition job lease is held")

var ErrRenditionJobFenced = errors.New("rendition job claim is fenced")

var ErrRenditionJobOperatorRequired = errors.New("rendition job requires operator resolution")

var ErrRenditionJobTerminal = errors.New("rendition job is terminal")

var ErrRenditionJobStaleAuthority = errors.New("rendition job authority is stale")

var ErrRenditionJobWaiterReselected = errors.New("rendition job waiter authority was reselected")

// ErrRenditionJobTranscriptionOverdue refuses a recording while Docling
// still has one that has outlasted its wait limit.
var ErrRenditionJobTranscriptionOverdue = fmt.Errorf("%w: a transcription is past its wait limit", ErrRenditionJobLeaseHeld)

// ErrRenditionJobUnfinished refuses a request under changed settings while the
// provider still holds a conversion, or while a Docling recording is still
// queued under the previous settings. Only the settings that sent or queued it
// can run that job, so nothing else joins it; the published result is reused later.
var ErrRenditionJobUnfinished = errors.New("a file is still converting; try again later")

// RenditionJobFailedError is ErrRenditionJobTerminal with the job's stored cause.
type RenditionJobFailedError struct {
	Code RenditionFailureCode
	// Both are zero unless Code is RenditionFailureDocumentCharsExceeded.
	Characters, CharacterLimit int
}

func (e *RenditionJobFailedError) Error() string {
	return fmt.Sprintf("%s: %s", ErrRenditionJobTerminal, e.Code)
}

func (e *RenditionJobFailedError) Unwrap() error { return ErrRenditionJobTerminal }

// DoclingRecordingSQL matches a job that transcribes a recording through Docling.
func (s *Processing) DoclingRecordingSQL() string {
	d := corestore.MetadataJSONDialect{Postgres: s.PostgresSchema != ""}
	return d.Text("execution_identity_json", "authorization.provider_id") + `='` + document.DoclingProviderID + `' AND ` +
		d.Text("execution_identity_json", "authorization.media_family") + ` IN ('audio','video')`
}

// RenditionServers holds the rendition descriptors configured profiles use.
// Recordings take turns at Docling, and scans take turns at a dedicated
// reader. A job without a configured descriptor holds nothing.
type RenditionServers map[string]RenditionServer

// RenditionServer identifies how a configured descriptor shares workers.
type RenditionServer int

const (
	ConfiguredServer RenditionServer = iota + 1
	ScanReader
)

func (servers RenditionServers) scanReader() string {
	for fingerprint, server := range servers {
		if server == ScanReader {
			return fingerprint
		}
	}
	return ""
}

// scanBusySQL matches a queued scan only while its reader has a live lease.
// Use the same predicate when listing candidates and under the writer lock.
func (s *Processing) scanBusySQL(reader, now string) string {
	descriptor := s.descriptorFingerprintSQL()
	return `phase='queued' AND ` + descriptor + `=` + reader + ` AND EXISTS (
		SELECT 1 FROM rendition_jobs WHERE state='running' AND lease_expires_at>` + now + `
		AND ` + descriptor + `=` + reader + `)`
}

func (s *Processing) descriptorFingerprintSQL() string {
	return corestore.MetadataJSONDialect{Postgres: s.PostgresSchema != ""}.Text("execution_identity_json", "authorization.descriptor_fingerprint")
}

type doclingTranscription struct {
	descriptor string
	overdue    bool
}

// doclingBusy lists the recordings Docling still has at now.
func (s *Processing) doclingBusy(ctx context.Context, q corestore.MetadataQuerier, now string) (_ []doclingTranscription, retErr error) {
	rows, err := q.QueryContext(ctx, `SELECT `+s.descriptorFingerprintSQL()+`,
		CASE WHEN state='retry_wait' AND failure_code='ambiguous' THEN 1 ELSE 0 END
		FROM rendition_jobs WHERE `+s.doclingBusySQL("$1"), now)
	if err != nil {
		return nil, fmt.Errorf("listing transcriptions in progress: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()
	var busy []doclingTranscription
	for rows.Next() {
		var transcription doclingTranscription
		if err := rows.Scan(&transcription.descriptor, &transcription.overdue); err != nil {
			return nil, fmt.Errorf("reading a transcription in progress: %w", err)
		}
		busy = append(busy, transcription)
	}
	return busy, rows.Err()
}

// requireDoclingFreeTx refuses to upload a recording while Docling still has
// another.
func (s *Processing) requireDoclingFreeTx(ctx context.Context, tx *sql.Tx, jobID, now string, servers RenditionServers) error {
	var recording int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM rendition_jobs WHERE job_id=$1 AND `+s.DoclingRecordingSQL(),
		jobID).Scan(&recording)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading the recording to transcribe: %w", err)
	}
	busy, err := s.doclingBusy(ctx, tx, now)
	if err != nil {
		return err
	}
	var held error
	for _, other := range busy {
		switch {
		case servers[other.descriptor] == 0:
		case other.overdue:
			return ErrRenditionJobTranscriptionOverdue
		default:
			held = ErrRenditionJobLeaseHeld
		}
	}
	return held
}

// doclingBusySQL matches a recording Docling still has: one with a saved task,
// or one being uploaded under a lease that is live at the now placeholder.
// Docling can fail either recording when it gets a second one meanwhile.
func (s *Processing) doclingBusySQL(now string) string {
	return s.DoclingRecordingSQL() + ` AND (phase='provider' AND provider_resume_handle IS NOT NULL
		AND state IN ('queued','running','retry_wait')
		OR phase IN ('queued','provider') AND state='running' AND lease_expires_at>` + now + `)`
}

// RenditionJobErrorRetryable reports whether err is a transient catalog
// failure that can be retried. Workers may retry these errors while their fenced lease
// remains live; all other catalog errors require normal state classification.
func (s *Processing) RenditionJobErrorRetryable(err error) bool {
	if s == nil || err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if s.PostgresSchema == "" {
		return errors.Is(err, sql.ErrConnDone) || errors.Is(err, driver.ErrBadConn) || s.Driver.IsBusy(err)
	}
	var state interface{ SQLState() string }
	if errors.As(err, &state) {
		switch state.SQLState() {
		case "40001", "40P01", "55P03":
			return true // PostgreSQL has explicitly aborted the transaction.
		}
	}
	// A lost COMMIT response can surface as a retry-safe "conn closed" error
	// even when the write committed. Only retry it before the commit boundary.
	if errors.Is(err, corestore.ErrCommitTx) {
		return false
	}
	return pgconn.SafeToRetry(err) || errors.Is(err, sql.ErrConnDone) || errors.Is(err, driver.ErrBadConn)
}

// RenditionJobRequest joins one authorized version/profile waiter to the
// immutable shared build identity.
type RenditionJobRequest struct {
	ContentVersionID       string
	Profile                ProcessingProfileRecord
	CapturedArtifactPolicy jsontext.Value
	ExecutionIdentity      document.RenditionExecutionIdentityV1
	Authorization          ProviderOperationAuthorizationRequest
	// ExplicitStart marks a person's request, including text search setup.
	ExplicitStart bool
}

// RenditionJob is sanitized durable status for one shared immutable build.
type RenditionJob struct {
	ID                                string
	SourceSHA256                      string
	RenditionRequestFingerprint       string
	EvidenceLexicalFingerprint        string
	CapturedArtifactPolicyFingerprint string
	ExecutionIdentityFingerprint      string
	State                             RenditionJobState
	Phase                             RenditionJobPhase
	ClaimEpoch                        int64
	ProviderAttempts                  int
	FailureCode                       RenditionFailureCode
	// FailureCharacters and FailureCharacterLimit size a document that
	// exceeded its profile's max_document_chars.
	FailureCharacters     int
	FailureCharacterLimit int
	WaiterCount           int
	PublishedWaiterCount  int
}

// RenditionJobWaiter is one version/profile authority waiting to attach the
// shared build. Its ID is not part of build identity or artifact bytes.
type RenditionJobWaiter struct {
	ID                           string
	JobID                        string
	ContentVersionID             string
	ProfileFingerprint           string
	AttachmentID                 string
	State                        string
	FailureCode                  RenditionFailureCode
	AuthorizationGrantID         string
	AuthorizationIncarnationID   string
	AuthorizationRevocationFence int64
}

// RenditionJobClaim is the worker-only fenced lease. ResumeHandle is opaque
// and is never included in aggregate job status.
type RenditionJobClaim struct {
	JobID            string
	Owner            string
	Epoch            int64
	ProviderAttempts int
	LeaseExpires     time.Time
	Phase            RenditionJobPhase
	ResumeHandle     string
}

// RenditionJobWork is the provider-neutral immutable input needed by a worker
// after it owns a claim. It contains identities and policy, never source bytes,
// paths, provider payloads, credentials, or the opaque resume handle.
type RenditionJobWork struct {
	VaultID                string
	Job                    RenditionJob
	Waiter                 RenditionJobWaiter
	Profile                ProcessingProfileRecord
	CapturedArtifactPolicy jsontext.Value
	ExecutionIdentity      document.RenditionExecutionIdentityV1
	ExecutionSnapshot      *document.RenditionExecutionSnapshotV1
}

// RenditionJobByID returns bounded aggregate status without continuation
// handles, consent details, filenames, provider payloads, or source contents.
func (s *Processing) RenditionJobByID(ctx context.Context, id string) (RenditionJob, error) {
	if err := ValidateCatalogSHA256(id, "rendition job ID"); err != nil {
		return RenditionJob{}, fmt.Errorf("rendition job: %w", corestore.ErrNotFound)
	}
	job, err := LoadRenditionJobTx(ctx, s.DB, id)
	if err != nil {
		return RenditionJob{}, fmt.Errorf("rendition job %s: %w", id, err)
	}
	return job, nil
}

// RenditionInputBinding returns the exact auxiliary input frozen into one
// rendition build's executable identity.
func (s *Processing) RenditionInputBinding(ctx context.Context, buildID string) (string, error) {
	var raw string
	err := s.DB.QueryRowContext(ctx, `SELECT execution_identity_json FROM rendition_jobs WHERE job_id=$1`,
		buildID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var identity document.RenditionExecutionIdentityV1
	if err := json.Unmarshal([]byte(raw), &identity, json.RejectUnknownMembers(true)); err != nil {
		return "", fmt.Errorf("decoding rendition input binding: %w", err)
	}
	return identity.Upload.InputBinding, nil
}

func (s *Processing) RenditionJobWaiterByID(ctx context.Context, id string) (RenditionJobWaiter, error) {
	if err := ValidateCatalogSHA256(id, "rendition waiter ID"); err != nil {
		return RenditionJobWaiter{}, fmt.Errorf("rendition waiter: %w", corestore.ErrNotFound)
	}
	waiter, err := LoadRenditionJobWaiterTx(ctx, s.DB, id)
	if err != nil {
		return RenditionJobWaiter{}, fmt.Errorf("rendition waiter %s: %w", id, err)
	}
	return waiter, nil
}

const RequeueRenditionSQL = `
	UPDATE rendition_jobs SET state='queued',phase='queued',claim_owner=NULL,
	lease_expires_at=NULL,provider_started=0,provider_resume_handle=NULL,execution_snapshot_json=NULL,
	selected_waiter_id=NULL,authorization_grant_id=NULL,authorization_incarnation_id=NULL,
	authorization_revocation_fence=NULL,failure_code=NULL,updated_at=$1`

// ExpireInterruptedRenditionLeases requires the exclusive SQLite vault lock and
// must run before any workers start.
func (s *Processing) ExpireInterruptedRenditionLeases(ctx context.Context, at time.Time) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		now := at.UTC().Format(corestore.TimestampLayout)
		// Never submit Docling's audio and video transcriptions again here.
		ocrJobs := `state='running' AND ` + corestore.MetadataJSONDialect{}.Text("execution_identity_json", "authorization.media_family") + ` NOT IN ('audio','video')`
		if _, err := tx.ExecContext(ctx, RequeueRenditionSQL+`
			WHERE `+ocrJobs+` AND provider_started=1 AND provider_resume_handle IS NULL
			  AND provider_attempts < $2 AND phase NOT IN ('build_staged','generation_staged')
			  AND `+corestore.MetadataJSONDialect{}.Text("execution_identity_json", "authorization.provider_id")+` IN ($3,$4,$5,$6)`,
			now, RenditionProviderAttemptLimit, document.MistralOCRProviderID, document.DoclingProviderID, document.PDFPagesProviderID, document.ImageUnderstandingProviderID); err != nil {
			return fmt.Errorf("requeueing interrupted provider calls: %w", err)
		}
		_, err := tx.ExecContext(ctx, `UPDATE rendition_jobs SET lease_expires_at=$1 WHERE state='running'`, now)
		return err
	})
}

// ClaimRenditionJob claims or reclaims one exact job. An expired provider
// phase without a durable provider handle is quarantined unless its immutable
// binding qualifies for replay-safe preparation.
func (s *Processing) ClaimRenditionJob(
	ctx context.Context, jobID, owner string, at time.Time, lease time.Duration, servers RenditionServers,
) (RenditionJobClaim, error) {
	if err := ValidateCatalogSHA256(jobID, "rendition job ID"); err != nil {
		return RenditionJobClaim{}, err
	}
	if !validRenditionWorkerOwner(owner) {
		return RenditionJobClaim{}, errors.New("rendition worker owner is invalid")
	}
	if lease < time.Second || lease > time.Hour {
		return RenditionJobClaim{}, errors.New("rendition job lease must be between one second and one hour")
	}
	at = at.UTC()
	expires := at.Add(lease)
	var claim RenditionJobClaim
	operatorRequired := false
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		var state RenditionJobState
		var phase RenditionJobPhase
		var currentOwner, leaseRaw, availableRaw, resume, generationID sql.NullString
		var epoch int64
		var providerAttempts int
		var providerStarted bool
		err := tx.QueryRowContext(ctx, `
			SELECT state,phase,claim_owner,claim_epoch,lease_expires_at,available_at,
			       provider_started,provider_attempts,provider_resume_handle,lexical_generation_id
			FROM rendition_jobs WHERE job_id=$1`, jobID).Scan(
			&state, &phase, &currentOwner, &epoch, &leaseRaw, &availableRaw,
			&providerStarted, &providerAttempts, &resume, &generationID)
		if errors.Is(err, sql.ErrNoRows) {
			return corestore.ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("reading rendition job claim: %w", err)
		}
		if state == RenditionJobOperatorRequired {
			operatorRequired = true
			return nil
		}
		if state == RenditionJobCompleted || state == RenditionJobFailed {
			return ErrRenditionJobTerminal
		}
		if state == RenditionJobRunning {
			leaseExpiry, parseErr := time.Parse(corestore.TimestampLayout, leaseRaw.String)
			if parseErr != nil {
				return fmt.Errorf("reading rendition job lease: %w", parseErr)
			}
			if leaseExpiry.After(at) {
				return ErrRenditionJobLeaseHeld
			}
			if renditionJobProviderBoundaryAmbiguous(phase, providerStarted, resume.Valid) {
				// Photo descriptions, local text, and durable worker jobs can safely run again.
				var repeatable bool
				if err := tx.QueryRowContext(ctx, `SELECT `+corestore.MetadataJSONDialect{Postgres: s.PostgresSchema != ""}.Text("execution_identity_json", "upload.input_kind")+`='derived_upload' OR `+corestore.MetadataJSONDialect{Postgres: s.PostgresSchema != ""}.Text("execution_identity_json", "authorization.provider_id")+` IN ('`+document.PDFTextProviderID+`','`+document.WorkerProviderID+`') FROM rendition_jobs WHERE job_id=$1`, jobID).Scan(&repeatable); err != nil {
					return fmt.Errorf("reading rendition job input kind: %w", err)
				}
				if repeatable {
					if _, err := tx.ExecContext(ctx, RequeueRenditionSQL+" WHERE job_id=$2", at.Format(corestore.TimestampLayout), jobID); err != nil {
						return fmt.Errorf("requeueing replay-safe rendition: %w", err)
					}
					state, phase, providerStarted = RenditionJobQueued, RenditionPhaseQueued, false
				}
			}
			if renditionJobProviderBoundaryAmbiguous(phase, providerStarted, resume.Valid) {
				if _, err := tx.ExecContext(ctx, `
					UPDATE rendition_jobs SET state='operator_required',claim_owner=NULL,
					lease_expires_at=NULL,failure_code='ambiguous',updated_at=$1 WHERE job_id=$2`,
					at.Format(corestore.TimestampLayout), jobID); err != nil {
					return fmt.Errorf("quarantining ambiguous rendition job: %w", err)
				}
				operatorRequired = true
				return nil
			}
		}
		available, parseErr := time.Parse(corestore.TimestampLayout, availableRaw.String)
		if parseErr != nil {
			return fmt.Errorf("reading rendition job availability: %w", parseErr)
		}
		if available.After(at) {
			return ErrRenditionJobLeaseHeld
		}
		// Only an upload waits; a saved task is always collected.
		if phase == RenditionPhaseQueued {
			if reader := servers.scanReader(); reader != "" {
				var busy bool
				err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM rendition_jobs WHERE job_id=$1 AND `+s.scanBusySQL("$2", "$3")+`)`, jobID, reader, at.Format(corestore.TimestampLayout)).Scan(&busy)
				if err != nil {
					return fmt.Errorf("checking scan reader lease: %w", err)
				}
				if busy {
					return ErrRenditionJobLeaseHeld
				}
			}
			if err := s.requireDoclingFreeTx(ctx, tx, jobID, at.Format(corestore.TimestampLayout), servers); err != nil {
				return err
			}
		}
		epoch++
		result, err := tx.ExecContext(ctx, `
			UPDATE rendition_jobs SET state='running',claim_owner=$1,claim_epoch=$2,
				lease_expires_at=$3,failure_code=NULL,updated_at=$4 WHERE job_id=$5`,
			corestore.StoredString(s.PostgresSchema != "", owner), epoch, expires.Format(corestore.TimestampLayout), at.Format(corestore.TimestampLayout), jobID)
		if err != nil {
			return fmt.Errorf("claiming rendition job: %w", err)
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("reading rendition job transition result: %w", err)
		}
		if changed != 1 {
			return ErrRenditionJobFenced
		}
		if err := refreshRenditionJobRootsTx(
			ctx, tx, jobID, phase, generationID, epoch, at.Format(corestore.TimestampLayout), s.PostgresSchema != ""); err != nil {
			return err
		}
		claim = RenditionJobClaim{JobID: jobID, Owner: owner, Epoch: epoch,
			ProviderAttempts: providerAttempts,
			LeaseExpires:     expires, Phase: phase, ResumeHandle: resume.String}
		return nil
	})
	if err != nil {
		return RenditionJobClaim{}, err
	}
	if operatorRequired {
		return RenditionJobClaim{}, ErrRenditionJobOperatorRequired
	}
	return claim, nil
}

// ClaimNextRenditionJob finds and fences one ready job. Races are resolved by
// ClaimRenditionJob; an ambiguous expired candidate is quarantined and the
// scan continues without preventing unrelated work from progressing.
func (s *Processing) ClaimNextRenditionJob(
	ctx context.Context, owner string, at time.Time, lease time.Duration, servers RenditionServers,
) (RenditionJobClaim, bool, error) {
	now := at.UTC().Format(corestore.TimestampLayout)
	busy, err := s.doclingBusy(ctx, s.DB, now)
	if err != nil {
		return RenditionJobClaim{}, false, err
	}
	// Exclude waiting recordings and scans before the limit so a backlog
	// cannot hide other jobs.
	waiting := ""
	if slices.ContainsFunc(busy, func(other doclingTranscription) bool { return servers[other.descriptor] != 0 }) {
		waiting = ` AND NOT (phase='queued' AND ` + s.DoclingRecordingSQL() + `)`
	}
	args := []any{now, now}
	limit := "$3"
	if reader := servers.scanReader(); reader != "" {
		waiting += " AND NOT (" + s.scanBusySQL("$3", "$2") + ")"
		args = append(args, reader)
		limit = "$4"
	}
	args = append(args, cmp.Or(s.RenditionClaimScanLimit, 64))
	rows, err := s.DB.QueryContext(ctx, `
		SELECT job_id FROM rendition_jobs
		WHERE ((state IN ('queued','retry_wait') AND available_at<=$1)
		   OR (state='running' AND lease_expires_at<=$2))`+waiting+`
		ORDER BY available_at,job_id LIMIT `+limit, args...)
	if err != nil {
		return RenditionJobClaim{}, false, fmt.Errorf("listing claimable rendition jobs: %w", err)
	}
	var ids []string
	if err := func() (retErr error) {
		defer func() { retErr = errors.Join(retErr, rows.Close()) }()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return fmt.Errorf("reading claimable rendition job: %w", err)
			}
			ids = append(ids, id)
		}
		return rows.Err()
	}(); err != nil {
		return RenditionJobClaim{}, false, fmt.Errorf("listing claimable rendition jobs: %w", err)
	}
	for _, id := range ids {
		claim, err := s.ClaimRenditionJob(ctx, id, owner, at, lease, servers)
		if err == nil {
			return claim, true, nil
		}
		if errors.Is(err, ErrRenditionJobLeaseHeld) ||
			errors.Is(err, ErrRenditionJobOperatorRequired) ||
			errors.Is(err, ErrRenditionJobTerminal) || errors.Is(err, corestore.ErrNotFound) {
			continue
		}
		return RenditionJobClaim{}, false, err
	}
	return RenditionJobClaim{}, false, nil
}

// RenditionJobWorkByClaim snapshots the exact shared build and selected
// waiter after checking the live lease.
func (s *Processing) RenditionJobWorkByClaim(
	ctx context.Context, claim RenditionJobClaim, at time.Time,
) (RenditionJobWork, error) {
	var work RenditionJobWork
	var noAuthorizedWaiter error
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		job, err := RequireRenditionClaimTx(ctx, tx, claim, at)
		if err != nil {
			return err
		}
		var waiterID sql.NullString
		var policy, executionIdentityJSON string
		var executionSnapshotJSON sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT selected_waiter_id,
			captured_artifact_policy_json,execution_identity_json,execution_snapshot_json
			FROM rendition_jobs WHERE job_id=$1`, claim.JobID).Scan(
			&waiterID, &policy, &executionIdentityJSON, &executionSnapshotJSON); err != nil {
			return fmt.Errorf("reading rendition work identity: %w", err)
		}
		executionIdentity, err := document.ParseRenditionExecutionIdentityV1(
			[]byte(executionIdentityJSON))
		if err != nil {
			return fmt.Errorf("reading rendition execution identity: %w", err)
		}
		var executionSnapshot *document.RenditionExecutionSnapshotV1
		if executionSnapshotJSON.Valid {
			parsed, err := document.ParseRenditionExecutionSnapshotV1(
				[]byte(executionSnapshotJSON.String))
			if err != nil {
				return fmt.Errorf("reading rendition execution snapshot: %w", err)
			}
			executionSnapshot = &parsed
		}
		if waiterID.Valid {
			_, err := RenditionWaiterAuthorizationTx(ctx, tx, job, waiterID.String)
			if errors.Is(err, ErrRenditionJobStaleAuthority) {
				// Equivalent work can still serve another current source.
				waiterID.Valid = false
			} else if err != nil {
				return err
			}
		}
		if !waiterID.Valid {
			candidateID, candidateAuthorization, selectErr := selectRenditionJobWaiterTx(
				ctx, tx, s.Vault, job, at.UTC(), s.PostgresSchema != "")
			if selectErr != nil {
				if !errors.Is(selectErr, ErrProcessingConsentRequired) &&
					!errors.Is(selectErr, ErrRenditionJobStaleAuthority) {
					return selectErr
				}
				// Commit expected rejections; database failures must roll back.
				noAuthorizedWaiter = selectErr
			} else {
				waiterID = sql.NullString{String: candidateID, Valid: true}
				if _, err := tx.ExecContext(ctx, `UPDATE rendition_jobs SET
				selected_waiter_id=$1,authorization_grant_id=$2,
				authorization_incarnation_id=$3,authorization_revocation_fence=$4,updated_at=$5
				WHERE job_id=$6 AND claim_epoch=$7`, candidateID,
					candidateAuthorization.GrantID,
					candidateAuthorization.ProcessingIncarnationID,
					candidateAuthorization.RevocationFence,
					at.UTC().Format(corestore.TimestampLayout), claim.JobID, claim.Epoch); err != nil {
					return fmt.Errorf("recording rendition waiter authorization: %w", err)
				}
			}
		}
		if noAuthorizedWaiter == nil {
			waiter, err := LoadRenditionJobWaiterTx(ctx, tx, waiterID.String)
			if err != nil {
				return err
			}
			profile, err := LoadProcessingProfile(ctx, tx, waiter.ProfileFingerprint)
			if err != nil {
				return err
			}
			if _, err := RenditionWaiterAuthorizationTx(ctx, tx, job, waiter.ID); err != nil {
				return err
			}
			work = RenditionJobWork{
				VaultID: s.Vault, Job: job, Waiter: waiter, Profile: profile,
				CapturedArtifactPolicy: jsontext.Value(policy), ExecutionIdentity: executionIdentity,
				ExecutionSnapshot: executionSnapshot,
			}
		}
		return nil
	})
	if err == nil && noAuthorizedWaiter != nil {
		return RenditionJobWork{}, noAuthorizedWaiter
	}
	return work, err
}

func selectRenditionJobWaiterTx(
	ctx context.Context, tx *sql.Tx, vaultID string, job RenditionJob, at time.Time, postgres bool,
) (string, ProviderOperationAuthorization, error) {
	waiterIDs, err := RenditionWaitingIDsTx(ctx, tx, job.ID)
	if err != nil {
		return "", ProviderOperationAuthorization{}, err
	}
	sawStale := false
	for _, candidateID := range waiterIDs {
		request, err := RenditionWaiterAuthorizationTx(ctx, tx, job, candidateID)
		var authorization ProviderOperationAuthorization
		if err == nil {
			authorization, err = AuthorizeProviderOperationTx(ctx, tx, vaultID, request, at, postgres)
		}
		if err == nil {
			return candidateID, authorization, nil
		}
		failureCode := RenditionFailureConsent
		if errors.Is(err, ErrRenditionJobStaleAuthority) {
			sawStale = true
			failureCode = RenditionFailureStaleAuthority
		} else if !errors.Is(err, ErrProcessingConsentRequired) &&
			!errors.Is(err, ErrProcessingConsentExpired) &&
			!errors.Is(err, ErrProcessingConsentRevoked) {
			return "", ProviderOperationAuthorization{}, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE rendition_job_waiters
			SET state='rejected',failure_code=$1,updated_at=$2 WHERE waiter_id=$3`,
			failureCode, at.Format(corestore.TimestampLayout), candidateID); err != nil {
			return "", ProviderOperationAuthorization{}, fmt.Errorf(
				"rejecting unauthorized rendition waiter: %w", err)
		}
	}
	if sawStale && len(waiterIDs) != 0 {
		return "", ProviderOperationAuthorization{}, ErrRenditionJobStaleAuthority
	}
	return "", ProviderOperationAuthorization{}, ErrProcessingConsentRequired
}

// RenewRenditionJobClaim extends the execution lease under the same epoch. A
// late heartbeat cannot revive an expired or stolen lease; staged artifacts
// are protected independently by durable job roots until a terminal state.
func (s *Processing) RenewRenditionJobClaim(
	ctx context.Context, claim RenditionJobClaim, at time.Time, lease time.Duration,
) (RenditionJobClaim, error) {
	if lease < time.Second || lease > time.Hour {
		return RenditionJobClaim{}, errors.New("rendition job lease must be between one second and one hour")
	}
	expires := at.UTC().Add(lease)
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		job, err := RequireRenditionClaimTx(ctx, tx, claim, at)
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE rendition_jobs SET
			lease_expires_at=$1,updated_at=$2 WHERE job_id=$3 AND claim_owner=$4 AND claim_epoch=$5`,
			expires.Format(corestore.TimestampLayout), at.UTC().Format(corestore.TimestampLayout),
			claim.JobID, corestore.StoredString(s.PostgresSchema != "", claim.Owner), claim.Epoch)
		if err != nil {
			return fmt.Errorf("renewing rendition job claim: %w", err)
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("reading rendition job transition result: %w", err)
		}
		if changed != 1 {
			return ErrRenditionJobFenced
		}
		claim.LeaseExpires = expires
		claim.Phase = job.Phase
		return nil
	})
	return claim, err
}

// BeginRenditionProvider atomically rechecks the exact source, profile,
// consent, claim epoch, and lease immediately before provider egress.
func (s *Processing) BeginRenditionProvider(
	ctx context.Context, claim RenditionJobClaim, waiterID string, at time.Time,
	snapshots ...document.RenditionExecutionSnapshotV1,
) (ProviderOperationAuthorization, error) {
	if len(snapshots) > 1 {
		return ProviderOperationAuthorization{}, errors.New(
			"beginning rendition provider accepts at most one execution snapshot")
	}
	var snapshotJSON []byte
	var snapshotFingerprint string
	var err error
	if len(snapshots) == 1 {
		snapshotJSON, err = document.CanonicalRenditionExecutionSnapshotV1(snapshots[0])
		if err != nil {
			return ProviderOperationAuthorization{}, fmt.Errorf(
				"beginning rendition provider: execution snapshot: %w", err)
		}
		_, snapshotFingerprint, err = document.CanonicalRenditionExecutionIdentityV1(
			snapshots[0].Identity)
		if err != nil {
			return ProviderOperationAuthorization{}, fmt.Errorf(
				"beginning rendition provider: execution identity: %w", err)
		}
	}
	var authorization ProviderOperationAuthorization
	var authorityErr error
	var waiterReselected bool
	attemptIncrement := 0
	if len(snapshotJSON) != 0 {
		attemptIncrement = 1
	}
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		job, err := RequireRenditionClaimTx(ctx, tx, claim, at)
		if err != nil {
			return err
		}
		request, requestErr := RenditionWaiterAuthorizationTx(ctx, tx, job, waiterID)
		if requestErr != nil && !errors.Is(requestErr, ErrRenditionJobStaleAuthority) {
			return requestErr
		}
		if requestErr != nil {
			err = requestErr
		}
		var selected, grant, incarnation, storedSnapshot, resumeHandle sql.NullString
		var fence sql.NullInt64
		var executionFingerprint string
		if readErr := tx.QueryRowContext(ctx, `
			SELECT selected_waiter_id,authorization_grant_id,
			       authorization_incarnation_id,authorization_revocation_fence,
			       execution_identity_fingerprint,execution_snapshot_json,
			       provider_resume_handle
			FROM rendition_jobs WHERE job_id=$1`, claim.JobID).Scan(
			&selected, &grant, &incarnation, &fence, &executionFingerprint,
			&storedSnapshot, &resumeHandle); readErr != nil {
			return fmt.Errorf("reading rendition provider authority: %w", readErr)
		}
		if len(snapshotJSON) != 0 {
			if snapshotFingerprint != executionFingerprint {
				return errors.New("rendition execution snapshot does not match shared build identity")
			}
			if storedSnapshot.Valid && storedSnapshot.String != string(snapshotJSON) {
				return errors.New("rendition execution snapshot changed after provider start")
			}
		} else if !storedSnapshot.Valid || !resumeHandle.Valid {
			return errors.New("rendition provider start requires sealed execution authority")
		}
		if selected.Valid && selected.String != waiterID {
			return errors.New("rendition provider resume is bound to a different waiter authority")
		}
		if err == nil && grant.Valid {
			request.PriorAuthorization = &ProviderOperationAuthorization{
				GrantID: grant.String, ProcessingIncarnationID: incarnation.String,
				RevocationFence: fence.Int64,
			}
		}
		if err == nil {
			authorization, err = AuthorizeProviderOperationTx(ctx, tx, s.Vault, request, at.UTC(), s.PostgresSchema != "")
		}
		if errors.Is(err, ErrProcessingConsentRequired) ||
			errors.Is(err, ErrProcessingConsentExpired) ||
			errors.Is(err, ErrProcessingConsentRevoked) ||
			errors.Is(err, ErrRenditionJobStaleAuthority) {
			failureCode := RenditionFailureConsent
			if errors.Is(err, ErrRenditionJobStaleAuthority) {
				failureCode = RenditionFailureStaleAuthority
			}
			if _, rejectErr := tx.ExecContext(ctx, `UPDATE rendition_job_waiters
				SET state='rejected',failure_code=$1,updated_at=$2 WHERE waiter_id=$3 AND job_id=$4 AND state='waiting'`,
				failureCode, at.UTC().Format(corestore.TimestampLayout), waiterID, claim.JobID); rejectErr != nil {
				return fmt.Errorf("rejecting stale rendition waiter: %w", rejectErr)
			}
			nextWaiterID, nextAuthorization, selectErr := selectRenditionJobWaiterTx(
				ctx, tx, s.Vault, job, at.UTC(), s.PostgresSchema != "")
			if selectErr != nil {
				if !errors.Is(selectErr, ErrProcessingConsentRequired) &&
					!errors.Is(selectErr, ErrRenditionJobStaleAuthority) {
					return selectErr
				}
				authorityErr = errors.Join(err, selectErr)
				return nil
			}
			result, requeueErr := tx.ExecContext(ctx, `UPDATE rendition_jobs SET
				state='queued',claim_owner=NULL,lease_expires_at=NULL,
				claim_epoch=claim_epoch+1,available_at=$1,selected_waiter_id=$2,
				authorization_grant_id=$3,authorization_incarnation_id=$4,
				authorization_revocation_fence=$5,failure_code=NULL,updated_at=$6
				WHERE job_id=$7 AND claim_epoch=$8`, at.UTC().Format(corestore.TimestampLayout),
				nextWaiterID, nextAuthorization.GrantID,
				nextAuthorization.ProcessingIncarnationID, nextAuthorization.RevocationFence,
				at.UTC().Format(corestore.TimestampLayout), claim.JobID, claim.Epoch)
			if requeueErr != nil {
				return fmt.Errorf("requeueing rendition job with fresh waiter authority: %w", requeueErr)
			}
			changed, requeueErr := result.RowsAffected()
			if requeueErr != nil {
				return fmt.Errorf("reading rendition job transition result: %w", requeueErr)
			}
			if changed != 1 {
				return ErrRenditionJobFenced
			}
			waiterReselected = true
			return nil
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			UPDATE rendition_jobs SET phase='provider',provider_started=1,
				provider_attempts=provider_attempts+$1,
				execution_snapshot_json=COALESCE(execution_snapshot_json,$2),
				selected_waiter_id=$3,authorization_grant_id=$4,
				authorization_incarnation_id=$5,authorization_revocation_fence=$6,updated_at=$7
			WHERE job_id=$8`, attemptIncrement, nullableBytes(snapshotJSON), waiterID, authorization.GrantID,
			authorization.ProcessingIncarnationID, authorization.RevocationFence,
			at.UTC().Format(corestore.TimestampLayout), claim.JobID)
		return err
	})
	if err != nil {
		return ProviderOperationAuthorization{}, err
	}
	if waiterReselected {
		return ProviderOperationAuthorization{}, ErrRenditionJobWaiterReselected
	}
	if authorityErr != nil {
		return ProviderOperationAuthorization{}, authorityErr
	}
	return authorization, nil
}

// BeginRenditionProviderEgress rechecks durable authority while holding a
// narrow fence that the caller must release after provider execution.
func (s *Processing) BeginRenditionProviderEgress(
	ctx context.Context, claim RenditionJobClaim, waiterID string, at time.Time,
	snapshots ...document.RenditionExecutionSnapshotV1,
) (ProviderOperationAuthorization, *ProviderEgressFence, error) {
	if err := s.ProviderEgressMu.RLock(ctx); err != nil {
		return ProviderOperationAuthorization{}, nil, err
	}
	fence := &ProviderEgressFence{release: s.ProviderEgressMu.RUnlock}
	authorization, err := s.BeginRenditionProvider(ctx, claim, waiterID, at, snapshots...)
	if err != nil {
		fence.Close()
		return ProviderOperationAuthorization{}, nil, err
	}
	return authorization, fence, nil
}

// BeginPDFPageEgress binds each page to the grant that started this scan.
// A later grant must not restart a revoked scan.
func (s *Processing) BeginPDFPageEgress(ctx context.Context, prior ProviderOperationAuthorization) (*ProviderEgressFence, error) {
	if err := s.ProviderEgressMu.RLock(ctx); err != nil {
		return nil, err
	}
	fence := &ProviderEgressFence{release: s.ProviderEgressMu.RUnlock}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		return AuthorizeStoredEgressTx(ctx, tx, s.Vault, prior, corestore.Now().UTC(), s.PostgresSchema != "")
	})
	if err != nil {
		fence.Close()
		return nil, err
	}
	return fence, nil
}

func nullableBytes(value []byte) any {
	if len(value) == 0 {
		return nil
	}
	return string(value)
}

// CheckpointRenditionProvider persists only an opaque provider-issued handle.
func (s *Processing) CheckpointRenditionProvider(
	ctx context.Context, claim RenditionJobClaim, handle string, at time.Time,
) error {
	if !validRenditionResumeHandle(handle) {
		return errors.New("rendition provider resume handle is invalid")
	}
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		job, err := RequireRenditionClaimTx(ctx, tx, claim, at)
		if err != nil {
			return err
		}
		if job.Phase != RenditionPhaseProvider {
			return errors.New("rendition provider has not started")
		}
		result, err := tx.ExecContext(ctx, `UPDATE rendition_jobs
			SET provider_resume_handle=$1,updated_at=$2 WHERE job_id=$3 AND claim_epoch=$4`,
			handle, at.UTC().Format(corestore.TimestampLayout), claim.JobID, claim.Epoch)
		if err != nil {
			return fmt.Errorf("checkpointing rendition provider: %w", err)
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("reading rendition job transition result: %w", err)
		}
		if changed != 1 {
			return ErrRenditionJobFenced
		}
		return nil
	})
}

// RequeueRenditionJob drops a forgotten task and requires fresh authorization for the next upload.
func (s *Processing) RequeueRenditionJob(ctx context.Context, claim RenditionJobClaim, at time.Time) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if _, err := RequireRenditionClaimTx(ctx, tx, claim, at); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, RequeueRenditionSQL+" WHERE job_id=$2", at.UTC().Format(corestore.TimestampLayout), claim.JobID)
		return err
	})
}

// MarkRenditionJobRetry releases a claim to be tried again, after a transient
// failure or while a saved provider task's outcome is still unknown (ambiguous).
func (s *Processing) MarkRenditionJobRetry(
	ctx context.Context, claim RenditionJobClaim, code RenditionFailureCode,
	at, availableAt time.Time,
) error {
	if code != RenditionFailureTransient && code != RenditionFailureAmbiguous {
		return errors.New("rendition retry requires the transient or ambiguous failure class")
	}
	if availableAt.Before(at) {
		return errors.New("rendition retry availability precedes failure")
	}
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if _, err := RequireRenditionClaimTx(ctx, tx, claim, at); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE rendition_jobs SET
			state='retry_wait',claim_owner=NULL,lease_expires_at=NULL,available_at=$1,
			phase=CASE
				WHEN phase='provider' AND provider_resume_handle IS NULL THEN 'queued'
				ELSE phase
			END,
			provider_started=CASE
				WHEN phase IN ('build_staged','generation_staged') OR
					(phase='provider' AND provider_resume_handle IS NOT NULL)
					THEN provider_started
				ELSE 0
			END,
			execution_snapshot_json=CASE
				WHEN phase='provider' AND provider_resume_handle IS NULL THEN NULL
				ELSE execution_snapshot_json
			END,
			selected_waiter_id=CASE
				WHEN phase='provider' AND provider_resume_handle IS NULL THEN NULL
				ELSE selected_waiter_id
			END,
			authorization_grant_id=CASE
				WHEN phase='provider' AND provider_resume_handle IS NULL THEN NULL
				ELSE authorization_grant_id
			END,
			authorization_incarnation_id=CASE
				WHEN phase='provider' AND provider_resume_handle IS NULL THEN NULL
				ELSE authorization_incarnation_id
			END,
			authorization_revocation_fence=CASE
				WHEN phase='provider' AND provider_resume_handle IS NULL THEN NULL
				ELSE authorization_revocation_fence
			END,
			failure_code=$2,updated_at=$3 WHERE job_id=$4 AND claim_epoch=$5`,
			availableAt.UTC().Format(corestore.TimestampLayout), code, at.UTC().Format(corestore.TimestampLayout),
			claim.JobID, claim.Epoch)
		if err != nil {
			return fmt.Errorf("recording rendition retry: %w", err)
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("reading rendition job transition result: %w", err)
		}
		if changed != 1 {
			return ErrRenditionJobFenced
		}
		return nil
	})
}

func ValidateCapturedArtifactPolicyForProfile(
	policy NormalizedCapturedArtifactPolicyV1, profile document.ProcessingProfileV1,
) error {
	sanitizedMarkdownCount := 0
	if profile.RetentionDisclosure.RetainSanitizedMarkdown {
		sanitizedMarkdownCount = 1
	}
	deterministicCounts := []struct {
		role  string
		count int
	}{
		{role: CatalogArtifactNormalizedEvidence, count: 1},
		{role: CatalogArtifactSanitizedMarkdown, count: sanitizedMarkdownCount},
	}
	for _, deterministic := range deterministicCounts {
		cardinality := policy.cardinalities[deterministic.role]
		if deterministic.count < cardinality.MinCount || deterministic.count > cardinality.MaxCount {
			return fmt.Errorf(
				"role %q deterministically produces %d artifacts outside [%d,%d]",
				deterministic.role, deterministic.count, cardinality.MinCount, cardinality.MaxCount)
		}
	}
	requested := make(map[string]bool, len(profile.Rendition.RequestedArtifacts))
	for _, role := range profile.Rendition.RequestedArtifacts {
		requested[string(role)] = true
	}
	for role, cardinality := range policy.cardinalities {
		if role == CatalogArtifactNormalizedEvidence ||
			role == CatalogArtifactSanitizedMarkdown {
			continue
		}
		if cardinality.MaxCount > 0 && !renditionProfileRetainsArtifact(profile, role, requested) {
			return fmt.Errorf("role %q is captured but not retained by the processing profile", role)
		}
	}
	for role := range requested {
		if renditionProfileRetainsArtifact(profile, role, requested) &&
			policy.cardinalities[role].MaxCount == 0 {
			return fmt.Errorf("retained role %q is absent from the captured artifact policy", role)
		}
	}
	return nil
}

func renditionProfileRetainsArtifact(
	profile document.ProcessingProfileV1, role string, requested map[string]bool,
) bool {
	if !requested[role] {
		return false
	}
	if role == string(document.EvidenceArtifactMarkdown) {
		return profile.RetentionDisclosure.RetainProviderMarkdown
	}
	return profile.RetentionDisclosure.RetainTypedArtifacts
}

// MarkRenditionJobOperatorRequired quarantines an ambiguous provider outcome.
// No unbounded error text is persisted.
func (s *Processing) MarkRenditionJobOperatorRequired(
	ctx context.Context, claim RenditionJobClaim, at time.Time,
) error {
	return s.finishRenditionJobClaim(
		ctx, claim, at, RenditionJobOperatorRequired, RenditionFailureAmbiguous)
}

// MarkRenditionJobFailed records a bounded terminal authority classification.
func (s *Processing) MarkRenditionJobFailed(
	ctx context.Context, claim RenditionJobClaim, code RenditionFailureCode, at time.Time,
) error {
	switch code {
	case RenditionFailureTerminal, RenditionFailureConsent, RenditionFailureStaleAuthority,
		RenditionFailurePDFPasswordRequired, RenditionFailureProviderTaskFailed, RenditionFailureProviderAuthentication,
		RenditionFailureUnsupportedInput, RenditionFailureProviderRejected:
	default:
		return errors.New("rendition job failure class is not terminal")
	}
	return s.finishRenditionJobClaim(ctx, claim, at, RenditionJobFailed, code)
}

// MarkRenditionJobTooLong fails a job whose text exceeds the profile's
// character limit and records both sizes.
func (s *Processing) MarkRenditionJobTooLong(
	ctx context.Context, claim RenditionJobClaim, characters, limit int, at time.Time,
) error {
	if limit <= 0 || characters <= limit {
		return errors.New("invalid rendition character limit failure")
	}
	code := fmt.Sprintf("%s:%d/%d", RenditionFailureDocumentCharsExceeded, characters, limit)
	return s.finishRenditionJobClaim(ctx, claim, at, RenditionJobFailed, RenditionFailureCode(code))
}

// DecodeRenditionFailure also validates the stored value when restoring a backup.
func DecodeRenditionFailure(value RenditionFailureCode) (RenditionFailureCode, int, int, bool) {
	code, sizes, sized := strings.Cut(string(value), ":")
	if !sized {
		return value, 0, 0, validRenditionFailureCode(value)
	}
	if RenditionFailureCode(code) != RenditionFailureDocumentCharsExceeded {
		return "", 0, 0, false
	}
	length, maximum, _ := strings.Cut(sizes, "/")
	characters, err := strconv.Atoi(length)
	limit, limitErr := strconv.Atoi(maximum)
	if err != nil || limitErr != nil || limit <= 0 || characters <= limit {
		return "", 0, 0, false
	}
	return RenditionFailureDocumentCharsExceeded, characters, limit, true
}

func (s *Processing) finishRenditionJobClaim(
	ctx context.Context, claim RenditionJobClaim, at time.Time,
	state RenditionJobState, code RenditionFailureCode,
) error {
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		job, err := RequireRenditionClaimTx(ctx, tx, claim, at)
		if err != nil {
			return err
		}
		var hasWaiting bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM rendition_job_waiters WHERE job_id=$1 AND state='waiting'
		)`, claim.JobID).Scan(&hasWaiting); err != nil {
			return fmt.Errorf("checking rendition job consumers: %w", err)
		}
		reopenableStaged := state == RenditionJobFailed &&
			(code == RenditionFailureConsent || code == RenditionFailureStaleAuthority) &&
			(job.Phase == RenditionPhaseBuildStaged || job.Phase == RenditionPhaseGenerationStaged)
		// A description answer discarded at publication asks again, because
		// nothing was staged and the provider holds no resumable work.
		var discardedPhoto bool
		if state == RenditionJobFailed && (code == RenditionFailureConsent || code == RenditionFailureStaleAuthority) {
			if err := tx.QueryRowContext(ctx, `SELECT provider_resume_handle IS NULL AND
				`+corestore.MetadataJSONDialect{Postgres: s.PostgresSchema != ""}.Text("execution_identity_json", "upload.input_kind")+`=$1 FROM rendition_jobs WHERE job_id=$2`,
				document.RenditionInputDerivedUpload, claim.JobID).Scan(&discardedPhoto); err != nil {
				return fmt.Errorf("checking discarded photo description: %w", err)
			}
		}
		result, err := tx.ExecContext(ctx, `UPDATE rendition_jobs SET state=$1,
			claim_owner=NULL,lease_expires_at=NULL,failure_code=$2,updated_at=$3
			WHERE job_id=$4 AND claim_epoch=$5`, state, code,
			at.UTC().Format(corestore.TimestampLayout), claim.JobID, claim.Epoch)
		if err != nil {
			return fmt.Errorf("finishing rendition job: %w", err)
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("reading rendition job transition result: %w", err)
		}
		if changed != 1 {
			return ErrRenditionJobFenced
		}
		if reopenableStaged && hasWaiting && !discardedPhoto {
			return nil
		}
		if reopenableStaged || discardedPhoto {
			if _, err := tx.ExecContext(ctx, `UPDATE rendition_jobs SET
				phase='queued',provider_started=0,provider_resume_handle=NULL,
				execution_snapshot_json=NULL,selected_waiter_id=NULL,
				authorization_grant_id=NULL,authorization_incarnation_id=NULL,
				authorization_revocation_fence=NULL,lexical_generation_id=NULL,
				updated_at=$1 WHERE job_id=$2 AND claim_epoch=$3`,
				at.UTC().Format(corestore.TimestampLayout), claim.JobID, claim.Epoch); err != nil {
				return fmt.Errorf("resetting orphaned reopenable rendition job: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE current_rendition_roots
			SET active=0,released_at=$1
			WHERE root_id IN ($2,$3) AND fencing_token=$4 AND active=1`,
			at.UTC().Format(corestore.TimestampLayout), corestore.StoredString(s.PostgresSchema != "", RenditionJobRootID("build", claim.JobID)),
			corestore.StoredString(s.PostgresSchema != "", RenditionJobRootID("generation", claim.JobID)), claim.Epoch); err != nil {
			return fmt.Errorf("releasing terminal rendition job roots: %w", err)
		}
		return nil
	})
}

// RenditionJobPublication contains aggregate activation evidence only.
type RenditionJobPublication struct {
	JobID                string
	LexicalGenerationID  string
	PublishedWaiterCount int
	RejectedWaiterCount  int
}

// StageRenditionJobBuild atomically stages the immutable build, installs its
// epoch-fenced worker root, and advances the durable resume phase.
func (s *Processing) StageRenditionJobBuild(
	ctx context.Context, claim RenditionJobClaim, record RenditionBuildRecord, at time.Time,
) error {
	normalized, err := NormalizeRenditionBuildRecord(record)
	if err != nil {
		return fmt.Errorf("staging rendition job build: %w", err)
	}
	if normalized.VaultID != s.Vault || normalized.ID != claim.JobID {
		return errors.New("staging rendition job build: build does not match claimed job identity")
	}
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		job, err := RequireRenditionClaimTx(ctx, tx, claim, at)
		if err != nil {
			return err
		}
		if job.Phase != RenditionPhaseProvider && job.Phase != RenditionPhaseBuildStaged {
			return errors.New("rendition job is not at the build staging phase")
		}
		if normalized.SourceSHA256 != job.SourceSHA256 ||
			normalized.RenditionRequestFingerprint != job.RenditionRequestFingerprint ||
			normalized.EvidenceLexicalFingerprint != job.EvidenceLexicalFingerprint ||
			normalized.CapturedArtifactPolicyFingerprint != job.CapturedArtifactPolicyFingerprint {
			return errors.New("rendition job build identity drifted")
		}
		if err := StageRenditionBuildTx(ctx, tx, normalized, s.PostgresSchema != ""); err != nil {
			return err
		}
		root := CurrentRenditionRoot{
			ID: RenditionJobRootID("build", claim.JobID), Kind: RenditionRootJob,
			TargetKind: RenditionRootBuild, TargetID: normalized.ID,
			FencingToken: claim.Epoch, RecordedAt: at.UTC().Format(corestore.TimestampLayout),
		}
		if err := putRenditionJobRootTx(ctx, tx, root, s.PostgresSchema != ""); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE rendition_jobs
			SET phase='build_staged',updated_at=$1 WHERE job_id=$2 AND claim_epoch=$3`,
			at.UTC().Format(corestore.TimestampLayout), claim.JobID, claim.Epoch)
		return err
	})
}

func RootRenditionJobGenerationTx(
	ctx context.Context, tx *sql.Tx, job RenditionJob, claim RenditionJobClaim, generation LexicalGeneration, at time.Time, postgres bool,
) error {
	root := CurrentRenditionRoot{
		ID: RenditionJobRootID("generation", claim.JobID), Kind: RenditionRootJob,
		TargetKind: RenditionRootLexicalGeneration, TargetID: generation.ID,
		FencingToken: claim.Epoch, RecordedAt: at.UTC().Format(corestore.TimestampLayout),
	}
	if job.Phase == RenditionPhaseGenerationStaged {
		result, err := tx.ExecContext(ctx, `UPDATE current_rendition_roots SET
			target_id=$1,recorded_at=$2
			WHERE root_id=$3 AND root_kind='job' AND target_kind='lexical_generation'
			  AND fencing_token=$4 AND active=1`, generation.ID, root.RecordedAt,
			corestore.StoredString(postgres, root.ID), claim.Epoch)
		if err != nil {
			return fmt.Errorf("refreshing rendition job generation root: %w", err)
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("reading rendition job transition result: %w", err)
		}
		if changed != 1 {
			return ErrRenditionJobFenced
		}
	} else if err := putRenditionJobRootTx(ctx, tx, root, postgres); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE rendition_jobs SET
		phase='generation_staged',lexical_generation_id=$1,updated_at=$2
		WHERE job_id=$3 AND claim_epoch=$4`, generation.ID,
		at.UTC().Format(corestore.TimestampLayout), claim.JobID, claim.Epoch)
	return err
}

type RenditionJobWaiterAuthority struct {
	Waiter  RenditionJobWaiter
	Profile ProcessingProfileRecord
}

// AuthorizeStoredEgressTx rechecks the grant that authorized provider egress,
// read from the grant itself so no waiter's state can hide its expiry.
func AuthorizeStoredEgressTx(
	ctx context.Context, tx *sql.Tx, vaultID string, prior ProviderOperationAuthorization, at time.Time, postgres bool,
) error {
	var request ProviderOperationAuthorizationRequest
	var inputJSON, retainedJSON string
	err := tx.QueryRowContext(ctx, `SELECT principal,scope,profile_fingerprint,disclosure_fingerprint,
		input_classes_json,retained_classes_json FROM processing_consent_grants
		WHERE grant_id=$1 AND vault_uid=$2`, prior.GrantID, vaultID).Scan(
		&request.Principal, &request.Scope, &request.ProfileFingerprint,
		&request.DisclosureFingerprint, &inputJSON, &retainedJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrProcessingConsentRequired
	}
	if err != nil {
		return fmt.Errorf("reading provider egress grant: %w", err)
	}
	if err := json.Unmarshal([]byte(inputJSON), &request.InputClasses); err != nil {
		return fmt.Errorf("reading provider egress input classes: %w", err)
	}
	if err := json.Unmarshal([]byte(retainedJSON), &request.RetainedArtifactClasses); err != nil {
		return fmt.Errorf("reading provider egress retained classes: %w", err)
	}
	request.PriorAuthorization = &prior
	_, err = AuthorizeProviderOperationTx(ctx, tx, vaultID, request, at, postgres)
	return err
}

func MediaInputBindingVisibleForSourceTx(
	ctx context.Context, tx *sql.Tx, principal, inputID, sourceSHA256 string, postgres bool,
) (bool, error) {
	var found int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM media_input_artifacts i
		JOIN media_occurrences o ON o.occurrence_id=i.occurrence_id
		JOIN media_source_versions v ON v.source_version_id=i.source_version_id
		JOIN content_versions c ON c.version_id=v.content_version_id
		WHERE i.input_id=$1 AND o.caller_principal=$2 AND o.visible=1
			AND c.blob_hash=$3 AND o.source_version_id=i.source_version_id`,
		corestore.StoredString(postgres, inputID), corestore.StoredString(postgres, principal), sourceSHA256).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return found == 1, err
}

func RenditionWaitingIDsTx(ctx context.Context, tx *sql.Tx, jobID string) (_ []string, retErr error) {
	rows, err := tx.QueryContext(ctx, `SELECT waiter_id FROM rendition_job_waiters
		WHERE job_id=$1 AND state='waiting' ORDER BY waiter_id`, jobID)
	if err != nil {
		return nil, fmt.Errorf("reading rendition waiters: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("reading rendition waiter: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading rendition waiters: %w", err)
	}
	return ids, nil
}

func RenditionJobRootID(kind, jobID string) string {
	return "rendition_job_" + kind + "_" + jobID
}

func refreshRenditionJobRootsTx(
	ctx context.Context, tx *sql.Tx, jobID string, phase RenditionJobPhase,
	generationID sql.NullString, epoch int64, at string, postgres bool,
) error {
	if phase != RenditionPhaseBuildStaged && phase != RenditionPhaseGenerationStaged {
		return nil
	}
	if err := PutCurrentRenditionRootTx(ctx, tx, CurrentRenditionRoot{
		ID: RenditionJobRootID("build", jobID), Kind: RenditionRootJob,
		TargetKind: RenditionRootBuild, TargetID: jobID,
		FencingToken: epoch, RecordedAt: at,
	}, postgres); err != nil {
		return fmt.Errorf("refreshing rendition build root: %w", err)
	}
	if phase != RenditionPhaseGenerationStaged {
		return nil
	}
	if !generationID.Valid {
		return errors.New("refreshing rendition generation root: generation identity is missing")
	}
	if err := PutCurrentRenditionRootTx(ctx, tx, CurrentRenditionRoot{
		ID: RenditionJobRootID("generation", jobID), Kind: RenditionRootJob,
		TargetKind: RenditionRootLexicalGeneration, TargetID: generationID.String,
		FencingToken: epoch, RecordedAt: at,
	}, postgres); err != nil {
		return fmt.Errorf("refreshing rendition generation root: %w", err)
	}
	return nil
}

// putRenditionJobRootTx makes a completed staging transaction safely
// replayable under the same claim. recorded_at is observation metadata, not a
// different authority; token, target, kind, and active state remain exact.
func putRenditionJobRootTx(
	ctx context.Context, tx *sql.Tx, root CurrentRenditionRoot, postgres bool,
) error {
	var kind CurrentRenditionRootKind
	var targetKind CurrentRenditionTargetKind
	var targetID string
	var token int64
	var active bool
	err := tx.QueryRowContext(ctx, `SELECT root_kind,target_kind,target_id,fencing_token,active
		FROM current_rendition_roots WHERE root_id=$1`, corestore.StoredString(postgres, root.ID)).Scan(
		&kind, &targetKind, &targetID, &token, &active)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("reading rendition job root %s: %w", root.ID, err)
	}
	if err == nil && token == root.FencingToken && active && kind == root.Kind &&
		targetKind == root.TargetKind && targetID == root.TargetID {
		return nil
	}
	return PutCurrentRenditionRootTx(ctx, tx, root, postgres)
}

func LoadRenditionJobTx(ctx context.Context, query corestore.RowQuerier, id string) (RenditionJob, error) {
	var job RenditionJob
	var failure sql.NullString
	err := query.QueryRowContext(ctx, `
		SELECT j.job_id,j.source_sha256,j.rendition_request_fingerprint,
		       j.evidence_lexical_fingerprint,j.captured_artifact_policy_fingerprint,
		       j.execution_identity_fingerprint,j.state,j.phase,j.claim_epoch,
		       j.provider_attempts,j.failure_code,
		       (SELECT COUNT(*) FROM rendition_job_waiters w WHERE w.job_id=j.job_id),
		       (SELECT COUNT(*) FROM rendition_job_waiters w
		        WHERE w.job_id=j.job_id AND w.state='published')
		FROM rendition_jobs j WHERE j.job_id=$1`, id).Scan(
		&job.ID, &job.SourceSHA256, &job.RenditionRequestFingerprint,
		&job.EvidenceLexicalFingerprint, &job.CapturedArtifactPolicyFingerprint,
		&job.ExecutionIdentityFingerprint, &job.State, &job.Phase, &job.ClaimEpoch,
		&job.ProviderAttempts, &failure,
		&job.WaiterCount, &job.PublishedWaiterCount)
	if errors.Is(err, sql.ErrNoRows) {
		return RenditionJob{}, corestore.ErrNotFound
	}
	if err != nil {
		return RenditionJob{}, fmt.Errorf("reading rendition job: %w", err)
	}
	if !validRenditionJobState(job.State) || !validRenditionJobPhase(job.Phase) {
		return RenditionJob{}, errors.New("rendition job has invalid durable status")
	}
	if failure.Valid {
		var valid bool
		job.FailureCode, job.FailureCharacters, job.FailureCharacterLimit, valid = DecodeRenditionFailure(RenditionFailureCode(failure.String))
		if !valid {
			return RenditionJob{}, errors.New("rendition job has invalid durable status")
		}
	}
	return job, nil
}

func LoadRenditionJobWaiterTx(
	ctx context.Context, query corestore.RowQuerier, id string,
) (RenditionJobWaiter, error) {
	var waiter RenditionJobWaiter
	var failure sql.NullString
	err := query.QueryRowContext(ctx, `
		SELECT waiter_id,job_id,content_version_id,profile_fingerprint,attachment_id,state,failure_code,
		       authorization_grant_id,authorization_incarnation_id,authorization_revocation_fence
		FROM rendition_job_waiters WHERE waiter_id=$1`, id).Scan(
		&waiter.ID, &waiter.JobID, &waiter.ContentVersionID,
		&waiter.ProfileFingerprint, &waiter.AttachmentID, &waiter.State, &failure,
		&waiter.AuthorizationGrantID,
		&waiter.AuthorizationIncarnationID, &waiter.AuthorizationRevocationFence)
	if errors.Is(err, sql.ErrNoRows) {
		return RenditionJobWaiter{}, corestore.ErrNotFound
	}
	if err != nil {
		return RenditionJobWaiter{}, fmt.Errorf("reading rendition job waiter: %w", err)
	}
	if !validRenditionWaiterState(waiter.State) {
		return RenditionJobWaiter{}, errors.New("rendition job waiter has invalid durable state")
	}
	waiter.FailureCode = RenditionFailureCode(failure.String)
	return waiter, nil
}

func RequireRenditionClaimTx(
	ctx context.Context, tx *sql.Tx, claim RenditionJobClaim, at time.Time,
) (RenditionJob, error) {
	if claim.JobID == "" || claim.Owner == "" || claim.Epoch <= 0 {
		return RenditionJob{}, ErrRenditionJobFenced
	}
	var owner, leaseRaw sql.NullString
	var state RenditionJobState
	var epoch int64
	err := tx.QueryRowContext(ctx, `
		SELECT state,claim_owner,claim_epoch,lease_expires_at
		FROM rendition_jobs WHERE job_id=$1`, claim.JobID).Scan(&state, &owner, &epoch, &leaseRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return RenditionJob{}, ErrRenditionJobFenced
	}
	if err != nil {
		return RenditionJob{}, fmt.Errorf("reading rendition job claim: %w", err)
	}
	// An unclaimed job has no owner or lease; that is a lost claim, not a
	// storage failure.
	if !owner.Valid || !leaseRaw.Valid {
		return RenditionJob{}, ErrRenditionJobFenced
	}
	leaseExpiry, err := time.Parse(corestore.TimestampLayout, leaseRaw.String)
	if err != nil || state != RenditionJobRunning || owner.String != claim.Owner ||
		epoch != claim.Epoch || !leaseExpiry.After(at.UTC()) {
		return RenditionJob{}, ErrRenditionJobFenced
	}
	job, err := LoadRenditionJobTx(ctx, tx, claim.JobID)
	if err != nil {
		return RenditionJob{}, err
	}
	return job, nil
}

func RenditionWaiterAuthorizationTx(
	ctx context.Context, tx *sql.Tx, job RenditionJob, waiterID string,
) (ProviderOperationAuthorizationRequest, error) {
	var request ProviderOperationAuthorizationRequest
	var inputJSON, retainedJSON, sourceSHA256, renditionFingerprint, evidenceFingerprint string
	var policyJSON, executionJSON, profileJSON, filename, grantID, incarnationID, versionID string
	var revocationFence int64
	var currentSource, liveSource bool
	err := tx.QueryRowContext(ctx, `
		SELECT w.principal,w.scope,w.profile_fingerprint,w.disclosure_fingerprint,
		       w.input_classes_json,w.retained_classes_json,
		       w.authorization_grant_id,w.authorization_incarnation_id,
		       w.authorization_revocation_fence,v.blob_hash,
		       p.rendition_request_fingerprint,p.evidence_lexical_fingerprint,
		       j.captured_artifact_policy_json,j.execution_identity_json,p.canonical_profile,n.name,
		       n.current_version_id=v.version_id,n.trashed_at IS NULL,v.version_id
		FROM rendition_job_waiters w
		JOIN rendition_jobs j ON j.job_id=w.job_id
		JOIN content_versions v ON v.version_id=w.content_version_id
		JOIN nodes n ON n.id=v.node_id
		JOIN processing_profiles p ON p.profile_fingerprint=w.profile_fingerprint
		WHERE w.waiter_id=$1 AND w.job_id=$2 AND w.state='waiting'`,
		waiterID, job.ID).Scan(&request.Principal, &request.Scope,
		&request.ProfileFingerprint, &request.DisclosureFingerprint,
		&inputJSON, &retainedJSON, &grantID, &incarnationID, &revocationFence,
		&sourceSHA256, &renditionFingerprint, &evidenceFingerprint,
		&policyJSON, &executionJSON, &profileJSON, &filename, &currentSource, &liveSource, &versionID)
	if errors.Is(err, sql.ErrNoRows) {
		return ProviderOperationAuthorizationRequest{}, corestore.ErrNotFound
	}
	if err != nil {
		return ProviderOperationAuthorizationRequest{}, fmt.Errorf("reading rendition waiter authority: %w", err)
	}
	execution, err := document.ParseRenditionExecutionIdentityV1([]byte(executionJSON))
	if err != nil {
		return ProviderOperationAuthorizationRequest{}, fmt.Errorf("reading rendition execution authority: %w", err)
	}
	pdf, err := EmailPDFBinding(ProcessingProfileRecord{CanonicalProfile: []byte(profileJSON)})
	if err != nil {
		return ProviderOperationAuthorizationRequest{}, fmt.Errorf("reading rendition profile authority: %w", err)
	}
	if !liveSource || !currentSource && pdf == nil ||
		execution.Authorization.DiscloseFilename && execution.Upload.Filename != filename ||
		sourceSHA256 != job.SourceSHA256 || renditionFingerprint != job.RenditionRequestFingerprint ||
		evidenceFingerprint != job.EvidenceLexicalFingerprint {
		return ProviderOperationAuthorizationRequest{}, fmt.Errorf(
			"rendition job source or profile authority drifted: %w",
			ErrRenditionJobStaleAuthority)
	}
	if err := json.Unmarshal([]byte(inputJSON), &request.InputClasses); err != nil {
		return ProviderOperationAuthorizationRequest{}, fmt.Errorf("reading rendition waiter input classes: %w", err)
	}
	if err := ValidateRenditionWaiterInputClasses(request.InputClasses, execution.Upload.InputKind); err != nil {
		return ProviderOperationAuthorizationRequest{}, fmt.Errorf("%w: %w", err, ErrRenditionJobStaleAuthority)
	}
	if err := json.Unmarshal([]byte(retainedJSON), &request.RetainedArtifactClasses); err != nil {
		return ProviderOperationAuthorizationRequest{}, fmt.Errorf("reading rendition waiter retained classes: %w", err)
	}
	request.PriorAuthorization = &ProviderOperationAuthorization{
		GrantID: grantID, ProcessingIncarnationID: incarnationID,
		RevocationFence: revocationFence,
	}
	policy, err := NormalizeCapturedArtifactPolicyV1(jsontext.Value(policyJSON))
	if err != nil {
		return ProviderOperationAuthorizationRequest{}, fmt.Errorf(
			"reading rendition job captured artifact policy: %w", err)
	}
	if !slices.Equal(request.RetainedArtifactClasses, policy.RetainedRoles()) {
		return ProviderOperationAuthorizationRequest{}, fmt.Errorf(
			"rendition waiter retained artifact classes do not match captured policy: %w",
			ErrRenditionJobStaleAuthority)
	}
	if execution.Upload.InputKind == document.RenditionInputDerivedUpload {
		if err := PhotoDescriptionInputTx(ctx, tx, execution, versionID, job.SourceSHA256); err != nil {
			return ProviderOperationAuthorizationRequest{}, err
		}
	}
	return request, nil
}

func RenditionSharedBuildID(
	vaultID, source, rendition, evidence, capturedPolicy, execution string,
) string {
	digest := sha256.Sum256([]byte("docbank:rendition-build:v4\x00" + vaultID + "\x00" +
		source + "\x00" + rendition + "\x00" + evidence + "\x00" + capturedPolicy + "\x00" + execution))
	return hex.EncodeToString(digest[:])
}

func RenditionScopedID(kind string, parts ...string) string {
	digest := sha256.New()
	_, _ = digest.Write([]byte("docbank:rendition-" + kind + ":v1"))
	for _, part := range parts {
		_, _ = digest.Write([]byte{0})
		_, _ = digest.Write([]byte(part))
	}
	return hex.EncodeToString(digest.Sum(nil))
}

func validRenditionWorkerOwner(value string) bool {
	return utf8.ValidString(value) && len(value) >= 1 && len(value) <= 128 &&
		strings.TrimSpace(value) == value
}

func validRenditionJobState(value RenditionJobState) bool {
	switch value {
	case RenditionJobQueued, RenditionJobRunning, RenditionJobRetryWait,
		RenditionJobOperatorRequired, RenditionJobFailed, RenditionJobCompleted:
		return true
	default:
		return false
	}
}

func validRenditionJobStatePhase(state RenditionJobState, phase RenditionJobPhase) bool {
	switch phase {
	case RenditionPhaseQueued:
		return state == RenditionJobQueued || state == RenditionJobRunning ||
			state == RenditionJobRetryWait || state == RenditionJobFailed
	case RenditionPhaseProvider:
		return state == RenditionJobQueued || state == RenditionJobRunning ||
			state == RenditionJobRetryWait || state == RenditionJobOperatorRequired ||
			state == RenditionJobFailed
	case RenditionPhaseBuildStaged, RenditionPhaseGenerationStaged:
		return state == RenditionJobQueued || state == RenditionJobRunning ||
			state == RenditionJobRetryWait || state == RenditionJobFailed
	case RenditionPhasePublished:
		return state == RenditionJobCompleted
	default:
		return false
	}
}

func renditionJobProviderBoundaryAmbiguous(
	phase RenditionJobPhase, providerStarted, hasResumeHandle bool,
) bool {
	return providerStarted && !hasResumeHandle &&
		phase != RenditionPhaseBuildStaged &&
		phase != RenditionPhaseGenerationStaged
}

// ValidateRenditionWaiterInputClasses requires the one input class a job uploads.
func ValidateRenditionWaiterInputClasses(inputs []string, kind document.RenditionInputKind) error {
	if len(inputs) != 1 || inputs[0] != string(kind) {
		return errors.New("rendition waiter input classes do not match original source egress")
	}
	return nil
}

func validRenditionJobPhase(value RenditionJobPhase) bool {
	switch value {
	case RenditionPhaseQueued, RenditionPhaseProvider, RenditionPhaseBuildStaged,
		RenditionPhaseGenerationStaged, RenditionPhasePublished:
		return true
	default:
		return false
	}
}

func validRenditionFailureCode(value RenditionFailureCode) bool {
	switch value {
	case RenditionFailureTransient, RenditionFailureTerminal, RenditionFailureAmbiguous,
		RenditionFailureConsent, RenditionFailureStaleAuthority, RenditionFailurePDFPasswordRequired, RenditionFailureProviderTaskFailed,
		RenditionFailureProviderAuthentication, RenditionFailureUnsupportedInput, RenditionFailureProviderRejected:
		return true
	default:
		return false
	}
}

func validRenditionWaiterState(value string) bool {
	return value == "waiting" || value == "published" || value == "rejected"
}

func validRenditionResumeHandle(value string) bool {
	if len(value) < 1 || len(value) > 512 {
		return false
	}
	for _, current := range value {
		if current > 127 || ((current < 'a' || current > 'z') &&
			(current < 'A' || current > 'Z') && (current < '0' || current > '9') && !strings.ContainsRune("-._~", current)) {
			return false
		}
	}
	return true
}
