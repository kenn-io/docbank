package processingstore_test

import (
	"bytes"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkRenditionJobsDeduplicateSharedBuildAndFenceLeaseTheft(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	profile := storetest.CatalogProcessingProfile(t, false)
	embeddingProfile := storetest.CatalogProcessingProfile(t, true)
	request := storetest.RenditionJobTestRequest(versions[0], profile)

	first, firstWaiter := storetest.QueueRendition(t, s, request)
	request = storetest.RenditionJobTestRequest(versions[1], embeddingProfile)
	second, secondWaiter := storetest.QueueRendition(t, s, request)
	assert.Equal(t, first.ID, second.ID)
	assert.NotEqual(t, firstWaiter.ID, secondWaiter.ID)
	assert.Equal(t, first.SourceSHA256, second.SourceSHA256)
	assert.Equal(t, 2, second.WaiterCount)

	firstClaim, now := storetest.ClaimRendition(t, s, first.ID, "worker-a")
	assert.Equal(t, int64(1), firstClaim.Epoch)

	_, err := s.ClaimRenditionJob(t.Context(), first.ID, "worker-a", now.Add(time.Second), time.Minute, nil)
	require.ErrorIs(t, err, processingstore.ErrRenditionJobLeaseHeld)
	_, err = s.ClaimRenditionJob(t.Context(), first.ID, "worker-b", now.Add(time.Second), time.Minute, nil)
	require.ErrorIs(t, err, processingstore.ErrRenditionJobLeaseHeld)

	secondClaim, err := s.ClaimRenditionJob(t.Context(), first.ID, "worker-b", now.Add(2*time.Minute), time.Minute, nil)
	require.NoError(t, err)
	assert.Equal(t, int64(2), secondClaim.Epoch)
	require.ErrorIs(t,
		s.MarkRenditionJobRetry(t.Context(), firstClaim, processingstore.RenditionFailureTransient,
			now.Add(3*time.Minute), now.Add(4*time.Minute)),
		processingstore.ErrRenditionJobFenced,
	)
}

// rejectReplacedWaiter revokes and regrants a queued waiter's consent, then
// shows that the old waiter cannot start the provider under the new grant.
func rejectReplacedWaiter(t *testing.T, s *store.Store, versionID string) (waiterID string) {
	t.Helper()
	request := storetest.RenditionJobTestRequest(versionID, storetest.CatalogProcessingProfile(t, false))
	job, waiter := storetest.QueueRendition(t, s, request)
	storetest.RevokeConsentFor(t, s, request.Authorization)
	replacementJob, replacementWaiter := storetest.QueueRendition(t, s, request)
	require.Equal(t, job.ID, replacementJob.ID)
	require.NotEqual(t, waiter.ID, replacementWaiter.ID)

	claim, now := storetest.ClaimRendition(t, s, job.ID, "worker:replacement-consent")
	_, err := s.BeginRenditionProvider(t.Context(), claim, waiter.ID,
		now.Add(time.Second), storetest.RenditionJobTestSnapshot(request))
	require.ErrorIs(t, err, processingstore.ErrRenditionJobWaiterReselected)
	requireWaiterRejected(t, s, waiter.ID, processingstore.RenditionFailureConsent)
	return waiter.ID
}

func requireWaiterRejected(t *testing.T, s *store.Store, waiterID string, code processingstore.RenditionFailureCode) {
	t.Helper()
	waiter, err := s.RenditionJobWaiterByID(t.Context(), waiterID)
	require.NoError(t, err)
	require.Equal(t, "rejected", waiter.State)
	require.Equal(t, code, waiter.FailureCode)
}

func checkRenditionJobWaiterCannotAdoptReplacementConsent(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	rejectReplacedWaiter(t, s, storetest.SeedRenditionCatalogVersions(t, s)[0])
}

func TestRenditionJobWaiterRejectedRestoresFromBackup(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	waiterID := rejectReplacedWaiter(t, s, versions[0])

	backup := storetest.ExportMetadata(t, s)
	require.Contains(t, string(backup), `"failure_code":"consent"`)
	requireWaiterRejected(t, storetest.RestoreMetadata(t, backup), waiterID, processingstore.RenditionFailureConsent)
}

func checkRenditionJobsSeparateDifferentExecutionIdentities(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	profile := storetest.CatalogProcessingProfile(t, false)
	baseRequest := storetest.RenditionJobTestRequest(versions[0], profile)
	first, _ := storetest.QueueRendition(t, s, baseRequest)

	mutations := map[string]func(*document.RenditionExecutionIdentityV1){
		"capability checksum": func(identity *document.RenditionExecutionIdentityV1) {
			identity.Upload.CapabilityRecordChecksum = storetest.TestSHA256([]byte("execution-capability-change"))
			identity.Authorization.CapabilityRecordChecksum = identity.Upload.CapabilityRecordChecksum
		},
		"provider metadata checksum": func(identity *document.RenditionExecutionIdentityV1) {
			identity.Upload.ProviderMetadataChecksum = storetest.TestSHA256([]byte("execution-metadata-change"))
			identity.Authorization.ProviderMetadataChecksum = identity.Upload.ProviderMetadataChecksum
		},
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			request := baseRequest
			request.ExecutionIdentity = baseRequest.ExecutionIdentity
			request.ExecutionIdentity.Authorization.AllowedArtifactRoles = append(
				[]document.EvidenceArtifactRole(nil),
				baseRequest.ExecutionIdentity.Authorization.AllowedArtifactRoles...)
			mutate(&request.ExecutionIdentity)
			second, _ := storetest.MustEnqueueRendition(t, s, request)
			require.NotEqual(t, first.ID, second.ID)
		})
	}
}

// A profile change alone moves the capability checksum. Its request must not
// join a job the provider still holds or a queued Docling recording, which only
// the first profile can run; a queued non-Docling job does not block it.
func checkEnqueueRenditionJobRefusesUnfinishedJobAfterProfileChange(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	request := storetest.RenditionJobTestRequest(versions[0], storetest.CatalogProcessingProfile(t, false))
	first, firstWaiter := storetest.QueueRendition(t, s, request)

	beforeAccept := storetest.RenditionJobTestRequest(versions[0], storetest.CatalogProcessingProfile(t, true))
	beforeAccept.ExecutionIdentity.Upload.CapabilityRecordChecksum = storetest.TestSHA256([]byte("queued-capability"))
	beforeAccept.ExecutionIdentity.Authorization.CapabilityRecordChecksum = beforeAccept.ExecutionIdentity.Upload.CapabilityRecordChecksum
	separate, _ := storetest.QueueRendition(t, s, beforeAccept)
	assert.NotEqual(t, first.ID, separate.ID)

	claim, now := storetest.ClaimRendition(t, s, first.ID, "worker:first-profile")
	storetest.BeginRendition(t, s, claim, firstWaiter.ID, request, now)
	require.NoError(t, s.CheckpointRenditionProvider(t.Context(), claim, "provider-issued-handle", now.Add(2*time.Second)))

	moved := storetest.RenditionJobTestRequest(versions[0], storetest.CatalogProcessingProfile(t, true))
	moved.ExecutionIdentity.Upload.CapabilityRecordChecksum = storetest.TestSHA256([]byte("moved-capability"))
	moved.ExecutionIdentity.Authorization.CapabilityRecordChecksum = moved.ExecutionIdentity.Upload.CapabilityRecordChecksum

	_, _, err := s.EnqueueRenditionJob(t.Context(), moved)
	require.ErrorIs(t, err, processingstore.ErrRenditionJobUnfinished)
	job, _ := storetest.QueueRendition(t, s, request)
	assert.Equal(t, first.ID, job.ID)

	doclingProfile := func(withEmbedding bool) processingstore.ProcessingProfileRecord {
		return storetest.CatalogProcessingProfileWith(t, withEmbedding, func(profile *document.ProcessingProfileV1) {
			profile.Rendition.Descriptor.ID = document.DoclingProviderID
		})
	}
	doclingAudio := func(profile processingstore.ProcessingProfileRecord, capability string) processingstore.RenditionJobRequest {
		req := storetest.RenditionJobTestRequest(versions[0], profile)
		req.ExecutionIdentity.Upload.MediaFamily, req.ExecutionIdentity.Upload.MediaType = "audio", "audio/mpeg"
		req.ExecutionIdentity.Authorization.MediaFamily, req.ExecutionIdentity.Authorization.MediaType = "audio", "audio/mpeg"
		req.ExecutionIdentity.Authorization.ProviderID = document.DoclingProviderID
		if capability != "" {
			req.ExecutionIdentity.Upload.CapabilityRecordChecksum = storetest.TestSHA256([]byte(capability))
			req.ExecutionIdentity.Authorization.CapabilityRecordChecksum = req.ExecutionIdentity.Upload.CapabilityRecordChecksum
		}
		return req
	}
	recording := doclingAudio(doclingProfile(false), "")
	queuedRecording, _ := storetest.QueueRendition(t, s, recording)
	movedRecording := doclingAudio(doclingProfile(true), "moved-docling-capability")
	_, _, err = s.EnqueueRenditionJob(t.Context(), movedRecording)
	require.ErrorIs(t, err, processingstore.ErrRenditionJobUnfinished)
	sameRecording, _ := storetest.QueueRendition(t, s, recording)
	assert.Equal(t, queuedRecording.ID, sameRecording.ID)
}

// Reopening a failed job uploads again, so it must also find a job the
// provider still holds under another profile.
func checkEnqueueRenditionJobRefusesReopenWhileAnotherProfileIsUnfinished(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	request := storetest.RenditionJobTestRequest(versions[0], storetest.CatalogProcessingProfile(t, false))
	failed, _ := storetest.QueueRendition(t, s, request)
	claim, now := storetest.ClaimRendition(t, s, failed.ID, "worker:first-profile")
	require.NoError(t, s.MarkRenditionJobFailed(t.Context(), claim, processingstore.RenditionFailureConsent, now.Add(time.Second)))
	moved := storetest.RenditionJobTestRequest(versions[0], storetest.CatalogProcessingProfile(t, true))
	moved.ExecutionIdentity.Upload.CapabilityRecordChecksum = storetest.TestSHA256([]byte("moved-capability"))
	moved.ExecutionIdentity.Authorization.CapabilityRecordChecksum = moved.ExecutionIdentity.Upload.CapabilityRecordChecksum
	sent, sentWaiter := storetest.QueueRendition(t, s, moved)
	claim, now = storetest.ClaimRendition(t, s, sent.ID, "worker:second-profile")
	storetest.BeginRendition(t, s, claim, sentWaiter.ID, moved, now)
	require.NoError(t, s.CheckpointRenditionProvider(t.Context(), claim, "provider-issued-handle", now.Add(2*time.Second)))

	_, _, err := s.EnqueueRenditionJob(t.Context(), request)
	require.ErrorIs(t, err, processingstore.ErrRenditionJobUnfinished)
}

func checkRenditionJobsUseCapturedPolicyToSeparateRetentionOutputs(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	firstProfile := storetest.CatalogProcessingProfile(t, false)
	firstRequest := storetest.RenditionJobTestRequest(versions[0], firstProfile)
	first, _ := storetest.QueueRendition(t, s, firstRequest)

	secondProfile := storetest.CatalogProcessingProfileWith(t, false,
		func(profile *document.ProcessingProfileV1) {
			profile.RetentionDisclosure.RetainTypedArtifacts = false
		})
	secondRequest := storetest.RenditionJobTestRequest(versions[1], secondProfile)
	secondRequest.CapturedArtifactPolicy = jsontext.Value(
		`{"roles":[{"max_count":1,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"}],"version":1}`)
	secondRequest.Authorization.RetainedArtifactClasses = []string{
		"normalized_evidence", "sanitized_markdown",
	}
	second, _ := storetest.QueueRendition(t, s, secondRequest)
	assert.NotEqual(t, first.ID, second.ID)
}

func checkEnqueueRenditionJobRejectsFilenameDisclosureIdentityDrift(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	profile := storetest.CatalogProcessingProfile(t, false)
	request := storetest.RenditionJobTestRequest(versions[0], profile)
	request.ExecutionIdentity.Authorization.DiscloseFilename = true
	storetest.GrantRenditionJobConsent(t, s, request)

	_, _, err := s.EnqueueRenditionJob(t.Context(), request)
	require.ErrorContains(t, err, "execution identity omits the disclosed filename")
}

