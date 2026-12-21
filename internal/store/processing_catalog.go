package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"go.kenn.io/docbank/document"
	"golang.org/x/text/unicode/norm"
)

const (
	maxRenditionArtifacts          = 1024
	maxRenditionUnits              = 100_000
	maxRenditionLexicalSegments    = 1_000_000
	maxRenditionWarnings           = 256
	maxRenditionHeadingDepth       = 64
	maxCatalogIdentifierBytes      = 1 << 10
	maxCatalogTrustBoundaryBytes   = 1 << 10
	maxCatalogProviderOpBytes      = 4 << 10
	maxCatalogWarningBytes         = 4 << 10
	maxCatalogHeadingBytes         = 4 << 10
	maxCatalogLocatorJSONBytes     = 8 << 10
	maxCapturedArtifactPolicyBytes = 64 << 10
	maxProcessingProfileJSONBytes  = 1 << 20
	maxProviderReceiptJSONBytes    = 1 << 20
	maxLexicalSegmentRunes         = 1 << 20
	maxLexicalSegmentTextBytes     = 4 * maxLexicalSegmentRunes
	maxWarningsJSONBytes           = 2 << 20
	maxCatalogJSONBytes            = 2 << 20
	maxCatalogLocatorCoordinate    = int64(1_000_000_000_000_000)
)

const (
	catalogArtifactNormalizedEvidence = "normalized_evidence"
	catalogArtifactSanitizedMarkdown  = "sanitized_markdown"
)

var persistedRenditionArtifactRoles = []string{
	catalogArtifactNormalizedEvidence,
	catalogArtifactSanitizedMarkdown,
	string(document.EvidenceArtifactImage),
	string(document.EvidenceArtifactMarkdown),
	string(document.EvidenceArtifactStructured),
	string(document.EvidenceArtifactTranscript),
	string(document.EvidenceArtifactPDF),
}

// PersistedRenditionArtifactRoles returns the recognized rendition roles in
// their stable backup order.
func PersistedRenditionArtifactRoles() []string {
	return slices.Clone(persistedRenditionArtifactRoles)
}

type capturedArtifactPolicyV1 struct {
	Roles   []capturedArtifactRoleV1 `json:"roles"`
	Version int                      `json:"version"`
}

type capturedArtifactPolicyWireV1 struct {
	Roles   []jsontext.Value `json:"roles"`
	Version int              `json:"version"`
}

type capturedArtifactRoleV1 struct {
	MaxCount int    `json:"max_count"`
	MinCount int    `json:"min_count"`
	Role     string `json:"role"`
}

type normalizedCapturedArtifactPolicyV1 struct {
	canonical     jsontext.Value
	cardinalities map[string]capturedArtifactRoleV1
}

func (policy normalizedCapturedArtifactPolicyV1) retainedRoles() []string {
	roles := make([]string, 0, len(policy.cardinalities))
	for role, cardinality := range policy.cardinalities {
		if cardinality.MaxCount > 0 {
			roles = append(roles, role)
		}
	}
	sort.Strings(roles)
	return roles
}

// RenditionArtifactState records whether retained derivative bytes were
// validated before their immutable build aggregate was staged.
type RenditionArtifactState string

const (
	// RenditionArtifactPending is never publishable and exists for callers to
	// describe an incomplete staging candidate.
	RenditionArtifactPending RenditionArtifactState = "pending"
	// RenditionArtifactVerified is the only state admitted to immutable
	// rendition build authority.
	RenditionArtifactVerified RenditionArtifactState = "verified"
)

// ProcessingProfileRecord is one canonical, non-secret processing policy and
// the component fingerprints derived by document.CanonicalProfile.
type ProcessingProfileRecord struct {
	Fingerprint                    string
	CanonicalProfile               jsontext.Value
	RenditionRequestFingerprint    string
	EvidenceLexicalFingerprint     string
	RetentionDisclosureFingerprint string
	AttachmentPolicyFingerprint    string
	ConsentFingerprint             string
	RenditionDisclosureFingerprint string
	TrustBoundary                  string
}

// RenditionArtifactRecord binds one verified derivative blob to a completed
// rendition build. Checksum identifies the exact logical blob bytes.
type RenditionArtifactRecord struct {
	ID       string
	Role     string
	BlobHash string
	MD5      string
	Size     int64
	Checksum string
	State    RenditionArtifactState
}

// RenditionUnitRecord preserves one immutable normalized unit reference. Text
// payload authority remains in cataloged derivative blobs and lexical rows.
type RenditionUnitRecord struct {
	ID             string
	EvidenceUnitID string
	Order          int
	Checksum       string
	HeadingPath    []string
	Locator        document.EvidenceLocatorV1
}

// RenditionLexicalSegmentRecord is one model-independent lexical projection
// over a normalized rendition unit.
type RenditionLexicalSegmentRecord struct {
	ID        string
	UnitID    string
	Order     int
	CharStart int
	CharEnd   int
	Checksum  string
	Text      string
}

// RenditionBuildRecord is one completed, immutable vault-local rendition
// aggregate. Mutable attempts, leases, jobs, and embedding bindings are not
// represented here and therefore cannot affect build identity.
type RenditionBuildRecord struct {
	ID                                string
	VaultID                           string
	SourceSHA256                      string
	RenditionRequestFingerprint       string
	EvidenceLexicalFingerprint        string
	CapturedArtifactPolicyFingerprint string
	CapturedArtifactPolicy            jsontext.Value
	AuthorizationChecksum             string
	ProviderOperationID               string
	ProviderReceipt                   jsontext.Value
	EvidenceChecksum                  string
	RenditionChecksum                 string
	MarkdownChecksum                  string
	Completeness                      document.EvidenceCompleteness
	PartialSuccess                    bool
	Truncated                         bool
	Warnings                          []string
	CompletedAt                       string
	DeclaredArtifactCount             int
	Artifacts                         []RenditionArtifactRecord
	Units                             []RenditionUnitRecord
	LexicalSegments                   []RenditionLexicalSegmentRecord
}

// RenditionAttachmentID computes an attachment identity from a stable publication
// identity and its retained version/profile scope. Queued producers pass their
// job ID; the local email producer passes its immutable body build ID.
// It does not validate or authorize a publication.
func RenditionAttachmentID(publicationID, contentVersionID, profileFingerprint string) string {
	return renditionScopedID("attachment", publicationID, contentVersionID, profileFingerprint)
}

// RenditionAttachmentRecord grants one content version authority to reuse a
// completed vault-local build under one complete processing profile identity.
type RenditionAttachmentRecord struct {
	ID               string
	VaultID          string
	ContentVersionID string
	BuildID          string
	Profile          ProcessingProfileRecord
	AttachedAt       string
}

// RenditionHeadRecord identifies the attachment visible at one exact content
// version and processing profile key.
type RenditionHeadRecord struct {
	ContentVersionID             string
	ProcessingProfileFingerprint string
	AttachmentID                 string
	PublishedAt                  string
}

// RenditionView is one active head and its exact immutable attachment/build
// authority, read from one SQLite snapshot.
type RenditionView struct {
	Head       RenditionHeadRecord
	Attachment RenditionAttachmentRecord
	Build      RenditionBuildRecord
}

// ValidateProcessingProfileRecord applies the complete canonical profile
// contract without mutating catalog state.
func ValidateProcessingProfileRecord(record ProcessingProfileRecord) error {
	_, err := normalizeProcessingProfileRecord(record)
	return err
}

// ValidateRenditionBuildRecord applies the complete immutable build and
// captured-artifact contract without requiring physical blob authority.
func ValidateRenditionBuildRecord(record RenditionBuildRecord) error {
	_, err := normalizeRenditionBuildRecord(record)
	return err
}

