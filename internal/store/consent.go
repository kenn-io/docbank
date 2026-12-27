package store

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
	GrantID                 string
	ProcessingIncarnationID string
	RevocationFence         int64
	AuthorizedAt            time.Time
	expiresAt               time.Time
}

// ExpiresAt returns the selected grant's expiry, or nil for a grant without one.
func (authorization ProviderOperationAuthorization) ExpiresAt() *time.Time {
	if authorization.expiresAt.IsZero() {
		return nil
	}
	expiry := authorization.expiresAt
	return &expiry
}

type normalizedConsentAuthority struct {
	principal, scope, profile, disclosure string
	inputs, retained                      []string
	inputsJSON, retainedJSON              string
}

// ensureProcessingIncarnationTx activates source, or a fresh incarnation when
// source is nil, unless the store already has a current incarnation.
func ensureProcessingIncarnationTx(ctx context.Context, tx *sql.Tx, source *metadataProcessingIncarnation) error {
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
	id, err := newUUIDv4()
	if err != nil {
		return fmt.Errorf("creating processing incarnation: %w", err)
	}
	createdAt := nowRFC3339()
	if source != nil {
		if err := validateMetadataProcessingIncarnation(*source); err != nil {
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

func (s *Store) CurrentProcessingIncarnation(ctx context.Context) (ProcessingIncarnation, error) {
	var value ProcessingIncarnation
	var created string
	err := s.db.QueryRowContext(ctx, `
		SELECT i.incarnation_id,i.created_at
		FROM current_processing_incarnation c
		JOIN processing_incarnations i ON i.incarnation_id=c.incarnation_id
		WHERE c.singleton=1`).Scan(&value.ID, &created)
	if err != nil {
		return ProcessingIncarnation{}, fmt.Errorf("reading current processing incarnation: %w", err)
	}
	value.CreatedAt, err = time.Parse(timestampLayout, created)
	if err != nil {
		return ProcessingIncarnation{}, fmt.Errorf("reading current processing incarnation timestamp: %w", err)
	}
	return value, nil
}

func (s *Store) GrantConsent(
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
func (s *Store) GrantConsentSet(ctx context.Context, requests []ProcessingConsentGrantRequest) ([]ProcessingConsentGrant, error) {
	return s.grantConsentSet(ctx, requests, false, nil)
}

// GrantConsentSetIfUndecided grants only if every operation is undecided and the scope has no revocation.
func (s *Store) GrantConsentSetIfUndecided(ctx context.Context, requests []ProcessingConsentGrantRequest) (bool, error) {
	_, err := s.grantConsentSet(ctx, requests, true, nil)
	if errors.Is(err, errConsentNotUndecided) {
		return false, nil
	}
	return err == nil, err
}

var errConsentNotUndecided = errors.New("processing consent is already decided")

// GrantInheritedConsentSet copies active source grants, or grants an undecided source and target.
func (s *Store) GrantInheritedConsentSet(ctx context.Context, source []ProviderOperationAuthorizationRequest, target []ProcessingConsentGrantRequest) (bool, error) {
	if len(source) == 0 || len(source) > MaxProcessingConsentGrants {
		return false, ErrInvalidProcessingConsentRequest
	}
	_, err := s.grantConsentSet(ctx, target, false, source)
	if errors.Is(err, errConsentNotUndecided) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) grantConsentSet(ctx context.Context, requests []ProcessingConsentGrantRequest, undecided bool, source []ProviderOperationAuthorizationRequest) ([]ProcessingConsentGrant, error) {
	if len(requests) == 0 || len(requests) > MaxProcessingConsentGrants {
		return nil, fmt.Errorf("processing consent set must contain between 1 and %d grants", MaxProcessingConsentGrants)
	}
	setID, err := newUUIDv4()
	if err != nil {
		return nil, fmt.Errorf("granting processing consent set: %w", err)
	}
	type preparedGrant struct {
		authority  normalizedConsentAuthority
		expiresRaw any
	}
	issuedAt := Now().UTC()
	issuedRaw := issuedAt.Format(timestampLayout)
	prepared := make([]preparedGrant, len(requests))
	grants := make([]ProcessingConsentGrant, len(requests))
	for index, request := range requests {
		authority, err := normalizeConsentAuthority(ProviderOperationAuthorizationRequest{
			Principal: request.Principal, Scope: request.Scope,
			ProfileFingerprint:      request.ProfileFingerprint,
			DisclosureFingerprint:   request.DisclosureFingerprint,
			InputClasses:            request.InputClasses,
			RetainedArtifactClasses: request.RetainedArtifactClasses,
		})
		if err != nil {
			return nil, err
		}
		id, err := newUUIDv4()
		if err != nil {
			return nil, fmt.Errorf("granting processing consent set: %w", err)
		}
		var expiresRaw any
		var expiresAt *time.Time
		if request.ExpiresAt != nil {
			value := request.ExpiresAt.UTC()
			expiresRaw, expiresAt = value.Format(timestampLayout), &value
		}
		prepared[index] = preparedGrant{authority: authority, expiresRaw: expiresRaw}
		grants[index] = ProcessingConsentGrant{ID: id, ConsentSetID: setID, VaultID: s.vaultID,
			Principal: authority.principal, Scope: authority.scope,
			ProfileFingerprint: authority.profile, DisclosureFingerprint: authority.disclosure,
			InputClasses: authority.inputs, RetainedArtifactClasses: authority.retained,
			IssuedAt: issuedAt, ExpiresAt: expiresAt}
	}
	err = s.withStorageTx(ctx, func(tx *sql.Tx) error {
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
				authorization, err := s.authorizeProviderOperationTx(ctx, tx, request, issuedAt)
				if errors.Is(err, ErrProcessingConsentRequired) {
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
				if !authorization.expiresAt.IsZero() && (expiry.IsZero() || authorization.expiresAt.Before(expiry)) {
					expiry = authorization.expiresAt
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
				_, err := s.authorizeProviderOperationTx(ctx, tx, ProviderOperationAuthorizationRequest{Principal: request.Principal, Scope: request.Scope, ProfileFingerprint: request.ProfileFingerprint, DisclosureFingerprint: request.DisclosureFingerprint, InputClasses: request.InputClasses, RetainedArtifactClasses: request.RetainedArtifactClasses}, issuedAt)
				if !errors.Is(err, ErrProcessingConsentRequired) {
					if err == nil || errors.Is(err, ErrProcessingConsentExpired) || errors.Is(err, ErrProcessingConsentRevoked) {
						return errConsentNotUndecided
					}
					return err
				}
				if !expiry.IsZero() {
					prepared[i].expiresRaw = expiry.Format(timestampLayout)
					grants[i].ExpiresAt = &expiry
				}
			}
		}
		for index := range prepared {
			item := prepared[index]
			if err := s.grantConsentTx(ctx, tx, item.authority, issuedRaw,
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

func (s *Store) checkConsentUndecidedTx(ctx context.Context, tx *sql.Tx, requests []ProcessingConsentGrantRequest, now time.Time) error {
	incarnation, err := currentProcessingIncarnationIDTx(ctx, tx)
	if err != nil {
		return err
	}
	for _, request := range requests {
		authority, err := normalizeConsentAuthority(ProviderOperationAuthorizationRequest{Principal: request.Principal, Scope: request.Scope, ProfileFingerprint: request.ProfileFingerprint, DisclosureFingerprint: request.DisclosureFingerprint, InputClasses: request.InputClasses, RetainedArtifactClasses: request.RetainedArtifactClasses})
		if err != nil {
			return err
		}
		fence, err := consentRevocationFenceTx(ctx, tx, s.vaultID, incarnation, authority.principal, authority.scope, s.postgresSchema != "")
		if err != nil {
			return err
		}
		if fence != 0 {
			return errConsentNotUndecided
		}
		_, err = authorizeProviderOperationTx(ctx, tx, s.vaultID, ProviderOperationAuthorizationRequest{Principal: request.Principal, Scope: request.Scope, ProfileFingerprint: request.ProfileFingerprint, DisclosureFingerprint: request.DisclosureFingerprint, InputClasses: request.InputClasses, RetainedArtifactClasses: request.RetainedArtifactClasses}, now, s.postgresSchema != "")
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

func (s *Store) grantConsentTx(
	ctx context.Context, tx *sql.Tx, authority normalizedConsentAuthority,
	issuedRaw string, expiresRaw any, grant *ProcessingConsentGrant,
) error {
	incarnationID, err := currentProcessingIncarnationIDTx(ctx, tx)
	if err != nil {
		return err
	}
	grant.ProcessingIncarnationID = incarnationID
	grant.RevocationFence, err = consentRevocationFenceTx(ctx, tx, s.vaultID,
		incarnationID, authority.principal, authority.scope, s.postgresSchema != "")
	if err != nil {
		return err
	}
	// Clock ties or regressions must not let a random UUID select an older grant.
	var latest sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT MAX(issued_at) FROM processing_consent_grants
		WHERE vault_uid=$1 AND incarnation_id=$2 AND principal=$3 AND scope=$4
		AND profile_fingerprint=$5 AND disclosure_fingerprint=$6
		AND input_classes_json=$7 AND retained_classes_json=$8`, s.vaultID, incarnationID,
		storedString(s.postgresSchema != "", authority.principal), storedString(s.postgresSchema != "", authority.scope), authority.profile, authority.disclosure,
		authority.inputsJSON, authority.retainedJSON).Scan(&latest); err != nil {
		return fmt.Errorf("reading latest processing consent timestamp: %w", err)
	}
	if latest.Valid && issuedRaw <= latest.String {
		previous, err := time.Parse(timestampLayout, latest.String)
		if err != nil {
			return fmt.Errorf("reading latest processing consent timestamp: %w", err)
		}
		grant.IssuedAt = previous.Add(time.Nanosecond)
		issuedRaw = grant.IssuedAt.Format(timestampLayout)
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO processing_consent_grants(
			grant_id,consent_set_id,vault_uid,incarnation_id,principal,scope,profile_fingerprint,
			disclosure_fingerprint,input_classes_json,retained_classes_json,
			revocation_fence,issued_at,expires_at
		) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`, grant.ID, grant.ConsentSetID, grant.VaultID,
		grant.ProcessingIncarnationID, storedString(s.postgresSchema != "", grant.Principal), storedString(s.postgresSchema != "", grant.Scope),
		grant.ProfileFingerprint, grant.DisclosureFingerprint, authority.inputsJSON,
		authority.retainedJSON, grant.RevocationFence, issuedRaw, expiresRaw)
	return err
}

func (s *Store) RevokeConsent(
	ctx context.Context, request ProcessingConsentRevocationRequest,
) (ProcessingConsentRevocation, error) {
	if err := s.providerEgressMu.Lock(ctx); err != nil {
		return ProcessingConsentRevocation{}, err
	}
	defer s.providerEgressMu.Unlock()

	principal, err := normalizeConsentLabel("principal", request.Principal)
	if err != nil {
		return ProcessingConsentRevocation{}, fmt.Errorf("%w: %w", ErrInvalidProcessingConsentRequest, err)
	}
	scope, err := normalizeConsentLabel("scope", request.Scope)
	if err != nil {
		return ProcessingConsentRevocation{}, fmt.Errorf("%w: %w", ErrInvalidProcessingConsentRequest, err)
	}
	id, err := newUUIDv4()
	if err != nil {
		return ProcessingConsentRevocation{}, fmt.Errorf("revoking processing consent: %w", err)
	}
	revokedAt := Now().UTC()
	result := ProcessingConsentRevocation{
		ID: id, VaultID: s.vaultID, Principal: principal, Scope: scope, RevokedAt: revokedAt,
	}
	err = s.withStorageTx(ctx, func(tx *sql.Tx) error {
		return s.revokeConsentTx(ctx, tx, principal, scope, &result)
	})
	if err != nil {
		return ProcessingConsentRevocation{}, fmt.Errorf("revoking processing consent: %w", err)
	}
	return result, nil
}

func (s *Store) revokeConsentTx(
	ctx context.Context, tx *sql.Tx, principal, scope string,
	result *ProcessingConsentRevocation,
) error {
	var err error
	result.ProcessingIncarnationID, err = currentProcessingIncarnationIDTx(ctx, tx)
	if err != nil {
		return err
	}
	prior, err := consentRevocationFenceTx(ctx, tx, s.vaultID,
		result.ProcessingIncarnationID, principal, scope, s.postgresSchema != "")
	if err != nil {
		return err
	}
	result.Fence = prior + 1
	_, err = tx.ExecContext(ctx, `
		INSERT INTO processing_consent_revocations(
			revocation_id,vault_uid,incarnation_id,principal,scope,fence,revoked_at
		) VALUES($1,$2,$3,$4,$5,$6,$7)`, result.ID, result.VaultID,
		result.ProcessingIncarnationID, storedString(s.postgresSchema != "", principal), storedString(s.postgresSchema != "", scope), result.Fence,
		result.RevokedAt.Format(timestampLayout))
	return err
}

// BeginProviderEgress checks durable consent while holding the shared revocation
// fence. The caller must close the returned fence after provider execution.
func (s *Store) BeginProviderEgress(ctx context.Context, request ProviderOperationAuthorizationRequest) (ProviderOperationAuthorization, *ProviderEgressFence, error) {
	if err := s.providerEgressMu.RLock(ctx); err != nil {
		return ProviderOperationAuthorization{}, nil, err
	}
	fence := &ProviderEgressFence{release: s.providerEgressMu.RUnlock}
	authorization, err := s.AuthorizeProviderOperation(ctx, request)
	if err != nil {
		fence.Close()
		return ProviderOperationAuthorization{}, nil, err
	}
	return authorization, fence, nil
}

func (s *Store) AuthorizeProviderOperation(
	ctx context.Context, request ProviderOperationAuthorizationRequest,
) (_ ProviderOperationAuthorization, retErr error) {
	defer func() { retErr = preserveCanceledDBError(ctx, retErr) }()
	if request.PriorAuthorization != nil {
		return ProviderOperationAuthorization{}, errors.New(
			"prior processing authorization can only be checked during atomic publication",
		)
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return ProviderOperationAuthorization{}, fmt.Errorf("authorizing provider operation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	authorization, err := s.authorizeProviderOperationTx(ctx, tx, request, Now().UTC())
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
func (s *Store) AuthorizeProviderOperationFromConsentSet(ctx context.Context,
	admittedGrantID string, request ProviderOperationAuthorizationRequest,
) (_ ProviderOperationAuthorization, retErr error) {
	defer func() { retErr = preserveCanceledDBError(ctx, retErr) }()
	if request.PriorAuthorization != nil {
		return ProviderOperationAuthorization{}, errors.New(
			"prior processing authorization cannot select a consent set",
		)
	}
	if err := validateUUIDv4(admittedGrantID); err != nil {
		return ProviderOperationAuthorization{}, ErrProcessingConsentRequired
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return ProviderOperationAuthorization{}, fmt.Errorf("authorizing provider operation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	authorization, err := authorizeProviderOperationInConsentSetTx(
		ctx, tx, s.vaultID, request, Now().UTC(), admittedGrantID, s.postgresSchema != "")
	if err != nil {
		return ProviderOperationAuthorization{}, err
	}
	if err := tx.Commit(); err != nil {
		return ProviderOperationAuthorization{}, fmt.Errorf("authorizing provider operation: %w", err)
	}
	return authorization, nil
}

func (s *Store) authorizeProviderOperationTx(
	ctx context.Context, tx *sql.Tx, request ProviderOperationAuthorizationRequest, now time.Time,
) (ProviderOperationAuthorization, error) {
	return authorizeProviderOperationTx(ctx, tx, s.vaultID, request, now, s.postgresSchema != "")
}

func authorizeProviderOperationTx(
	ctx context.Context, querier metadataQuerier, vaultID string,
	request ProviderOperationAuthorizationRequest, now time.Time, postgres bool,
) (_ ProviderOperationAuthorization, retErr error) {
	return authorizeProviderOperationInConsentSetTx(ctx, querier, vaultID, request, now, "", postgres)
}

func authorizeProviderOperationInConsentSetTx(
	ctx context.Context, querier metadataQuerier, vaultID string,
	request ProviderOperationAuthorizationRequest, now time.Time, admittedGrantID string, postgres bool,
) (_ ProviderOperationAuthorization, retErr error) {
	authority, err := normalizeConsentAuthority(request)
	if err != nil {
		return ProviderOperationAuthorization{}, err
	}
	incarnationID, err := currentProcessingIncarnationIDTx(ctx, querier)
	if err != nil {
		return ProviderOperationAuthorization{}, err
	}
	fence, err := consentRevocationFenceTx(ctx, querier, vaultID, incarnationID,
		authority.principal, authority.scope, postgres)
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
		storedString(postgres, authority.principal), storedString(postgres, authority.scope), authority.profile, authority.disclosure,
		authority.inputsJSON, authority.retainedJSON}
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
			expiry, err = time.Parse(timestampLayout, expires.String)
			if err != nil {
				return ProviderOperationAuthorization{}, fmt.Errorf("authorizing provider operation: invalid grant expiry: %w", err)
			}
			if !expiry.After(now) {
				continue
			}
		}
		return ProviderOperationAuthorization{
			GrantID: grantID, ProcessingIncarnationID: incarnationID,
			RevocationFence: fence, AuthorizedAt: now, expiresAt: expiry,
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
		vaultID, incarnationID, storedString(postgres, principal), storedString(postgres, scope)).Scan(&fence); err != nil {
		return 0, fmt.Errorf("reading processing consent revocation fence: %w", err)
	}
	return fence, nil
}

// HasConsentRevocation reports whether the current vault incarnation has a fence.
func (s *Store) HasConsentRevocation(ctx context.Context, principal, scope string) (bool, error) {
	principal, err := normalizeConsentLabel("principal", principal)
	if err != nil {
		return false, err
	}
	scope, err = normalizeConsentLabel("scope", scope)
	if err != nil {
		return false, err
	}
	var fence int64
	err = s.withStorageTx(ctx, func(tx *sql.Tx) error {
		incarnation, err := currentProcessingIncarnationIDTx(ctx, tx)
		if err != nil {
			return err
		}
		fence, err = consentRevocationFenceTx(ctx, tx, s.vaultID, incarnation, principal, scope, s.postgresSchema != "")
		return err
	})
	return fence != 0, err
}

// DisclosureDecision is what a person last decided about a disclosure under any
// version of its profile.
type DisclosureDecision struct {
	Decided bool
	// Allowed is false after a revocation or when every grant has expired.
	Allowed bool
	// ExpiresAt is nil when a grant has no end date.
	ExpiresAt *time.Time
}

// LastDisclosureDecision reads the decision that a new version of a profile
// must keep.
func (s *Store) LastDisclosureDecision(ctx context.Context, principal, scope, disclosure string) (DisclosureDecision, error) {
	var decision DisclosureDecision
	err := s.withStorageTx(ctx, func(tx *sql.Tx) error {
		decision = DisclosureDecision{}
		incarnation, err := currentProcessingIncarnationIDTx(ctx, tx)
		if err != nil {
			return err
		}
		postgres := s.postgresSchema != ""
		fence, err := consentRevocationFenceTx(ctx, tx, s.vaultID, incarnation, principal, scope, postgres)
		if err != nil {
			return err
		}
		// A grant without an end date sorts first, then the latest end date.
		var grantFence int64
		var expires sql.NullString
		err = tx.QueryRowContext(ctx, `
			SELECT revocation_fence,expires_at FROM processing_consent_grants
			WHERE vault_uid=$1 AND incarnation_id=$2 AND principal=$3 AND scope=$4 AND disclosure_fingerprint=$5
			ORDER BY revocation_fence DESC,CASE WHEN expires_at IS NULL THEN 0 ELSE 1 END,expires_at DESC
			LIMIT 1`,
			s.vaultID, incarnation, storedString(postgres, principal), storedString(postgres, scope), disclosure).Scan(&grantFence, &expires)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("reading earlier processing consent: %w", err)
		}
		decision.Decided = true
		decision.Allowed = grantFence == fence
		if expires.Valid {
			expiry, err := time.Parse(timestampLayout, expires.String)
			if err != nil {
				return fmt.Errorf("reading earlier processing consent: invalid grant expiry: %w", err)
			}
			decision.ExpiresAt = &expiry
			decision.Allowed = decision.Allowed && expiry.After(Now())
		}
		return nil
	})
	return decision, err
}

func normalizeConsentAuthority(
	request ProviderOperationAuthorizationRequest,
) (normalizedConsentAuthority, error) {
	principal, err := normalizeConsentLabel("principal", request.Principal)
	if err != nil {
		return normalizedConsentAuthority{}, err
	}
	scope, err := normalizeConsentLabel("scope", request.Scope)
	if err != nil {
		return normalizedConsentAuthority{}, err
	}
	if err := validateCatalogSHA256(request.ProfileFingerprint, "processing consent profile fingerprint"); err != nil {
		return normalizedConsentAuthority{}, err
	}
	if err := validateCatalogSHA256(request.DisclosureFingerprint, "processing consent disclosure fingerprint"); err != nil {
		return normalizedConsentAuthority{}, err
	}
	inputs, inputsJSON, err := normalizeConsentClasses("input", request.InputClasses, true)
	if err != nil {
		return normalizedConsentAuthority{}, err
	}
	retained, retainedJSON, err := normalizeConsentClasses("retained artifact", request.RetainedArtifactClasses, false)
	if err != nil {
		return normalizedConsentAuthority{}, err
	}
	return normalizedConsentAuthority{
		principal: principal, scope: scope, profile: request.ProfileFingerprint,
		disclosure: request.DisclosureFingerprint, inputs: inputs, retained: retained,
		inputsJSON: inputsJSON, retainedJSON: retainedJSON,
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

// ProviderEgressFence orders consent revocation against provider
// execution. Close releases the fence after the provider call finishes or
// when an invocation never reaches the provider boundary.
type ProviderEgressFence struct {
	once    sync.Once
	release func()
}

// Close releases a provider-egress fence.
func (fence *ProviderEgressFence) Close() {
	if fence != nil {
		fence.once.Do(fence.release)
	}
}
