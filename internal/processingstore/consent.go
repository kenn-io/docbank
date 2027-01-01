package processingstore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
)

var (
	ErrInvalidProcessingConsentRequest = errors.New("invalid processing consent request")
	ErrProcessingConsentRequired       = errors.New("processing consent is required")
	ErrProcessingConsentExpired        = errors.New("processing consent has expired")
	ErrProcessingConsentRevoked        = errors.New("processing consent has been revoked")
)

// ProcessingIncarnation is the local authority boundary for provider access.
// Restores keep historical consent records but start with a new incarnation.
type ProcessingIncarnation struct {
	ID        string
	CreatedAt time.Time
}

// ProcessingConsentGrantRequest binds one consent grant to exact policy and
// disclosure identities plus the byte and retention classes it permits.
type ProcessingConsentGrantRequest struct {
	Principal               string
	Scope                   string
	ProfileFingerprint      string
	DisclosureFingerprint   string
	InputClasses            []string
	RetainedArtifactClasses []string
	ExpiresAt               *time.Time
}

// ProcessingConsentGrant is immutable authority within one vault incarnation.
type ProcessingConsentGrant struct {
	ID                      string
	ConsentSetID            string
	VaultID                 string
	ProcessingIncarnationID string
	Principal               string
	Scope                   string
	ProfileFingerprint      string
	DisclosureFingerprint   string
	InputClasses            []string
	RetainedArtifactClasses []string
	RevocationFence         int64
	IssuedAt                time.Time
	ExpiresAt               *time.Time
}

// ProcessingConsentRevocationRequest advances the fence for one principal and scope.
type ProcessingConsentRevocationRequest struct {
	Principal string
	Scope     string
}

// ProcessingConsentRevocation is an immutable scope-fence advancement.
type ProcessingConsentRevocation struct {
	ID                      string
	VaultID                 string
	ProcessingIncarnationID string
	Principal               string
	Scope                   string
	Fence                   int64
	RevokedAt               time.Time
}

// ProviderOperationAuthorizationRequest describes the exact outbound operation
// and retained outputs that core is about to authorize.
type ProviderOperationAuthorizationRequest struct {
	Principal               string
	Scope                   string
	ProfileFingerprint      string
	DisclosureFingerprint   string
	InputClasses            []string
	RetainedArtifactClasses []string
	// PriorAuthorization binds atomic publication and fenced provider retries
	// to the original grant. A replacement grant cannot revive revoked work.
	PriorAuthorization *ProviderOperationAuthorization
}

// ProviderOperationAuthorization is an immutable receipt. It is evidence of a
// successful check, not a bearer capability: publication must authorize again.
type ProviderOperationAuthorization struct {
	subject                 ProcessingConsentRevocationRequest // runtime only, never persisted with the receipt
	GrantID                 string
	ProcessingIncarnationID string
	RevocationFence         int64
	AuthorizedAt            time.Time
	Expiry                  time.Time `json:"-"`
}

// ExpiresAt returns the selected grant's expiry, or nil for a grant without one.
func (authorization ProviderOperationAuthorization) ExpiresAt() *time.Time {
	if authorization.Expiry.IsZero() {
		return nil
	}
	expiry := authorization.Expiry
	return &expiry
}

type NormalizedConsentAuthority struct {
	Principal, Scope, Profile, Disclosure string
	Inputs, Retained                      []string
	InputsJSON, RetainedJSON              string
}

// EnsureProcessingIncarnationTx activates source, or a fresh incarnation when
// source is nil, unless the store already has a current incarnation.
func EnsureProcessingIncarnationTx(ctx context.Context, tx *sql.Tx, source *MetadataProcessingIncarnation) error {
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM current_processing_incarnation`).Scan(&count); err != nil {
		return fmt.Errorf("checking processing incarnation: %w", err)
	}
	if count == 1 {
		return nil
	}
	if count != 0 {
		return fmt.Errorf("processing incarnation pointer has %d rows", count)
	}
	id, err := corestore.NewUUIDv4()
	if err != nil {
		return fmt.Errorf("creating processing incarnation: %w", err)
	}
	createdAt := corestore.NowRFC3339()
	if source != nil {
		if err := ValidateMetadataProcessingIncarnation(*source); err != nil {
			return err
		}
		id, createdAt = source.ID, source.CreatedAt
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO processing_incarnations(incarnation_id,created_at) VALUES($1,$2)`,
		id, createdAt); err != nil {
		return fmt.Errorf("creating processing incarnation: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO current_processing_incarnation(singleton,incarnation_id) VALUES(1,$1)`, id); err != nil {
		return fmt.Errorf("activating processing incarnation: %w", err)
	}
	return nil
}