// RenditionBuild returns one completed immutable build, including a dormant
// build that has no attachment or serving head. Reading a build grants no
// publication authority.
func (s *Store) RenditionBuild(ctx context.Context, buildID string) (_ RenditionBuildRecord, retErr error) {
	defer func() { retErr = preserveCanceledDBError(ctx, retErr) }()
	if err := validateCatalogSHA256(buildID, "rendition build ID"); err != nil {
		return RenditionBuildRecord{}, fmt.Errorf("rendition build %q: %w", buildID, ErrNotFound)
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return RenditionBuildRecord{}, fmt.Errorf("starting rendition build snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	record, err := loadRenditionBuild(ctx, tx, buildID)
	if err != nil {
		return RenditionBuildRecord{}, fmt.Errorf("reading rendition build %s: %w", buildID, err)
	}
	if record.VaultID != s.vaultID {
		return RenditionBuildRecord{}, fmt.Errorf(
			"rendition build %s belongs to vault %q, not store vault %q",
			buildID, record.VaultID, s.vaultID,
		)
	}
	if err := tx.Commit(); err != nil {
		return RenditionBuildRecord{}, fmt.Errorf("closing rendition build snapshot: %w", err)
	}
	return record, nil
}

// StageRenditionBuild inserts or exactly reuses one completed immutable build.
// No head can reach it until a separately authorized attachment is published.
func (s *Store) StageRenditionBuild(ctx context.Context, record RenditionBuildRecord) error {
	normalized, err := normalizeRenditionBuildRecord(record)
	if err != nil {
		return fmt.Errorf("staging rendition build: %w", err)
	}
	if normalized.VaultID != s.vaultID {
		return fmt.Errorf("staging rendition build: vault %q does not match store vault %q",
			normalized.VaultID, s.vaultID)
	}
	return s.withStorageTx(ctx, func(tx *sql.Tx) error {
		return stageRenditionBuildTx(ctx, tx, normalized, s.postgresSchema != "")
	})
}

// StageRenditionBuildWithRoot atomically records a complete immutable build
// and the exact fenced authority that protects it from concurrent maintenance.
func (s *Store) StageRenditionBuildWithRoot(
	ctx context.Context, record RenditionBuildRecord, root CurrentRenditionRoot,
) error {
	normalized, err := normalizeRenditionBuildRecord(record)
	if err != nil {
		return fmt.Errorf("staging rooted rendition build: %w", err)
	}
	if normalized.VaultID != s.vaultID {
		return fmt.Errorf("staging rooted rendition build: vault %q does not match store vault %q",
			normalized.VaultID, s.vaultID)
	}
	if err := validateCurrentRenditionRoot(root); err != nil {
		return err
	}
	if root.TargetKind != RenditionRootBuild || root.TargetID != normalized.ID {
		return errors.New("rooted rendition build requires a root for the staged build")
	}
	return s.withStorageTx(ctx, func(tx *sql.Tx) error {
		if err := stageRenditionBuildTx(ctx, tx, normalized, s.postgresSchema != ""); err != nil {
			return err
		}
		return putCurrentRenditionRootTx(ctx, tx, root, s.postgresSchema != "")
	})
}

func stageRenditionBuildTx(
	ctx context.Context, tx *sql.Tx, normalized RenditionBuildRecord,
	postgres bool,
) error {
	suppressed, err := derivativeBuildSuppressedTx(
		ctx, tx, normalized.SourceSHA256, normalized.ID)
	if err != nil {
		return fmt.Errorf("checking rendition build purge suppression: %w", err)
	}
	if suppressed {
		return fmt.Errorf("rendition build %s has an active purge suppression", normalized.ID)
	}
	if err := validateRenditionBuildBlobAuthorityTx(ctx, tx, normalized); err != nil {
		return err
	}
	for _, artifact := range normalized.Artifacts {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM rendition_blob_staging WHERE blob_hash=$1`, artifact.BlobHash,
		); err != nil {
			return fmt.Errorf("committing rendition artifact blob %s: %w", artifact.BlobHash, err)
		}
	}
	result, err := tx.ExecContext(ctx, `
			INSERT INTO rendition_builds(
				build_id,vault_uid,source_sha256,rendition_request_fingerprint,
				evidence_lexical_fingerprint,captured_artifact_policy_fingerprint,
				captured_artifact_policy_json,authorization_checksum,provider_operation_id,
				provider_receipt_json,evidence_checksum,rendition_checksum,markdown_checksum,
				completeness,partial_success,truncated,warnings_json,completed_at,
				declared_artifact_count,unit_count,lexical_segment_count
		) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21) ON CONFLICT DO NOTHING`,
		normalized.ID, normalized.VaultID, normalized.SourceSHA256,
		normalized.RenditionRequestFingerprint, normalized.EvidenceLexicalFingerprint,
		normalized.CapturedArtifactPolicyFingerprint, string(normalized.CapturedArtifactPolicy),
		normalized.AuthorizationChecksum, storedString(postgres, normalized.ProviderOperationID),
		string(normalized.ProviderReceipt), normalized.EvidenceChecksum,
		normalized.RenditionChecksum, normalized.MarkdownChecksum,
		normalized.Completeness, boolInt(normalized.PartialSuccess), boolInt(normalized.Truncated),
		mustCatalogJSON(normalized.Warnings), normalized.CompletedAt,
		normalized.DeclaredArtifactCount, len(normalized.Units), len(normalized.LexicalSegments),
	)
	if err != nil {
		return fmt.Errorf("inserting rendition build %s: %w", normalized.ID, err)
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("checking rendition build %s insertion: %w", normalized.ID, err)
	}
	if inserted == 0 {
		stored, loadErr := loadRenditionBuild(ctx, tx, normalized.ID)
		if loadErr != nil {
			return loadErr
		}
		if !renditionBuildDeclarationEqual(stored, normalized) {
			return fmt.Errorf("rendition build %s names different immutable metadata", normalized.ID)
		}
		return validateRenditionBuildStateTx(ctx, tx, normalized.ID)
	}
	if err := insertRenditionBuildChildrenTx(ctx, tx, normalized, postgres); err != nil {
		return err
	}
	return validateRenditionBuildStateTx(ctx, tx, normalized.ID)
}

func renditionBuildDeclarationEqual(first, second RenditionBuildRecord) bool {
	// MD5 is hydrated from the blob checksum catalog after publication. It is
	// not part of the immutable rendition build declaration.
	clearDerivedMD5 := func(record RenditionBuildRecord) RenditionBuildRecord {
		record.Artifacts = append([]RenditionArtifactRecord(nil), record.Artifacts...)
		for index := range record.Artifacts {
			record.Artifacts[index].MD5 = ""
		}
		return record
	}
	return reflect.DeepEqual(clearDerivedMD5(first), clearDerivedMD5(second))
}

func validateRenditionArtifactRolesForProfile(
	record ProcessingProfileRecord, build RenditionBuildRecord,
) error {
	output, err := validateEmailPDFBuild(build)
	if err != nil {
		return err
	}
	var profile document.ProcessingProfileV1
	if err := json.Unmarshal(record.CanonicalProfile, &profile, json.RejectUnknownMembers(true)); err != nil {
		return fmt.Errorf("decoding attachment processing profile: %w", err)
	}
	if profile.Rendition == nil {
		return errors.New("rendition attachment profile lacks a rendition binding")
	}
	if (output != nil) != (profile.Rendition.EmailPDF != nil) {
		return ErrEmailCorrupt
	}
	requested := make(map[document.EvidenceArtifactRole]bool, len(profile.Rendition.RequestedArtifacts))
	for _, role := range profile.Rendition.RequestedArtifacts {
		requested[role] = true
	}
	for _, artifact := range build.Artifacts {
		role := document.EvidenceArtifactRole(artifact.Role)
		switch artifact.Role {
		case catalogArtifactNormalizedEvidence:
			continue
		case catalogArtifactSanitizedMarkdown:
			if profile.RetentionDisclosure.RetainSanitizedMarkdown {
				continue
			}
		case string(document.EvidenceArtifactMarkdown):
			if requested[role] && profile.RetentionDisclosure.RetainProviderMarkdown {
				continue
			}
		case string(document.EvidenceArtifactImage), string(document.EvidenceArtifactStructured),
			string(document.EvidenceArtifactTranscript), string(document.EvidenceArtifactPDF):
			if requested[role] && profile.RetentionDisclosure.RetainTypedArtifacts {
				continue
			}
		}
		return fmt.Errorf("rendition artifact role %q is forbidden by attachment profile", artifact.Role)
	}
	return nil
}

// ActiveRendition returns the active attachment and immutable build at one
// exact content-version/profile key. It does not alter legacy text serving.
func (s *Store) ActiveRendition(
	ctx context.Context, contentVersionID, processingProfileFingerprint string,
) (RenditionView, error) {
	return s.activeRenditionSnapshot(ctx, contentVersionID, processingProfileFingerprint, false)
}

// ActiveRenditionMetadata omits units and transcript text from source selection.
func (s *Store) ActiveRenditionMetadata(
	ctx context.Context, contentVersionID, profile string,
) (RenditionView, error) {
	return s.activeRenditionSnapshot(ctx, contentVersionID, profile, true)
}

func (s *Store) activeRenditionSnapshot(
	ctx context.Context, contentVersionID, processingProfileFingerprint string, metadataOnly bool,
) (_ RenditionView, retErr error) {
	defer func() { retErr = preserveCanceledDBError(ctx, retErr) }()
	if err := validateUUIDv4(contentVersionID); err != nil {
		return RenditionView{}, fmt.Errorf("active rendition content version %q: %w", contentVersionID, ErrNotFound)
	}
	if err := validateCatalogSHA256(processingProfileFingerprint, "processing profile fingerprint"); err != nil {
		return RenditionView{}, fmt.Errorf("active rendition profile %q: %w", processingProfileFingerprint, ErrNotFound)
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return RenditionView{}, fmt.Errorf("starting active rendition snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	view, err := activeRenditionView(ctx, tx, contentVersionID, processingProfileFingerprint,
		metadataOnly)
	if err != nil {
		return RenditionView{}, err
	}
	if err := tx.Commit(); err != nil {
		return RenditionView{}, fmt.Errorf("closing active rendition snapshot: %w", err)
	}
	return view, nil
}

func activeRendition(ctx context.Context, tx metadataQuerier, contentVersionID, processingProfileFingerprint string) (RenditionView, error) {
	return activeRenditionView(ctx, tx, contentVersionID, processingProfileFingerprint, false)
}

func activeRenditionView(
	ctx context.Context, tx metadataQuerier, contentVersionID, processingProfileFingerprint string,
	metadataOnly bool,
) (RenditionView, error) {
	view := RenditionView{Head: RenditionHeadRecord{
		ContentVersionID: contentVersionID, ProcessingProfileFingerprint: processingProfileFingerprint,
	}}
	err := tx.QueryRowContext(ctx, `
		SELECT attachment_id,published_at FROM rendition_heads
		WHERE content_version_id=$1 AND profile_fingerprint=$2`,
		contentVersionID, processingProfileFingerprint,
	).Scan(&view.Head.AttachmentID, &view.Head.PublishedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return RenditionView{}, ErrNotFound
	}
	if err != nil {
		return RenditionView{}, fmt.Errorf("reading active rendition head: %w", err)
	}
	view.Attachment, err = loadRenditionAttachment(ctx, tx, view.Head.AttachmentID)
	if err != nil {
		return RenditionView{}, fmt.Errorf("reading active rendition attachment: %w", err)
	}
	view.Build, err = loadRenditionBuildView(ctx, tx, view.Attachment.BuildID, metadataOnly)
	if err != nil {
		return RenditionView{}, fmt.Errorf("reading active rendition build: %w", err)
	}
	if err := validateRenditionArtifactRolesForProfile(view.Attachment.Profile, view.Build); err != nil {
		return RenditionView{}, err
	}
	return view, nil
}

// ActiveRenditionByAttachment returns an attachment only while it remains the
// active authority for its exact content-version/profile key.
func (s *Store) ActiveRenditionByAttachment(ctx context.Context, attachmentID string) (RenditionView, error) {
	if err := validateCatalogSHA256(attachmentID, "rendition attachment ID"); err != nil {
		return RenditionView{}, fmt.Errorf("active rendition attachment %q: %w", attachmentID, ErrNotFound)
	}
	var contentVersionID, profileFingerprint string
	err := s.db.QueryRowContext(ctx, `
		SELECT content_version_id,profile_fingerprint FROM rendition_attachments
		WHERE attachment_id=$1`, attachmentID).Scan(&contentVersionID, &profileFingerprint)
	if errors.Is(err, sql.ErrNoRows) {
		return RenditionView{}, ErrNotFound
	}
	if err != nil {
		return RenditionView{}, fmt.Errorf("reading active rendition attachment key: %w", err)
	}
	view, err := s.ActiveRendition(ctx, contentVersionID, profileFingerprint)
	if err != nil {
		return RenditionView{}, err
	}
	if view.Attachment.ID != attachmentID {
		return RenditionView{}, ErrNotFound
	}
	return view, nil
}

// CurrentRenditionByAttachment resolves current/live file and active rendition
// authority in one read snapshot. An optional content hash fences exact reads.
func (s *Store) CurrentRenditionByAttachment(ctx context.Context, nodeID int64, versionID, contentHash, attachmentID string) (_ Node, _ RenditionView, retErr error) {
	defer func() { retErr = preserveCanceledDBError(ctx, retErr) }()
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return Node{}, RenditionView{}, fmt.Errorf("starting rendition window snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	node, err := nodeByIDQuery(ctx, tx, nodeID)
	if err != nil {
		return Node{}, RenditionView{}, err
	}
	if node.TrashedAt != nil || node.CurrentVersionID != versionID || node.BlobHash == "" || (contentHash != "" && node.BlobHash != contentHash) {
		return Node{}, RenditionView{}, ErrNotFound
	}
	var profileFingerprint string
	err = tx.QueryRowContext(ctx, `
		SELECT profile_fingerprint FROM rendition_attachments
		WHERE attachment_id=$1 AND content_version_id=$2`, attachmentID, versionID).Scan(&profileFingerprint)
	if errors.Is(err, sql.ErrNoRows) {
		return Node{}, RenditionView{}, ErrNotFound
	}
	if err != nil {
		return Node{}, RenditionView{}, fmt.Errorf("reading active rendition attachment key: %w", err)
	}
	view, err := activeRendition(ctx, tx, versionID, profileFingerprint)
	if err != nil {
		return Node{}, RenditionView{}, err
	}
	if view.Attachment.ID != attachmentID {
		return Node{}, RenditionView{}, ErrNotFound
	}
	if err := tx.Commit(); err != nil {
		return Node{}, RenditionView{}, fmt.Errorf("closing rendition window snapshot: %w", err)
	}
	return node, view, nil
}

func normalizeProcessingProfileRecord(record ProcessingProfileRecord) (ProcessingProfileRecord, error) {
	canonical, err := canonicalCatalogJSON(record.CanonicalProfile, "processing profile")
	if err != nil {
		return ProcessingProfileRecord{}, err
	}
	if len(canonical) > maxProcessingProfileJSONBytes {
		return ProcessingProfileRecord{}, fmt.Errorf(
			"processing profile JSON exceeds %d bytes", maxProcessingProfileJSONBytes,
		)
	}
	var profile document.ProcessingProfileV1
	if err := json.Unmarshal(canonical, &profile, json.RejectUnknownMembers(true)); err != nil {
		return ProcessingProfileRecord{}, fmt.Errorf("decoding processing profile: %w", err)
	}
	wantCanonical, fingerprints, err := document.CanonicalProfile(profile)
	if err != nil {
		return ProcessingProfileRecord{}, err
	}
	if !bytes.Equal(canonical, wantCanonical) {
		return ProcessingProfileRecord{}, errors.New("processing profile JSON is not canonical")
	}
	renditionDisclosure := ""
	if profile.Rendition != nil {
		renditionDisclosure = profile.Rendition.DisclosureFingerprint
	}
	checks := []struct {
		name string
		got  string
		want string
	}{
		{"profile fingerprint", record.Fingerprint, fingerprints.Profile},
		{"rendition request fingerprint", record.RenditionRequestFingerprint, fingerprints.RenditionRequest},
		{"evidence lexical fingerprint", record.EvidenceLexicalFingerprint, fingerprints.EvidenceLexical},
		{"retention disclosure fingerprint", record.RetentionDisclosureFingerprint, fingerprints.RetentionDisclosure},
		{"attachment policy fingerprint", record.AttachmentPolicyFingerprint, profile.RetentionDisclosure.AttachmentPolicyFingerprint},
		{"consent fingerprint", record.ConsentFingerprint, profile.RetentionDisclosure.ConsentFingerprint},
		{"rendition disclosure fingerprint", record.RenditionDisclosureFingerprint, renditionDisclosure},
		{"trust boundary", record.TrustBoundary, profile.RetentionDisclosure.TrustBoundary},
	}
	for _, check := range checks {
		if check.got != check.want {
			return ProcessingProfileRecord{}, fmt.Errorf("%s does not match canonical profile", check.name)
		}
	}
	if err := validateCatalogUTF8(record.TrustBoundary, maxCatalogTrustBoundaryBytes, "trust boundary", false); err != nil {
		return ProcessingProfileRecord{}, err
	}
	record.CanonicalProfile = canonical
	return record, nil
}

func normalizeRenditionBuildRecord(record RenditionBuildRecord) (RenditionBuildRecord, error) {
	if len(record.Artifacts) > maxRenditionArtifacts {
		return RenditionBuildRecord{}, fmt.Errorf("rendition build has more than %d artifacts", maxRenditionArtifacts)
	}
	if len(record.Units) > maxRenditionUnits {
		return RenditionBuildRecord{}, fmt.Errorf("rendition build has more than %d units", maxRenditionUnits)
	}
	if len(record.LexicalSegments) > maxRenditionLexicalSegments {
		return RenditionBuildRecord{}, fmt.Errorf(
			"rendition build has more than %d lexical segments", maxRenditionLexicalSegments,
		)
	}
	for name, value := range map[string]string{
		"build ID": record.ID, "source SHA-256": record.SourceSHA256,
		"rendition request fingerprint":        record.RenditionRequestFingerprint,
		"evidence lexical fingerprint":         record.EvidenceLexicalFingerprint,
		"captured artifact policy fingerprint": record.CapturedArtifactPolicyFingerprint,
		"authorization checksum":               record.AuthorizationChecksum,
		"evidence checksum":                    record.EvidenceChecksum, "rendition checksum": record.RenditionChecksum,
		"Markdown checksum": record.MarkdownChecksum,
	} {
		if err := validateCatalogSHA256(value, name); err != nil {
			return RenditionBuildRecord{}, err
		}
	}
	if err := validateUUIDv4(record.VaultID); err != nil {
		return RenditionBuildRecord{}, fmt.Errorf("invalid build vault ID: %w", err)
	}
	if err := validateCatalogUTF8(
		record.ProviderOperationID, maxCatalogProviderOpBytes, "provider operation ID", false,
	); err != nil {
		return RenditionBuildRecord{}, err
	}
	if err := validateLegacyProviderOperationIdentity(
		record.ProviderOperationID, record.RenditionRequestFingerprint, record.EvidenceLexicalFingerprint,
	); err != nil {
		return RenditionBuildRecord{}, err
	}
	if err := validateMetadataTime("rendition build completed_at", record.CompletedAt); err != nil {
		return RenditionBuildRecord{}, err
	}
	switch record.Completeness {
	case document.EvidenceComplete, document.EvidencePartial, document.EvidenceDegradedProvenance:
	default:
		return RenditionBuildRecord{}, fmt.Errorf("invalid rendition completeness %q", record.Completeness)
	}
	capturedPolicy, err := normalizeCapturedArtifactPolicyV1(record.CapturedArtifactPolicy)
	if err != nil {
		return RenditionBuildRecord{}, err
	}
	if digestCatalogJSON(capturedPolicy.canonical) != record.CapturedArtifactPolicyFingerprint {
		return RenditionBuildRecord{}, errors.New("captured artifact policy fingerprint does not match policy JSON")
	}
	receipt, err := canonicalCatalogJSON(record.ProviderReceipt, "provider receipt")
	if err != nil {
		return RenditionBuildRecord{}, err
	}
	if len(receipt) > maxProviderReceiptJSONBytes {
		return RenditionBuildRecord{}, fmt.Errorf(
			"provider receipt JSON exceeds %d bytes", maxProviderReceiptJSONBytes,
		)
	}
	record.Warnings = append([]string{}, record.Warnings...)
	if len(record.Warnings) > maxRenditionWarnings {
		return RenditionBuildRecord{}, fmt.Errorf("rendition build has more than %d warnings", maxRenditionWarnings)
	}
	for _, warning := range record.Warnings {
		if err := validateCatalogUTF8(warning, maxCatalogWarningBytes, "rendition warning", true); err != nil {
			return RenditionBuildRecord{}, err
		}
	}
	warningsJSON, err := json.Marshal(record.Warnings, json.Deterministic(true))
	if err != nil {
		return RenditionBuildRecord{}, fmt.Errorf("encoding rendition warnings: %w", err)
	}
	if len(warningsJSON) > maxWarningsJSONBytes {
		return RenditionBuildRecord{}, fmt.Errorf("rendition warnings JSON exceeds %d bytes", maxWarningsJSONBytes)
	}
	record.CapturedArtifactPolicy = capturedPolicy.canonical
	record.ProviderReceipt = receipt
	artifacts := make([]RenditionArtifactRecord, len(record.Artifacts))
	copy(artifacts, record.Artifacts)
	record.Artifacts = artifacts
	sort.Slice(record.Artifacts, func(i, j int) bool {
		return record.Artifacts[i].ID < record.Artifacts[j].ID
	})
	units := make([]RenditionUnitRecord, len(record.Units))
	copy(units, record.Units)
	record.Units = units
	segments := make([]RenditionLexicalSegmentRecord, len(record.LexicalSegments))
	copy(segments, record.LexicalSegments)
	record.LexicalSegments = segments
	if record.DeclaredArtifactCount < 0 || record.DeclaredArtifactCount > maxRenditionArtifacts {
		return RenditionBuildRecord{}, fmt.Errorf(
			"declared artifact count must be between 0 and %d", maxRenditionArtifacts,
		)
	}
	if record.DeclaredArtifactCount != len(record.Artifacts) {
		return RenditionBuildRecord{}, fmt.Errorf("declared artifact count %d does not match %d artifact rows",
			record.DeclaredArtifactCount, len(record.Artifacts))
	}
	seenArtifacts := make(map[string]bool, len(record.Artifacts))
	artifactRoleCounts := make(map[string]int, len(capturedPolicy.cardinalities))
	for index, artifact := range record.Artifacts {
		if err := validateCatalogUTF8(
			artifact.ID, maxCatalogIdentifierBytes, fmt.Sprintf("rendition artifact %d ID", index), false,
		); err != nil {
			return RenditionBuildRecord{}, err
		}
		if err := validateCatalogUTF8(artifact.Role, 64, fmt.Sprintf("rendition artifact %d role", index), false); err != nil {
			return RenditionBuildRecord{}, err
		}
		if seenArtifacts[artifact.ID] {
			return RenditionBuildRecord{}, fmt.Errorf("rendition artifact %q is duplicated", artifact.ID)
		}
		seenArtifacts[artifact.ID] = true
		cardinality, declared := capturedPolicy.cardinalities[artifact.Role]
		if !declared {
			return RenditionBuildRecord{}, fmt.Errorf(
				"rendition artifact role %q is not declared by captured policy", artifact.Role,
			)
		}
		artifactRoleCounts[artifact.Role]++
		if artifactRoleCounts[artifact.Role] > cardinality.MaxCount {
			return RenditionBuildRecord{}, fmt.Errorf(
				"rendition artifact role %q exceeds captured policy maximum %d",
				artifact.Role, cardinality.MaxCount,
			)
		}
		if artifact.Size < 0 {
			return RenditionBuildRecord{}, fmt.Errorf("rendition artifact %q has negative size", artifact.ID)
		}
		if err := validateCatalogSHA256(artifact.BlobHash, "rendition artifact blob hash"); err != nil {
			return RenditionBuildRecord{}, err
		}
		if artifact.Checksum != artifact.BlobHash {
			return RenditionBuildRecord{}, fmt.Errorf("rendition artifact %q checksum disagrees with blob hash", artifact.ID)
		}
		if artifact.State != RenditionArtifactVerified {
			return RenditionBuildRecord{}, fmt.Errorf("rendition artifact %q is not verified", artifact.ID)
		}
	}
	for role, cardinality := range capturedPolicy.cardinalities {
		count := artifactRoleCounts[role]
		if count < cardinality.MinCount || count > cardinality.MaxCount {
			return RenditionBuildRecord{}, fmt.Errorf(
				"captured artifact role %q count %d is outside [%d,%d]",
				role, count, cardinality.MinCount, cardinality.MaxCount,
			)
		}
	}
	seenUnits := make(map[string]bool, len(record.Units))
	for index := range record.Units {
		unit := &record.Units[index]
		unit.HeadingPath = append([]string{}, unit.HeadingPath...)
		if unit.Order != index {
			return RenditionBuildRecord{}, fmt.Errorf("rendition unit %d is not in canonical order", index)
		}
		if err := validateCatalogUTF8(unit.ID, maxCatalogIdentifierBytes, "rendition unit ID", false); err != nil {
			return RenditionBuildRecord{}, err
		}
		if err := validateCatalogUTF8(
			unit.EvidenceUnitID, maxCatalogIdentifierBytes, "rendition evidence unit ID", false,
		); err != nil {
			return RenditionBuildRecord{}, err
		}
		if err := validateCatalogSHA256(unit.Checksum, "rendition unit checksum"); err != nil {
			return RenditionBuildRecord{}, err
		}
		if seenUnits[unit.ID] {
			return RenditionBuildRecord{}, fmt.Errorf("rendition unit %q is duplicated", unit.ID)
		}
		seenUnits[unit.ID] = true
		if len(unit.HeadingPath) > maxRenditionHeadingDepth {
			return RenditionBuildRecord{}, fmt.Errorf(
				"rendition unit %q has more than %d headings", unit.ID, maxRenditionHeadingDepth,
			)
		}
		for _, heading := range unit.HeadingPath {
			if err := validateCatalogHeading(heading); err != nil {
				return RenditionBuildRecord{}, err
			}
		}
		if err := validateCatalogLocatorV1(unit.Locator); err != nil {
			return RenditionBuildRecord{}, fmt.Errorf("rendition unit %q locator: %w", unit.ID, err)
		}
		locatorJSON, err := json.Marshal(unit.Locator, json.Deterministic(true))
		if err != nil {
			return RenditionBuildRecord{}, fmt.Errorf("encoding rendition locator: %w", err)
		}
		if len(locatorJSON) > maxCatalogLocatorJSONBytes {
			return RenditionBuildRecord{}, fmt.Errorf("rendition locator JSON exceeds %d bytes", maxCatalogLocatorJSONBytes)
		}
	}
	seenSegments := make(map[string]bool, len(record.LexicalSegments))
	for index, segment := range record.LexicalSegments {
		if segment.Order != index || segment.CharStart < 0 ||
			segment.CharEnd < segment.CharStart || segment.CharEnd-segment.CharStart != utf8.RuneCountInString(segment.Text) {
			return RenditionBuildRecord{}, fmt.Errorf("rendition lexical segment %d is invalid", index)
		}
		if err := validateCatalogUTF8(segment.ID, maxCatalogIdentifierBytes, "rendition lexical segment ID", false); err != nil {
			return RenditionBuildRecord{}, err
		}
		if err := validateCatalogUTF8(segment.UnitID, maxCatalogIdentifierBytes, "rendition lexical unit ID", false); err != nil {
			return RenditionBuildRecord{}, err
		}
		if err := validateCatalogUTF8(
			segment.Text, maxLexicalSegmentTextBytes, "rendition lexical segment text", true,
		); err != nil {
			return RenditionBuildRecord{}, err
		}
		if utf8.RuneCountInString(segment.Text) > maxLexicalSegmentRunes {
			return RenditionBuildRecord{}, fmt.Errorf(
				"rendition lexical segment text exceeds %d runes", maxLexicalSegmentRunes,
			)
		}
		if !seenUnits[segment.UnitID] {
			return RenditionBuildRecord{}, fmt.Errorf("rendition lexical segment %q references missing unit", segment.ID)
		}
		if seenSegments[segment.ID] {
			return RenditionBuildRecord{}, fmt.Errorf("rendition lexical segment %q is duplicated", segment.ID)
		}
		seenSegments[segment.ID] = true
		if err := validateCatalogSHA256(segment.Checksum, "rendition lexical segment checksum"); err != nil {
			return RenditionBuildRecord{}, err
		}
	}
	return record, nil
}

func validateLegacyProviderOperationIdentity(
	providerOperationID, renditionRequestFingerprint, evidenceLexicalFingerprint string,
) error {
	if providerOperationID != legacyPlainTextProvider {
		return nil
	}
	profile, err := legacyPlainTextProfile()
	if err != nil {
		return fmt.Errorf("validating legacy provider operation identity: %w", err)
	}
	if renditionRequestFingerprint != profile.RenditionRequestFingerprint ||
		evidenceLexicalFingerprint != profile.EvidenceLexicalFingerprint {
		return errors.New("provider operation ID is reserved for the legacy plain-text profile")
	}
	return nil
}

func normalizeRenditionAttachmentRecord(record RenditionAttachmentRecord) (RenditionAttachmentRecord, error) {
	for name, value := range map[string]string{"attachment ID": record.ID, "build ID": record.BuildID} {
		if err := validateCatalogSHA256(value, name); err != nil {
			return RenditionAttachmentRecord{}, err
		}
	}
	if err := validateUUIDv4(record.VaultID); err != nil {
		return RenditionAttachmentRecord{}, fmt.Errorf("invalid attachment vault ID: %w", err)
	}
	if err := validateUUIDv4(record.ContentVersionID); err != nil {
		return RenditionAttachmentRecord{}, fmt.Errorf("invalid attachment content version ID: %w", err)
	}
	if err := validateMetadataTime("rendition attachment attached_at", record.AttachedAt); err != nil {
		return RenditionAttachmentRecord{}, err
	}
	profile, err := normalizeProcessingProfileRecord(record.Profile)
	if err != nil {
		return RenditionAttachmentRecord{}, err
	}
	record.Profile = profile
	return record, nil
}

func validateRenditionHeadRecord(record RenditionHeadRecord) error {
	if err := validateUUIDv4(record.ContentVersionID); err != nil {
		return fmt.Errorf("invalid head content version ID: %w", err)
	}
	if err := validateCatalogSHA256(record.ProcessingProfileFingerprint, "head processing profile fingerprint"); err != nil {
		return err
	}
	if err := validateCatalogSHA256(record.AttachmentID, "head attachment ID"); err != nil {
		return err
	}
	return validateMetadataTime("rendition head published_at", record.PublishedAt)
}

func ensureProcessingProfileTx(ctx context.Context, tx *sql.Tx, record ProcessingProfileRecord, postgres bool) error {
	extraColumns, extraValues := "", ""
	args := []any{record.Fingerprint, string(record.CanonicalProfile), record.RenditionRequestFingerprint, record.EvidenceLexicalFingerprint, record.RetentionDisclosureFingerprint, record.AttachmentPolicyFingerprint, record.ConsentFingerprint, record.RenditionDisclosureFingerprint, storedString(postgres, record.TrustBoundary)}
	if postgres {
		bindings, err := processingProfileBindingsJSON(record.CanonicalProfile)
		if err != nil {
			return err
		}
		extraColumns, extraValues = ",embedding_bindings_json", ",$10"
		args = append(args, bindings)
	}
	result, err := tx.ExecContext(ctx, `
		INSERT INTO processing_profiles(
			profile_fingerprint,canonical_profile,rendition_request_fingerprint,
			evidence_lexical_fingerprint,retention_disclosure_fingerprint,
			attachment_policy_fingerprint,consent_fingerprint,
			rendition_disclosure_fingerprint,trust_boundary`+extraColumns+`
		) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9`+extraValues+`) ON CONFLICT DO NOTHING`, args...)
	if err != nil {
		return fmt.Errorf("inserting processing profile %s: %w", record.Fingerprint, err)
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("checking processing profile %s insertion: %w", record.Fingerprint, err)
	}
	if inserted != 0 {
		return nil
	}
	stored, err := loadProcessingProfile(ctx, tx, record.Fingerprint)
	if err != nil {
		return fmt.Errorf("reading processing profile %s: %w", record.Fingerprint, err)
	}
	if !reflect.DeepEqual(stored, record) {
		return fmt.Errorf("processing profile %s names different immutable metadata", record.Fingerprint)
	}
	return nil
}

func insertRenditionBuildChildrenTx(ctx context.Context, tx *sql.Tx, record RenditionBuildRecord, postgres bool) error {
	for _, artifact := range record.Artifacts {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO rendition_artifacts(build_id,artifact_id,role,blob_hash,size,checksum)
			VALUES($1,$2,$3,$4,$5,$6)`, record.ID, storedString(postgres, artifact.ID), artifact.Role, artifact.BlobHash,
			artifact.Size, artifact.Checksum); err != nil {
			return fmt.Errorf("inserting rendition artifact %s: %w", artifact.ID, err)
		}
	}
	for _, unit := range record.Units {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO rendition_units(
				build_id,unit_id,evidence_unit_id,unit_order,checksum,heading_path_json,locator_json
			) VALUES($1,$2,$3,$4,$5,$6,$7)`, record.ID, storedString(postgres, unit.ID), storedString(postgres, unit.EvidenceUnitID), unit.Order,
			unit.Checksum, mustCatalogJSON(unit.HeadingPath), mustCatalogJSON(unit.Locator)); err != nil {
			return fmt.Errorf("inserting rendition unit %s: %w", unit.ID, err)
		}
	}
	for _, segment := range record.LexicalSegments {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO rendition_lexical_segments(
				build_id,segment_id,unit_id,segment_order,char_start,char_end,checksum,text
			) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, record.ID, storedString(postgres, segment.ID), storedString(postgres, segment.UnitID), segment.Order,
			segment.CharStart, segment.CharEnd, segment.Checksum, storedString(postgres, segment.Text)); err != nil {
			return fmt.Errorf("inserting rendition lexical segment %s: %w", segment.ID, err)
		}
	}
	return nil
}

func validateRenditionBuildBlobAuthorityTx(
	ctx context.Context, tx *sql.Tx, record RenditionBuildRecord,
) error {
	var sourceSize int64
	if err := tx.QueryRowContext(ctx, `SELECT size FROM blobs WHERE hash=$1`, record.SourceSHA256).Scan(&sourceSize); errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("rendition source blob %s: %w", record.SourceSHA256, ErrNotFound)
	} else if err != nil {
		return fmt.Errorf("reading rendition source blob %s: %w", record.SourceSHA256, err)
	}
	if _, err := requirePhysicalAuthorityTx(ctx, tx, record.SourceSHA256); err != nil {
		return fmt.Errorf("validating rendition source blob %s: %w", record.SourceSHA256, err)
	}
	for _, artifact := range record.Artifacts {
		var size int64
		if err := tx.QueryRowContext(ctx, `SELECT size FROM blobs WHERE hash=$1`, artifact.BlobHash).Scan(&size); errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("rendition artifact blob %s: %w", artifact.BlobHash, ErrNotFound)
		} else if err != nil {
			return fmt.Errorf("reading rendition artifact blob %s: %w", artifact.BlobHash, err)
		}
		if size != artifact.Size {
			return fmt.Errorf("rendition artifact %s size %d disagrees with blob size %d", artifact.ID, artifact.Size, size)
		}
		if _, err := requirePhysicalAuthorityTx(ctx, tx, artifact.BlobHash); err != nil {
			return fmt.Errorf("validating rendition artifact blob %s: %w", artifact.BlobHash, err)
		}
	}
	return nil
}

func validateRenditionBuildStateTx(ctx context.Context, tx metadataQuerier, buildID string) error {
	var declaredArtifacts, declaredUnits, declaredSegments int
	var artifacts, validArtifacts, units, segments int
	err := tx.QueryRowContext(ctx, `
		SELECT b.declared_artifact_count,b.unit_count,b.lexical_segment_count,
		       (SELECT COUNT(*) FROM rendition_artifacts a WHERE a.build_id=b.build_id),
		       (SELECT COUNT(*) FROM rendition_artifacts a
		          JOIN blobs blob ON blob.hash=a.blob_hash AND blob.size=a.size
		        WHERE a.build_id=b.build_id AND a.checksum=a.blob_hash),
		       (SELECT COUNT(*) FROM rendition_units u WHERE u.build_id=b.build_id),
		       (SELECT COUNT(*) FROM rendition_lexical_segments l WHERE l.build_id=b.build_id)
		FROM rendition_builds b WHERE b.build_id=$1`, buildID,
	).Scan(&declaredArtifacts, &declaredUnits, &declaredSegments,
		&artifacts, &validArtifacts, &units, &segments)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("rendition build %s: %w", buildID, ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("validating rendition build %s: %w", buildID, err)
	}
	if artifacts != declaredArtifacts || validArtifacts != declaredArtifacts {
		return fmt.Errorf("rendition build %s artifact membership is incomplete or unverified", buildID)
	}
	if units != declaredUnits {
		return fmt.Errorf("rendition build %s unit membership is incomplete", buildID)
	}
	if segments != declaredSegments {
		return fmt.Errorf("rendition build %s lexical membership is incomplete", buildID)
	}
	return nil
}

func (s *Store) ProcessingProfile(ctx context.Context, fingerprint string) (ProcessingProfileRecord, error) {
	return loadProcessingProfile(ctx, s.db, fingerprint)
}

func loadProcessingProfile(ctx context.Context, tx metadataQuerier, fingerprint string) (ProcessingProfileRecord, error) {
	record := ProcessingProfileRecord{Fingerprint: fingerprint}
	var canonical string
	err := tx.QueryRowContext(ctx, `
		SELECT canonical_profile,rendition_request_fingerprint,evidence_lexical_fingerprint,
		       retention_disclosure_fingerprint,attachment_policy_fingerprint,
		       consent_fingerprint,rendition_disclosure_fingerprint,trust_boundary
		FROM processing_profiles WHERE profile_fingerprint=$1`, fingerprint,
	).Scan(&canonical, &record.RenditionRequestFingerprint, &record.EvidenceLexicalFingerprint,
		&record.RetentionDisclosureFingerprint, &record.AttachmentPolicyFingerprint,
		&record.ConsentFingerprint, &record.RenditionDisclosureFingerprint, &record.TrustBoundary)
	if errors.Is(err, sql.ErrNoRows) {
		return ProcessingProfileRecord{}, ErrNotFound
	}
	if err != nil {
		return ProcessingProfileRecord{}, err
	}
	record.CanonicalProfile = jsontext.Value(canonical)
	normalized, err := normalizeProcessingProfileRecord(record)
	if err != nil {
		return ProcessingProfileRecord{}, fmt.Errorf(
			"validating stored processing profile %s: %w", fingerprint, err)
	}
	return normalized, nil
}

func loadRenditionAttachment(ctx context.Context, tx metadataQuerier, attachmentID string) (RenditionAttachmentRecord, error) {
	record := RenditionAttachmentRecord{ID: attachmentID}
	var profileFingerprint string
	err := tx.QueryRowContext(ctx, `
		SELECT vault_uid,content_version_id,build_id,profile_fingerprint,attached_at
		FROM rendition_attachments WHERE attachment_id=$1`, attachmentID,
	).Scan(&record.VaultID, &record.ContentVersionID, &record.BuildID, &profileFingerprint, &record.AttachedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return RenditionAttachmentRecord{}, ErrNotFound
	}
	if err != nil {
		return RenditionAttachmentRecord{}, err
	}
	record.Profile, err = loadProcessingProfile(ctx, tx, profileFingerprint)
	return record, err
}

func loadRenditionBuild(ctx context.Context, tx metadataQuerier, buildID string) (RenditionBuildRecord, error) {
	return loadRenditionBuildView(ctx, tx, buildID, false)
}

func loadRenditionBuildView(
	ctx context.Context, tx metadataQuerier, buildID string, metadataOnly bool,
) (RenditionBuildRecord, error) {
	record := RenditionBuildRecord{ID: buildID}
	var policy, receipt, warnings string
	var partialSuccess, truncated int
	var unitCount, segmentCount int
	err := tx.QueryRowContext(ctx, `
		SELECT vault_uid,source_sha256,rendition_request_fingerprint,
		       evidence_lexical_fingerprint,captured_artifact_policy_fingerprint,
		       captured_artifact_policy_json,authorization_checksum,provider_operation_id,
		       provider_receipt_json,evidence_checksum,rendition_checksum,markdown_checksum,
		       completeness,partial_success,truncated,warnings_json,completed_at,
		       declared_artifact_count,unit_count,lexical_segment_count
		FROM rendition_builds WHERE build_id=$1`, buildID,
	).Scan(&record.VaultID, &record.SourceSHA256, &record.RenditionRequestFingerprint,
		&record.EvidenceLexicalFingerprint, &record.CapturedArtifactPolicyFingerprint,
		&policy, &record.AuthorizationChecksum, &record.ProviderOperationID, &receipt,
		&record.EvidenceChecksum, &record.RenditionChecksum, &record.MarkdownChecksum,
		&record.Completeness, &partialSuccess, &truncated, &warnings, &record.CompletedAt,
		&record.DeclaredArtifactCount, &unitCount, &segmentCount)
	if errors.Is(err, sql.ErrNoRows) {
		return RenditionBuildRecord{}, ErrNotFound
	}
	if err != nil {
		return RenditionBuildRecord{}, err
	}
	if record.DeclaredArtifactCount < 0 || record.DeclaredArtifactCount > maxRenditionArtifacts ||
		unitCount < 0 || unitCount > maxRenditionUnits ||
		segmentCount < 0 || segmentCount > maxRenditionLexicalSegments {
		return RenditionBuildRecord{}, fmt.Errorf("rendition build %s has out-of-range child counts", buildID)
	}
	record.CapturedArtifactPolicy = jsontext.Value(policy)
	record.ProviderReceipt = jsontext.Value(receipt)
	record.PartialSuccess = partialSuccess != 0
	record.Truncated = truncated != 0
	if err := json.Unmarshal([]byte(warnings), &record.Warnings); err != nil {
		return RenditionBuildRecord{}, fmt.Errorf("decoding rendition warnings: %w", err)
	}
	record.Artifacts = make([]RenditionArtifactRecord, 0, record.DeclaredArtifactCount)
	rows, err := tx.QueryContext(ctx, `
		SELECT a.artifact_id,a.role,a.blob_hash,COALESCE(c.md5,''),a.size,a.checksum
		FROM rendition_artifacts a
		LEFT JOIN blob_checksums c ON c.blob_sha256=a.blob_hash
		WHERE a.build_id=$1 ORDER BY a.artifact_id`, buildID)
	if err != nil {
		return RenditionBuildRecord{}, err
	}
	for rows.Next() {
		if len(record.Artifacts) == maxRenditionArtifacts {
			_ = rows.Close()
			return RenditionBuildRecord{}, fmt.Errorf("rendition build %s exceeds artifact limit", buildID)
		}
		var artifact RenditionArtifactRecord
		if err := rows.Scan(&artifact.ID, &artifact.Role, &artifact.BlobHash, &artifact.MD5,
			&artifact.Size, &artifact.Checksum); err != nil {
			_ = rows.Close()
			return RenditionBuildRecord{}, err
		}
		artifact.State = RenditionArtifactVerified
		record.Artifacts = append(record.Artifacts, artifact)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return RenditionBuildRecord{}, err
	}
	if err := rows.Close(); err != nil {
		return RenditionBuildRecord{}, err
	}
	if metadataOnly {
		return record, nil
	}
	record.Units = make([]RenditionUnitRecord, 0, unitCount)
	rows, err = tx.QueryContext(ctx, `
		SELECT unit_id,evidence_unit_id,unit_order,checksum,heading_path_json,locator_json
		FROM rendition_units WHERE build_id=$1 ORDER BY unit_order,unit_id`, buildID)
	if err != nil {
		return RenditionBuildRecord{}, err
	}
	for rows.Next() {
		if len(record.Units) == maxRenditionUnits {
			_ = rows.Close()
			return RenditionBuildRecord{}, fmt.Errorf("rendition build %s exceeds unit limit", buildID)
		}
		var unit RenditionUnitRecord
		var headingPath, locator string
		if err := rows.Scan(&unit.ID, &unit.EvidenceUnitID, &unit.Order, &unit.Checksum,
			&headingPath, &locator); err != nil {
			_ = rows.Close()
			return RenditionBuildRecord{}, err
		}
		if err := json.Unmarshal([]byte(headingPath), &unit.HeadingPath); err != nil {
			_ = rows.Close()
			return RenditionBuildRecord{}, err
		}
		if err := json.Unmarshal([]byte(locator), &unit.Locator); err != nil {
			_ = rows.Close()
			return RenditionBuildRecord{}, err
		}
		record.Units = append(record.Units, unit)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return RenditionBuildRecord{}, err
	}
	if err := rows.Close(); err != nil {
		return RenditionBuildRecord{}, err
	}
	record.LexicalSegments = make([]RenditionLexicalSegmentRecord, 0, segmentCount)
	rows, err = tx.QueryContext(ctx, `
		SELECT segment_id,unit_id,segment_order,char_start,char_end,checksum,text
		FROM rendition_lexical_segments WHERE build_id=$1 ORDER BY segment_order,segment_id`, buildID)
	if err != nil {
		return RenditionBuildRecord{}, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if len(record.LexicalSegments) == maxRenditionLexicalSegments {
			return RenditionBuildRecord{}, fmt.Errorf("rendition build %s exceeds lexical segment limit", buildID)
		}
		var segment RenditionLexicalSegmentRecord
		if err := rows.Scan(&segment.ID, &segment.UnitID, &segment.Order, &segment.CharStart,
			&segment.CharEnd, &segment.Checksum, &segment.Text); err != nil {
			return RenditionBuildRecord{}, err
		}
		record.LexicalSegments = append(record.LexicalSegments, segment)
	}
	if err := rows.Err(); err != nil {
		return RenditionBuildRecord{}, err
	}
	normalized, err := normalizeRenditionBuildRecord(record)
	if err != nil {
		return RenditionBuildRecord{}, fmt.Errorf(
			"validating stored rendition build %s: %w", buildID, err)
	}
	return normalized, nil
}

func normalizeCapturedArtifactPolicyV1(raw jsontext.Value) (normalizedCapturedArtifactPolicyV1, error) {
	canonical, err := canonicalCatalogJSON(raw, "captured artifact policy")
	if err != nil {
		return normalizedCapturedArtifactPolicyV1{}, err
	}
	if len(canonical) > maxCapturedArtifactPolicyBytes {
		return normalizedCapturedArtifactPolicyV1{}, fmt.Errorf(
			"captured artifact policy JSON exceeds %d bytes", maxCapturedArtifactPolicyBytes,
		)
	}
	if err := requireMetadataFields(canonical, []string{"roles", "version"}, nil); err != nil {
		return normalizedCapturedArtifactPolicyV1{}, fmt.Errorf("captured artifact policy: %w", err)
	}
	var wire capturedArtifactPolicyWireV1
	if err := json.Unmarshal(canonical, &wire, json.RejectUnknownMembers(true)); err != nil {
		return normalizedCapturedArtifactPolicyV1{}, fmt.Errorf("decoding captured artifact policy: %w", err)
	}
	if wire.Version != 1 {
		return normalizedCapturedArtifactPolicyV1{}, fmt.Errorf(
			"captured artifact policy version must be 1, got %d", wire.Version,
		)
	}
	if len(wire.Roles) > maxRenditionArtifacts {
		return normalizedCapturedArtifactPolicyV1{}, fmt.Errorf(
			"captured artifact policy must contain at most %d roles", maxRenditionArtifacts,
		)
	}
	policy := capturedArtifactPolicyV1{
		Roles: make([]capturedArtifactRoleV1, 0, len(wire.Roles)), Version: wire.Version,
	}
	cardinalities := make(map[string]capturedArtifactRoleV1, len(wire.Roles))
	totalMaximum := 0
	for index, rawCardinality := range wire.Roles {
		if err := requireMetadataFields(
			rawCardinality, []string{"max_count", "min_count", "role"}, nil,
		); err != nil {
			return normalizedCapturedArtifactPolicyV1{}, fmt.Errorf(
				"captured artifact policy role %d: %w", index, err,
			)
		}
		var cardinality capturedArtifactRoleV1
		if err := json.Unmarshal(rawCardinality, &cardinality, json.RejectUnknownMembers(true)); err != nil {
			return normalizedCapturedArtifactPolicyV1{}, fmt.Errorf(
				"decoding captured artifact policy role %d: %w", index, err,
			)
		}
		if !validCapturedArtifactRole(cardinality.Role) {
			return normalizedCapturedArtifactPolicyV1{}, fmt.Errorf(
				"captured artifact policy role %q is unknown", cardinality.Role,
			)
		}
		if _, duplicated := cardinalities[cardinality.Role]; duplicated {
			return normalizedCapturedArtifactPolicyV1{}, fmt.Errorf(
				"captured artifact policy role %q is duplicated", cardinality.Role,
			)
		}
		if cardinality.MinCount < 0 || cardinality.MaxCount < cardinality.MinCount ||
			cardinality.MaxCount > maxRenditionArtifacts {
			return normalizedCapturedArtifactPolicyV1{}, fmt.Errorf(
				"captured artifact policy role %q cardinality [%d,%d] is invalid",
				cardinality.Role, cardinality.MinCount, cardinality.MaxCount,
			)
		}
		totalMaximum += cardinality.MaxCount
		if totalMaximum > maxRenditionArtifacts {
			return normalizedCapturedArtifactPolicyV1{}, fmt.Errorf(
				"captured artifact policy maximum total exceeds %d", maxRenditionArtifacts,
			)
		}
		cardinalities[cardinality.Role] = cardinality
		policy.Roles = append(policy.Roles, cardinality)
	}
	sort.Slice(policy.Roles, func(i, j int) bool {
		return policy.Roles[i].Role < policy.Roles[j].Role
	})
	normalizedBytes, err := json.Marshal(policy, json.Deterministic(true))
	if err != nil {
		return normalizedCapturedArtifactPolicyV1{}, fmt.Errorf("encoding captured artifact policy: %w", err)
	}
	normalized := jsontext.Value(normalizedBytes)
	if err := normalized.Canonicalize(jsontext.CanonicalizeRawInts(false)); err != nil {
		return normalizedCapturedArtifactPolicyV1{}, fmt.Errorf("canonicalizing captured artifact policy: %w", err)
	}
	return normalizedCapturedArtifactPolicyV1{
		canonical: normalized, cardinalities: cardinalities,
	}, nil
}

func validCapturedArtifactRole(role string) bool {
	return slices.Contains(persistedRenditionArtifactRoles, role)
}

func validateCatalogLocatorV1(locator document.EvidenceLocatorV1) error {
	if locator.Name != "" {
		if err := validateCatalogUTF8(locator.Name, maxCatalogIdentifierBytes, "locator name", false); err != nil {
			return err
		}
		if strings.TrimSpace(locator.Name) == "" || !norm.NFC.IsNormalString(locator.Name) ||
			strings.Contains(locator.Name, "\r") {
			return errors.New("locator name is not canonical")
		}
	}
	switch locator.Kind {
	case document.EvidenceLocatorGeneric, document.EvidenceLocatorMessage, document.EvidenceLocatorSection:
		if locator.IndexOrigin != document.EvidenceIndexOriginNone || locator.Start != 0 || locator.End != 0 {
			return fmt.Errorf("%s locator must not claim an index", locator.Kind)
		}
		return nil
	case document.EvidenceLocatorSegment:
		if locator.IndexOrigin != document.EvidenceIndexOriginZero || locator.Start < 0 ||
			locator.End <= locator.Start || locator.End > maxCatalogLocatorCoordinate {
			return errors.New("segment locator requires a bounded nonempty half-open zero-origin range")
		}
		return nil
	case document.EvidenceLocatorLine, document.EvidenceLocatorPage, document.EvidenceLocatorRecord,
		document.EvidenceLocatorSheet, document.EvidenceLocatorSlide, document.EvidenceLocatorSpine:
	default:
		return fmt.Errorf("locator kind %q is unknown", locator.Kind)
	}
	if locator.IndexOrigin != document.EvidenceIndexOriginZero &&
		locator.IndexOrigin != document.EvidenceIndexOriginOne {
		return fmt.Errorf("%s locator must declare zero- or one-based indexing", locator.Kind)
	}
	minimum := int64(0)
	if locator.IndexOrigin == document.EvidenceIndexOriginOne {
		minimum = 1
	}
	if locator.Start < minimum || locator.End < locator.Start || locator.End > maxCatalogLocatorCoordinate {
		return fmt.Errorf("%s locator has an invalid range", locator.Kind)
	}
	switch locator.Kind {
	case document.EvidenceLocatorPage, document.EvidenceLocatorSheet,
		document.EvidenceLocatorSlide, document.EvidenceLocatorSpine:
		if locator.End != locator.Start {
			return fmt.Errorf("%s locator must identify one ordered unit", locator.Kind)
		}
	case document.EvidenceLocatorGeneric, document.EvidenceLocatorLine,
		document.EvidenceLocatorMessage, document.EvidenceLocatorRecord,
		document.EvidenceLocatorSection:
		// The first switch validates these kinds completely.
	default:
		return fmt.Errorf("locator kind %q is unknown", locator.Kind)
	}
	if locator.Kind == document.EvidenceLocatorSheet && strings.TrimSpace(locator.Name) == "" {
		return errors.New("sheet locator requires a stable name")
	}
	return nil
}

func validateCatalogUTF8(value string, maxBytes int, subject string, allowEmpty bool) error {
	if (!allowEmpty && value == "") || !utf8.ValidString(value) || len(value) > maxBytes {
		return fmt.Errorf("%s must be bounded UTF-8 of at most %d bytes", subject, maxBytes)
	}
	return nil
}

func validateCatalogHeading(value string) error {
	if err := validateCatalogUTF8(value, maxCatalogHeadingBytes, "rendition heading", false); err != nil {
		return err
	}
	if !norm.NFC.IsNormalString(value) || strings.Contains(value, "\r") {
		return errors.New("rendition heading is not canonical")
	}
	return nil
}

func canonicalCatalogJSON(raw jsontext.Value, subject string) (jsontext.Value, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("%s JSON is required", subject)
	}
	if len(raw) > maxCatalogJSONBytes {
		return nil, fmt.Errorf("%s JSON exceeds %d bytes", subject, maxCatalogJSONBytes)
	}
	canonical := append(jsontext.Value(nil), raw...)
	if err := canonical.Canonicalize(jsontext.CanonicalizeRawInts(false)); err != nil {
		return nil, fmt.Errorf("invalid %s JSON: %w", subject, err)
	}
	return canonical, nil
}

func mustCatalogJSON(value any) string {
	encoded, err := json.Marshal(value, json.Deterministic(true))
	if err != nil {
		panic(fmt.Sprintf("encoding validated catalog JSON: %v", err))
	}
	canonical, err := canonicalCatalogJSON(encoded, "catalog")
	if err != nil {
		panic(err)
	}
	return string(canonical)
}

func digestCatalogJSON(value []byte) string {
	digest := sha256.Sum256(value)
	return hex.EncodeToString(digest[:])
}

func validateCatalogSHA256(value, subject string) error {
	if len(value) != sha256.Size*2 || strings.ToLower(value) != value {
		return fmt.Errorf("%s must be a lowercase SHA-256 value", subject)
	}
	if _, err := hex.DecodeString(value); err != nil {
		return fmt.Errorf("%s must be a lowercase SHA-256 value", subject)
	}
	return nil
}

type CompatibleRendition struct {
	Warnings                                            []string
	NodeID                                              int64
	VersionID, ContentSHA256                            string
	Size                                                int64
	AttachmentID, BuildID, MarkdownSHA256, Completeness string
	Processing, Current                                 bool
}

// CompatibleRenditionsQuery selects an exact version or a page of live copies.
type CompatibleRenditionsQuery struct {
	NodeID            int64
	VersionID, SHA256 string
	Size              *int64
	Limit             int
	AfterNodeID       int64
}

// CompatibleRenditions only considers heads already attached to each source.
func (s *Store) CompatibleRenditions(ctx context.Context, q CompatibleRenditionsQuery, principal string, profile ProcessingProfileRecord) ([]CompatibleRendition, bool, error) {
	prefix, suffix := "", ""
	selector := "cv.version_id=$5 AND cv.node_id=$6"
	args := []any{profile.RenditionRequestFingerprint, profile.EvidenceLexicalFingerprint, profile.Fingerprint, storedString(s.postgresSchema != "", principal)}
	if q.SHA256 != "" {
		prefix = "WITH " + CurrentContentMembershipCTE + " "
		suffix = " LIMIT $8"
		selector = "cv.version_id IN (SELECT version_id FROM current_content_members WHERE blob_hash=$5 AND size=$6 AND node_id>$7)"
		args = append(args, q.SHA256, *q.Size, q.AfterNodeID, q.Limit+1)
	} else {
		args = append(args, q.VersionID, q.NodeID)
	}
	d := metadataJSONDialect{s.postgresSchema != ""}
	rows, err := s.db.QueryContext(ctx, prefix+`
		SELECT cv.node_id,cv.version_id,cv.blob_hash,cv.size,
			COALESCE(a.attachment_id,''),COALESCE(a.build_id,''),COALESCE(r.blob_hash,''),
			COALESCE(b.completeness,''),COALESCE(b.warnings_json,'[]'),n.current_version_id=cv.version_id,
			EXISTS(SELECT 1 FROM rendition_job_waiters w JOIN rendition_jobs j ON j.job_id=w.job_id
			WHERE w.content_version_id=cv.version_id AND j.rendition_request_fingerprint=$1 AND j.evidence_lexical_fingerprint=$2 AND w.state='waiting'
			AND `+d.originalFileWaiter()+` AND j.state IN ('queued','running','retry_wait'))
		FROM content_versions cv JOIN nodes n ON n.id=cv.node_id
		LEFT JOIN rendition_attachments a ON a.attachment_id=(
			SELECT h.attachment_id FROM rendition_heads h
			JOIN rendition_attachments ra ON ra.attachment_id=h.attachment_id
			JOIN rendition_builds rb ON rb.build_id=ra.build_id
			JOIN rendition_artifacts art ON art.build_id=rb.build_id AND art.role='sanitized_markdown'
			WHERE h.content_version_id=cv.version_id AND rb.rendition_request_fingerprint=$1
			AND rb.evidence_lexical_fingerprint=$2 ORDER BY (h.profile_fingerprint=$3) DESC, h.attachment_id LIMIT 1)
		LEFT JOIN rendition_builds b ON b.build_id=a.build_id
		LEFT JOIN rendition_artifacts r ON r.build_id=b.build_id AND r.role='sanitized_markdown'
		WHERE n.trashed_at IS NULL AND n.kind='file'
            AND `+visibleContentVersion("cv.version_id", "$4")+` AND `+selector+` ORDER BY cv.node_id`+suffix, args...)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rows.Close() }()
	var matches []CompatibleRendition
	for rows.Next() {
		var m CompatibleRendition
		var warnings string
		if err := rows.Scan(&m.NodeID, &m.VersionID, &m.ContentSHA256, &m.Size, &m.AttachmentID, &m.BuildID, &m.MarkdownSHA256, &m.Completeness, &warnings, &m.Current, &m.Processing); err != nil {
			return nil, false, err
		}
		if err := json.Unmarshal([]byte(warnings), &m.Warnings); err != nil {
			return nil, false, fmt.Errorf("decoding rendition warnings: %w", err)
		}
		matches = append(matches, m)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	more := q.SHA256 != "" && len(matches) > q.Limit
	if more {
		matches = matches[:q.Limit]
	}
	return matches, more, nil
}