func TestEnqueueRenditionJobRejectsExecutionOutsideProfile(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		mutate func(*document.RenditionExecutionIdentityV1)
	}{
		{"evidence policy", func(identity *document.RenditionExecutionIdentityV1) {
			identity.EvidencePolicy.MaxDocumentChars--
		}},
		{"rendition policy", func(identity *document.RenditionExecutionIdentityV1) {
			identity.RenditionPolicy.MaxUnitRunes--
		}},
		{"document bytes", func(identity *document.RenditionExecutionIdentityV1) {
			identity.Upload.ByteLength = 2 << 20
			identity.Authorization.SourceBytes = identity.Upload.ByteLength
		}},
		{"response bytes", func(identity *document.RenditionExecutionIdentityV1) {
			identity.Authorization.MaxTotalResultBytes = 2 << 20
		}},
		{"unrequested artifact role", func(identity *document.RenditionExecutionIdentityV1) {
			identity.Authorization.AllowedArtifactRoles = []document.EvidenceArtifactRole{
				document.EvidenceArtifactImage,
			}
		}},
		{"requested artifact omitted", func(identity *document.RenditionExecutionIdentityV1) {
			identity.Authorization.AllowedArtifactRoles = nil
			identity.Authorization.MaxArtifacts = 0
			identity.Authorization.MaxArtifactBytes = 0
		}},
		{"unrequested provider Markdown", func(identity *document.RenditionExecutionIdentityV1) {
			identity.Authorization.MaxProviderMarkdownBytes = 1
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			s, versions := storetest.NewRenditionCatalogFixture(t)
			profile := storetest.CatalogProcessingProfile(t, false)
			request := storetest.RenditionJobTestRequest(versions[0], profile)
			test.mutate(&request.ExecutionIdentity)
			storetest.GrantRenditionJobConsent(t, s, request)

			_, _, err := s.EnqueueRenditionJob(t.Context(), request)
			require.ErrorContains(t, err, "execution identity does not match immutable profile")
		})
	}
}

func TestEnqueueRenditionJobRejectsCapturedPolicyProfileConflicts(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		mutate    func(*document.ProcessingProfileV1)
		execution func(*document.RenditionExecutionIdentityV1)
		policy    jsontext.Value
		message   string
	}{
		{
			name: "sanitized Markdown disabled",
			mutate: func(profile *document.ProcessingProfileV1) {
				profile.RetentionDisclosure.RetainSanitizedMarkdown = false
			},
			policy:  jsontext.Value(storetest.CatalogCapturedPolicy),
			message: `role "sanitized_markdown" deterministically produces 0 artifacts outside [1,1]`,
		},
		{
			name:    "normalized evidence count excludes deterministic output",
			policy:  jsontext.Value(`{"roles":[{"max_count":2,"min_count":2,"role":"normalized_evidence"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"}],"version":1}`),
			message: `role "normalized_evidence" deterministically produces 1 artifacts outside [2,2]`,
		},
		{
			name: "optional typed artifact retention disabled",
			mutate: func(profile *document.ProcessingProfileV1) {
				profile.RetentionDisclosure.RetainTypedArtifacts = false
			},
			policy:  jsontext.Value(`{"roles":[{"max_count":1,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"},{"max_count":1,"min_count":0,"role":"structured_evidence"}],"version":1}`),
			message: `role "structured_evidence" is captured but not retained by the processing profile`,
		},
		{
			name: "optional provider Markdown retention disabled",
			mutate: func(profile *document.ProcessingProfileV1) {
				profile.Rendition.RequestedArtifacts = []document.EvidenceArtifactRole{
					document.EvidenceArtifactMarkdown,
				}
			},
			execution: func(identity *document.RenditionExecutionIdentityV1) {
				identity.Authorization.AllowedArtifactRoles = nil
				identity.Authorization.MaxProviderMarkdownBytes = 1
				identity.Authorization.MaxArtifactBytes = 0
				identity.Authorization.MaxArtifacts = 0
			},
			policy:  jsontext.Value(`{"roles":[{"max_count":1,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":0,"role":"provider_markdown"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"}],"version":1}`),
			message: `role "provider_markdown" is captured but not retained by the processing profile`,
		},
		{
			name:    "retained typed artifact omitted",
			policy:  jsontext.Value(`{"roles":[{"max_count":1,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"}],"version":1}`),
			message: `retained role "structured_evidence" is absent from the captured artifact policy`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, versions := storetest.NewRenditionCatalogFixture(t)
			profile := storetest.CatalogProcessingProfileWith(t, false, test.mutate)
			request := storetest.RenditionJobTestRequest(versions[0], profile)
			if test.execution != nil {
				test.execution(&request.ExecutionIdentity)
			}
			if test.policy != nil {
				request.CapturedArtifactPolicy = test.policy
			}

			_, _, err := s.EnqueueRenditionJob(t.Context(), request)
			require.ErrorContains(t, err, test.message)
		})
	}
}

func checkEnqueueRenditionJobReusesAndRootsExistingSharedBuild(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	profile := storetest.CatalogProcessingProfile(t, false)
	request := storetest.RenditionJobTestRequest(versions[0], profile)
	_, executionFingerprint, err := document.CanonicalRenditionExecutionIdentityV1(request.ExecutionIdentity)
	require.NoError(t, err)
	jobID := processingstore.RenditionSharedBuildID(
		s.VaultID(), storetest.CatalogSourceHash, profile.RenditionRequestFingerprint,
		profile.EvidenceLexicalFingerprint, processingstore.DigestCatalogJSON(request.CapturedArtifactPolicy), executionFingerprint,
	)
	build := storetest.CatalogRenditionBuild(s, profile)
	build.ID = jobID
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))

	job, _ := storetest.QueueRendition(t, s, request)
	assert.Equal(t, jobID, job.ID)
	assert.Equal(t, processingstore.RenditionPhaseBuildStaged, job.Phase)
	plan, err := s.DerivativeGCPlan(t.Context())
	require.NoError(t, err)
	assert.Empty(t, plan.Builds, "a queued build-reuse job must root its immutable input")
	claim, now := storetest.ClaimRendition(t, s, job.ID, "worker:shared-build")
	_, err = s.StageRenditionJobGeneration(t.Context(), claim, storetest.TestSHA256([]byte("shared-build-generation")), now.Add(time.Second))
	require.NoError(t, err)
	_, err = s.PublishRenditionJob(t.Context(), claim, now.Add(2*time.Second))
	require.NoError(t, err)
	moved := storetest.RenditionJobTestRequest(versions[0], storetest.CatalogProcessingProfile(t, true))
	moved.ExecutionIdentity.Upload.CapabilityRecordChecksum = storetest.TestSHA256([]byte("moved-capability"))
	moved.ExecutionIdentity.Authorization.CapabilityRecordChecksum = moved.ExecutionIdentity.Upload.CapabilityRecordChecksum
	reused, _ := storetest.QueueRendition(t, s, moved)
	require.Equal(t, jobID, reused.ID, "an embedding-only change must retain the existing rendition build")
	require.Equal(t, processingstore.RenditionPhaseBuildStaged, reused.Phase)
	different := storetest.RenditionJobTestRequest(versions[0], storetest.CatalogProcessingProfileWith(t, true, func(p *document.ProcessingProfileV1) {
		p.Rendition.UploadOptionsFingerprint = storetest.TestSHA256([]byte("different-extractor-options"))
	}))
	separate, _ := storetest.QueueRendition(t, s, different)
	require.NotEqual(t, jobID, separate.ID, "a changed extractor request needs its own build")
}

func checkEnqueueCompletedRenditionJobRestoresSupersededHeadWithoutProviderEgress(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, test := range []struct {
		name      string
		principal string
	}{
		{name: "same principal", principal: "operator:synthetic"},
		{name: "new principal", principal: "operator:new-principal"},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := open(t)
			versions := storetest.SeedRenditionCatalogVersions(t, s)
			profile := storetest.CatalogProcessingProfile(t, false)
			request := storetest.RenditionJobTestRequest(versions[0], profile)
			job, waiter := storetest.QueueRendition(t, s, request)
			claim, now := storetest.ClaimRendition(t, s, job.ID, "worker:initial-publication")
			storetest.BeginRendition(t, s, claim, waiter.ID, request, now)
			build := storetest.StageRenditionBuild(t, s, claim, profile, now)
			stageRenditionGeneration(t, s, claim, "initial-requeue-generation", now)
			_, err := s.PublishRenditionJob(t.Context(), claim, now.Add(4*time.Second))
			require.NoError(t, err)

			replacement := storetest.CloneCatalogBuild(build)
			replacement.ID = storetest.TestSHA256([]byte("superseding-same-version-build"))
			replacementPolicy := jsontext.Value(`{"roles":[{"max_count":2,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"}],"version":1}`)
			replacement.CapturedArtifactPolicy = replacementPolicy
			replacement.CapturedArtifactPolicyFingerprint = storetest.TestSHA256(replacementPolicy)
			require.NoError(t, s.StageRenditionBuild(t.Context(), replacement))
			replacementGeneration, err := s.StageLexicalGeneration(
				t.Context(), storetest.TestSHA256([]byte("superseding-same-version-generation")))
			require.NoError(t, err)
			replacementAttachment := processingstore.RenditionAttachmentRecord{
				ID:      processingstore.RenditionScopedID("attachment", replacement.ID, versions[0], profile.Fingerprint),
				VaultID: s.VaultID(), ContentVersionID: versions[0], BuildID: replacement.ID,
				Profile: profile, AttachedAt: now.Add(5 * time.Second).Format(corestore.TimestampLayout),
			}
			require.NoError(t, s.PublishRenditionAndLexicalHeads(
				t.Context(), replacementAttachment, corestore.RenditionHeadRecord{
					ContentVersionID: versions[0], ProcessingProfileFingerprint: profile.Fingerprint,
					AttachmentID: replacementAttachment.ID,
					PublishedAt:  now.Add(5 * time.Second).Format(corestore.TimestampLayout),
				}, replacementGeneration.ID))

			request.Authorization.Principal = test.principal
			requeued, _ := storetest.QueueRendition(t, s, request)
			assert.Equal(t, processingstore.RenditionJobQueued, requeued.State)
			assert.Equal(t, processingstore.RenditionPhaseBuildStaged, requeued.Phase)
			republishClaim, err := s.ClaimRenditionJob(
				t.Context(), job.ID, "worker:head-reconciliation", now.Add(6*time.Second), time.Minute, nil)
			require.NoError(t, err)
			_, err = s.StageRenditionJobGeneration(
				t.Context(), republishClaim,
				storetest.TestSHA256([]byte("head-reconciliation-"+test.name)), now.Add(7*time.Second))
			require.NoError(t, err)
			_, err = s.PublishRenditionJob(t.Context(), republishClaim, now.Add(8*time.Second))
			require.NoError(t, err)
			active, err := s.ActiveRendition(t.Context(), versions[0], profile.Fingerprint)
			require.NoError(t, err)
			assert.Equal(t, job.ID, active.Build.ID)
			var providerStarted bool
			require.NoError(t, s.DB.QueryRowContext(t.Context(),
				`SELECT provider_started FROM rendition_jobs WHERE job_id=$1`, job.ID,
			).Scan(&providerStarted))
			assert.False(t, providerStarted,
				"head reconciliation of an immutable completed build must not repeat provider egress")
		})
	}
}

func checkPurgeDerivativesCancelsQueuedRenditionJobAndSuppressesReenqueue(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	profile := storetest.CatalogProcessingProfile(t, false)
	request := storetest.RenditionJobTestRequest(versions[0], profile)
	job, _ := storetest.QueueRendition(t, s, request)

	_, err := s.PurgeDerivatives(t.Context(), processingstore.PurgeRequest{
		ContentVersionIDs: []string{versions[0]},
	})
	require.NoError(t, err)
	_, err = s.RenditionJobByID(t.Context(), job.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	_, _, err = s.EnqueueRenditionJob(t.Context(), request)
	require.ErrorIs(t, err, processingstore.ErrRenditionJobStaleAuthority)
}

func TestEnqueueRenditionJobRequiresCompleteConsentClasses(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		narrow  func(*processingstore.ProviderOperationAuthorizationRequest)
		message string
	}{
		{"every retained artifact class", func(authorization *processingstore.ProviderOperationAuthorizationRequest) {
			authorization.RetainedArtifactClasses = []string{"normalized_evidence"}
		}, "retained artifact classes"},
		{"original source input", func(authorization *processingstore.ProviderOperationAuthorizationRequest) {
			authorization.InputClasses = []string{"derived_upload"}
		}, "input classes"},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, versions := storetest.NewRenditionCatalogFixture(t)
			request := storetest.RenditionJobTestRequest(versions[0], storetest.CatalogProcessingProfile(t, false))
			test.narrow(&request.Authorization)

			_, _, err := s.EnqueueRenditionJob(t.Context(), request)
			require.ErrorContains(t, err, test.message)
		})
	}
}