func (s *Processing) CurrentProcessingIncarnation(ctx context.Context) (ProcessingIncarnation, error) {
	var value ProcessingIncarnation
	var created string
	err := s.DB.QueryRowContext(ctx, `
		SELECT i.incarnation_id,i.created_at
		FROM current_processing_incarnation c
		JOIN processing_incarnations i ON i.incarnation_id=c.incarnation_id
		WHERE c.singleton=1`).Scan(&value.ID, &created)
	if err != nil {
		return ProcessingIncarnation{}, fmt.Errorf("reading current processing incarnation: %w", err)
	}
	value.CreatedAt, err = time.Parse(corestore.TimestampLayout, created)
	if err != nil {
		return ProcessingIncarnation{}, fmt.Errorf("reading current processing incarnation timestamp: %w", err)
	}
	return value, nil
}

func (s *Processing) GrantConsent(
	ctx context.Context, request ProcessingConsentGrantRequest,
) (ProcessingConsentGrant, error) {
	grants, err := s.GrantConsentSet(ctx, []ProcessingConsentGrantRequest{request})
	if err != nil {
		return ProcessingConsentGrant{}, fmt.Errorf("%w: %w", ErrInvalidProcessingConsentRequest, err)
	}
	return grants[0], nil
}

// MaxProcessingConsentGrants bounds one consent set: rendition and reranking,
// plus a source, automatic video, and query grant for every embedding binding a
// profile may declare.
const MaxProcessingConsentGrants = 2 + 3*document.MaxProcessingEmbeddings

// GrantConsentSet atomically records the independently scoped grants produced
// by one reviewed processing plan and gives them one status association.
func (s *Processing) GrantConsentSet(ctx context.Context, requests []ProcessingConsentGrantRequest) ([]ProcessingConsentGrant, error) {
	return s.grantConsentSet(ctx, requests, false, nil)
}

// GrantConsentSetIfUndecided grants only if every operation is undecided and the scope has no revocation.
func (s *Processing) GrantConsentSetIfUndecided(ctx context.Context, requests []ProcessingConsentGrantRequest) (bool, error) {
	_, err := s.grantConsentSet(ctx, requests, true, nil)
	if errors.Is(err, errConsentNotUndecided) {
		return false, nil
	}
	return err == nil, err
}

var errConsentNotUndecided = errors.New("processing consent is already decided")

// GrantInheritedConsentSet copies active source grants, or grants an undecided source and target.
func (s *Processing) GrantInheritedConsentSet(ctx context.Context, source []ProviderOperationAuthorizationRequest, target []ProcessingConsentGrantRequest) (bool, error) {
	if len(source) == 0 || len(source) > MaxProcessingConsentGrants {
		return false, ErrInvalidProcessingConsentRequest
	}
	_, err := s.grantConsentSet(ctx, target, false, source)
	if errors.Is(err, errConsentNotUndecided) {
		return false, nil
	}
	return err == nil, err
}

