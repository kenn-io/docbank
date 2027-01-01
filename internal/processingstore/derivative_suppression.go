package processingstore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"

	"go.kenn.io/docbank/internal/audit"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
)

const (
	// DerivativeBuildSuppressionProfile is the profile-independent scope that protects an explicitly purged immutable build,
	// including one that was never attached to a processing profile.
	DerivativeBuildSuppressionProfile = "82ec12973fbb63f07fc8996d46be5bb922672fa7d3cc26fa2735b3a1fd3389ef"
)

// DerivativeRebuildAuthorization explicitly supersedes one exact durable purge
// suppression. Startup discovery never performs this authority transition.
type DerivativeRebuildAuthorization struct {
	SourceSHA256 string
	// ProfileFingerprint is empty when authorizing the profile-independent exact
	// immutable build scope, including a build that was never attached.
	ProfileFingerprint string
	// ContentVersionID identifies the exact attachment scope when
	// ProfileFingerprint is set. It is empty only for a build-wide scope.
	ContentVersionID   string
	PurgedBuildID      string
	SupersedingBuildID string
	AuthorizedAt       string
}

func (s *Processing) AuthorizeDerivativeRebuild(
	ctx context.Context, authorization DerivativeRebuildAuthorization,
) error {
	profileFingerprint := authorization.ProfileFingerprint
	if profileFingerprint == "" {
		if authorization.ContentVersionID != "" {
			return errors.New("derivative rebuild content version requires profile fingerprint")
		}
		profileFingerprint = DerivativeBuildSuppressionProfile
	} else {
		if err := corestore.ValidateUUIDv4(authorization.ContentVersionID); err != nil {
			return fmt.Errorf("derivative rebuild content version: %w", err)
		}
		profileFingerprint = DerivativeAttachmentSuppressionScope(
			authorization.ContentVersionID, profileFingerprint)
	}
	for name, value := range map[string]string{
		"source SHA-256":       authorization.SourceSHA256,
		"profile fingerprint":  profileFingerprint,
		"purged build ID":      authorization.PurgedBuildID,
		"superseding build ID": authorization.SupersedingBuildID,
	} {
		if err := ValidateCatalogSHA256(value, name); err != nil {
			return err
		}
	}
	if err := corestore.CheckMetadataTime("derivative rebuild authorized_at", authorization.AuthorizedAt); err != nil {
		return err
	}
	return s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		return s.authorizeDerivativeRebuildTx(ctx, tx, authorization, profileFingerprint)
	})
}

func (s *Processing) authorizeDerivativeRebuildTx(
	ctx context.Context, tx *sql.Tx, authorization DerivativeRebuildAuthorization, profileFingerprint string,
) error {
	prior, err := loadDerivativePurgeSuppressionTx(ctx, tx, authorization.SourceSHA256,
		profileFingerprint, authorization.PurgedBuildID)
	if err != nil {
		return fmt.Errorf("authorizing derivative rebuild: %w", err)
	}
	resulting := prior
	resulting.Active = false
	resulting.SupersededAt = authorization.AuthorizedAt
	resulting.SupersedingBuildID = authorization.SupersedingBuildID
	if !prior.Active {
		if prior == resulting {
			return nil
		}
		return errors.New("derivative purge suppression was already superseded differently")
	}
	result, err := tx.ExecContext(ctx, `
			UPDATE derivative_purge_suppressions
			SET active=0,superseded_at=$1,superseding_build_id=$2
			WHERE source_sha256=$3 AND profile_fingerprint=$4 AND build_id=$5 AND active=1`,
		authorization.AuthorizedAt, authorization.SupersedingBuildID,
		authorization.SourceSHA256, profileFingerprint,
		authorization.PurgedBuildID)
	if err != nil {
		return fmt.Errorf("superseding derivative purge suppression: %w", err)
	}
	count, err := RowsAffectedInt(result)
	if err != nil {
		return err
	}
	if count != 1 {
		return errors.New("derivative purge suppression changed concurrently")
	}
	active, err := corestore.AuditAuthorityActiveTx(ctx, tx)
	if err != nil {
		return err
	}
	if !active {
		return nil
	}
	change, err := derivativeSuppressionAuditChange(prior, resulting)
	if err != nil {
		return err
	}
	return s.PersistAuditedGlobalMetadataChanges(ctx, tx, []audit.Record{change})
}