func checkEnqueueRenditionJobRejectsNewWaiterForTerminalBuild(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, test := range []struct {
		name      string
		finish    func(*store.Store, processingstore.RenditionJobClaim, time.Time) error
		wantErr   error
		wantState processingstore.RenditionJobState
	}{
		{
			name: "operator required",
			finish: func(s *store.Store, claim processingstore.RenditionJobClaim, at time.Time) error {
				return s.MarkRenditionJobOperatorRequired(t.Context(), claim, at)
			},
			wantErr: processingstore.ErrRenditionJobOperatorRequired, wantState: processingstore.RenditionJobOperatorRequired,
		},
		{
			name: "failed",
			finish: func(s *store.Store, claim processingstore.RenditionJobClaim, at time.Time) error {
				return s.MarkRenditionJobFailed(t.Context(), claim, processingstore.RenditionFailureTerminal, at)
			},
			wantErr: processingstore.ErrRenditionJobTerminal, wantState: processingstore.RenditionJobFailed,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := open(t)
			versions := storetest.SeedRenditionCatalogVersions(t, s)
			profile := storetest.CatalogProcessingProfile(t, false)
			request := storetest.RenditionJobTestRequest(versions[0], profile)
			job, _ := storetest.QueueRendition(t, s, request)
			claim, now := storetest.ClaimRendition(t, s, job.ID, "worker-terminal")
			require.NoError(t, test.finish(s, claim, now.Add(time.Second)))

			request.Authorization.Principal = "operator:late-waiter"
			storetest.GrantRenditionJobConsent(t, s, request)
			_, _, err := s.EnqueueRenditionJob(t.Context(), request)
			require.ErrorIs(t, err, test.wantErr)

			current, err := s.RenditionJobByID(t.Context(), job.ID)
			require.NoError(t, err)
			assert.Equal(t, test.wantState, current.State)
			assert.Equal(t, 1, current.WaiterCount,
				"a rejected join must not leave an unreachable waiting waiter")
		})
	}
}

func checkEnqueueRenditionJobReopensFailedScannedPDF(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	profile := storetest.CatalogProcessingProfileWith(t, false, func(profile *document.ProcessingProfileV1) {
		profile.Rendition.Descriptor.ID = document.PDFPagesProviderID
		profile.Rendition.AdapterContract = document.PDFPagesAdapterContract
	})
	request := storetest.RenditionJobTestRequest(versions[0], profile)
	request.ExecutionIdentity.Authorization.ProviderID = document.PDFPagesProviderID
	job, waiter := storetest.QueueRendition(t, s, request)
	claim, now := storetest.ClaimRendition(t, s, job.ID, "worker-a")
	storetest.BeginRendition(t, s, claim, waiter.ID, request, now)
	require.NoError(t, s.MarkRenditionJobFailed(t.Context(), claim, processingstore.RenditionFailureTerminal, now.Add(time.Second)))
	_, _, err := s.EnqueueRenditionJob(t.Context(), request)
	require.ErrorIs(t, err, processingstore.ErrRenditionJobTerminal, "only a person's start reopens a failed job")
	request.ExplicitStart = true
	reopened, _, err := s.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	assert.Equal(t, processingstore.RenditionJobQueued, reopened.State)
	assert.Equal(t, processingstore.RenditionPhaseQueued, reopened.Phase)
	assert.Zero(t, reopened.ProviderAttempts)
	assert.Empty(t, reopened.FailureCode)
	var explicit int
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM photo_description_explicit_waiters`).Scan(&explicit))
	assert.Zero(t, explicit, "a scanned PDF is not a photo description")
}

func checkEnqueueRenditionJobRejectsUnauthorizedWaiter(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	request := storetest.RenditionJobTestRequest(versions[0], storetest.CatalogProcessingProfile(t, false))

	_, _, err := s.EnqueueRenditionJob(t.Context(), request)
	require.ErrorIs(t, err, processingstore.ErrProcessingConsentRequired)
}

func checkRenditionJobWorkChoosesAnAuthorizedWaiter(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	profile := storetest.CatalogProcessingProfile(t, false)
	firstRequest := storetest.RenditionJobTestRequest(versions[0], profile)
	firstRequest.Authorization.Principal = "operator:first-candidate"
	secondRequest := storetest.RenditionJobTestRequest(versions[1], profile)
	secondRequest.Authorization.Principal = "operator:second-candidate"
	storetest.GrantRenditionJobConsent(t, s, firstRequest)
	storetest.GrantRenditionJobConsent(t, s, secondRequest)
	job, firstWaiter := storetest.MustEnqueueRendition(t, s, firstRequest)
	_, secondWaiter := storetest.MustEnqueueRendition(t, s, secondRequest)
	revoked, expected := firstRequest, secondWaiter
	if secondWaiter.ID < firstWaiter.ID {
		revoked, expected = secondRequest, firstWaiter
	}
	storetest.RevokeConsentFor(t, s, revoked.Authorization)
	claim, now := storetest.ClaimRendition(t, s, job.ID, "worker-a")

	work, err := s.RenditionJobWorkByClaim(t.Context(), claim, now.Add(time.Second))
	require.NoError(t, err)
	assert.Equal(t, expected.ID, work.Waiter.ID)
}

func TestRenditionJobWorkRejectsNonOriginalWaiterAuthority(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	profile := storetest.CatalogProcessingProfile(t, false)
	request := storetest.RenditionJobTestRequest(versions[0], profile)
	job, waiter := storetest.QueueRendition(t, s, request)
	authority, err := processingstore.NormalizeConsentAuthority(processingstore.ProviderOperationAuthorizationRequest{
		Principal: request.Authorization.Principal, Scope: request.Authorization.Scope,
		ProfileFingerprint:      request.Authorization.ProfileFingerprint,
		DisclosureFingerprint:   request.Authorization.DisclosureFingerprint,
		InputClasses:            []string{string(document.RenditionInputDerivedUpload)},
		RetainedArtifactClasses: request.Authorization.RetainedArtifactClasses,
	})
	require.NoError(t, err)
	storetest.MustExec(t, s.DB, `UPDATE rendition_job_waiters SET input_classes_json=? WHERE waiter_id=?`,
		authority.InputsJSON, waiter.ID)
	claim, now := storetest.ClaimRendition(t, s, job.ID, "worker-a")

	_, err = s.RenditionJobWorkByClaim(t.Context(), claim, now.Add(time.Second))
	require.ErrorIs(t, err, processingstore.ErrRenditionJobStaleAuthority)
}

func checkRenditionJobsRecoverAmbiguousProviderWork(t *testing.T, open func(*testing.T) *store.Store, startupRecovery bool) {
	t.Helper()
	t.Parallel()
	for _, test := range []struct {
		name       string
		checkpoint bool
		provider   string
		restart    bool
	}{
		{name: "missing handle/expired"},
		{name: "missing handle/restart", restart: true},
		{name: "durable handle/expired", checkpoint: true},
		{name: "durable handle/restart", checkpoint: true, restart: true},
		{name: "local PDF/expired", provider: document.PDFTextProviderID},
		{name: "worker/expired", provider: document.WorkerProviderID},
		{name: "Mistral OCR/restart", provider: document.MistralOCRProviderID, restart: true},
		{name: "Docling/restart", provider: document.DoclingProviderID, restart: true},
		{name: "PDF pages/restart", provider: document.PDFPagesProviderID, restart: true},
		{name: "image understanding/restart", provider: document.ImageUnderstandingProviderID, restart: true},
	} {
		if test.restart && !startupRecovery {
			continue
		}
		t.Run(test.name, func(t *testing.T) {
			s := open(t)
			versions := storetest.SeedRenditionCatalogVersions(t, s)
			profile := storetest.CatalogProcessingProfileWith(t, false, func(profile *document.ProcessingProfileV1) {
				if test.provider != "" {
					profile.Rendition.Descriptor.ID = test.provider
					switch test.provider {
					case document.PDFPagesProviderID:
						profile.Rendition.AdapterContract = document.PDFPagesAdapterContract
					case document.ImageUnderstandingProviderID:
						profile.Rendition.AdapterContract = document.ImageUnderstandingAdapterContract
					}
				}
			})
			request := storetest.RenditionJobTestRequest(versions[0], profile)
			if test.provider != "" {
				request.ExecutionIdentity.Authorization.ProviderID = test.provider
			}
			job, waiter := storetest.QueueRendition(t, s, request)
			claim, now := storetest.ClaimRendition(t, s, job.ID, "worker-a")
			storetest.BeginRendition(t, s, claim, waiter.ID, request, now)
			if test.checkpoint {
				require.NoError(t, s.CheckpointRenditionProvider(
					t.Context(), claim, "provider-issued-handle", now.Add(2*time.Second)))
			}

			retryAt := now.Add(2 * time.Minute)
			if test.restart {
				retryAt = now.Add(2 * time.Second)
				require.NoError(t, s.ExpireInterruptedRenditionLeases(t.Context(), retryAt))
			}
			reclaimed, err := s.ClaimRenditionJob(
				t.Context(), job.ID, "worker-b", retryAt, time.Minute, nil)
			if test.checkpoint {
				require.NoError(t, err)
				assert.Equal(t, "provider-issued-handle", reclaimed.ResumeHandle)
				assert.Equal(t, int64(2), reclaimed.Epoch)
				if test.restart {
					return
				}
				require.ErrorIs(t, s.RequeueRenditionJob(t.Context(), claim, retryAt), processingstore.ErrRenditionJobFenced)
				require.NoError(t, s.RequeueRenditionJob(t.Context(), reclaimed, retryAt))
				fresh, err := s.ClaimRenditionJob(t.Context(), job.ID, "worker-c", retryAt, time.Minute, nil)
				require.NoError(t, err)
				require.Empty(t, fresh.ResumeHandle)
				require.Equal(t, 1, fresh.ProviderAttempts)
				work, err := s.RenditionJobWorkByClaim(t.Context(), fresh, retryAt)
				require.NoError(t, err)
				require.Nil(t, work.ExecutionSnapshot)
				return
			}
			if test.provider != "" {
				require.NoError(t, err)
				require.Equal(t, processingstore.RenditionPhaseQueued, reclaimed.Phase)
				require.Empty(t, reclaimed.ResumeHandle)
				work, err := s.RenditionJobWorkByClaim(t.Context(), reclaimed, retryAt)
				require.NoError(t, err)
				require.Nil(t, work.ExecutionSnapshot, "a repeated call needs fresh authorization")
				_, err = s.BeginRenditionProvider(t.Context(), reclaimed, waiter.ID, retryAt, storetest.RenditionJobTestSnapshot(request))
				require.NoError(t, err)
				current, err := s.RenditionJobByID(t.Context(), job.ID)
				require.NoError(t, err)
				require.Equal(t, 2, current.ProviderAttempts)
				return
			}
			require.ErrorIs(t, err, processingstore.ErrRenditionJobOperatorRequired)
			current, readErr := s.RenditionJobByID(t.Context(), job.ID)
			require.NoError(t, readErr)
			assert.Equal(t, processingstore.RenditionJobOperatorRequired, current.State)
			assert.Equal(t, processingstore.RenditionFailureAmbiguous, current.FailureCode)
		})
	}
}

func TestRenditionJobsRestartAfterThirdOCRAttempt(t *testing.T) {
	t.Parallel()
	for _, provider := range []string{document.MistralOCRProviderID, document.DoclingProviderID, document.PDFPagesProviderID, document.ImageUnderstandingProviderID} {
		t.Run(provider, func(t *testing.T) {
			s, versions := storetest.NewRenditionCatalogFixture(t)
			profile := storetest.CatalogProcessingProfileWith(t, false, func(profile *document.ProcessingProfileV1) {
				profile.Rendition.Descriptor.ID = provider
				switch provider {
				case document.PDFPagesProviderID:
					profile.Rendition.AdapterContract = document.PDFPagesAdapterContract
				case document.ImageUnderstandingProviderID:
					profile.Rendition.AdapterContract = document.ImageUnderstandingAdapterContract
				}
			})
			request := storetest.RenditionJobTestRequest(versions[0], profile)
			request.ExecutionIdentity.Authorization.ProviderID = provider
			job, waiter := storetest.QueueRendition(t, s, request)
			claim, now := storetest.ClaimRendition(t, s, job.ID, "worker-a")
			storetest.BeginRendition(t, s, claim, waiter.ID, request, now)
			storetest.MustExec(t, s.DB, `UPDATE rendition_jobs SET provider_attempts=3 WHERE job_id=?`, job.ID)

			restart := now.Add(2 * time.Second)
			require.NoError(t, s.ExpireInterruptedRenditionLeases(t.Context(), restart))
			_, err := s.ClaimRenditionJob(t.Context(), job.ID, "worker-b", restart, time.Minute, nil)
			require.ErrorIs(t, err, processingstore.ErrRenditionJobOperatorRequired)
		})
	}
}

func TestRenditionJobsQuarantineProviderStartedWorkInQueuedPhase(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	profile := storetest.CatalogProcessingProfile(t, false)
	request := storetest.RenditionJobTestRequest(versions[0], profile)
	job, waiter := storetest.QueueRendition(t, s, request)
	claim, now := storetest.ClaimRendition(t, s, job.ID, "worker-a")
	storetest.BeginRendition(t, s, claim, waiter.ID, request, now)
	storetest.MustExec(t, s.DB, `UPDATE rendition_jobs SET phase='queued' WHERE job_id=?`, job.ID)

	_, err := s.ClaimRenditionJob(
		t.Context(), job.ID, "worker-b", now.Add(2*time.Minute), time.Minute, nil)
	require.ErrorIs(t, err, processingstore.ErrRenditionJobOperatorRequired)
	current, err := s.RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, processingstore.RenditionJobOperatorRequired, current.State)
	assert.Equal(t, processingstore.RenditionFailureAmbiguous, current.FailureCode)
}

func TestRenditionJobMetadataRoundTripPreservesAmbiguousFenceAndRequiresFreshConsent(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	profile := storetest.CatalogProcessingProfile(t, false)
	request := storetest.RenditionJobTestRequest(versions[0], profile)
	job, waiter := storetest.QueueRendition(t, s, request)
	claim, now := storetest.ClaimRendition(t, s, job.ID, "worker:metadata-ambiguous")
	storetest.BeginRendition(t, s, claim, waiter.ID, request, now)
	require.NoError(t, s.MarkRenditionJobOperatorRequired(
		t.Context(), claim, now.Add(2*time.Second)))

	first := storetest.ExportMetadata(t, s)
	assert.Equal(t, first, storetest.ExportMetadata(t, s), "job authority export must be deterministic")
	restored := storetest.RestoreMetadata(t, first)
	restoredJob, err := restored.RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, processingstore.RenditionJobOperatorRequired, restoredJob.State)
	assert.Equal(t, processingstore.RenditionFailureAmbiguous, restoredJob.FailureCode)

	_, _, err = restored.EnqueueRenditionJob(t.Context(), request)
	require.ErrorIs(t, err, processingstore.ErrProcessingConsentRequired,
		"restored consent belongs to the old processing incarnation")
	storetest.GrantRenditionJobConsent(t, restored, request)
	_, _, err = restored.EnqueueRenditionJob(t.Context(), request)
	require.ErrorIs(t, err, processingstore.ErrRenditionJobOperatorRequired,
		"fresh consent must not join or restart an ambiguous tombstone")
}

func TestRenditionJobMetadataRestoreRejectsTamperedAuthority(t *testing.T) {
	t.Parallel()
	type advanceFunc func(*testing.T, *store.Store, string, string, processingstore.RenditionJobRequest)
	queued := func(*testing.T, *store.Store, string, string, processingstore.RenditionJobRequest) {}
	started := func(t *testing.T, s *store.Store, jobID, waiterID string, request processingstore.RenditionJobRequest) {
		t.Helper()

		claim, now := storetest.ClaimRendition(t, s, jobID, "worker:tampered-backup")
		storetest.BeginRendition(t, s, claim, waiterID, request, now)
	}
	quarantined := func(t *testing.T, s *store.Store, jobID, waiterID string, request processingstore.RenditionJobRequest) {
		t.Helper()

		claim, now := storetest.ClaimRendition(t, s, jobID, "worker:tampered-backup")
		storetest.BeginRendition(t, s, claim, waiterID, request, now)
		require.NoError(t, s.MarkRenditionJobOperatorRequired(t.Context(), claim, now.Add(2*time.Second)))
	}
	editJob := func(t *testing.T, export []byte, edit func(*processingstore.MetadataRenditionJob)) []byte {
		t.Helper()

		return storetest.EditMetadataRecord(t, export, processingstore.MetadataRenditionJobType, edit)
	}
	editWaiter := func(t *testing.T, export []byte, edit func(*processingstore.MetadataRenditionJobWaiter)) []byte {
		t.Helper()

		return storetest.EditMetadataRecord(t, export, processingstore.MetadataRenditionJobWaiterType, edit)
	}
	invalidFailure := func(code processingstore.RenditionFailureCode) func(*testing.T, []byte) []byte {
		return func(t *testing.T, export []byte) []byte {
			t.Helper()
			return editJob(t, export, func(job *processingstore.MetadataRenditionJob) { job.FailureCode = &code })
		}
	}
	for _, test := range []struct {
		name    string
		advance advanceFunc
		tamper  func(*testing.T, []byte) []byte
		message string
	}{
		{"length below limit", queued, invalidFailure("document_chars_exceeded:20/30"), "rendition job failure code is invalid"},
		{"missing limit", queued, invalidFailure("document_chars_exceeded:20/"), "rendition job failure code is invalid"},
		{"sizes on unrelated failure", queued, invalidFailure("terminal:20/10"), "rendition job failure code is invalid"},
		{
			name: "waiter retains a subset of the captured policy", advance: queued,
			tamper: func(t *testing.T, export []byte) []byte {
				t.Helper()

				return editWaiter(t, export, func(waiter *processingstore.MetadataRenditionJobWaiter) {
					waiter.RetainedClasses = []string{"normalized_evidence"}
					rekeyRenditionWaiter(t, waiter)
				})
			},
			message: "retained artifact classes do not match captured policy",
		},
		{
			name: "waiter and grant consent to non-original input", advance: queued,
			tamper: func(t *testing.T, export []byte) []byte {
				t.Helper()

				derived := []string{string(document.RenditionInputDerivedUpload)}
				export = editWaiter(t, export, func(waiter *processingstore.MetadataRenditionJobWaiter) {
					waiter.InputClasses = derived
					rekeyRenditionWaiter(t, waiter)
				})
				return storetest.EditMetadataRecord(t, export, processingstore.MetadataProcessingConsentGrantType,
					func(grant *processingstore.MetadataProcessingConsentGrant) { grant.InputClasses = derived })
			},
			message: "input classes do not match original source egress",
		},
		{
			name: "state and phase disagree", advance: queued,
			tamper: func(t *testing.T, export []byte) []byte {
				t.Helper()

				return editJob(t, export, func(job *processingstore.MetadataRenditionJob) {
					job.State = processingstore.RenditionJobOperatorRequired
					ambiguous := processingstore.RenditionFailureAmbiguous
					job.FailureCode = &ambiguous
				})
			},
			message: "state and phase are inconsistent",
		},
		{
			name: "started provider in queued phase", advance: started,
			tamper: func(t *testing.T, export []byte) []byte {
				t.Helper()

				return editJob(t, export, func(job *processingstore.MetadataRenditionJob) { job.Phase = processingstore.RenditionPhaseQueued })
			},
			message: "provider boundary is inconsistent",
		},
		{
			name: "captured policy outside the profile", advance: queued,
			tamper: func(t *testing.T, export []byte) []byte {
				t.Helper()

				policy, err := processingstore.NormalizeCapturedArtifactPolicyV1(jsontext.Value(
					`{"roles":[{"max_count":2,"min_count":2,"role":"normalized_evidence"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"},{"max_count":1,"min_count":0,"role":"structured_evidence"}],"version":1}`))
				require.NoError(t, err)
				var jobID string
				export = editJob(t, export, func(job *processingstore.MetadataRenditionJob) {
					job.CapturedArtifactPolicy = policy.Canonical
					job.CapturedArtifactPolicyFingerprint = processingstore.DigestCatalogJSON(policy.Canonical)
					job.ID = processingstore.RenditionSharedBuildID(job.VaultID, job.SourceSHA256,
						job.RenditionRequestFingerprint, job.EvidenceLexicalFingerprint,
						job.CapturedArtifactPolicyFingerprint, job.ExecutionIdentityFingerprint)
					jobID = job.ID
				})
				return editWaiter(t, export, func(waiter *processingstore.MetadataRenditionJobWaiter) {
					waiter.JobID = jobID
					rekeyRenditionWaiter(t, waiter)
					waiter.AttachmentID = processingstore.RenditionScopedID(
						"attachment", waiter.JobID, waiter.ContentVersionID, waiter.ProfileFingerprint)
				})
			},
			message: `role "normalized_evidence" deterministically produces 1 artifacts outside [2,2]`,
		},
		{
			name: "ambiguous job reset to a fresh submission", advance: quarantined,
			tamper: func(t *testing.T, export []byte) []byte {
				t.Helper()

				return editJob(t, export, func(job *processingstore.MetadataRenditionJob) {
					job.State = processingstore.RenditionJobQueued
					job.ClaimOwner = nil
					job.LeaseExpiresAt = nil
					job.ProviderStarted = false
					job.ExecutionSnapshot = nil
					job.SelectedWaiterID = nil
					job.AuthorizationGrantID = nil
					job.AuthorizationIncarnationID = nil
					job.AuthorizationRevocationFence = nil
					job.FailureCode = nil
				})
			},
			message: "provider phase cannot start a fresh submission after restore",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, versions := storetest.NewRenditionCatalogFixture(t)
			request := storetest.RenditionJobTestRequest(versions[0], storetest.CatalogProcessingProfile(t, false))
			job, waiter := storetest.QueueRendition(t, s, request)
			test.advance(t, s, job.ID, waiter.ID, request)

			export := test.tamper(t, storetest.ExportMetadata(t, s))
			err := storetest.New(t).ImportMetadata(t.Context(), bytes.NewReader(export))
			require.ErrorContains(t, err, test.message)
		})
	}
}

