package processingstore_test

import (
	"database/sql"
	"encoding/json/jsontext"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/storetest"
)

func TestRenditionCatalogSharesOneBuildAcrossVersionProfilesWithinVault(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	baseProfile := storetest.CatalogProcessingProfile(t, false)
	embeddingProfile := storetest.CatalogProcessingProfile(t, true)
	build := storetest.CatalogRenditionBuild(s, baseProfile)

	require.Equal(t, baseProfile.RenditionRequestFingerprint, embeddingProfile.RenditionRequestFingerprint)
	require.Equal(t, baseProfile.EvidenceLexicalFingerprint, embeddingProfile.EvidenceLexicalFingerprint)
	require.NotEqual(t, baseProfile.Fingerprint, embeddingProfile.Fingerprint,
		"an unrelated embedding binding must change the full profile only")
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))

	first := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(),
		ContentVersionID: versions[0], BuildID: build.ID, Profile: baseProfile,
		AttachedAt: "2026-08-22T10:00:00.000000000Z",
	}
	second := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentSecond, VaultID: s.VaultID(),
		ContentVersionID: versions[1], BuildID: build.ID, Profile: embeddingProfile,
		AttachedAt: "2026-08-22T10:01:00.000000000Z",
	}
	require.NoError(t, storetest.PublishRenditionForTest(
		t, s, first, "2026-08-22T10:02:00.000000000Z", storetest.FakeHash("c1"),
	))
	require.NoError(t, storetest.PublishRenditionForTest(
		t, s, second, "2026-08-22T10:03:00.000000000Z", storetest.FakeHash("c1"),
	))

	firstView, err := s.ActiveRendition(t.Context(), versions[0], baseProfile.Fingerprint)
	require.NoError(t, err)
	secondView, err := s.ActiveRendition(t.Context(), versions[1], embeddingProfile.Fingerprint)
	require.NoError(t, err)
	assert.Equal(t, build, firstView.Build)
	assert.Equal(t, build, secondView.Build)
	assert.Equal(t, first, firstView.Attachment)
	assert.Equal(t, second, secondView.Attachment)
	assert.Equal(t, storetest.CatalogBuildID, firstView.Build.ID)
	assert.Equal(t, storetest.CatalogBuildID, secondView.Build.ID)

	var buildCount, attachmentCount int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_builds`).Scan(&buildCount))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_attachments`).Scan(&attachmentCount))
	assert.Equal(t, 1, buildCount)
	assert.Equal(t, 2, attachmentCount)
}

func TestPersistedRenditionArtifactRoles(t *testing.T) {
	t.Parallel()
	want := []string{
		processingstore.CatalogArtifactNormalizedEvidence, processingstore.CatalogArtifactSanitizedMarkdown,
		string(document.EvidenceArtifactImage), string(document.EvidenceArtifactMarkdown),
		string(document.EvidenceArtifactStructured), string(document.EvidenceArtifactTranscript),
		string(document.EvidenceArtifactPDF),
	}
	assert.Equal(t, want, processingstore.PersistedRenditionArtifactRoles())
	for _, role := range want {
		assert.True(t, processingstore.ValidCapturedArtifactRole(role))
	}
	for _, role := range []string{"", "NORMALIZED_EVIDENCE", "provider_audio"} {
		assert.False(t, processingstore.ValidCapturedArtifactRole(role))
	}
	roles := processingstore.PersistedRenditionArtifactRoles()
	roles[0] = "mutated"
	assert.Equal(t, want, processingstore.PersistedRenditionArtifactRoles())
}

