package store_test

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

// The candidate query drives from the smaller of the content's versions and
// the folder's live files, so neither a large folder nor popular content scans.
func TestResolveIngestNameDrivesFromSmallerSide(t *testing.T) {
	t.Parallel()
	for caseIndex, tc := range []struct {
		copies, files int
		blobFirst     bool
	}{
		{20, 100, true},
		{33, 1, false},
		{4, 2049, true},
	} {
		t.Run(fmt.Sprintf("copies=%d/files=%d", tc.copies, tc.files), func(t *testing.T) {
			s := storetest.New(t)
			ctx := t.Context()
			elsewhere := storetest.MustDir(t, s, s.RootID(), "elsewhere")
			for i := range tc.copies - 1 {
				storetest.MustFile(t, s, elsewhere.ID, fmt.Sprintf("copy-%d.txt", i), storetest.FakeHash("a1"), 1, "text/plain")
			}
			for i := range tc.files - 1 {
				storetest.MustFile(t, s, s.RootID(), fmt.Sprintf("file-%d.txt", i), fmt.Sprintf("%064x", i+1000), 1, "text/plain")
			}
			prior := storetest.MustFile(t, s, s.RootID(), "report (2).txt", storetest.FakeHash("a1"), 1, "text/plain")
			require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
				if caseIndex == 0 {
					query, err := photostore.ResolveIngestCandidatesQueryTx(ctx, tx, storetest.FakeHash("c3"), s.RootID())
					require.NoError(t, err)
					assert.Empty(t, query, "new content needs no candidate query")
				}
				query, err := photostore.ResolveIngestCandidatesQueryTx(ctx, tx, storetest.FakeHash("a1"), s.RootID())
				require.NoError(t, err)
				plan := storetest.ExplainQueryPlan(t, s, query, storetest.FakeHash("a1"), s.RootID())
				if tc.blobFirst {
					assert.Contains(t, plan, "SEARCH cv USING INDEX content_versions_blob (blob_hash=?)")
					assert.NotContains(t, plan, "SEARCH candidate USING INDEX nodes_live_children")
				} else {
					assert.Contains(t, plan, "SEARCH candidate USING INDEX nodes_live_children")
				}
				name, id, skipped, err := photostore.ResolveIngestNameTx(ctx, tx, s.RootID(), "report.txt", storetest.FakeHash("a1"), "cli", "report.txt")
				require.NoError(t, err)
				assert.True(t, skipped)
				assert.Equal(t, prior.ID, id)
				assert.Empty(t, name)
				return nil
			}))
		})
	}
}

func checkFindUploadedFile(t *testing.T, s *store.Store) {
	t.Helper()
	ctx := t.Context()
	run := storetest.MustIngestRun(t, s, "upload", "browser")
	_, _, err := s.IngestFile(ctx, run, s.RootID(), "report.pdf", storetest.FakeHash("a1"), 10, "application/pdf", "report.pdf", "")
	require.NoError(t, err)
	node, _, err := s.IngestFile(ctx, run, s.RootID(), "report.pdf", storetest.FakeHash("b2"), 11, "application/pdf", "report.pdf", "")
	require.NoError(t, err)
	require.Equal(t, "report (2).pdf", node.Name)
	other := storetest.MustDir(t, s, s.RootID(), "other")
	cli := storetest.MustIngestRun(t, s, "cli", "source")
	_, _, err = s.IngestFile(ctx, cli, s.RootID(), "cli.pdf", storetest.FakeHash("c3"), 13, "application/pdf", "cli.pdf", "")
	require.NoError(t, err)
	var before int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM nodes) + (SELECT COUNT(*) FROM ingests) + (SELECT COUNT(*) FROM provenance) + (SELECT COUNT(*) FROM blobs)`).Scan(&before))
	matched, found, err := s.FindUploadedFile(ctx, s.RootID(), "report.pdf", storetest.FakeHash("b2"), 11)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, node.ID, matched.ID)
	_, found, err = s.FindUploadedFile(ctx, s.RootID(), "report.pdf", storetest.FakeHash("b2"), 12)
	require.NoError(t, err)
	require.False(t, found)
	_, found, err = s.FindUploadedFile(ctx, other.ID, "report.pdf", storetest.FakeHash("b2"), 11)
	require.NoError(t, err)
	require.False(t, found)
	_, found, err = s.FindUploadedFile(ctx, s.RootID(), "report.pdf", storetest.FakeHash("d4"), 11)
	require.NoError(t, err)
	require.False(t, found)
	_, found, err = s.FindUploadedFile(ctx, s.RootID(), "cli.pdf", storetest.FakeHash("c3"), 13)
	require.NoError(t, err)
	require.False(t, found)
	var after int
	require.NoError(t, s.DB.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM nodes) + (SELECT COUNT(*) FROM ingests) + (SELECT COUNT(*) FROM provenance) + (SELECT COUNT(*) FROM blobs)`).Scan(&after))
	require.Equal(t, before, after)
	storetest.MustMove(t, s, node.ID, s.RootID(), "renamed.pdf", corestore.UnconditionalRev)
	matched, found, err = s.FindUploadedFile(ctx, s.RootID(), "report.pdf", storetest.FakeHash("b2"), 11)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, node.ID, matched.ID)
	_, found, err = s.FindUploadedFile(ctx, s.RootID(), "other.pdf", storetest.FakeHash("b2"), 11)
	require.NoError(t, err)
	require.False(t, found)
}

