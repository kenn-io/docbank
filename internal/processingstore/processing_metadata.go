package processingstore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/vaultrecord"
	"go.kenn.io/kit/packstore"
)

const MetadataProcessingProfileType = "processing_profile"

const MetadataRenditionBuildType = "rendition_build"

const MetadataRenditionArtifactType = "rendition_artifact"

const MetadataRenditionUnitType = "rendition_unit"

const MetadataRenditionSegmentType = "rendition_lexical_segment"

const MetadataRenditionAttachType = "rendition_attachment"

const MetadataRenditionHeadType = "rendition_head"

const MetadataLexicalGenerationType = "rendition_lexical_generation"

const MetadataCurrentRenditionRootType = "current_rendition_root"

const metadataDerivativePurgeSuppressionType = "derivative_purge_suppression"

const MetadataProcessingIncarnationType = "processing_incarnation"

const MetadataProcessingConsentGrantType = "processing_consent_grant"

const metadataProcessingConsentRevokeType = "processing_consent_revocation"

const MetadataRenditionJobType = "rendition_job"

const MetadataRenditionJobWaiterType = "rendition_job_waiter"

type MetadataProcessingProfile struct {
	Type                           string         `json:"type"`
	Fingerprint                    string         `json:"profile_fingerprint" db:"profile_fingerprint"`
	CanonicalProfile               jsontext.Value `json:"canonical_profile" db:"canonical_profile,json"`
	RenditionRequestFingerprint    string         `json:"rendition_request_fingerprint" db:"rendition_request_fingerprint"`
	EvidenceLexicalFingerprint     string         `json:"evidence_lexical_fingerprint" db:"evidence_lexical_fingerprint"`
	RetentionDisclosureFingerprint string         `json:"retention_disclosure_fingerprint" db:"retention_disclosure_fingerprint"`
	AttachmentPolicyFingerprint    string         `json:"attachment_policy_fingerprint" db:"attachment_policy_fingerprint"`
	ConsentFingerprint             string         `json:"consent_fingerprint" db:"consent_fingerprint"`
	RenditionDisclosureFingerprint string         `json:"rendition_disclosure_fingerprint" db:"rendition_disclosure_fingerprint"`
	TrustBoundary                  string         `json:"trust_boundary" db:"trust_boundary,bytes"`
}

type MetadataRenditionBuild struct {
	Type                              string                        `json:"type"`
	ID                                string                        `json:"build_id" db:"build_id"`
	VaultID                           string                        `json:"vault_id" db:"vault_uid"`
	SourceSHA256                      string                        `json:"source_sha256" db:"source_sha256"`
	RenditionRequestFingerprint       string                        `json:"rendition_request_fingerprint" db:"rendition_request_fingerprint"`
	EvidenceLexicalFingerprint        string                        `json:"evidence_lexical_fingerprint" db:"evidence_lexical_fingerprint"`
	CapturedArtifactPolicyFingerprint string                        `json:"captured_artifact_policy_fingerprint" db:"captured_artifact_policy_fingerprint"`
	CapturedArtifactPolicy            jsontext.Value                `json:"captured_artifact_policy" db:"captured_artifact_policy_json,json"`
	AuthorizationChecksum             string                        `json:"authorization_checksum" db:"authorization_checksum"`
	ProviderOperationID               string                        `json:"provider_operation_id" db:"provider_operation_id,bytes"`
	ProviderReceipt                   jsontext.Value                `json:"provider_receipt" db:"provider_receipt_json,json"`
	EvidenceChecksum                  string                        `json:"evidence_checksum" db:"evidence_checksum"`
	RenditionChecksum                 string                        `json:"rendition_checksum" db:"rendition_checksum"`
	MarkdownChecksum                  string                        `json:"markdown_checksum" db:"markdown_checksum"`
	Completeness                      document.EvidenceCompleteness `json:"completeness" db:"completeness"`
	PartialSuccess                    bool                          `json:"partial_success" db:"partial_success"`
	Truncated                         bool                          `json:"truncated" db:"truncated"`
	Warnings                          []string                      `json:"warnings" db:"warnings_json,json"`
	CompletedAt                       string                        `json:"completed_at" db:"completed_at"`
	DeclaredArtifactCount             int                           `json:"declared_artifact_count" db:"declared_artifact_count"`
	UnitCount                         int                           `json:"unit_count" db:"unit_count"`
	LexicalSegmentCount               int                           `json:"lexical_segment_count" db:"lexical_segment_count"`
}

type MetadataRenditionArtifact struct {
	Type       string                 `json:"type"`
	BuildID    string                 `json:"build_id" db:"build_id"`
	ArtifactID string                 `json:"artifact_id" db:"artifact_id,bytes"`
	Role       string                 `json:"role" db:"role"`
	BlobHash   string                 `json:"blob_hash" db:"blob_hash"`
	Size       int64                  `json:"size" db:"size"`
	Checksum   string                 `json:"checksum" db:"checksum"`
	State      RenditionArtifactState `json:"state"`
}

type MetadataRenditionUnit struct {
	Type           string                     `json:"type"`
	BuildID        string                     `json:"build_id" db:"build_id"`
	UnitID         string                     `json:"unit_id" db:"unit_id,bytes"`
	EvidenceUnitID string                     `json:"evidence_unit_id" db:"evidence_unit_id,bytes"`
	Order          int                        `json:"order" db:"unit_order"`
	Checksum       string                     `json:"checksum" db:"checksum"`
	HeadingPath    []string                   `json:"heading_path" db:"heading_path_json,json"`
	Locator        document.EvidenceLocatorV1 `json:"locator" db:"locator_json,json"`
}

type MetadataRenditionSegment struct {
	Type      string `json:"type"`
	BuildID   string `json:"build_id" db:"build_id"`
	SegmentID string `json:"segment_id" db:"segment_id,bytes"`
	UnitID    string `json:"unit_id" db:"unit_id,bytes"`
	Order     int    `json:"order" db:"segment_order"`
	CharStart int    `json:"char_start" db:"char_start"`
	CharEnd   int    `json:"char_end" db:"char_end"`
	Checksum  string `json:"checksum" db:"checksum"`
	Text      string `json:"text" db:"text,bytes"`
}

type MetadataRenditionAttachment struct {
	Type                           string `json:"type"`
	AttachmentID                   string `json:"attachment_id" db:"attachment_id"`
	VaultID                        string `json:"vault_id" db:"vault_uid"`
	ContentVersionID               string `json:"content_version_id" db:"content_version_id"`
	BuildID                        string `json:"build_id" db:"build_id"`
	ProcessingProfileFingerprint   string `json:"processing_profile_fingerprint" db:"profile_fingerprint"`
	RetentionDisclosureFingerprint string `json:"retention_disclosure_fingerprint" db:"retention_disclosure_fingerprint"`
	AttachmentPolicyFingerprint    string `json:"attachment_policy_fingerprint" db:"attachment_policy_fingerprint"`
	ConsentFingerprint             string `json:"consent_fingerprint" db:"consent_fingerprint"`
	RenditionDisclosureFingerprint string `json:"rendition_disclosure_fingerprint" db:"rendition_disclosure_fingerprint"`
	TrustBoundary                  string `json:"trust_boundary" db:"trust_boundary,bytes"`
	AttachedAt                     string `json:"attached_at" db:"attached_at"`
}

type MetadataRenditionHead struct {
	Type                         string `json:"type"`
	ContentVersionID             string `json:"content_version_id" db:"content_version_id"`
	ProcessingProfileFingerprint string `json:"processing_profile_fingerprint" db:"profile_fingerprint"`
	AttachmentID                 string `json:"attachment_id" db:"attachment_id"`
	PublishedAt                  string `json:"published_at" db:"published_at"`
}

type MetadataLexicalGeneration struct {
	Type           string   `json:"type"`
	GenerationID   string   `json:"generation_id"`
	SegmentCount   int      `json:"segment_count"`
	ManifestDigest string   `json:"manifest_digest"`
	BuildIDs       []string `json:"build_ids"`
	BuildDigest    string   `json:"build_digest"`
	BuiltAt        string   `json:"built_at"`
	Headed         bool     `json:"headed"`
}

type MetadataCurrentRenditionRoot struct {
	Type         string                     `json:"type"`
	ID           string                     `json:"root_id" db:"root_id,bytes"`
	Kind         CurrentRenditionRootKind   `json:"root_kind" db:"root_kind"`
	TargetKind   CurrentRenditionTargetKind `json:"target_kind" db:"target_kind"`
	TargetID     string                     `json:"target_id" db:"target_id"`
	FencingToken int64                      `json:"fencing_token" db:"fencing_token"`
	RecordedAt   string                     `json:"recorded_at" db:"recorded_at"`
	Active       bool                       `json:"active" db:"active"`
	ReleasedAt   *string                    `json:"released_at" db:"released_at"`
}

type metadataDerivativePurgeSuppression struct {
	Type               string  `json:"type"`
	SourceSHA256       string  `json:"source_sha256" db:"source_sha256"`
	ProfileFingerprint string  `json:"profile_fingerprint" db:"profile_fingerprint"`
	BuildID            string  `json:"build_id" db:"build_id"`
	PurgedAt           string  `json:"purged_at" db:"purged_at"`
	Active             bool    `json:"active" db:"active"`
	SupersededAt       *string `json:"superseded_at" db:"superseded_at"`
	SupersedingBuildID *string `json:"superseding_build_id" db:"superseding_build_id"`
}

type MetadataProcessingIncarnation struct {
	Type      string `json:"type"`
	ID        string `json:"incarnation_id" db:"incarnation_id"`
	CreatedAt string `json:"created_at" db:"created_at"`
}

