package store

import (
	"bytes"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
)

func checkRenditionJobsDeduplicateSharedBuildAndFenceLeaseTheft(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := seedRenditionCatalogVersions(t, s)
	profile := catalogProcessingProfile(t, false)
	embeddingProfile := catalogProcessingProfile(t, true)
	request := renditionJobTestRequest(versions[0], profile)
	grantRenditionJobConsent(t, s, request)

	first, firstWaiter, err := s.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	request = renditionJobTestRequest(versions[1], embeddingProfile)
	grantRenditionJobConsent(t, s, request)
	second, secondWaiter, err := s.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	assert.Equal(t, first.ID, second.ID)
	assert.NotEqual(t, firstWaiter.ID, secondWaiter.ID)
	assert.Equal(t, first.SourceSHA256, second.SourceSHA256)
	assert.Equal(t, 2, second.WaiterCount)

	now := time.Now().UTC().Add(time.Second)
	firstClaim, err := s.ClaimRenditionJob(t.Context(), first.ID, "worker-a", now, time.Minute)
	require.NoError(t, err)
	assert.Equal(t, int64(1), firstClaim.Epoch)

	_, err = s.ClaimRenditionJob(t.Context(), first.ID, "worker-a", now.Add(time.Second), time.Minute)
	require.ErrorIs(t, err, ErrRenditionJobLeaseHeld)
	_, err = s.ClaimRenditionJob(t.Context(), first.ID, "worker-b", now.Add(time.Second), time.Minute)
	require.ErrorIs(t, err, ErrRenditionJobLeaseHeld)

	secondClaim, err := s.ClaimRenditionJob(t.Context(), first.ID, "worker-b", now.Add(2*time.Minute), time.Minute)
	require.NoError(t, err)
	assert.Equal(t, int64(2), secondClaim.Epoch)
	require.ErrorIs(t,
		s.MarkRenditionJobRetry(t.Context(), firstClaim, RenditionFailureTransient,
			now.Add(3*time.Minute), now.Add(4*time.Minute)),
		ErrRenditionJobFenced,
	)
}

func checkRenditionJobWaiterCannotAdoptReplacementConsent(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := seedRenditionCatalogVersions(t, s)
	profile := catalogProcessingProfile(t, false)
	request := renditionJobTestRequest(versions[0], profile)
	grantRenditionJobConsent(t, s, request)
	job, waiter, err := s.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)

	_, err = s.RevokeConsent(t.Context(), ProcessingConsentRevocationRequest{
		Principal: request.Authorization.Principal, Scope: request.Authorization.Scope,
	})
	require.NoError(t, err)
	grantRenditionJobConsent(t, s, request)
	replacementJob, replacementWaiter, err := s.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, job.ID, replacementJob.ID)
	require.NotEqual(t, waiter.ID, replacementWaiter.ID)

	now := time.Now().UTC().Add(time.Second)
	claim, err := s.ClaimRenditionJob(t.Context(), job.ID, "worker:replacement-consent", now, time.Minute)
	require.NoError(t, err)
	_, err = s.BeginRenditionProvider(t.Context(), claim, waiter.ID,
		now.Add(time.Second), renditionJobTestSnapshot(request))
	require.ErrorIs(t, err, ErrRenditionJobWaiterReselected)
	rejected, err := s.RenditionJobWaiterByID(t.Context(), waiter.ID)
	require.NoError(t, err)
	require.Equal(t, "rejected", rejected.State)
	require.Equal(t, RenditionFailureConsent, rejected.FailureCode)
}

func TestRenditionJobWaiterRejectedRestoresFromBackup(t *testing.T) {
	t.Parallel()
	s, versions := newRenditionCatalogFixture(t)
	profile := catalogProcessingProfile(t, false)
	request := renditionJobTestRequest(versions[0], profile)
	grantRenditionJobConsent(t, s, request)
	job, waiter, err := s.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)

	_, err = s.RevokeConsent(t.Context(), ProcessingConsentRevocationRequest{
		Principal: request.Authorization.Principal, Scope: request.Authorization.Scope,
	})
	require.NoError(t, err)
	grantRenditionJobConsent(t, s, request)
	_, _, err = s.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)

	now := time.Now().UTC().Add(time.Second)
	claim, err := s.ClaimRenditionJob(t.Context(), job.ID, "worker:replacement-consent", now, time.Minute)
	require.NoError(t, err)
	_, err = s.BeginRenditionProvider(t.Context(), claim, waiter.ID,
		now.Add(time.Second), renditionJobTestSnapshot(request))
	require.ErrorIs(t, err, ErrRenditionJobWaiterReselected)

	var backup bytes.Buffer
	require.NoError(t, s.ExportMetadata(t.Context(), &backup))
	require.Contains(t, backup.String(), `"failure_code":"consent"`)
	restored := newTestStore(t)
	require.NoError(t, restored.ImportMetadata(t.Context(), bytes.NewReader(backup.Bytes())))
	rejected, err := restored.RenditionJobWaiterByID(t.Context(), waiter.ID)
	require.NoError(t, err)
	require.Equal(t, "rejected", rejected.State)
	require.Equal(t, RenditionFailureConsent, rejected.FailureCode)
}

func checkRenditionJobsSeparateDifferentExecutionIdentities(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := seedRenditionCatalogVersions(t, s)
	profile := catalogProcessingProfile(t, false)
	baseRequest := renditionJobTestRequest(versions[0], profile)
	grantRenditionJobConsent(t, s, baseRequest)
	first, _, err := s.EnqueueRenditionJob(t.Context(), baseRequest)
	require.NoError(t, err)

	mutations := map[string]func(*document.RenditionExecutionIdentityV1){
		"capability checksum": func(identity *document.RenditionExecutionIdentityV1) {
			identity.Upload.CapabilityRecordChecksum = testSHA256([]byte("execution-capability-change"))
			identity.Authorization.CapabilityRecordChecksum = identity.Upload.CapabilityRecordChecksum
		},
		"provider metadata checksum": func(identity *document.RenditionExecutionIdentityV1) {
			identity.Upload.ProviderMetadataChecksum = testSHA256([]byte("execution-metadata-change"))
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
			second, _, err := s.EnqueueRenditionJob(t.Context(), request)
			require.NoError(t, err)
			require.NotEqual(t, first.ID, second.ID)
		})
	}
}

func checkRenditionJobsUseCapturedPolicyToSeparateRetentionOutputs(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := seedRenditionCatalogVersions(t, s)
	firstProfile := catalogProcessingProfile(t, false)
	firstRequest := renditionJobTestRequest(versions[0], firstProfile)
	grantRenditionJobConsent(t, s, firstRequest)
	first, _, err := s.EnqueueRenditionJob(t.Context(), firstRequest)
	require.NoError(t, err)

	secondProfile := catalogProcessingProfileWith(t, false,
		func(profile *document.ProcessingProfileV1) {
			profile.RetentionDisclosure.RetainTypedArtifacts = false
		})
	secondRequest := renditionJobTestRequest(versions[1], secondProfile)
	secondRequest.CapturedArtifactPolicy = jsontext.Value(
		`{"roles":[{"max_count":1,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"}],"version":1}`)
	secondRequest.Authorization.RetainedArtifactClasses = []string{
		"normalized_evidence", "sanitized_markdown",
	}
	grantRenditionJobConsent(t, s, secondRequest)
	second, _, err := s.EnqueueRenditionJob(t.Context(), secondRequest)
	require.NoError(t, err)
	assert.NotEqual(t, first.ID, second.ID)
}

func checkEnqueueRenditionJobRejectsFilenameDisclosureIdentityDrift(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := seedRenditionCatalogVersions(t, s)
	profile := catalogProcessingProfile(t, false)
	request := renditionJobTestRequest(versions[0], profile)
	request.ExecutionIdentity.Authorization.DiscloseFilename = true
	grantRenditionJobConsent(t, s, request)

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
			s, versions := newRenditionCatalogFixture(t)
			profile := catalogProcessingProfile(t, false)
			request := renditionJobTestRequest(versions[0], profile)
			test.mutate(&request.ExecutionIdentity)
			grantRenditionJobConsent(t, s, request)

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
			policy:  jsontext.Value(catalogCapturedPolicy),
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
			s, versions := newRenditionCatalogFixture(t)
			profile := catalogProcessingProfileWith(t, false, test.mutate)
			request := renditionJobTestRequest(versions[0], profile)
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

func checkEnqueueRenditionJobReusesAndRootsExistingSharedBuild(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := seedRenditionCatalogVersions(t, s)
	profile := catalogProcessingProfile(t, false)
	request := renditionJobTestRequest(versions[0], profile)
	_, executionFingerprint, err := document.CanonicalRenditionExecutionIdentityV1(request.ExecutionIdentity)
	require.NoError(t, err)
	jobID := renditionSharedBuildID(
		s.VaultID(), catalogSourceHash, profile.RenditionRequestFingerprint,
		profile.EvidenceLexicalFingerprint, digestCatalogJSON(request.CapturedArtifactPolicy), executionFingerprint,
	)
	build := catalogRenditionBuild(s, profile)
	build.ID = jobID
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	grantRenditionJobConsent(t, s, request)

	job, _, err := s.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	assert.Equal(t, jobID, job.ID)
	assert.Equal(t, RenditionPhaseBuildStaged, job.Phase)
	plan, err := s.DerivativeGCPlan(t.Context())
	require.NoError(t, err)
	assert.Empty(t, plan.Builds, "a queued build-reuse job must root its immutable input")
	now := time.Now().UTC().Add(time.Second)
	claim, err := s.ClaimRenditionJob(t.Context(), job.ID, "worker:shared-build", now, time.Minute)
	require.NoError(t, err)
	_, err = s.StageRenditionJobGeneration(t.Context(), claim, testSHA256([]byte("shared-build-generation")), now.Add(time.Second))
	require.NoError(t, err)
	_, err = s.PublishRenditionJob(t.Context(), claim, now.Add(2*time.Second))
	require.NoError(t, err)
	moved := renditionJobTestRequest(versions[0], catalogProcessingProfile(t, true))
	moved.ExecutionIdentity.Upload.CapabilityRecordChecksum = testSHA256([]byte("moved-capability"))
	moved.ExecutionIdentity.Authorization.CapabilityRecordChecksum = moved.ExecutionIdentity.Upload.CapabilityRecordChecksum
	grantRenditionJobConsent(t, s, moved)
	reused, _, err := s.EnqueueRenditionJob(t.Context(), moved)
	require.NoError(t, err)
	require.Equal(t, jobID, reused.ID, "an embedding-only change must retain the existing rendition build")
	require.Equal(t, RenditionPhaseBuildStaged, reused.Phase)
	different := renditionJobTestRequest(versions[0], catalogProcessingProfileWith(t, true, func(p *document.ProcessingProfileV1) {
		p.Rendition.UploadOptionsFingerprint = testSHA256([]byte("different-extractor-options"))
	}))
	grantRenditionJobConsent(t, s, different)
	separate, _, err := s.EnqueueRenditionJob(t.Context(), different)
	require.NoError(t, err)
	require.NotEqual(t, jobID, separate.ID, "a changed extractor request needs its own build")
}

func checkEnqueueCompletedRenditionJobRestoresSupersededHeadWithoutProviderEgress(t *testing.T, open func(*testing.T) *Store) {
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
			versions := seedRenditionCatalogVersions(t, s)
			profile := catalogProcessingProfile(t, false)
			request := renditionJobTestRequest(versions[0], profile)
			grantRenditionJobConsent(t, s, request)
			job, waiter, err := s.EnqueueRenditionJob(t.Context(), request)
			require.NoError(t, err)
			now := time.Now().UTC().Add(time.Second)
			claim, err := s.ClaimRenditionJob(
				t.Context(), job.ID, "worker:initial-publication", now, time.Minute)
			require.NoError(t, err)
			_, err = s.BeginRenditionProvider(t.Context(), claim, waiter.ID,
				now.Add(time.Second), renditionJobTestSnapshot(request))
			require.NoError(t, err)
			build := catalogRenditionBuild(s, profile)
			build.ID = job.ID
			require.NoError(t, s.StageRenditionJobBuild(
				t.Context(), claim, build, now.Add(2*time.Second)))
			_, err = s.StageRenditionJobGeneration(
				t.Context(), claim, testSHA256([]byte("initial-requeue-generation")),
				now.Add(3*time.Second))
			require.NoError(t, err)
			_, err = s.PublishRenditionJob(t.Context(), claim, now.Add(4*time.Second))
			require.NoError(t, err)

			replacement := cloneCatalogBuild(build)
			replacement.ID = testSHA256([]byte("superseding-same-version-build"))
			replacementPolicy := jsontext.Value(`{"roles":[{"max_count":2,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"}],"version":1}`)
			replacement.CapturedArtifactPolicy = replacementPolicy
			replacement.CapturedArtifactPolicyFingerprint = testSHA256(replacementPolicy)
			require.NoError(t, s.StageRenditionBuild(t.Context(), replacement))
			replacementGeneration, err := s.StageLexicalGeneration(
				t.Context(), testSHA256([]byte("superseding-same-version-generation")))
			require.NoError(t, err)
			replacementAttachment := RenditionAttachmentRecord{
				ID:      renditionScopedID("attachment", replacement.ID, versions[0], profile.Fingerprint),
				VaultID: s.VaultID(), ContentVersionID: versions[0], BuildID: replacement.ID,
				Profile: profile, AttachedAt: now.Add(5 * time.Second).Format(timestampLayout),
			}
			require.NoError(t, s.PublishRenditionAndLexicalHeads(
				t.Context(), replacementAttachment, RenditionHeadRecord{
					ContentVersionID: versions[0], ProcessingProfileFingerprint: profile.Fingerprint,
					AttachmentID: replacementAttachment.ID,
					PublishedAt:  now.Add(5 * time.Second).Format(timestampLayout),
				}, replacementGeneration.ID))

			request.Authorization.Principal = test.principal
			grantRenditionJobConsent(t, s, request)
			requeued, _, err := s.EnqueueRenditionJob(t.Context(), request)
			require.NoError(t, err)
			assert.Equal(t, RenditionJobQueued, requeued.State)
			assert.Equal(t, RenditionPhaseBuildStaged, requeued.Phase)
			republishClaim, err := s.ClaimRenditionJob(
				t.Context(), job.ID, "worker:head-reconciliation", now.Add(6*time.Second), time.Minute)
			require.NoError(t, err)
			_, err = s.StageRenditionJobGeneration(
				t.Context(), republishClaim,
				testSHA256([]byte("head-reconciliation-"+test.name)), now.Add(7*time.Second))
			require.NoError(t, err)
			_, err = s.PublishRenditionJob(t.Context(), republishClaim, now.Add(8*time.Second))
			require.NoError(t, err)
			active, err := s.ActiveRendition(t.Context(), versions[0], profile.Fingerprint)
			require.NoError(t, err)
			assert.Equal(t, job.ID, active.Build.ID)
			var providerStarted bool
			require.NoError(t, s.db.QueryRowContext(t.Context(),
				`SELECT provider_started FROM rendition_jobs WHERE job_id=$1`, job.ID,
			).Scan(&providerStarted))
			assert.False(t, providerStarted,
				"head reconciliation of an immutable completed build must not repeat provider egress")
		})
	}
}