func TestPDFWakeAfterIngestTransaction(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	run := storetest.MustIngestRun(t, s, "cli", "/src/docs")
	parent := s.RootID()
	pdfWake := s.PDFAdded()
	textWake := s.TextAdded()

	err := s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		_, _, _, err := s.IngestFileTx(ctx, tx, run, parent, "report.pdf", storetest.FakeHash("a1"), 10, "application/pdf; version=1.7", "/src/docs/report.pdf", "", photostore.IngestFileOptions{})
		assert.Empty(t, pdfWake)
		assert.Empty(t, textWake)
		return err
	})
	require.NoError(t, err)
	require.Len(t, pdfWake, 1)
	require.Empty(t, textWake)
	<-pdfWake

	hash := storetest.FakeHash("b2")
	var note corestore.ContentWriteReceipt
	ingestNote := func(tx *sql.Tx) error {
		var err error
		note, _, _, err = s.IngestFileTx(ctx, tx, run, parent, "note.md", hash, 11, "text/markdown", "/src/docs/note.md", "", photostore.IngestFileOptions{})
		assert.Empty(t, pdfWake)
		assert.Empty(t, textWake)
		return err
	}
	rollback := errors.New("roll back")
	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if err := ingestNote(tx); err != nil {
			return err
		}
		return rollback
	})
	require.ErrorIs(t, err, rollback)
	require.Empty(t, pdfWake)
	require.Empty(t, textWake)

	require.NoError(t, s.WithStorageTx(ctx, ingestNote))
	require.Empty(t, pdfWake)
	require.Len(t, textWake, 1)
	<-textWake

	_, err = s.PurgeDerivatives(ctx, processingstore.PurgeRequest{ContentVersionIDs: []string{note.Node.CurrentVersionID}})
	require.NoError(t, err)
	// Purge suppresses only this version, even when a new file shares its blob.
	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		return s.QueueVersionTextTx(ctx, tx, note.Node.CurrentVersionID, hash, "text/markdown", 11)
	}))
	require.Empty(t, pdfWake)
	require.Empty(t, textWake)
	storetest.MustFile(t, s, parent, "copy.md", hash, 11, "text/markdown")
	require.Empty(t, pdfWake)
	require.Len(t, textWake, 1)
	<-textWake

	err = s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		if _, _, _, err := s.IngestFileTx(ctx, tx, run, parent, "both.pdf", storetest.FakeHash("c3"), 12, "application/pdf", "/src/docs/both.pdf", "", photostore.IngestFileOptions{}); err != nil {
			return err
		}
		_, _, _, err := s.IngestFileTx(ctx, tx, run, parent, "both.txt", storetest.FakeHash("d4"), 13, "text/plain", "/src/docs/both.txt", "", photostore.IngestFileOptions{})
		return err
	})
	require.NoError(t, err)
	require.Len(t, pdfWake, 1)
	require.Len(t, textWake, 1)
}

func TestPDFWakeOnReplacement(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	run := storetest.MustIngestRun(t, s, "cli", "/src/docs")
	node, _, err := s.IngestFile(ctx, run, s.RootID(), "report", storetest.FakeHash("a1"), 10, "text/plain", "/src/docs/report", "")
	require.NoError(t, err)
	require.Empty(t, s.PDFAdded())
	storetest.MustReplace(t, s, node.ID, node.Revision, storetest.FakeHash("b2"), 11, "Application/PDF ; version=1.7")
	require.Len(t, s.PDFAdded(), 1)
}

