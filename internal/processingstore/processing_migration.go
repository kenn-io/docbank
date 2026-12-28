package processingstore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"unicode/utf8"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
)

const LegacyPlainTextExtractor = "plain-text"

const LegacyPlainTextExtractorVersion = int64(1)

const LegacyPlainTextProvider = "plain-text/legacy-v1"

const legacyPlainTextUnitSourceKey = "legacy:0"

const LegacyPlainTextSegmentRunes = 1 << 20

var legacyPlainTextCapturedPolicy = jsontext.Value(`{"roles":[],"version":1}`)

// LegacyMigrationReport describes one legacy cache-to-catalog cutover. Counts
// name the deterministic desired authority, so a repeated migration reports
// the same result instead of depending on SQLite's insert/no-op distinction.
type LegacyMigrationReport struct {
	EligibleRows        int
	MigratedBuilds      int
	MigratedAttachments int
	QueuedBlobs         int
	ProfileFingerprint  string
	LexicalGenerationID string
}

type LegacyPlainTextRow struct {
	BlobHash         string
	Extractor        string
	ExtractorVersion int64
	Status           string
	Text             sql.NullString
	ExtractedAt      string
}

type LegacySelectedVersion struct {
	VersionID string
	BlobHash  string
	name      string
	trashed   bool
}

// LegacyPlainTextPending reports whether MigrateLegacyPlainText has work to
// publish, revoke, queue, or fence, using a read-only snapshot so callers avoid
// taking a write lock when the catalog is already settled.
func (s *Processing) LegacyPlainTextPending(ctx context.Context) (bool, error) {
	profile, err := LegacyPlainTextProfile()
	if err != nil {
		return false, err
	}
	var pending bool
	if err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var checkErr error
		pending, checkErr = s.LegacyPlainTextWorkPendingTx(ctx, tx, profile.Fingerprint)
		return checkErr
	}); err != nil {
		return false, fmt.Errorf("checking legacy plain-text migration state: %w", err)
	}
	return pending, nil
}

func RevokeStaleLegacyPlainTextHeadsTx(
	ctx context.Context, tx *sql.Tx, selected []LegacySelectedVersion,
	eligible map[string]LegacyPlainTextRow, profileFingerprint, blobHash string, postgres bool,
) error {
	expected := make(map[string]string, len(selected))
	for _, version := range selected {
		row, ok := eligible[version.BlobHash]
		if !ok {
			continue
		}
		suppressed, err := LegacyDerivativeSuppressedTx(
			ctx, tx, version.BlobHash, version.VersionID, profileFingerprint)
		if err != nil {
			return fmt.Errorf("checking legacy head purge suppression: %w", err)
		}
		if suppressed {
			continue
		}
		buildID := LegacyPlainTextBuildFingerprint(
			row.BlobHash, row.Extractor, row.ExtractorVersion, row.Status, []byte(row.Text.String),
		)
		expected[version.VersionID] = LegacyPlainTextAttachmentID(version.VersionID, buildID)
	}
	type staleHead struct{ versionID, attachmentID string }
	stale, err := func() (_ []staleHead, retErr error) {
		query := `
			SELECT h.content_version_id,h.attachment_id
			FROM rendition_heads h
			JOIN rendition_attachments a ON a.attachment_id=h.attachment_id
			JOIN rendition_builds b ON b.build_id=a.build_id
			WHERE h.profile_fingerprint=$1 AND b.provider_operation_id=$2`
		args := []any{profileFingerprint, LegacyPlainTextProvider}
		if blobHash != "" {
			query += ` AND h.content_version_id IN (SELECT version_id FROM content_versions WHERE blob_hash=$3)`
			args = append(args, blobHash)
		}
		rows, err := tx.QueryContext(ctx, query+` ORDER BY h.content_version_id`, args...)
		if err != nil {
			return nil, fmt.Errorf("reading legacy rendition heads for replacement: %w", err)
		}
		defer func() { retErr = errors.Join(retErr, rows.Close()) }()
		var result []staleHead
		for rows.Next() {
			var head staleHead
			if err := rows.Scan(&head.versionID, &head.attachmentID); err != nil {
				return nil, fmt.Errorf("scanning legacy rendition head for replacement: %w", err)
			}
			if expected[head.versionID] != head.attachmentID {
				result = append(result, head)
			}
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("reading legacy rendition heads for replacement: %w", err)
		}
		return result, nil
	}()
	if err != nil {
		return err
	}
	for _, head := range stale {
		if _, err := DeleteRenditionHeadsTx(ctx, tx, postgres, `content_version_id=$1 AND profile_fingerprint=$2 AND attachment_id=$3`,
			head.versionID, profileFingerprint, head.attachmentID); err != nil {
			return fmt.Errorf("revoking stale legacy rendition head %s: %w", head.attachmentID, err)
		}
	}
	return nil
}