func checkPurgeDerivativesCancelsQueuedRenditionJobAndSuppressesReenqueue(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := seedRenditionCatalogVersions(t, s)
	profile := catalogProcessingProfile(t, false)
	request := renditionJobTestRequest(versions[0], profile)
	grantRenditionJobConsent(t, s, request)
	job, _, err := s.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)

	_, err = s.PurgeDerivatives(t.Context(), PurgeRequest{
		ContentVersionIDs: []string{versions[0]},
	})
	require.NoError(t, err)
	_, err = s.RenditionJobByID(t.Context(), job.ID)
	require.ErrorIs(t, err, ErrNotFound)
	_, _, err = s.EnqueueRenditionJob(t.Context(), request)
	require.ErrorIs(t, err, ErrRenditionJobStaleAuthority)
}

func TestEnqueueRenditionJobRequiresConsentForEveryRetainedArtifactClass(t *testing.T) {
	t.Parallel()
	s, versions := newRenditionCatalogFixture(t)
	request := renditionJobTestRequest(versions[0], catalogProcessingProfile(t, false))
	request.Authorization.RetainedArtifactClasses = []string{"normalized_evidence"}

	_, _, err := s.EnqueueRenditionJob(t.Context(), request)
	require.ErrorContains(t, err, "retained artifact classes")
}

func TestEnqueueRenditionJobRequiresOriginalSourceConsent(t *testing.T) {
	t.Parallel()
	s, versions := newRenditionCatalogFixture(t)
	request := renditionJobTestRequest(versions[0], catalogProcessingProfile(t, false))
	request.Authorization.InputClasses = []string{"derived_upload"}

	_, _, err := s.EnqueueRenditionJob(t.Context(), request)
	require.ErrorContains(t, err, "input classes")
}

func checkEnqueueRenditionJobRejectsNewWaiterForTerminalBuild(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	for _, test := range []struct {
		name      string
		finish    func(*Store, RenditionJobClaim, time.Time) error
		wantErr   error
		wantState RenditionJobState
	}{
		{
			name: "operator required",
			finish: func(s *Store, claim RenditionJobClaim, at time.Time) error {
				return s.MarkRenditionJobOperatorRequired(t.Context(), claim, at)
			},
			wantErr: ErrRenditionJobOperatorRequired, wantState: RenditionJobOperatorRequired,
		},
		{
			name: "failed",
			finish: func(s *Store, claim RenditionJobClaim, at time.Time) error {
				return s.MarkRenditionJobFailed(t.Context(), claim, RenditionFailureTerminal, at)
			},
			wantErr: ErrRenditionJobTerminal, wantState: RenditionJobFailed,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := open(t)
			versions := seedRenditionCatalogVersions(t, s)
			profile := catalogProcessingProfile(t, false)
			request := renditionJobTestRequest(versions[0], profile)
			grantRenditionJobConsent(t, s, request)
			job, _, err := s.EnqueueRenditionJob(t.Context(), request)
			require.NoError(t, err)
			now := time.Now().UTC().Add(time.Second)
			claim, err := s.ClaimRenditionJob(t.Context(), job.ID, "worker-terminal", now, time.Minute)
			require.NoError(t, err)
			require.NoError(t, test.finish(s, claim, now.Add(time.Second)))

			request.Authorization.Principal = "operator:late-waiter"
			grantRenditionJobConsent(t, s, request)
			_, _, err = s.EnqueueRenditionJob(t.Context(), request)
			require.ErrorIs(t, err, test.wantErr)

			current, err := s.RenditionJobByID(t.Context(), job.ID)
			require.NoError(t, err)
			assert.Equal(t, test.wantState, current.State)
			assert.Equal(t, 1, current.WaiterCount,
				"a rejected join must not leave an unreachable waiting waiter")
		})
	}
}

func checkEnqueueRenditionJobRejectsUnauthorizedWaiter(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := seedRenditionCatalogVersions(t, s)
	request := renditionJobTestRequest(versions[0], catalogProcessingProfile(t, false))

	_, _, err := s.EnqueueRenditionJob(t.Context(), request)
	require.ErrorIs(t, err, ErrProcessingConsentRequired)
}

func checkRenditionJobWorkChoosesAnAuthorizedWaiter(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := seedRenditionCatalogVersions(t, s)
	profile := catalogProcessingProfile(t, false)
	firstRequest := renditionJobTestRequest(versions[0], profile)
	firstRequest.Authorization.Principal = "operator:first-candidate"
	secondRequest := renditionJobTestRequest(versions[1], profile)
	secondRequest.Authorization.Principal = "operator:second-candidate"
	grantRenditionJobConsent(t, s, firstRequest)
	grantRenditionJobConsent(t, s, secondRequest)
	job, firstWaiter, err := s.EnqueueRenditionJob(t.Context(), firstRequest)
	require.NoError(t, err)
	_, secondWaiter, err := s.EnqueueRenditionJob(t.Context(), secondRequest)
	require.NoError(t, err)
	revoked, expected := firstRequest, secondWaiter
	if secondWaiter.ID < firstWaiter.ID {
		revoked, expected = secondRequest, firstWaiter
	}
	_, err = s.RevokeConsent(t.Context(), ProcessingConsentRevocationRequest{
		Principal: revoked.Authorization.Principal,
		Scope:     revoked.Authorization.Scope,
	})
	require.NoError(t, err)
	now := time.Now().UTC().Add(time.Second)
	claim, err := s.ClaimRenditionJob(t.Context(), job.ID, "worker-a", now, time.Minute)
	require.NoError(t, err)

	work, err := s.RenditionJobWorkByClaim(t.Context(), claim, now.Add(time.Second))
	require.NoError(t, err)
	assert.Equal(t, expected.ID, work.Waiter.ID)
}

func TestRenditionJobWorkRejectsNonOriginalWaiterAuthority(t *testing.T) {
	t.Parallel()
	s, versions := newRenditionCatalogFixture(t)
	profile := catalogProcessingProfile(t, false)
	request := renditionJobTestRequest(versions[0], profile)
	grantRenditionJobConsent(t, s, request)
	job, waiter, err := s.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	authority, err := normalizeConsentAuthority(ProviderOperationAuthorizationRequest{
		Principal: request.Authorization.Principal, Scope: request.Authorization.Scope,
		ProfileFingerprint:      request.Authorization.ProfileFingerprint,
		DisclosureFingerprint:   request.Authorization.DisclosureFingerprint,
		InputClasses:            []string{string(document.RenditionInputDerivedUpload)},
		RetainedArtifactClasses: request.Authorization.RetainedArtifactClasses,
	})
	require.NoError(t, err)
	_, err = s.db.ExecContext(t.Context(),
		`UPDATE rendition_job_waiters SET input_classes_json=? WHERE waiter_id=?`,
		authority.inputsJSON, waiter.ID)
	require.NoError(t, err)
	now := time.Now().UTC().Add(time.Second)
	claim, err := s.ClaimRenditionJob(t.Context(), job.ID, "worker-a", now, time.Minute)
	require.NoError(t, err)

	_, err = s.RenditionJobWorkByClaim(t.Context(), claim, now.Add(time.Second))
	require.ErrorIs(t, err, ErrRenditionJobStaleAuthority)
}