func TestIngestFileIdempotency(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	ing := storetest.MustIngestRun(t, s, "cli", "/src/docs")

	wake := s.PDFAdded()
	n1, added, err := s.IngestFile(ctx, ing, s.RootID(),
		"report.pdf", storetest.FakeHash("a1"), 10, "application/pdf", "/src/docs/report.pdf", "")
	require.NoError(t, err)
	require.True(t, added)
	assert.Equal(t, "report.pdf", n1.Name)
	require.Len(t, s.PDFAdded(), 1)
	<-wake

	// Same content, same name: skipped.
	skipped, added, err := s.IngestFile(ctx, ing, s.RootID(),
		"report.pdf", storetest.FakeHash("a1"), 10, "application/pdf", "/src/docs/report.pdf", "")
	require.NoError(t, err)
	require.Empty(t, s.PDFAdded())
	assert.False(t, added)
	assert.Equal(t, n1.ID, skipped.ID)

	// Different content, same name: suffixed.
	n2, added, err := s.IngestFile(ctx, ing, s.RootID(),
		"report.pdf", storetest.FakeHash("b2"), 11, "application/pdf", "/other/report.pdf", "")
	require.NoError(t, err)
	require.True(t, added)
	assert.Equal(t, "report (2).pdf", n2.Name)

	// Re-run of the suffixed one: skipped even though names differ.
	skipped, added, err = s.IngestFile(ctx, ing, s.RootID(),
		"report.pdf", storetest.FakeHash("b2"), 11, "application/pdf", "/other/report.pdf", "")
	require.NoError(t, err)
	assert.False(t, added)
	assert.Equal(t, n2.ID, skipped.ID)
	physical, err := s.PhysicalContent(ctx, storetest.FakeHash("b2"))
	require.NoError(t, err)
	require.Equal(t, "raw", physical.Encoding)
	skipped, added, err = s.IngestFile(ctx, ing, s.RootID(),
		"report.pdf", storetest.FakeHash("b2"), 11, "application/pdf", "/other/report.pdf", "",
		corestore.BlobPhysical{Encoding: "zstd", StoredBytes: 7, PackEligible: true, Created: true})
	require.NoError(t, err)
	assert.False(t, added)
	assert.Equal(t, n2.ID, skipped.ID)
	physical, err = s.PhysicalContent(ctx, storetest.FakeHash("b2"))
	require.NoError(t, err)
	assert.Equal(t, "zstd", physical.Encoding)
	assert.Equal(t, int64(7), physical.StoredBytes)

	// Third distinct content takes the next free ordinal.
	n3, added, err := s.IngestFile(ctx, ing, s.RootID(),
		"report.pdf", storetest.FakeHash("c3"), 12, "application/pdf", "/more/report.pdf", "")
	require.NoError(t, err)
	require.True(t, added)
	assert.Equal(t, "report (3).pdf", n3.Name)

	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `DELETE FROM blob_locations WHERE blob_hash=?`, storetest.FakeHash("a1"))
		return err
	}))
	_, _, err = s.IngestFile(ctx, ing, s.RootID(),
		"report.pdf", storetest.FakeHash("a1"), 10, "application/pdf", "/src/docs/report.pdf", "")
	require.ErrorIs(t, err, corestore.ErrPhysicalAuthorityMissing)
}

func TestFilesystemIngestDoesNotAdoptEmbeddedOpaqueReference(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	embedded, err := s.BeginCallerSuppliedIngest(ctx, "cli", "application archive")
	require.NoError(t, err)
	embeddedNode, err := s.IngestFileExact(
		ctx, embedded, s.RootID(), "archived.pdf", storetest.FakeHash("a1"), 10,
		"application/pdf", "objects/report.pdf", "",
	)
	require.NoError(t, err)

	filesystem := storetest.MustIngestRun(t, s, "cli", "/source")
	imported, added, err := s.IngestFile(
		ctx, filesystem, s.RootID(), "report.pdf", storetest.FakeHash("a1"), 10,
		"application/pdf", "/source/report.pdf", "",
	)
	require.NoError(t, err)
	require.True(t, added)
	require.NotEqual(t, embeddedNode.ID, imported.ID)
	require.Equal(t, "report.pdf", imported.Name)
}

func TestIngestSharedContentOriginRules(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		label, kind, name, origin string
		wantAdded                 bool
	}{
		{"unknown matching name", "", "café (02).bin", "", false},
		{"unknown unrelated name", "", "other.bin", "", true},
		{"known unrelated origin", "cli", "café (02).bin", "/synthetic/other.bin", true},
		{"other source kind", "upload", "café (02).bin", "/synthetic/café.bin", true},
		{"embedded origin", "embedded:cli", "café (02).bin", "/synthetic/café.bin", true},
		{"renamed normalized origin", "cli", "renamed.bin", "/synthetic/cafe\u0301.bin", false},
	} {
		t.Run(tc.label, func(t *testing.T) {
			s := storetest.New(t)
			ctx := t.Context()
			var prior corestore.Node
			var err error
			if tc.kind == "" {
				prior, err = s.CreateFile(ctx, s.RootID(), tc.name, storetest.FakeHash("a1"), 1, "application/octet-stream")
			} else {
				run, beginErr := s.BeginIngest(ctx, tc.kind, "Synthetic origin")
				require.NoError(t, beginErr)
				prior, err = s.IngestFileExact(ctx, run, s.RootID(), tc.name, storetest.FakeHash("a1"),
					1, "application/octet-stream", tc.origin, "")
			}
			require.NoError(t, err)
			run := storetest.MustIngestRun(t, s, "cli", "Synthetic reimport")
			node, added, err := s.IngestFile(ctx, run, s.RootID(), "café.bin", storetest.FakeHash("a1"),
				1, "application/octet-stream", "/synthetic/café.bin", "")
			require.NoError(t, err)
			assert.Equal(t, tc.wantAdded, added)
			if tc.wantAdded {
				assert.NotEqual(t, prior.ID, node.ID)
				assert.Equal(t, "café.bin", node.Name)
			} else {
				assert.Equal(t, prior.ID, node.ID)
			}
		})
	}
}