func (s *Processing) grantConsentSet(ctx context.Context, requests []ProcessingConsentGrantRequest, undecided bool, source []ProviderOperationAuthorizationRequest) ([]ProcessingConsentGrant, error) {
	if len(requests) == 0 || len(requests) > MaxProcessingConsentGrants {
		return nil, fmt.Errorf("processing consent set must contain between 1 and %d grants", MaxProcessingConsentGrants)
	}
	setID, err := corestore.NewUUIDv4()
	if err != nil {
		return nil, fmt.Errorf("granting processing consent set: %w", err)
	}
	type preparedGrant struct {
		authority  NormalizedConsentAuthority
		expiresRaw any
	}
	issuedAt := corestore.Now().UTC()
	issuedRaw := issuedAt.Format(corestore.TimestampLayout)
	prepared := make([]preparedGrant, len(requests))
	grants := make([]ProcessingConsentGrant, len(requests))
	for index, request := range requests {
		authority, err := NormalizeConsentAuthority(ProviderOperationAuthorizationRequest{
			Principal: request.Principal, Scope: request.Scope,
			ProfileFingerprint:      request.ProfileFingerprint,
			DisclosureFingerprint:   request.DisclosureFingerprint,
			InputClasses:            request.InputClasses,
			RetainedArtifactClasses: request.RetainedArtifactClasses,
		})
		if err != nil {
			return nil, err
		}
		id, err := corestore.NewUUIDv4()
		if err != nil {
			return nil, fmt.Errorf("granting processing consent set: %w", err)
		}
		var expiresRaw any
		var expiresAt *time.Time
		if request.ExpiresAt != nil {
			value := request.ExpiresAt.UTC()
			expiresRaw, expiresAt = value.Format(corestore.TimestampLayout), &value
		}
		prepared[index] = preparedGrant{authority: authority, expiresRaw: expiresRaw}
		grants[index] = ProcessingConsentGrant{ID: id, ConsentSetID: setID, VaultID: s.Vault,
			Principal: authority.Principal, Scope: authority.Scope,
			ProfileFingerprint: authority.Profile, DisclosureFingerprint: authority.Disclosure,
			InputClasses: authority.Inputs, RetainedArtifactClasses: authority.Retained,
			IssuedAt: issuedAt, ExpiresAt: expiresAt}
	}
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if undecided {
			if err := s.checkConsentUndecidedTx(ctx, tx, requests, issuedAt); err != nil {
				return err
			}
		}
		if source != nil {
			var expiry time.Time
			active, required := 0, 0
			for _, request := range source {
				if request.Principal != requests[0].Principal || request.Scope != requests[0].Scope {
					return ErrInvalidProcessingConsentRequest
				}
				authorization, err := s.AuthorizeProviderOperationTx(ctx, tx, request, issuedAt)
				if errors.Is(err, ErrProcessingConsentRequired) {
					if request.PriorAuthorization != nil {
						return errConsentNotUndecided
					}
					required++
					continue
				}
				if errors.Is(err, ErrProcessingConsentExpired) || errors.Is(err, ErrProcessingConsentRevoked) {
					return errConsentNotUndecided
				}
				if err != nil {
					return err
				}
				active++
				if !authorization.Expiry.IsZero() && (expiry.IsZero() || authorization.Expiry.Before(expiry)) {
					expiry = authorization.Expiry
				}
			}
			if active != 0 && required != 0 {
				return errConsentNotUndecided
			}
			if active == 0 {
				if err := s.checkConsentUndecidedTx(ctx, tx, requests, issuedAt); err != nil {
					return err
				}
			}
			for i, request := range requests {
				if request.Principal != source[0].Principal || request.Scope != source[0].Scope {
					return ErrInvalidProcessingConsentRequest
				}
				_, err := s.AuthorizeProviderOperationTx(ctx, tx, ProviderOperationAuthorizationRequest{Principal: request.Principal, Scope: request.Scope, ProfileFingerprint: request.ProfileFingerprint, DisclosureFingerprint: request.DisclosureFingerprint, InputClasses: request.InputClasses, RetainedArtifactClasses: request.RetainedArtifactClasses}, issuedAt)
				if !errors.Is(err, ErrProcessingConsentRequired) {
					if err == nil || errors.Is(err, ErrProcessingConsentExpired) || errors.Is(err, ErrProcessingConsentRevoked) {
						return errConsentNotUndecided
					}
					return err
				}
				if !expiry.IsZero() {
					prepared[i].expiresRaw = expiry.Format(corestore.TimestampLayout)
					grants[i].ExpiresAt = &expiry
				}
			}
		}
		for index := range prepared {
			item := prepared[index]
			if err := s.GrantConsentTx(ctx, tx, item.authority, issuedRaw,
				item.expiresRaw, &grants[index]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("granting processing consent set: %w", err)
	}
	return grants, nil
}

func (s *Processing) checkConsentUndecidedTx(ctx context.Context, tx *sql.Tx, requests []ProcessingConsentGrantRequest, now time.Time) error {
	for _, request := range requests {
		authority, err := NormalizeConsentAuthority(ProviderOperationAuthorizationRequest{Principal: request.Principal, Scope: request.Scope, ProfileFingerprint: request.ProfileFingerprint, DisclosureFingerprint: request.DisclosureFingerprint, InputClasses: request.InputClasses, RetainedArtifactClasses: request.RetainedArtifactClasses})
		if err != nil {
			return err
		}
		revoked, err := s.hasConsentRevocationTx(ctx, tx, authority.Principal, authority.Scope)
		if err != nil {
			return err
		}
		if revoked {
			return errConsentNotUndecided
		}
		_, err = AuthorizeProviderOperationTx(ctx, tx, s.Vault, ProviderOperationAuthorizationRequest{Principal: request.Principal, Scope: request.Scope, ProfileFingerprint: request.ProfileFingerprint, DisclosureFingerprint: request.DisclosureFingerprint, InputClasses: request.InputClasses, RetainedArtifactClasses: request.RetainedArtifactClasses}, now, s.PostgresSchema != "")
		if errors.Is(err, ErrProcessingConsentRequired) {
			continue
		}
		if err == nil || errors.Is(err, ErrProcessingConsentExpired) || errors.Is(err, ErrProcessingConsentRevoked) {
			return errConsentNotUndecided
		}
		return err
	}
	return nil
}

func (s *Processing) GrantConsentTx(
	ctx context.Context, tx *sql.Tx, authority NormalizedConsentAuthority,
	issuedRaw string, expiresRaw any, grant *ProcessingConsentGrant,
) error {
	incarnationID, err := currentProcessingIncarnationIDTx(ctx, tx)
	if err != nil {
		return err
	}
	grant.ProcessingIncarnationID = incarnationID
	grant.RevocationFence, err = consentRevocationFenceTx(ctx, tx, s.Vault,
		incarnationID, authority.Principal, authority.Scope, s.PostgresSchema != "")
	if err != nil {
		return err
	}
	// Clock ties or regressions must not let a random UUID select an older grant.
	var latest sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT MAX(issued_at) FROM processing_consent_grants
		WHERE vault_uid=$1 AND incarnation_id=$2 AND principal=$3 AND scope=$4
		AND profile_fingerprint=$5 AND disclosure_fingerprint=$6
		AND input_classes_json=$7 AND retained_classes_json=$8`, s.Vault, incarnationID,
		corestore.StoredString(s.PostgresSchema != "", authority.Principal), corestore.StoredString(s.PostgresSchema != "", authority.Scope), authority.Profile, authority.Disclosure,
		authority.InputsJSON, authority.RetainedJSON).Scan(&latest); err != nil {
		return fmt.Errorf("reading latest processing consent timestamp: %w", err)
	}
	if latest.Valid && issuedRaw <= latest.String {
		previous, err := time.Parse(corestore.TimestampLayout, latest.String)
		if err != nil {
			return fmt.Errorf("reading latest processing consent timestamp: %w", err)
		}
		grant.IssuedAt = previous.Add(time.Nanosecond)
		issuedRaw = grant.IssuedAt.Format(corestore.TimestampLayout)
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO processing_consent_grants(
			grant_id,consent_set_id,vault_uid,incarnation_id,principal,scope,profile_fingerprint,
			disclosure_fingerprint,input_classes_json,retained_classes_json,
			revocation_fence,issued_at,expires_at
		) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`, grant.ID, grant.ConsentSetID, grant.VaultID,
		grant.ProcessingIncarnationID, corestore.StoredString(s.PostgresSchema != "", grant.Principal), corestore.StoredString(s.PostgresSchema != "", grant.Scope),
		grant.ProfileFingerprint, grant.DisclosureFingerprint, authority.InputsJSON,
		authority.RetainedJSON, grant.RevocationFence, issuedRaw, expiresRaw)
	return err
}