// docbank#2496: a backup keeps both sizes of an over-limit failure.
func TestRenditionJobMetadataRoundTripPreservesTextSizes(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	request := storetest.RenditionJobTestRequest(versions[0], storetest.CatalogProcessingProfile(t, false))
	job, waiter := storetest.QueueRendition(t, s, request)
	claim, now := storetest.ClaimRendition(t, s, job.ID, "worker:metadata-sizes")
	storetest.BeginRendition(t, s, claim, waiter.ID, request, now)
	require.NoError(t, s.MarkRenditionJobTooLong(t.Context(), claim, 131_900, 100_000, now.Add(2*time.Second)))
	backup := storetest.ExportMetadata(t, s)
	restored, err := storetest.RestoreMetadata(t, backup).RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, processingstore.RenditionFailureDocumentCharsExceeded, restored.FailureCode)
	assert.Equal(t, 131_900, restored.FailureCharacters)
	assert.Equal(t, 100_000, restored.FailureCharacterLimit)
}

// rekeyRenditionWaiter recomputes a waiter's content-derived ID, so a tampered
// record fails on the rule under test and not on its identity.
func rekeyRenditionWaiter(t *testing.T, waiter *processingstore.MetadataRenditionJobWaiter) {
	t.Helper()
	authority, err := processingstore.NormalizeConsentAuthority(processingstore.ProviderOperationAuthorizationRequest{
		Principal: waiter.Principal, Scope: waiter.Scope,
		ProfileFingerprint: waiter.ProfileFingerprint, DisclosureFingerprint: waiter.DisclosureFingerprint,
		InputClasses: waiter.InputClasses, RetainedArtifactClasses: waiter.RetainedClasses,
	})
	require.NoError(t, err)
	waiter.ID = processingstore.RenditionScopedID(
		"waiter", waiter.JobID, waiter.ContentVersionID, waiter.ProfileFingerprint,
		authority.Principal, authority.Scope, authority.Disclosure,
		authority.InputsJSON, authority.RetainedJSON, waiter.AuthorizationGrantID,
		waiter.AuthorizationIncarnationID, strconv.FormatInt(waiter.AuthorizationRevocationFence, 10))
}

func TestRenditionJobMetadataRoundTripPreservesSealedDurableResumeAuthority(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	profile := storetest.CatalogProcessingProfile(t, false)
	request := storetest.RenditionJobTestRequest(versions[0], profile)
	job, waiter := storetest.QueueRendition(t, s, request)
	claim, now := storetest.ClaimRendition(t, s, job.ID, "worker:metadata-resume")
	snapshot := storetest.RenditionJobTestSnapshot(request)
	_, err := s.BeginRenditionProvider(
		t.Context(), claim, waiter.ID, now.Add(time.Second), snapshot)
	require.NoError(t, err)
	require.NoError(t, s.CheckpointRenditionProvider(
		t.Context(), claim, "restored-provider-handle", now.Add(2*time.Second)))
	require.NoError(t, s.MarkRenditionJobRetry(
		t.Context(), claim, processingstore.RenditionFailureTransient,
		now.Add(3*time.Second), now.Add(4*time.Second)))

	exported := storetest.ExportMetadata(t, s)
	restored := storetest.RestoreMetadata(t, exported)
	_, _, err = restored.EnqueueRenditionJob(t.Context(), request)
	require.ErrorIs(t, err, processingstore.ErrProcessingConsentRequired)
	restoredClaim, err := restored.ClaimRenditionJob(
		t.Context(), job.ID, "worker:restored-without-consent", now.Add(5*time.Second), time.Minute, nil)
	require.NoError(t, err)
	_, err = restored.RenditionJobWorkByClaim(
		t.Context(), restoredClaim, now.Add(5*time.Second))
	require.ErrorIs(t, err, processingstore.ErrProcessingConsentRequired)
	require.NoError(t, restored.MarkRenditionJobFailed(
		t.Context(), restoredClaim, processingstore.RenditionFailureConsent, now.Add(6*time.Second)))

	restoredJob, _ := storetest.QueueRendition(t, restored, request)
	assert.Equal(t, processingstore.RenditionJobQueued, restoredJob.State)
	require.NoError(t, restored.ValidateMetadata(t.Context()))
	// Re-enqueue uses wall time; restore and validation may outlast the earlier
	// simulated timeline. Claim after both the re-enqueue and prior transitions.
	resumeAt := now.Add(7 * time.Second)
	if current := time.Now().UTC(); current.After(resumeAt) {
		resumeAt = current
	}
	restoredClaim, err = restored.ClaimRenditionJob(
		t.Context(), job.ID, "worker:restored-resume", resumeAt, time.Minute, nil)
	require.NoError(t, err)
	assert.Equal(t, "restored-provider-handle", restoredClaim.ResumeHandle)
	work, err := restored.RenditionJobWorkByClaim(
		t.Context(), restoredClaim, resumeAt)
	require.NoError(t, err)
	require.NotNil(t, work.ExecutionSnapshot)
	assert.Equal(t, snapshot.Authorization, work.ExecutionSnapshot.Authorization)
	_, err = restored.BeginRenditionProvider(
		t.Context(), restoredClaim, work.Waiter.ID, resumeAt.Add(time.Second))
	require.NoError(t, err,
		"fresh consent may authorize only the known durable handle; no new snapshot is accepted")
}

