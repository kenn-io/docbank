package processingstore

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/media"
	"go.kenn.io/docbank/internal/corestore"
)

// ImagePreparationError distinguishes retryable input/runtime failures from a
// rejection of bytes verified against the named preview.
type ImagePreparationError struct {
	EvidenceFingerprint string
	Rejected            bool
	Err                 error
}

func (e *ImagePreparationError) Error() string { return "preparing image embedding: " + e.Err.Error() }
func (e *ImagePreparationError) Unwrap() error { return e.Err }

// ImagePreparationRejectionKey identifies verified preview bytes rejected by a worker.
type ImagePreparationRejectionKey struct {
	ProfileFingerprint string
	BindingID          string
	ContentVersionID   string
	PreviewChecksum    string
}

// ImageReconcilePosition is the last profile/version examined by discovery.
type ImageReconcilePosition struct {
	ProfileFingerprint string
	ContentVersionID   string
}

// EmbeddingReconcileRequest bounds one durable discovery page. Descriptor
// fingerprints are process-local executable authority, never catalog intent.
type EmbeddingReconcileRequest struct {
	SkipGenerations        bool
	SkipImages             bool
	ImageRejections        map[ImagePreparationRejectionKey]struct{}
	MaxImageRejections     int
	ImageProfiles          []ProcessingProfileRecord
	AutomaticVideoBindings map[string]struct{}
	ImageAfter             ImageReconcilePosition
	PrepareImageGeneration func(context.Context, ProcessingProfileRecord, document.EmbeddingBindingV1, string) (EmbeddingInputGenerationRecord, document.EmbeddingDescriptor, error)
	After                  string
	Limit                  int
	At                     time.Time
	DescriptorFingerprints []string
	VectorSpaces           map[string]EmbeddingVectorSpaceRecord
	HydrateGeneration      func(context.Context, EmbeddingInputGenerationRecord) (EmbeddingInputGenerationRecord, error)
	// ObserveEligibleBinding runs inside the discovery transaction.
	ObserveEligibleBinding func(document.EmbeddingBindingV1)
	// Mutate guards catalog writes; discovery and blob reads run outside it.
	Mutate func(context.Context, func() error) error
}

// EmbeddingReconcileResult reports work materialized from existing portable
// authority. Next is empty when the scan reached the end.
type EmbeddingReconcileResult struct {
	ConsentExpiresAt time.Time
	ImageNext        ImageReconcilePosition
	Next             string
	Examined         int
	Enqueued         int
	Skipped          int
}

type embeddingReconcileCandidate struct {
	request      EmbeddingJobRequest
	binding      document.EmbeddingBindingV1
	fingerprints document.FingerprintSet
	space        EmbeddingVectorSpaceRecord
}

