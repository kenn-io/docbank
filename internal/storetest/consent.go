package storetest

import (
	"time"

	"go.kenn.io/docbank/internal/processingstore"
)

func TestProviderAuthorizationRequest() processingstore.ProviderOperationAuthorizationRequest {
	return processingstore.ProviderOperationAuthorizationRequest{
		Principal: "operator:vladimir", Scope: "document-processing",
		ProfileFingerprint:      TestConsentFingerprint("profile-a"),
		DisclosureFingerprint:   TestConsentFingerprint("disclosure-a"),
		InputClasses:            []string{"original_file"},
		RetainedArtifactClasses: []string{"normalized_evidence"},
	}
}

func GrantRequestForAuthorization(
	request processingstore.ProviderOperationAuthorizationRequest, expiresAt *time.Time,
) processingstore.ProcessingConsentGrantRequest {
	return processingstore.ProcessingConsentGrantRequest{
		Principal: request.Principal, Scope: request.Scope,
		ProfileFingerprint:      request.ProfileFingerprint,
		DisclosureFingerprint:   request.DisclosureFingerprint,
		InputClasses:            request.InputClasses,
		RetainedArtifactClasses: request.RetainedArtifactClasses,
		ExpiresAt:               expiresAt,
	}
}

func TestConsentFingerprint(value string) string { return TestSHA256([]byte(value)) }