// LegacyPlainTextWorkPendingTx reports whether the migration has anything to
// publish, revoke, queue, or fence. Callers can run the full migration on a
// settled catalog, so that check must cost index lookups rather than
// a read of every cached text.
// Search eligibility also retains historical versions; only current versions
// need heads, matching ReadLegacySelectedVersions. A terminal failure completes
// an extraction attempt and must not keep triggering another full migration.
func (s *Processing) LegacyPlainTextWorkPendingTx(
	ctx context.Context, tx *sql.Tx, profileFingerprint string,
) (bool, error) {
	const usableText = `e.extractor=$1 AND e.extractor_version=$2 AND e.status=$3 AND e.text IS NOT NULL`
	const beforeLegacyIndex = `WITH selected AS (
		SELECT v.version_id,v.blob_hash FROM text_searchable_versions sv
		JOIN content_versions v ON v.version_id=sv.version_id
		JOIN nodes n ON n.id=v.node_id AND n.current_version_id=v.version_id
	) SELECT
		EXISTS(SELECT 1 FROM selected v
		       JOIN extracted_text e ON e.blob_hash=v.blob_hash
		       WHERE e.extractor=$1 AND e.extractor_version>$2)
		OR EXISTS(SELECT 1 FROM rendition_heads h
		          JOIN rendition_attachments a ON a.attachment_id=h.attachment_id
		          JOIN rendition_builds b ON b.build_id=a.build_id
		          WHERE h.profile_fingerprint=$3 AND b.provider_operation_id=$4
		            AND NOT EXISTS (SELECT 1 FROM selected v
		                            WHERE v.version_id=h.content_version_id))
		OR EXISTS(SELECT 1 FROM selected v
		          WHERE NOT EXISTS (SELECT 1 FROM extracted_text e
		                            WHERE e.blob_hash=v.blob_hash AND e.extractor=$5 AND e.extractor_version=$6
		                              AND ((e.status=$7 AND e.text IS NOT NULL) OR e.status=$8))
		            AND NOT EXISTS (SELECT 1 FROM text_extraction_queue q
		                            WHERE q.blob_hash=v.blob_hash))
		OR (`
	const afterLegacyIndex = ` AND EXISTS(SELECT 1 FROM rendition_lexical_heads))
		OR (NOT EXISTS(SELECT 1 FROM rendition_lexical_heads)
		    AND (EXISTS(SELECT 1 FROM selected)
		         OR EXISTS(SELECT 1 FROM extracted_text)))`
	pendingQuery := beforeLegacyIndex + `EXISTS(SELECT 1 FROM content_index)` + afterLegacyIndex
	if s.PostgresSchema != "" {
		pendingQuery = beforeLegacyIndex + `FALSE` + afterLegacyIndex
	}
	var pending bool
	if err := tx.QueryRowContext(ctx, pendingQuery,
		LegacyPlainTextExtractor, LegacyPlainTextExtractorVersion,
		profileFingerprint, LegacyPlainTextProvider,
		LegacyPlainTextExtractor, LegacyPlainTextExtractorVersion, ExtractionOK, ExtractionFailed,
	).Scan(&pending); err != nil {
		return false, fmt.Errorf("checking pending legacy plain-text work: %w", err)
	}
	if pending {
		return true, nil
	}
	// Cached text without a legacy build, and selected versions with usable
	// text but no head, are new work unless a purge suppression keeps them
	// out. The suppression scope is a digest only Go can compute, so check
	// those few candidates here.
	unheaded, err := tx.QueryContext(ctx, `
		SELECT '' AS version_id,e.blob_hash FROM extracted_text e
		WHERE `+usableText+`
		  AND NOT EXISTS (SELECT 1 FROM rendition_builds b
		                  WHERE b.source_sha256=e.blob_hash AND b.provider_operation_id=$4)
		UNION ALL
		SELECT v.version_id,v.blob_hash FROM text_searchable_versions sv
		JOIN content_versions v ON v.version_id=sv.version_id
		JOIN nodes n ON n.id=v.node_id AND n.current_version_id=v.version_id
		JOIN extracted_text e ON e.blob_hash=v.blob_hash
		WHERE `+usableText+`
		  AND NOT EXISTS (SELECT 1 FROM rendition_heads h
		                  WHERE h.content_version_id=v.version_id AND h.profile_fingerprint=$5)
		ORDER BY version_id,blob_hash`,
		LegacyPlainTextExtractor, LegacyPlainTextExtractorVersion, ExtractionOK, corestore.StoredString(s.PostgresSchema != "", LegacyPlainTextProvider), profileFingerprint)
	if err != nil {
		return false, fmt.Errorf("checking unpublished legacy plain-text versions: %w", err)
	}
	defer func() { _ = unheaded.Close() }()
	type candidate struct{ versionID, blobHash string }
	var candidates []candidate
	for unheaded.Next() {
		var item candidate
		if err := unheaded.Scan(&item.versionID, &item.blobHash); err != nil {
			return false, fmt.Errorf("scanning unpublished legacy plain-text version: %w", err)
		}
		candidates = append(candidates, item)
	}
	if err := errors.Join(unheaded.Err(), unheaded.Close()); err != nil {
		return false, fmt.Errorf("checking unpublished legacy plain-text versions: %w", err)
	}
	for _, item := range candidates {
		if item.versionID != "" {
			suppressed, err := LegacyDerivativeSuppressedTx(
				ctx, tx, item.blobHash, item.versionID, profileFingerprint)
			if err != nil {
				return false, fmt.Errorf("checking legacy attachment purge suppression: %w", err)
			}
			if suppressed {
				continue
			}
		}
		buildSuppressed, err := LegacyTextExtractionSuppressedTx(ctx, tx, item.blobHash)
		if err != nil {
			return false, fmt.Errorf("checking legacy derivative purge suppression: %w", err)
		}
		if !buildSuppressed {
			return true, nil
		}
	}
	return false, nil
}