func (s *Processing) RevokeConsent(
	ctx context.Context, request ProcessingConsentRevocationRequest,
) (ProcessingConsentRevocation, error) {
	principal, err := normalizeConsentLabel("principal", request.Principal)
	if err != nil {
		return ProcessingConsentRevocation{}, fmt.Errorf("%w: %w", ErrInvalidProcessingConsentRequest, err)
	}
	scope, err := normalizeConsentLabel("scope", request.Scope)
	if err != nil {
		return ProcessingConsentRevocation{}, fmt.Errorf("%w: %w", ErrInvalidProcessingConsentRequest, err)
	}
	id, err := corestore.NewUUIDv4()
	if err != nil {
		return ProcessingConsentRevocation{}, fmt.Errorf("revoking processing consent: %w", err)
	}
	revokedAt := corestore.Now().UTC()
	result := ProcessingConsentRevocation{
		ID: id, VaultID: s.Vault, Principal: principal, Scope: scope, RevokedAt: revokedAt,
	}
	// Order withdrawal against call registration and consent inheritance,
	// never provider execution.
	if err := s.ProviderEgressMu.Lock(ctx); err != nil {
		return ProcessingConsentRevocation{}, err
	}
	defer s.ProviderEgressMu.Unlock()
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		return s.revokeConsentTx(ctx, tx, principal, scope, &result)
	})
	if err != nil {
		return ProcessingConsentRevocation{}, fmt.Errorf("revoking processing consent: %w", err)
	}
	s.cancelProviderCalls(request)
	return result, nil
}

