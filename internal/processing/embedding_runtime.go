package processing

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"path/filepath"
	"reflect"
	"time"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media"
	"go.kenn.io/docbank/document/openaicompat"
	"go.kenn.io/docbank/document/upload"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
)

type embeddingRuntimeBlobs interface {
	OpenContext(ctx context.Context, hash string) (io.ReadSeekCloser, error)
}

// ImageSourceIneligibleError preserves the preview reason when an image-only
// start cannot enqueue any work.
type ImageSourceIneligibleError struct {
	Err error
}

func (err *ImageSourceIneligibleError) Error() string { return err.Err.Error() }
func (err *ImageSourceIneligibleError) Unwrap() error { return err.Err }

// ProviderEmbeddingRuntime reconstructs exact transient inputs from cataloged
// blob authority for one already-validated provider descriptor.
type ProviderEmbeddingRuntime struct {
	catalog        *store.Store
	provider       document.EmbeddingProvider
	blobs          embeddingRuntimeBlobs
	vectorSpaceID  string
	spoolDirectory string
	classify       func(error) (EmbeddingProviderFailure, time.Duration)
}

// NewProviderEmbeddingRuntime binds one provider to exact blob reopening. A
// non-empty absolute spool directory is required for direct-file authority.
func NewProviderEmbeddingRuntime(provider document.EmbeddingProvider, blobs embeddingRuntimeBlobs,
	spoolDirectory string, classify func(error) (EmbeddingProviderFailure, time.Duration),
) (*ProviderEmbeddingRuntime, error) {
	if embeddingInterfaceNil(provider) || embeddingInterfaceNil(blobs) || classify == nil {
		return nil, errors.New("embedding provider runtime dependencies are invalid")
	}
	if !filepath.IsAbs(spoolDirectory) {
		return nil, errors.New("embedding provider runtime spool directory must be absolute")
	}
	return &ProviderEmbeddingRuntime{provider: provider, blobs: blobs, spoolDirectory: spoolDirectory, classify: classify}, nil
}

func (runtime *ProviderEmbeddingRuntime) Descriptors() []document.EmbeddingDescriptor {
	return []document.EmbeddingDescriptor{runtime.provider.Descriptor()}
}

func (runtime *ProviderEmbeddingRuntime) Ready() bool {
	return runtime != nil && !embeddingInterfaceNil(runtime.provider) && !embeddingInterfaceNil(runtime.blobs) && runtime.classify != nil
}

// QueryProvider returns the provider for the current pinned runtime descriptor.
func (runtime *ProviderEmbeddingRuntime) QueryProvider(
	descriptor document.EmbeddingDescriptor,
) (document.EmbeddingProvider, error) {
	if !runtime.Ready() || !reflect.DeepEqual(runtime.provider.Descriptor(), descriptor) ||
		!descriptor.SupportsTextQuery {
		return nil, ErrEmbeddingRuntimeUnavailable
	}
	return runtime.provider, nil
}

func (runtime *ProviderEmbeddingRuntime) Classify(err error) (EmbeddingProviderFailure, time.Duration) {
	if runtime == nil || runtime.classify == nil {
		return EmbeddingProviderPermanent, 0
	}
	return runtime.classify(err)
}