func ReadLegacyPlainTextRows(
	ctx context.Context, tx *sql.Tx, blobHash string,
) ([]LegacyPlainTextRow, error) {
	query := `SELECT blob_hash,extractor,extractor_version,status,text,extracted_at FROM extracted_text`
	var args []any
	if blobHash != "" {
		query += ` WHERE blob_hash=$1`
		args = append(args, blobHash)
	}
	rows, err := tx.QueryContext(ctx, query+` ORDER BY blob_hash,extractor`, args...)
	if err != nil {
		return nil, fmt.Errorf("reading legacy extracted-text cache: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var result []LegacyPlainTextRow
	for rows.Next() {
		var row LegacyPlainTextRow
		if err := rows.Scan(
			&row.BlobHash, &row.Extractor, &row.ExtractorVersion,
			&row.Status, &row.Text, &row.ExtractedAt,
		); err != nil {
			return nil, fmt.Errorf("reading legacy extracted-text row: %w", err)
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading legacy extracted-text cache: %w", err)
	}
	return result, nil
}

func ReadLegacySelectedVersions(
	ctx context.Context, tx *sql.Tx, blobHash string,
) ([]LegacySelectedVersion, error) {
	query := `
		SELECT v.version_id,v.blob_hash,n.name,n.trashed_at IS NOT NULL
		FROM text_searchable_versions sv
		JOIN content_versions v ON v.version_id=sv.version_id
		JOIN nodes n ON n.id=v.node_id AND n.current_version_id=v.version_id`
	var args []any
	if blobHash != "" {
		query += ` WHERE v.blob_hash=$1`
		args = append(args, blobHash)
	}
	rows, err := tx.QueryContext(ctx, query+` ORDER BY v.version_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("reading legacy searchable versions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var result []LegacySelectedVersion
	for rows.Next() {
		var version LegacySelectedVersion
		if err := rows.Scan(
			&version.VersionID, &version.BlobHash, &version.name, &version.trashed,
		); err != nil {
			return nil, fmt.Errorf("reading legacy searchable version: %w", err)
		}
		result = append(result, version)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading legacy searchable versions: %w", err)
	}
	return result, nil
}

var cachedLegacyPlainTextProfile = sync.OnceValues(buildLegacyPlainTextProfile)

func LegacyPlainTextProfile() (ProcessingProfileRecord, error) {
	profile, err := cachedLegacyPlainTextProfile()
	// The fixed policy is shared across vaults; callers still own their JSON.
	profile.CanonicalProfile = slices.Clone(profile.CanonicalProfile)
	return profile, err
}

func buildLegacyPlainTextProfile() (ProcessingProfileRecord, error) {
	fingerprint := func(field string) string {
		digest := sha256.Sum256([]byte("docbank-legacy-plain-text-profile/v1\x00" + field))
		return hex.EncodeToString(digest[:])
	}
	profile := document.ProcessingProfileV1{
		ContractVersion: document.ProcessingProfileContractV1,
		Rendition: &document.RenditionBindingV1{ //nolint:gosec // Contains a non-secret credential:<name> reference.
			AdapterContract:          LegacyPlainTextProvider,
			AuthorizationFingerprint: fingerprint("authorization"),
			CredentialBinding:        "credential:legacy-import",
			DeploymentFingerprint:    fingerprint("deployment"),
			Descriptor: document.ProviderDescriptorV1{
				ID: LegacyPlainTextProvider, Fingerprint: fingerprint("descriptor"),
			},
			DisclosureFingerprint: fingerprint("disclosure"), MaxDocumentBytes: 1 << 40,
			MaxResponseBytes: 1 << 30, MaxUnits: 1, Name: "plain-text-legacy-v1",
			RequestedArtifacts: []document.EvidenceArtifactRole{document.EvidenceArtifactStructured},
			TrustBoundary:      "local-vault", UploadOptionsFingerprint: fingerprint("upload-options"),
		},
		EvidenceLexical: document.EvidenceLexicalPolicyV1{
			CompletenessFingerprint:     fingerprint("degraded-provenance"),
			LexicalSegmenterFingerprint: fingerprint("exact-stored-text"),
			MaxDocumentChars:            256 << 20,
			MaxSegmentRunes:             LegacyPlainTextSegmentRunes, MaxUnitRunes: 256 << 20,
			NormalizedEvidenceContract: document.NormalizedEvidenceContractV1,
			NormalizerFingerprint:      fingerprint("no-normalization"),
			RenditionContract:          document.RenditionContractV1,
			SanitizerFingerprint:       fingerprint("legacy-trusted-local-cache"),
			SourceEvidenceContract:     document.SourceEvidenceContractV1,
		},
		Retrieval: document.RetrievalPolicyV1{LexicalLimit: 100, VectorLimit: 100},
		RetentionDisclosure: document.RetentionDisclosurePolicyV1{
			AttachmentPolicyFingerprint: fingerprint("attachment-policy"),
			ConsentFingerprint:          fingerprint("legacy-local-consent"),
			RetainTypedArtifacts:        true, TrustBoundary: "local-vault",
		},
	}
	canonical, fingerprints, err := document.CanonicalProfile(profile)
	if err != nil {
		return ProcessingProfileRecord{}, fmt.Errorf("constructing legacy plain-text profile: %w", err)
	}
	return ProcessingProfileRecord{
		Fingerprint: fingerprints.Profile, CanonicalProfile: jsontext.Value(canonical),
		RenditionRequestFingerprint:    fingerprints.RenditionRequest,
		EvidenceLexicalFingerprint:     fingerprints.EvidenceLexical,
		RetentionDisclosureFingerprint: fingerprints.RetentionDisclosure,
		AttachmentPolicyFingerprint:    profile.RetentionDisclosure.AttachmentPolicyFingerprint,
		ConsentFingerprint:             profile.RetentionDisclosure.ConsentFingerprint,
		RenditionDisclosureFingerprint: profile.Rendition.DisclosureFingerprint,
		TrustBoundary:                  profile.RetentionDisclosure.TrustBoundary,
	}, nil
}

func LegacyPlainTextBuild(
	vaultID string, profile ProcessingProfileRecord, row LegacyPlainTextRow,
) (RenditionBuildRecord, error) {
	textBytes := []byte(row.Text.String)
	textDigest := sha256.Sum256(textBytes)
	textChecksum := hex.EncodeToString(textDigest[:])
	buildID := LegacyPlainTextBuildFingerprint(
		row.BlobHash, row.Extractor, row.ExtractorVersion, row.Status, textBytes,
	)
	segments := legacyPlainTextSegments(row.Text.String)
	policyFingerprint := sha256.Sum256(legacyPlainTextCapturedPolicy)
	authorization := sha256.Sum256([]byte("docbank-legacy-plain-text-authorization/v1"))
	return NormalizeRenditionBuildRecord(RenditionBuildRecord{
		ID: buildID, VaultID: vaultID, SourceSHA256: row.BlobHash,
		RenditionRequestFingerprint:       profile.RenditionRequestFingerprint,
		EvidenceLexicalFingerprint:        profile.EvidenceLexicalFingerprint,
		CapturedArtifactPolicyFingerprint: hex.EncodeToString(policyFingerprint[:]),
		CapturedArtifactPolicy:            append(jsontext.Value(nil), legacyPlainTextCapturedPolicy...),
		AuthorizationChecksum:             hex.EncodeToString(authorization[:]),
		ProviderOperationID:               LegacyPlainTextProvider,
		ProviderReceipt: jsontext.Value(
			`{"extractor":"plain-text","extractor_version":1,"migration":"legacy-v1","status":"ok"}`,
		),
		EvidenceChecksum: textChecksum, RenditionChecksum: buildID, MarkdownChecksum: textChecksum,
		Completeness: document.EvidenceDegradedProvenance, Warnings: []string{},
		CompletedAt: row.ExtractedAt, DeclaredArtifactCount: 0,
		Units: []RenditionUnitRecord{{
			ID: legacyPlainTextUnitSourceKey, EvidenceUnitID: legacyPlainTextUnitSourceKey,
			Order: 0, Checksum: textChecksum, HeadingPath: []string{},
			Locator: document.EvidenceLocatorV1{
				Kind: document.EvidenceLocatorGeneric, IndexOrigin: document.EvidenceIndexOriginNone,
			},
		}},
		LexicalSegments: segments,
	})
}

func legacyPlainTextSegments(text string) []RenditionLexicalSegmentRecord {
	var result []RenditionLexicalSegmentRecord
	byteStart, runeStart := 0, 0
	for byteStart < len(text) || byteStart == 0 && len(text) == 0 {
		byteEnd := byteStart
		runes := 0
		for byteEnd < len(text) && runes < LegacyPlainTextSegmentRunes {
			_, size := utf8.DecodeRuneInString(text[byteEnd:])
			byteEnd += size
			runes++
		}
		segmentText := text[byteStart:byteEnd]
		digest := sha256.Sum256([]byte(segmentText))
		index := len(result)
		result = append(result, RenditionLexicalSegmentRecord{
			ID: "legacy:" + strconv.Itoa(index), UnitID: legacyPlainTextUnitSourceKey,
			Order: index, CharStart: runeStart, CharEnd: runeStart + runes,
			Checksum: hex.EncodeToString(digest[:]), Text: segmentText,
		})
		byteStart = byteEnd
		runeStart += runes
		if byteStart == len(text) {
			break
		}
	}
	return result
}

func LegacyPlainTextBuildFingerprint(
	blobHash, extractor string, version int64, status string, text []byte,
) string {
	textChecksum := sha256.Sum256(text)
	hash := sha256.New()
	_, _ = io.WriteString(hash, "docbank-legacy-plain-text/v1\x00")
	for _, field := range []string{blobHash, extractor, strconv.FormatInt(version, 10), status} {
		_, _ = io.WriteString(hash, field)
		_, _ = hash.Write([]byte{0})
	}
	_, _ = hash.Write(textChecksum[:])
	return hex.EncodeToString(hash.Sum(nil))
}

func LegacyPlainTextAttachmentID(versionID, buildID string) string {
	hash := sha256.New()
	_, _ = io.WriteString(hash, "docbank-legacy-plain-text-attachment/v1\x00")
	_, _ = io.WriteString(hash, versionID)
	_, _ = hash.Write([]byte{0})
	_, _ = io.WriteString(hash, buildID)
	return hex.EncodeToString(hash.Sum(nil))
}

func InsertLegacyRenditionBuildTx(
	ctx context.Context, tx *sql.Tx, record RenditionBuildRecord,
	postgres bool,
) error {
	suppressed, err := DerivativeBuildSuppressedTx(ctx, tx, record.SourceSHA256, record.ID)
	if err != nil {
		return fmt.Errorf("checking legacy rendition build purge suppression: %w", err)
	}
	if suppressed {
		return fmt.Errorf("legacy rendition build %s has an active purge suppression", record.ID)
	}
	if err := validateRenditionBuildBlobAuthorityTx(ctx, tx, record); err != nil {
		return err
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
		record.ID, record.VaultID, record.SourceSHA256,
		record.RenditionRequestFingerprint, record.EvidenceLexicalFingerprint,
		record.CapturedArtifactPolicyFingerprint, string(record.CapturedArtifactPolicy),
		record.AuthorizationChecksum, corestore.StoredString(postgres, record.ProviderOperationID), string(record.ProviderReceipt),
		record.EvidenceChecksum, record.RenditionChecksum, record.MarkdownChecksum,
		record.Completeness, corestore.BoolInt(record.PartialSuccess), corestore.BoolInt(record.Truncated),
		corestore.MustCatalogJSON(record.Warnings), record.CompletedAt, record.DeclaredArtifactCount,
		len(record.Units), len(record.LexicalSegments),
	)
	if err != nil {
		return fmt.Errorf("inserting legacy rendition build %s: %w", record.ID, err)
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("checking legacy rendition build %s: %w", record.ID, err)
	}
	if inserted != 0 {
		if err := insertRenditionBuildChildrenTx(ctx, tx, record, postgres); err != nil {
			return err
		}
	} else {
		stored, err := LoadRenditionBuild(ctx, tx, record.ID)
		if err != nil {
			return err
		}
		record.CompletedAt = stored.CompletedAt
		if !legacyPlainTextBuildEqual(stored, record) {
			return fmt.Errorf("legacy rendition build %s names different immutable metadata", record.ID)
		}
	}
	return ValidateRenditionBuildStateTx(ctx, tx, record.ID)
}

func legacyPlainTextBuildEqual(left, right RenditionBuildRecord) bool {
	canonicalizeEmptyLists := func(record RenditionBuildRecord) RenditionBuildRecord {
		if len(record.Warnings) == 0 {
			record.Warnings = nil
		}
		if len(record.Artifacts) == 0 {
			record.Artifacts = nil
		}
		record.Units = append([]RenditionUnitRecord(nil), record.Units...)
		for i := range record.Units {
			if len(record.Units[i].HeadingPath) == 0 {
				record.Units[i].HeadingPath = nil
			}
		}
		return record
	}
	return reflect.DeepEqual(canonicalizeEmptyLists(left), canonicalizeEmptyLists(right))
}

func InsertLegacyRenditionAttachmentTx(
	ctx context.Context, tx *sql.Tx, record RenditionAttachmentRecord, postgres bool,
) error {
	normalized, err := NormalizeRenditionAttachmentRecord(record)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `
		INSERT INTO rendition_attachments(
			attachment_id,vault_uid,content_version_id,build_id,profile_fingerprint,
			retention_disclosure_fingerprint,attachment_policy_fingerprint,
			consent_fingerprint,rendition_disclosure_fingerprint,trust_boundary,attached_at
		) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) ON CONFLICT DO NOTHING`,
		normalized.ID, normalized.VaultID, normalized.ContentVersionID, normalized.BuildID,
		normalized.Profile.Fingerprint, normalized.Profile.RetentionDisclosureFingerprint,
		normalized.Profile.AttachmentPolicyFingerprint, normalized.Profile.ConsentFingerprint,
		normalized.Profile.RenditionDisclosureFingerprint, corestore.StoredString(postgres, normalized.Profile.TrustBoundary),
		normalized.AttachedAt,
	)
	if err != nil {
		return fmt.Errorf("inserting legacy rendition attachment %s: %w", normalized.ID, err)
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if inserted == 0 {
		stored, err := LoadRenditionAttachment(ctx, tx, normalized.ID)
		if err != nil {
			return err
		}
		normalized.AttachedAt = stored.AttachedAt
		if !reflect.DeepEqual(stored, normalized) {
			return fmt.Errorf("legacy rendition attachment %s names different immutable metadata", normalized.ID)
		}
	}
	return nil
}

func CompareLegacyServingCompatibilityTx(
	ctx context.Context, tx *sql.Tx, selected []LegacySelectedVersion,
	eligible map[string]LegacyPlainTextRow, profileFingerprint, blobHash, generationID string,
) error {
	type authority struct{ name, text string }
	want := make(map[string]authority)
	for _, version := range selected {
		if version.trashed {
			continue
		}
		row, ok := eligible[version.BlobHash]
		if !ok {
			continue
		}
		suppressed, err := LegacyDerivativeSuppressedTx(
			ctx, tx, version.BlobHash, version.VersionID, profileFingerprint)
		if err != nil {
			return fmt.Errorf("checking legacy compatibility purge suppression: %w", err)
		}
		if suppressed {
			continue
		}
		want[version.VersionID] = authority{name: version.name, text: row.Text.String}
	}
	query := `
		SELECT h.content_version_id,n.name,f.text
		FROM rendition_heads h
		JOIN rendition_attachments a ON a.attachment_id=h.attachment_id
		JOIN rendition_lexical_generation_builds gb ON gb.build_id=a.build_id
		JOIN rendition_lexical_index f ON f.build_id=a.build_id
		JOIN content_versions v ON v.version_id=h.content_version_id
		JOIN nodes n ON n.id=v.node_id AND n.current_version_id=v.version_id
		WHERE h.profile_fingerprint=$1 AND gb.generation_id=$2 AND n.trashed_at IS NULL`
	args := []any{profileFingerprint, generationID}
	if blobHash != "" {
		query += ` AND v.blob_hash=$3`
		args = append(args, blobHash)
	}
	rows, err := tx.QueryContext(ctx, query+` ORDER BY h.content_version_id,f.segment_id`, args...)
	if err != nil {
		return fmt.Errorf("comparing migrated search compatibility: %w", err)
	}
	defer func() { _ = rows.Close() }()
	got := make(map[string]authority)
	for rows.Next() {
		var versionID, name, text string
		if err := rows.Scan(&versionID, &name, &text); err != nil {
			return fmt.Errorf("comparing migrated search row: %w", err)
		}
		item := got[versionID]
		if item.name == "" {
			item.name = name
		} else if item.name != name {
			return errors.New("migrated name search authority changed during cutover")
		}
		item.text += text
		got[versionID] = item
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("comparing migrated search compatibility: %w", err)
	}
	if !reflect.DeepEqual(got, want) {
		return errors.New("migrated name/text search authority is not exactly compatible")
	}
	return nil
}