func (s *Processing) revokeConsentTx(
	ctx context.Context, tx *sql.Tx, principal, scope string,
	result *ProcessingConsentRevocation,
) error {
	var err error
	result.ProcessingIncarnationID, err = currentProcessingIncarnationIDTx(ctx, tx)
	if err != nil {
		return err
	}
	prior, err := consentRevocationFenceTx(ctx, tx, s.Vault,
		result.ProcessingIncarnationID, principal, scope, s.PostgresSchema != "")
	if err != nil {
		return err
	}
	result.Fence = prior + 1
	_, err = tx.ExecContext(ctx, `
		INSERT INTO processing_consent_revocations(
			revocation_id,vault_uid,incarnation_id,principal,scope,fence,revoked_at
		) VALUES($1,$2,$3,$4,$5,$6,$7)`, result.ID, result.VaultID,
		result.ProcessingIncarnationID, corestore.StoredString(s.PostgresSchema != "", principal), corestore.StoredString(s.PostgresSchema != "", scope), result.Fence,
		result.RevokedAt.Format(corestore.TimestampLayout))
	return err
}

// BeginProviderEgress checks consent and registers the call before a
// revocation can commit. The caller closes the fence after execution.
func (s *Processing) BeginProviderEgress(ctx context.Context, request ProviderOperationAuthorizationRequest) (ProviderOperationAuthorization, *ProviderEgressFence, error) {
	if err := s.ProviderEgressMu.RLock(ctx); err != nil {
		return ProviderOperationAuthorization{}, nil, err
	}
	defer s.ProviderEgressMu.RUnlock()
	authorization, err := s.AuthorizeProviderOperation(ctx, request)
	if err != nil {
		return ProviderOperationAuthorization{}, nil, err
	}
	return authorization, s.registerProviderCall(ctx, authorization), nil
}