func TestIngestSharedContentMatchesAnyActiveOriginOfFirstCandidate(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	run := storetest.MustIngestRun(t, s, "cli", "Synthetic origins")
	first, err := s.IngestFileExact(ctx, run, s.RootID(), "first.bin", storetest.FakeHash("a1"),
		1, "application/octet-stream", "/synthetic/unrelated.bin", "")
	require.NoError(t, err)
	storetest.AddCollectionMembership(t, s, run, first.ID, "/synthetic/report.bin", nil)
	_, err = s.IngestFileExact(ctx, run, s.RootID(), "second.bin", storetest.FakeHash("a1"),
		1, "application/octet-stream", "/synthetic/report.bin", "")
	require.NoError(t, err)

	node, added, err := s.IngestFile(ctx, run, s.RootID(), "report.bin", storetest.FakeHash("a1"),
		1, "application/octet-stream", "/synthetic/report.bin", "")
	require.NoError(t, err)
	assert.False(t, added)
	assert.Equal(t, first.ID, node.ID)
}

func TestEmbeddedWatchKindIsPortableProvenanceNotOperationalState(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	source := storetest.New(t)
	run, err := source.BeginCallerSuppliedIngest(ctx, "watch", "application archive")
	require.NoError(t, err)
	node, err := source.IngestFileExact(
		ctx, run, source.RootID(), "record.jsonl", storetest.FakeHash("a1"), 10,
		"application/x-ndjson", "records/record.jsonl", "",
	)
	require.NoError(t, err)
	require.NoError(t, source.ValidateMetadata(ctx))

	page, err := source.NodeProvenance(ctx, node.ID, 10, 0)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, "watch", page.Items[0].SourceKind)

	exported := storetest.ExportMetadata(t, source)
	require.Contains(t, string(exported), `"source_kind":"embedded:watch"`)
	require.NotContains(t, string(exported), `"type":"watch_source"`)

	restored := storetest.RestoreMetadata(t, exported)
	require.NoError(t, restored.ValidateMetadata(ctx))
	restoredPage, err := restored.NodeProvenance(ctx, node.ID, 10, 0)
	require.NoError(t, err)
	require.Len(t, restoredPage.Items, 1)
	require.Equal(t, "watch", restoredPage.Items[0].SourceKind)
}

func TestIngestFileMatchesAcrossSuffixGap(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	ing := storetest.MustIngestRun(t, s, "cli", "test")

	// Occupy report.pdf and report (3).pdf; (2) is free (e.g. it was trashed).
	_, _, err := s.IngestFile(ctx, ing, s.RootID(),
		"report.pdf", storetest.FakeHash("a1"), 1, "application/pdf", "p1", "")
	require.NoError(t, err)
	f2 := storetest.MustFile(t, s, s.RootID(), "report (3).pdf", storetest.FakeHash("c3"), 1, "application/pdf")
	_ = f2

	// Content matching the gapped candidate must still be skipped: the
	// resolver checks ALL live candidates, not just up to the first gap.
	_, added, err := s.IngestFile(ctx, ing, s.RootID(),
		"report.pdf", storetest.FakeHash("c3"), 1, "application/pdf", "p2", "")
	require.NoError(t, err)
	assert.False(t, added)

	// New content fills the gap.
	n, added, err := s.IngestFile(ctx, ing, s.RootID(),
		"report.pdf", storetest.FakeHash("d4"), 1, "application/pdf", "p3", "")
	require.NoError(t, err)
	require.True(t, added)
	assert.Equal(t, "report (2).pdf", n.Name)
}

func TestIngestFileRecordsProvenance(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	ing := storetest.MustIngestRun(t, s, "cli", "test")
	require.NoError(t, corestore.ValidateUUIDv4(ing.ID()))
	n, added, err := s.IngestFile(ctx, ing, s.RootID(),
		"a.txt", storetest.FakeHash("a1"), 1, "text/plain", "/orig/a.txt", "2026-01-02T03:04:05Z")
	require.NoError(t, err)
	require.True(t, added)

	var identity, origPath, origMtime string
	var supersedes sql.NullString
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT identity, original_path, original_mtime, supersedes
		 FROM provenance WHERE node_id = ?`,
		n.ID).Scan(&identity, &origPath, &origMtime, &supersedes))
	assert.Equal(t, "/orig/a.txt", origPath)
	assert.Equal(t, "2026-01-02T03:04:05Z", origMtime)
	assert.False(t, supersedes.Valid)
	var storedIngestID string
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT ingest_id FROM provenance WHERE node_id = ?`, n.ID,
	).Scan(&storedIngestID))
	assert.Equal(t, ing.ID(), storedIngestID)
	wantIdentity, err := corestore.ProvenanceIdentity(corestore.MetadataProvenance{
		Type: vaultrecord.MetadataProvenanceType, NodeID: n.ID, IngestID: ing.ID(),
		OriginalPath: origPath, OriginalMTime: &origMtime,
	})
	require.NoError(t, err)
	assert.Equal(t, wantIdentity, identity)
}