func (runtime *ProviderEmbeddingRuntime) Prepare(ctx context.Context, work EmbeddingWork) (EmbeddingExecution, error) {
	if !runtime.Ready() || !reflect.DeepEqual(runtime.provider.Descriptor(), work.Descriptor) || (runtime.vectorSpaceID != "" && runtime.vectorSpaceID != work.VectorSpaceID) {
		return EmbeddingExecution{}, ErrEmbeddingRuntimeUnavailable
	}
	switch work.Binding.InputKind {
	case document.EmbeddingInputFace:
		return runtime.prepareFaces(ctx, work)
	case document.EmbeddingInputImage:
		blobs, ok := runtime.blobs.(*blob.Store)
		if runtime.catalog == nil || !ok {
			return EmbeddingExecution{}, ErrEmbeddingRuntimeUnavailable
		}
		data, _, _, err := strippedPhotoPreview(ctx, runtime.catalog, blobs, work.ContentVersionID)
		if err != nil {
			if errors.Is(err, errPhotoPreviewRejected) || errors.Is(err, ErrSourceIneligible) {
				return EmbeddingExecution{}, errors.Join(ErrEmbeddingInputRejected, err)
			}
			return EmbeddingExecution{}, err
		}
		policy := directEmbeddingInspectionPolicy(work)
		policy.MaxPixels = 1024 * 1024
		return runtime.prepareJPEG(ctx, data, policy, []document.EmbeddingInput{{Key: work.ContentVersionID, Role: document.EmbeddingRoleDocument, Kind: document.EmbeddingInputImage}})

	case document.EmbeddingInputRenditionChunk:
		hydrated, err := hydrateEmbeddingGeneration(ctx, runtime.blobs, work.InputGeneration)
		if err != nil {
			return EmbeddingExecution{}, err
		}
		inputs, err := embeddingGenerationInputs(hydrated, work.Descriptor.ModelInput)
		if err != nil {
			return EmbeddingExecution{}, err
		}
		return EmbeddingExecution{Provider: runtime.provider, Inputs: inputs,
			InputGenerationJSON: hydrated.GenerationJSON, EvidenceJSON: hydrated.EvidenceJSON, Classify: runtime.classify}, nil
	case document.EmbeddingInputOriginalFile:
		if mediaType, _, err := mime.ParseMediaType(work.SourceMediaType); err != nil || mediaType == "" {
			return EmbeddingExecution{}, fmt.Errorf("embedding original-file media type is invalid: %w", ErrEmbeddingInputRejected)
		}
		limit := embeddingSourceLimit(work)
		if work.SourceBytes < 1 || limit < 1 || work.SourceBytes > limit {
			return EmbeddingExecution{}, fmt.Errorf("embedding original-file byte authority is invalid: %w", ErrEmbeddingInputRejected)
		}
		reader, err := runtime.blobs.OpenContext(ctx, work.SourceBlobHash)
		if err != nil {
			return EmbeddingExecution{}, err
		}
		work.SourceFilename = syntheticFilename(work.SourceFilename, work.SourceMediaType, false)
		policy := directEmbeddingInspectionPolicy(work)
		capability, err := media.InspectCapability(ctx, reader, policy)
		if err != nil {
			_ = reader.Close()
			return EmbeddingExecution{}, err
		}
		if !capability.Eligible {
			_ = reader.Close()
			return EmbeddingExecution{}, fmt.Errorf("embedding source capability %s: %w", capability.Reason, ErrEmbeddingInputRejected)
		}
		if _, err := reader.Seek(0, io.SeekStart); err != nil {
			_ = reader.Close()
			return EmbeddingExecution{}, err
		}
		authorized, err := upload.Authorize(ctx, upload.Source{Reader: reader, Directory: runtime.spoolDirectory},
			capability, upload.UploadMetadata{Filename: work.SourceFilename})
		if err != nil {
			return EmbeddingExecution{}, err
		}
		return EmbeddingExecution{Provider: runtime.provider, Inputs: []document.EmbeddingInput{{
			Key: work.ContentVersionID, Role: document.EmbeddingRoleDocument,
			Kind: document.EmbeddingInputOriginalFile, Source: authorized,
		}}, Classify: runtime.classify}, nil
	default:
		return EmbeddingExecution{}, ErrEmbeddingRuntimeUnavailable
	}
}

func embeddingGenerationInputs(hydrated processingstore.EmbeddingInputGenerationRecord, modelInput document.ModelInputContract) ([]document.EmbeddingInput, error) {
	generation, err := document.DecodeEmbeddingInputGeneration(hydrated.GenerationJSON, document.EmbeddingInputGenerationDecodeBounds{
		MaxEncodedBytes: hydrated.GenerationEncodedSize, MaxInputs: len(hydrated.Inputs),
	})
	if err != nil {
		return nil, errors.Join(ErrEmbeddingInputRejected, err)
	}
	inputs, err := generation.ToEmbeddingInputs(modelInput)
	if err != nil {
		return nil, errors.Join(ErrEmbeddingInputRejected, err)
	}
	return inputs, nil
}