func (s *Processing) AuthorizeProviderOperation(
	ctx context.Context, request ProviderOperationAuthorizationRequest,
) (_ ProviderOperationAuthorization, retErr error) {
	defer func() { retErr = corestore.PreserveCanceledDBError(ctx, retErr) }()
	if request.PriorAuthorization != nil {
		return ProviderOperationAuthorization{}, errors.New(
			"prior processing authorization can only be checked during atomic publication",
		)
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return ProviderOperationAuthorization{}, fmt.Errorf("authorizing provider operation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	authorization, err := s.AuthorizeProviderOperationTx(ctx, tx, request, corestore.Now().UTC())
	if err != nil {
		return ProviderOperationAuthorization{}, err
	}
	if err := tx.Commit(); err != nil {
		return ProviderOperationAuthorization{}, fmt.Errorf("authorizing provider operation: %w", err)
	}
	return authorization, nil
}

// AuthorizeProviderOperationFromConsentSet selects the independently scoped
// grant recorded with one already admitted stage. Later grant renewals cannot
// move a processing request to another reviewed consent set.
func (s *Processing) AuthorizeProviderOperationFromConsentSet(ctx context.Context,
	admittedGrantID string, request ProviderOperationAuthorizationRequest,
) (_ ProviderOperationAuthorization, retErr error) {
	defer func() { retErr = corestore.PreserveCanceledDBError(ctx, retErr) }()
	if request.PriorAuthorization != nil {
		return ProviderOperationAuthorization{}, errors.New(
			"prior processing authorization cannot select a consent set",
		)
	}
	if err := corestore.ValidateUUIDv4(admittedGrantID); err != nil {
		return ProviderOperationAuthorization{}, ErrProcessingConsentRequired
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return ProviderOperationAuthorization{}, fmt.Errorf("authorizing provider operation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	authorization, err := authorizeProviderOperationInConsentSetTx(
		ctx, tx, s.Vault, request, corestore.Now().UTC(), admittedGrantID, s.PostgresSchema != "")
	if err != nil {
		return ProviderOperationAuthorization{}, err
	}
	if err := tx.Commit(); err != nil {
		return ProviderOperationAuthorization{}, fmt.Errorf("authorizing provider operation: %w", err)
	}
	return authorization, nil
}

func (s *Processing) AuthorizeProviderOperationTx(
	ctx context.Context, tx *sql.Tx, request ProviderOperationAuthorizationRequest, now time.Time,
) (ProviderOperationAuthorization, error) {
	return AuthorizeProviderOperationTx(ctx, tx, s.Vault, request, now, s.PostgresSchema != "")
}

func AuthorizeProviderOperationTx(
	ctx context.Context, querier corestore.MetadataQuerier, vaultID string,
	request ProviderOperationAuthorizationRequest, now time.Time, postgres bool,
) (_ ProviderOperationAuthorization, retErr error) {
	return authorizeProviderOperationInConsentSetTx(ctx, querier, vaultID, request, now, "", postgres)
}

func authorizeProviderOperationInConsentSetTx(
	ctx context.Context, querier corestore.MetadataQuerier, vaultID string,
	request ProviderOperationAuthorizationRequest, now time.Time, admittedGrantID string, postgres bool,
) (_ ProviderOperationAuthorization, retErr error) {
	authority, err := NormalizeConsentAuthority(request)
	if err != nil {
		return ProviderOperationAuthorization{}, err
	}
	incarnationID, err := currentProcessingIncarnationIDTx(ctx, querier)
	if err != nil {
		return ProviderOperationAuthorization{}, err
	}
	fence, err := consentRevocationFenceTx(ctx, querier, vaultID, incarnationID,
		authority.Principal, authority.Scope, postgres)
	if err != nil {
		return ProviderOperationAuthorization{}, err
	}
	if request.PriorAuthorization != nil &&
		(request.PriorAuthorization.ProcessingIncarnationID != incarnationID ||
			request.PriorAuthorization.RevocationFence != fence) {
		return ProviderOperationAuthorization{}, ErrProcessingConsentRevoked
	}
	statement := `
		SELECT grant_id,revocation_fence,expires_at
		FROM processing_consent_grants
		WHERE vault_uid=$1 AND incarnation_id=$2 AND principal=$3 AND scope=$4
		  AND profile_fingerprint=$5 AND disclosure_fingerprint=$6
		  AND input_classes_json=$7 AND retained_classes_json=$8`
	args := []any{vaultID, incarnationID,
		corestore.StoredString(postgres, authority.Principal), corestore.StoredString(postgres, authority.Scope), authority.Profile, authority.Disclosure,
		authority.InputsJSON, authority.RetainedJSON}
	if request.PriorAuthorization != nil {
		statement += ` AND grant_id=$9`
		args = append(args, request.PriorAuthorization.GrantID)
	}
	if admittedGrantID != "" {
		statement += fmt.Sprintf(` AND consent_set_id=(
			SELECT consent_set_id FROM processing_consent_grants
			WHERE grant_id=$%d AND vault_uid=$1 AND incarnation_id=$2
		)`, len(args)+1)
		args = append(args, admittedGrantID)
	}
	statement += ` ORDER BY issued_at DESC,grant_id DESC`
	rows, err := querier.QueryContext(ctx, statement, args...)
	if err != nil {
		return ProviderOperationAuthorization{}, fmt.Errorf("authorizing provider operation: %w", err)
	}
	defer func() { _ = rows.Close() }()
	foundCurrentFence, foundRevoked := false, false
	for rows.Next() {
		var grantID string
		var grantFence int64
		var expires sql.NullString
		if err := rows.Scan(&grantID, &grantFence, &expires); err != nil {
			return ProviderOperationAuthorization{}, fmt.Errorf("authorizing provider operation: %w", err)
		}
		if grantFence != fence {
			foundRevoked = true
			continue
		}
		foundCurrentFence = true
		var expiry time.Time
		if expires.Valid {
			expiry, err = time.Parse(corestore.TimestampLayout, expires.String)
			if err != nil {
				return ProviderOperationAuthorization{}, fmt.Errorf("authorizing provider operation: invalid grant expiry: %w", err)
			}
			if !expiry.After(now) {
				continue
			}
		}
		return ProviderOperationAuthorization{
			subject: ProcessingConsentRevocationRequest{Principal: authority.Principal, Scope: authority.Scope},
			GrantID: grantID, ProcessingIncarnationID: incarnationID,
			RevocationFence: fence, AuthorizedAt: now, Expiry: expiry,
		}, nil
	}
	if err := rows.Err(); err != nil {
		return ProviderOperationAuthorization{}, fmt.Errorf("authorizing provider operation: %w", err)
	}
	if foundCurrentFence {
		return ProviderOperationAuthorization{}, ErrProcessingConsentExpired
	}
	if foundRevoked {
		return ProviderOperationAuthorization{}, ErrProcessingConsentRevoked
	}
	return ProviderOperationAuthorization{}, ErrProcessingConsentRequired
}

func currentProcessingIncarnationIDTx(
	ctx context.Context, tx interface {
		QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	},
) (string, error) {
	var id string
	if err := tx.QueryRowContext(ctx,
		`SELECT incarnation_id FROM current_processing_incarnation WHERE singleton=1`).Scan(&id); err != nil {
		return "", fmt.Errorf("reading current processing incarnation: %w", err)
	}
	return id, nil
}

func consentRevocationFenceTx(
	ctx context.Context, tx interface {
		QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	},
	vaultID, incarnationID, principal, scope string, postgres bool,
) (int64, error) {
	var fence int64
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(MAX(fence),0) FROM processing_consent_revocations
		WHERE vault_uid=$1 AND incarnation_id=$2 AND principal=$3 AND scope=$4`,
		vaultID, incarnationID, corestore.StoredString(postgres, principal), corestore.StoredString(postgres, scope)).Scan(&fence); err != nil {
		return 0, fmt.Errorf("reading processing consent revocation fence: %w", err)
	}
	return fence, nil
}

// HasConsentRevocation includes withdrawals made before a restore. Only an
// explicit grant in the new incarnation can authorize that scope again.
func (s *Processing) HasConsentRevocation(ctx context.Context, principal, scope string) (bool, error) {
	principal, err := normalizeConsentLabel("principal", principal)
	if err != nil {
		return false, err
	}
	scope, err = normalizeConsentLabel("scope", scope)
	if err != nil {
		return false, err
	}
	var revoked bool
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		revoked, err = s.hasConsentRevocationTx(ctx, tx, principal, scope)
		return err
	})
	return revoked, err
}

func (s *Processing) hasConsentRevocationTx(ctx context.Context, tx *sql.Tx, principal, scope string) (bool, error) {
	postgres := s.PostgresSchema != ""
	var revoked bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM processing_consent_revocations
		WHERE vault_uid=$1 AND principal=$2 AND scope=$3)`, s.Vault,
		corestore.StoredString(postgres, principal), corestore.StoredString(postgres, scope)).Scan(&revoked)
	return revoked, err
}

// DisclosureDecision is what a person last decided about a disclosure under any
// version of its profile.
type DisclosureDecision struct {
	Decided bool
	// Allowed is false after a revocation or when every grant has expired.
	Allowed bool
	// Recheck the exact grant selected for inheritance, even if the
	// source profile has a newer grant with a different expiry.
	ActiveProfileFingerprint string
	ActiveGrant              *ProviderOperationAuthorization
	// ExpiresAt is nil when a grant has no end date.
	ExpiresAt *time.Time
}

// LastDisclosureDecision reads the decision that a new version of a profile
// must keep.
func (s *Processing) LastDisclosureDecision(ctx context.Context, principal, scope, disclosure string) (DisclosureDecision, error) {
	var decision DisclosureDecision
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		decision = DisclosureDecision{}
		incarnation, err := currentProcessingIncarnationIDTx(ctx, tx)
		if err != nil {
			return err
		}
		postgres := s.PostgresSchema != ""
		fence, err := consentRevocationFenceTx(ctx, tx, s.Vault, incarnation, principal, scope, postgres)
		if err != nil {
			return err
		}
		// A grant without an end date sorts first, then the latest end date.
		var grantFence int64
		var profile, grantID string
		var expires sql.NullString
		err = tx.QueryRowContext(ctx, `
			SELECT revocation_fence,expires_at,profile_fingerprint,grant_id FROM processing_consent_grants
			WHERE vault_uid=$1 AND incarnation_id=$2 AND principal=$3 AND scope=$4 AND disclosure_fingerprint=$5
			ORDER BY revocation_fence DESC,CASE WHEN expires_at IS NULL THEN 0 ELSE 1 END,expires_at DESC
			LIMIT 1`,
			s.Vault, incarnation, corestore.StoredString(postgres, principal), corestore.StoredString(postgres, scope), disclosure).Scan(&grantFence, &expires, &profile, &grantID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("reading earlier processing consent: %w", err)
		}
		decision.Decided = true
		decision.Allowed = grantFence == fence
		if expires.Valid {
			expiry, err := time.Parse(corestore.TimestampLayout, expires.String)
			if err != nil {
				return fmt.Errorf("reading earlier processing consent: invalid grant expiry: %w", err)
			}
			decision.ExpiresAt = &expiry
			decision.Allowed = decision.Allowed && expiry.After(corestore.Now())
		}
		if decision.Allowed {
			decision.ActiveProfileFingerprint = profile
			decision.ActiveGrant = &ProviderOperationAuthorization{
				GrantID: grantID, ProcessingIncarnationID: incarnation, RevocationFence: grantFence,
			}
		}
		return nil
	})
	return decision, err
}