func TestRenditionCatalogRejectsCrossVaultAttachment(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	other := storetest.New(t)
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))

	err := storetest.PublishRenditionForTest(t, s, processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: other.VaultID(),
		ContentVersionID: versions[0], BuildID: build.ID, Profile: profile,
		AttachedAt: "2026-08-22T10:00:00.000000000Z",
	}, "2026-08-22T10:01:00.000000000Z", storetest.FakeHash("c2"))
	require.ErrorContains(t, err, "vault")

	var count int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_attachments`).Scan(&count))
	assert.Zero(t, count)
}

func TestRenditionCatalogRejectsArtifactsForbiddenByAttachmentProfile(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		role   string
		policy jsontext.Value
		mutate func(*document.ProcessingProfileV1)
	}{
		{
			name: "sanitized Markdown retention disabled",
			mutate: func(profile *document.ProcessingProfileV1) {
				profile.RetentionDisclosure.RetainSanitizedMarkdown = false
			},
		},
		{
			name: "provider Markdown retention disabled",
			role: string(document.EvidenceArtifactMarkdown),
			policy: jsontext.Value(
				`{"roles":[{"max_count":1,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":1,"role":"provider_markdown"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"}],"version":1}`,
			),
			mutate: func(profile *document.ProcessingProfileV1) {
				profile.Rendition.RequestedArtifacts = []document.EvidenceArtifactRole{
					document.EvidenceArtifactMarkdown,
				}
			},
		},
		{
			name: "typed artifact retention disabled",
			role: string(document.EvidenceArtifactStructured),
			policy: jsontext.Value(
				`{"roles":[{"max_count":1,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"},{"max_count":1,"min_count":1,"role":"structured_evidence"}],"version":1}`,
			),
			mutate: func(profile *document.ProcessingProfileV1) {
				profile.RetentionDisclosure.RetainTypedArtifacts = false
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, versions := storetest.NewRenditionCatalogFixture(t)
			profile := storetest.CatalogProcessingProfileWith(t, false, tt.mutate)
			build := storetest.CatalogRenditionBuild(s, profile)
			if tt.role != "" {
				build.CapturedArtifactPolicy = tt.policy
				build.CapturedArtifactPolicyFingerprint = storetest.TestSHA256(tt.policy)
				build.Artifacts = append(build.Artifacts, processingstore.RenditionArtifactRecord{
					ID: "artifact_" + storetest.FakeHash("2f"), Role: tt.role,
					BlobHash: storetest.CatalogEvidenceBlobHash, Size: int64(len(storetest.CatalogBlobContents[storetest.CatalogEvidenceBlobHash])),
					Checksum: storetest.CatalogEvidenceBlobHash, State: processingstore.RenditionArtifactVerified,
				})
				build.DeclaredArtifactCount = len(build.Artifacts)
			}
			require.NoError(t, s.StageRenditionBuild(t.Context(), build))

			err := storetest.PublishRenditionForTest(t, s, processingstore.RenditionAttachmentRecord{
				ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
				BuildID: build.ID, Profile: profile, AttachedAt: "2026-08-25T15:00:00.000000000Z",
			}, "2026-08-25T15:01:00.000000000Z", storetest.FakeHash("c3"))
			require.ErrorContains(t, err, "artifact role")

			var count int
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_attachments`).Scan(&count))
			assert.Zero(t, count)
		})
	}
}

func TestProcessingMetadataRejectsRestoredAttachmentWithForbiddenArtifact(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	profile := storetest.CatalogProcessingProfileWith(t, false, func(profile *document.ProcessingProfileV1) {
		profile.RetentionDisclosure.RetainTypedArtifacts = false
	})
	build := storetest.CatalogRenditionBuild(s, profile)
	build.CapturedArtifactPolicy = jsontext.Value(
		`{"roles":[{"max_count":1,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"},{"max_count":1,"min_count":1,"role":"structured_evidence"}],"version":1}`,
	)
	build.CapturedArtifactPolicyFingerprint = storetest.TestSHA256(build.CapturedArtifactPolicy)
	build.Artifacts = append(build.Artifacts, processingstore.RenditionArtifactRecord{
		ID: "artifact_" + storetest.FakeHash("30"), Role: string(document.EvidenceArtifactStructured),
		BlobHash: storetest.CatalogEvidenceBlobHash, Size: int64(len(storetest.CatalogBlobContents[storetest.CatalogEvidenceBlobHash])),
		Checksum: storetest.CatalogEvidenceBlobHash, State: processingstore.RenditionArtifactVerified,
	})
	build.DeclaredArtifactCount = len(build.Artifacts)
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	require.NoError(t, s.WithStorageTx(t.Context(), func(tx *sql.Tx) error {
		return processingstore.EnsureProcessingProfileTx(t.Context(), tx, profile, s.PostgresSchema != "")
	}))
	storetest.MustExec(t, s.DB, `INSERT INTO rendition_attachments(
		attachment_id,vault_uid,content_version_id,build_id,profile_fingerprint,
		retention_disclosure_fingerprint,attachment_policy_fingerprint,
		consent_fingerprint,rendition_disclosure_fingerprint,trust_boundary,attached_at
	) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		storetest.CatalogAttachmentFirst, s.VaultID(), versions[0], build.ID, profile.Fingerprint,
		profile.RetentionDisclosureFingerprint, profile.AttachmentPolicyFingerprint,
		profile.ConsentFingerprint, profile.RenditionDisclosureFingerprint, profile.TrustBoundary,
		"2026-08-25T15:10:00.000000000Z")

	require.ErrorContains(t, s.ValidateMetadata(t.Context()), "artifact role")
}

func TestRenditionCatalogRejectsIncompleteArtifactsWithoutPartialStage(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(s, profile)
	build.DeclaredArtifactCount++

	err := s.StageRenditionBuild(t.Context(), build)
	require.ErrorContains(t, err, "artifact")

	var buildCount, artifactCount int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_builds`).Scan(&buildCount))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_artifacts`).Scan(&artifactCount))
	assert.Zero(t, buildCount, "a rejected aggregate must not leave its parent row")
	assert.Zero(t, artifactCount, "a rejected aggregate must not leave child rows")

	err = storetest.PublishRenditionForTest(t, s, processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(),
		ContentVersionID: versions[0], BuildID: build.ID, Profile: profile,
		AttachedAt: "2026-08-22T10:00:00.000000000Z",
	}, "2026-08-22T10:01:00.000000000Z", storetest.FakeHash("c4"))
	require.Error(t, err)
	_, err = s.ActiveRendition(t.Context(), versions[0], profile.Fingerprint)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestRenditionCatalogReservesLegacyProviderOperationForLegacyProfile(t *testing.T) {
	t.Parallel()
	s, _ := storetest.NewRenditionCatalogFixture(t)
	build := storetest.CatalogRenditionBuild(s, storetest.CatalogProcessingProfile(t, false))
	build.ProviderOperationID = processingstore.LegacyPlainTextProvider

	err := s.StageRenditionBuild(t.Context(), build)
	require.ErrorContains(t, err, "reserved for the legacy plain-text profile")
}

func TestRenditionCatalogValidatesEveryArtifactMembership(t *testing.T) {
	t.Parallel()
	for name, mutate := range map[string]func(*processingstore.RenditionArtifactRecord){
		"checksum disagreement": func(record *processingstore.RenditionArtifactRecord) { record.Checksum = storetest.FakeHash("2f") },
		"size disagreement":     func(record *processingstore.RenditionArtifactRecord) { record.Size++ },
		"unverified state": func(record *processingstore.RenditionArtifactRecord) {
			record.State = processingstore.RenditionArtifactPending
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := storetest.NewRenditionCatalogFixture(t)
			profile := storetest.CatalogProcessingProfile(t, false)
			build := storetest.CatalogRenditionBuild(s, profile)
			mutate(&build.Artifacts[0])

			err := s.StageRenditionBuild(t.Context(), build)
			require.Error(t, err)

			var count int
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_builds`).Scan(&count))
			assert.Zero(t, count)
		})
	}
}