func checkRenditionJobsRecoverAmbiguousProviderWork(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	for _, test := range []struct {
		name       string
		checkpoint bool
		provider   string
	}{
		{"missing handle", false, ""}, {"durable handle", true, ""}, {"local PDF", false, document.PDFTextProviderID}, {"worker", false, document.WorkerProviderID},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := open(t)
			versions := seedRenditionCatalogVersions(t, s)
			profile := catalogProcessingProfileWith(t, false, func(profile *document.ProcessingProfileV1) {
				if test.provider != "" {
					profile.Rendition.Descriptor.ID = test.provider
				}
			})
			request := renditionJobTestRequest(versions[0], profile)
			if test.provider != "" {
				request.ExecutionIdentity.Authorization.ProviderID = test.provider
			}
			grantRenditionJobConsent(t, s, request)
			job, waiter, err := s.EnqueueRenditionJob(t.Context(), request)
			require.NoError(t, err)
			now := time.Now().UTC().Add(time.Second)
			claim, err := s.ClaimRenditionJob(t.Context(), job.ID, "worker-a", now, time.Minute)
			require.NoError(t, err)
			_, err = s.BeginRenditionProvider(t.Context(), claim, waiter.ID,
				now.Add(time.Second), renditionJobTestSnapshot(request))
			require.NoError(t, err)
			if test.checkpoint {
				require.NoError(t, s.CheckpointRenditionProvider(
					t.Context(), claim, "provider-issued-handle", now.Add(2*time.Second)))
			}

			reclaimed, err := s.ClaimRenditionJob(
				t.Context(), job.ID, "worker-b", now.Add(2*time.Minute), time.Minute)
			if test.checkpoint {
				require.NoError(t, err)
				assert.Equal(t, "provider-issued-handle", reclaimed.ResumeHandle)
				assert.Equal(t, int64(2), reclaimed.Epoch)
				return
			}
			if test.provider == document.PDFTextProviderID || test.provider == document.WorkerProviderID {
				require.NoError(t, err)
				require.Equal(t, RenditionPhaseQueued, reclaimed.Phase)
				require.Empty(t, reclaimed.ResumeHandle)
				work, err := s.RenditionJobWorkByClaim(t.Context(), reclaimed, now.Add(2*time.Minute))
				require.NoError(t, err)
				require.Nil(t, work.ExecutionSnapshot, "a repeated local call needs fresh authorization")
				_, err = s.BeginRenditionProvider(t.Context(), reclaimed, waiter.ID, now.Add(2*time.Minute), renditionJobTestSnapshot(request))
				require.NoError(t, err)
				current, err := s.RenditionJobByID(t.Context(), job.ID)
				require.NoError(t, err)
				require.Equal(t, 2, current.ProviderAttempts)
				return
			}
			require.ErrorIs(t, err, ErrRenditionJobOperatorRequired)
			current, readErr := s.RenditionJobByID(t.Context(), job.ID)
			require.NoError(t, readErr)
			assert.Equal(t, RenditionJobOperatorRequired, current.State)
			assert.Equal(t, RenditionFailureAmbiguous, current.FailureCode)
		})
	}
}

func TestRenditionJobsQuarantineProviderStartedWorkInQueuedPhase(t *testing.T) {
	t.Parallel()
	s, versions := newRenditionCatalogFixture(t)
	profile := catalogProcessingProfile(t, false)
	request := renditionJobTestRequest(versions[0], profile)
	grantRenditionJobConsent(t, s, request)
	job, waiter, err := s.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	now := time.Now().UTC().Add(time.Second)
	claim, err := s.ClaimRenditionJob(t.Context(), job.ID, "worker-a", now, time.Minute)
	require.NoError(t, err)
	_, err = s.BeginRenditionProvider(t.Context(), claim, waiter.ID,
		now.Add(time.Second), renditionJobTestSnapshot(request))
	require.NoError(t, err)
	_, err = s.db.ExecContext(t.Context(),
		`UPDATE rendition_jobs SET phase='queued' WHERE job_id=?`, job.ID)
	require.NoError(t, err)

	_, err = s.ClaimRenditionJob(
		t.Context(), job.ID, "worker-b", now.Add(2*time.Minute), time.Minute)
	require.ErrorIs(t, err, ErrRenditionJobOperatorRequired)
	current, err := s.RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, RenditionJobOperatorRequired, current.State)
	assert.Equal(t, RenditionFailureAmbiguous, current.FailureCode)
}

func TestRenditionJobMetadataRoundTripPreservesAmbiguousFenceAndRequiresFreshConsent(t *testing.T) {
	t.Parallel()
	s, versions := newRenditionCatalogFixture(t)
	profile := catalogProcessingProfile(t, false)
	request := renditionJobTestRequest(versions[0], profile)
	grantRenditionJobConsent(t, s, request)
	job, waiter, err := s.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	now := time.Now().UTC().Add(time.Second)
	claim, err := s.ClaimRenditionJob(
		t.Context(), job.ID, "worker:metadata-ambiguous", now, time.Minute)
	require.NoError(t, err)
	_, err = s.BeginRenditionProvider(t.Context(), claim, waiter.ID,
		now.Add(time.Second), renditionJobTestSnapshot(request))
	require.NoError(t, err)
	require.NoError(t, s.MarkRenditionJobOperatorRequired(
		t.Context(), claim, now.Add(2*time.Second)))

	var first, second bytes.Buffer
	require.NoError(t, s.ExportMetadata(t.Context(), &first))
	require.NoError(t, s.ExportMetadata(t.Context(), &second))
	assert.Equal(t, first.Bytes(), second.Bytes(), "job authority export must be deterministic")
	restored := newTestStore(t)
	require.NoError(t, restored.ImportMetadata(
		t.Context(), bytes.NewReader(first.Bytes())))
	restoredJob, err := restored.RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, RenditionJobOperatorRequired, restoredJob.State)
	assert.Equal(t, RenditionFailureAmbiguous, restoredJob.FailureCode)

	_, _, err = restored.EnqueueRenditionJob(t.Context(), request)
	require.ErrorIs(t, err, ErrProcessingConsentRequired,
		"restored consent belongs to the old processing incarnation")
	grantRenditionJobConsent(t, restored, request)
	_, _, err = restored.EnqueueRenditionJob(t.Context(), request)
	require.ErrorIs(t, err, ErrRenditionJobOperatorRequired,
		"fresh consent must not join or restart an ambiguous tombstone")
}

func TestRenditionJobMetadataRestoreRejectsWaiterRetainedPolicySubset(t *testing.T) {
	t.Parallel()
	s, versions := newRenditionCatalogFixture(t)
	profile := catalogProcessingProfile(t, false)
	request := renditionJobTestRequest(versions[0], profile)
	grantRenditionJobConsent(t, s, request)
	_, _, err := s.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)

	var exported bytes.Buffer
	require.NoError(t, s.ExportMetadata(t.Context(), &exported))
	var malformed bytes.Buffer
	for line := range bytes.SplitSeq(bytes.TrimSpace(exported.Bytes()), []byte{'\n'}) {
		var waiter metadataRenditionJobWaiter
		if err := json.Unmarshal(line, &waiter); err != nil || waiter.Type != metadataRenditionJobWaiterType {
			malformed.Write(line)
			malformed.WriteByte('\n')
			continue
		}
		waiter.RetainedClasses = []string{"normalized_evidence"}
		authority, err := normalizeConsentAuthority(ProviderOperationAuthorizationRequest{
			Principal: waiter.Principal, Scope: waiter.Scope,
			ProfileFingerprint: waiter.ProfileFingerprint, DisclosureFingerprint: waiter.DisclosureFingerprint,
			InputClasses: waiter.InputClasses, RetainedArtifactClasses: waiter.RetainedClasses,
		})
		require.NoError(t, err)
		waiter.ID = renditionScopedID(
			"waiter", waiter.JobID, waiter.ContentVersionID, waiter.ProfileFingerprint,
			authority.principal, authority.scope, authority.disclosure,
			authority.inputsJSON, authority.retainedJSON, waiter.AuthorizationGrantID,
			waiter.AuthorizationIncarnationID, strconv.FormatInt(waiter.AuthorizationRevocationFence, 10))
		encoded, err := json.Marshal(waiter, json.Deterministic(true))
		require.NoError(t, err)
		malformed.Write(encoded)
		malformed.WriteByte('\n')
	}

	restored := newTestStore(t)
	err = restored.ImportMetadata(t.Context(), bytes.NewReader(malformed.Bytes()))
	require.ErrorContains(t, err, "retained artifact classes do not match captured policy")
}

func TestRenditionJobMetadataRestoreRejectsNonOriginalWaiterConsent(t *testing.T) {
	t.Parallel()
	s, versions := newRenditionCatalogFixture(t)
	profile := catalogProcessingProfile(t, false)
	request := renditionJobTestRequest(versions[0], profile)
	grantRenditionJobConsent(t, s, request)
	_, _, err := s.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)

	var exported bytes.Buffer
	require.NoError(t, s.ExportMetadata(t.Context(), &exported))
	var malformed bytes.Buffer
	for line := range bytes.SplitSeq(bytes.TrimSpace(exported.Bytes()), []byte{'\n'}) {
		var waiter metadataRenditionJobWaiter
		if err := json.Unmarshal(line, &waiter); err == nil &&
			waiter.Type == metadataRenditionJobWaiterType {
			waiter.InputClasses = []string{string(document.RenditionInputDerivedUpload)}
			authority, err := normalizeConsentAuthority(ProviderOperationAuthorizationRequest{
				Principal: waiter.Principal, Scope: waiter.Scope,
				ProfileFingerprint:    waiter.ProfileFingerprint,
				DisclosureFingerprint: waiter.DisclosureFingerprint,
				InputClasses:          waiter.InputClasses, RetainedArtifactClasses: waiter.RetainedClasses,
			})
			require.NoError(t, err)
			waiter.ID = renditionScopedID(
				"waiter", waiter.JobID, waiter.ContentVersionID, waiter.ProfileFingerprint,
				authority.principal, authority.scope, authority.disclosure,
				authority.inputsJSON, authority.retainedJSON, waiter.AuthorizationGrantID,
				waiter.AuthorizationIncarnationID, strconv.FormatInt(waiter.AuthorizationRevocationFence, 10))
			line, err = json.Marshal(waiter, json.Deterministic(true))
			require.NoError(t, err)
		} else {
			var grant metadataProcessingConsentGrant
			if err := json.Unmarshal(line, &grant); err == nil &&
				grant.Type == metadataProcessingConsentGrantType {
				grant.InputClasses = []string{string(document.RenditionInputDerivedUpload)}
				line, err = json.Marshal(grant, json.Deterministic(true))
				require.NoError(t, err)
			}
		}
		malformed.Write(line)
		malformed.WriteByte('\n')
	}

	restored := newTestStore(t)
	err = restored.ImportMetadata(t.Context(), bytes.NewReader(malformed.Bytes()))
	require.ErrorContains(t, err, "input classes do not match original source egress")
}

func TestRenditionJobMetadataRestoreRejectsInvalidStatePhase(t *testing.T) {
	t.Parallel()
	s, versions := newRenditionCatalogFixture(t)
	profile := catalogProcessingProfile(t, false)
	request := renditionJobTestRequest(versions[0], profile)
	grantRenditionJobConsent(t, s, request)
	_, _, err := s.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)

	var exported bytes.Buffer
	require.NoError(t, s.ExportMetadata(t.Context(), &exported))
	malformed := mutateFirstProcessingMetadataRecord(
		t, exported.Bytes(), metadataRenditionJobType, func(fields map[string]jsontext.Value) {
			fields["state"] = jsontext.Value(`"operator_required"`)
			fields["failure_code"] = jsontext.Value(`"ambiguous"`)
		})

	restored := newTestStore(t)
	err = restored.ImportMetadata(t.Context(), bytes.NewReader(malformed))
	require.ErrorContains(t, err, "state and phase are inconsistent")
}

func TestRenditionJobMetadataRestoreRejectsProviderBoundaryInQueuedPhase(t *testing.T) {
	t.Parallel()
	s, versions := newRenditionCatalogFixture(t)
	profile := catalogProcessingProfile(t, false)
	request := renditionJobTestRequest(versions[0], profile)
	grantRenditionJobConsent(t, s, request)
	job, waiter, err := s.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	now := time.Now().UTC().Add(time.Second)
	claim, err := s.ClaimRenditionJob(
		t.Context(), job.ID, "worker:metadata-provider-boundary", now, time.Minute)
	require.NoError(t, err)
	_, err = s.BeginRenditionProvider(
		t.Context(), claim, waiter.ID, now.Add(time.Second), renditionJobTestSnapshot(request))
	require.NoError(t, err)

	var exported bytes.Buffer
	require.NoError(t, s.ExportMetadata(t.Context(), &exported))
	malformed := mutateFirstProcessingMetadataRecord(
		t, exported.Bytes(), metadataRenditionJobType, func(fields map[string]jsontext.Value) {
			fields["phase"] = jsontext.Value(`"queued"`)
		})

	restored := newTestStore(t)
	err = restored.ImportMetadata(t.Context(), bytes.NewReader(malformed))
	require.ErrorContains(t, err, "provider boundary is inconsistent")
}