func hydrateEmbeddingGeneration(ctx context.Context, blobs embeddingRuntimeBlobs,
	record processingstore.EmbeddingInputGenerationRecord,
) (processingstore.EmbeddingInputGenerationRecord, error) {
	data, err := readExactEmbeddingBlob(ctx, blobs, record.GenerationBlobHash, record.GenerationEncodedSize)
	if err != nil {
		return processingstore.EmbeddingInputGenerationRecord{}, err
	}
	reader, err := blobs.OpenContext(ctx, record.EvidenceFingerprint)
	if err != nil {
		return processingstore.EmbeddingInputGenerationRecord{}, err
	}
	defer func() { _ = reader.Close() }()
	evidence, err := io.ReadAll(io.LimitReader(reader, (64<<20)+1))
	if err != nil {
		return processingstore.EmbeddingInputGenerationRecord{}, err
	}
	if len(evidence) > 64<<20 {
		return processingstore.EmbeddingInputGenerationRecord{}, fmt.Errorf("embedding evidence exceeds byte limit: %w", ErrEmbeddingInputRejected)
	}
	hydrated, err := processingstore.HydrateEmbeddingInputGeneration(record, data, evidence)
	if err != nil {
		return processingstore.EmbeddingInputGenerationRecord{}, errors.Join(ErrEmbeddingInputRejected, err)
	}
	return hydrated, nil
}

