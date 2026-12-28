package peoplestore_test

import (
	"bytes"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	docsqlite "go.kenn.io/docbank/sqlite"
	"go.kenn.io/docbank/sqlite/modernc"
)

func TestSourceMetadataGenerationsAreImmutableAndAttachmentFactsStayJoined(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	ingest := storetest.MustIngestRun(t, s, "cli", "/synthetic")
	node, _, err := s.IngestFile(ctx, ingest, s.RootID(), "report.PDF", storetest.FakeHash("a1"), 12,
		"application/pdf", "/synthetic/report.PDF", "2024-01-02T03:04:05Z")
	require.NoError(t, err)
	version := storetest.MustVersion(t, s, node.CurrentVersionID)

	metadata := document.SourceMetadataV1{ContractVersion: document.SourceMetadataContractV1,
		Fields: []document.SourceMetadataFieldV1{{Key: "title", Namespace: "pdf.info", SourceField: "Title",
			Value: document.SourceMetadataValueV1{Kind: document.SourceMetadataString, String: new("Report")}}}}
	canonical, _, err := document.MarshalSourceMetadataV1(metadata)
	require.NoError(t, err)
	generation, err := s.PublishSourceMetadata(ctx, version.BlobHash, storetest.FakeHash("f1"), canonical)
	require.NoError(t, err)
	assert.Equal(t, version.BlobHash, generation.SourceSHA256)

	view, err := s.ContentVersionSourceMetadata(ctx, version.ID)
	require.NoError(t, err)
	assert.Equal(t, "Report", *view.Metadata.Fields[0].Value.String)
	assert.Equal(t, "report.PDF", view.Attachment.Filename)
	assert.Equal(t, ".pdf", view.Attachment.Extension)
	assert.Equal(t, "/synthetic/report.PDF", view.Attachment.SourcePath)
	assert.NotContains(t, string(view.Generation.CanonicalJSON), "report.PDF")

	changed := metadata
	changed.Fields[0].Value.String = new("Changed")
	changedCanonical, _, err := document.MarshalSourceMetadataV1(changed)
	require.NoError(t, err)
	_, err = s.PublishSourceMetadata(ctx, version.BlobHash, storetest.FakeHash("f1"), changedCanonical)
	require.ErrorContains(t, err, "different evidence")

	other := storetest.MustFile(t, s, s.RootID(), "other.pdf", storetest.FakeHash("b2"), 4, "application/pdf")
	otherGeneration, err := s.PublishSourceMetadata(ctx, other.BlobHash, storetest.FakeHash("f1"), canonical)
	require.NoError(t, err)
	_, err = s.DB.ExecContext(t.Context(), `UPDATE source_metadata_heads SET generation_id=? WHERE source_sha256=?`,
		otherGeneration.GenerationID, version.BlobHash)
	require.Error(t, err, "a head must not select another original's evidence")
}