func NormalizeConsentAuthority(
	request ProviderOperationAuthorizationRequest,
) (NormalizedConsentAuthority, error) {
	principal, err := normalizeConsentLabel("principal", request.Principal)
	if err != nil {
		return NormalizedConsentAuthority{}, err
	}
	scope, err := normalizeConsentLabel("scope", request.Scope)
	if err != nil {
		return NormalizedConsentAuthority{}, err
	}
	if err := ValidateCatalogSHA256(request.ProfileFingerprint, "processing consent profile fingerprint"); err != nil {
		return NormalizedConsentAuthority{}, err
	}
	if err := ValidateCatalogSHA256(request.DisclosureFingerprint, "processing consent disclosure fingerprint"); err != nil {
		return NormalizedConsentAuthority{}, err
	}
	inputs, inputsJSON, err := normalizeConsentClasses("input", request.InputClasses, true)
	if err != nil {
		return NormalizedConsentAuthority{}, err
	}
	retained, retainedJSON, err := normalizeConsentClasses("retained artifact", request.RetainedArtifactClasses, false)
	if err != nil {
		return NormalizedConsentAuthority{}, err
	}
	return NormalizedConsentAuthority{
		Principal: principal, Scope: scope, Profile: request.ProfileFingerprint,
		Disclosure: request.DisclosureFingerprint, Inputs: inputs, Retained: retained,
		InputsJSON: inputsJSON, RetainedJSON: retainedJSON,
	}, nil
}