func TestSyncWatchedContentFollowsMovedNodeWithoutOverwritingIndependentEdit(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	run := storetest.MustIngestRun(t, s, "watch", "sessions")
	node, err := s.IngestFileExact(ctx, run, s.RootID(),
		"session.jsonl", storetest.FakeHash("a1"), 1, "application/json", "daily/session.jsonl", "")
	require.NoError(t, err)
	destination, err := s.MkdirAll(ctx, "/organized")
	require.NoError(t, err)
	moved := storetest.MustMove(t, s, node.ID, destination.ID, "renamed.jsonl", corestore.UnconditionalRev)

	updated, version, changed, err := s.SyncWatchedContent(
		ctx, "sessions", "daily/session.jsonl",
		storetest.FakeHash("b2"), 2, "application/json", false,
	)
	require.NoError(t, err)
	require.True(t, changed)
	assert.Equal(t, moved.ID, updated.ID)
	assert.Equal(t, "renamed.jsonl", updated.Name)
	assert.Equal(t, moved.Revision+1, updated.Revision)
	assert.Equal(t, storetest.FakeHash("b2"), version.BlobHash)

	unchanged, noVersion, changed, err := s.SyncWatchedContent(
		ctx, "sessions", "daily/session.jsonl",
		storetest.FakeHash("b2"), 2, "application/json", false,
		corestore.BlobPhysical{Encoding: "zstd", StoredBytes: 1, PackEligible: true, Created: true},
	)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, updated, unchanged)
	assert.Empty(t, noVersion.ID)
	physical, err := s.PhysicalContent(ctx, storetest.FakeHash("b2"))
	require.NoError(t, err)
	assert.Equal(t, "zstd", physical.Encoding)

	manuallyEdited, _ := storetest.MustReplace(t, s, updated.ID, updated.Revision, storetest.FakeHash("c3"), 3, "application/json")
	unchanged, noVersion, changed, err = s.SyncWatchedContent(
		ctx, "sessions", "daily/session.jsonl",
		storetest.FakeHash("b2"), 2, "application/json", false,
		corestore.BlobPhysical{Encoding: "zstd", StoredBytes: 1, PackEligible: true},
	)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, manuallyEdited, unchanged)
	assert.Empty(t, noVersion.ID)

	require.NoError(t, s.WithStorageTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `DELETE FROM blob_locations WHERE blob_hash=?`, storetest.FakeHash("c3"))
		return err
	}))
	missingNode, missingVersion, missingChanged, err := s.SyncWatchedContent(
		ctx, "sessions", "daily/session.jsonl",
		storetest.FakeHash("b2"), 2, "application/json", false,
		corestore.BlobPhysical{Encoding: "zstd", StoredBytes: 1, PackEligible: true},
	)
	require.ErrorIs(t, err, corestore.ErrPhysicalAuthorityMissing)
	assert.Empty(t, missingNode.Kind)
	assert.Empty(t, missingVersion.ID)
	assert.False(t, missingChanged)
}

func TestWatchSourceLookupUsesPrimaryKeyAtArchiveScale(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	run := storetest.MustIngestRun(t, s, "watch", "sessions")
	_, err := s.IngestFileExact(ctx, run, s.RootID(),
		"session.jsonl", storetest.FakeHash("a1"), 1, "application/json", "daily/session.jsonl", "")
	require.NoError(t, err)

	tx, err := s.DB.BeginTx(ctx, nil)
	require.NoError(t, err)
	nodeStmt, err := tx.PrepareContext(ctx, `
		INSERT INTO nodes(parent_id,name,kind,current_version_id,created_at,modified_at)
		VALUES(?,?,'file',?,?,?)`)
	require.NoError(t, err)
	defer func() { require.NoError(t, nodeStmt.Close()) }()
	versionStmt, err := tx.PrepareContext(ctx, `
		INSERT INTO content_versions(
			version_id,node_id,blob_hash,size,mime_type,recorded_at,node_revision,
			introduced_operation_id,transition_kind,source_version_id
		) VALUES(?,?,?,?,?,?,1,?,'content_create',NULL)`)
	require.NoError(t, err)
	defer func() { require.NoError(t, versionStmt.Close()) }()
	watchStmt, err := tx.PrepareContext(ctx, `
		INSERT INTO watch_sources(watch_name,source_ref,node_id,blob_hash,size)
		VALUES(?,?,?,?,?)`)
	require.NoError(t, err)
	defer func() { require.NoError(t, watchStmt.Close()) }()
	const seeded = 20
	stamp := corestore.NowRFC3339()
	for i := range seeded {
		versionID, idErr := corestore.NewUUIDv4()
		require.NoError(t, idErr)
		operationID, idErr := corestore.NewUUIDv4()
		require.NoError(t, idErr)
		name := fmt.Sprintf("file-%05d", i)
		result, execErr := nodeStmt.ExecContext(
			ctx, s.RootID(), name, versionID, stamp, stamp,
		)
		require.NoError(t, execErr)
		nodeID, idErr := result.LastInsertId()
		require.NoError(t, idErr)
		_, err = versionStmt.ExecContext(
			ctx, versionID, nodeID, storetest.FakeHash("a1"), 1, "application/octet-stream", stamp, operationID,
		)
		require.NoError(t, err)
		_, err = watchStmt.ExecContext(
			ctx, "archive", name, nodeID, storetest.FakeHash("a1"), 1,
		)
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit())

	rows, err := s.DB.QueryContext(ctx, `
		EXPLAIN QUERY PLAN
		SELECT node_id, blob_hash, size FROM watch_sources
		WHERE watch_name = ? AND source_ref = ?`, "archive", fmt.Sprintf("file-%05d", seeded-1))
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var details []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		details = append(details, detail)
	}
	require.NoError(t, rows.Err())
	plan := strings.Join(details, "\n")
	assert.Contains(t, plan, "USING PRIMARY KEY")
	assert.NotContains(t, plan, "SCAN watch_sources")
}