func TestRenditionJobMetadataRestoreRejectsCapturedPolicyOutsideProfile(t *testing.T) {
	t.Parallel()
	s, versions := newRenditionCatalogFixture(t)
	profile := catalogProcessingProfile(t, false)
	request := renditionJobTestRequest(versions[0], profile)
	grantRenditionJobConsent(t, s, request)
	_, _, err := s.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)

	var exported bytes.Buffer
	require.NoError(t, s.ExportMetadata(t.Context(), &exported))
	var malformed bytes.Buffer
	replacementJobID := ""
	for line := range bytes.SplitSeq(bytes.TrimSpace(exported.Bytes()), []byte{'\n'}) {
		var job metadataRenditionJob
		if err := json.Unmarshal(line, &job); err == nil && job.Type == metadataRenditionJobType {
			policy, err := normalizeCapturedArtifactPolicyV1(jsontext.Value(
				`{"roles":[{"max_count":2,"min_count":2,"role":"normalized_evidence"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"},{"max_count":1,"min_count":0,"role":"structured_evidence"}],"version":1}`))
			require.NoError(t, err)
			job.CapturedArtifactPolicy = policy.canonical
			job.CapturedArtifactPolicyFingerprint = digestCatalogJSON(policy.canonical)
			job.ID = renditionSharedBuildID(job.VaultID, job.SourceSHA256,
				job.RenditionRequestFingerprint, job.EvidenceLexicalFingerprint,
				job.CapturedArtifactPolicyFingerprint, job.ExecutionIdentityFingerprint)
			replacementJobID = job.ID
			line, err = json.Marshal(job, json.Deterministic(true))
			require.NoError(t, err)
		} else {
			var waiter metadataRenditionJobWaiter
			if err := json.Unmarshal(line, &waiter); err == nil &&
				waiter.Type == metadataRenditionJobWaiterType {
				require.NotEmpty(t, replacementJobID)
				waiter.JobID = replacementJobID
				authority, err := normalizeConsentAuthority(ProviderOperationAuthorizationRequest{
					Principal: waiter.Principal, Scope: waiter.Scope,
					ProfileFingerprint:    waiter.ProfileFingerprint,
					DisclosureFingerprint: waiter.DisclosureFingerprint,
					InputClasses:          waiter.InputClasses, RetainedArtifactClasses: waiter.RetainedClasses,
				})
				require.NoError(t, err)
				waiter.ID = renditionScopedID(
					"waiter", waiter.JobID, waiter.ContentVersionID, waiter.ProfileFingerprint,
					authority.principal, authority.scope, authority.disclosure,
					authority.inputsJSON, authority.retainedJSON, waiter.AuthorizationGrantID,
					waiter.AuthorizationIncarnationID, strconv.FormatInt(waiter.AuthorizationRevocationFence, 10))
				waiter.AttachmentID = renditionScopedID(
					"attachment", waiter.JobID, waiter.ContentVersionID, waiter.ProfileFingerprint)
				line, err = json.Marshal(waiter, json.Deterministic(true))
				require.NoError(t, err)
			}
		}
		malformed.Write(line)
		malformed.WriteByte('\n')
	}

	restored := newTestStore(t)
	err = restored.ImportMetadata(t.Context(), bytes.NewReader(malformed.Bytes()))
	require.ErrorContains(t, err,
		`role "normalized_evidence" deterministically produces 1 artifacts outside [2,2]`)
}

func TestRenditionJobMetadataRestoreRejectsUnsafeFreshProviderReset(t *testing.T) {
	t.Parallel()
	s, versions := newRenditionCatalogFixture(t)
	profile := catalogProcessingProfile(t, false)
	request := renditionJobTestRequest(versions[0], profile)
	grantRenditionJobConsent(t, s, request)
	job, waiter, err := s.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	now := time.Now().UTC().Add(time.Second)
	claim, err := s.ClaimRenditionJob(
		t.Context(), job.ID, "worker:metadata-reset", now, time.Minute)
	require.NoError(t, err)
	_, err = s.BeginRenditionProvider(
		t.Context(), claim, waiter.ID, now.Add(time.Second), renditionJobTestSnapshot(request))
	require.NoError(t, err)
	require.NoError(t, s.MarkRenditionJobOperatorRequired(
		t.Context(), claim, now.Add(2*time.Second)))

	var exported bytes.Buffer
	require.NoError(t, s.ExportMetadata(t.Context(), &exported))
	var malformed bytes.Buffer
	for line := range bytes.SplitSeq(bytes.TrimSpace(exported.Bytes()), []byte{'\n'}) {
		var record metadataRenditionJob
		if err := json.Unmarshal(line, &record); err == nil && record.Type == metadataRenditionJobType {
			record.State = RenditionJobQueued
			record.ClaimOwner = nil
			record.LeaseExpiresAt = nil
			record.ProviderStarted = false
			record.ExecutionSnapshot = nil
			record.SelectedWaiterID = nil
			record.AuthorizationGrantID = nil
			record.AuthorizationIncarnationID = nil
			record.AuthorizationRevocationFence = nil
			record.FailureCode = nil
			line, err = json.Marshal(record, json.Deterministic(true))
			require.NoError(t, err)
		}
		malformed.Write(line)
		malformed.WriteByte('\n')
	}

	restored := newTestStore(t)
	err = restored.ImportMetadata(t.Context(), bytes.NewReader(malformed.Bytes()))
	require.ErrorContains(t, err, "provider phase cannot start a fresh submission after restore")
}