type MetadataProcessingConsentGrant struct {
	Type                    string   `json:"type"`
	ID                      string   `json:"grant_id" db:"grant_id"`
	ConsentSetID            string   `json:"consent_set_id" db:"consent_set_id"`
	VaultID                 string   `json:"vault_id" db:"vault_uid"`
	ProcessingIncarnationID string   `json:"incarnation_id" db:"incarnation_id"`
	Principal               string   `json:"principal" db:"principal,bytes"`
	Scope                   string   `json:"scope" db:"scope,bytes"`
	ProfileFingerprint      string   `json:"profile_fingerprint" db:"profile_fingerprint"`
	DisclosureFingerprint   string   `json:"disclosure_fingerprint" db:"disclosure_fingerprint"`
	InputClasses            []string `json:"input_classes" db:"input_classes_json,json"`
	RetainedArtifactClasses []string `json:"retained_artifact_classes" db:"retained_classes_json,json"`
	RevocationFence         int64    `json:"revocation_fence" db:"revocation_fence"`
	IssuedAt                string   `json:"issued_at" db:"issued_at"`
	ExpiresAt               *string  `json:"expires_at" db:"expires_at"`
}

type metadataProcessingConsentRevocation struct {
	Type                    string `json:"type"`
	ID                      string `json:"revocation_id" db:"revocation_id"`
	VaultID                 string `json:"vault_id" db:"vault_uid"`
	ProcessingIncarnationID string `json:"incarnation_id" db:"incarnation_id"`
	Principal               string `json:"principal" db:"principal,bytes"`
	Scope                   string `json:"scope" db:"scope,bytes"`
	Fence                   int64  `json:"fence" db:"fence"`
	RevokedAt               string `json:"revoked_at" db:"revoked_at"`
}

type MetadataRenditionJob struct {
	Type                              string                                 `json:"type"`
	ID                                string                                 `json:"job_id"`
	VaultID                           string                                 `json:"vault_id"`
	SourceSHA256                      string                                 `json:"source_sha256"`
	RenditionRequestFingerprint       string                                 `json:"rendition_request_fingerprint"`
	EvidenceLexicalFingerprint        string                                 `json:"evidence_lexical_fingerprint"`
	CapturedArtifactPolicyFingerprint string                                 `json:"captured_artifact_policy_fingerprint"`
	CapturedArtifactPolicy            jsontext.Value                         `json:"captured_artifact_policy"`
	ExecutionIdentityFingerprint      string                                 `json:"execution_identity_fingerprint"`
	ExecutionIdentity                 document.RenditionExecutionIdentityV1  `json:"execution_identity"`
	ExecutionSnapshot                 *document.RenditionExecutionSnapshotV1 `json:"execution_snapshot"`
	State                             RenditionJobState                      `json:"state"`
	Phase                             RenditionJobPhase                      `json:"phase"`
	ClaimOwner                        *string                                `json:"claim_owner"`
	ClaimEpoch                        int64                                  `json:"claim_epoch"`
	LeaseExpiresAt                    *string                                `json:"lease_expires_at"`
	AvailableAt                       string                                 `json:"available_at"`
	ProviderStarted                   bool                                   `json:"provider_started"`
	ProviderAttempts                  int                                    `json:"provider_attempts"`
	ProviderResumeHandle              *string                                `json:"provider_resume_handle"`
	SelectedWaiterID                  *string                                `json:"selected_waiter_id"`
	AuthorizationGrantID              *string                                `json:"authorization_grant_id"`
	AuthorizationIncarnationID        *string                                `json:"authorization_incarnation_id"`
	AuthorizationRevocationFence      *int64                                 `json:"authorization_revocation_fence"`
	LexicalGenerationID               *string                                `json:"lexical_generation_id"`
	FailureCode                       *RenditionFailureCode                  `json:"failure_code"`
	CreatedAt                         string                                 `json:"created_at"`
	UpdatedAt                         string                                 `json:"updated_at"`
}

type MetadataRenditionJobWaiter struct {
	Type                         string                `json:"type"`
	ID                           string                `json:"waiter_id" db:"waiter_id"`
	JobID                        string                `json:"job_id" db:"job_id"`
	ContentVersionID             string                `json:"content_version_id" db:"content_version_id"`
	ProfileFingerprint           string                `json:"profile_fingerprint" db:"profile_fingerprint"`
	Principal                    string                `json:"principal" db:"principal,bytes"`
	Scope                        string                `json:"scope" db:"scope,bytes"`
	DisclosureFingerprint        string                `json:"disclosure_fingerprint" db:"disclosure_fingerprint"`
	InputClasses                 []string              `json:"input_classes" db:"input_classes_json,json"`
	RetainedClasses              []string              `json:"retained_classes" db:"retained_classes_json,json"`
	AuthorizationGrantID         string                `json:"authorization_grant_id" db:"authorization_grant_id"`
	AuthorizationIncarnationID   string                `json:"authorization_incarnation_id" db:"authorization_incarnation_id"`
	AuthorizationRevocationFence int64                 `json:"authorization_revocation_fence" db:"authorization_revocation_fence"`
	State                        string                `json:"state" db:"state"`
	FailureCode                  *RenditionFailureCode `json:"failure_code,omitempty" db:"failure_code"`
	AttachmentID                 string                `json:"attachment_id" db:"attachment_id"`
	CreatedAt                    string                `json:"created_at" db:"created_at"`
	UpdatedAt                    string                `json:"updated_at" db:"updated_at"`
}

var ProcessingConsentRevocationMetadata = corestore.NewMetadataTable(corestore.MetadataTable[metadataProcessingConsentRevocation]{
	Record: metadataProcessingConsentRevocation{Type: metadataProcessingConsentRevokeType},
	Table:  "processing_consent_revocations", Suffix: "ORDER BY incarnation_id,principal,scope,fence",
	Validate: validateMetadataProcessingConsentRevocation})

var ProcessingConsentGrantMetadata = corestore.NewMetadataTable(corestore.MetadataTable[MetadataProcessingConsentGrant]{
	Record: MetadataProcessingConsentGrant{Type: MetadataProcessingConsentGrantType},
	Table:  "processing_consent_grants", Suffix: "ORDER BY incarnation_id,issued_at,grant_id",
	Validate: func(value MetadataProcessingConsentGrant) error {
		_, err := validateMetadataProcessingConsentGrant(value)
		return err
	},
	Insert: importMetadataProcessingConsentGrant})

var CurrentRenditionRootMetadata = corestore.NewMetadataTable(corestore.MetadataTable[MetadataCurrentRenditionRoot]{
	Record: MetadataCurrentRenditionRoot{Type: MetadataCurrentRenditionRootType}, Table: "current_rendition_roots",
	Suffix: "WHERE root_kind IN ('retention','audit') OR (root_kind='job' AND active=1) ORDER BY root_id",
	Validate: func(value MetadataCurrentRenditionRoot) error {
		return validateDurableCurrentRenditionRootMetadata(value, value.root())
	},
	Insert: importMetadataCurrentRenditionRoot})

var DerivativePurgeSuppressionMetadata = corestore.NewMetadataTable(corestore.MetadataTable[metadataDerivativePurgeSuppression]{
	Record: metadataDerivativePurgeSuppression{Type: metadataDerivativePurgeSuppressionType},
	Table:  "derivative_purge_suppressions", Suffix: "ORDER BY source_sha256,profile_fingerprint,build_id",
	Validate: validateMetadataDerivativePurgeSuppression})

// BackedUpRenditionJobs: Photo description jobs rebuild after restore; their owner decisions are
// backed up as suggestion records.
func BackedUpRenditionJobs(d corestore.MetadataJSONDialect) string {
	return "job_id IN (SELECT job_id FROM rendition_jobs WHERE " + d.Text("execution_identity_json", "upload.input_kind") + "<>'derived_upload')"
}

func ExportRenditionJobs(ctx context.Context, tx corestore.MetadataQuerier, write corestore.MetadataWrite, d corestore.MetadataJSONDialect) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT job_id,vault_uid,source_sha256,rendition_request_fingerprint,
		       evidence_lexical_fingerprint,captured_artifact_policy_fingerprint,
		       captured_artifact_policy_json,execution_identity_fingerprint,
		       execution_identity_json,execution_snapshot_json,state,phase,claim_owner,
		       claim_epoch,lease_expires_at,available_at,provider_started,provider_attempts,
		       provider_resume_handle,selected_waiter_id,authorization_grant_id,
		       authorization_incarnation_id,authorization_revocation_fence,
		       lexical_generation_id,failure_code,created_at,updated_at
		FROM rendition_jobs WHERE `+BackedUpRenditionJobs(d)+` ORDER BY job_id`)
	if err != nil {
		return fmt.Errorf("exporting rendition jobs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		record := MetadataRenditionJob{Type: MetadataRenditionJobType}
		var policy, identity string
		var snapshot, owner, lease, handle, waiter, grant, incarnation, generation, failure sql.NullString
		var fence sql.NullInt64
		if err := rows.Scan(&record.ID, &record.VaultID, &record.SourceSHA256,
			&record.RenditionRequestFingerprint, &record.EvidenceLexicalFingerprint,
			&record.CapturedArtifactPolicyFingerprint, &policy,
			&record.ExecutionIdentityFingerprint, &identity, &snapshot, &record.State,
			&record.Phase, &owner, &record.ClaimEpoch, &lease, &record.AvailableAt,
			&record.ProviderStarted, &record.ProviderAttempts, &handle, &waiter, &grant, &incarnation, &fence,
			&generation, &failure, &record.CreatedAt, &record.UpdatedAt); err != nil {
			return fmt.Errorf("scanning rendition job metadata: %w", err)
		}
		record.CapturedArtifactPolicy = jsontext.Value(policy)
		parsedIdentity, err := document.ParseRenditionExecutionIdentityV1([]byte(identity))
		if err != nil {
			return fmt.Errorf("decoding rendition job execution identity: %w", err)
		}
		record.ExecutionIdentity = parsedIdentity
		if snapshot.Valid {
			parsed, err := document.ParseRenditionExecutionSnapshotV1([]byte(snapshot.String))
			if err != nil {
				return fmt.Errorf("decoding rendition job execution snapshot: %w", err)
			}
			record.ExecutionSnapshot = &parsed
		}
		record.ClaimOwner, record.LeaseExpiresAt = corestore.StringPtr(owner), corestore.StringPtr(lease)
		record.ProviderResumeHandle, record.SelectedWaiterID = corestore.StringPtr(handle), corestore.StringPtr(waiter)
		record.AuthorizationGrantID = corestore.StringPtr(grant)
		record.AuthorizationIncarnationID = corestore.StringPtr(incarnation)
		record.AuthorizationRevocationFence = int64Ptr(fence)
		record.LexicalGenerationID = corestore.StringPtr(generation)
		if failure.Valid {
			code := RenditionFailureCode(failure.String)
			record.FailureCode = &code
		}
		if err := ValidateMetadataRenditionJob(record); err != nil {
			return fmt.Errorf("validating rendition job metadata: %w", err)
		}
		if err := write(record); err != nil {
			return err
		}
	}
	return vaultrecord.RowsError("rendition job", rows.Err())
}

func LexicalGenerationBuildIDsQuery(
	ctx context.Context, tx corestore.MetadataQuerier, generationID string,
) (_ []string, retErr error) {
	rows, err := tx.QueryContext(ctx, `SELECT build_id
		FROM rendition_lexical_generation_builds
		WHERE generation_id=$1 ORDER BY build_id`, generationID)
	if err != nil {
		return nil, fmt.Errorf("reading lexical generation %s membership: %w", generationID, err)
	}
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()
	var buildIDs []string
	for rows.Next() {
		var buildID string
		if err := rows.Scan(&buildID); err != nil {
			return nil, fmt.Errorf("scanning lexical generation %s membership: %w", generationID, err)
		}
		buildIDs = append(buildIDs, buildID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading lexical generation %s membership: %w", generationID, err)
	}
	return buildIDs, nil
}

func importMetadataProcessingConsentGrant(ctx context.Context, tx *sql.Tx, value MetadataProcessingConsentGrant, postgres bool) error {
	authority, err := validateMetadataProcessingConsentGrant(value)
	if err != nil {
		return err
	}
	var expires any
	if value.ExpiresAt != nil {
		expires = *value.ExpiresAt
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO processing_consent_grants(
		grant_id,consent_set_id,vault_uid,incarnation_id,principal,scope,profile_fingerprint,
		disclosure_fingerprint,input_classes_json,retained_classes_json,
		revocation_fence,issued_at,expires_at
	) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`, value.ID, value.ConsentSetID, value.VaultID,
		value.ProcessingIncarnationID, corestore.StoredString(postgres, authority.Principal), corestore.StoredString(postgres, authority.Scope),
		authority.Profile, authority.Disclosure, authority.InputsJSON,
		authority.RetainedJSON, value.RevocationFence, value.IssuedAt, expires)
	return err
}