func TestRenditionCatalogRequiresCapturedPolicyMembership(t *testing.T) {
	t.Parallel()
	for name, mutate := range map[string]func(*processingstore.RenditionBuildRecord){
		"missing required role": func(build *processingstore.RenditionBuildRecord) {
			build.Artifacts = build.Artifacts[:1]
			build.DeclaredArtifactCount = 1
		},
		"extra role": func(build *processingstore.RenditionBuildRecord) {
			build.Artifacts = append(build.Artifacts, processingstore.RenditionArtifactRecord{
				ID: "artifact_" + storetest.FakeHash("23"), Role: "provider_image",
				BlobHash: storetest.CatalogEvidenceBlobHash, Size: int64(len(storetest.CatalogBlobContents[storetest.CatalogEvidenceBlobHash])),
				Checksum: storetest.CatalogEvidenceBlobHash, State: processingstore.RenditionArtifactVerified,
			})
			build.DeclaredArtifactCount = len(build.Artifacts)
		},
		"per-role overflow": func(build *processingstore.RenditionBuildRecord) {
			build.CapturedArtifactPolicy = jsontext.Value(
				`{"roles":[{"max_count":1,"min_count":0,"role":"provider_image"}],"version":1}`,
			)
			build.CapturedArtifactPolicyFingerprint = storetest.TestSHA256(build.CapturedArtifactPolicy)
			build.Artifacts = []processingstore.RenditionArtifactRecord{
				{ID: "artifact_" + storetest.FakeHash("23"), Role: "provider_image", BlobHash: storetest.CatalogEvidenceBlobHash,
					Size:     int64(len(storetest.CatalogBlobContents[storetest.CatalogEvidenceBlobHash])),
					Checksum: storetest.CatalogEvidenceBlobHash, State: processingstore.RenditionArtifactVerified},
				{ID: "artifact_" + storetest.FakeHash("24"), Role: "provider_image", BlobHash: storetest.CatalogEvidenceBlobHash,
					Size:     int64(len(storetest.CatalogBlobContents[storetest.CatalogEvidenceBlobHash])),
					Checksum: storetest.CatalogEvidenceBlobHash, State: processingstore.RenditionArtifactVerified},
			}
			build.DeclaredArtifactCount = len(build.Artifacts)
		},
		"unknown policy role": func(build *processingstore.RenditionBuildRecord) {
			build.CapturedArtifactPolicy = jsontext.Value(
				`{"roles":[{"max_count":1,"min_count":1,"role":"unknown"}],"version":1}`,
			)
			build.CapturedArtifactPolicyFingerprint = storetest.TestSHA256(build.CapturedArtifactPolicy)
			build.Artifacts = build.Artifacts[:1]
			build.Artifacts[0].Role = "unknown"
			build.DeclaredArtifactCount = 1
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := storetest.NewRenditionCatalogFixture(t)
			build := storetest.CatalogRenditionBuild(s, storetest.CatalogProcessingProfile(t, false))
			mutate(&build)

			err := s.StageRenditionBuild(t.Context(), build)
			require.Error(t, err)

			var count int
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_builds`).Scan(&count))
			assert.Zero(t, count)
		})
	}
}

func TestRenditionCatalogSupportsCapturedArtifactCardinality(t *testing.T) {
	t.Parallel()
	for name, arrange := range map[string]func(*processingstore.RenditionBuildRecord){
		"zero retention": func(build *processingstore.RenditionBuildRecord) {
			build.CapturedArtifactPolicy = jsontext.Value(`{"roles":[],"version":1}`)
			build.Artifacts = nil
			build.DeclaredArtifactCount = 0
		},
		"optional absent": func(build *processingstore.RenditionBuildRecord) {
			build.CapturedArtifactPolicy = jsontext.Value(
				`{"roles":[{"max_count":1,"min_count":0,"role":"normalized_evidence"}],"version":1}`,
			)
			build.Artifacts = nil
			build.DeclaredArtifactCount = 0
		},
		"portable maximum absent": func(build *processingstore.RenditionBuildRecord) {
			build.CapturedArtifactPolicy = jsontext.Value(
				`{"roles":[{"max_count":1024,"min_count":0,"role":"provider_image"}],"version":1}`,
			)
			build.Artifacts = nil
			build.DeclaredArtifactCount = 0
		},
		"optional present": func(build *processingstore.RenditionBuildRecord) {
			build.CapturedArtifactPolicy = jsontext.Value(
				`{"roles":[{"max_count":1,"min_count":0,"role":"normalized_evidence"}],"version":1}`,
			)
			build.Artifacts = build.Artifacts[:1]
			build.DeclaredArtifactCount = 1
		},
		"multiple provider images": func(build *processingstore.RenditionBuildRecord) {
			build.CapturedArtifactPolicy = jsontext.Value(
				`{"roles":[{"max_count":2,"min_count":0,"role":"provider_image"}],"version":1}`,
			)
			build.Artifacts = []processingstore.RenditionArtifactRecord{
				{ID: "artifact_" + storetest.FakeHash("23"), Role: "provider_image", BlobHash: storetest.CatalogEvidenceBlobHash,
					Size:     int64(len(storetest.CatalogBlobContents[storetest.CatalogEvidenceBlobHash])),
					Checksum: storetest.CatalogEvidenceBlobHash, State: processingstore.RenditionArtifactVerified},
				{ID: "artifact_" + storetest.FakeHash("24"), Role: "provider_image", BlobHash: storetest.CatalogEvidenceBlobHash,
					Size:     int64(len(storetest.CatalogBlobContents[storetest.CatalogEvidenceBlobHash])),
					Checksum: storetest.CatalogEvidenceBlobHash, State: processingstore.RenditionArtifactVerified},
			}
			build.DeclaredArtifactCount = 2
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := storetest.NewRenditionCatalogFixture(t)
			build := storetest.CatalogRenditionBuild(s, storetest.CatalogProcessingProfile(t, false))
			arrange(&build)
			build.CapturedArtifactPolicyFingerprint = storetest.TestSHA256(build.CapturedArtifactPolicy)

			require.NoError(t, s.StageRenditionBuild(t.Context(), build))

			var artifacts int
			require.NoError(t, s.DB.QueryRowContext(t.Context(),
				`SELECT COUNT(*) FROM rendition_artifacts WHERE build_id=?`, build.ID,
			).Scan(&artifacts))
			assert.Equal(t, build.DeclaredArtifactCount, artifacts)
		})
	}
}

func TestRenditionCatalogRejectsInvalidCapturedArtifactCardinality(t *testing.T) {
	t.Parallel()
	for name, policy := range map[string]jsontext.Value{
		"missing roles field":   jsontext.Value(`{"version":1}`),
		"null roles field":      jsontext.Value(`{"roles":null,"version":1}`),
		"missing minimum field": jsontext.Value(`{"roles":[{"max_count":1,"role":"provider_image"}],"version":1}`),
		"null minimum field":    jsontext.Value(`{"roles":[{"max_count":1,"min_count":null,"role":"provider_image"}],"version":1}`),
		"duplicate policy rule": jsontext.Value(
			`{"roles":[{"max_count":1,"min_count":0,"role":"provider_image"},{"max_count":2,"min_count":0,"role":"provider_image"}],"version":1}`,
		),
		"negative minimum": jsontext.Value(
			`{"roles":[{"max_count":1,"min_count":-1,"role":"provider_image"}],"version":1}`,
		),
		"minimum above maximum": jsontext.Value(
			`{"roles":[{"max_count":1,"min_count":2,"role":"provider_image"}],"version":1}`,
		),
		"role maximum above catalog maximum": jsontext.Value(
			`{"roles":[{"max_count":1025,"min_count":0,"role":"provider_image"}],"version":1}`,
		),
		"summed maximum above catalog maximum": jsontext.Value(
			`{"roles":[{"max_count":512,"min_count":0,"role":"provider_image"},{"max_count":513,"min_count":0,"role":"provider_markdown"}],"version":1}`,
		),
		"unknown role": jsontext.Value(
			`{"roles":[{"max_count":1,"min_count":0,"role":"unknown"}],"version":1}`,
		),
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := storetest.NewRenditionCatalogFixture(t)
			build := storetest.CatalogRenditionBuild(s, storetest.CatalogProcessingProfile(t, false))
			build.CapturedArtifactPolicy = policy
			fingerprintPolicy := policy
			switch name {
			case "missing roles field", "null roles field":
				fingerprintPolicy = jsontext.Value(`{"roles":[],"version":1}`)
			case "missing minimum field", "null minimum field":
				fingerprintPolicy = jsontext.Value(
					`{"roles":[{"max_count":1,"min_count":0,"role":"provider_image"}],"version":1}`,
				)
			}
			build.CapturedArtifactPolicyFingerprint = storetest.TestSHA256(fingerprintPolicy)
			build.Artifacts = nil
			build.DeclaredArtifactCount = 0

			require.Error(t, s.StageRenditionBuild(t.Context(), build))

			var builds int
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM rendition_builds`).Scan(&builds))
			assert.Zero(t, builds)
		})
	}
}