func TestRenditionJobMetadataRoundTripPreservesSealedDurableResumeAuthority(t *testing.T) {
	t.Parallel()
	s, versions := newRenditionCatalogFixture(t)
	profile := catalogProcessingProfile(t, false)
	request := renditionJobTestRequest(versions[0], profile)
	grantRenditionJobConsent(t, s, request)
	job, waiter, err := s.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	now := time.Now().UTC().Add(time.Second)
	claim, err := s.ClaimRenditionJob(
		t.Context(), job.ID, "worker:metadata-resume", now, time.Minute)
	require.NoError(t, err)
	snapshot := renditionJobTestSnapshot(request)
	_, err = s.BeginRenditionProvider(
		t.Context(), claim, waiter.ID, now.Add(time.Second), snapshot)
	require.NoError(t, err)
	require.NoError(t, s.CheckpointRenditionProvider(
		t.Context(), claim, "restored-provider-handle", now.Add(2*time.Second)))
	require.NoError(t, s.MarkRenditionJobRetry(
		t.Context(), claim, RenditionFailureTransient,
		now.Add(3*time.Second), now.Add(4*time.Second)))

	var exported bytes.Buffer
	require.NoError(t, s.ExportMetadata(t.Context(), &exported))
	restored := newTestStore(t)
	require.NoError(t, restored.ImportMetadata(
		t.Context(), bytes.NewReader(exported.Bytes())))
	_, _, err = restored.EnqueueRenditionJob(t.Context(), request)
	require.ErrorIs(t, err, ErrProcessingConsentRequired)
	restoredClaim, err := restored.ClaimRenditionJob(
		t.Context(), job.ID, "worker:restored-without-consent", now.Add(5*time.Second), time.Minute)
	require.NoError(t, err)
	_, err = restored.RenditionJobWorkByClaim(
		t.Context(), restoredClaim, now.Add(5*time.Second))
	require.ErrorIs(t, err, ErrProcessingConsentRequired)
	require.NoError(t, restored.MarkRenditionJobFailed(
		t.Context(), restoredClaim, RenditionFailureConsent, now.Add(6*time.Second)))

	grantRenditionJobConsent(t, restored, request)
	restoredJob, _, err := restored.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	assert.Equal(t, RenditionJobQueued, restoredJob.State)
	require.NoError(t, restored.ValidateMetadata(t.Context()))
	// Re-enqueue uses wall time; restore and validation may outlast the earlier
	// simulated timeline. Claim after both the re-enqueue and prior transitions.
	resumeAt := now.Add(7 * time.Second)
	if current := time.Now().UTC(); current.After(resumeAt) {
		resumeAt = current
	}
	restoredClaim, err = restored.ClaimRenditionJob(
		t.Context(), job.ID, "worker:restored-resume", resumeAt, time.Minute)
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

func checkRenditionJobNoHandleRetryKeepsAdmissionAuthority(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := seedRenditionCatalogVersions(t, s)
	profile := catalogProcessingProfile(t, false)
	request := renditionJobTestRequest(versions[0], profile)
	grantRenditionJobConsent(t, s, request)
	job, waiter, err := s.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	now := time.Now().UTC().Add(time.Second)
	claim, err := s.ClaimRenditionJob(
		t.Context(), job.ID, "worker:no-handle-retry", now, time.Minute)
	require.NoError(t, err)
	_, err = s.BeginRenditionProvider(
		t.Context(), claim, waiter.ID, now.Add(time.Second), renditionJobTestSnapshot(request))
	require.NoError(t, err)
	require.NoError(t, s.MarkRenditionJobRetry(
		t.Context(), claim, RenditionFailureTransient,
		now.Add(2*time.Second), now.Add(3*time.Second)))

	current, err := s.RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, RenditionJobRetryWait, current.State)
	assert.Equal(t, RenditionPhaseQueued, current.Phase)
	var selected, grant, incarnation, snapshot sql.NullString
	var fence sql.NullInt64
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT selected_waiter_id,authorization_grant_id,
		authorization_incarnation_id,authorization_revocation_fence,execution_snapshot_json
		FROM rendition_jobs WHERE job_id=$1`, job.ID).Scan(
		&selected, &grant, &incarnation, &fence, &snapshot))
	assert.False(t, selected.Valid)
	assert.False(t, grant.Valid)
	assert.False(t, incarnation.Valid)
	assert.False(t, fence.Valid)
	assert.False(t, snapshot.Valid)

	_, err = s.RevokeConsent(t.Context(), ProcessingConsentRevocationRequest{
		Principal: request.Authorization.Principal, Scope: request.Authorization.Scope,
	})
	require.NoError(t, err)
	grantRenditionJobConsent(t, s, request)
	freshClaim, err := s.ClaimRenditionJob(
		t.Context(), job.ID, "worker:fresh-authority", now.Add(3*time.Second), time.Minute)
	require.NoError(t, err)
	work, err := s.RenditionJobWorkByClaim(
		t.Context(), freshClaim, now.Add(3*time.Second))
	require.ErrorIs(t, err, ErrProcessingConsentRequired)
	require.Empty(t, work.Waiter.ID)
}

func TestRenditionJobMetadataRoundTripPreservesActiveStagedBuildRoot(t *testing.T) {
	t.Parallel()
	s, versions := newRenditionCatalogFixture(t)
	profile := catalogProcessingProfile(t, false)
	request := renditionJobTestRequest(versions[0], profile)
	grantRenditionJobConsent(t, s, request)
	job, waiter, err := s.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	now := time.Now().UTC().Add(time.Second)
	claim, err := s.ClaimRenditionJob(
		t.Context(), job.ID, "worker:metadata-staged-root", now, time.Minute)
	require.NoError(t, err)
	_, err = s.BeginRenditionProvider(t.Context(), claim, waiter.ID,
		now.Add(time.Second), renditionJobTestSnapshot(request))
	require.NoError(t, err)
	build := catalogRenditionBuild(s, profile)
	build.ID = job.ID
	require.NoError(t, s.StageRenditionJobBuild(
		t.Context(), claim, build, now.Add(2*time.Second)))

	var exported bytes.Buffer
	require.NoError(t, s.ExportMetadata(t.Context(), &exported))
	restored := newTestStore(t)
	require.NoError(t, restored.ImportMetadata(
		t.Context(), bytes.NewReader(exported.Bytes())))
	restoredJob, err := restored.RenditionJobByID(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Equal(t, RenditionJobRunning, restoredJob.State)
	assert.Equal(t, RenditionPhaseBuildStaged, restoredJob.Phase)
	plan, err := restored.DerivativeGCPlan(t.Context())
	require.NoError(t, err)
	for _, candidate := range plan.Builds {
		assert.NotEqual(t, job.ID, candidate.BuildID,
			"restored epoch-fenced job roots keep staged immutable work live")
	}

	restoredClaim, err := restored.ClaimRenditionJob(
		t.Context(), job.ID, "worker:restored-staged-no-consent", now.Add(2*time.Minute), time.Minute)
	require.NoError(t, err)
	_, err = restored.RenditionJobWorkByClaim(
		t.Context(), restoredClaim, now.Add(2*time.Minute))
	require.ErrorIs(t, err, ErrProcessingConsentRequired,
		"restored staged work must reacquire consent before local publication")
	require.NoError(t, restored.MarkRenditionJobFailed(
		t.Context(), restoredClaim, RenditionFailureConsent, now.Add(2*time.Minute+time.Second)))
	grantRenditionJobConsent(t, restored, request)
	restoredJob, _, err = restored.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	assert.Equal(t, RenditionJobQueued, restoredJob.State)
	assert.Equal(t, RenditionPhaseBuildStaged, restoredJob.Phase)
	rescuedClaim, err := restored.ClaimRenditionJob(
		t.Context(), job.ID, "worker:restored-staged-consented",
		now.Add(2*time.Minute+2*time.Second), time.Minute)
	require.NoError(t, err)
	_, err = restored.RenditionJobWorkByClaim(
		t.Context(), rescuedClaim, now.Add(2*time.Minute+2*time.Second))
	require.NoError(t, err)
	_, err = restored.StageRenditionJobGeneration(
		t.Context(), rescuedClaim, testSHA256([]byte("restored-staged-generation")),
		now.Add(2*time.Minute+3*time.Second))
	require.NoError(t, err)
	publication, err := restored.PublishRenditionJob(
		t.Context(), rescuedClaim, now.Add(2*time.Minute+4*time.Second))
	require.NoError(t, err)
	assert.Equal(t, 1, publication.PublishedWaiterCount)
}

func TestRenditionJobMetadataRestoreRejectsMissingOrMisdirectedJobRoots(t *testing.T) {
	t.Parallel()
	s, versions := newRenditionCatalogFixture(t)
	profile := catalogProcessingProfile(t, false)
	request := renditionJobTestRequest(versions[0], profile)
	grantRenditionJobConsent(t, s, request)
	job, waiter, err := s.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	now := time.Now().UTC().Add(time.Second)
	claim, err := s.ClaimRenditionJob(
		t.Context(), job.ID, "worker:metadata-root-validation", now, time.Minute)
	require.NoError(t, err)
	_, err = s.BeginRenditionProvider(
		t.Context(), claim, waiter.ID, now.Add(time.Second), renditionJobTestSnapshot(request))
	require.NoError(t, err)
	build := catalogRenditionBuild(s, profile)
	build.ID = job.ID
	require.NoError(t, s.StageRenditionJobBuild(
		t.Context(), claim, build, now.Add(2*time.Second)))
	jobGenerationID := testSHA256([]byte("metadata-job-generation"))
	_, err = s.StageRenditionJobGeneration(
		t.Context(), claim, jobGenerationID, now.Add(3*time.Second))
	require.NoError(t, err)
	otherGenerationID := testSHA256([]byte("metadata-other-generation"))
	_, err = s.StageLexicalGeneration(t.Context(), otherGenerationID)
	require.NoError(t, err)
	require.NoError(t, s.PutCurrentRenditionRoot(t.Context(), CurrentRenditionRoot{
		ID: "retained-other-generation", Kind: RenditionRootRetention,
		TargetKind: RenditionRootLexicalGeneration, TargetID: otherGenerationID,
		FencingToken: 1, RecordedAt: now.Add(4 * time.Second).Format(timestampLayout),
	}))

	var exported bytes.Buffer
	require.NoError(t, s.ExportMetadata(t.Context(), &exported))
	tests := []struct {
		name      string
		rootID    string
		replace   string
		wantError string
	}{
		{
			name: "missing build root", rootID: renditionJobRootID("build", job.ID),
			wantError: "staged build root is missing",
		},
		{
			name: "missing generation root", rootID: renditionJobRootID("generation", job.ID),
			wantError: "staged generation root is missing",
		},
		{
			name:   "generation root targets another generation",
			rootID: renditionJobRootID("generation", job.ID), replace: otherGenerationID,
			wantError: "does not match the job lexical generation",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var malformed bytes.Buffer
			for line := range bytes.SplitSeq(bytes.TrimSpace(exported.Bytes()), []byte{'\n'}) {
				var root metadataCurrentRenditionRoot
				if err := json.Unmarshal(line, &root); err == nil &&
					root.Type == metadataCurrentRenditionRootType && root.ID == test.rootID {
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
			restored := newTestStore(t)
			err := restored.ImportMetadata(
				t.Context(), bytes.NewReader(malformed.Bytes()))
			require.ErrorContains(t, err, test.wantError)
		})
	}
}

func checkReopenableStagedFailureRetainsBuildAcrossDerivativeSweep(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := seedRenditionCatalogVersions(t, s)
	ctx := t.Context()
	profile := catalogProcessingProfile(t, false)
	request := renditionJobTestRequest(versions[0], profile)
	grantRenditionJobConsent(t, s, request)
	job, waiter, err := s.EnqueueRenditionJob(ctx, request)
	require.NoError(t, err)
	now := time.Now().UTC().Add(time.Second)
	claim, err := s.ClaimRenditionJob(ctx, job.ID, "worker:reopenable-staged", now, time.Minute)
	require.NoError(t, err)
	_, err = s.BeginRenditionProvider(ctx, claim, waiter.ID,
		now.Add(time.Second), renditionJobTestSnapshot(request))
	require.NoError(t, err)
	build := catalogRenditionBuild(s, profile)
	build.ID = job.ID
	require.NoError(t, s.StageRenditionJobBuild(ctx, claim, build, now.Add(2*time.Second)))
	require.NoError(t, s.MarkRenditionJobFailed(
		ctx, claim, RenditionFailureConsent, now.Add(3*time.Second)))

	report, err := s.PurgeDerivatives(ctx, PurgeRequest{})
	require.NoError(t, err)
	assert.Zero(t, report.RemovedBuilds)
	_, err = loadRenditionBuild(ctx, s.db, job.ID)
	require.NoError(t, err)
	checkRetentionMetadata(t, s)

	reopened, _, err := s.EnqueueRenditionJob(ctx, request)
	require.NoError(t, err)
	assert.Equal(t, RenditionJobQueued, reopened.State)
	assert.Equal(t, RenditionPhaseBuildStaged, reopened.Phase)
}

func TestRenditionJobStagedBuildRootSurvivesLeaseExpiryUntilTerminalState(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := newTestStore(t)
		versions := seedRenditionCatalogVersions(t, s)
		profile := catalogProcessingProfile(t, false)
		request := renditionJobTestRequest(versions[0], profile)
		grantRenditionJobConsent(t, s, request)
		job, waiter, err := s.EnqueueRenditionJob(t.Context(), request)
		require.NoError(t, err)
		started := time.Now().UTC()
		claim, err := s.ClaimRenditionJob(
			t.Context(), job.ID, "worker:crash-before-reclaim", started, time.Second)
		require.NoError(t, err)
		_, err = s.BeginRenditionProvider(t.Context(), claim, waiter.ID,
			started.Add(100*time.Millisecond), renditionJobTestSnapshot(request))
		require.NoError(t, err)
		build := catalogRenditionBuild(s, profile)
		build.ID = job.ID
		require.NoError(t, s.StageRenditionJobBuild(
			t.Context(), claim, build, started.Add(200*time.Millisecond)))
		time.Sleep(1100 * time.Millisecond)

		plan, err := s.DerivativeGCPlan(t.Context())
		require.NoError(t, err)
		assert.Empty(t, plan.Builds, "durable staged work must survive an expired worker lease")
		require.NoError(t, s.MarkRenditionJobFailed(
			t.Context(), claim, RenditionFailureTerminal, started.Add(300*time.Millisecond)))
		plan, err = s.DerivativeGCPlan(t.Context())
		require.NoError(t, err)
		require.Len(t, plan.Builds, 1)
		assert.Equal(t, job.ID, plan.Builds[0].BuildID)
	})
}

func checkRenditionJobStagingIsIdempotentWithinOneClaim(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := seedRenditionCatalogVersions(t, s)
	profile := catalogProcessingProfile(t, false)
	request := renditionJobTestRequest(versions[0], profile)
	grantRenditionJobConsent(t, s, request)
	job, waiter, err := s.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	now := time.Now().UTC().Add(time.Second)
	claim, err := s.ClaimRenditionJob(t.Context(), job.ID, "worker:idempotent-stage", now, time.Minute)
	require.NoError(t, err)
	_, err = s.BeginRenditionProvider(t.Context(), claim, waiter.ID,
		now.Add(time.Second), renditionJobTestSnapshot(request))
	require.NoError(t, err)
	build := catalogRenditionBuild(s, profile)
	build.ID = job.ID
	require.NoError(t, s.StageRenditionJobBuild(
		t.Context(), claim, build, now.Add(2*time.Second)))
	require.NoError(t, s.StageRenditionJobBuild(
		t.Context(), claim, build, now.Add(3*time.Second)))
	generationID := testSHA256([]byte("idempotent-job-generation"))
	_, err = s.StageRenditionJobGeneration(
		t.Context(), claim, generationID, now.Add(4*time.Second))
	require.NoError(t, err)
	_, err = s.StageRenditionJobGeneration(
		t.Context(), claim, generationID, now.Add(5*time.Second))
	require.NoError(t, err)
}

func TestRenditionJobProviderFenceRechecksConsentAndSource(t *testing.T) {
	t.Parallel()
	t.Run("consent revocation", func(t *testing.T) {
		s, versions := newRenditionCatalogFixture(t)
		profile := catalogProcessingProfile(t, false)
		request := renditionJobTestRequest(versions[0], profile)
		grantRenditionJobConsent(t, s, request)
		job, waiter, err := s.EnqueueRenditionJob(t.Context(), request)
		require.NoError(t, err)
		now := time.Now().UTC().Add(time.Second)
		claim, err := s.ClaimRenditionJob(t.Context(), job.ID, "worker-a", now, time.Minute)
		require.NoError(t, err)

		_, err = s.RevokeConsent(t.Context(), ProcessingConsentRevocationRequest{
			Principal: request.Authorization.Principal, Scope: request.Authorization.Scope,
		})
		require.NoError(t, err)
		_, err = s.BeginRenditionProvider(t.Context(), claim, waiter.ID,
			now.Add(time.Second), renditionJobTestSnapshot(request))
		require.ErrorIs(t, err, ErrProcessingConsentRevoked)
	})

	t.Run("source drift", func(t *testing.T) {
		s, versions := newRenditionCatalogFixture(t)
		profile := catalogProcessingProfile(t, false)
		request := renditionJobTestRequest(versions[0], profile)
		grantRenditionJobConsent(t, s, request)
		job, waiter, err := s.EnqueueRenditionJob(t.Context(), request)
		require.NoError(t, err)
		now := time.Now().UTC().Add(time.Second)
		claim, err := s.ClaimRenditionJob(t.Context(), job.ID, "worker-a", now, time.Minute)
		require.NoError(t, err)
		driftedHash := testSHA256([]byte("synthetic drifted authority"))
		require.NoError(t, s.withStorageTx(t.Context(), func(tx *sql.Tx) error {
			if err := s.EnsureBlobTx(t.Context(), tx, driftedHash, 20); err != nil {
				return err
			}
			_, err := tx.ExecContext(t.Context(),
				`UPDATE content_versions SET blob_hash=? WHERE version_id=?`, driftedHash, versions[0])
			return err
		}))
		_, err = s.BeginRenditionProvider(t.Context(), claim, waiter.ID,
			now.Add(time.Second), renditionJobTestSnapshot(request))
		require.ErrorContains(t, err, "source or profile authority drifted")
	})
}

func renditionJobTestRequest(
	versionID string, profile ProcessingProfileRecord,
) RenditionJobRequest {
	return RenditionJobRequest{
		ContentVersionID:       versionID,
		Profile:                profile,
		CapturedArtifactPolicy: []byte(catalogCapturedPolicy),
		ExecutionIdentity:      renditionJobTestExecutionIdentity(profile),
		Authorization: ProviderOperationAuthorizationRequest{
			Principal: "operator:synthetic", Scope: "document-processing",
			ProfileFingerprint:    profile.Fingerprint,
			DisclosureFingerprint: profile.RenditionDisclosureFingerprint,
			InputClasses:          []string{"original_file"},
			RetainedArtifactClasses: []string{
				"normalized_evidence", "sanitized_markdown", "structured_evidence",
			},
		},
	}
}

func renditionJobTestExecutionIdentity(
	profile ProcessingProfileRecord,
) document.RenditionExecutionIdentityV1 {
	metadata := document.AuthorizedUploadMetadata{
		Filename: "source.pdf", MediaFamily: "pdf", MediaType: "application/pdf",
		ByteLength: 20, SHA256: catalogSourceHash,
		CapabilityRecordChecksum: testSHA256([]byte("execution-capability")),
		ProviderMetadataChecksum: testSHA256([]byte("execution-provider-metadata")),
		InputKind:                document.RenditionInputOriginalFile,
	}
	authorization := document.RenditionAuthorization{
		ProviderID: "synthetic-rendition", DescriptorFingerprint: fakeHash("a3"),
		PolicyFingerprint:           testSHA256([]byte("execution-policy")),
		RenditionRequestFingerprint: profile.RenditionRequestFingerprint,
		SourceSHA256:                catalogSourceHash, SourceBytes: 20,
		CapabilityRecordChecksum: metadata.CapabilityRecordChecksum,
		ProviderMetadataChecksum: metadata.ProviderMetadataChecksum,
		MediaFamily:              metadata.MediaFamily, MediaType: metadata.MediaType,
		InputKind:            metadata.InputKind,
		AllowedArtifactRoles: []document.EvidenceArtifactRole{document.EvidenceArtifactStructured},
		MaxArtifacts:         1, MaxArtifactBytes: 1 << 20, MaxTotalResultBytes: 1 << 20,
		AuthorizedAt: "2026-08-25T00:00:00.000000000Z",
		ExpiresAt:    "2026-08-25T00:10:00.000000000Z",
	}
	evidence, err := document.NewEvidencePolicy(100_000)
	if err != nil {
		panic(err)
	}
	rendition, err := document.NewRenditionPolicy(document.RenditionLimits{
		MaxDocumentChars: 100_000, MaxUnitRunes: 1000, MaxSegmentRunes: 100,
	})
	if err != nil {
		panic(err)
	}
	identity, err := document.NewRenditionExecutionIdentityV1(
		metadata, authorization, evidence, rendition)
	if err != nil {
		panic(err)
	}
	return identity
}

func renditionJobTestSnapshot(
	request RenditionJobRequest,
) document.RenditionExecutionSnapshotV1 {
	identity := request.ExecutionIdentity.Authorization
	authorization := document.RenditionAuthorization{
		ProviderID: identity.ProviderID, DescriptorFingerprint: identity.DescriptorFingerprint,
		PolicyFingerprint:           identity.PolicyFingerprint,
		RenditionRequestFingerprint: identity.RenditionRequestFingerprint,
		SourceSHA256:                identity.SourceSHA256, SourceBytes: identity.SourceBytes,
		CapabilityRecordChecksum: identity.CapabilityRecordChecksum,
		ProviderMetadataChecksum: identity.ProviderMetadataChecksum,
		MediaFamily:              identity.MediaFamily, MediaType: identity.MediaType,
		InputKind:                identity.InputKind,
		DiscloseFilename:         identity.DiscloseFilename,
		AllowedArtifactRoles:     append([]document.EvidenceArtifactRole(nil), identity.AllowedArtifactRoles...),
		MaxProviderMarkdownBytes: identity.MaxProviderMarkdownBytes,
		MaxArtifactBytes:         identity.MaxArtifactBytes, MaxArtifacts: identity.MaxArtifacts,
		MaxTotalResultBytes: identity.MaxTotalResultBytes,
		AuthorizedAt:        "2026-08-25T00:00:00.000000000Z",
		ExpiresAt:           "2026-08-25T00:10:00.000000000Z",
	}
	snapshot, err := document.NewRenditionExecutionSnapshotV1(
		request.ExecutionIdentity, authorization)
	if err != nil {
		panic(err)
	}
	return snapshot
}

func grantRenditionJobConsent(t *testing.T, s *Store, request RenditionJobRequest) {
	t.Helper()
	_, err := s.GrantConsent(t.Context(), grantRequestForAuthorization(request.Authorization, nil))
	require.NoError(t, err)
}

func checkPublishRenditionJobAtomicallyActivatesAuthorizedWaiters(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := seedRenditionCatalogVersions(t, s)
	baseProfile := catalogProcessingProfile(t, false)
	embeddingProfile := catalogProcessingProfile(t, true)
	firstRequest := renditionJobTestRequest(versions[0], baseProfile)
	secondRequest := renditionJobTestRequest(versions[1], embeddingProfile)
	secondRequest.Authorization.Principal = "operator:second"
	grantRenditionJobConsent(t, s, firstRequest)
	grantRenditionJobConsent(t, s, secondRequest)
	job, firstWaiter, err := s.EnqueueRenditionJob(t.Context(), firstRequest)
	require.NoError(t, err)
	_, secondWaiter, err := s.EnqueueRenditionJob(t.Context(), secondRequest)
	require.NoError(t, err)
	now := time.Now().UTC().Add(time.Second)
	claim, err := s.ClaimRenditionJob(t.Context(), job.ID, "worker-a", now, time.Minute)
	require.NoError(t, err)
	_, err = s.BeginRenditionProvider(t.Context(), claim, firstWaiter.ID,
		now.Add(time.Second), renditionJobTestSnapshot(firstRequest))
	require.NoError(t, err)

	build := catalogRenditionBuild(s, baseProfile)
	build.ID = job.ID
	require.NoError(t, s.StageRenditionJobBuild(
		t.Context(), claim, build, now.Add(2*time.Second)))
	generationID := testSHA256([]byte("rendition-job-generation"))
	_, err = s.StageRenditionJobGeneration(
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
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT selected_waiter_id,authorization_grant_id,
		authorization_incarnation_id,authorization_revocation_fence
		FROM rendition_jobs WHERE job_id=$1`, job.ID).Scan(
		&selected, &grant, &incarnation, &revocationFence))
	assert.False(t, selected.Valid)
	assert.False(t, grant.Valid)
	assert.False(t, incarnation.Valid)
	assert.False(t, revocationFence.Valid)
}