func normalizeConsentLabel(subject, value string) (string, error) {
	if !utf8.ValidString(value) || value == "" || len(value) > 256 || strings.TrimSpace(value) != value {
		return "", fmt.Errorf("processing consent %s must be 1 to 256 UTF-8 bytes without surrounding whitespace", subject)
	}
	return value, nil
}

func normalizeConsentClasses(subject string, values []string, required bool) ([]string, string, error) {
	if (required && len(values) == 0) || len(values) > 64 {
		return nil, "", fmt.Errorf("processing consent %s classes have an invalid count", subject)
	}
	result := slices.Clone(values)
	if result == nil {
		result = []string{}
	}
	for _, value := range result {
		if !utf8.ValidString(value) || value == "" || len(value) > 128 || strings.TrimSpace(value) != value {
			return nil, "", fmt.Errorf("processing consent %s class must be 1 to 128 UTF-8 bytes without surrounding whitespace", subject)
		}
	}
	slices.Sort(result)
	result = slices.Compact(result)
	encoded, err := json.Marshal(result)
	if err != nil {
		return nil, "", fmt.Errorf("encoding processing consent %s classes: %w", subject, err)
	}
	return result, string(encoded), nil
}

// ProviderEgressFence carries cancellation for a single authorized operation.
type ProviderEgressFence struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	calls  *sync.Map
}

// registerProviderCall runs under ProviderEgressMu's read lock.
func (s *Processing) registerProviderCall(ctx context.Context, auth ProviderOperationAuthorization) *ProviderEgressFence {
	ctx, cancel := context.WithCancelCause(ctx)
	fence := &ProviderEgressFence{ctx: ctx, cancel: cancel, calls: &s.providerCalls}
	s.providerCalls.Store(fence, auth.subject)
	return fence
}

// cancelProviderCalls runs under the write lock after the withdrawal commits.
func (s *Processing) cancelProviderCalls(subject ProcessingConsentRevocationRequest) {
	s.providerCalls.Range(func(key, value any) bool {
		if fence, ok := key.(*ProviderEgressFence); ok && value == subject {
			fence.cancel(ErrProcessingConsentRevoked)
		}
		return true
	})
}

func (fence *ProviderEgressFence) ProviderContext(ctx context.Context) context.Context {
	if fence == nil {
		return ctx
	}
	return fence.ctx
}

func (fence *ProviderEgressFence) Close() {
	if fence != nil {
		fence.calls.Delete(fence)
		fence.cancel(nil)
	}
}
