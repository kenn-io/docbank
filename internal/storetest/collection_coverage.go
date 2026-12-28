package storetest

import (
	"database/sql"
	"encoding/json/jsontext"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
)

func CollectionCoverageFixture(tb testing.TB, count int) (*store.Store, photostore.IngestRun, []corestore.Node, processingstore.ProcessingProfileRecord) {
	tb.Helper()
	return CollectionCoverageFixtureWithStore(tb, New(tb), count)
}

func CollectionCoverageFixtureWithStore(tb testing.TB, s *store.Store, count int) (*store.Store, photostore.IngestRun, []corestore.Node, processingstore.ProcessingProfileRecord) {
	tb.Helper()
	run := MustIngestRun(tb, s, "cli", "Synthetic coverage collection")
	nodes := make([]corestore.Node, count)
	for i := range nodes {
		var err error
		nodes[i], err = s.IngestFileExact(tb.Context(), run, s.RootID(), fmt.Sprintf("source-%d.pdf", i),
			TestSHA256([]byte(fmt.Sprintf("synthetic source %d", i))), 20, "application/pdf", fmt.Sprintf("source-%d.pdf", i), "")
		require.NoError(tb, err)
	}
	require.NoError(tb, s.WithStorageTx(tb.Context(), func(tx *sql.Tx) error {
		for _, hash := range []string{CatalogEvidenceBlobHash, CatalogMarkdownBlobHash} {
			if err := s.EnsureBlobTx(tb.Context(), tx, hash, int64(len(CatalogBlobContents[hash]))); err != nil {
				return err
			}
		}
		return nil
	}))
	return s, run, nodes, CatalogProcessingProfile(tb, false)
}

func CollectionCoveragePublish(t *testing.T, s *store.Store, node corestore.Node, profile processingstore.ProcessingProfileRecord, state string) {
	t.Helper()
	build := CatalogRenditionBuild(s, profile)
	build.ID = TestSHA256([]byte(node.CurrentVersionID + state))
	build.SourceSHA256 = node.BlobHash
	switch state {
	case "partial":
		build.Completeness = document.EvidencePartial
	case "degraded":
		build.Completeness = document.EvidenceDegradedProvenance
	case "truncated":
		build.Truncated = true
	case "partial_success":
		build.PartialSuccess = true
	case "none":
		build.Units = nil
		build.LexicalSegments = nil
	case "candidate_empty":
		build.Units = nil
		build.LexicalSegments = nil
		build.ProviderReceipt = jsontext.Value(`{"provider":"synthetic","request_id":"request-1","usage":{"units":1}}`)
	case "candidate_serving":
		build.ProviderReceipt = jsontext.Value(`{"provider":"synthetic","request_id":"request-1","usage":{"units":2}}`)
	case "candidate_complete":
		build.ProviderReceipt = jsontext.Value(`{"provider":"synthetic","request_id":"request-1","usage":{"units":1}}`)
	case "empty_segments", "blank_segments":
		text := ""
		if state == "blank_segments" {
			text = "   "
		}
		build.LexicalSegments[0].Text = text
		build.LexicalSegments[0].CharEnd = len(text)
		build.LexicalSegments[0].Checksum = TestSHA256([]byte(text))
	}
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	require.NoError(t, PublishAttachmentForTest(t, s, processingstore.RenditionAttachmentRecord{
		ID: TestSHA256([]byte(node.CurrentVersionID + profile.Fingerprint)), VaultID: s.VaultID(),
		ContentVersionID: node.CurrentVersionID, BuildID: build.ID, Profile: profile, AttachedAt: corestore.NowRFC3339(),
	}))
}

func CollectionCoverageFail(t *testing.T, s *store.Store, node corestore.Node, profile processingstore.ProcessingProfileRecord, operator bool) {
	t.Helper()
	request := RenditionJobTestRequest(node.CurrentVersionID, profile)
	request.ExecutionIdentity.Upload.SHA256 = node.BlobHash
	request.ExecutionIdentity.Authorization.SourceSHA256 = node.BlobHash
	job, _ := QueueRendition(t, s, request)
	at := time.Now().UTC().Add(time.Second)
	claim, err := s.ClaimRenditionJob(t.Context(), job.ID, "coverage-worker", at, time.Minute, nil)
	require.NoError(t, err)
	if operator {
		require.NoError(t, s.MarkRenditionJobOperatorRequired(t.Context(), claim, at.Add(time.Second)))
	} else {
		require.NoError(t, s.MarkRenditionJobFailed(t.Context(), claim, processingstore.RenditionFailureTerminal, at.Add(time.Second)))
	}
}