func checkPublishRenditionJobFencesLeaseTheft(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := seedRenditionCatalogVersions(t, s)
	profile := catalogProcessingProfile(t, false)
	request := renditionJobTestRequest(versions[0], profile)
	grantRenditionJobConsent(t, s, request)
	job, waiter, err := s.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	now := time.Now().UTC().Add(time.Second)
	staleClaim, err := s.ClaimRenditionJob(t.Context(), job.ID, "worker-a", now, 5*time.Second)
	require.NoError(t, err)
	_, err = s.BeginRenditionProvider(t.Context(), staleClaim, waiter.ID,
		now.Add(time.Second), renditionJobTestSnapshot(request))
	require.NoError(t, err)
	build := catalogRenditionBuild(s, profile)
	build.ID = job.ID
	require.NoError(t, s.StageRenditionJobBuild(
		t.Context(), staleClaim, build, now.Add(2*time.Second)))
	_, err = s.StageRenditionJobGeneration(
		t.Context(), staleClaim, testSHA256([]byte("lease-theft-generation")),
		now.Add(3*time.Second))
	require.NoError(t, err)

	winningClaim, err := s.ClaimRenditionJob(
		t.Context(), job.ID, "worker-b", now.Add(6*time.Second), time.Minute)
	require.NoError(t, err)
	_, err = s.PublishRenditionJob(t.Context(), staleClaim, now.Add(7*time.Second))
	require.ErrorIs(t, err, ErrRenditionJobFenced)
	_, err = s.ActiveRendition(t.Context(), versions[0], profile.Fingerprint)
	require.ErrorIs(t, err, ErrNotFound)

	_, err = s.PublishRenditionJob(t.Context(), winningClaim, now.Add(7*time.Second))
	require.NoError(t, err)
	_, err = s.ActiveRendition(t.Context(), versions[0], profile.Fingerprint)
	require.NoError(t, err)
}

func checkRenditionJobPublishesCurrentLexicalGenerationWithoutRepeatingEgress(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := seedRenditionCatalogVersions(t, s)
	profile := catalogProcessingProfile(t, false)
	firstRequest := renditionJobTestRequest(versions[0], profile)
	secondRequest := renditionJobTestRequest(versions[1], profile)
	secondRequest.Authorization.Principal = "operator:concurrent-publication"
	secondPolicy := []byte(`{"roles":[{"max_count":2,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"},{"max_count":1,"min_count":0,"role":"structured_evidence"}],"version":1}`)
	secondRequest.CapturedArtifactPolicy = secondPolicy
	grantRenditionJobConsent(t, s, firstRequest)
	grantRenditionJobConsent(t, s, secondRequest)
	firstJob, firstWaiter, err := s.EnqueueRenditionJob(t.Context(), firstRequest)
	require.NoError(t, err)
	secondJob, secondWaiter, err := s.EnqueueRenditionJob(t.Context(), secondRequest)
	require.NoError(t, err)
	require.NotEqual(t, firstJob.ID, secondJob.ID)
	now := time.Now().UTC().Add(time.Second)
	firstClaim, err := s.ClaimRenditionJob(
		t.Context(), firstJob.ID, "worker:first-generation", now, time.Minute)
	require.NoError(t, err)
	secondClaim, err := s.ClaimRenditionJob(
		t.Context(), secondJob.ID, "worker:second-generation", now, time.Minute)
	require.NoError(t, err)
	_, err = s.BeginRenditionProvider(
		t.Context(), firstClaim, firstWaiter.ID, now.Add(time.Second),
		renditionJobTestSnapshot(firstRequest))
	require.NoError(t, err)
	_, err = s.BeginRenditionProvider(
		t.Context(), secondClaim, secondWaiter.ID, now.Add(time.Second),
		renditionJobTestSnapshot(secondRequest))
	require.NoError(t, err)
	firstBuild := catalogRenditionBuild(s, profile)
	firstBuild.ID = firstJob.ID
	require.NoError(t, s.StageRenditionJobBuild(
		t.Context(), firstClaim, firstBuild, now.Add(2*time.Second)))
	firstGenerationID := testSHA256([]byte("concurrent-first-generation"))
	_, err = s.StageRenditionJobGeneration(
		t.Context(), firstClaim, firstGenerationID, now.Add(3*time.Second))
	require.NoError(t, err)

	secondBuild := cloneCatalogBuild(firstBuild)
	secondBuild.ID = secondJob.ID
	secondBuild.CapturedArtifactPolicy = secondPolicy
	secondBuild.CapturedArtifactPolicyFingerprint = testSHA256(secondPolicy)
	require.NoError(t, s.StageRenditionJobBuild(
		t.Context(), secondClaim, secondBuild, now.Add(2*time.Second)))
	secondGenerationID := testSHA256([]byte("concurrent-second-generation"))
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
	assert.Equal(t, RenditionJobCompleted, completed.State)
	assert.Equal(t, 1, completed.ProviderAttempts)
}