func checkRenditionJobNoHandleRetryKeepsAdmissionAuthority(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	profile := storetest.CatalogProcessingProfile(t, false)
	request := storetest.RenditionJobTestRequest(versions[0], profile)
	job, waiter := storetest.QueueRendition(t, s, request)
	claim, now := storetest.ClaimRendition(t, s, job.ID, "worker:no-handle-retry")
	storetest.BeginRendition(t, s, claim, waiter.ID, request, now)
	require.NoError(t, s.MarkRenditionJobRetry(
		t.Context(), claim, processingstore.RenditionFailureTransient,
		now.Add(2*time.Second), now.Add(3*time.Second)))

	current, err := s.RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, processingstore.RenditionJobRetryWait, current.State)
	assert.Equal(t, processingstore.RenditionPhaseQueued, current.Phase)
	var selected, grant, incarnation, snapshot sql.NullString
	var fence sql.NullInt64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT selected_waiter_id,authorization_grant_id,
		authorization_incarnation_id,authorization_revocation_fence,execution_snapshot_json
		FROM rendition_jobs WHERE job_id=$1`, job.ID).Scan(
		&selected, &grant, &incarnation, &fence, &snapshot))
	assert.False(t, selected.Valid)
	assert.False(t, grant.Valid)
	assert.False(t, incarnation.Valid)
	assert.False(t, fence.Valid)
	assert.False(t, snapshot.Valid)

	storetest.RevokeConsentFor(t, s, request.Authorization)
	storetest.GrantRenditionJobConsent(t, s, request)
	freshClaim, err := s.ClaimRenditionJob(
		t.Context(), job.ID, "worker:fresh-authority", now.Add(3*time.Second), time.Minute, nil)
	require.NoError(t, err)
	work, err := s.RenditionJobWorkByClaim(
		t.Context(), freshClaim, now.Add(3*time.Second))
	require.ErrorIs(t, err, processingstore.ErrProcessingConsentRequired)
	require.Empty(t, work.Waiter.ID)
}

func checkRenditionJobsHoldScans(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	profile := storetest.CatalogProcessingProfile(t, false)
	servers := processingstore.RenditionServers{storetest.FakeHash("a3"): processingstore.ScanReader}
	for _, scenario := range []string{"finished", "expired", "shared reader"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			s := open(t)
			version := storetest.SeedRenditionCatalogVersions(t, s)[0]
			scan := func(seed string) processingstore.RenditionJobRequest {
				req := storetest.RenditionJobTestRequest(version, profile)
				req.ExecutionIdentity.Authorization.PolicyFingerprint = storetest.TestSHA256([]byte(seed))
				return req
			}
			first, waiter := storetest.QueueRendition(t, s, scan("first"))
			second, _ := storetest.MustEnqueueRendition(t, s, scan("second"))
			now := time.Now().UTC().Add(time.Second)
			claim, err := s.ClaimRenditionJob(t.Context(), first.ID, "worker:one", now, time.Minute, servers)
			require.NoError(t, err)
			storetest.BeginRendition(t, s, claim, waiter.ID, scan("first"), now)
			next := func(at time.Time, readers processingstore.RenditionServers) error {
				_, err := s.ClaimRenditionJob(t.Context(), second.ID, "worker:two", at, time.Minute, readers)
				return err
			}
			if scenario == "shared reader" {
				shared := processingstore.RenditionServers{storetest.FakeHash("a3"): processingstore.ConfiguredServer}
				require.NoError(t, next(now.Add(2*time.Second), shared))
				return
			}
			require.ErrorIs(t, next(now.Add(2*time.Second), servers), processingstore.ErrRenditionJobLeaseHeld)
			if scenario == "expired" {
				require.NoError(t, next(now.Add(time.Minute), servers))
				return
			}
			s.RenditionClaimScanLimit = 2
			storetest.MustEnqueueRendition(t, s, scan("third"))
			photoProfile := storetest.CatalogProcessingProfileWith(t, false, func(p *document.ProcessingProfileV1) {
				p.Rendition.Descriptor.Fingerprint = storetest.FakeHash("a6")
			})
			photo := storetest.RenditionJobTestRequest(version, photoProfile)
			photo.ExecutionIdentity.Authorization.DescriptorFingerprint = storetest.FakeHash("a6")
			photo.ExecutionIdentity.Authorization.MediaFamily, photo.ExecutionIdentity.Authorization.MediaType = "image", "image/jpeg"
			photo.ExecutionIdentity.Upload.MediaFamily, photo.ExecutionIdentity.Upload.MediaType = "image", "image/jpeg"
			job, _ := storetest.QueueRendition(t, s, photo)
			got, found, err := s.ClaimNextRenditionJob(t.Context(), "worker:photo", now.Add(3*time.Second), time.Minute, servers)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, job.ID, got.JobID)
			require.NoError(t, s.MarkRenditionJobFailed(t.Context(), claim, processingstore.RenditionFailureTerminal, now.Add(4*time.Second)))
			require.NoError(t, next(now.Add(5*time.Second), servers))
		})
	}
	t.Run("concurrent claims", func(t *testing.T) {
		t.Parallel()
		s := open(t)
		version := storetest.SeedRenditionCatalogVersions(t, s)[0]
		req := storetest.RenditionJobTestRequest(version, profile)
		first, _ := storetest.QueueRendition(t, s, req)
		req.ExecutionIdentity.Authorization.PolicyFingerprint = storetest.TestSHA256([]byte("second"))
		second, _ := storetest.MustEnqueueRendition(t, s, req)
		now := time.Now().UTC().Add(time.Second)
		results := make(chan error, 2)
		start := make(chan struct{})
		for i, id := range []string{first.ID, second.ID} {
			go func() {
				<-start
				_, err := s.ClaimRenditionJob(t.Context(), id, "worker:"+strconv.Itoa(i), now, time.Minute, servers)
				results <- err
			}()
		}
		close(start)
		a, b := <-results, <-results
		if a != nil {
			a, b = b, a
		}
		require.NoError(t, a)
		require.ErrorIs(t, b, processingstore.ErrRenditionJobLeaseHeld)
	})
}

// checkRenditionJobsHoldDoclingRecordings covers sending Docling one recording
// at a time.
func checkRenditionJobsHoldDoclingRecordings(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	const lease = time.Minute
	type holder struct {
		s        *store.Store
		claim    processingstore.RenditionJobClaim
		waiterID string
		request  processingstore.RenditionJobRequest
		profile  processingstore.ProcessingProfileRecord
		now      time.Time
	}
	doclingProfile := storetest.CatalogProcessingProfileWith(t, false, func(profile *document.ProcessingProfileV1) {
		profile.Rendition.Descriptor.ID = document.DoclingProviderID
	})
	// Each seed is its own build of the same synthetic source.
	servers := processingstore.RenditionServers{storetest.FakeHash("a3"): processingstore.ConfiguredServer}
	doclingRequest := func(versionID, family, mediaType, seed string) processingstore.RenditionJobRequest {
		request := storetest.RenditionJobTestRequest(versionID, doclingProfile)
		identity := &request.ExecutionIdentity
		identity.Upload.MediaFamily, identity.Upload.MediaType = family, mediaType
		identity.Authorization.MediaFamily, identity.Authorization.MediaType = family, mediaType
		identity.Authorization.ProviderID = document.DoclingProviderID
		identity.Authorization.PolicyFingerprint = storetest.TestSHA256([]byte(seed))
		return request
	}
	upload := func(t *testing.T, h holder) {
		t.Helper()
		storetest.BeginRendition(t, h.s, h.claim, h.waiterID, h.request, h.now)
	}
	accept := func(t *testing.T, h holder) {
		t.Helper()
		upload(t, h)
		require.NoError(t, h.s.CheckpointRenditionProvider(t.Context(), h.claim, "task-1", h.now.Add(2*time.Second)))
	}
	park := func(code processingstore.RenditionFailureCode) func(*testing.T, holder) {
		return func(t *testing.T, h holder) {
			t.Helper()
			accept(t, h)
			require.NoError(t, h.s.MarkRenditionJobRetry(t.Context(), h.claim, code,
				h.now.Add(3*time.Second), h.now.Add(time.Hour)))
		}
	}
	for _, test := range []struct {
		name  string
		reach func(*testing.T, holder)
		after time.Duration // when the second recording is claimed
		want  error
	}{
		{"claimed for upload", func(*testing.T, holder) {}, 5 * time.Second, processingstore.ErrRenditionJobLeaseHeld},
		{"uploading", upload, 5 * time.Second, processingstore.ErrRenditionJobLeaseHeld},
		{"parked", park(processingstore.RenditionFailureTransient), 5 * time.Second, processingstore.ErrRenditionJobLeaseHeld},
		{"overdue", park(processingstore.RenditionFailureAmbiguous), 5 * time.Second, processingstore.ErrRenditionJobTranscriptionOverdue},
		{"polling past its lease", accept, 2 * lease, processingstore.ErrRenditionJobLeaseHeld},
		{"upload lease expired", upload, 2 * lease, nil},
		{"transcribed", func(t *testing.T, h holder) {
			t.Helper()
			accept(t, h)
			storetest.StageRenditionBuild(t, h.s, h.claim, h.profile, h.now)
		}, 5 * time.Second, nil},
		{"failed", func(t *testing.T, h holder) {
			t.Helper()
			accept(t, h)
			require.NoError(t, h.s.MarkRenditionJobFailed(t.Context(), h.claim, processingstore.RenditionFailureTerminal, h.now.Add(3*time.Second)))
		}, 5 * time.Second, nil},
		{"needs an operator", func(t *testing.T, h holder) {
			t.Helper()
			upload(t, h)
			require.NoError(t, h.s.MarkRenditionJobOperatorRequired(t.Context(), h.claim, h.now.Add(3*time.Second)))
		}, 5 * time.Second, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			s := open(t)
			versionID := storetest.SeedRenditionCatalogVersions(t, s)[0]
			h := holder{s: s, profile: doclingProfile,
				request: doclingRequest(versionID, "audio", "audio/wav", "holder")}
			job, waiter := storetest.QueueRendition(t, s, h.request)
			h.waiterID = waiter.ID
			h.claim, h.now = storetest.ClaimRendition(t, s, job.ID, "worker:holder")
			test.reach(t, h)
			second, _ := storetest.MustEnqueueRendition(t, s, doclingRequest(versionID, "audio", "audio/wav", "second"))

			_, err := s.ClaimRenditionJob(t.Context(), second.ID, "worker:second", h.now.Add(test.after), lease, servers)

			if test.want == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, processingstore.ErrRenditionJobLeaseHeld)
				assert.Equal(t, errors.Is(test.want, processingstore.ErrRenditionJobTranscriptionOverdue),
					errors.Is(err, processingstore.ErrRenditionJobTranscriptionOverdue))
			}
		})
	}
	t.Run("waiting recordings hide nothing", func(t *testing.T) {
		t.Parallel()
		s := open(t)
		versionID := storetest.SeedRenditionCatalogVersions(t, s)[0]
		holderRequest := doclingRequest(versionID, "audio", "audio/wav", "holder")
		parked, waiter := storetest.QueueRendition(t, s, holderRequest)
		claim, now := storetest.ClaimRendition(t, s, parked.ID, "worker:holder")
		storetest.BeginRendition(t, s, claim, waiter.ID, holderRequest, now)
		require.NoError(t, s.CheckpointRenditionProvider(t.Context(), claim, "task-1", now.Add(2*time.Second)))
		// As many as one claim reads, all ready before the rest.
		s.RenditionClaimScanLimit = 2
		for i := range s.RenditionClaimScanLimit {
			storetest.MustEnqueueRendition(t, s, doclingRequest(versionID, "audio", "audio/wav", strconv.Itoa(i)))
		}
		pdf, _ := storetest.MustEnqueueRendition(t, s, doclingRequest(versionID, "pdf", "application/pdf", "pdf"))
		require.NoError(t, s.MarkRenditionJobRetry(t.Context(), claim, processingstore.RenditionFailureAmbiguous,
			now.Add(3*time.Second), now.Add(time.Minute)))

		var claimed []string
		for range 4 {
			next, found, err := s.ClaimNextRenditionJob(t.Context(), "worker:next", now.Add(2*time.Minute), time.Minute, servers)
			require.NoError(t, err)
			if found {
				claimed = append(claimed, next.JobID)
			}
		}

		assert.ElementsMatch(t, []string{pdf.ID, parked.ID}, claimed)
	})
}

func TestRenditionJobMetadataRoundTripPreservesActiveStagedBuildRoot(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	profile := storetest.CatalogProcessingProfile(t, false)
	request := storetest.RenditionJobTestRequest(versions[0], profile)
	job, waiter := storetest.QueueRendition(t, s, request)
	claim, now := storetest.ClaimRendition(t, s, job.ID, "worker:metadata-staged-root")
	storetest.BeginRendition(t, s, claim, waiter.ID, request, now)
	storetest.StageRenditionBuild(t, s, claim, profile, now)

	exported := storetest.ExportMetadata(t, s)
	restored := storetest.RestoreMetadata(t, exported)
	restoredJob, err := restored.RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, processingstore.RenditionJobRunning, restoredJob.State)
	assert.Equal(t, processingstore.RenditionPhaseBuildStaged, restoredJob.Phase)
	plan, err := restored.DerivativeGCPlan(t.Context())
	require.NoError(t, err)
	for _, candidate := range plan.Builds {
		assert.NotEqual(t, job.ID, candidate.BuildID,
			"restored epoch-fenced job roots keep staged immutable work live")
	}

	restoredClaim, err := restored.ClaimRenditionJob(
		t.Context(), job.ID, "worker:restored-staged-no-consent", now.Add(2*time.Minute), time.Minute, nil)
	require.NoError(t, err)
	_, err = restored.RenditionJobWorkByClaim(
		t.Context(), restoredClaim, now.Add(2*time.Minute))
	require.ErrorIs(t, err, processingstore.ErrProcessingConsentRequired,
		"restored staged work must reacquire consent before local publication")
	require.NoError(t, restored.MarkRenditionJobFailed(
		t.Context(), restoredClaim, processingstore.RenditionFailureConsent, now.Add(2*time.Minute+time.Second)))
	restoredJob, _ = storetest.QueueRendition(t, restored, request)
	assert.Equal(t, processingstore.RenditionJobQueued, restoredJob.State)
	assert.Equal(t, processingstore.RenditionPhaseBuildStaged, restoredJob.Phase)
	rescuedClaim, err := restored.ClaimRenditionJob(
		t.Context(), job.ID, "worker:restored-staged-consented",
		now.Add(2*time.Minute+2*time.Second), time.Minute, nil)
	require.NoError(t, err)
	_, err = restored.RenditionJobWorkByClaim(
		t.Context(), rescuedClaim, now.Add(2*time.Minute+2*time.Second))
	require.NoError(t, err)
	_, err = restored.StageRenditionJobGeneration(
		t.Context(), rescuedClaim, storetest.TestSHA256([]byte("restored-staged-generation")),
		now.Add(2*time.Minute+3*time.Second))
	require.NoError(t, err)
	publication, err := restored.PublishRenditionJob(
		t.Context(), rescuedClaim, now.Add(2*time.Minute+4*time.Second))
	require.NoError(t, err)
	assert.Equal(t, 1, publication.PublishedWaiterCount)
}

func TestRenditionJobMetadataRestoreRejectsMissingOrMisdirectedJobRoots(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	profile := storetest.CatalogProcessingProfile(t, false)
	request := storetest.RenditionJobTestRequest(versions[0], profile)
	job, waiter := storetest.QueueRendition(t, s, request)
	claim, now := storetest.ClaimRendition(t, s, job.ID, "worker:metadata-root-validation")
	storetest.BeginRendition(t, s, claim, waiter.ID, request, now)
	storetest.StageRenditionBuild(t, s, claim, profile, now)
	jobGenerationID := storetest.TestSHA256([]byte("metadata-job-generation"))
	_, err := s.StageRenditionJobGeneration(
		t.Context(), claim, jobGenerationID, now.Add(3*time.Second))
	require.NoError(t, err)
	otherGenerationID := storetest.TestSHA256([]byte("metadata-other-generation"))
	_, err = s.StageLexicalGeneration(t.Context(), otherGenerationID)
	require.NoError(t, err)
	require.NoError(t, s.PutCurrentRenditionRoot(t.Context(), processingstore.CurrentRenditionRoot{
		ID: "retained-other-generation", Kind: processingstore.RenditionRootRetention,
		TargetKind: processingstore.RenditionRootLexicalGeneration, TargetID: otherGenerationID,
		FencingToken: 1, RecordedAt: now.Add(4 * time.Second).Format(corestore.TimestampLayout),
	}))

	exported := storetest.ExportMetadata(t, s)
	tests := []struct {
		name      string
		rootID    string
		replace   string
		wantError string
	}{
		{
			name: "missing build root", rootID: processingstore.RenditionJobRootID("build", job.ID),
			wantError: "staged build root is missing",
		},
		{
			name: "missing generation root", rootID: processingstore.RenditionJobRootID("generation", job.ID),
			wantError: "staged generation root is missing",
		},
		{
			name:   "generation root targets another generation",
			rootID: processingstore.RenditionJobRootID("generation", job.ID), replace: otherGenerationID,
			wantError: "does not match the job lexical generation",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var malformed bytes.Buffer
			for line := range bytes.SplitSeq(bytes.TrimSpace(exported), []byte{'\n'}) {
				var root processingstore.MetadataCurrentRenditionRoot
				if err := json.Unmarshal(line, &root); err == nil &&
					root.Type == processingstore.MetadataCurrentRenditionRootType && root.ID == test.rootID {
					if test.replace == "" {
						continue
					}
					root.TargetID = test.replace
					line, err = json.Marshal(root, json.Deterministic(true))
					require.NoError(t, err)
				}
				malformed.Write(line)
				malformed.WriteByte('\n')
			}
			restored := storetest.New(t)
			err := restored.ImportMetadata(
				t.Context(), bytes.NewReader(malformed.Bytes()))
			require.ErrorContains(t, err, test.wantError)
		})
	}
}

func checkReopenableStagedFailureRetainsBuildAcrossDerivativeSweep(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	ctx := t.Context()
	profile := storetest.CatalogProcessingProfile(t, false)
	request := storetest.RenditionJobTestRequest(versions[0], profile)
	job, waiter := storetest.QueueRendition(t, s, request)
	claim, now := storetest.ClaimRendition(t, s, job.ID, "worker:reopenable-staged")
	storetest.BeginRendition(t, s, claim, waiter.ID, request, now)
	storetest.StageRenditionBuild(t, s, claim, profile, now)
	require.NoError(t, s.MarkRenditionJobFailed(
		ctx, claim, processingstore.RenditionFailureConsent, now.Add(3*time.Second)))

	report, err := s.PurgeDerivatives(ctx, processingstore.PurgeRequest{})
	require.NoError(t, err)
	assert.Zero(t, report.RemovedBuilds)
	_, err = processingstore.LoadRenditionBuild(ctx, s.DB, job.ID)
	require.NoError(t, err)
	storetest.CheckRetentionMetadata(t, s)

	reopened, _ := storetest.MustEnqueueRendition(t, s, request)
	assert.Equal(t, processingstore.RenditionJobQueued, reopened.State)
	assert.Equal(t, processingstore.RenditionPhaseBuildStaged, reopened.Phase)
}

func TestRenditionJobStagedBuildRootSurvivesLeaseExpiryUntilTerminalState(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := storetest.New(t)
		versions := storetest.SeedRenditionCatalogVersions(t, s)
		profile := storetest.CatalogProcessingProfile(t, false)
		request := storetest.RenditionJobTestRequest(versions[0], profile)
		job, waiter := storetest.QueueRendition(t, s, request)
		started := time.Now().UTC()
		claim, err := s.ClaimRenditionJob(
			t.Context(), job.ID, "worker:crash-before-reclaim", started, time.Second, nil)
		require.NoError(t, err)
		_, err = s.BeginRenditionProvider(t.Context(), claim, waiter.ID,
			started.Add(100*time.Millisecond), storetest.RenditionJobTestSnapshot(request))
		require.NoError(t, err)
		build := storetest.CatalogRenditionBuild(s, profile)
		build.ID = job.ID
		require.NoError(t, s.StageRenditionJobBuild(
			t.Context(), claim, build, started.Add(200*time.Millisecond)))
		time.Sleep(1100 * time.Millisecond)

		plan, err := s.DerivativeGCPlan(t.Context())
		require.NoError(t, err)
		assert.Empty(t, plan.Builds, "durable staged work must survive an expired worker lease")
		require.NoError(t, s.MarkRenditionJobFailed(
			t.Context(), claim, processingstore.RenditionFailureTerminal, started.Add(300*time.Millisecond)))
		plan, err = s.DerivativeGCPlan(t.Context())
		require.NoError(t, err)
		require.Len(t, plan.Builds, 1)
		assert.Equal(t, job.ID, plan.Builds[0].BuildID)
	})
}

func checkRenditionJobStagingIsIdempotentWithinOneClaim(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	profile := storetest.CatalogProcessingProfile(t, false)
	request := storetest.RenditionJobTestRequest(versions[0], profile)
	job, waiter := storetest.QueueRendition(t, s, request)
	claim, now := storetest.ClaimRendition(t, s, job.ID, "worker:idempotent-stage")
	storetest.BeginRendition(t, s, claim, waiter.ID, request, now)
	build := storetest.StageRenditionBuild(t, s, claim, profile, now)
	require.NoError(t, s.StageRenditionJobBuild(
		t.Context(), claim, build, now.Add(3*time.Second)))
	generationID := storetest.TestSHA256([]byte("idempotent-job-generation"))
	_, err := s.StageRenditionJobGeneration(
		t.Context(), claim, generationID, now.Add(4*time.Second))
	require.NoError(t, err)
	_, err = s.StageRenditionJobGeneration(
		t.Context(), claim, generationID, now.Add(5*time.Second))
	require.NoError(t, err)
}

func TestRenditionJobProviderFenceRechecksConsentAndSource(t *testing.T) {
	t.Parallel()
	t.Run("consent revocation", func(t *testing.T) {
		s, versions := storetest.NewRenditionCatalogFixture(t)
		profile := storetest.CatalogProcessingProfile(t, false)
		request := storetest.RenditionJobTestRequest(versions[0], profile)
		job, waiter := storetest.QueueRendition(t, s, request)
		claim, now := storetest.ClaimRendition(t, s, job.ID, "worker-a")

		storetest.RevokeConsentFor(t, s, request.Authorization)
		_, err := s.BeginRenditionProvider(t.Context(), claim, waiter.ID,
			now.Add(time.Second), storetest.RenditionJobTestSnapshot(request))
		require.ErrorIs(t, err, processingstore.ErrProcessingConsentRevoked)
	})

	t.Run("source drift", func(t *testing.T) {
		s, versions := storetest.NewRenditionCatalogFixture(t)
		profile := storetest.CatalogProcessingProfile(t, false)
		request := storetest.RenditionJobTestRequest(versions[0], profile)
		job, waiter := storetest.QueueRendition(t, s, request)
		claim, now := storetest.ClaimRendition(t, s, job.ID, "worker-a")
		driftedHash := storetest.TestSHA256([]byte("synthetic drifted authority"))
		require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
			if err := s.EnsureBlobTx(t.Context(), tx, driftedHash, 20); err != nil {
				return err
			}
			_, err := tx.ExecContext(t.Context(),
				`UPDATE content_versions SET blob_hash=? WHERE version_id=?`, driftedHash, versions[0])
			return err
		}))
		_, err := s.BeginRenditionProvider(t.Context(), claim, waiter.ID,
			now.Add(time.Second), storetest.RenditionJobTestSnapshot(request))
		require.ErrorContains(t, err, "source or profile authority drifted")
	})
}

func stageRenditionGeneration(
	t *testing.T, s *store.Store, claim processingstore.RenditionJobClaim, generation string, claimedAt time.Time,
) {
	t.Helper()
	_, err := s.StageRenditionJobGeneration(
		t.Context(), claim, storetest.TestSHA256([]byte(generation)), claimedAt.Add(3*time.Second))
	require.NoError(t, err)
}

func checkPublishRenditionJobAtomicallyActivatesAuthorizedWaiters(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	baseProfile := storetest.CatalogProcessingProfile(t, false)
	embeddingProfile := storetest.CatalogProcessingProfile(t, true)
	firstRequest := storetest.RenditionJobTestRequest(versions[0], baseProfile)
	secondRequest := storetest.RenditionJobTestRequest(versions[1], embeddingProfile)
	secondRequest.Authorization.Principal = "operator:second"
	storetest.GrantRenditionJobConsent(t, s, firstRequest)
	storetest.GrantRenditionJobConsent(t, s, secondRequest)
	job, firstWaiter := storetest.MustEnqueueRendition(t, s, firstRequest)
	_, secondWaiter := storetest.MustEnqueueRendition(t, s, secondRequest)
	claim, now := storetest.ClaimRendition(t, s, job.ID, "worker-a")
	storetest.BeginRendition(t, s, claim, firstWaiter.ID, firstRequest, now)

	storetest.StageRenditionBuild(t, s, claim, baseProfile, now)
	generationID := storetest.TestSHA256([]byte("rendition-job-generation"))
	_, err := s.StageRenditionJobGeneration(
		t.Context(), claim, generationID, now.Add(3*time.Second))
	require.NoError(t, err)

	publication, err := s.PublishRenditionJob(t.Context(), claim, now.Add(4*time.Second))
	require.NoError(t, err)
	assert.Equal(t, 2, publication.PublishedWaiterCount)
	assert.Zero(t, publication.RejectedWaiterCount)
	activeGeneration, err := s.ActiveLexicalGeneration(t.Context())
	require.NoError(t, err)
	assert.Equal(t, activeGeneration.ID, publication.LexicalGenerationID)
	first, err := s.ActiveRendition(t.Context(), versions[0], baseProfile.Fingerprint)
	require.NoError(t, err)
	second, err := s.ActiveRendition(t.Context(), versions[1], embeddingProfile.Fingerprint)
	require.NoError(t, err)
	assert.Equal(t, job.ID, first.Build.ID)
	assert.Equal(t, job.ID, second.Build.ID)
	assert.NotEqual(t, first.Attachment.ID, second.Attachment.ID)
	assert.Equal(t, firstWaiter.AttachmentID, first.Attachment.ID)
	assert.Equal(t, secondWaiter.AttachmentID, second.Attachment.ID)
	var selected, grant, incarnation sql.NullString
	var revocationFence sql.NullInt64
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT selected_waiter_id,authorization_grant_id,
		authorization_incarnation_id,authorization_revocation_fence
		FROM rendition_jobs WHERE job_id=$1`, job.ID).Scan(
		&selected, &grant, &incarnation, &revocationFence))
	assert.False(t, selected.Valid)
	assert.False(t, grant.Valid)
	assert.False(t, incarnation.Valid)
	assert.False(t, revocationFence.Valid)
}