func ImportMetadataProcessingProfile(ctx context.Context, tx *sql.Tx, value MetadataProcessingProfile, postgres bool) error {
	record, err := NormalizeProcessingProfileRecord(ProcessingProfileRecord{
		Fingerprint: value.Fingerprint, CanonicalProfile: value.CanonicalProfile,
		RenditionRequestFingerprint:    value.RenditionRequestFingerprint,
		EvidenceLexicalFingerprint:     value.EvidenceLexicalFingerprint,
		RetentionDisclosureFingerprint: value.RetentionDisclosureFingerprint,
		AttachmentPolicyFingerprint:    value.AttachmentPolicyFingerprint,
		ConsentFingerprint:             value.ConsentFingerprint,
		RenditionDisclosureFingerprint: value.RenditionDisclosureFingerprint,
		TrustBoundary:                  value.TrustBoundary,
	})
	if err != nil {
		return err
	}
	extraColumns, extraValues := "", ""
	args := []any{record.Fingerprint, string(record.CanonicalProfile), record.RenditionRequestFingerprint, record.EvidenceLexicalFingerprint, record.RetentionDisclosureFingerprint, record.AttachmentPolicyFingerprint, record.ConsentFingerprint, record.RenditionDisclosureFingerprint, corestore.StoredString(postgres, record.TrustBoundary)}
	if postgres {
		bindings, err := ProcessingProfileBindingsJSON(record.CanonicalProfile)
		if err != nil {
			return err
		}
		extraColumns, extraValues = ",embedding_bindings_json", ",$10"
		args = append(args, bindings)
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO processing_profiles(
			profile_fingerprint,canonical_profile,rendition_request_fingerprint,
			evidence_lexical_fingerprint,retention_disclosure_fingerprint,
			attachment_policy_fingerprint,consent_fingerprint,
			rendition_disclosure_fingerprint,trust_boundary`+extraColumns+`
		) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9`+extraValues+`)`, args...)
	return err
}

func ImportMetadataRenditionHead(ctx context.Context, tx *sql.Tx, value MetadataRenditionHead, postgres bool) error {
	if err := validateImportedRenditionHead(ctx, tx, value); err != nil {
		return err
	}
	return corestore.InsertMetadataRecord(ctx, tx, "rendition_heads", value, postgres)
}

// ImportMetadataProcessingIncarnation skips an incarnation the target already
// holds with the same creation time. An upgrade target adopts the source's
// current incarnation before import, and that incarnation is exported again
// when it has consent records.
func ImportMetadataProcessingIncarnation(ctx context.Context, tx *sql.Tx, value MetadataProcessingIncarnation, postgres bool) error {
	var createdAt string
	err := tx.QueryRowContext(ctx, `SELECT created_at FROM processing_incarnations WHERE incarnation_id=$1`,
		value.ID).Scan(&createdAt)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		_, err = tx.ExecContext(ctx, `INSERT INTO processing_incarnations(incarnation_id,created_at) VALUES($1,$2)`,
			value.ID, value.CreatedAt)
		return err
	case err != nil:
		return fmt.Errorf("reading processing incarnation %s: %w", value.ID, err)
	case createdAt != value.CreatedAt:
		return fmt.Errorf("processing incarnation %s already exists with created_at %s, not %s",
			value.ID, createdAt, value.CreatedAt)
	default:
		return nil
	}
}

func ImportMetadataRenditionJob(ctx context.Context, tx *sql.Tx, value MetadataRenditionJob, postgres bool) error {
	identityJSON, _, err := document.CanonicalRenditionExecutionIdentityV1(
		value.ExecutionIdentity)
	if err != nil {
		return err
	}
	var snapshotJSON any
	if value.ExecutionSnapshot != nil {
		encoded, err := document.CanonicalRenditionExecutionSnapshotV1(
			*value.ExecutionSnapshot)
		if err != nil {
			return err
		}
		snapshotJSON = string(encoded)
	}
	selectedWaiterID := value.SelectedWaiterID
	authorizationGrantID := value.AuthorizationGrantID
	authorizationIncarnationID := value.AuthorizationIncarnationID
	authorizationRevocationFence := value.AuthorizationRevocationFence
	if value.State == RenditionJobQueued || value.State == RenditionJobRunning ||
		value.State == RenditionJobRetryWait {
		// A restore keeps sealed provider and staged local work, but imported
		// consent belongs to the old processing incarnation. Force selection
		// and authorization through fresh consent before any resumed provider
		// call or local publication.
		selectedWaiterID = nil
		authorizationGrantID = nil
		authorizationIncarnationID = nil
		authorizationRevocationFence = nil
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO rendition_jobs(
		job_id,vault_uid,source_sha256,rendition_request_fingerprint,
		evidence_lexical_fingerprint,captured_artifact_policy_fingerprint,
		captured_artifact_policy_json,execution_identity_fingerprint,
		execution_identity_json,execution_snapshot_json,state,phase,claim_owner,
		claim_epoch,lease_expires_at,available_at,provider_started,provider_attempts,
		provider_resume_handle,selected_waiter_id,authorization_grant_id,
		authorization_incarnation_id,authorization_revocation_fence,
		lexical_generation_id,failure_code,created_at,updated_at
	) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27)`,
		value.ID, value.VaultID, value.SourceSHA256, value.RenditionRequestFingerprint,
		value.EvidenceLexicalFingerprint, value.CapturedArtifactPolicyFingerprint,
		string(value.CapturedArtifactPolicy), value.ExecutionIdentityFingerprint,
		string(identityJSON), snapshotJSON, value.State, value.Phase, corestore.StoredOptionalString(postgres, value.ClaimOwner),
		value.ClaimEpoch, value.LeaseExpiresAt, value.AvailableAt, corestore.BoolInt(value.ProviderStarted),
		value.ProviderAttempts,
		value.ProviderResumeHandle, selectedWaiterID, authorizationGrantID,
		authorizationIncarnationID, authorizationRevocationFence,
		value.LexicalGenerationID, value.FailureCode, value.CreatedAt, value.UpdatedAt)
	return err
}