// A completed job remembers the generation it published, but that record
// must not keep the generation alive once the head moves on. Otherwise every
// publication leaves one more generation behind and the next head flip
// rechecks all of them.
func checkRenditionJobPublicationCollectsSupersededGenerations(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := seedRenditionCatalogVersions(t, s)
	profile := catalogProcessingProfile(t, false)
	now := time.Now().UTC().Add(time.Second)
	const publications = 4
	for index := range publications {
		request := renditionJobTestRequest(versions[index%len(versions)], profile)
		request.Authorization.Principal = "operator:publication-" + strconv.Itoa(index)
		// A distinct captured policy gives each publication its own job and build.
		policy := []byte(`{"roles":[{"max_count":` + strconv.Itoa(index+1) +
			`,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"},{"max_count":1,"min_count":0,"role":"structured_evidence"}],"version":1}`)
		request.CapturedArtifactPolicy = policy
		grantRenditionJobConsent(t, s, request)
		job, waiter, err := s.EnqueueRenditionJob(t.Context(), request)
		require.NoError(t, err)
		at := now.Add(time.Duration(index) * time.Minute)
		claim, err := s.ClaimRenditionJob(t.Context(), job.ID, "worker:collect", at, time.Minute)
		require.NoError(t, err)
		_, err = s.BeginRenditionProvider(t.Context(), claim, waiter.ID,
			at.Add(time.Second), renditionJobTestSnapshot(request))
		require.NoError(t, err)
		build := catalogRenditionBuild(s, profile)
		build.ID = job.ID
		build.CapturedArtifactPolicy = policy
		build.CapturedArtifactPolicyFingerprint = testSHA256(policy)
		require.NoError(t, s.StageRenditionJobBuild(t.Context(), claim, build, at.Add(2*time.Second)))
		_, err = s.PublishRenditionJob(t.Context(), claim, at.Add(3*time.Second))
		require.NoError(t, err)
	}

	head, err := s.ActiveLexicalGeneration(t.Context())
	require.NoError(t, err)
	assert.Equal(t, publications, head.BuildCount)
	var generations, superseded, streamBuilds, jobReferences int
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT
		(SELECT COUNT(*) FROM rendition_lexical_generations),
		(SELECT COUNT(*) FROM rendition_lexical_superseded),
		(SELECT COUNT(*) FROM rendition_lexical_stream_builds),
		(SELECT COUNT(*) FROM rendition_jobs
		 WHERE lexical_generation_id IS NOT NULL AND lexical_generation_id<>$1)`, head.ID,
	).Scan(&generations, &superseded, &streamBuilds, &jobReferences))
	assert.Equal(t, []int{1, 0, publications, 0},
		[]int{generations, superseded, streamBuilds, jobReferences},
		"only the head survives, membership stays one row per build, and completed jobs name no collected generation")

	var exported bytes.Buffer
	require.NoError(t, s.ExportMetadata(t.Context(), &exported))
	restored := newTestStore(t)
	require.NoError(t, restored.ImportMetadata(t.Context(), bytes.NewReader(exported.Bytes())),
		"collected generations leave no dangling job reference behind")
}

func checkPublishRenditionJobRejectsRevokedEgressAndPreservesPreviousHead(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := seedRenditionCatalogVersions(t, s)
	profile := catalogProcessingProfile(t, false)
	oldBuild := catalogRenditionBuild(s, profile)
	oldAttachment := RenditionAttachmentRecord{
		ID: catalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: oldBuild.ID, Profile: profile, AttachedAt: nowRFC3339(),
	}
	require.NoError(t, s.StageRenditionBuild(t.Context(), oldBuild))
	oldGeneration, err := s.StageLexicalGeneration(t.Context(), testSHA256([]byte("old-generation")))
	require.NoError(t, err)
	require.NoError(t, s.PublishRenditionAndLexicalHeads(t.Context(), oldAttachment,
		RenditionHeadRecord{ContentVersionID: versions[0],
			ProcessingProfileFingerprint: profile.Fingerprint,
			AttachmentID:                 oldAttachment.ID, PublishedAt: nowRFC3339()}, oldGeneration.ID))

	policy := []byte(`{"roles":[{"max_count":2,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"},{"max_count":1,"min_count":0,"role":"structured_evidence"}],"version":1}`)
	request := renditionJobTestRequest(versions[0], profile)
	request.CapturedArtifactPolicy = policy
	grantRenditionJobConsent(t, s, request)
	job, waiter, err := s.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	now := time.Now().UTC().Add(time.Second)
	claim, err := s.ClaimRenditionJob(t.Context(), job.ID, "worker-a", now, time.Minute)
	require.NoError(t, err)
	_, err = s.BeginRenditionProvider(t.Context(), claim, waiter.ID,
		now.Add(time.Second), renditionJobTestSnapshot(request))
	require.NoError(t, err)
	_, err = s.RevokeConsent(t.Context(), ProcessingConsentRevocationRequest{
		Principal: request.Authorization.Principal, Scope: request.Authorization.Scope,
	})
	require.NoError(t, err)

	newBuild := cloneCatalogBuild(oldBuild)
	newBuild.ID = job.ID
	newBuild.CapturedArtifactPolicy = policy
	newBuild.CapturedArtifactPolicyFingerprint = testSHA256(policy)
	require.NoError(t, s.StageRenditionJobBuild(
		t.Context(), claim, newBuild, now.Add(2*time.Second)))
	_, err = s.StageRenditionJobGeneration(
		t.Context(), claim, testSHA256([]byte("new-generation")), now.Add(3*time.Second))
	require.NoError(t, err)

	_, err = s.PublishRenditionJob(t.Context(), claim, now.Add(4*time.Second))
	require.ErrorIs(t, err, ErrProcessingConsentRevoked)
	active, err := s.ActiveRendition(t.Context(), versions[0], profile.Fingerprint)
	require.NoError(t, err)
	assert.Equal(t, oldBuild.ID, active.Build.ID)
	lexical, err := s.ActiveLexicalGeneration(t.Context())
	require.NoError(t, err)
	assert.Equal(t, oldGeneration.ID, lexical.ID)
}

func TestPublishRenditionJobRejectsWaiterRetainedPolicyDrift(t *testing.T) {
	t.Parallel()
	s, versions := newRenditionCatalogFixture(t)
	profile := catalogProcessingProfile(t, false)
	request := renditionJobTestRequest(versions[0], profile)
	grantRenditionJobConsent(t, s, request)
	job, waiter, err := s.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	now := time.Now().UTC().Add(time.Second)
	claim, err := s.ClaimRenditionJob(t.Context(), job.ID, "worker:retained-policy", now, time.Minute)
	require.NoError(t, err)
	_, err = s.BeginRenditionProvider(t.Context(), claim, waiter.ID,
		now.Add(time.Second), renditionJobTestSnapshot(request))
	require.NoError(t, err)
	build := catalogRenditionBuild(s, profile)
	build.ID = job.ID
	require.NoError(t, s.StageRenditionJobBuild(
		t.Context(), claim, build, now.Add(2*time.Second)))
	_, err = s.StageRenditionJobGeneration(
		t.Context(), claim, testSHA256([]byte("retained-policy-generation")),
		now.Add(3*time.Second))
	require.NoError(t, err)
	_, err = s.db.ExecContext(t.Context(), `UPDATE rendition_job_waiters
		SET retained_classes_json='["normalized_evidence"]' WHERE waiter_id=?`, waiter.ID)
	require.NoError(t, err)

	_, err = s.PublishRenditionJob(t.Context(), claim, now.Add(4*time.Second))
	require.ErrorIs(t, err, ErrRenditionJobStaleAuthority)
}

func checkPublishRenditionJobAllowsDegradedActivationForRevokedWaiter(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := seedRenditionCatalogVersions(t, s)
	profile := catalogProcessingProfile(t, false)
	firstRequest := renditionJobTestRequest(versions[0], profile)
	secondRequest := renditionJobTestRequest(versions[1], profile)
	secondRequest.Authorization.Principal = "operator:revoked-waiter"
	grantRenditionJobConsent(t, s, firstRequest)
	grantRenditionJobConsent(t, s, secondRequest)
	job, firstWaiter, err := s.EnqueueRenditionJob(t.Context(), firstRequest)
	require.NoError(t, err)
	_, secondWaiter, err := s.EnqueueRenditionJob(t.Context(), secondRequest)
	require.NoError(t, err)
	now := time.Now().UTC().Add(time.Second)
	claim, err := s.ClaimRenditionJob(t.Context(), job.ID, "worker-a", now, time.Minute)
	require.NoError(t, err)
	_, err = s.BeginRenditionProvider(t.Context(), claim, firstWaiter.ID,
		now.Add(time.Second), renditionJobTestSnapshot(firstRequest))
	require.NoError(t, err)
	_, err = s.RevokeConsent(t.Context(), ProcessingConsentRevocationRequest{
		Principal: secondRequest.Authorization.Principal, Scope: secondRequest.Authorization.Scope,
	})
	require.NoError(t, err)
	build := catalogRenditionBuild(s, profile)
	build.ID = job.ID
	require.NoError(t, s.StageRenditionJobBuild(
		t.Context(), claim, build, now.Add(2*time.Second)))
	_, err = s.StageRenditionJobGeneration(
		t.Context(), claim, testSHA256([]byte("degraded-generation")), now.Add(3*time.Second))
	require.NoError(t, err)

	publication, err := s.PublishRenditionJob(t.Context(), claim, now.Add(4*time.Second))
	require.NoError(t, err)
	assert.Equal(t, 1, publication.PublishedWaiterCount)
	assert.Equal(t, 1, publication.RejectedWaiterCount)
	_, err = s.ActiveRendition(t.Context(), versions[0], profile.Fingerprint)
	require.NoError(t, err)
	_, err = s.ActiveRendition(t.Context(), versions[1], profile.Fingerprint)
	require.ErrorIs(t, err, ErrNotFound)
	publishedWaiter, err := s.RenditionJobWaiterByID(t.Context(), firstWaiter.ID)
	require.NoError(t, err)
	assert.Equal(t, "published", publishedWaiter.State)
	assert.Empty(t, publishedWaiter.FailureCode)
	rejectedWaiter, err := s.RenditionJobWaiterByID(t.Context(), secondWaiter.ID)
	require.NoError(t, err)
	assert.Equal(t, "rejected", rejectedWaiter.State)
	assert.Equal(t, RenditionFailureConsent, rejectedWaiter.FailureCode)
}

func TestPublishRenditionJobAllowsDegradedActivationForStaleWaiter(t *testing.T) {
	t.Parallel()
	s, versions := newRenditionCatalogFixture(t)
	profile := catalogProcessingProfile(t, false)
	firstRequest := renditionJobTestRequest(versions[0], profile)
	secondRequest := renditionJobTestRequest(versions[1], profile)
	secondRequest.Authorization.Principal = "operator:stale-waiter"
	grantRenditionJobConsent(t, s, firstRequest)
	grantRenditionJobConsent(t, s, secondRequest)
	job, firstWaiter, err := s.EnqueueRenditionJob(t.Context(), firstRequest)
	require.NoError(t, err)
	_, secondWaiter, err := s.EnqueueRenditionJob(t.Context(), secondRequest)
	require.NoError(t, err)
	now := time.Now().UTC().Add(time.Second)
	claim, err := s.ClaimRenditionJob(t.Context(), job.ID, "worker-a", now, time.Minute)
	require.NoError(t, err)
	_, err = s.BeginRenditionProvider(t.Context(), claim, firstWaiter.ID,
		now.Add(time.Second), renditionJobTestSnapshot(firstRequest))
	require.NoError(t, err)
	driftedHash := testSHA256([]byte("synthetic secondary waiter drift"))
	require.NoError(t, s.withStorageTx(t.Context(), func(tx *sql.Tx) error {
		if err := s.EnsureBlobTx(t.Context(), tx, driftedHash, 32); err != nil {
			return err
		}
		_, err := tx.ExecContext(t.Context(),
			`UPDATE content_versions SET blob_hash=? WHERE version_id=?`, driftedHash, versions[1])
		return err
	}))
	build := catalogRenditionBuild(s, profile)
	build.ID = job.ID
	require.NoError(t, s.StageRenditionJobBuild(
		t.Context(), claim, build, now.Add(2*time.Second)))
	_, err = s.StageRenditionJobGeneration(
		t.Context(), claim, testSHA256([]byte("stale-waiter-generation")), now.Add(3*time.Second))
	require.NoError(t, err)

	publication, err := s.PublishRenditionJob(t.Context(), claim, now.Add(4*time.Second))
	require.NoError(t, err)
	assert.Equal(t, 1, publication.PublishedWaiterCount)
	assert.Equal(t, 1, publication.RejectedWaiterCount)
	_, err = s.ActiveRendition(t.Context(), versions[0], profile.Fingerprint)
	require.NoError(t, err)
	_, err = s.ActiveRendition(t.Context(), versions[1], profile.Fingerprint)
	require.ErrorIs(t, err, ErrNotFound)
	publishedWaiter, err := s.RenditionJobWaiterByID(t.Context(), firstWaiter.ID)
	require.NoError(t, err)
	assert.Equal(t, "published", publishedWaiter.State)
	assert.Empty(t, publishedWaiter.FailureCode)
	rejectedWaiter, err := s.RenditionJobWaiterByID(t.Context(), secondWaiter.ID)
	require.NoError(t, err)
	assert.Equal(t, "rejected", rejectedWaiter.State)
	assert.Equal(t, RenditionFailureStaleAuthority, rejectedWaiter.FailureCode)
}

func checkRenditionJobFencesDisclosedFilenameAfterRename(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	for _, disclose := range []bool{false, true} {
		t.Run(map[bool]string{false: "hidden", true: "disclosed"}[disclose], func(t *testing.T) {
			s := open(t)
			versions := seedRenditionCatalogVersions(t, s)
			profile := catalogProcessingProfileWith(t, false, func(p *document.ProcessingProfileV1) { p.Rendition.DiscloseFilename = disclose })
			version, err := s.ContentVersionByID(t.Context(), versions[0])
			require.NoError(t, err)
			node, err := s.NodeByID(t.Context(), version.NodeID)
			require.NoError(t, err)
			request := renditionJobTestRequest(version.ID, profile)
			if disclose {
				request.ExecutionIdentity.Authorization.DiscloseFilename = true
				request.ExecutionIdentity.Upload.Filename = node.Name
			}
			grantRenditionJobConsent(t, s, request)
			job, waiter, err := s.EnqueueRenditionJob(t.Context(), request)
			require.NoError(t, err)
			now := time.Now().UTC().Add(time.Second)
			claim, err := s.ClaimRenditionJob(t.Context(), job.ID, "rename-fence-test", now, time.Minute)
			require.NoError(t, err)
			_, err = s.RenditionJobWorkByClaim(t.Context(), claim, now)
			require.NoError(t, err)
			_, _, err = s.Move(t.Context(), node.ID, *node.ParentID, "renamed.pdf", UnconditionalRev)
			require.NoError(t, err)
			_, err = s.BeginRenditionProvider(t.Context(), claim, waiter.ID, now.Add(time.Second), renditionJobTestSnapshot(request))
			if disclose {
				require.ErrorIs(t, err, ErrRenditionJobStaleAuthority)
				rejected, err := s.RenditionJobWaiterByID(t.Context(), waiter.ID)
				require.NoError(t, err)
				require.Equal(t, "rejected", rejected.State)
				_, _, err = s.EnqueueRenditionJob(t.Context(), request)
				require.ErrorIs(t, err, ErrRenditionJobStaleAuthority)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func checkPublishRenditionJobPersistsRejectionsOnFailure(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	for _, mutation := range []string{"selected-trash", "selected-consent", "selected-regrant", "all-reopened"} {
		t.Run(mutation, func(t *testing.T) {
			ctx := t.Context()
			s := open(t)
			versions := seedRenditionCatalogVersions(t, s)
			profile := catalogProcessingProfile(t, false)
			first := renditionJobTestRequest(versions[0], profile)
			second := renditionJobTestRequest(versions[1], profile)
			second.Authorization.Principal = "operator:secondary"
			grantRenditionJobConsent(t, s, first)
			grantRenditionJobConsent(t, s, second)
			job, firstWaiter, err := s.EnqueueRenditionJob(ctx, first)
			require.NoError(t, err)
			_, secondWaiter, err := s.EnqueueRenditionJob(ctx, second)
			require.NoError(t, err)
			now := time.Now().UTC().Add(time.Second)
			claim, err := s.ClaimRenditionJob(ctx, job.ID, "publication-test", now, time.Minute)
			require.NoError(t, err)
			_, err = s.BeginRenditionProvider(ctx, claim, firstWaiter.ID, now.Add(time.Second), renditionJobTestSnapshot(first))
			require.NoError(t, err)
			build := catalogRenditionBuild(s, profile)
			build.ID = job.ID
			require.NoError(t, s.StageRenditionJobBuild(ctx, claim, build, now.Add(2*time.Second)))
			if mutation == "all-reopened" {
				_, err = s.StageRenditionJobGeneration(ctx, claim, testSHA256([]byte("initial-generation")), now.Add(3*time.Second))
				require.NoError(t, err)
				_, err = s.RevokeConsent(ctx, ProcessingConsentRevocationRequest{Principal: first.Authorization.Principal, Scope: first.Authorization.Scope})
				require.NoError(t, err)
				_, err = s.PublishRenditionJob(ctx, claim, now.Add(4*time.Second))
				require.ErrorIs(t, err, ErrProcessingConsentRevoked)
				require.NoError(t, s.MarkRenditionJobFailed(ctx, claim, RenditionFailureConsent, now.Add(5*time.Second)))
				grantRenditionJobConsent(t, s, first)
				_, _, err = s.EnqueueRenditionJob(ctx, first)
				require.NoError(t, err)
				now = now.Add(2 * time.Minute)
				claim, err = s.ClaimRenditionJob(ctx, job.ID, "reopened-publication-test", now, time.Minute)
				require.NoError(t, err)
				_, err = s.RenditionJobWorkByClaim(ctx, claim, now)
				require.NoError(t, err)
			}
			_, err = s.StageRenditionJobGeneration(ctx, claim, testSHA256([]byte("publication-generation")), now.Add(3*time.Second))
			require.NoError(t, err)
			wantErr, wantCode := ErrProcessingConsentRevoked, RenditionFailureConsent
			if mutation == "selected-trash" {
				version, err := s.ContentVersionByID(ctx, versions[0])
				require.NoError(t, err)
				_, _, err = s.Trash(ctx, version.NodeID, UnconditionalRev)
				require.NoError(t, err)
				wantErr, wantCode = ErrRenditionJobStaleAuthority, RenditionFailureStaleAuthority
			} else {
				_, err = s.RevokeConsent(ctx, ProcessingConsentRevocationRequest{Principal: first.Authorization.Principal, Scope: first.Authorization.Scope})
				require.NoError(t, err)
				if mutation == "selected-regrant" {
					grantRenditionJobConsent(t, s, first)
				}
				if mutation == "all-reopened" {
					version, err := s.ContentVersionByID(ctx, versions[1])
					require.NoError(t, err)
					_, _, err = s.Trash(ctx, version.NodeID, UnconditionalRev)
					require.NoError(t, err)
					wantErr = ErrProcessingConsentRequired
				}
			}
			_, err = s.PublishRenditionJob(ctx, claim, now.Add(4*time.Second))
			require.ErrorIs(t, err, wantErr)
			rejected, err := s.RenditionJobWaiterByID(ctx, firstWaiter.ID)
			require.NoError(t, err)
			require.Equal(t, "rejected", rejected.State)
			require.Equal(t, wantCode, rejected.FailureCode)
			other, err := s.RenditionJobWaiterByID(ctx, secondWaiter.ID)
			require.NoError(t, err)
			if mutation == "all-reopened" {
				require.Equal(t, "rejected", other.State)
				require.Equal(t, RenditionFailureStaleAuthority, other.FailureCode)
			} else {
				require.Equal(t, "waiting", other.State, "a valid request must remain available for a later authorized publication")
			}
			require.NoError(t, s.MarkRenditionJobFailed(ctx, claim, wantCode, now.Add(5*time.Second)))
			for _, version := range versions {
				_, err = s.ActiveRendition(ctx, version, profile.Fingerprint)
				require.ErrorIs(t, err, ErrNotFound, "failed publication must not change rendition heads")
			}
		})
	}
}

func checkRenditionPublicationPreservesLegacyText(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	ctx := t.Context()
	versions := seedRenditionCatalogVersions(t, s)
	legacyHash := testSHA256([]byte("before PDF"))
	legacy, err := s.CreateFile(ctx, s.RootID(), "before.txt", legacyHash, 10, "text/plain")
	require.NoError(t, err)
	require.NoError(t, s.RecordExtraction(ctx, ExtractionResult{BlobHash: legacyHash, Extractor: "plain-text", ExtractorVersion: 1, Status: ExtractionOK, Text: "beforequartz"}))
	profile := catalogProcessingProfile(t, false)
	request := renditionJobTestRequest(versions[0], profile)
	grantRenditionJobConsent(t, s, request)
	job, waiter, err := s.EnqueueRenditionJob(ctx, request)
	require.NoError(t, err)
	now := time.Now().UTC().Add(time.Second)
	claim, err := s.ClaimRenditionJob(ctx, job.ID, "worker:legacy-cutover", now, time.Minute)
	require.NoError(t, err)
	_, err = s.BeginRenditionProvider(ctx, claim, waiter.ID, now.Add(time.Second), renditionJobTestSnapshot(request))
	require.NoError(t, err)
	build := catalogRenditionBuild(s, profile)
	build.ID = job.ID
	require.NoError(t, s.StageRenditionJobBuild(ctx, claim, build, now.Add(2*time.Second)))
	_, err = s.PublishRenditionJob(ctx, claim, now.Add(3*time.Second))
	require.NoError(t, err)

	assertIndexed := func(version, term string) {
		t.Helper()
		var found bool
		err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM rendition_heads h
 JOIN rendition_attachments a ON a.attachment_id=h.attachment_id
 JOIN rendition_lexical_generation_builds gb ON gb.build_id=a.build_id
 JOIN rendition_lexical_heads lh ON lh.generation_id=gb.generation_id
 JOIN rendition_lexical_segments seg ON seg.build_id=a.build_id
 WHERE h.content_version_id=$1 AND seg.text=$2)`, version, term).Scan(&found)
		require.NoError(t, err)
		require.True(t, found)
		if s.postgresSchema == "" {
			hits, _, err := s.SearchPage(ctx, term, 10)
			require.NoError(t, err)
			require.Len(t, hits, 1)
		}
	}
	assertIndexed(legacy.CurrentVersionID, "beforequartz")
	laterHash := testSHA256([]byte("after PDF"))
	later, err := s.CreateFile(ctx, s.RootID(), "after.txt", laterHash, 9, "text/plain")
	require.NoError(t, err)
	require.NoError(t, s.RecordExtraction(ctx, ExtractionResult{BlobHash: laterHash, Extractor: "plain-text", ExtractorVersion: 1, Status: ExtractionOK, Text: "afterquartz"}))
	assertIndexed(later.CurrentVersionID, "afterquartz")
}
