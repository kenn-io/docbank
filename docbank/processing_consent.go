package docbank

import (
	"context"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/processingstore"
)

var ErrInvalidProcessingConsentRequest = processingstore.ErrInvalidProcessingConsentRequest

// GrantProcessingConsent explicitly authorizes exact provider input and output
// classes for one principal, scope, profile and disclosure fingerprint.
func (v *Vault) GrantProcessingConsent(
	ctx context.Context, r document.ProcessingConsentRequest,
) (document.ProcessingConsentReceipt, error) {
	if err := v.begin(ctx); err != nil {
		return document.ProcessingConsentReceipt{}, err
	}
	defer v.lifecycle.RUnlock()
	if err := v.mutation.Lock(ctx); err != nil {
		return document.ProcessingConsentReceipt{}, err
	}
	defer v.mutation.Unlock()
	return v.metadata.GrantProcessingConsent(ctx, r)
}

// RevokeProcessingConsent revokes grants for one explicit principal and scope.
func (v *Vault) RevokeProcessingConsent(
	ctx context.Context, r document.ProcessingConsentRevocationRequest,
) (document.ProcessingConsentRevocationReceipt, error) {
	if err := v.begin(ctx); err != nil {
		return document.ProcessingConsentRevocationReceipt{}, err
	}
	defer v.lifecycle.RUnlock()
	if err := v.mutation.Lock(ctx); err != nil {
		return document.ProcessingConsentRevocationReceipt{}, err
	}
	defer v.mutation.Unlock()
	return v.metadata.RevokeProcessingConsent(ctx, r)
}