func TestIngestAndProvenanceFactsAreImmutable(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ingestID := storetest.MustIngestRun(t, s, "cli", "source")
	node, added, err := s.IngestFile(t.Context(), ingestID, s.RootID(),
		"a.txt", storetest.FakeHash("a1"), 1, "text/plain", "/source/a.txt", "")
	require.NoError(t, err)
	require.True(t, added)

	_, err = s.DB.ExecContext(t.Context(), `UPDATE ingests SET source_desc='rewritten' WHERE id=?`, ingestID.ID())
	require.ErrorContains(t, err, "ingest records are immutable")
	_, err = s.DB.ExecContext(t.Context(), `UPDATE provenance SET original_path='/rewritten' WHERE node_id=?`, node.ID)
	require.ErrorContains(t, err, "provenance records are immutable")

	var sourceDesc, originalPath string
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT source_desc FROM ingests WHERE id=?`, ingestID.ID()).Scan(&sourceDesc))
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT original_path FROM provenance WHERE node_id=?`, node.ID).Scan(&originalPath))
	assert.Equal(t, "source", sourceDesc)
	assert.Equal(t, "/source/a.txt", originalPath)
}

func TestIngestIdempotencyUsesActiveProvenanceLeaf(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	ingestID := storetest.MustIngestRun(t, s, "cli", "source")
	node, added, err := s.IngestFile(ctx, ingestID, s.RootID(),
		"report.pdf", storetest.FakeHash("a1"), 1, "application/pdf", "/obsolete/report.pdf", "")
	require.NoError(t, err)
	require.True(t, added)

	var priorIdentity string
	require.NoError(t, s.DB.QueryRowContext(t.Context(),
		`SELECT identity FROM provenance WHERE node_id=?`, node.ID,
	).Scan(&priorIdentity))
	corrected := corestore.MetadataProvenance{
		Type: vaultrecord.MetadataProvenanceType, NodeID: node.ID, IngestID: ingestID.ID(),
		OriginalPath: "/corrected/renamed.pdf", Supersedes: &priorIdentity,
	}
	corrected.Identity, err = corestore.ProvenanceIdentity(corrected)
	require.NoError(t, err)
	storetest.MustExec(t, s.DB, `INSERT INTO provenance(
		identity,node_id,ingest_id,original_path,original_mtime,supersedes
	) VALUES(?,?,?,?,?,?)`, corrected.Identity, corrected.NodeID, corrected.IngestID,
		corrected.OriginalPath, corrected.OriginalMTime, corrected.Supersedes)

	// The active origin identifies the existing node even though its current
	// virtual name belongs to a different suffix family.
	skipped, added, err := s.IngestFile(ctx, ingestID, s.RootID(),
		"renamed.pdf", storetest.FakeHash("a1"), 1, "application/pdf", "/corrected/renamed.pdf", "")
	require.NoError(t, err)
	require.False(t, added)
	assert.Equal(t, node.ID, skipped.ID)

	// The obsolete origin no longer identifies this node. An identical file
	// imported from that basename is a distinct source and must not be skipped.
	imported, added, err := s.IngestFile(ctx, ingestID, s.RootID(),
		"report.pdf", storetest.FakeHash("a1"), 1, "application/pdf", "/other/report.pdf", "")
	require.NoError(t, err)
	require.True(t, added)
	assert.NotEqual(t, node.ID, imported.ID)
	assert.Equal(t, "report (2).pdf", imported.Name)
}

func TestBeginIngestAllocatesDistinctUUIDs(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	first := storetest.MustIngestRun(t, s, "cli", "first")
	second := storetest.MustIngestRun(t, s, "cli", "second")

	require.NoError(t, corestore.ValidateUUIDv4(first.ID()))
	require.NoError(t, corestore.ValidateUUIDv4(second.ID()))
	assert.NotEqual(t, first.ID(), second.ID())
}