func InstallDerivativePurgeSuppressionsTx(
	ctx context.Context, tx *sql.Tx, buildScopeIDs map[string]struct{},
	attachments []PurgeAttachment, purgedAt string,
) ([]audit.Record, error) {
	scopesByBuild := make(map[string]map[string]struct{})
	scopeBuildIDs := make(map[string]struct{}, len(buildScopeIDs)+len(attachments))
	for buildID := range buildScopeIDs {
		scopeBuildIDs[buildID] = struct{}{}
	}
	for _, attachment := range attachments {
		scopeBuildIDs[attachment.BuildID] = struct{}{}
		scopes := scopesByBuild[attachment.BuildID]
		if scopes == nil {
			scopes = make(map[string]struct{})
			scopesByBuild[attachment.BuildID] = scopes
		}
		scopes[DerivativeAttachmentSuppressionScope(
			attachment.ContentVersionID, attachment.ProfileFingerprint)] = struct{}{}
	}
	var scopes []audithistory.DerivativePurgeSuppression
	for _, buildID := range DerivativeSortedKeys(scopeBuildIDs) {
		_, addBuildScope := buildScopeIDs[buildID]
		buildScopes, err := loadDerivativePurgeSuppressionScopesTx(
			ctx, tx, buildID, scopesByBuild[buildID], addBuildScope, purgedAt)
		if err != nil {
			return nil, err
		}
		scopes = append(scopes, buildScopes...)
	}
	return InstallDerivativePurgeSuppressionRecordsTx(ctx, tx, scopes)
}

func InstallDerivativePurgeSuppressionRecordsTx(
	ctx context.Context, tx *sql.Tx, scopes []audithistory.DerivativePurgeSuppression,
) ([]audit.Record, error) {
	var changes []audit.Record
	for _, resulting := range scopes {
		prior, err := loadDerivativePurgeSuppressionTx(ctx, tx,
			resulting.SourceSHA256, resulting.ProfileFingerprint, resulting.BuildID)
		switch {
		case errors.Is(err, corestore.ErrNotFound):
			prior = audithistory.DerivativePurgeSuppression{}
		case err != nil:
			return nil, err
		case prior.Active:
			continue
		}
		_, err = tx.ExecContext(ctx, `
				INSERT INTO derivative_purge_suppressions(
					source_sha256,profile_fingerprint,build_id,purged_at,active,
					superseded_at,superseding_build_id
				) VALUES($1,$2,$3,$4,1,NULL,NULL)
				ON CONFLICT(source_sha256,profile_fingerprint,build_id) DO UPDATE SET
					purged_at=excluded.purged_at,active=1,
					superseded_at=NULL,superseding_build_id=NULL`,
			resulting.SourceSHA256, resulting.ProfileFingerprint,
			resulting.BuildID, resulting.PurgedAt)
		if err != nil {
			return nil, fmt.Errorf("recording derivative purge suppression: %w", err)
		}
		change, err := derivativeSuppressionAuditChange(prior, resulting)
		if err != nil {
			return nil, err
		}
		changes = append(changes, change)
	}
	sort.Slice(changes, func(i, j int) bool {
		left, _ := audit.Encode(changes[i])
		right, _ := audit.Encode(changes[j])
		return string(left) < string(right)
	})
	return changes, nil
}

func loadDerivativePurgeSuppressionScopesTx(
	ctx context.Context, tx *sql.Tx, buildID string,
	profileFingerprints map[string]struct{}, addBuildScope bool, purgedAt string,
) ([]audithistory.DerivativePurgeSuppression, error) {
	var sourceSHA256 string
	if err := tx.QueryRowContext(ctx,
		`SELECT source_sha256 FROM rendition_builds WHERE build_id=$1`, buildID,
	).Scan(&sourceSHA256); err != nil {
		return nil, fmt.Errorf("reading derivative purge suppression scope: %w", err)
	}
	profiles := make(map[string]struct{}, len(profileFingerprints)+1)
	if addBuildScope {
		profiles[DerivativeBuildSuppressionProfile] = struct{}{}
	}
	for profileFingerprint := range profileFingerprints {
		profiles[profileFingerprint] = struct{}{}
	}
	scopes := make([]audithistory.DerivativePurgeSuppression, 0, len(profiles))
	for _, profileFingerprint := range DerivativeSortedKeys(profiles) {
		scopes = append(scopes, audithistory.DerivativePurgeSuppression{
			SourceSHA256: sourceSHA256, ProfileFingerprint: profileFingerprint,
			BuildID: buildID, PurgedAt: purgedAt, Active: true,
		})
	}
	return scopes, nil
}