func checkPublishRenditionJobFencesLeaseTheft(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	profile := storetest.CatalogProcessingProfile(t, false)
	request := storetest.RenditionJobTestRequest(versions[0], profile)
	job, waiter := storetest.QueueRendition(t, s, request)
	now := time.Now().UTC().Add(time.Second)
	staleClaim, err := s.ClaimRenditionJob(t.Context(), job.ID, "worker-a", now, 5*time.Second, nil)
	require.NoError(t, err)
	storetest.BeginRendition(t, s, staleClaim, waiter.ID, request, now)
	storetest.StageRenditionBuild(t, s, staleClaim, profile, now)
	stageRenditionGeneration(t, s, staleClaim, "lease-theft-generation", now)

	winningClaim, err := s.ClaimRenditionJob(
		t.Context(), job.ID, "worker-b", now.Add(6*time.Second), time.Minute, nil)
	require.NoError(t, err)
	_, err = s.PublishRenditionJob(t.Context(), staleClaim, now.Add(7*time.Second))
	require.ErrorIs(t, err, processingstore.ErrRenditionJobFenced)
	_, err = s.ActiveRendition(t.Context(), versions[0], profile.Fingerprint)
	require.ErrorIs(t, err, corestore.ErrNotFound)

	_, err = s.PublishRenditionJob(t.Context(), winningClaim, now.Add(7*time.Second))
	require.NoError(t, err)
	_, err = s.ActiveRendition(t.Context(), versions[0], profile.Fingerprint)
	require.NoError(t, err)
}

