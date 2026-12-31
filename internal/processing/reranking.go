package processing

import (
	"context"
	"errors"

	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/retrieval"
	"go.kenn.io/docbank/internal/store"
)

// rerankingAuthorizer keeps reranking consent separate from embedding consent.
type rerankingAuthorizer struct {
	catalog               *store.Store
	principal             string
	scope                 string
	profileFingerprint    string
	disclosureFingerprint string
}

func (authorizer *rerankingAuthorizer) AuthorizeReranking(
	ctx context.Context, operation retrieval.ProviderOperation,
) (retrieval.ProviderEgressLease, error) {
	if authorizer == nil || authorizer.catalog == nil ||
		operation.InputClass != retrieval.ProviderInputQueryAndExcerpt {
		return nil, errors.New("reranking authorization is unavailable")
	}
	request := processingstore.ProviderOperationAuthorizationRequest{
		Principal:             authorizer.principal,
		Scope:                 authorizer.scope,
		ProfileFingerprint:    authorizer.profileFingerprint,
		DisclosureFingerprint: authorizer.disclosureFingerprint,
		InputClasses:          []string{string(operation.InputClass)},
	}
	_, fence, err := authorizer.catalog.BeginProviderEgress(ctx, request)
	if err != nil {
		return nil, err
	}
	return fence, nil
}