func ImportMetadataRenditionJobWaiter(ctx context.Context, tx *sql.Tx, value MetadataRenditionJobWaiter, postgres bool) error {
	authority, err := ValidateMetadataRenditionJobWaiter(value)
	if err != nil {
		return err
	}
	var policyJSON string
	if err := tx.QueryRowContext(ctx, `SELECT captured_artifact_policy_json
		FROM rendition_jobs WHERE job_id=$1`, value.JobID).Scan(&policyJSON); err != nil {
		return fmt.Errorf("reading restored rendition job captured artifact policy: %w", err)
	}
	policy, err := NormalizeCapturedArtifactPolicyV1(jsontext.Value(policyJSON))
	if err != nil {
		return err
	}
	if !slices.Equal(authority.Retained, policy.RetainedRoles()) {
		return errors.New(
			"rendition waiter retained artifact classes do not match captured policy")
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO rendition_job_waiters(
		waiter_id,job_id,content_version_id,profile_fingerprint,principal,scope,
		disclosure_fingerprint,input_classes_json,retained_classes_json,
		authorization_grant_id,authorization_incarnation_id,authorization_revocation_fence,
		state,failure_code,
		attachment_id,created_at,updated_at
	) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)`, value.ID, value.JobID, value.ContentVersionID,
		value.ProfileFingerprint, corestore.StoredString(postgres, authority.Principal), corestore.StoredString(postgres, authority.Scope),
		authority.Disclosure, authority.InputsJSON, authority.RetainedJSON,
		value.AuthorizationGrantID, value.AuthorizationIncarnationID,
		value.AuthorizationRevocationFence, value.State,
		value.FailureCode, value.AttachmentID, value.CreatedAt, value.UpdatedAt)
	return err
}

func importMetadataCurrentRenditionRoot(ctx context.Context, tx *sql.Tx, value MetadataCurrentRenditionRoot, postgres bool) error {
	if value.Active {
		if err := requireCurrentRenditionTargetTx(ctx, tx, value.root()); err != nil {
			return err
		}
	}
	return corestore.InsertMetadataRecord(ctx, tx, "current_rendition_roots", value, postgres)
}

func (value MetadataCurrentRenditionRoot) root() CurrentRenditionRoot {
	return CurrentRenditionRoot{
		ID: value.ID, Kind: value.Kind, TargetKind: value.TargetKind,
		TargetID: value.TargetID, FencingToken: value.FencingToken,
		RecordedAt: value.RecordedAt,
	}
}

func ValidateMetadataLexicalGeneration(value MetadataLexicalGeneration) error {
	if value.Type != MetadataLexicalGenerationType || value.SegmentCount < 0 ||
		value.SegmentCount > maxRenditionLexicalSegments ||
		len(value.BuildIDs) > maxRenditionLexicalSegments {
		return errors.New("invalid lexical generation metadata")
	}
	for subject, digest := range map[string]string{
		"lexical generation ID":   value.GenerationID,
		"lexical manifest digest": value.ManifestDigest,
		"lexical build digest":    value.BuildDigest,
	} {
		if err := ValidateCatalogSHA256(digest, subject); err != nil {
			return err
		}
	}
	if err := corestore.CheckMetadataTime("lexical generation built_at", value.BuiltAt); err != nil {
		return err
	}
	if !slices.IsSorted(value.BuildIDs) {
		return errors.New("lexical generation build IDs are not canonical")
	}
	for index, buildID := range value.BuildIDs {
		if err := ValidateCatalogSHA256(buildID, "lexical generation build ID"); err != nil {
			return err
		}
		if index > 0 && buildID == value.BuildIDs[index-1] {
			return errors.New("lexical generation build IDs are duplicated")
		}
	}
	return nil
}

func ValidateMetadataRenditionJob(value MetadataRenditionJob) error {
	if value.Type != MetadataRenditionJobType || value.ClaimEpoch < 0 || value.ProviderAttempts < 0 {
		return errors.New("invalid rendition job metadata")
	}
	for subject, digest := range map[string]string{
		"rendition job ID": value.ID, "rendition job source SHA-256": value.SourceSHA256,
		"rendition request fingerprint":        value.RenditionRequestFingerprint,
		"evidence lexical fingerprint":         value.EvidenceLexicalFingerprint,
		"captured artifact policy fingerprint": value.CapturedArtifactPolicyFingerprint,
		"execution identity fingerprint":       value.ExecutionIdentityFingerprint,
	} {
		if err := ValidateCatalogSHA256(digest, subject); err != nil {
			return err
		}
	}
	if err := corestore.ValidateUUIDv4(value.VaultID); err != nil {
		return err
	}
	policy, err := NormalizeCapturedArtifactPolicyV1(value.CapturedArtifactPolicy)
	if err != nil {
		return err
	}
	if !bytes.Equal(policy.Canonical, value.CapturedArtifactPolicy) ||
		DigestCatalogJSON(policy.Canonical) != value.CapturedArtifactPolicyFingerprint {
		return errors.New("rendition job captured artifact policy identity is invalid")
	}
	_, fingerprint, err := document.CanonicalRenditionExecutionIdentityV1(value.ExecutionIdentity)
	if err != nil || fingerprint != value.ExecutionIdentityFingerprint {
		return errors.Join(errors.New("rendition job execution identity is invalid"), err)
	}
	if value.ExecutionIdentity.Upload.SHA256 != value.SourceSHA256 ||
		value.ExecutionIdentity.Authorization.RenditionRequestFingerprint !=
			value.RenditionRequestFingerprint {
		return errors.New("rendition job execution identity disagrees with job authority")
	}
	if RenditionSharedBuildID(value.VaultID, value.SourceSHA256,
		value.RenditionRequestFingerprint, value.EvidenceLexicalFingerprint,
		value.CapturedArtifactPolicyFingerprint, value.ExecutionIdentityFingerprint) != value.ID {
		return errors.New("rendition job ID does not match immutable shared-build identity")
	}
	if value.ExecutionSnapshot != nil {
		if _, err := document.CanonicalRenditionExecutionSnapshotV1(*value.ExecutionSnapshot); err != nil {
			return err
		}
		_, snapshotFingerprint, _ := document.CanonicalRenditionExecutionIdentityV1(
			value.ExecutionSnapshot.Identity)
		if snapshotFingerprint != value.ExecutionIdentityFingerprint {
			return errors.New("rendition job execution snapshot identity drifted")
		}
	}
	if value.ProviderStarted && value.ExecutionSnapshot == nil ||
		value.ProviderResumeHandle != nil && value.ExecutionSnapshot == nil ||
		(value.ClaimOwner == nil) != (value.LeaseExpiresAt == nil) ||
		(value.State == RenditionJobRunning) != (value.ClaimOwner != nil) ||
		(value.AuthorizationGrantID == nil) != (value.AuthorizationIncarnationID == nil) ||
		(value.AuthorizationGrantID == nil) != (value.AuthorizationRevocationFence == nil) {
		return errors.New("rendition job durable authority is inconsistent")
	}
	if value.ClaimOwner != nil && !validRenditionWorkerOwner(*value.ClaimOwner) {
		return errors.New("rendition job claim owner is invalid")
	}
	if value.ProviderResumeHandle != nil && !validRenditionResumeHandle(*value.ProviderResumeHandle) {
		return errors.New("rendition job resume handle is invalid")
	}
	if value.SelectedWaiterID != nil {
		if err := ValidateCatalogSHA256(*value.SelectedWaiterID, "selected rendition waiter ID"); err != nil {
			return err
		}
	}
	if value.AuthorizationGrantID != nil {
		if err := corestore.ValidateUUIDv4(*value.AuthorizationGrantID); err != nil {
			return err
		}
		if err := corestore.ValidateUUIDv4(*value.AuthorizationIncarnationID); err != nil {
			return err
		}
		if *value.AuthorizationRevocationFence < 0 {
			return errors.New("rendition job authorization fence is invalid")
		}
	}
	if value.LexicalGenerationID != nil {
		if err := ValidateCatalogSHA256(*value.LexicalGenerationID, "rendition job lexical generation ID"); err != nil {
			return err
		}
	}
	if !validRenditionJobState(value.State) {
		return errors.New("rendition job state is invalid")
	}
	if !validRenditionJobPhase(value.Phase) {
		return errors.New("rendition job phase is invalid")
	}
	if !validRenditionJobStatePhase(value.State, value.Phase) {
		return errors.New("rendition job state and phase are inconsistent")
	}
	if value.State == RenditionJobOperatorRequired &&
		(value.FailureCode == nil || *value.FailureCode != RenditionFailureAmbiguous) {
		return errors.New("rendition job terminal phase is inconsistent")
	}
	if value.Phase == RenditionPhaseProvider && value.ProviderResumeHandle == nil &&
		(value.State == RenditionJobQueued || value.State == RenditionJobRetryWait ||
			value.State == RenditionJobRunning && !value.ProviderStarted) {
		return errors.New("rendition job provider phase cannot start a fresh submission after restore")
	}
	if (value.Phase == RenditionPhaseQueued &&
		(value.ProviderStarted || value.ExecutionSnapshot != nil || value.ProviderResumeHandle != nil)) ||
		(value.Phase == RenditionPhaseProvider &&
			(!value.ProviderStarted || value.ExecutionSnapshot == nil)) {
		return errors.New("rendition job provider boundary is inconsistent")
	}
	if value.FailureCode != nil {
		if _, _, _, valid := DecodeRenditionFailure(*value.FailureCode); !valid {
			return errors.New("rendition job failure code is invalid")
		}
	}
	for field, timestamp := range map[string]string{
		"rendition job available_at": value.AvailableAt,
		"rendition job created_at":   value.CreatedAt,
		"rendition job updated_at":   value.UpdatedAt,
	} {
		if err := corestore.CheckMetadataTime(field, timestamp); err != nil {
			return err
		}
	}
	if value.LeaseExpiresAt != nil {
		return corestore.CheckMetadataTime("rendition job lease_expires_at", *value.LeaseExpiresAt)
	}
	return nil
}

func ValidateMetadataRenditionJobWaiter(
	value MetadataRenditionJobWaiter,
) (NormalizedConsentAuthority, error) {
	if value.Type != MetadataRenditionJobWaiterType || !validRenditionWaiterState(value.State) {
		return NormalizedConsentAuthority{}, errors.New("invalid rendition job waiter metadata")
	}
	if value.FailureCode != nil {
		if value.State != "rejected" || (*value.FailureCode != RenditionFailureConsent &&
			*value.FailureCode != RenditionFailureStaleAuthority) {
			return NormalizedConsentAuthority{}, errors.New("invalid rendition job waiter failure")
		}
	}
	for subject, digest := range map[string]string{
		"rendition waiter ID": value.ID, "rendition waiter job ID": value.JobID,
		"rendition waiter profile fingerprint":    value.ProfileFingerprint,
		"rendition waiter disclosure fingerprint": value.DisclosureFingerprint,
		"rendition waiter attachment ID":          value.AttachmentID,
	} {
		if err := ValidateCatalogSHA256(digest, subject); err != nil {
			return NormalizedConsentAuthority{}, err
		}
	}
	if err := corestore.ValidateUUIDv4(value.ContentVersionID); err != nil {
		return NormalizedConsentAuthority{}, err
	}
	authority, err := NormalizeConsentAuthority(ProviderOperationAuthorizationRequest{
		Principal: value.Principal, Scope: value.Scope,
		ProfileFingerprint:    value.ProfileFingerprint,
		DisclosureFingerprint: value.DisclosureFingerprint,
		InputClasses:          value.InputClasses, RetainedArtifactClasses: value.RetainedClasses,
	})
	if err != nil {
		return NormalizedConsentAuthority{}, err
	}
	if !slices.Equal(authority.Inputs, value.InputClasses) ||
		!slices.Equal(authority.Retained, value.RetainedClasses) {
		return NormalizedConsentAuthority{}, errors.New("rendition waiter classes are not canonical")
	}
	if err := ValidateRenditionWaiterInputClasses(authority.Inputs, document.RenditionInputOriginalFile); err != nil {
		return NormalizedConsentAuthority{}, err
	}
	if RenditionScopedID("waiter", value.JobID, value.ContentVersionID,
		value.ProfileFingerprint, authority.Principal, authority.Scope, authority.Disclosure,
		authority.InputsJSON, authority.RetainedJSON, value.AuthorizationGrantID,
		value.AuthorizationIncarnationID, strconv.FormatInt(value.AuthorizationRevocationFence, 10)) != value.ID ||
		RenditionScopedID("attachment", value.JobID, value.ContentVersionID,
			value.ProfileFingerprint) != value.AttachmentID {
		return NormalizedConsentAuthority{}, errors.New("rendition waiter identity is invalid")
	}
	if err := corestore.ValidateUUIDv4(value.AuthorizationGrantID); err != nil {
		return NormalizedConsentAuthority{}, errors.New("rendition waiter authorization grant is invalid")
	}
	if err := corestore.ValidateUUIDv4(value.AuthorizationIncarnationID); err != nil ||
		value.AuthorizationRevocationFence < 0 {
		return NormalizedConsentAuthority{}, errors.New("rendition waiter authorization incarnation is invalid")
	}
	if err := corestore.CheckMetadataTime("rendition waiter created_at", value.CreatedAt); err != nil {
		return NormalizedConsentAuthority{}, err
	}
	if err := corestore.CheckMetadataTime("rendition waiter updated_at", value.UpdatedAt); err != nil {
		return NormalizedConsentAuthority{}, err
	}
	return authority, nil
}

func validateMetadataDerivativePurgeSuppression(
	value metadataDerivativePurgeSuppression,
) error {
	if value.Type != metadataDerivativePurgeSuppressionType ||
		value.Active == (value.SupersededAt != nil || value.SupersedingBuildID != nil) ||
		(value.SupersededAt == nil) != (value.SupersedingBuildID == nil) {
		return errors.New("invalid derivative purge suppression record")
	}
	for name, digest := range map[string]string{
		"source SHA-256": value.SourceSHA256, "profile fingerprint": value.ProfileFingerprint,
		"build ID": value.BuildID,
	} {
		if err := ValidateCatalogSHA256(digest, name); err != nil {
			return err
		}
	}
	if err := corestore.CheckMetadataTime("derivative purge suppression purged_at", value.PurgedAt); err != nil {
		return err
	}
	if value.SupersededAt != nil {
		if err := corestore.CheckMetadataTime(
			"derivative purge suppression superseded_at", *value.SupersededAt); err != nil {
			return err
		}
		return ValidateCatalogSHA256(*value.SupersedingBuildID, "superseding build ID")
	}
	return nil
}

func ValidateMetadataProcessingIncarnation(value MetadataProcessingIncarnation) error {
	if value.Type != MetadataProcessingIncarnationType {
		return errors.New("invalid processing incarnation record")
	}
	if err := corestore.ValidateUUIDv4(value.ID); err != nil {
		return fmt.Errorf("invalid processing incarnation ID: %w", err)
	}
	return corestore.CheckMetadataTime("processing incarnation created_at", value.CreatedAt)
}

func validateMetadataProcessingConsentRevocation(
	value metadataProcessingConsentRevocation,
) error {
	if value.Type != metadataProcessingConsentRevokeType || value.Fence <= 0 {
		return errors.New("invalid processing consent revocation record")
	}
	for subject, id := range map[string]string{
		"revocation ID": value.ID, "processing incarnation ID": value.ProcessingIncarnationID,
		"vault ID": value.VaultID,
	} {
		if err := corestore.ValidateUUIDv4(id); err != nil {
			return fmt.Errorf("invalid processing consent %s: %w", subject, err)
		}
	}
	if _, err := normalizeConsentLabel("principal", value.Principal); err != nil {
		return err
	}
	if _, err := normalizeConsentLabel("scope", value.Scope); err != nil {
		return err
	}
	return corestore.CheckMetadataTime("processing consent revoked_at", value.RevokedAt)
}

func validateMetadataProcessingConsentGrant(
	value MetadataProcessingConsentGrant,
) (NormalizedConsentAuthority, error) {
	if value.Type != MetadataProcessingConsentGrantType || value.RevocationFence < 0 {
		return NormalizedConsentAuthority{}, errors.New("invalid processing consent grant record")
	}
	for subject, id := range map[string]string{
		"grant ID": value.ID, "consent set ID": value.ConsentSetID,
		"processing incarnation ID": value.ProcessingIncarnationID,
		"vault ID":                  value.VaultID,
	} {
		if err := corestore.ValidateUUIDv4(id); err != nil {
			return NormalizedConsentAuthority{}, fmt.Errorf("invalid processing consent %s: %w", subject, err)
		}
	}
	if value.RetainedArtifactClasses == nil {
		return NormalizedConsentAuthority{}, errors.New("processing consent retained artifact classes cannot be null")
	}
	authority, err := NormalizeConsentAuthority(ProviderOperationAuthorizationRequest{
		Principal: value.Principal, Scope: value.Scope,
		ProfileFingerprint:      value.ProfileFingerprint,
		DisclosureFingerprint:   value.DisclosureFingerprint,
		InputClasses:            value.InputClasses,
		RetainedArtifactClasses: value.RetainedArtifactClasses,
	})
	if err != nil {
		return NormalizedConsentAuthority{}, err
	}
	if !slices.Equal(authority.Inputs, value.InputClasses) ||
		!slices.Equal(authority.Retained, value.RetainedArtifactClasses) {
		return NormalizedConsentAuthority{}, errors.New("processing consent class sets are not canonical")
	}
	if err := corestore.CheckMetadataTime("processing consent issued_at", value.IssuedAt); err != nil {
		return NormalizedConsentAuthority{}, err
	}
	if value.ExpiresAt != nil {
		if err := corestore.CheckMetadataTime("processing consent expires_at", *value.ExpiresAt); err != nil {
			return NormalizedConsentAuthority{}, err
		}
	}
	return authority, nil
}

func validateDurableCurrentRenditionRootMetadata(
	value MetadataCurrentRenditionRoot, root CurrentRenditionRoot,
) error {
	if value.Type != MetadataCurrentRenditionRootType ||
		(root.Kind != RenditionRootRetention && root.Kind != RenditionRootAudit &&
			root.Kind != RenditionRootJob) {
		return errors.New("invalid durable current rendition root record")
	}
	if err := ValidateCurrentRenditionRoot(root); err != nil {
		return err
	}
	if value.Active == (value.ReleasedAt != nil) {
		return errors.New("durable current rendition root active state is inconsistent")
	}
	if value.ReleasedAt != nil {
		return corestore.CheckMetadataTime("current rendition root released_at", *value.ReleasedAt)
	}
	return nil
}

type importedProcessingBlob struct {
	hash string
	size int64
}

// RenditionBlobReader opens catalog-authorized loose or packed content for
// post-restore verification.
type RenditionBlobReader interface {
	OpenStreamContext(ctx context.Context, hash string) (packstore.VerifiedReadCloser, int64, error)
}

// VerifyRenditionBlobBytes verifies every retained rendition and embedding
// artifact through the restored mixed-storage catalog, including builds that
// are staged but not attached to an active head.
func (s *Processing) VerifyRenditionBlobBytes(ctx context.Context, reader RenditionBlobReader) error {
	if err := s.verifyRenditionBlobBytes(ctx, reader, false); err != nil {
		return err
	}
	return s.VerifyPageImageBytes(ctx, reader)
}

// VerifyRestoredRenditionBlobBytes allows omitted vector payloads during restore.
// Source, evidence, and rendition bytes remain required; corrupt vectors fail.
func (s *Processing) VerifyRestoredRenditionBlobBytes(ctx context.Context, reader RenditionBlobReader) error {
	if err := s.verifyRenditionBlobBytes(ctx, reader, true); err != nil {
		return err
	}
	return s.VerifyPageImageBytes(ctx, reader)
}

func (s *Processing) verifyRenditionBlobBytes(ctx context.Context, reader RenditionBlobReader, allowMissingVectorPayloads bool) error {
	rows, err := s.DB.QueryContext(ctx, `
		SELECT b.source_sha256, source.size
		FROM rendition_builds b
		JOIN blobs source ON source.hash=b.source_sha256
		UNION
		SELECT blob_hash,size FROM email_part_artifacts
		UNION
		SELECT artifact.blob_hash, artifact.size
		FROM rendition_artifacts artifact
		UNION
		SELECT preview.output_blob_hash, preview.output_size
		FROM visual_preview_generations preview
		WHERE preview.state='ready'
		UNION
		SELECT j.source_sha256, source.size
		FROM rendition_jobs j
		JOIN blobs source ON source.hash=j.source_sha256
		ORDER BY 1, 2`)
	if err != nil {
		return fmt.Errorf("listing retained rendition bytes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var blob importedProcessingBlob
		if err := rows.Scan(&blob.hash, &blob.size); err != nil {
			return fmt.Errorf("scanning retained rendition bytes: %w", err)
		}
		if err := verifyRenditionBlob(ctx, reader, blob); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterating retained rendition bytes: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("closing retained rendition bytes: %w", err)
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("starting exact embedding artifact verification: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := verifyEmbeddingArtifacts(ctx, tx, func(
		ctx context.Context, hash string, size int64,
	) ([]byte, error) {
		return readEmbeddingArtifact(ctx, reader, importedProcessingBlob{hash: hash, size: size})
	}, allowMissingVectorPayloads); err != nil {
		return fmt.Errorf("verifying exact embedding artifacts: %w", err)
	}
	return nil
}

func VerifyRenditionBlobCatalogAuthority(ctx context.Context, tx *sql.Tx, allowMissingVectorPayloads bool) error {
	query := `WITH refs(hash) AS (
		SELECT source_sha256 FROM rendition_builds
		UNION
		SELECT blob_hash FROM email_part_artifacts
		UNION
		SELECT blob_hash FROM rendition_artifacts
		UNION
		SELECT output_blob_hash FROM visual_preview_generations
		WHERE output_blob_hash IS NOT NULL
		UNION
		SELECT source_sha256 FROM rendition_jobs
		UNION
		SELECT generation_blob_hash FROM embedding_input_generations
		WHERE generation_blob_hash IS NOT NULL
		UNION
		SELECT evidence_fingerprint FROM embedding_input_generations
		WHERE generation_blob_hash IS NOT NULL`
	if !allowMissingVectorPayloads {
		query += ` UNION SELECT payload_blob_hash FROM embedding_vector_sets`
	}
	query += `) SELECT refs.hash, b.hash IS NOT NULL
		FROM refs LEFT JOIN blobs b ON b.hash=refs.hash
		WHERE b.hash IS NULL OR NOT ` + corestore.PhysicalAuthorityExists + `
		ORDER BY refs.hash LIMIT 1`
	var hash string
	var known bool
	if err := tx.QueryRowContext(ctx, query).Scan(&hash, &known); errors.Is(err, sql.ErrNoRows) {
		return nil
	} else if err != nil {
		return fmt.Errorf("reading processing blob catalog authority: %w", err)
	}
	if !known {
		return fmt.Errorf("processing blob %s: %w", hash, corestore.ErrNotFound)
	}
	return fmt.Errorf("processing blob %s: %w", hash, corestore.ErrPhysicalAuthorityMissing)
}

func verifyRenditionBlob(
	ctx context.Context, reader RenditionBlobReader, blob importedProcessingBlob,
) (retErr error) {
	stream, logicalSize, err := reader.OpenStreamContext(ctx, blob.hash)
	if err != nil {
		return fmt.Errorf("opening restored rendition blob %s: %w", blob.hash, err)
	}
	defer func() { retErr = errors.Join(retErr, stream.Close()) }()
	if logicalSize != blob.size {
		return fmt.Errorf(
			"restored rendition blob %s size %d does not match catalog size %d",
			blob.hash, logicalSize, blob.size,
		)
	}
	read, err := io.Copy(io.Discard, stream)
	if err != nil {
		return fmt.Errorf("reading restored rendition blob %s: %w", blob.hash, err)
	}
	if read != blob.size {
		return fmt.Errorf(
			"restored rendition blob %s read %d bytes, want %d", blob.hash, read, blob.size,
		)
	}
	if err := stream.Verify(); err != nil {
		return fmt.Errorf("verifying restored rendition blob %s: %w", blob.hash, err)
	}
	return nil
}

type embeddingArtifactReader func(context.Context, string, int64) ([]byte, error)

func verifyEmbeddingArtifacts(
	ctx context.Context, tx *sql.Tx, read embeddingArtifactReader, allowMissingVectorPayloads bool,
) error {
	generationIDs, err := LoadProcessingMetadataIDs(ctx, tx, "embedding generation", `
		SELECT generation_id FROM embedding_input_generations
		WHERE generation_blob_hash IS NOT NULL ORDER BY generation_id`)
	if err != nil {
		return err
	}
	for _, id := range generationIDs {
		record, err := LoadInputGenerationTx(ctx, tx, id)
		if err != nil {
			return err
		}
		data, err := read(ctx, record.GenerationBlobHash, record.GenerationEncodedSize)
		if err != nil {
			return fmt.Errorf("reading E2 generation artifact %s: %w", id, err)
		}
		if err := ValidateExactEmbeddingGenerationArtifact(record, data); err != nil {
			return fmt.Errorf("validating E2 generation artifact %s: %w", id, err)
		}
		var evidenceSize int64
		if err := tx.QueryRowContext(ctx, `SELECT size FROM blobs WHERE hash=$1`, record.EvidenceFingerprint).Scan(&evidenceSize); err != nil {
			return fmt.Errorf("reading E2 evidence blob size: %w", err)
		}
		evidence, err := read(ctx, record.EvidenceFingerprint, evidenceSize)
		if err != nil {
			return fmt.Errorf("reading E2 evidence artifact %s: %w", id, err)
		}
		if err := validateEmbeddingGenerationEvidence(record, data, evidence); err != nil {
			return fmt.Errorf("validating E2 generation evidence %s: %w", id, err)
		}
		setIDs, err := StringColumnTx(ctx, tx, "embedding generation sets", `
			SELECT embedding_set_id FROM embedding_sets
			WHERE input_generation_id=$1 ORDER BY embedding_set_id`, id)
		if err != nil {
			return err
		}
		for _, setID := range setIDs {
			set, err := LoadEmbeddingSetTx(ctx, tx, setID)
			if err != nil {
				return err
			}
			set.InputGeneration.GenerationJSON = data
			binding, fingerprints, err := EmbeddingProfileBindingAuthority(
				ctx, tx, set.ProcessingProfileFingerprint, set.BindingID,
			)
			if err != nil {
				return err
			}
			if err := validateEmbeddingBindingAuthority(set, binding, fingerprints); err != nil {
				return fmt.Errorf("validating E2 generation profile binding %s: %w", setID, err)
			}
		}
	}
	vectorSetIDs, err := LoadProcessingMetadataIDs(ctx, tx, "embedding vector set", `
		SELECT vector_set_id FROM embedding_vector_sets ORDER BY vector_set_id`)
	if err != nil {
		return err
	}
	for _, id := range vectorSetIDs {
		vectorSet, err := loadVectorSetTx(ctx, tx, id)
		if err != nil {
			return err
		}
		space, err := LoadVectorSpaceTx(ctx, tx, vectorSet.VectorSpaceID)
		if err != nil {
			return err
		}
		data, err := read(ctx, vectorSet.PayloadBlobHash, vectorSet.PayloadSize)
		if allowMissingVectorPayloads && isMissingVectorPayload(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("reading vector-set artifact %s: %w", id, err)
		}
		if err := ValidateExactEmbeddingVectorArtifact(vectorSet, space, data); err != nil {
			return fmt.Errorf("validating vector-set artifact %s: %w", id, err)
		}
	}
	return nil
}

// Managed reads retain failures from every physical candidate. Do not turn
// corruption, ownership fencing, or an unreachable copy into missing coverage.
func isMissingVectorPayload(err error) bool {
	if errors.Is(err, packstore.ErrPhysicalCorrupt) || errors.Is(err, packstore.ErrStoreFenced) ||
		errors.Is(err, packstore.ErrStoreUnavailable) {
		return false
	}
	return errors.Is(err, corestore.ErrPhysicalAuthorityMissing) || errors.Is(err, fs.ErrNotExist) ||
		errors.Is(err, packstore.ErrPhysicalMissing)
}

func readEmbeddingArtifact(
	ctx context.Context, reader RenditionBlobReader, blob importedProcessingBlob,
) (data []byte, retErr error) {
	if blob.size < 1 || blob.size > 64<<20 {
		return nil, errors.New("embedding artifact size exceeds bounds")
	}
	stream, logicalSize, err := reader.OpenStreamContext(ctx, blob.hash)
	if err != nil {
		return nil, fmt.Errorf("opening restored embedding artifact %s: %w", blob.hash, err)
	}
	defer func() { retErr = errors.Join(retErr, stream.Close()) }()
	if logicalSize != blob.size {
		return nil, fmt.Errorf(
			"restored embedding artifact %s size %d does not match catalog size %d",
			blob.hash, logicalSize, blob.size,
		)
	}
	data, err = io.ReadAll(io.LimitReader(stream, blob.size+1))
	if err != nil {
		return nil, fmt.Errorf("reading restored embedding artifact %s: %w", blob.hash, err)
	}
	if int64(len(data)) != blob.size {
		return nil, fmt.Errorf(
			"restored embedding artifact %s read %d bytes, want %d", blob.hash, len(data), blob.size,
		)
	}
	if err := stream.Verify(); err != nil {
		return nil, fmt.Errorf("verifying restored embedding artifact %s: %w", blob.hash, err)
	}
	return data, nil
}

// validateImportedRenditionHead checks that a restored head resolves through
// its exact attachment, build, and cataloged bytes. Physical bytes are proven
// later by VerifyRenditionBlobBytes, once every loose or packed blob is
// available through the restored catalog.
func validateImportedRenditionHead(
	ctx context.Context, tx *sql.Tx, head MetadataRenditionHead,
) (retErr error) {
	var buildID string
	var source importedProcessingBlob
	err := tx.QueryRowContext(ctx, `
		SELECT a.build_id,b.source_sha256,source.size
		FROM rendition_attachments a
		JOIN rendition_builds b ON b.build_id=a.build_id AND b.vault_uid=a.vault_uid
		JOIN blobs source ON source.hash=b.source_sha256
		WHERE a.attachment_id=$1 AND a.content_version_id=$2 AND a.profile_fingerprint=$3`,
		head.AttachmentID, head.ContentVersionID, head.ProcessingProfileFingerprint,
	).Scan(&buildID, &source.hash, &source.size)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("processing head cannot verify bytes without its exact attachment and build")
	}
	if err != nil {
		return fmt.Errorf("reading processing head byte authority: %w", err)
	}
	if err := ValidateRenditionBuildStateTx(ctx, tx, buildID); err != nil {
		return err
	}
	return nil
}

func ValidateMetadataRenditionBuild(value MetadataRenditionBuild) error {
	if value.Type != MetadataRenditionBuildType ||
		value.DeclaredArtifactCount < 0 || value.DeclaredArtifactCount > maxRenditionArtifacts ||
		value.UnitCount < 0 || value.UnitCount > maxRenditionUnits ||
		value.LexicalSegmentCount < 0 || value.LexicalSegmentCount > maxRenditionLexicalSegments {
		return errors.New("invalid rendition build record")
	}
	if err := validateCatalogUTF8(
		value.ProviderOperationID, maxCatalogProviderOpBytes, "provider operation ID", false,
	); err != nil {
		return err
	}
	for name, field := range map[string]string{
		"build ID": value.ID, "source SHA-256": value.SourceSHA256,
		"rendition request fingerprint":        value.RenditionRequestFingerprint,
		"evidence lexical fingerprint":         value.EvidenceLexicalFingerprint,
		"captured artifact policy fingerprint": value.CapturedArtifactPolicyFingerprint,
		"authorization checksum":               value.AuthorizationChecksum,
		"evidence checksum":                    value.EvidenceChecksum, "rendition checksum": value.RenditionChecksum,
		"Markdown checksum": value.MarkdownChecksum,
	} {
		if err := ValidateCatalogSHA256(field, name); err != nil {
			return err
		}
	}
	if err := validateLegacyProviderOperationIdentity(
		value.ProviderOperationID, value.RenditionRequestFingerprint, value.EvidenceLexicalFingerprint,
	); err != nil {
		return err
	}
	if err := corestore.ValidateUUIDv4(value.VaultID); err != nil {
		return err
	}
	policy, err := requireCanonicalProcessingJSON(value.CapturedArtifactPolicy, "captured artifact policy")
	if err != nil {
		return err
	}
	normalizedPolicy, err := NormalizeCapturedArtifactPolicyV1(policy)
	if err != nil {
		return err
	}
	if !bytes.Equal(policy, normalizedPolicy.Canonical) {
		return errors.New("captured artifact policy is not in canonical role order")
	}
	if DigestCatalogJSON(normalizedPolicy.Canonical) != value.CapturedArtifactPolicyFingerprint {
		return errors.New("captured artifact policy fingerprint does not match policy JSON")
	}
	receipt, err := requireCanonicalProcessingJSON(value.ProviderReceipt, "provider receipt")
	if err != nil {
		return err
	}
	if len(receipt) > maxProviderReceiptJSONBytes {
		return fmt.Errorf("provider receipt JSON exceeds %d bytes", maxProviderReceiptJSONBytes)
	}
	if len(value.Warnings) > maxRenditionWarnings {
		return fmt.Errorf("rendition build has more than %d warnings", maxRenditionWarnings)
	}
	for _, warning := range value.Warnings {
		if err := validateCatalogUTF8(warning, maxCatalogWarningBytes, "rendition warning", true); err != nil {
			return err
		}
	}
	warningsJSON, err := json.Marshal(value.Warnings, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("encoding rendition warnings: %w", err)
	}
	if len(warningsJSON) > maxWarningsJSONBytes {
		return fmt.Errorf("rendition warnings JSON exceeds %d bytes", maxWarningsJSONBytes)
	}
	switch value.Completeness {
	case document.EvidenceComplete, document.EvidencePartial, document.EvidenceDegradedProvenance:
	default:
		return errors.New("invalid rendition completeness")
	}
	return corestore.CheckMetadataTime("rendition build completed_at", value.CompletedAt)
}

func ValidateMetadataRenditionArtifact(value MetadataRenditionArtifact) error {
	if value.Type != MetadataRenditionArtifactType || value.Size < 0 ||
		value.State != RenditionArtifactVerified {
		return errors.New("invalid rendition artifact record")
	}
	if err := validateCatalogUTF8(
		value.ArtifactID, MaxCatalogIdentifierBytes, "rendition artifact ID", false,
	); err != nil {
		return err
	}
	if err := validateCatalogUTF8(value.Role, 64, "rendition artifact role", false); err != nil {
		return err
	}
	if !ValidCapturedArtifactRole(value.Role) {
		return fmt.Errorf("rendition artifact role %q is unknown", value.Role)
	}
	if err := ValidateCatalogSHA256(value.BuildID, "rendition artifact build ID"); err != nil {
		return err
	}
	if err := ValidateCatalogSHA256(value.BlobHash, "rendition artifact blob hash"); err != nil {
		return err
	}
	if value.Checksum != value.BlobHash {
		return errors.New("rendition artifact checksum disagrees with blob hash")
	}
	return nil
}

func ValidateMetadataRenditionUnit(value MetadataRenditionUnit) error {
	if value.Type != MetadataRenditionUnitType || value.Order < 0 || value.Order >= maxRenditionUnits {
		return errors.New("invalid rendition unit record")
	}
	if err := validateCatalogUTF8(value.UnitID, MaxCatalogIdentifierBytes, "rendition unit ID", false); err != nil {
		return err
	}
	if err := validateCatalogUTF8(
		value.EvidenceUnitID, MaxCatalogIdentifierBytes, "rendition evidence unit ID", false,
	); err != nil {
		return err
	}
	if err := ValidateCatalogSHA256(value.BuildID, "rendition unit build ID"); err != nil {
		return err
	}
	if err := ValidateCatalogSHA256(value.Checksum, "rendition unit checksum"); err != nil {
		return err
	}
	if len(value.HeadingPath) > maxRenditionHeadingDepth {
		return fmt.Errorf("rendition unit has more than %d headings", maxRenditionHeadingDepth)
	}
	for _, heading := range value.HeadingPath {
		if err := validateCatalogHeading(heading); err != nil {
			return err
		}
	}
	if err := validateCatalogLocatorV1(value.Locator); err != nil {
		return err
	}
	headingJSON, err := json.Marshal(value.HeadingPath, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("encoding rendition heading path: %w", err)
	}
	if len(headingJSON) > maxProcessingProfileJSONBytes {
		return fmt.Errorf("rendition heading path JSON exceeds %d bytes", maxProcessingProfileJSONBytes)
	}
	locatorJSON, err := json.Marshal(value.Locator, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("encoding rendition locator: %w", err)
	}
	if len(locatorJSON) > maxCatalogLocatorJSONBytes {
		return fmt.Errorf("rendition locator JSON exceeds %d bytes", maxCatalogLocatorJSONBytes)
	}
	return nil
}

func ValidateMetadataRenditionSegment(value MetadataRenditionSegment) error {
	if value.Type != MetadataRenditionSegmentType || value.Order < 0 ||
		value.Order >= maxRenditionLexicalSegments || value.CharStart < 0 ||
		value.CharEnd < value.CharStart || value.CharEnd-value.CharStart != utf8.RuneCountInString(value.Text) ||
		!utf8.ValidString(value.Text) {
		return errors.New("invalid rendition lexical segment record")
	}
	if err := validateCatalogUTF8(
		value.SegmentID, MaxCatalogIdentifierBytes, "rendition lexical segment ID", false,
	); err != nil {
		return err
	}
	if err := validateCatalogUTF8(
		value.UnitID, MaxCatalogIdentifierBytes, "rendition lexical unit ID", false,
	); err != nil {
		return err
	}
	if err := validateCatalogUTF8(
		value.Text, maxLexicalSegmentTextBytes, "rendition lexical segment text", true,
	); err != nil {
		return err
	}
	if utf8.RuneCountInString(value.Text) > MaxLexicalSegmentRunes {
		return fmt.Errorf("rendition lexical segment text exceeds %d runes", MaxLexicalSegmentRunes)
	}
	if err := ValidateCatalogSHA256(value.BuildID, "rendition lexical segment build ID"); err != nil {
		return err
	}
	return ValidateCatalogSHA256(value.Checksum, "rendition lexical segment checksum")
}

func ValidateMetadataRenditionAttachment(value MetadataRenditionAttachment) error {
	if value.Type != MetadataRenditionAttachType {
		return errors.New("invalid rendition attachment record")
	}
	if err := validateCatalogUTF8(
		value.TrustBoundary, maxCatalogTrustBoundaryBytes, "rendition attachment trust boundary", false,
	); err != nil {
		return err
	}
	for name, field := range map[string]string{
		"attachment ID": value.AttachmentID, "build ID": value.BuildID,
		"processing profile fingerprint":   value.ProcessingProfileFingerprint,
		"retention disclosure fingerprint": value.RetentionDisclosureFingerprint,
		"attachment policy fingerprint":    value.AttachmentPolicyFingerprint,
		"consent fingerprint":              value.ConsentFingerprint,
		"rendition disclosure fingerprint": value.RenditionDisclosureFingerprint,
	} {
		if err := ValidateCatalogSHA256(field, name); err != nil {
			return err
		}
	}
	if err := corestore.ValidateUUIDv4(value.VaultID); err != nil {
		return err
	}
	if err := corestore.ValidateUUIDv4(value.ContentVersionID); err != nil {
		return err
	}
	return corestore.CheckMetadataTime("rendition attachment attached_at", value.AttachedAt)
}

// ValidateProcessingBlobReferences rejects derivative rows that name bytes
// the blob catalog no longer records. Foreign keys enforce this on a normal
// connection; the check also covers databases edited with foreign keys off.
func ValidateProcessingBlobReferences(ctx context.Context, tx corestore.MetadataQuerier) error {
	for _, reference := range corestore.BlobRootReferences {
		if reference.Table == "content_versions" {
			continue
		}
		var dangling bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM `+reference.Table+` r LEFT JOIN blobs b ON b.hash=r.`+reference.Column+`
			WHERE r.`+reference.Column+` IS NOT NULL AND b.hash IS NULL`+reference.ConditionSQL()+`)`).Scan(&dangling); err != nil {
			return fmt.Errorf("validating %s blob references: %w", reference.Table, err)
		}
		if dangling {
			return fmt.Errorf("%s references missing blob authority", reference.Table)
		}
	}
	return nil
}

