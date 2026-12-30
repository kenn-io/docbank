package processing

import (
	"context"
	"errors"
	"fmt"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
)

func facePreview(ctx context.Context, catalog *store.Store, blobs *blob.Store, version string) ([]byte, string, []processingstore.PhotoFace, error) {
	faces, err := catalog.FaceEmbeddingFaces(ctx, version)
	if err != nil {
		return nil, "", nil, err
	}
	quality, err := document.CurrentPhotoQualityFingerprints()
	if err != nil {
		return nil, "", nil, err
	}
	generation, err := catalog.VisualPreviewGenerationByRecipe(ctx, version, quality.GridRecipe)
	if err != nil {
		return nil, "", nil, err
	}
	if generation.Preview.State != document.VisualPreviewReady {
		return nil, "", nil, ErrSourceIneligible
	}
	output := generation.Preview.Output
	raw, err := verifiedPhotoPreview(ctx, blobs, output)
	if err != nil {
		return nil, generation.Checksum, nil, fmt.Errorf("%w: %w", errPhotoDescriptionInput, err)
	}
	data, err := stripPhotoPreview(ctx, raw)
	return data, generation.Checksum, faces, err
}
func (runtime *ProviderEmbeddingRuntime) faceGeneration(ctx context.Context, profile processingstore.ProcessingProfileRecord, binding document.EmbeddingBindingV1, version string) (processingstore.EmbeddingInputGenerationRecord, document.EmbeddingDescriptor, error) {
	blobs, ok := runtime.blobs.(*blob.Store)
	if !ok || runtime.catalog == nil {
		return processingstore.EmbeddingInputGenerationRecord{}, document.EmbeddingDescriptor{}, ErrEmbeddingRuntimeUnavailable
	}
	data, preview, faces, err := facePreview(ctx, runtime.catalog, blobs, version)
	if err != nil {
		if errors.Is(err, errPhotoDescriptionInput) || errors.Is(err, errPhotoPreviewRejected) || errors.Is(err, ErrSourceIneligible) || errors.Is(err, querystore.ErrPackageConflict) {
			err = &processingstore.ImagePreparationError{EvidenceFingerprint: preview, Rejected: errors.Is(err, errPhotoPreviewRejected), Err: err}
		}
		return processingstore.EmbeddingInputGenerationRecord{}, document.EmbeddingDescriptor{}, err
	}
	source, err := runtime.catalog.ContentVersionByID(ctx, version)
	if err != nil {
		return processingstore.EmbeddingInputGenerationRecord{}, document.EmbeddingDescriptor{}, err
	}
	g := processingstore.EmbeddingInputGenerationRecord{SourceVersionID: version, ProcessingProfileFingerprint: profile.Fingerprint, EvidenceFingerprint: preview, GenerationChecksum: workerHashBytes(data), TokenizerFingerprint: processingstore.LengthPrefixedSHA256("face/no-tokenizer"), ChunkPolicyFingerprint: processingstore.FaceEmbeddingPolicyFingerprint(), FormatterFingerprint: processingstore.LengthPrefixedSHA256(binding.DocumentFormatter), CreatedAt: source.RecordedAt}
	for _, face := range faces {
		g.Inputs = append(g.Inputs, processingstore.EmbeddingInputReference{ID: face.FaceID, RenderedChecksum: processingstore.FaceEmbeddingChecksum(g.GenerationChecksum, face)})
	}
	g.ID = processingstore.FaceEmbeddingGenerationID(g, binding.Name)
	return g, runtime.provider.Descriptor(), nil
}
func (runtime *ProviderEmbeddingRuntime) prepareFaces(ctx context.Context, work EmbeddingWork) (EmbeddingExecution, error) {
	blobs, ok := runtime.blobs.(*blob.Store)
	if !ok || runtime.catalog == nil {
		return EmbeddingExecution{}, ErrEmbeddingRuntimeUnavailable
	}
	data, _, faces, err := facePreview(ctx, runtime.catalog, blobs, work.ContentVersionID)
	if err != nil {
		if errors.Is(err, corestore.ErrNotFound) || errors.Is(err, ErrSourceIneligible) {
			return EmbeddingExecution{}, errors.Join(ErrEmbeddingWorkFenced, err)
		}
		return EmbeddingExecution{}, err
	}
	var inputs []document.EmbeddingInput
	byID := make(map[string]processingstore.PhotoFace, len(faces))
	for _, face := range faces {
		byID[face.FaceID] = face
	}
	for _, reference := range work.InputGeneration.Inputs {
		face, ok := byID[reference.ID]
		if !ok {
			return EmbeddingExecution{}, ErrEmbeddingInputRejected
		}
		inputs = append(inputs, document.EmbeddingInput{Key: face.FaceID, Role: document.EmbeddingRoleDocument, Kind: document.EmbeddingInputFace, Box: new(face.Box)})
	}
	return runtime.prepareJPEG(ctx, data, directEmbeddingInspectionPolicy(work), inputs)
}