func loadDerivativePurgeSuppressionTx(
	ctx context.Context, tx corestore.MetadataQuerier, sourceSHA256, profileFingerprint, buildID string,
) (audithistory.DerivativePurgeSuppression, error) {
	record := audithistory.DerivativePurgeSuppression{
		SourceSHA256: sourceSHA256, ProfileFingerprint: profileFingerprint, BuildID: buildID,
	}
	var supersededAt, supersedingBuildID sql.NullString
	err := tx.QueryRowContext(ctx, `
		SELECT purged_at,active,superseded_at,superseding_build_id
		FROM derivative_purge_suppressions
		WHERE source_sha256=$1 AND profile_fingerprint=$2 AND build_id=$3`,
		sourceSHA256, profileFingerprint, buildID).Scan(
		&record.PurgedAt, &record.Active, &supersededAt, &supersedingBuildID)
	if errors.Is(err, sql.ErrNoRows) {
		return audithistory.DerivativePurgeSuppression{}, corestore.ErrNotFound
	}
	if err != nil {
		return audithistory.DerivativePurgeSuppression{}, err
	}
	if supersededAt.Valid {
		record.SupersededAt = supersededAt.String
	}
	if supersedingBuildID.Valid {
		record.SupersedingBuildID = supersedingBuildID.String
	}
	return record, nil
}

func LegacyDerivativeSuppressedTx(
	ctx context.Context, tx corestore.MetadataQuerier, sourceSHA256, contentVersionID, profileFingerprint string,
) (bool, error) {
	var suppressed bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM derivative_purge_suppressions
		WHERE source_sha256=$1 AND profile_fingerprint=$2 AND active=1
	)`, sourceSHA256, DerivativeAttachmentSuppressionScope(
		contentVersionID, profileFingerprint)).Scan(&suppressed)
	return suppressed, err
}

func DerivativeBuildSuppressedTx(
	ctx context.Context, tx corestore.MetadataQuerier, sourceSHA256, buildID string,
) (bool, error) {
	var suppressed bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM derivative_purge_suppressions
		WHERE source_sha256=$1 AND profile_fingerprint=$2 AND build_id=$3 AND active=1
	)`, sourceSHA256, DerivativeBuildSuppressionProfile, buildID).Scan(&suppressed)
	return suppressed, err
}

func DerivativeAttachmentSuppressedTx(
	ctx context.Context, tx corestore.MetadataQuerier, sourceSHA256, contentVersionID,
	profileFingerprint, buildID string,
) (bool, error) {
	var suppressed bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM derivative_purge_suppressions
		WHERE source_sha256=$1 AND build_id=$2 AND active=1
		  AND profile_fingerprint IN ($3,$4)
	)`, sourceSHA256, buildID, DerivativeAttachmentSuppressionScope(
		contentVersionID, profileFingerprint), DerivativeBuildSuppressionProfile).Scan(&suppressed)
	return suppressed, err
}

func DerivativeAttachmentSuppressionScope(contentVersionID, profileFingerprint string) string {
	digest := sha256.Sum256([]byte("docbank:derivative-attachment-suppression:v1\x00" +
		contentVersionID + "\x00" + profileFingerprint))
	return hex.EncodeToString(digest[:])
}

func derivativeSuppressionAuditChange(
	prior, resulting audithistory.DerivativePurgeSuppression,
) (audit.Record, error) {
	var pre audit.Record
	if prior.SourceSHA256 != "" {
		var err error
		pre, err = audithistory.DerivativeSuppressionAuditRecord(prior)
		if err != nil {
			return audit.Record{}, err
		}
	}
	post, err := audithistory.DerivativeSuppressionAuditRecord(resulting)
	if err != nil {
		return audit.Record{}, err
	}
	return auditstore.MakeAttachedMetadataChange(pre, post)
}