// ReconcileEmbeddingJobs discovers only already-materialized E1/E2 or direct
// generations for current versions. It never creates input authority, grants
// consent, or contacts a provider.
func (s *Processing) ReconcileEmbeddingJobs(ctx context.Context, request EmbeddingReconcileRequest) (EmbeddingReconcileResult, error) {
	if request.Limit < 1 || request.Limit > 1000 || request.At.IsZero() || len(request.DescriptorFingerprints) == 0 || request.Mutate == nil {
		return EmbeddingReconcileResult{}, errors.New("embedding reconciliation request is invalid")
	}
	executable := make(map[string]struct{}, len(request.DescriptorFingerprints))
	for _, fingerprint := range request.DescriptorFingerprints {
		if err := ValidateCatalogSHA256(fingerprint, "embedding runtime descriptor fingerprint"); err != nil {
			return EmbeddingReconcileResult{}, err
		}
		executable[fingerprint] = struct{}{}
	}
	var generationIDs []string
	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if request.SkipGenerations {
			return nil
		}
		var err error
		generationIDs, err = StringColumnTx(ctx, tx, "embedding reconciliation generations", `
			SELECT g.generation_id FROM embedding_input_generations g
			JOIN content_versions v ON v.version_id=g.source_version_id
			JOIN nodes n ON n.id=v.node_id AND n.current_version_id=v.version_id AND n.trashed_at IS NULL
			WHERE g.generation_id>$1 ORDER BY g.generation_id LIMIT $2`, request.After, request.Limit+1)
		return err
	})
	if err != nil {
		return EmbeddingReconcileResult{}, err
	}
	result := EmbeddingReconcileResult{}
	if !request.SkipImages && (request.PrepareImageGeneration != nil || len(request.AutomaticVideoBindings) != 0) {
		var err error
		result.ImageNext, err = s.discoverMediaEmbeddingJobs(ctx, request, executable, &result.ConsentExpiresAt)
		if err != nil {
			return result, err
		}
	}
	more := len(generationIDs) > request.Limit
	if more {
		generationIDs = generationIDs[:request.Limit]
	}
	type cachedProfile struct {
		record       ProcessingProfileRecord
		portable     document.ProcessingProfileV1
		fingerprints document.FingerprintSet
	}
	profiles := make(map[string]cachedProfile)
	var candidates []embeddingReconcileCandidate
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		for _, generationID := range generationIDs {
			generation, err := LoadInputGenerationTx(ctx, tx, generationID)
			if err != nil {
				return err
			}
			cached, ok := profiles[generation.ProcessingProfileFingerprint]
			if !ok {
				cached.record, err = LoadProcessingProfile(ctx, tx, generation.ProcessingProfileFingerprint)
				if err != nil {
					return err
				}
				if err := json.Unmarshal(cached.record.CanonicalProfile, &cached.portable); err != nil {
					return err
				}
				_, cached.fingerprints, err = document.CanonicalProfile(cached.portable)
				if err != nil {
					return err
				}
				profiles[generation.ProcessingProfileFingerprint] = cached
			}
			profile, portable, fingerprints := cached.record, cached.portable, cached.fingerprints
			for _, binding := range portable.Embeddings {
				if (binding.InputKind == document.EmbeddingInputRenditionChunk) != (generation.GenerationBlobHash != "") {
					continue
				}
				selected := request.VectorSpaces[profile.Fingerprint+"/"+binding.Name]
				spaceID := selected.ID
				if spaceID == "" {
					spaceID = fingerprints.VectorSpace[binding.Name]
				}
				space, err := LoadVectorSpaceTx(ctx, tx, spaceID)
				if errors.Is(err, corestore.ErrNotFound) {
					continue
				}
				if err != nil {
					return err
				}
				descriptor := space.Descriptor
				if selected.Descriptor.Fingerprint != "" {
					if !SameEmbeddingVectorSemantics(descriptor, selected.Descriptor) {
						continue
					}
					descriptor = selected.Descriptor
				}
				if _, ok := executable[descriptor.Fingerprint]; !ok ||
					descriptor.Fingerprint != binding.Descriptor.Fingerprint {
					continue
				}
				if binding.InputKind != document.EmbeddingInputRenditionChunk {
					if err := validateEmbeddingJobGenerationTx(ctx, tx, binding, generation); err != nil {
						continue
					}
				}
				eligible, err := embeddingGenerationCurrentTx(ctx, tx, generation, profile.Fingerprint)
				if err != nil {
					return err
				}
				if !eligible {
					continue
				}
				satisfied, err := exactEmbeddingHeadExistsTx(ctx, tx, generation.SourceVersionID,
					profile.Fingerprint, binding, generation.ID, space.ID)
				if err != nil {
					return err
				}
				if satisfied {
					continue
				}
				suppression, err := loadEmbeddingPurgeSuppressionTx(ctx, tx,
					EmbeddingHeadKey{generation.SourceVersionID, binding.Name, binding.InputKind}, profile.Fingerprint)
				if err != nil && !errors.Is(err, corestore.ErrNotFound) {
					return err
				}
				if err == nil && suppression.Active {
					continue
				}
				if (binding.InputKind == document.EmbeddingInputRenditionChunk || binding.InputKind == document.EmbeddingInputOriginalFile) &&
					generation.AdmissionOrigin == EmbeddingAdmissionOriginAutomaticWatch {
					// Automatic generations enter explicit recovery only when
					// durable explicit-request intent was recorded; otherwise
					// automatic discovery re-admits them under live settings.
					requested, err := generationHasExplicitRequestTx(ctx, tx, generation.ID, binding.Name)
					if err != nil {
						return err
					}
					if !requested {
						continue
					}
				}
				consent, found, err := embeddingReconcileConsentTx(ctx, tx, s.Vault, profile.Fingerprint,
					binding.DisclosureFingerprint, []string{string(binding.InputKind)}, request.At.UTC(), &result.ConsentExpiresAt, s.PostgresSchema != "")
				if err != nil {
					return err
				}
				if !found {
					continue
				}
				prior := consent.PriorAuthorization
				if prior == nil {
					return errors.New("embedding reconciliation consent lacks admission authority")
				}
				jobID := embeddingJobID(s.Vault, generation.SourceVersionID, profile.Fingerprint,
					binding.Name, binding.InputKind, generation.ID, prior.GrantID,
					prior.ProcessingIncarnationID, prior.RevocationFence)
				enqueue, err := embeddingReconcileJobNeedsEnqueueTx(ctx, tx, jobID, binding, request.ObserveEligibleBinding)
				if err != nil {
					return err
				}
				if !enqueue {
					continue
				}
				candidates = append(candidates, embeddingReconcileCandidate{request: EmbeddingJobRequest{
					ContentVersionID: generation.SourceVersionID, Profile: profile, BindingID: binding.Name,
					VectorSpaceID: space.ID, Descriptor: descriptor, InputGeneration: generation, Authorization: consent,
				}, binding: binding, fingerprints: fingerprints, space: space})
			}
			result.Examined++
		}
		return nil
	})
	if err != nil {
		return EmbeddingReconcileResult{}, err
	}
	for _, candidate := range candidates {
		if candidate.binding.InputKind == document.EmbeddingInputRenditionChunk {
			if request.HydrateGeneration == nil {
				return EmbeddingReconcileResult{}, errors.New("embedding reconciliation requires exact E2 hydration")
			}
			hydrated, err := request.HydrateGeneration(ctx, candidate.request.InputGeneration)
			if err != nil {
				if ctx.Err() != nil {
					return EmbeddingReconcileResult{}, ctx.Err()
				}
				// A damaged or temporarily unreadable candidate must not block
				// later generations. Revisit it on a subsequent discovery pass.
				result.Skipped++
				continue
			}
			candidate.request.InputGeneration = hydrated
			record := EmbeddingSetRecord{BindingID: candidate.binding.Name, InputKind: candidate.binding.InputKind,
				ProcessingProfileFingerprint: candidate.request.Profile.Fingerprint,
				EmbeddingInputFingerprint:    candidate.fingerprints.EmbeddingInput[candidate.binding.Name],
				VectorSpace:                  candidate.space, InputGeneration: hydrated}
			if err := validateEmbeddingBindingAuthority(record, candidate.binding, candidate.fingerprints); err != nil {
				continue
			}
		}
		if err := request.Mutate(ctx, func() error {
			_, err := s.EnqueueEmbeddingJob(ctx, candidate.request)
			return err
		}); err != nil {
			// Purge can win after the discovery transaction or during hydration.
			if errors.Is(err, ErrEmbeddingJobFenced) {
				continue
			}
			return EmbeddingReconcileResult{}, fmt.Errorf("reconciling embedding job: %w", err)
		}
		result.Enqueued++
	}
	if more && len(generationIDs) != 0 {
		result.Next = generationIDs[len(generationIDs)-1]
	}
	return result, nil
}