func checkRenditionJobPublishesCurrentLexicalGenerationWithoutRepeatingEgress(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	profile := storetest.CatalogProcessingProfile(t, false)
	firstRequest := storetest.RenditionJobTestRequest(versions[0], profile)
	secondRequest := storetest.RenditionJobTestRequest(versions[1], profile)
	secondRequest.Authorization.Principal = "operator:concurrent-publication"
	secondPolicy := []byte(`{"roles":[{"max_count":2,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"},{"max_count":1,"min_count":0,"role":"structured_evidence"}],"version":1}`)
	secondRequest.CapturedArtifactPolicy = secondPolicy
	storetest.GrantRenditionJobConsent(t, s, firstRequest)
	storetest.GrantRenditionJobConsent(t, s, secondRequest)
	firstJob, firstWaiter := storetest.MustEnqueueRendition(t, s, firstRequest)
	secondJob, secondWaiter := storetest.MustEnqueueRendition(t, s, secondRequest)
	require.NotEqual(t, firstJob.ID, secondJob.ID)
	firstClaim, now := storetest.ClaimRendition(t, s, firstJob.ID, "worker:first-generation")
	secondClaim, err := s.ClaimRenditionJob(
		t.Context(), secondJob.ID, "worker:second-generation", now, time.Minute, nil)
	require.NoError(t, err)
	_, err = s.BeginRenditionProvider(
		t.Context(), firstClaim, firstWaiter.ID, now.Add(time.Second),
		storetest.RenditionJobTestSnapshot(firstRequest))
	require.NoError(t, err)
	_, err = s.BeginRenditionProvider(
		t.Context(), secondClaim, secondWaiter.ID, now.Add(time.Second),
		storetest.RenditionJobTestSnapshot(secondRequest))
	require.NoError(t, err)
	firstBuild := storetest.StageRenditionBuild(t, s, firstClaim, profile, now)
	firstGenerationID := storetest.TestSHA256([]byte("concurrent-first-generation"))
	_, err = s.StageRenditionJobGeneration(
		t.Context(), firstClaim, firstGenerationID, now.Add(3*time.Second))
	require.NoError(t, err)

	secondBuild := storetest.CloneCatalogBuild(firstBuild)
	secondBuild.ID = secondJob.ID
	secondBuild.CapturedArtifactPolicy = secondPolicy
	secondBuild.CapturedArtifactPolicyFingerprint = storetest.TestSHA256(secondPolicy)
	require.NoError(t, s.StageRenditionJobBuild(
		t.Context(), secondClaim, secondBuild, now.Add(2*time.Second)))
	secondGenerationID := storetest.TestSHA256([]byte("concurrent-second-generation"))
	_, err = s.StageRenditionJobGeneration(
		t.Context(), secondClaim, secondGenerationID, now.Add(3*time.Second))
	require.NoError(t, err)
	_, err = s.PublishRenditionJob(t.Context(), secondClaim, now.Add(4*time.Second))
	require.NoError(t, err)

	publication, err := s.PublishRenditionJob(t.Context(), firstClaim, now.Add(5*time.Second))
	require.NoError(t, err)
	active, err := s.ActiveRendition(t.Context(), versions[0], profile.Fingerprint)
	require.NoError(t, err)
	assert.Equal(t, firstJob.ID, active.Build.ID)
	other, err := s.ActiveRendition(t.Context(), versions[1], profile.Fingerprint)
	require.NoError(t, err)
	assert.Equal(t, secondJob.ID, other.Build.ID, "publication preserves the competing head")
	generation, err := s.ActiveLexicalGeneration(t.Context())
	require.NoError(t, err)
	assert.Equal(t, generation.ID, publication.LexicalGenerationID)
	assert.Equal(t, 2, generation.BuildCount, "the serving generation includes both builds")
	completed, err := s.RenditionJobByID(t.Context(), firstJob.ID)
	require.NoError(t, err)
	assert.Equal(t, processingstore.RenditionJobCompleted, completed.State)
	assert.Equal(t, 1, completed.ProviderAttempts)
}