func readExactEmbeddingBlob(ctx context.Context, blobs embeddingRuntimeBlobs, hash string, size int64) ([]byte, error) {
	if hash == "" || size < 1 || size > 64<<20 {
		return nil, fmt.Errorf("embedding generation blob authority is invalid: %w", ErrEmbeddingInputRejected)
	}
	reader, err := blobs.OpenContext(ctx, hash)
	if err != nil {
		return nil, err
	}
	defer func() { _ = reader.Close() }()
	data, err := io.ReadAll(io.LimitReader(reader, size+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != size {
		return nil, fmt.Errorf("embedding generation blob could not be read exactly: %w", ErrEmbeddingInputRejected)
	}
	return data, nil
}

func (runtime *ProviderEmbeddingRuntime) prepareJPEG(ctx context.Context, data []byte, policy media.InspectionPolicy, inputs []document.EmbeddingInput) (EmbeddingExecution, error) {
	policy.Filename, policy.DeclaredMediaType = "preview.jpg", "image/jpeg"
	policy.InputKind = document.RenditionInputDerivedUpload
	policy.ExpectedBytes, policy.ExpectedSHA256 = int64(len(data)), workerHashBytes(data)
	capability, err := media.InspectCapability(ctx, bytes.NewReader(data), policy)
	if err != nil || !capability.Eligible {
		return EmbeddingExecution{}, errors.Join(ErrEmbeddingInputRejected, err)
	}
	for i := range inputs {
		source, err := upload.Authorize(ctx, upload.Source{Reader: io.NopCloser(bytes.NewReader(data)), Directory: runtime.spoolDirectory}, capability, upload.UploadMetadata{Filename: "preview.jpg"})
		if err != nil {
			closeEmbeddingInputs(inputs)
			return EmbeddingExecution{}, err
		}
		inputs[i].Source = source
	}
	return EmbeddingExecution{Provider: runtime.provider, Inputs: inputs, Classify: runtime.classify}, nil
}

func embeddingSourceLimit(work EmbeddingWork) int64 {
	if work.Descriptor.ID == openaicompat.ProviderID || work.Automatic() {
		return min(work.Binding.MaxInputBytes, media.MaxBytes)
	}
	return work.Binding.MaxInputBytes
}

func directEmbeddingInspectionPolicy(work EmbeddingWork) media.InspectionPolicy {
	maximum := embeddingSourceLimit(work)
	policy := media.InspectionPolicy{
		Filename: work.SourceFilename, DeclaredMediaType: work.SourceMediaType,
		ExpectedBytes: work.SourceBytes, ExpectedSHA256: work.SourceBlobHash,
		DescriptorFingerprint: work.Descriptor.Fingerprint,
		ProfileFingerprint:    work.ProcessingProfile.Fingerprint,
		DisclosureFingerprint: work.Binding.DisclosureFingerprint,
		InputKind:             document.RenditionInputOriginalFile, MaxSourceBytes: maximum,
		MaxExpandedBytes: maximum, MaxEntryBytes: maximum, MaxEntries: 100_000, MaxNestingDepth: 1,
		MaxTextLines: 10_000_000, MaxCharacters: 1_000_000_000, MaxRecords: 10_000_000,
		MaxPages: 1_000_000, MaxSlides: 1_000_000, MaxSheets: 1_000_000, MaxCells: 100_000_000,
		MaxSpineItems: 1_000_000, MaxResources: 1_000_000, MaxPixels: 1_000_000_000,
		MaxFrames: 1_000_000, MaxDurationMS: 24 * 60 * 60 * 1000,
	}
	if work.Descriptor.ID == openaicompat.ProviderID && work.Binding.InputKind == document.EmbeddingInputOriginalFile {
		policy.MaxPages = openaicompat.MaxMediaPages
		policy.MaxDurationMS = openaicompat.MaxMediaDurationMS
		policy.PDFImageStreams = true
	}
	return policy
}

func (runtime *ProviderEmbeddingRuntime) ImageGeneration(ctx context.Context, profile processingstore.ProcessingProfileRecord, binding document.EmbeddingBindingV1, versionID string) (processingstore.EmbeddingInputGenerationRecord, document.EmbeddingDescriptor, error) {
	blobs, ok := runtime.blobs.(*blob.Store)
	if binding.InputKind == document.EmbeddingInputFace {
		return runtime.faceGeneration(ctx, profile, binding, versionID)
	}
	if !ok || runtime.catalog == nil || !runtime.provider.Descriptor().SupportsTextQuery {
		return processingstore.EmbeddingInputGenerationRecord{}, document.EmbeddingDescriptor{}, &processingstore.ImagePreparationError{Err: ErrEmbeddingRuntimeUnavailable}
	}
	data, preview, _, err := strippedPhotoPreview(ctx, runtime.catalog, blobs, versionID)
	if err != nil {
		if errors.Is(err, errPhotoPreviewRejected) || errors.Is(err, ErrSourceIneligible) || errors.Is(err, errPhotoDescriptionInput) || errors.Is(err, querystore.ErrPackageConflict) {
			err = &processingstore.ImagePreparationError{EvidenceFingerprint: preview, Rejected: errors.Is(err, errPhotoPreviewRejected), Err: err}
		}
		return processingstore.EmbeddingInputGenerationRecord{}, document.EmbeddingDescriptor{}, err
	}
	version, err := runtime.catalog.ContentVersionByID(ctx, versionID)
	if err != nil {
		return processingstore.EmbeddingInputGenerationRecord{}, document.EmbeddingDescriptor{}, err
	}
	generation := processingstore.EmbeddingInputGenerationRecord{ID: processingstore.ImageEmbeddingGenerationID(versionID, profile.Fingerprint, binding.Name, preview), SourceVersionID: versionID, ProcessingProfileFingerprint: profile.Fingerprint, EvidenceFingerprint: preview, TokenizerFingerprint: processingstore.LengthPrefixedSHA256("image/no-tokenizer"), ChunkPolicyFingerprint: processingstore.ImageEmbeddingPolicyFingerprint(), FormatterFingerprint: processingstore.LengthPrefixedSHA256(binding.DocumentFormatter, binding.ModelInput.Fingerprint), GenerationChecksum: workerHashBytes(data), Inputs: []processingstore.EmbeddingInputReference{{ID: versionID, RenderedChecksum: workerHashBytes(data)}}, CreatedAt: version.RecordedAt}
	return generation, runtime.provider.Descriptor(), nil
}

func (registry *EmbeddingRuntimeRegistry) ImageGeneration(ctx context.Context, profile processingstore.ProcessingProfileRecord, binding document.EmbeddingBindingV1, versionID string) (processingstore.EmbeddingInputGenerationRecord, document.EmbeddingDescriptor, error) {
	registry.mu.RLock()
	runtime := registry.bindings[embeddingRuntimeBinding{profile.Fingerprint, binding.Name, binding.Descriptor.Fingerprint}]
	registry.mu.RUnlock()
	if runtime, ok := runtime.(*ProviderEmbeddingRuntime); ok {
		return runtime.ImageGeneration(ctx, profile, binding, versionID)
	}
	return processingstore.EmbeddingInputGenerationRecord{}, document.EmbeddingDescriptor{}, &processingstore.ImagePreparationError{Err: ErrEmbeddingRuntimeUnavailable}
}