func TestRenditionCatalogCanonicalizesCapturedArtifactRuleOrder(t *testing.T) {
	t.Parallel()
	s, _ := storetest.NewRenditionCatalogFixture(t)
	build := storetest.CatalogRenditionBuild(s, storetest.CatalogProcessingProfile(t, false))
	build.CapturedArtifactPolicy = jsontext.Value(
		`{"roles":[{"max_count":1,"min_count":0,"role":"structured_evidence"},{"max_count":1,"min_count":1,"role":"sanitized_markdown"},{"max_count":1,"min_count":1,"role":"normalized_evidence"}],"version":1}`,
	)
	build.CapturedArtifactPolicyFingerprint = storetest.TestSHA256([]byte(storetest.CatalogCapturedPolicy))

	require.NoError(t, s.StageRenditionBuild(t.Context(), build))

	var stored string
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT captured_artifact_policy_json FROM rendition_builds WHERE build_id=?`, build.ID,
	).Scan(&stored))
	assert.JSONEq(t, storetest.CatalogCapturedPolicy, stored)

	build.CapturedArtifactPolicy = jsontext.Value(storetest.CatalogCapturedPolicy)
	require.NoError(t, s.StageRenditionBuild(t.Context(), build),
		"equivalent policy order must exactly reuse the immutable build")
}

func TestRenditionCatalogRejectsInvalidUnitLocators(t *testing.T) {
	t.Parallel()
	for name, locator := range map[string]document.EvidenceLocatorV1{
		"unknown kind": {
			Kind: "unknown", IndexOrigin: document.EvidenceIndexOriginNone,
		},
		"indexed kind without origin": {
			Kind: document.EvidenceLocatorPage, IndexOrigin: document.EvidenceIndexOriginNone,
			Start: 1, End: 1,
		},
		"single unit kind with range": {
			Kind: document.EvidenceLocatorPage, IndexOrigin: document.EvidenceIndexOriginOne,
			Start: 1, End: 2,
		},
		"sheet without name": {
			Kind: document.EvidenceLocatorSheet, IndexOrigin: document.EvidenceIndexOriginOne,
			Start: 1, End: 1,
		},
		"oversized name": {
			Kind: document.EvidenceLocatorSection, IndexOrigin: document.EvidenceIndexOriginNone,
			Name: strings.Repeat("n", 1025),
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := storetest.NewRenditionCatalogFixture(t)
			build := storetest.CatalogRenditionBuild(s, storetest.CatalogProcessingProfile(t, false))
			build.Units[0].Locator = locator

			err := s.StageRenditionBuild(t.Context(), build)
			require.Error(t, err)
		})
	}
}

func TestRenditionCatalogPortableLimitsRejectMaxPlusOne(t *testing.T) {
	t.Parallel()
	s, _ := storetest.NewRenditionCatalogFixture(t)
	base := storetest.CatalogRenditionBuild(s, storetest.CatalogProcessingProfile(t, false))
	value := processingstore.MetadataRenditionBuild{
		Type: processingstore.MetadataRenditionBuildType, ID: base.ID, VaultID: base.VaultID,
		SourceSHA256:                      base.SourceSHA256,
		RenditionRequestFingerprint:       base.RenditionRequestFingerprint,
		EvidenceLexicalFingerprint:        base.EvidenceLexicalFingerprint,
		CapturedArtifactPolicyFingerprint: base.CapturedArtifactPolicyFingerprint,
		CapturedArtifactPolicy:            base.CapturedArtifactPolicy,
		AuthorizationChecksum:             base.AuthorizationChecksum, ProviderOperationID: base.ProviderOperationID,
		ProviderReceipt: base.ProviderReceipt, EvidenceChecksum: base.EvidenceChecksum,
		RenditionChecksum: base.RenditionChecksum, MarkdownChecksum: base.MarkdownChecksum,
		Completeness: base.Completeness, Warnings: base.Warnings, CompletedAt: base.CompletedAt,
	}

	for name, counts := range map[string][3]int{
		"artifact count": {1024, 0, 0},
		"unit count":     {0, 100_000, 0},
		"segment count":  {0, 0, 1_000_000},
	} {
		t.Run(name, func(t *testing.T) {
			atMax := value
			atMax.DeclaredArtifactCount, atMax.UnitCount, atMax.LexicalSegmentCount = counts[0], counts[1], counts[2]
			require.NoError(t, processingstore.ValidateMetadataRenditionBuild(atMax))

			over := atMax
			switch name {
			case "artifact count":
				over.DeclaredArtifactCount++
			case "unit count":
				over.UnitCount++
			case "segment count":
				over.LexicalSegmentCount++
			}
			require.Error(t, processingstore.ValidateMetadataRenditionBuild(over))
		})
	}

	atStringMax := value
	atStringMax.ProviderOperationID = strings.Repeat("o", 4096)
	require.NoError(t, processingstore.ValidateMetadataRenditionBuild(atStringMax))
	overStringMax := atStringMax
	overStringMax.ProviderOperationID += "o"
	require.Error(t, processingstore.ValidateMetadataRenditionBuild(overStringMax))
	reservedOperation := value
	reservedOperation.ProviderOperationID = processingstore.LegacyPlainTextProvider
	require.ErrorContains(t, processingstore.ValidateMetadataRenditionBuild(reservedOperation),
		"reserved for the legacy plain-text profile")

	jsonPrefix, jsonSuffix := `{"receipt":"`, `"}`
	atJSONMax := value
	atJSONMax.ProviderReceipt = jsontext.Value(
		jsonPrefix + strings.Repeat("r", (1<<20)-len(jsonPrefix)-len(jsonSuffix)) + jsonSuffix,
	)
	require.Len(t, atJSONMax.ProviderReceipt, 1<<20)
	require.NoError(t, processingstore.ValidateMetadataRenditionBuild(atJSONMax))
	overJSONMax := atJSONMax
	overJSONMax.ProviderReceipt = jsontext.Value(
		jsonPrefix + strings.Repeat("r", (1<<20)-len(jsonPrefix)-len(jsonSuffix)+1) + jsonSuffix,
	)
	require.Error(t, processingstore.ValidateMetadataRenditionBuild(overJSONMax))

	atCollectionMax := value
	atCollectionMax.Warnings = make([]string, 256)
	require.NoError(t, processingstore.ValidateMetadataRenditionBuild(atCollectionMax))
	overCollectionMax := atCollectionMax
	overCollectionMax.Warnings = append(overCollectionMax.Warnings, "")
	require.Error(t, processingstore.ValidateMetadataRenditionBuild(overCollectionMax))

	atTextMax := processingstore.MetadataRenditionSegment{
		Type: processingstore.MetadataRenditionSegmentType, BuildID: storetest.CatalogBuildID,
		SegmentID: "segment_" + storetest.FakeHash("33"), UnitID: "rendition_unit_" + storetest.FakeHash("31"),
		CharEnd: processingstore.MaxLexicalSegmentRunes, Checksum: storetest.FakeHash("33"),
		Text: strings.Repeat("s", processingstore.MaxLexicalSegmentRunes),
	}
	require.NoError(t, processingstore.ValidateMetadataRenditionSegment(atTextMax))
	overTextMax := atTextMax
	overTextMax.Text += "s"
	overTextMax.CharEnd++
	require.Error(t, processingstore.ValidateMetadataRenditionSegment(overTextMax))
}

func TestRenditionCatalogAPIRejectsPortableLimitOverflows(t *testing.T) {
	t.Parallel()
	for name, mutate := range map[string]func(*processingstore.RenditionBuildRecord){
		"provider operation ID": func(build *processingstore.RenditionBuildRecord) {
			build.ProviderOperationID = strings.Repeat("o", 4097)
		},
		"provider receipt JSON": func(build *processingstore.RenditionBuildRecord) {
			build.ProviderReceipt = jsontext.Value(`{"receipt":"` + strings.Repeat("r", 1<<20) + `"}`)
		},
		"warning collection": func(build *processingstore.RenditionBuildRecord) {
			build.Warnings = make([]string, 257)
		},
		"warning text": func(build *processingstore.RenditionBuildRecord) {
			build.Warnings = []string{strings.Repeat("w", 4097)}
		},
		"artifact ID": func(build *processingstore.RenditionBuildRecord) {
			build.Artifacts[0].ID = strings.Repeat("a", 1025)
		},
		"heading collection": func(build *processingstore.RenditionBuildRecord) {
			build.Units[0].HeadingPath = make([]string, 65)
			for index := range build.Units[0].HeadingPath {
				build.Units[0].HeadingPath[index] = "heading"
			}
		},
		"heading text": func(build *processingstore.RenditionBuildRecord) {
			build.Units[0].HeadingPath = []string{strings.Repeat("h", 4097)}
		},
		"lexical text": func(build *processingstore.RenditionBuildRecord) {
			build.LexicalSegments[0].Text = strings.Repeat("s", (1<<20)+1)
			build.LexicalSegments[0].CharEnd = len(build.LexicalSegments[0].Text)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := storetest.NewRenditionCatalogFixture(t)
			build := storetest.CatalogRenditionBuild(s, storetest.CatalogProcessingProfile(t, false))
			mutate(&build)

			require.Error(t, s.StageRenditionBuild(t.Context(), build))
		})
	}
}

func TestProcessingMetadataRejectsInvalidLocatorBeforeInsert(t *testing.T) {
	t.Parallel()
	value := processingstore.MetadataRenditionUnit{
		Type: processingstore.MetadataRenditionUnitType, BuildID: storetest.CatalogBuildID,
		UnitID: "rendition_unit_" + storetest.FakeHash("31"), EvidenceUnitID: "unit_" + storetest.FakeHash("32"),
		Checksum: storetest.FakeHash("31"), HeadingPath: []string{},
		Locator: document.EvidenceLocatorV1{
			Kind: document.EvidenceLocatorPage, IndexOrigin: document.EvidenceIndexOriginNone,
			Start: 1, End: 1,
		},
	}
	require.Error(t, processingstore.ValidateMetadataRenditionUnit(value))
}

func TestProcessingMetadataRejectsUnknownCapturedPolicyBeforeInsert(t *testing.T) {
	t.Parallel()
	s, _ := storetest.NewRenditionCatalogFixture(t)
	build := storetest.CatalogRenditionBuild(s, storetest.CatalogProcessingProfile(t, false))
	policy := jsontext.Value(`{"roles":[{"max_count":1,"min_count":0,"role":"unknown"}],"version":1}`)
	value := processingstore.MetadataRenditionBuild{
		Type: processingstore.MetadataRenditionBuildType, ID: build.ID, VaultID: build.VaultID,
		SourceSHA256:                      build.SourceSHA256,
		RenditionRequestFingerprint:       build.RenditionRequestFingerprint,
		EvidenceLexicalFingerprint:        build.EvidenceLexicalFingerprint,
		CapturedArtifactPolicyFingerprint: storetest.TestSHA256(policy), CapturedArtifactPolicy: policy,
		AuthorizationChecksum: build.AuthorizationChecksum, ProviderOperationID: build.ProviderOperationID,
		ProviderReceipt: build.ProviderReceipt, EvidenceChecksum: build.EvidenceChecksum,
		RenditionChecksum: build.RenditionChecksum, MarkdownChecksum: build.MarkdownChecksum,
		Completeness: build.Completeness, Warnings: build.Warnings, CompletedAt: build.CompletedAt,
	}
	require.Error(t, processingstore.ValidateMetadataRenditionBuild(value))
}

func TestRenditionCatalogInsertOrReuseRejectsImmutableConflicts(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	require.NoError(t, s.StageRenditionBuild(t.Context(), build), "an exact retry must reuse the immutable aggregate")
	reorderedBuild := storetest.CloneCatalogBuild(build)
	reorderedBuild.Artifacts[0], reorderedBuild.Artifacts[1] =
		reorderedBuild.Artifacts[1], reorderedBuild.Artifacts[0]
	require.NoError(t, s.StageRenditionBuild(t.Context(), reorderedBuild),
		"artifact membership order must not change exact build content")

	conflictingBuild := storetest.CloneCatalogBuild(build)
	conflictingBuild.ProviderOperationID = "synthetic-operation-conflict"
	err := s.StageRenditionBuild(t.Context(), conflictingBuild)
	require.ErrorContains(t, err, "different immutable")

	attachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: build.ID, Profile: profile, AttachedAt: "2026-08-22T10:00:00.000000000Z",
	}
	require.NoError(t, storetest.PublishRenditionForTest(
		t, s, attachment, "2026-08-22T10:01:00.000000000Z", storetest.FakeHash("c5"),
	))
	require.NoError(t, storetest.PublishRenditionForTest(
		t, s, attachment, "2026-08-22T10:01:00.000000000Z", storetest.FakeHash("c5"),
	), "an exact retry must reuse the immutable attachment")

	republished := attachment
	republished.AttachedAt = "2026-08-22T10:00:01.000000000Z"
	require.NoError(t, storetest.PublishRenditionForTest(
		t, s, republished, "2026-08-22T10:01:00.000000000Z", storetest.FakeHash("c5"),
	), "the attachment keeps its first observation time; a later one is not a conflict")

	conflictingAttachment := attachment
	conflictingAttachment.Profile = storetest.CatalogProcessingProfile(t, true)
	err = storetest.PublishRenditionForTest(
		t, s, conflictingAttachment, "2026-08-22T10:01:00.000000000Z", storetest.FakeHash("c5"),
	)
	require.ErrorContains(t, err, "different immutable")

	var providerOperationID string
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT provider_operation_id FROM rendition_builds WHERE build_id = ?`, build.ID,
	).Scan(&providerOperationID))
	assert.Equal(t, build.ProviderOperationID, providerOperationID)
}