func ValidateRenditionJobExecutionProfiles(ctx context.Context, query corestore.MetadataQuerier) (retErr error) {
	rows, err := query.QueryContext(ctx, `
		SELECT DISTINCT j.job_id,j.execution_identity_json,
		       j.captured_artifact_policy_json,p.canonical_profile
		FROM rendition_jobs j
		JOIN rendition_job_waiters w ON w.job_id=j.job_id
		JOIN processing_profiles p ON p.profile_fingerprint=w.profile_fingerprint
		ORDER BY j.job_id,p.canonical_profile`)
	if err != nil {
		return fmt.Errorf("reading rendition job execution profiles: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()
	for rows.Next() {
		var jobID, identityJSON, policyJSON, profileJSON string
		if err := rows.Scan(&jobID, &identityJSON, &policyJSON, &profileJSON); err != nil {
			return fmt.Errorf("reading rendition job execution profile: %w", err)
		}
		identity, err := document.ParseRenditionExecutionIdentityV1([]byte(identityJSON))
		if err != nil {
			return fmt.Errorf("rendition job %s execution identity: %w", jobID, err)
		}
		var profile document.ProcessingProfileV1
		if err := json.Unmarshal(
			[]byte(profileJSON), &profile, json.RejectUnknownMembers(true)); err != nil {
			return fmt.Errorf("rendition job %s execution profile: %w", jobID, err)
		}
		if err := document.ValidateRenditionExecutionProfileV1(identity, profile); err != nil {
			return fmt.Errorf("rendition job %s execution profile: %w", jobID, err)
		}
		policy, err := NormalizeCapturedArtifactPolicyV1(jsontext.Value(policyJSON))
		if err != nil {
			return fmt.Errorf("rendition job %s captured artifact policy: %w", jobID, err)
		}
		if err := ValidateCapturedArtifactPolicyForProfile(policy, profile); err != nil {
			return fmt.Errorf("rendition job %s captured artifact policy: %w", jobID, err)
		}
	}
	return rows.Err()
}

func ValidateProcessingConsentState(ctx context.Context, tx corestore.MetadataQuerier) error {
	var currentCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM current_processing_incarnation`).Scan(
		&currentCount); err != nil {
		return fmt.Errorf("validating current processing incarnation: %w", err)
	}
	if currentCount != 1 {
		return fmt.Errorf("current processing incarnation has %d rows", currentCount)
	}

	if err := validateProcessingIncarnations(ctx, tx); err != nil {
		return err
	}
	if err := ProcessingConsentRevocationMetadata.ValidateRows(ctx, tx); err != nil {
		return err
	}
	if err := ProcessingConsentGrantMetadata.ValidateRows(ctx, tx); err != nil {
		return err
	}

	var invalid bool
	checks := []struct {
		name  string
		query string
	}{
		{"processing consent belongs to another vault", `
			SELECT EXISTS(
			  SELECT 1 FROM processing_consent_grants
			  WHERE vault_uid != (SELECT vault_uid FROM vault_metadata WHERE singleton=1)
			  UNION ALL
			  SELECT 1 FROM processing_consent_revocations
			  WHERE vault_uid != (SELECT vault_uid FROM vault_metadata WHERE singleton=1)
			)`},
		{"processing consent revocation fence is not contiguous", `
			SELECT EXISTS(
			  SELECT 1 FROM processing_consent_revocations
			  GROUP BY vault_uid,incarnation_id,principal,scope
			  HAVING MIN(fence) != 1 OR MAX(fence) != COUNT(*)
			)`},
		{"processing consent grant has an impossible revocation fence", `
			SELECT EXISTS(
			  SELECT 1 FROM processing_consent_grants g
			  WHERE g.revocation_fence > COALESCE((
			    SELECT MAX(r.fence) FROM processing_consent_revocations r
			    WHERE r.vault_uid=g.vault_uid AND r.incarnation_id=g.incarnation_id
			      AND r.principal=g.principal AND r.scope=g.scope
			  ),0)
			)`},
	}
	for _, check := range checks {
		if err := tx.QueryRowContext(ctx, check.query).Scan(&invalid); err != nil {
			return fmt.Errorf("validating processing consent (%s): %w", check.name, err)
		}
		if invalid {
			return errors.New(check.name)
		}
	}
	return nil
}

func validateProcessingIncarnations(ctx context.Context, tx corestore.MetadataQuerier) error {
	incarnations, err := tx.QueryContext(ctx, `
		SELECT incarnation_id,created_at FROM processing_incarnations ORDER BY incarnation_id`)
	if err != nil {
		return fmt.Errorf("validating processing incarnations: %w", err)
	}
	defer func() { _ = incarnations.Close() }()
	for incarnations.Next() {
		value := MetadataProcessingIncarnation{Type: MetadataProcessingIncarnationType}
		if err := incarnations.Scan(&value.ID, &value.CreatedAt); err != nil {
			return err
		}
		if err := ValidateMetadataProcessingIncarnation(value); err != nil {
			return err
		}
	}
	return vaultrecord.RowsError("processing incarnation", incarnations.Err())
}

func ValidateCurrentRenditionRootState(ctx context.Context, tx corestore.MetadataQuerier) (_ error) {
	activeJobBuildRoots := make(map[string]bool)
	activeJobGenerationRoots := make(map[string]bool)
	rows, err := tx.QueryContext(ctx, `
		SELECT root_id,root_kind,target_kind,target_id,fencing_token,recorded_at,
		       COALESCE(expires_at,''),active,released_at
		FROM current_rendition_roots ORDER BY root_id`)
	if err != nil {
		return fmt.Errorf("reading current rendition root state: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var activeRoots []CurrentRenditionRoot
	for rows.Next() {
		var root CurrentRenditionRoot
		var active bool
		var released sql.NullString
		if err := rows.Scan(&root.ID, &root.Kind, &root.TargetKind, &root.TargetID,
			&root.FencingToken, &root.RecordedAt, &root.ExpiresAt, &active, &released); err != nil {
			return fmt.Errorf("scanning current rendition root state: %w", err)
		}
		if err := ValidateCurrentRenditionRoot(root); err != nil {
			return fmt.Errorf("invalid current rendition root %s: %w", root.ID, err)
		}
		if active == released.Valid {
			return fmt.Errorf("current rendition root %s active state is inconsistent", root.ID)
		}
		if released.Valid {
			if err := corestore.CheckMetadataTime("current rendition root released_at", released.String); err != nil {
				return err
			}
		}
		if active {
			activeRoots = append(activeRoots, root)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, root := range activeRoots {
		var present bool
		switch root.TargetKind {
		case RenditionRootBuild:
			err = tx.QueryRowContext(ctx,
				`SELECT EXISTS(SELECT 1 FROM rendition_builds WHERE build_id=$1)`, root.TargetID,
			).Scan(&present)
		case RenditionRootLexicalGeneration:
			err = tx.QueryRowContext(ctx, `SELECT EXISTS(
				SELECT 1 FROM rendition_lexical_generations WHERE generation_id=$1
			)`, root.TargetID).Scan(&present)
		case RenditionRootEmbeddingSet:
			err = tx.QueryRowContext(ctx, `SELECT EXISTS(
				SELECT 1 FROM embedding_sets WHERE embedding_set_id=$1
			)`, root.TargetID).Scan(&present)
		case RenditionRootEmbeddingGeneration:
			err = tx.QueryRowContext(ctx, `SELECT EXISTS(
				SELECT 1 FROM embedding_input_generations WHERE generation_id=$1
			)`, root.TargetID).Scan(&present)
		case RenditionRootEmbeddingVectorSet:
			err = tx.QueryRowContext(ctx, `SELECT EXISTS(
				SELECT 1 FROM embedding_vector_sets WHERE vector_set_id=$1
			)`, root.TargetID).Scan(&present)
		case RenditionRootEmbeddingPayload:
			err = tx.QueryRowContext(ctx, `SELECT EXISTS(
				SELECT 1 FROM embedding_vector_sets WHERE payload_blob_hash=$1
			)`, root.TargetID).Scan(&present)
		}
		if err != nil {
			return fmt.Errorf("validating current rendition root %s target: %w", root.ID, err)
		}
		if !present {
			return fmt.Errorf("current rendition root %s target %s is missing", root.ID, root.TargetID)
		}
		if root.Kind == RenditionRootJob {
			prefix := "rendition_job_build_"
			if root.TargetKind == RenditionRootLexicalGeneration {
				prefix = "rendition_job_generation_"
			}
			jobID := strings.TrimPrefix(root.ID, prefix)
			if jobID == root.ID {
				return fmt.Errorf("current rendition job root %s has invalid identity", root.ID)
			}
			var epoch int64
			var generationID sql.NullString
			if err := tx.QueryRowContext(ctx,
				`SELECT claim_epoch,lexical_generation_id FROM rendition_jobs WHERE job_id=$1`, jobID,
			).Scan(&epoch, &generationID); err != nil {
				return fmt.Errorf("current rendition job root %s has no job authority: %w", root.ID, err)
			}
			if root.FencingToken != epoch {
				return fmt.Errorf("current rendition job root %s fencing token is invalid", root.ID)
			}
			switch root.TargetKind {
			case RenditionRootBuild:
				if root.TargetID != jobID {
					return fmt.Errorf("current rendition job root %s does not match the job build", root.ID)
				}
				activeJobBuildRoots[jobID] = true
			case RenditionRootLexicalGeneration:
				if !generationID.Valid || root.TargetID != generationID.String {
					return fmt.Errorf(
						"current rendition job root %s does not match the job lexical generation", root.ID)
				}
				activeJobGenerationRoots[jobID] = true
			default:
				return fmt.Errorf("current rendition job root %s has invalid target kind %s", root.ID, root.TargetKind)
			}
		}
	}
	jobs, err := tx.QueryContext(ctx, `
		SELECT job_id,phase FROM rendition_jobs
		WHERE phase IN ('build_staged','generation_staged') ORDER BY job_id`)
	if err != nil {
		return fmt.Errorf("reading staged rendition jobs: %w", err)
	}
	defer func() { _ = jobs.Close() }()
	for jobs.Next() {
		var jobID string
		var phase RenditionJobPhase
		if err := jobs.Scan(&jobID, &phase); err != nil {
			return fmt.Errorf("scanning staged rendition job: %w", err)
		}
		if !activeJobBuildRoots[jobID] {
			return errors.New("rendition job staged build root is missing")
		}
		if phase == RenditionPhaseGenerationStaged && !activeJobGenerationRoots[jobID] {
			return errors.New("rendition job staged generation root is missing")
		}
	}
	if err := vaultrecord.RowsError("staged rendition job", jobs.Err()); err != nil {
		return err
	}
	return DerivativePurgeSuppressionMetadata.ValidateRows(ctx, tx)
}

func requireCanonicalProcessingJSON(raw jsontext.Value, subject string) (jsontext.Value, error) {
	canonical, err := corestore.CanonicalCatalogJSON(raw, subject)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(raw, canonical) {
		return nil, fmt.Errorf("%s JSON is not canonical", subject)
	}
	return canonical, nil
}

func LoadProcessingMetadataIDs(
	ctx context.Context, tx corestore.MetadataQuerier, subject, query string,
) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("validating %ss: %w", subject, err)
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scanning %s identity: %w", subject, err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating %s identities: %w", subject, err)
	}
	return ids, nil
}