// A completed job remembers the generation it published, but that record
// must not keep the generation alive once the head moves on. Otherwise every
// publication leaves one more generation behind and the next head flip
// rechecks all of them.
func checkRenditionJobPublicationCollectsSupersededGenerations(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	profile := storetest.CatalogProcessingProfile(t, false)
	now := time.Now().UTC().Add(time.Second)
	const publications = 4
	for index := range publications {
		request := storetest.RenditionJobTestRequest(versions[index%len(versions)], profile)
		request.Authorization.Principal = "operator:publication-" + strconv.Itoa(index)
		// A distinct captured policy gives each publication its own job and build.
		policy := []byte(`{"roles":[{"max_count":` + strconv.Itoa(index+1) +
			`,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"},{"max_count":1,"min_count":0,"role":"structured_evidence"}],"version":1}`)
		request.CapturedArtifactPolicy = policy
		job, waiter := storetest.QueueRendition(t, s, request)
		at := now.Add(time.Duration(index) * time.Minute)
		claim, err := s.ClaimRenditionJob(t.Context(), job.ID, "worker:collect", at, time.Minute, nil)
		require.NoError(t, err)
		_, err = s.BeginRenditionProvider(t.Context(), claim, waiter.ID,
			at.Add(time.Second), storetest.RenditionJobTestSnapshot(request))
		require.NoError(t, err)
		build := storetest.CatalogRenditionBuild(s, profile)
		build.ID = job.ID
		build.CapturedArtifactPolicy = policy
		build.CapturedArtifactPolicyFingerprint = storetest.TestSHA256(policy)
		require.NoError(t, s.StageRenditionJobBuild(t.Context(), claim, build, at.Add(2*time.Second)))
		_, err = s.PublishRenditionJob(t.Context(), claim, at.Add(3*time.Second))
		require.NoError(t, err)
	}

	head, err := s.ActiveLexicalGeneration(t.Context())
	require.NoError(t, err)
	assert.Equal(t, publications, head.BuildCount)
	var generations, superseded, streamBuilds, jobReferences int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM rendition_lexical_generations),
		(SELECT COUNT(*) FROM rendition_lexical_superseded),
		(SELECT COUNT(*) FROM rendition_lexical_stream_builds),
		(SELECT COUNT(*) FROM rendition_jobs
		 WHERE lexical_generation_id IS NOT NULL AND lexical_generation_id<>$1)`, head.ID,
	).Scan(&generations, &superseded, &streamBuilds, &jobReferences))
	assert.Equal(t, []int{1, 0, publications, 0},
		[]int{generations, superseded, streamBuilds, jobReferences},
		"only the head survives, membership stays one row per build, and completed jobs name no collected generation")

	exported := storetest.ExportMetadata(t, s)
	restored := storetest.New(t)
	require.NoError(t, restored.ImportMetadata(t.Context(), bytes.NewReader(exported)),
		"collected generations leave no dangling job reference behind")
}

func checkPublishRenditionJobRejectsRevokedEgressAndPreservesPreviousHead(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	profile := storetest.CatalogProcessingProfile(t, false)
	oldBuild := storetest.CatalogRenditionBuild(s, profile)
	oldAttachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: oldBuild.ID, Profile: profile, AttachedAt: corestore.NowRFC3339(),
	}
	require.NoError(t, s.StageRenditionBuild(t.Context(), oldBuild))
	oldGeneration, err := s.StageLexicalGeneration(t.Context(), storetest.TestSHA256([]byte("old-generation")))
	require.NoError(t, err)
	require.NoError(t, s.PublishRenditionAndLexicalHeads(t.Context(), oldAttachment,
		corestore.RenditionHeadRecord{ContentVersionID: versions[0],
			ProcessingProfileFingerprint: profile.Fingerprint,
			AttachmentID:                 oldAttachment.ID, PublishedAt: corestore.NowRFC3339()}, oldGeneration.ID))

	policy := []byte(`{"roles":[{"max_count":2,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"},{"max_count":1,"min_count":0,"role":"structured_evidence"}],"version":1}`)
	request := storetest.RenditionJobTestRequest(versions[0], profile)
	request.CapturedArtifactPolicy = policy
	job, waiter := storetest.QueueRendition(t, s, request)
	claim, now := storetest.ClaimRendition(t, s, job.ID, "worker-a")
	storetest.BeginRendition(t, s, claim, waiter.ID, request, now)
	storetest.RevokeConsentFor(t, s, request.Authorization)

	newBuild := storetest.CloneCatalogBuild(oldBuild)
	newBuild.ID = job.ID
	newBuild.CapturedArtifactPolicy = policy
	newBuild.CapturedArtifactPolicyFingerprint = storetest.TestSHA256(policy)
	require.NoError(t, s.StageRenditionJobBuild(
		t.Context(), claim, newBuild, now.Add(2*time.Second)))
	stageRenditionGeneration(t, s, claim, "new-generation", now)

	_, err = s.PublishRenditionJob(t.Context(), claim, now.Add(4*time.Second))
	require.ErrorIs(t, err, processingstore.ErrProcessingConsentRevoked)
	active, err := s.ActiveRendition(t.Context(), versions[0], profile.Fingerprint)
	require.NoError(t, err)
	assert.Equal(t, oldBuild.ID, active.Build.ID)
	lexical, err := s.ActiveLexicalGeneration(t.Context())
	require.NoError(t, err)
	assert.Equal(t, oldGeneration.ID, lexical.ID)
}

func TestPublishRenditionJobRejectsWaiterRetainedPolicyDrift(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	profile := storetest.CatalogProcessingProfile(t, false)
	request := storetest.RenditionJobTestRequest(versions[0], profile)
	job, waiter := storetest.QueueRendition(t, s, request)
	claim, now := storetest.ClaimRendition(t, s, job.ID, "worker:retained-policy")
	storetest.BeginRendition(t, s, claim, waiter.ID, request, now)
	storetest.StageRenditionBuild(t, s, claim, profile, now)
	stageRenditionGeneration(t, s, claim, "retained-policy-generation", now)
	storetest.MustExec(t, s.DB, `UPDATE rendition_job_waiters
		SET retained_classes_json='["normalized_evidence"]' WHERE waiter_id=?`, waiter.ID)

	_, err := s.PublishRenditionJob(t.Context(), claim, now.Add(4*time.Second))
	require.ErrorIs(t, err, processingstore.ErrRenditionJobStaleAuthority)
}

// verifyDegradedActivation spoils a second waiter while the first waiter's
// provider call is running, and requires that publication serves the first and
// rejects the second.
func verifyDegradedActivation(
	t *testing.T, s *store.Store, code processingstore.RenditionFailureCode,
	spoil func(*testing.T, *store.Store, processingstore.RenditionJobRequest),
) {
	t.Helper()
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	profile := storetest.CatalogProcessingProfile(t, false)
	firstRequest := storetest.RenditionJobTestRequest(versions[0], profile)
	secondRequest := storetest.RenditionJobTestRequest(versions[1], profile)
	secondRequest.Authorization.Principal = "operator:spoiled-waiter"
	job, firstWaiter := storetest.QueueRendition(t, s, firstRequest)
	_, secondWaiter := storetest.QueueRendition(t, s, secondRequest)
	claim, now := storetest.ClaimRendition(t, s, job.ID, "worker-a")
	storetest.BeginRendition(t, s, claim, firstWaiter.ID, firstRequest, now)
	spoil(t, s, secondRequest)
	storetest.StageRenditionBuild(t, s, claim, profile, now)
	stageRenditionGeneration(t, s, claim, "degraded-generation", now)

	publication, err := s.PublishRenditionJob(t.Context(), claim, now.Add(4*time.Second))
	require.NoError(t, err)
	assert.Equal(t, 1, publication.PublishedWaiterCount)
	assert.Equal(t, 1, publication.RejectedWaiterCount)
	_, err = s.ActiveRendition(t.Context(), versions[0], profile.Fingerprint)
	require.NoError(t, err)
	_, err = s.ActiveRendition(t.Context(), versions[1], profile.Fingerprint)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	published, err := s.RenditionJobWaiterByID(t.Context(), firstWaiter.ID)
	require.NoError(t, err)
	assert.Equal(t, "published", published.State)
	assert.Empty(t, published.FailureCode)
	requireWaiterRejected(t, s, secondWaiter.ID, code)
}

func checkPublishRenditionJobAllowsDegradedActivationForRevokedWaiter(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	verifyDegradedActivation(t, open(t), processingstore.RenditionFailureConsent,
		func(t *testing.T, s *store.Store, request processingstore.RenditionJobRequest) {
			t.Helper()

			storetest.RevokeConsentFor(t, s, request.Authorization)
		})
}

func TestPublishRenditionJobAllowsDegradedActivationForStaleWaiter(t *testing.T) {
	t.Parallel()
	verifyDegradedActivation(t, storetest.New(t), processingstore.RenditionFailureStaleAuthority,
		func(t *testing.T, s *store.Store, request processingstore.RenditionJobRequest) {
			t.Helper()

			driftedHash := storetest.TestSHA256([]byte("synthetic secondary waiter drift"))
			require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
				if err := s.EnsureBlobTx(t.Context(), tx, driftedHash, 32); err != nil {
					return err
				}
				_, err := tx.ExecContext(t.Context(),
					`UPDATE content_versions SET blob_hash=? WHERE version_id=?`,
					driftedHash, request.ContentVersionID)
				return err
			}))
		})
}

func checkRenditionJobFencesDisclosedFilenameAfterRename(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, disclose := range []bool{false, true} {
		t.Run(map[bool]string{false: "hidden", true: "disclosed"}[disclose], func(t *testing.T) {
			s := open(t)
			versions := storetest.SeedRenditionCatalogVersions(t, s)
			profile := storetest.CatalogProcessingProfileWith(t, false, func(p *document.ProcessingProfileV1) { p.Rendition.DiscloseFilename = disclose })
			version := storetest.MustVersion(t, s, versions[0])
			node := storetest.MustNode(t, s, version.NodeID)
			request := storetest.RenditionJobTestRequest(version.ID, profile)
			if disclose {
				request.ExecutionIdentity.Authorization.DiscloseFilename = true
				request.ExecutionIdentity.Upload.Filename = node.Name
			}
			job, waiter := storetest.QueueRendition(t, s, request)
			claim, now := storetest.ClaimRendition(t, s, job.ID, "rename-fence-test")
			_, err := s.RenditionJobWorkByClaim(t.Context(), claim, now)
			require.NoError(t, err)
			storetest.MustMove(t, s, node.ID, *node.ParentID, "renamed.pdf", corestore.UnconditionalRev)
			_, err = s.BeginRenditionProvider(t.Context(), claim, waiter.ID, now.Add(time.Second), storetest.RenditionJobTestSnapshot(request))
			if disclose {
				require.ErrorIs(t, err, processingstore.ErrRenditionJobStaleAuthority)
				rejected, err := s.RenditionJobWaiterByID(t.Context(), waiter.ID)
				require.NoError(t, err)
				require.Equal(t, "rejected", rejected.State)
				_, _, err = s.EnqueueRenditionJob(t.Context(), request)
				require.ErrorIs(t, err, processingstore.ErrRenditionJobStaleAuthority)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func checkPublishRenditionJobPersistsRejectionsOnFailure(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, mutation := range []string{"selected-trash", "selected-consent", "selected-regrant", "all-reopened"} {
		t.Run(mutation, func(t *testing.T) {
			ctx := t.Context()
			s := open(t)
			versions := storetest.SeedRenditionCatalogVersions(t, s)
			profile := storetest.CatalogProcessingProfile(t, false)
			first := storetest.RenditionJobTestRequest(versions[0], profile)
			second := storetest.RenditionJobTestRequest(versions[1], profile)
			second.Authorization.Principal = "operator:secondary"
			storetest.GrantRenditionJobConsent(t, s, first)
			storetest.GrantRenditionJobConsent(t, s, second)
			job, firstWaiter := storetest.MustEnqueueRendition(t, s, first)
			_, secondWaiter := storetest.MustEnqueueRendition(t, s, second)
			claim, now := storetest.ClaimRendition(t, s, job.ID, "publication-test")
			storetest.BeginRendition(t, s, claim, firstWaiter.ID, first, now)
			storetest.StageRenditionBuild(t, s, claim, profile, now)
			if mutation == "all-reopened" {
				stageRenditionGeneration(t, s, claim, "initial-generation", now)
				storetest.RevokeConsentFor(t, s, first.Authorization)
				_, err := s.PublishRenditionJob(ctx, claim, now.Add(4*time.Second))
				require.ErrorIs(t, err, processingstore.ErrProcessingConsentRevoked)
				require.NoError(t, s.MarkRenditionJobFailed(ctx, claim, processingstore.RenditionFailureConsent, now.Add(5*time.Second)))
				storetest.GrantRenditionJobConsent(t, s, first)
				storetest.MustEnqueueRendition(t, s, first)
				now = now.Add(2 * time.Minute)
				claim, err = s.ClaimRenditionJob(ctx, job.ID, "reopened-publication-test", now, time.Minute, nil)
				require.NoError(t, err)
				_, err = s.RenditionJobWorkByClaim(ctx, claim, now)
				require.NoError(t, err)
			}
			stageRenditionGeneration(t, s, claim, "publication-generation", now)
			wantErr, wantCode := processingstore.ErrProcessingConsentRevoked, processingstore.RenditionFailureConsent
			if mutation == "selected-trash" {
				version := storetest.MustVersion(t, s, versions[0])
				storetest.MustTrash(t, s, version.NodeID, corestore.UnconditionalRev)
				wantErr, wantCode = processingstore.ErrRenditionJobStaleAuthority, processingstore.RenditionFailureStaleAuthority
			} else {
				storetest.RevokeConsentFor(t, s, first.Authorization)
				if mutation == "selected-regrant" {
					storetest.GrantRenditionJobConsent(t, s, first)
				}
				if mutation == "all-reopened" {
					version := storetest.MustVersion(t, s, versions[1])
					storetest.MustTrash(t, s, version.NodeID, corestore.UnconditionalRev)
					wantErr = processingstore.ErrProcessingConsentRequired
				}
			}
			_, err := s.PublishRenditionJob(ctx, claim, now.Add(4*time.Second))
			require.ErrorIs(t, err, wantErr)
			requireWaiterRejected(t, s, firstWaiter.ID, wantCode)
			other, err := s.RenditionJobWaiterByID(ctx, secondWaiter.ID)
			require.NoError(t, err)
			if mutation == "all-reopened" {
				require.Equal(t, "rejected", other.State)
				require.Equal(t, processingstore.RenditionFailureStaleAuthority, other.FailureCode)
			} else {
				require.Equal(t, "waiting", other.State, "a valid request must remain available for a later authorized publication")
			}
			require.NoError(t, s.MarkRenditionJobFailed(ctx, claim, wantCode, now.Add(5*time.Second)))
			for _, version := range versions {
				_, err = s.ActiveRendition(ctx, version, profile.Fingerprint)
				require.ErrorIs(t, err, corestore.ErrNotFound, "failed publication must not change rendition heads")
			}
		})
	}
}

func checkRenditionPublicationPreservesLegacyText(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	legacyHash := storetest.TestSHA256([]byte("before PDF"))
	legacy := storetest.MustFile(t, s, s.RootID(), "before.txt", legacyHash, 10, "text/plain")
	storetest.SeedCachedPlainText(t, s, legacyHash, "beforequartz")
	profile := storetest.CatalogProcessingProfile(t, false)
	request := storetest.RenditionJobTestRequest(versions[0], profile)
	job, waiter := storetest.QueueRendition(t, s, request)
	claim, now := storetest.ClaimRendition(t, s, job.ID, "worker:legacy-cutover")
	storetest.BeginRendition(t, s, claim, waiter.ID, request, now)
	storetest.StageRenditionBuild(t, s, claim, profile, now)
	_, err := s.PublishRenditionJob(ctx, claim, now.Add(3*time.Second))
	require.NoError(t, err)

	assertIndexed := func(version, term string) {
		t.Helper()
		var found bool
		err := s.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM rendition_heads h
 JOIN rendition_attachments a ON a.attachment_id=h.attachment_id
 JOIN rendition_lexical_generation_builds gb ON gb.build_id=a.build_id
 JOIN rendition_lexical_heads lh ON lh.generation_id=gb.generation_id
 JOIN rendition_lexical_segments seg ON seg.build_id=a.build_id
 WHERE h.content_version_id=$1 AND seg.text=$2)`, version, term).Scan(&found)
		require.NoError(t, err)
		require.True(t, found)
		if s.PostgresSchema == "" {
			hits, _, err := s.SearchPage(ctx, term, 10)
			require.NoError(t, err)
			require.Len(t, hits, 1)
		}
	}
	assertIndexed(legacy.CurrentVersionID, "beforequartz")
	laterHash := storetest.TestSHA256([]byte("after PDF"))
	later := storetest.MustFile(t, s, s.RootID(), "after.txt", laterHash, 9, "text/plain")
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{BlobHash: laterHash, Extractor: "plain-text", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: "afterquartz"}))
	assertIndexed(later.CurrentVersionID, "afterquartz")
}