func embeddingGenerationCurrentTx(ctx context.Context, tx *sql.Tx, generation EmbeddingInputGenerationRecord, profile string) (bool, error) {
	if generation.GenerationBlobHash == "" {
		return generation.AttachmentID == "", nil
	}
	var current string
	err := tx.QueryRowContext(ctx, `SELECT h.attachment_id FROM rendition_heads h
		WHERE h.content_version_id=$1 AND h.profile_fingerprint=$2`, generation.SourceVersionID, profile).Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return current == generation.AttachmentID, err
}

func exactEmbeddingHeadExistsTx(ctx context.Context, tx *sql.Tx, versionID, profile string,
	binding document.EmbeddingBindingV1, generationID, spaceID string,
) (bool, error) {
	var exists bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM embedding_heads h
		JOIN embedding_sets s ON s.embedding_set_id=h.embedding_set_id
		WHERE h.content_version_id=$1 AND h.binding_id=$2 AND h.input_kind=$3
		AND h.profile_fingerprint=$4
		AND s.profile_fingerprint=$4 AND s.input_generation_id=$5 AND s.vector_space_id=$6)`,
		versionID, binding.Name, binding.InputKind, profile, generationID, spaceID).Scan(&exists)
	return exists, err
}

func generationHasExplicitRequestTx(ctx context.Context, tx *sql.Tx, generationID, bindingID string) (bool, error) {
	var requested bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM embedding_explicit_requests
		WHERE generation_id=$1 AND binding_id=$2
	)`, generationID, bindingID).Scan(&requested)
	return requested, err
}