func checkSourceMetadataRepublicationSelectsRecordedGeneration(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	sourceSHA256 := storetest.FakeHash("a1")
	node := storetest.MustFile(t, s, s.RootID(), "source-a.pdf", sourceSHA256, 1, "application/pdf")
	_, before, err := s.VaultChanges(ctx, "", 500)
	require.NoError(t, err)
	metadataA := document.SourceMetadataV1{ContractVersion: document.SourceMetadataContractV1,
		Fields: []document.SourceMetadataFieldV1{{Key: "title", Namespace: "pdf.info", SourceField: "Title",
			Value: document.SourceMetadataValueV1{Kind: document.SourceMetadataString, String: new("A")}}}}
	canonicalA, _, err := document.MarshalSourceMetadataV1(metadataA)
	require.NoError(t, err)
	generationA, err := s.PublishSourceMetadata(ctx, sourceSHA256, storetest.FakeHash("f1"), canonicalA)
	require.NoError(t, err)

	metadataB := document.SourceMetadataV1{ContractVersion: document.SourceMetadataContractV1,
		Fields: []document.SourceMetadataFieldV1{{Key: "title", Namespace: "pdf.info", SourceField: "Title",
			Value: document.SourceMetadataValueV1{Kind: document.SourceMetadataString, String: new("B")}}}}
	canonicalB, _, err := document.MarshalSourceMetadataV1(metadataB)
	require.NoError(t, err)
	generationB, err := s.PublishSourceMetadata(ctx, sourceSHA256, storetest.FakeHash("f2"), canonicalB)
	require.NoError(t, err)

	active, activeMetadata, err := s.ActiveSourceMetadata(ctx, sourceSHA256)
	require.NoError(t, err)
	assert.Equal(t, generationB.GenerationID, active.GenerationID)
	assert.Equal(t, "B", *activeMetadata.Fields[0].Value.String)

	currentRetry, err := s.PublishSourceMetadata(ctx, sourceSHA256, storetest.FakeHash("f2"), canonicalB)
	require.NoError(t, err)
	assert.Equal(t, generationB.GenerationID, currentRetry.GenerationID)

	// New extractor identity still selects a head, but identical facts stay silent.
	_, unchangedCursor, err := s.VaultChanges(ctx, before, 500)
	require.NoError(t, err)
	fingerprintOnly, err := s.PublishSourceMetadata(ctx, sourceSHA256, storetest.FakeHash("f3"), canonicalB)
	require.NoError(t, err)
	active, _, err = s.ActiveSourceMetadata(ctx, sourceSHA256)
	require.NoError(t, err)
	require.Equal(t, fingerprintOnly.GenerationID, active.GenerationID)
	unchanged, _, err := s.VaultChanges(ctx, unchangedCursor, 500)
	require.NoError(t, err)
	require.Empty(t, unchanged)

	replayed, err := s.PublishSourceMetadata(ctx, sourceSHA256, storetest.FakeHash("f1"), canonicalA)
	require.NoError(t, err)
	assert.Equal(t, generationA.GenerationID, replayed.GenerationID)

	active, activeMetadata, err = s.ActiveSourceMetadata(ctx, sourceSHA256)
	require.NoError(t, err)
	assert.Equal(t, generationA.GenerationID, active.GenerationID)
	assert.Equal(t, "A", *activeMetadata.Fields[0].Value.String)
	var generationCount int
	require.NoError(t, s.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM source_metadata_generations WHERE source_sha256=$1`, sourceSHA256).Scan(&generationCount))
	assert.Equal(t, 3, generationCount)
	changes, _, err := s.VaultChanges(ctx, before, 500)
	require.NoError(t, err)
	require.Len(t, changes, 3) // A, B, then A again.
	for _, change := range changes {
		require.Equal(t, "processed", change.Kind)
		require.Equal(t, node.ID, change.NodeID)
	}
}

func TestSourceMetadataHeadAppearsWhenMissingForRecordedEvidence(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	sourceSHA256 := storetest.FakeHash("a1")
	storetest.MustFile(t, s, s.RootID(), "source-a.pdf", sourceSHA256, 1, "application/pdf")
	canonical, _, err := document.MarshalSourceMetadataV1(document.SourceMetadataV1{
		ContractVersion: document.SourceMetadataContractV1,
		Fields: []document.SourceMetadataFieldV1{{Key: "title", Namespace: "pdf.info", SourceField: "Title",
			Value: document.SourceMetadataValueV1{Kind: document.SourceMetadataString, String: new("A")}}}})
	require.NoError(t, err)
	generation, err := s.PublishSourceMetadata(ctx, sourceSHA256, storetest.FakeHash("f1"), canonical)
	require.NoError(t, err)
	storetest.MustExec(t, s.DB, `DELETE FROM source_metadata_heads WHERE source_sha256=?`, sourceSHA256)

	republished, err := s.PublishSourceMetadata(ctx, sourceSHA256, storetest.FakeHash("f1"), canonical)
	require.NoError(t, err)
	assert.Equal(t, generation.GenerationID, republished.GenerationID)
	active, _, err := s.ActiveSourceMetadata(ctx, sourceSHA256)
	require.NoError(t, err)
	assert.Equal(t, generation.GenerationID, active.GenerationID)
}

func checkHistoricalSourceMetadataOmitsCurrentAttachmentFacts(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	ingest := storetest.MustIngestRun(t, s, "cli", "/synthetic")
	node, _, err := s.IngestFile(ctx, ingest, s.RootID(), "original.pdf", storetest.FakeHash("a1"), 12,
		"application/pdf", "/synthetic/original.pdf", "2024-01-02T03:04:05Z")
	require.NoError(t, err)
	originalVersionID := node.CurrentVersionID
	canonical, _, err := document.MarshalSourceMetadataV1(document.SourceMetadataV1{
		ContractVersion: document.SourceMetadataContractV1})
	require.NoError(t, err)
	_, err = s.PublishSourceMetadata(ctx, node.BlobHash, storetest.FakeHash("f1"), canonical)
	require.NoError(t, err)

	node = storetest.MustMove(t, s, node.ID, s.RootID(), "renamed.pdf", node.Revision)
	storetest.MustReplace(t, s, node.ID, node.Revision, storetest.FakeHash("b2"), 13, "application/pdf")

	view, err := s.ContentVersionSourceMetadata(ctx, originalVersionID)
	require.NoError(t, err)
	assert.Equal(t, node.ID, view.Attachment.NodeID)
	assert.Equal(t, originalVersionID, view.Attachment.ContentVersionID)
	assert.Empty(t, view.Attachment.Filename)
	assert.Empty(t, view.Attachment.Extension)
	assert.Empty(t, view.Attachment.Path)
	assert.Empty(t, view.Attachment.SourcePath)
	assert.Empty(t, view.Attachment.FilesystemMTime)
	assert.Empty(t, view.Attachment.IngestedAt)
}

func checkTrashedSourceMetadataOmitsLiveAttachmentFacts(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	ingest := storetest.MustIngestRun(t, s, "cli", "/synthetic")
	node, _, err := s.IngestFile(ctx, ingest, s.RootID(), "report.pdf", storetest.FakeHash("a1"), 12,
		"application/pdf", "/synthetic/report.pdf", "2024-01-02T03:04:05Z")
	require.NoError(t, err)
	canonical, _, err := document.MarshalSourceMetadataV1(document.SourceMetadataV1{
		ContractVersion: document.SourceMetadataContractV1})
	require.NoError(t, err)
	_, err = s.PublishSourceMetadata(ctx, node.BlobHash, storetest.FakeHash("f1"), canonical)
	require.NoError(t, err)
	storetest.MustTrash(t, s, node.ID, node.Revision)

	view, err := s.ContentVersionSourceMetadata(ctx, node.CurrentVersionID)
	require.NoError(t, err)
	assert.Equal(t, node.ID, view.Attachment.NodeID)
	assert.Equal(t, node.CurrentVersionID, view.Attachment.ContentVersionID)
	assert.Empty(t, view.Attachment.Filename)
	assert.Empty(t, view.Attachment.Extension)
	assert.Empty(t, view.Attachment.Path)
	assert.Empty(t, view.Attachment.SourcePath)
	assert.Empty(t, view.Attachment.FilesystemMTime)
	assert.Empty(t, view.Attachment.IngestedAt)
}

func checkNodeSourceMetadataViewKeepsAttachmentCoordinatesTogether(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	node := storetest.MustFile(t, s, s.RootID(), "before.pdf", storetest.FakeHash("a1"), 12, "application/pdf")
	canonical, _, err := document.MarshalSourceMetadataV1(document.SourceMetadataV1{
		ContractVersion: document.SourceMetadataContractV1})
	require.NoError(t, err)
	_, err = s.PublishSourceMetadata(ctx, node.BlobHash, storetest.FakeHash("f1"), canonical)
	require.NoError(t, err)

	node = storetest.MustMove(t, s, node.ID, s.RootID(), "after.pdf", node.Revision)

	viewByID, err := s.NodeSourceMetadataViewByID(ctx, node.ID)
	require.NoError(t, err)
	require.NotNil(t, viewByID.SourceMetadata)
	assert.Equal(t, viewByID.Node.Name, viewByID.SourceMetadata.Attachment.Filename)
	assert.Equal(t, viewByID.Path, viewByID.SourceMetadata.Attachment.Path)

	viewByPath, err := s.NodeSourceMetadataViewByPath(ctx, "/after.pdf")
	require.NoError(t, err)
	require.NotNil(t, viewByPath.SourceMetadata)
	assert.Equal(t, viewByPath.Node.Name, viewByPath.SourceMetadata.Attachment.Filename)
	assert.Equal(t, viewByPath.Path, viewByPath.SourceMetadata.Attachment.Path)
}

func TestNodeSourceMetadataViewPinsPathAndEvidenceAcrossWrites(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	node := storetest.MustFile(t, s, s.RootID(), "before.pdf", storetest.FakeHash("a1"), 12, "application/pdf")
	canonical, _, err := document.MarshalSourceMetadataV1(document.SourceMetadataV1{
		ContractVersion: document.SourceMetadataContractV1,
	})
	require.NoError(t, err)
	before, err := s.PublishSourceMetadata(ctx, node.BlobHash, storetest.FakeHash("f1"), canonical)
	require.NoError(t, err)

	// Commit both changes after resolving the node, before the detail read
	// loads its path and metadata. All three must retain the original snapshot.
	view, err := s.NodeSourceMetadataView(ctx, func(tx *sql.Tx) (corestore.Node, error) {
		resolved, err := corestore.NodeByIDTx(t.Context(), tx, node.ID)
		require.NoError(t, err)
		storetest.MustMove(t, s, node.ID, s.RootID(), "after.pdf", node.Revision)
		_, err = s.PublishSourceMetadata(ctx, node.BlobHash, storetest.FakeHash("f2"), canonical)
		require.NoError(t, err)
		return resolved, nil
	})
	require.NoError(t, err)
	assert.Equal(t, "before.pdf", view.Node.Name)
	assert.Equal(t, "/before.pdf", view.Path)
	require.NotNil(t, view.SourceMetadata)
	assert.Equal(t, "/before.pdf", view.SourceMetadata.Attachment.Path)
	assert.Equal(t, before.GenerationID, view.SourceMetadata.Generation.GenerationID)

	after, err := s.NodeSourceMetadataViewByID(ctx, node.ID)
	require.NoError(t, err)
	assert.Equal(t, "/after.pdf", after.Path)
	require.NotNil(t, after.SourceMetadata)
	assert.NotEqual(t, before.GenerationID, after.SourceMetadata.Generation.GenerationID)
}

func TestNodeSourceMetadataViewReadsCommittedStateDuringWrite(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	node := storetest.MustFile(t, s, s.RootID(), "committed.pdf", storetest.FakeHash("a1"), 12, "application/pdf")
	canonical, _, err := document.MarshalSourceMetadataV1(document.SourceMetadataV1{
		ContractVersion: document.SourceMetadataContractV1})
	require.NoError(t, err)
	_, err = s.PublishSourceMetadata(t.Context(), node.BlobHash, storetest.FakeHash("f1"), canonical)
	require.NoError(t, err)
	writer, err := s.DB.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = writer.Rollback() }()
	_, err = writer.ExecContext(t.Context(), `UPDATE nodes SET name='pending.pdf' WHERE id=?`, node.ID)
	require.NoError(t, err)

	byID, err := s.NodeSourceMetadataViewByID(t.Context(), node.ID)
	require.NoError(t, err)
	byPath, err := s.NodeSourceMetadataViewByPath(t.Context(), "/committed.pdf")
	require.NoError(t, err)
	for _, view := range []peoplestore.NodeSourceMetadataView{byID, byPath} {
		require.Equal(t, "committed.pdf", view.Node.Name)
		require.Equal(t, "/committed.pdf", view.Path)
		require.NotNil(t, view.SourceMetadata)
		require.Equal(t, node.CurrentVersionID, view.SourceMetadata.Version.ID)
		require.Equal(t, "committed.pdf", view.SourceMetadata.Attachment.Filename)
		require.Equal(t, "/committed.pdf", view.SourceMetadata.Attachment.Path)
	}
	require.NoError(t, writer.Commit())
	committed, err := s.NodeSourceMetadataViewByID(t.Context(), node.ID)
	require.NoError(t, err)
	require.Equal(t, "pending.pdf", committed.Node.Name)
}

// Derived evidence must never take the primary node read down with it: a
// corrupt generation is omitted from stat and reported by the dedicated
// metadata read and by verification instead.
func TestNodeSourceMetadataViewOmitsCorruptEvidence(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	node := storetest.MustFile(t, s, s.RootID(), "evidence.pdf", storetest.FakeHash("a1"), 12, "application/pdf")
	canonical, _, err := document.MarshalSourceMetadataV1(document.SourceMetadataV1{
		ContractVersion: document.SourceMetadataContractV1})
	require.NoError(t, err)
	_, err = s.PublishSourceMetadata(ctx, node.BlobHash, storetest.FakeHash("f1"), canonical)
	require.NoError(t, err)
	storetest.MustExec(t, s.DB, `DROP TRIGGER source_metadata_generations_immutable_update`)
	storetest.MustExec(t, s.DB, `UPDATE source_metadata_generations SET checksum=?`, storetest.FakeHash("bad"))

	view, err := s.NodeSourceMetadataViewByID(ctx, node.ID)
	require.NoError(t, err, "stat survives corrupt derived evidence")
	assert.Nil(t, view.SourceMetadata)
	assert.Equal(t, "/evidence.pdf", view.Path)

	_, err = s.ContentVersionSourceMetadata(ctx, node.CurrentVersionID)
	require.ErrorIs(t, err, photostore.ErrSourceMetadataCorrupt)
	require.ErrorContains(t, s.ValidateMetadata(ctx), "source metadata")
}

func TestSourceMetadataJSONLRoundTripsAcrossSQLiteDrivers(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name   string
		driver docsqlite.Driver
	}{{"default", corestore.DefaultSQLiteDriver()}, {"pure Go", modernc.Driver{}}} {
		t.Run(testCase.name, func(t *testing.T) {
			source, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "source.db"), testCase.driver)
			require.NoError(t, err)
			defer func() { require.NoError(t, source.Close()) }()
			node := storetest.MustFile(t, source, source.RootID(), "report.pdf", storetest.FakeHash("a1"), 4, "application/pdf")
			canonical, _, err := document.MarshalSourceMetadataV1(document.SourceMetadataV1{ContractVersion: document.SourceMetadataContractV1,
				Fields: []document.SourceMetadataFieldV1{{Key: "title", Namespace: "pdf.info", SourceField: "Title", Value: document.SourceMetadataValueV1{Kind: document.SourceMetadataString, String: new("Round\u2028trip")}}}})
			require.NoError(t, err)
			generation, err := source.PublishSourceMetadata(t.Context(), node.BlobHash, storetest.FakeHash("f1"), canonical)
			require.NoError(t, err)
			exported := storetest.ExportMetadata(t, source)
			assert.Contains(t, string(exported), `"type":"source_metadata_generation"`)
			target, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "target.db"), testCase.driver)
			require.NoError(t, err)
			defer func() { require.NoError(t, target.Close()) }()
			require.NoError(t, target.ImportMetadata(t.Context(), bytes.NewReader(exported)))
			restored, metadata, err := target.ActiveSourceMetadata(t.Context(), node.BlobHash)
			require.NoError(t, err)
			assert.Equal(t, generation.GenerationID, restored.GenerationID)
			assert.Equal(t, "Round\u2028trip", *metadata.Fields[0].Value.String)
		})
	}
}

func checkMissingSourceMetadataTargetsAreFingerprintScopedAndResumable(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	ingest := storetest.MustIngestRun(t, s, "cli", "/synthetic")
	_, _, err := s.IngestFile(ctx, ingest, s.RootID(), "one.pdf", storetest.FakeHash("a1"), 3,
		"application/pdf", "/synthetic/one.pdf", "")
	require.NoError(t, err)

	targets, err := s.MissingSourceMetadataTargetsAfter(ctx, storetest.FakeHash("f1"), "", 10)
	require.NoError(t, err)
	require.Len(t, targets, 1)
	canonical, _, err := document.MarshalSourceMetadataV1(document.SourceMetadataV1{
		ContractVersion: document.SourceMetadataContractV1})
	require.NoError(t, err)
	_, err = s.PublishSourceMetadata(ctx, targets[0].SourceSHA256, storetest.FakeHash("f1"), canonical)
	require.NoError(t, err)
	targets, err = s.MissingSourceMetadataTargetsAfter(ctx, storetest.FakeHash("f1"), "", 10)
	require.NoError(t, err)
	assert.Empty(t, targets)
	targets, err = s.MissingSourceMetadataTargetsAfter(ctx, storetest.FakeHash("f2"), "", 10)
	require.NoError(t, err)
	assert.Len(t, targets, 1)
}

func TestMissingSourceMetadataTargetsCanAdvancePastAFailingHash(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	for index, hash := range []string{storetest.FakeHash("a1"), storetest.FakeHash("b2"), storetest.FakeHash("c3")} {
		storetest.MustFile(t, s, s.RootID(), "source-"+string(rune('a'+index))+".pdf", hash, 4, "application/pdf")
	}

	first, err := s.MissingSourceMetadataTargetsAfter(ctx, storetest.FakeHash("f1"), "", 1)
	require.NoError(t, err)
	require.Equal(t, []photostore.SourceMetadataTarget{{SourceSHA256: storetest.FakeHash("a1"), Size: 4}}, first)
	second, err := s.MissingSourceMetadataTargetsAfter(ctx, storetest.FakeHash("f1"), first[0].SourceSHA256, 1)
	require.NoError(t, err)
	assert.Equal(t, []photostore.SourceMetadataTarget{{SourceSHA256: storetest.FakeHash("b2"), Size: 4}}, second)
}

func checkMissingSourceMetadataTargetsIncludeDistinctRetainedContent(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	s := open(t)
	ctx := t.Context()
	file := storetest.MustFile(t, s, s.RootID(), "history.pdf", storetest.FakeHash("a1"), 3, "application/pdf")
	storetest.MustReplace(t, s, file.ID, file.Revision, storetest.FakeHash("b2"), 5, "application/pdf")
	storetest.MustFile(t, s, s.RootID(), "copy.pdf", storetest.FakeHash("b2"), 5, "application/pdf")
	trashed := storetest.MustFile(t, s, s.RootID(), "trash.pdf", storetest.FakeHash("c3"), 7, "application/pdf")
	storetest.MustTrash(t, s, trashed.ID, trashed.Revision)
	// Stored bytes without a retained content version are not backfill work.
	storetest.MustExec(t, s.DB, `INSERT INTO blobs(hash,size,created_at) VALUES($1,$2,$3)`,
		storetest.FakeHash("01"), 11, corestore.NowRFC3339())

	targets, err := s.MissingSourceMetadataTargetsAfter(ctx, storetest.FakeHash("f1"), "", 3)
	require.NoError(t, err)
	require.Equal(t, []photostore.SourceMetadataTarget{
		{SourceSHA256: storetest.FakeHash("a1"), Size: 3},
		{SourceSHA256: storetest.FakeHash("b2"), Size: 5},
		{SourceSHA256: storetest.FakeHash("c3"), Size: 7},
	}, targets)
	targets, err = s.MissingSourceMetadataTargetsAfter(ctx, storetest.FakeHash("f1"), storetest.FakeHash("b2"), 2)
	require.NoError(t, err)
	require.Equal(t, []photostore.SourceMetadataTarget{{SourceSHA256: storetest.FakeHash("c3"), Size: 7}}, targets)
}