func TestRenditionCatalogExactRetryCanonicalizesEmptyBuildCollections(t *testing.T) {
	t.Parallel()
	s, _ := storetest.NewRenditionCatalogFixture(t)
	build := storetest.CatalogRenditionBuild(s, storetest.CatalogProcessingProfile(t, false))
	build.CapturedArtifactPolicy = jsontext.Value(`{"roles":[],"version":1}`)
	build.CapturedArtifactPolicyFingerprint = storetest.TestSHA256(build.CapturedArtifactPolicy)
	build.DeclaredArtifactCount = 0
	build.Artifacts = []processingstore.RenditionArtifactRecord{}
	build.Units = []processingstore.RenditionUnitRecord{}
	build.LexicalSegments = []processingstore.RenditionLexicalSegmentRecord{}

	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	require.NoError(t, s.StageRenditionBuild(t.Context(), build),
		"an exact retry must reuse an aggregate with empty child collections")
}

func TestRenditionCatalogFailedReplacementKeepsOldHead(t *testing.T) {
	t.Parallel()
	s, versions := storetest.NewRenditionCatalogFixture(t)
	profile := storetest.CatalogProcessingProfile(t, false)
	oldBuild := storetest.CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(t.Context(), oldBuild))
	oldAttachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: oldBuild.ID, Profile: profile, AttachedAt: "2026-08-22T10:00:00.000000000Z",
	}
	require.NoError(t, storetest.PublishRenditionForTest(
		t, s, oldAttachment, "2026-08-22T10:01:00.000000000Z", storetest.FakeHash("c6"),
	))

	replacement := storetest.CloneCatalogBuild(oldBuild)
	replacement.ID = storetest.CatalogBuildReplacement
	replacement.CapturedArtifactPolicy = jsontext.Value(
		`{"roles":[{"max_count":1,"min_count":1,"role":"normalized_evidence"},{"max_count":1,"min_count":0,"role":"sanitized_markdown"}],"version":1}`,
	)
	replacement.CapturedArtifactPolicyFingerprint = storetest.TestSHA256(replacement.CapturedArtifactPolicy)
	replacement.ProviderOperationID = "synthetic-operation-replacement"
	replacement.CompletedAt = "2026-08-22T11:00:00.000000000Z"
	require.NoError(t, s.StageRenditionBuild(t.Context(), replacement))
	newAttachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentSecond, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: replacement.ID, Profile: profile, AttachedAt: "2026-08-22T11:01:00.000000000Z",
	}
	storetest.MustExec(t, s.DB, `CREATE TRIGGER synthetic_reject_rendition_head_update
		BEFORE UPDATE ON rendition_heads BEGIN
			SELECT RAISE(ABORT, 'synthetic head publication failure');
		END`)
	err := storetest.PublishRenditionForTest(
		t, s, newAttachment, "2026-08-22T11:02:00.000000000Z", storetest.FakeHash("c7"),
	)
	require.ErrorContains(t, err, "synthetic head publication failure")

	active, err := s.ActiveRendition(t.Context(), versions[0], profile.Fingerprint)
	require.NoError(t, err)
	assert.Equal(t, oldBuild.ID, active.Build.ID)
	assert.Equal(t, oldAttachment.ID, active.Attachment.ID)
	assert.Equal(t, oldAttachment.ID, active.Head.AttachmentID)
}