func embeddingReconcileConsentTx(ctx context.Context, tx *sql.Tx, vaultID, profile, disclosure string,
	inputClasses []string, at time.Time, expiry *time.Time, postgres bool,
) (ProviderOperationAuthorizationRequest, bool, error) {
	inputs, _ := json.Marshal(inputClasses)                       //nolint:errchkjson // the classes are ASCII names from docbank
	retained, _ := json.Marshal([]string{"embedding_vector_set"}) //nolint:errchkjson // a constant always encodes
	rows, err := tx.QueryContext(ctx, `SELECT g.principal,g.scope FROM processing_consent_grants g
		JOIN current_processing_incarnation c ON c.incarnation_id=g.incarnation_id
		WHERE g.vault_uid=$1 AND g.profile_fingerprint=$2 AND g.disclosure_fingerprint=$3
		AND g.input_classes_json=$4 AND g.retained_classes_json=$5
		AND (g.expires_at IS NULL OR g.expires_at>$6)
		ORDER BY g.issued_at DESC,g.grant_id DESC`, vaultID, profile, disclosure,
		string(inputs), string(retained), at.Format(corestore.TimestampLayout))
	if err != nil {
		return ProviderOperationAuthorizationRequest{}, false, err
	}
	defer func() { _ = rows.Close() }()
	var candidates []ProviderOperationAuthorizationRequest
	for rows.Next() {
		var principal, scope string
		if err := rows.Scan(&principal, &scope); err != nil {
			return ProviderOperationAuthorizationRequest{}, false, err
		}
		candidate := ProviderOperationAuthorizationRequest{Principal: principal, Scope: scope,
			ProfileFingerprint: profile, DisclosureFingerprint: disclosure,
			InputClasses: inputClasses, RetainedArtifactClasses: []string{"embedding_vector_set"}}
		candidates = append(candidates, candidate)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return ProviderOperationAuthorizationRequest{}, false, err
	}
	for _, candidate := range candidates {
		if authorization, err := AuthorizeProviderOperationTx(ctx, tx, vaultID, candidate, at, postgres); err == nil {
			if value := authorization.Expiry; !value.IsZero() && (expiry.IsZero() || value.Before(*expiry)) {
				*expiry = value
			}
			candidate.PriorAuthorization = &authorization
			return candidate, true, nil
		} else if !errors.Is(err, ErrProcessingConsentRequired) && !errors.Is(err, ErrProcessingConsentExpired) && !errors.Is(err, ErrProcessingConsentRevoked) {
			return ProviderOperationAuthorizationRequest{}, false, err
		}
	}
	return ProviderOperationAuthorizationRequest{}, false, nil
}

