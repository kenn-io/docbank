package pgschema_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/pgstoretest"
	"go.kenn.io/docbank/internal/pgtest"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/store/pgschema"
)

// An archive filled before migration 12 follows the matching rule afterward, in
// file names and content, with no reindex step.
func TestMatchTextUpgradeRecomputesStoredTextPostgres(t *testing.T) {
	t.Parallel()
	db, owner := pgtest.NewDatabase(t)
	ctx := t.Context()
	cfg := pgschema.Config{Schema: "documents", SchemaOwner: owner}
	asCurrent, asInstalled, err := pgschema.InstallVersion(ctx, db, cfg, 11)
	require.NoError(t, err)
	require.NoError(t, asCurrent())
	s, err := store.OpenPostgres(ctx, pgstoretest.RuntimeConfig(t, db, cfg), cfg, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	create := func(name string) corestore.Node {
		digest := sha256.Sum256([]byte(name))
		node, err := s.CreateFile(ctx, s.RootID(), name, hex.EncodeToString(digest[:]), 1, "text/plain")
		require.NoError(t, err)
		return node
	}
	mine := create("мой отпуск 5 \u00b5m.txt")
	body := create("body.bin")
	require.NoError(t, s.RecordExtraction(ctx, peoplestore.ExtractionResult{BlobHash: body.BlobHash,
		Extractor: "synthetic", ExtractorVersion: 1, Status: processingstore.ExtractionOK, Text: "мой отпуск 5 \u00b5m"}))
	publishRendition(t, s, create("scan.pdf"), "мой отпуск 5 \u00b5m")
	indexed := func(table, word string) (has bool) {
		require.NoError(t, db.QueryRowContext(ctx, `SELECT bool_or(search_vector @@ plainto_tsquery('simple',$1))
			FROM documents.`+table, word).Scan(&has))
		return has
	}
	require.NoError(t, asInstalled())
	found := func(query string) []int64 {
		hits, _, err := s.SearchPage(ctx, query, 1000)
		require.NoError(t, err)
		ids := make([]int64, len(hits))
		for i, hit := range hits {
			ids[i] = hit.Node.ID
		}
		return ids
	}
	require.Contains(t, found("мои"), mine.ID, "version 11 takes й for и")
	require.Empty(t, found("\u03bcm"), "version 11 keeps micro sign apart from Greek mu")
	for _, table := range []string{"extracted_text", "rendition_lexical_index"} {
		require.True(t, indexed(table, "мои"), "version 11 indexes %s the same way", table)
		require.False(t, indexed(table, "\u03bcm"), "version 11 leaves micro sign unfolded in %s", table)
	}

	_, err = pgschema.Setup(ctx, db, cfg)
	require.NoError(t, err)
	nameIndexed := func(word string) (has bool) {
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		_, err = tx.ExecContext(ctx, `SET LOCAL enable_seqscan=off`)
		require.NoError(t, err)
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM documents.nodes
			WHERE to_tsvector('pg_catalog.simple', documents.lexical_text(name)) @@ plainto_tsquery('pg_catalog.simple', $1)
		)`, word).Scan(&has))
		return has
	}
	assert.NotContains(t, found("мои"), mine.ID)
	assert.Contains(t, found("мой"), mine.ID)
	assert.Contains(t, found("\u03bcm"), mine.ID)
	assert.False(t, nameIndexed("мои"), "nodes_search is recomputed")
	assert.True(t, nameIndexed("мой"), "nodes_search keeps й")
	assert.True(t, nameIndexed("\u03bcm"), "nodes_search folds micro sign to Greek mu")
	for _, table := range []string{"extracted_text", "rendition_lexical_index"} {
		assert.False(t, indexed(table, "мои"), "%s is recomputed", table)
		assert.True(t, indexed(table, "мой"), table)
		assert.True(t, indexed(table, "\u03bcm"), "%s folds micro sign to Greek mu", table)
	}
}

// publishRendition publishes a searchable rendition of node with the given text.
func publishRendition(t *testing.T, s *store.Store, node corestore.Node, text string) {
	t.Helper()
	hash := func(value string) string {
		digest := sha256.Sum256([]byte(value))
		return hex.EncodeToString(digest[:])
	}
	canonical, fingerprints, err := document.CanonicalProfile(document.ProcessingProfileV1{
		ContractVersion: document.ProcessingProfileContractV1,
		Rendition: &document.RenditionBindingV1{
			AdapterContract: "rendition-adapter/v1", AuthorizationFingerprint: hash("authorization"),
			CredentialBinding: "credential:catalog", DeploymentFingerprint: hash("deployment"),
			Descriptor:            document.ProviderDescriptorV1{ID: "synthetic-rendition", Fingerprint: hash("provider")},
			DisclosureFingerprint: hash("disclosure"), MaxDocumentBytes: 1 << 20,
			MaxResponseBytes: 1 << 20, MaxUnits: 100, Name: "primary",
			RequestedArtifacts: []document.EvidenceArtifactRole{document.EvidenceArtifactStructured},
			TrustBoundary:      "synthetic-vault", UploadOptionsFingerprint: hash("options"),
		},
		EvidenceLexical: document.EvidenceLexicalPolicyV1{
			CompletenessFingerprint: hash("completeness"), LexicalSegmenterFingerprint: hash("segmenter"),
			MaxDocumentChars: 100_000, MaxSegmentRunes: 100, MaxUnitRunes: 1000,
			NormalizedEvidenceContract: document.NormalizedEvidenceContractV1,
			NormalizerFingerprint:      hash("normalizer"), RenditionContract: document.RenditionContractV1,
			SanitizerFingerprint: hash("sanitizer"), SourceEvidenceContract: document.SourceEvidenceContractV1,
		},
		RetentionDisclosure: document.RetentionDisclosurePolicyV1{
			AttachmentPolicyFingerprint: hash("attachment"), ConsentFingerprint: hash("consent"),
			RetainSanitizedMarkdown: true, RetainTypedArtifacts: true, TrustBoundary: "synthetic-vault",
		},
		Retrieval: document.RetrievalPolicyV1{LexicalLimit: 100, VectorLimit: 100},
	})
	require.NoError(t, err)
	profile := processingstore.ProcessingProfileRecord{
		Fingerprint: fingerprints.Profile, CanonicalProfile: jsontext.Value(canonical),
		RenditionRequestFingerprint:    fingerprints.RenditionRequest,
		EvidenceLexicalFingerprint:     fingerprints.EvidenceLexical,
		RetentionDisclosureFingerprint: fingerprints.RetentionDisclosure,
		AttachmentPolicyFingerprint:    hash("attachment"), ConsentFingerprint: hash("consent"),
		RenditionDisclosureFingerprint: hash("disclosure"), TrustBoundary: "synthetic-vault",
	}
	policy := `{"roles":[],"version":1}`
	build := processingstore.RenditionBuildRecord{
		ID: hash("build"), VaultID: s.VaultID(), SourceSHA256: node.BlobHash,
		RenditionRequestFingerprint:       fingerprints.RenditionRequest,
		EvidenceLexicalFingerprint:        fingerprints.EvidenceLexical,
		CapturedArtifactPolicyFingerprint: hash(policy), CapturedArtifactPolicy: jsontext.Value(policy),
		AuthorizationChecksum: hash("authorized"), ProviderOperationID: "synthetic-operation",
		ProviderReceipt:  jsontext.Value(`{"provider":"synthetic"}`),
		EvidenceChecksum: hash("evidence"), RenditionChecksum: hash("rendition"), MarkdownChecksum: hash("markdown"),
		Completeness: document.EvidenceComplete, CompletedAt: "2026-08-22T09:00:00.000000000Z",
		Units: []processingstore.RenditionUnitRecord{{ID: "unit", EvidenceUnitID: "evidence", Checksum: hash("unit"),
			Locator: document.EvidenceLocatorV1{Kind: document.EvidenceLocatorPage,
				IndexOrigin: document.EvidenceIndexOriginOne, Start: 1, End: 1}}},
		LexicalSegments: []processingstore.RenditionLexicalSegmentRecord{{ID: "segment", UnitID: "unit",
			CharEnd: utf8.RuneCountInString(text), Checksum: hash(text), Text: text}},
	}
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	generation, err := s.StageLexicalGeneration(t.Context(), hash("generation"))
	require.NoError(t, err)
	attachment := processingstore.RenditionAttachmentRecord{ID: hash("attachment record"), VaultID: s.VaultID(),
		ContentVersionID: node.CurrentVersionID, BuildID: build.ID, Profile: profile, AttachedAt: build.CompletedAt}
	require.NoError(t, s.PublishRenditionAndLexicalHeads(t.Context(), attachment, corestore.RenditionHeadRecord{
		ContentVersionID: node.CurrentVersionID, ProcessingProfileFingerprint: profile.Fingerprint,
		AttachmentID: attachment.ID, PublishedAt: build.CompletedAt}, generation.ID))
}