func TestIngestRejectsNonUTF8MetadataBeforeCommit(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	ingestID := storetest.MustIngestRun(t, s, "cli", "valid source")
	invalid := "source-" + string([]byte{0xff})
	_, _, err := s.IngestFile(ctx, ingestID, s.RootID(),
		"valid.txt", storetest.FakeHash("a1"), 1, "text/plain", invalid, "")
	require.ErrorContains(t, err, "provenance original_path: not valid UTF-8")
	_, err = s.NodeByPath(ctx, "/valid.txt")
	require.ErrorIs(t, err, corestore.ErrNotFound)

	_, err = s.BeginIngest(ctx, "cli", invalid)
	require.ErrorContains(t, err, "ingest source_desc: not valid UTF-8")
	storetest.ExportMetadata(t, s)
}

func TestIngestFileDistinctSourceNamedLikeSuffix(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	ing := storetest.MustIngestRun(t, s, "cli", "test")

	// A real source file named like an auto-suffixed copy imports first...
	n1, added, err := s.IngestFile(ctx, ing, s.RootID(),
		"report (2).pdf", storetest.FakeHash("a1"), 1, "application/pdf", "/src/report (2).pdf", "")
	require.NoError(t, err)
	require.True(t, added)
	assert.Equal(t, "report (2).pdf", n1.Name)

	// ...and an identical-content report.pdf is a distinct source file,
	// not a re-import: it must land under its own name.
	n2, added, err := s.IngestFile(ctx, ing, s.RootID(),
		"report.pdf", storetest.FakeHash("a1"), 1, "application/pdf", "/src/report.pdf", "")
	require.NoError(t, err)
	require.True(t, added)
	assert.Equal(t, "report.pdf", n2.Name)

	// Re-running both converges: each skips against its own prior import.
	_, added, err = s.IngestFile(ctx, ing, s.RootID(),
		"report (2).pdf", storetest.FakeHash("a1"), 1, "application/pdf", "/src/report (2).pdf", "")
	require.NoError(t, err)
	assert.False(t, added)
	_, added, err = s.IngestFile(ctx, ing, s.RootID(),
		"report.pdf", storetest.FakeHash("a1"), 1, "application/pdf", "/src/report.pdf", "")
	require.NoError(t, err)
	assert.False(t, added)
}

func TestIngestFileMatchesURLBySourceNotName(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	dir := storetest.MustDir(t, s, s.RootID(), "urls")
	urlRun := storetest.MustIngestRun(t, s, "url", `{"version":1,"requested_url":"https://example.com/download?id=7","final_url":"https://example.com/filing.txt","fetched_at":"2026-10-01T12:34:56Z"}`)
	original, added, err := s.IngestFile(ctx, urlRun, dir.ID, "filing.txt", storetest.FakeHash("a1"), 1, "text/plain", "https://example.com/download?id=7", "")
	require.NoError(t, err)
	require.True(t, added)
	moved := storetest.MustMove(t, s, original.ID, dir.ID, "reviewed.txt", corestore.UnconditionalRev)
	before, err := s.NodeProvenance(ctx, moved.ID, 100, 0)
	require.NoError(t, err)
	retryRun := storetest.MustIngestRun(t, s, "url", `{"version":1,"requested_url":"https://example.com/download?id=7","final_url":"https://example.com/filing.txt","fetched_at":"2026-10-01T12:34:56Z"}`)
	skipped, added, err := s.IngestFile(ctx, retryRun, dir.ID, "changed-name.txt", storetest.FakeHash("a1"), 1, "text/plain", "https://example.com/download?id=7", "")
	require.NoError(t, err)
	assert.False(t, added)
	assert.Equal(t, moved.ID, skipped.ID)
	assert.Equal(t, moved.Revision, skipped.Revision)
	after, err := s.NodeProvenance(ctx, moved.ID, 100, 0)
	require.NoError(t, err)
	assert.Equal(t, before, after)
	mirrorRun := storetest.MustIngestRun(t, s, "url", `{"version":1,"requested_url":"https://example.com/download?id=8","final_url":"https://example.com/filing.txt","fetched_at":"2026-10-01T12:34:56Z"}`)
	_, added, err = s.IngestFile(ctx, mirrorRun, dir.ID, "filing.txt", storetest.FakeHash("a1"), 1, "text/plain", "https://example.com/download?id=8", "")
	require.NoError(t, err)
	require.True(t, added)
}

func TestIngestFileDoesNotMatchUnknownOriginOutsideNameFamily(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()

	manual := storetest.MustFile(t, s, s.RootID(), "other.bin", storetest.FakeHash("a1"), 1, "application/octet-stream")
	ingestID := storetest.MustIngestRun(t, s, "cli", "source")

	imported, added, err := s.IngestFile(ctx, ingestID, s.RootID(),
		"report.pdf", storetest.FakeHash("a1"), 1, "application/pdf", "/source/report.pdf", "")
	require.NoError(t, err)
	require.True(t, added)
	assert.NotEqual(t, manual.ID, imported.ID)
	assert.Equal(t, "report.pdf", imported.Name)
}