func (s *Processing) discoverMediaEmbeddingJobs(ctx context.Context, request EmbeddingReconcileRequest, executable map[string]struct{}, consentExpiry *time.Time) (ImageReconcilePosition, error) {
	type target struct {
		version  string
		profile  ProcessingProfileRecord
		binding  document.EmbeddingBindingV1
		checksum string
		consent  ProviderOperationAuthorizationRequest
	}
	quality, err := document.CurrentPhotoQualityFingerprints()
	if err != nil {
		return ImageReconcilePosition{}, err
	}
	profiles := map[string]ProcessingProfileRecord{}
	for _, profile := range request.ImageProfiles {
		profiles[profile.Fingerprint] = profile
	}
	var targets []target
	type pair struct {
		profile string
		version corestore.ContentVersion
		kind    string
	}
	var pairs []pair
	var jobs []EmbeddingJobRequest
	postgres := s.PostgresSchema != ""
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		names := slices.Sorted(maps.Keys(profiles))
		for _, name := range names {
			if name < request.ImageAfter.ProfileFingerprint {
				continue
			}
			var portable document.ProcessingProfileV1
			if err := json.Unmarshal(profiles[name].CanonicalProfile, &portable); err != nil {
				return err
			}
			var eligibility []string
			videoMaxBytes := int64(0)
			for _, binding := range portable.Embeddings {
				if _, ok := executable[binding.Descriptor.Fingerprint]; !ok {
					continue
				}
				switch binding.InputKind {
				case document.EmbeddingInputImage:
					if request.PrepareImageGeneration != nil {
						eligibility = append(eligibility, "(a.display_file_id=f.file_id AND "+PhotoDescriptionEligibility+")")
					}
				case document.EmbeddingInputFace:
					if request.PrepareImageGeneration != nil {
						eligibility = append(eligibility, "("+LiveFaceEmbeddingSourcePredicate+" AND EXISTS(SELECT 1 FROM photo_faces face WHERE face.content_version_id=v.version_id))")
					}
				case document.EmbeddingInputOriginalFile:
					if _, automatic := request.AutomaticVideoBindings[name+"/"+binding.Name]; automatic {
						videoMaxBytes = max(videoMaxBytes, min(binding.MaxInputBytes, media.MaxBytes))
					}
				case document.EmbeddingInputQueryText, document.EmbeddingInputRenditionChunk:
					continue
				}
			}
			if videoMaxBytes > 0 {
				eligibility = append(eligibility, "(a.display_file_id=f.file_id AND "+videoEmbeddingEligibility(postgres)+" AND v.size<=$2)")
			}
			if len(eligibility) == 0 {
				continue
			}
			after := ""
			if name == request.ImageAfter.ProfileFingerprint {
				after = request.ImageAfter.ContentVersionID
			}
			args := []any{after}
			limitPlaceholder := "$2"
			if videoMaxBytes > 0 {
				args = append(args, videoMaxBytes)
				limitPlaceholder = "$3"
			}
			args = append(args, request.Limit+1-len(pairs))
			if err := func() error {
				rows, err := tx.QueryContext(ctx, `SELECT v.version_id,v.blob_hash,v.size,v.recorded_at,a.kind
					FROM content_versions v JOIN nodes n ON n.id=v.node_id
					JOIN photo_files f ON f.node_id=n.id JOIN photo_assets a ON a.asset_id=f.asset_id
					WHERE v.version_id>$1 AND n.current_version_id=v.version_id
					AND (`+strings.Join(eligibility, " OR ")+`)
					ORDER BY v.version_id LIMIT `+limitPlaceholder, args...)
				if err != nil {
					return err
				}
				defer func() { _ = rows.Close() }()
				for rows.Next() {
					p := pair{profile: name}
					if err := rows.Scan(&p.version.ID, &p.version.BlobHash, &p.version.Size, &p.version.RecordedAt, &p.kind); err != nil {
						return err
					}
					pairs = append(pairs, p)
				}
				return rows.Err()
			}(); err != nil {
				return err
			}
			if len(pairs) > request.Limit {
				break
			}
		}
		for i, p := range pairs {
			if i == request.Limit {
				break
			}
			profile := profiles[p.profile]
			var portable document.ProcessingProfileV1
			if err := json.Unmarshal(profile.CanonicalProfile, &portable); err != nil {
				return err
			}
			var fingerprints document.FingerprintSet
			if p.kind == "video" {
				if _, fingerprints, err = document.CanonicalProfile(portable); err != nil {
					return err
				}
			}
			for _, binding := range portable.Embeddings {
				if _, ok := executable[binding.Descriptor.Fingerprint]; !ok {
					continue
				}
				if p.kind == "video" {
					key := profile.Fingerprint + "/" + binding.Name
					if _, automatic := request.AutomaticVideoBindings[key]; !automatic || binding.InputKind != document.EmbeddingInputOriginalFile ||
						p.version.Size > min(binding.MaxInputBytes, media.MaxBytes) {
						continue
					}
					space := request.VectorSpaces[key]
					if space.ID == "" || space.Descriptor.Fingerprint != binding.Descriptor.Fingerprint {
						continue
					}
					generation := DirectEmbeddingGeneration(p.version, profile.Fingerprint, fingerprints.EmbeddingInput[binding.Name], binding)
					generation.AdmissionOrigin = EmbeddingAdmissionOriginAutomaticWatch
					job, found, err := s.discoverAutomaticVideoJobTx(ctx, tx, generation, profile, binding, space.ID, space.Descriptor, request.At, consentExpiry, request.ObserveEligibleBinding)
					if err != nil {
						return err
					}
					if found {
						jobs = append(jobs, job)
					}
					continue
				}
				if request.PrepareImageGeneration == nil ||
					(binding.InputKind != document.EmbeddingInputImage && binding.InputKind != document.EmbeddingInputFace) {
					continue
				}
				var missing bool
				if binding.InputKind == document.EmbeddingInputFace {
					missing, err = faceEmbeddingMissingTx(ctx, tx, p.version.ID, profile.Fingerprint, binding, quality.GridRecipe)
				} else {
					missing, err = imageEmbeddingMissingTx(ctx, tx, p.version.ID, profile.Fingerprint, binding, quality.GridRecipe)
				}
				if err != nil {
					return err
				}
				if !missing {
					continue
				}
				preview, err := VisualPreviewGenerationByRecipeTx(ctx, tx, p.version.ID, quality.GridRecipe)
				if err != nil {
					return err
				}
				key := ImagePreparationRejectionKey{profile.Fingerprint, binding.Name, p.version.ID, preview.Checksum}
				if _, rejected := request.ImageRejections[key]; rejected {
					continue
				}
				consent, found, err := embeddingReconcileConsentTx(ctx, tx, s.Vault, profile.Fingerprint, binding.DisclosureFingerprint, []string{string(binding.InputKind)}, request.At, consentExpiry, postgres)
				if err != nil {
					return err
				}
				if found {
					if request.ObserveEligibleBinding != nil {
						request.ObserveEligibleBinding(binding)
					}
					targets = append(targets, target{version: p.version.ID, profile: profile, binding: binding, checksum: preview.Checksum, consent: consent})
				}
			}
		}
		return nil
	})
	if err != nil {
		return ImageReconcilePosition{}, err
	}
	enqueue := func(job EmbeddingJobRequest) error {
		err := request.Mutate(ctx, func() error {
			_, err := s.EnqueueEmbeddingJob(ctx, job)
			return err
		})
		if errors.Is(err, ErrEmbeddingJobFenced) || errors.Is(err, ErrProcessingConsentRevoked) ||
			errors.Is(err, ErrProcessingConsentExpired) || errors.Is(err, ErrProcessingConsentRequired) {
			return nil
		}
		return err
	}
	for _, target := range targets {
		generation, descriptor, err := request.PrepareImageGeneration(ctx, target.profile, target.binding, target.version)
		if err != nil {
			if ctx.Err() != nil {
				return ImageReconcilePosition{}, ctx.Err()
			}
			var preparation *ImagePreparationError
			if !errors.As(err, &preparation) {
				return ImageReconcilePosition{}, err
			}
			if preparation.Rejected && preparation.EvidenceFingerprint == target.checksum && request.ImageRejections != nil {
				rejectionLimit := request.MaxImageRejections
				if rejectionLimit <= 0 {
					rejectionLimit = 1024
				}
				if len(request.ImageRejections) >= rejectionLimit {
					clear(request.ImageRejections)
				}
				request.ImageRejections[ImagePreparationRejectionKey{target.profile.Fingerprint, target.binding.Name, target.version, target.checksum}] = struct{}{}
			}
			continue
		}
		if err := enqueue(EmbeddingJobRequest{ContentVersionID: target.version, Profile: target.profile, BindingID: target.binding.Name, VectorSpaceID: request.VectorSpaces[target.profile.Fingerprint+"/"+target.binding.Name].ID, Descriptor: descriptor, InputGeneration: generation, Authorization: target.consent}); err != nil {
			return ImageReconcilePosition{}, err
		}
	}
	for _, job := range jobs {
		if err := enqueue(job); err != nil {
			return ImageReconcilePosition{}, err
		}
	}
	if len(pairs) > request.Limit {
		p := pairs[request.Limit-1]
		return ImageReconcilePosition{ProfileFingerprint: p.profile, ContentVersionID: p.version.ID}, nil
	}
	return ImageReconcilePosition{}, nil
}

