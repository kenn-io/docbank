package storetest

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
)

var ProducerA = strings.Repeat("a", 64)

var ProducerB = strings.Repeat("b", 64)

// PutPhotoSuggestion publishes a description for the asset's displayed
// version as automatic work from producer A and returns what the owner sees.
func PutPhotoSuggestion(t *testing.T, s *store.Store, asset photostore.PhotoAsset, description document.PhotoDescription) photostore.PhotoSuggestion {
	t.Helper()
	PublishPhotoDescription(t, s, asset, ProducerA, false, description)
	values := PhotoSuggestionValues(t, s, asset.ID)
	require.Len(t, values, 1)
	return values[0]
}

func PublishPhotoDescription(t *testing.T, s *store.Store, asset photostore.PhotoAsset, producer string, explicit bool, description document.PhotoDescription) {
	t.Helper()
	ctx := t.Context()
	node := MustNode(t, s, FileByID(asset.Files, *asset.DisplayFileID).NodeID)
	description, err := photostore.NormalizePhotoDescription(description)
	require.NoError(t, err)
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		return photostore.PublishPhotoSuggestionTx(ctx, tx, node.CurrentVersionID, producer, explicit, description, time.Now().UTC())
	}))
}

func PhotoSuggestionValues(t *testing.T, s *store.Store, assetID string) []photostore.PhotoSuggestion {
	t.Helper()
	prepared := MustPrepareAuthored(t, s, photostore.PhotoSetSelection{AssetIDs: []string{assetID}})
	return prepared.Suggestions
}

func AcceptPhotoSuggestion(t *testing.T, s *store.Store, proposal photostore.PhotoSuggestion, caption bool, tags ...string) photostore.PhotoSuggestion {
	t.Helper()
	// Refresh the revisions the accepted edit is checked against.
	prepared := MustPrepareAuthored(t, s, photostore.PhotoSetSelection{AssetIDs: []string{proposal.AssetID}})
	for _, current := range prepared.Suggestions {
		if current.ID == proposal.ID {
			proposal = current
		}
	}
	result := MustRespond(t, s, proposal.ID, photostore.PhotoSuggestionResponse{AssetID: proposal.AssetID, AssetRevision: proposal.AssetRevision, SourceRevision: proposal.SourceRevision, NodeRevision: proposal.NodeRevision, Response: "accepted", Caption: caption, Tags: tags})
	return result
}

// DismissalOf is the dismissal an inspector holding the suggestion's current
// identity and revisions would send.
func DismissalOf(ctx context.Context, t *testing.T, s *store.Store, suggestion photostore.PhotoSuggestion) photostore.PhotoSuggestionResponse {
	t.Helper()
	for _, hidden := range []bool{false, true} {
		if prepared, err := s.PreparePhotoAuthored(ctx, photostore.PhotoSetSelection{AssetIDs: []string{suggestion.AssetID}, Hidden: hidden}); err == nil {
			for _, current := range prepared.Suggestions {
				if current.ID == suggestion.ID {
					suggestion = current
				}
			}
		}
	}
	return photostore.PhotoSuggestionResponse{AssetID: suggestion.AssetID, AssetRevision: suggestion.AssetRevision, SourceRevision: suggestion.SourceRevision, NodeRevision: suggestion.NodeRevision, Response: "dismissed"}
}

// PhotoDescriptionJobRequest builds the queue request a description job
// carries for the version's displayed photo.
func PhotoDescriptionJobRequest(t *testing.T, s *store.Store, versionID, producer string, explicit bool) processingstore.RenditionJobRequest {
	t.Helper()
	return PhotoVisionJobRequest(t, s, versionID, producer, explicit, "synthetic-rendition")
}

func PhotoVisionJobRequest(t *testing.T, s *store.Store, versionID, producer string, explicit bool, provider string) processingstore.RenditionJobRequest {
	t.Helper()
	ctx := t.Context()
	version := MustVersion(t, s, versionID)
	recipe, err := document.BuiltInVisualPreviewRecipe("grid")
	require.NoError(t, err)
	preview, err := s.PublishVisualPreviewGeneration(ctx, version.ID, ReadyVisualPreviewWithRecipe(t, version.BlobHash, FakeHash("c3"), 9, recipe), &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
	require.NoError(t, err)
	profile := CatalogProcessingProfileWith(t, false, func(p *document.ProcessingProfileV1) {
		p.Rendition.Descriptor.ID = provider
		p.Rendition.AdapterContract = document.VisionAdapterContract
		p.Rendition.DeploymentFingerprint = producer
		p.RetentionDisclosure.RetainSanitizedMarkdown = false
		p.RetentionDisclosure.RetainTypedArtifacts = false
	})
	request := RenditionJobTestRequest(version.ID, profile)
	request.ExecutionIdentity.Authorization.ProviderID = provider
	request.ExecutionIdentity.Authorization.SourceSHA256 = version.BlobHash
	request.ExecutionIdentity.Upload.SHA256 = version.BlobHash
	request.CapturedArtifactPolicy = []byte(`{"roles":[{"max_count":1,"min_count":1,"role":"normalized_evidence"}],"version":1}`)
	request.Authorization.InputClasses = []string{"derived_upload"}
	request.Authorization.RetainedArtifactClasses = []string{"normalized_evidence"}
	request.ExecutionIdentity.Upload.InputKind = document.RenditionInputDerivedUpload
	request.ExecutionIdentity.Upload.InputBinding = processingstore.PhotoDescriptionInputBinding(version.ID, preview.Checksum)
	request.ExecutionIdentity.Authorization.InputKind = document.RenditionInputDerivedUpload
	request.ExplicitStart = explicit
	return request
}

// StartPhotoDescription enqueues the request and begins its provider call.
func StartPhotoDescription(t *testing.T, s *store.Store, request processingstore.RenditionJobRequest, at time.Time) (processingstore.RenditionJob, processingstore.RenditionJobWaiter, processingstore.RenditionJobClaim) {
	t.Helper()
	job, waiter := MustEnqueueRendition(t, s, request)
	claim, err := s.ClaimRenditionJob(t.Context(), job.ID, "description-worker", at, time.Hour, nil)
	require.NoError(t, err)
	_, err = s.BeginRenditionProvider(t.Context(), claim, waiter.ID, at, RenditionJobTestSnapshot(request))
	require.NoError(t, err)
	return job, waiter, claim
}