func TestIngestNameConflictsUseLiteralSuffixFamily(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, want string }{
		{"résumé_%[x].pdf", "résumé_%[x] (3).pdf"},
		{".notes", ".notes (3)"},
		{"report (2).pdf", "report (2) (3).pdf"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := tc.name
			s := storetest.New(t)
			ctx := t.Context()
			base, ext := vaultrecord.SplitSuffix(name)
			storetest.MustDir(t, s, s.RootID(), name)
			storetest.MustFile(t, s, s.RootID(), base+" (02)"+ext,
				storetest.FakeHash("a1"), 1, "application/octet-stream")
			// A noncanonical directory does not reserve the canonical ordinal.
			storetest.MustDir(t, s, s.RootID(), base+" (03)"+ext)
			storetest.MustDir(t, s, s.RootID(), base+" (3)"+ext+".other")
			run := storetest.MustIngestRun(t, s, "cli", "synthetic source")
			node, added, err := s.IngestFile(ctx, run, s.RootID(), name,
				storetest.FakeHash("b2"), 1, "application/octet-stream", "/source/"+name, "")
			require.NoError(t, err)
			require.True(t, added)
			require.Equal(t, tc.want, node.Name)
		})
	}
}

func TestIngestMatchesOnlyLiveCurrentContentInDestination(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"other directory", "trashed", "old version"} {
		t.Run(state, func(t *testing.T) {
			s := storetest.New(t)
			ctx := t.Context()
			run := storetest.MustIngestRun(t, s, "cli", "synthetic source")
			original, _, err := s.IngestFile(ctx, run, s.RootID(), "report.pdf",
				storetest.FakeHash("a1"), 1, "application/pdf", "/source/report.pdf", "")
			require.NoError(t, err)
			wantName := "report.pdf"
			switch state {
			case "other directory":
				dir := storetest.MustDir(t, s, s.RootID(), "other")
				storetest.MustMove(t, s, original.ID, dir.ID, original.Name, corestore.UnconditionalRev)
			case "trashed":
				storetest.MustTrash(t, s, original.ID, corestore.UnconditionalRev)
			case "old version":
				storetest.MustReplace(t, s, original.ID, corestore.UnconditionalRev,
					storetest.FakeHash("b2"), 1, "application/pdf")
				wantName = "report (2).pdf"
			}
			imported, added, err := s.IngestFile(ctx, run, s.RootID(), "report.pdf",
				storetest.FakeHash("a1"), 1, "application/pdf", "/source/report.pdf", "")
			require.NoError(t, err)
			require.True(t, added)
			require.NotEqual(t, original.ID, imported.ID)
			require.Equal(t, wantName, imported.Name)
		})
	}
}

func TestIngestFileExactTaggedRollsBackOnMissingTag(t *testing.T) {
	t.Parallel()
	for _, audited := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain", true: "audited"}[audited], func(t *testing.T) {
			s := storetest.New(t)
			parent := s.RootID()
			if audited {
				dir, err := s.MkdirAll(t.Context(), "/Receipts")
				require.NoError(t, err)
				parent = dir.ID
				storetest.SeedInitialAuditAuthority(t, s, parent)
			}
			storetest.MustTag(t, s, "café")
			storetest.MustTag(t, s, "2026")
			run := storetest.MustIngestRun(t, s, "watch", "receipts")
			for name, want := range map[string]error{"missing": corestore.ErrNotFound, "": vaultrecord.ErrInvalidTag} {
				_, err := s.IngestFileExactTagged(t.Context(), run, parent, "receipt.txt", storetest.FakeHash("a1"), 10, "text/plain", "receipt.txt", "", []string{"café", name}, false)
				require.ErrorIs(t, err, want)
				require.ErrorAs(t, err, new(*corestore.TagResolutionError))
				var retained int
				require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT (SELECT COUNT(*) FROM nodes WHERE name = 'receipt.txt') + (SELECT COUNT(*) FROM provenance WHERE original_path = 'receipt.txt')`).Scan(&retained))
				assert.Zero(t, retained)
			}
			node, err := s.IngestFileExactTagged(t.Context(), run, parent, "receipt.txt", storetest.FakeHash("a1"), 10, "text/plain", "receipt.txt", "", []string{"café", "cafe\u0301", "café", "2026"}, false)
			require.NoError(t, err)
			tags, total, err := s.NodeTags(t.Context(), node.ID, 10, 0)
			require.NoError(t, err)
			require.Equal(t, 2, total)
			assert.Equal(t, "café", tags[1].Name)
			require.NoError(t, s.ValidateMetadata(t.Context()))
		})
	}
}

func TestPDFWakeIgnoresWritesBeforeSubscription(t *testing.T) {
	t.Parallel()
	var signal corestore.WorkSignal
	signal.Notify()
	synctest.Test(t, func(t *testing.T) {
		require.Empty(t, signal.Channel())
	})
}