func (s *Processing) discoverAutomaticVideoJobTx(ctx context.Context, tx *sql.Tx, generation EmbeddingInputGenerationRecord,
	profile ProcessingProfileRecord, binding document.EmbeddingBindingV1, spaceID string,
	descriptor document.EmbeddingDescriptor, at time.Time, expiry *time.Time, observe func(document.EmbeddingBindingV1),
) (EmbeddingJobRequest, bool, error) {
	satisfied, err := exactEmbeddingHeadExistsTx(ctx, tx, generation.SourceVersionID, profile.Fingerprint, binding, generation.ID, spaceID)
	if err != nil || satisfied {
		return EmbeddingJobRequest{}, false, err
	}
	suppression, err := loadEmbeddingPurgeSuppressionTx(ctx, tx,
		EmbeddingHeadKey{generation.SourceVersionID, binding.Name, binding.InputKind}, profile.Fingerprint)
	if err != nil && !errors.Is(err, corestore.ErrNotFound) {
		return EmbeddingJobRequest{}, false, err
	}
	if err == nil && suppression.Active {
		return EmbeddingJobRequest{}, false, nil
	}
	var live bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM embedding_jobs
		WHERE content_version_id=$1 AND profile_fingerprint=$2 AND binding_id=$3 AND input_kind='original_file'
		AND generation_id=$4 AND vector_space_id=$5
		AND (state IN ('queued','retry_wait','running') OR (state='failed' AND failure_code='provider_unavailable')))`,
		generation.SourceVersionID, profile.Fingerprint, binding.Name, generation.ID, spaceID).Scan(&live); err != nil || live {
		return EmbeddingJobRequest{}, false, err
	}
	consent, found, err := embeddingReconcileConsentTx(ctx, tx, s.Vault, profile.Fingerprint,
		AutomaticOriginalFileDisclosureFingerprint(binding), []string{AutomaticOriginalFileConsentClass}, at.UTC(), expiry, s.PostgresSchema != "")
	if err != nil || !found {
		return EmbeddingJobRequest{}, false, err
	}
	prior := consent.PriorAuthorization
	if prior == nil {
		return EmbeddingJobRequest{}, false, errors.New("embedding reconciliation consent lacks admission authority")
	}
	jobID := embeddingJobID(s.Vault, generation.SourceVersionID, profile.Fingerprint,
		binding.Name, binding.InputKind, generation.ID, prior.GrantID,
		prior.ProcessingIncarnationID, prior.RevocationFence)
	enqueue, err := embeddingReconcileJobNeedsEnqueueTx(ctx, tx, jobID, binding, observe)
	if err != nil || !enqueue {
		return EmbeddingJobRequest{}, false, err
	}
	return EmbeddingJobRequest{
		ContentVersionID: generation.SourceVersionID, Profile: profile, BindingID: binding.Name,
		VectorSpaceID: spaceID, Descriptor: descriptor, InputGeneration: generation, Authorization: consent,
	}, true, nil
}

func embeddingReconcileJobNeedsEnqueueTx(ctx context.Context, tx *sql.Tx, jobID string,
	binding document.EmbeddingBindingV1, observe func(document.EmbeddingBindingV1),
) (bool, error) {
	var state string
	var failure sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT state,failure_code FROM embedding_jobs WHERE job_id=$1`, jobID).Scan(&state, &failure)
	if errors.Is(err, sql.ErrNoRows) {
		if observe != nil {
			observe(binding)
		}
		return true, nil
	}
	if err != nil {
		return false, err
	}
	const failedState = "failed"
	recoverableAuthorization := state == failedState && failure.Valid &&
		EmbeddingFailureCode(failure.String) == EmbeddingFailureAuthorization
	if observe != nil && (state != failedState || recoverableAuthorization) && state != "completed" {
		observe(binding)
	}
	return state == "abandoned" || recoverableAuthorization, nil
}

// imageEmbeddingMissingTx reports whether the version's ready preview still
// lacks a head or job for the binding and no derivative purge suppresses it.
func imageEmbeddingMissingTx(ctx context.Context, tx *sql.Tx, version, profile string, binding document.EmbeddingBindingV1, recipe string) (bool, error) {
	if eligible, err := PhotoDescriptionEligibleTx(ctx, tx, version); err != nil || !eligible {
		return false, err
	}
	var missing bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM visual_preview_generations vp WHERE vp.content_version_id=$1 AND vp.recipe_fingerprint=$2 AND vp.state='ready'
                  AND NOT EXISTS(SELECT 1 FROM embedding_heads eh JOIN embedding_sets es ON es.embedding_set_id=eh.embedding_set_id JOIN embedding_input_generations eig ON eig.generation_id=es.input_generation_id WHERE eh.content_version_id=vp.content_version_id AND eh.profile_fingerprint=$3 AND eh.binding_id=$4 AND eh.input_kind='image' AND eig.evidence_fingerprint=vp.checksum)
                  AND NOT EXISTS(SELECT 1 FROM embedding_jobs j JOIN embedding_input_generations eig ON eig.generation_id=j.generation_id WHERE j.content_version_id=vp.content_version_id AND j.profile_fingerprint=$5 AND j.binding_id=$6 AND j.input_kind='image' AND eig.evidence_fingerprint=vp.checksum))`, version, recipe, profile, binding.Name, profile, binding.Name).Scan(&missing); err != nil || !missing {
		return false, err
	}
	suppression, err := loadEmbeddingPurgeSuppressionTx(ctx, tx, EmbeddingHeadKey{version, binding.Name, binding.InputKind}, profile)
	if errors.Is(err, corestore.ErrNotFound) {
		return true, nil
	}
	return err == nil && !suppression.Active, err
}

func ValidateImageEmbeddingGeneration(generation EmbeddingInputGenerationRecord, bindingID string) error {
	if generation.ChunkPolicyFingerprint != ImageEmbeddingPolicyFingerprint() {
		return errors.New("unknown image embedding producer policy")
	}
	if generation.ID != ImageEmbeddingGenerationID(generation.SourceVersionID, generation.ProcessingProfileFingerprint, bindingID, generation.EvidenceFingerprint) {
		return errors.New("image generation does not match exact processing profile binding identity")
	}
	return nil
}

func validateImageEmbeddingGenerationTx(ctx context.Context, tx *sql.Tx, generation EmbeddingInputGenerationRecord, bindingID string) error {
	if err := ValidateImageEmbeddingGeneration(generation, bindingID); err != nil {
		return err
	}
	return validateImageEmbeddingPreviewTx(ctx, tx, generation)
}

// ImageEmbeddingPreviewEligibilitySQL checks retained preview eligibility for
// source capture. g names the generation.
func (s *Processing) ImageEmbeddingPreviewEligibilitySQL(inputs, recipe string) string {
	return `COALESCE(g.attachment_id,'')='' AND COALESCE(g.generation_blob_hash,'')='' AND g.input_count=1 AND
		EXISTS(SELECT 1 FROM ` + inputs + ` i WHERE i.generation_id=g.generation_id
			AND i.input_id=` + corestore.StoredStringSQL(s.PostgresSchema != "", "g.source_version_id") + ` AND i.rendered_checksum=g.generation_checksum) AND
		` + currentImageEmbeddingRecipeSQL("g.source_version_id", "g.evidence_fingerprint", recipe)
}

func validateImageEmbeddingPreviewTx(ctx context.Context, tx *sql.Tx, generation EmbeddingInputGenerationRecord) error {
	eligible, err := PhotoDescriptionEligibleTx(ctx, tx, generation.SourceVersionID)
	if err != nil {
		return err
	}
	if !eligible {
		return ErrEmbeddingJobFenced
	}
	fingerprints, err := document.CurrentPhotoQualityFingerprints()
	if err != nil {
		return err
	}
	preview, err := VisualPreviewGenerationByRecipeTx(ctx, tx, generation.SourceVersionID, fingerprints.GridRecipe)
	if err != nil {
		return err
	}
	if preview.Preview.State != document.VisualPreviewReady || generation.EvidenceFingerprint != preview.Checksum || generation.AttachmentID != "" || generation.GenerationBlobHash != "" || len(generation.Inputs) != 1 || generation.Inputs[0] != (EmbeddingInputReference{ID: generation.SourceVersionID, RenderedChecksum: generation.GenerationChecksum}) {
		return ErrEmbeddingJobFenced
	}
	return nil
}

func videoEmbeddingEligibility(postgres bool) string {
	return `a.kind='video' AND ` + LiveIncludedDisplayPredicate +
		` AND a.hidden_at IS NULL AND ` + MimeBaseSQL(postgres, "v.mime_type") + `='video/mp4' AND v.size>0`
}

// validateAutomaticVideoEligibilityTx enforces the media inspection ceiling as
// well as the binding limit. Daemon configuration caps automatic bindings at
// Voyage's 20,000,000 bytes, while Go callers may pass stored profiles up to 1 GiB.
func validateAutomaticVideoEligibilityTx(ctx context.Context, tx *sql.Tx, versionID string, maxBytes int64, postgres bool) error {
	var eligible bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM content_versions v JOIN nodes n ON n.id=v.node_id
		JOIN photo_files f ON f.node_id=n.id JOIN photo_assets a ON a.asset_id=f.asset_id
		WHERE v.version_id=$1 AND n.current_version_id=v.version_id AND a.display_file_id=f.file_id AND `+
		videoEmbeddingEligibility(postgres)+` AND v.size<=$2)`, versionID, min(maxBytes, media.MaxBytes)).Scan(&eligible); err != nil {
		return err
	}
	if !eligible {
		return ErrEmbeddingJobFenced
	}
	return nil
}
