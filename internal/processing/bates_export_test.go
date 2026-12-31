package processing

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-pdf/fpdf"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/packagetest"
	"go.kenn.io/docbank/internal/pdfstamp"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/sqlite"
	"go.kenn.io/kit/packstore"
)

func TestBatesExportPublishesSelectedPagesBeforeCommittingAllocation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	vault := t.TempDir()
	dbPath := filepath.Join(vault, "docbank.db")
	catalog := mustOpenStore(t, dbPath)
	t.Cleanup(func() { require.NoError(t, catalog.Close()) })
	blobs := mustBlobs(t, store.NewPackCatalog(catalog), filepath.Join(vault, "blobs"))
	t.Cleanup(func() { require.NoError(t, blobs.Close()) })

	source := batesEightPagePDF(t)
	written := mustWriteBlob(t, blobs, bytes.NewReader(source))
	physical := processingBlobPhysical(t, written)
	node := mustFile(t, catalog, catalog.RootID(), "eight-pages.pdf", written.Hash, written.Size, "application/pdf", physical)
	batesPutPageDocument(t, dbPath, node.CurrentVersionID, written.Hash, written.Size, 8)
	childNode := mustFile(t, catalog, catalog.RootID(), "child-eight-pages.pdf", written.Hash, written.Size, "application/pdf", physical)
	batesPutPageDocument(t, dbPath, childNode.CurrentVersionID, written.Hash, written.Size, 8)
	occurrence := strings.Repeat("a", 32)
	childOccurrence := strings.Repeat("b", 32)
	snapshot, err := catalog.SealCollectionSnapshot(ctx, productionstore.SnapshotSealRequest{SnapshotID: uuid.NewString(), Members: []querystore.CollectionSnapshotMember{
		{Ordinal: 1, OccurrenceID: occurrence, NodeID: node.ID, ContentVersionID: node.CurrentVersionID,
			BlobSHA256: written.Hash, Size: written.Size, FamilyID: occurrence, FamilyOrder: 1,
			DisplayName: node.Name, FrozenFieldsJSON: "{}", DocumentKind: "other",
			SelectedSourcePages: []int{3, 6}, SelectedPDFSHA256: written.Hash, SourcePageCount: 8},
		{Ordinal: 2, OccurrenceID: childOccurrence, NodeID: childNode.ID, ContentVersionID: childNode.CurrentVersionID,
			BlobSHA256: written.Hash, Size: written.Size, FamilyID: occurrence, ParentOccurrenceID: occurrence, FamilyOrder: 2,
			DisplayName: childNode.Name, FrozenFieldsJSON: "{}", DocumentKind: "other",
			SelectedSourcePages: []int{8}, SelectedPDFSHA256: written.Hash, SourcePageCount: 8},
	}})
	require.NoError(t, err)
	namespace, err := catalog.EnsureBatesNamespace(ctx, "OUR", "", 6)
	require.NoError(t, err)
	recipe := batesExportRecipe(namespace, 41)
	recipeSHA, err := recipe.SHA256()
	require.NoError(t, err)
	allocation, err := catalog.ReserveBatesRange(ctx, productionstore.BatesPlanRequest{
		OperationID: uuid.NewString(), NamespaceID: namespace.NamespaceID, SnapshotID: snapshot.SnapshotID,
		RecipeSHA256: recipeSHA, StartAt: 41, Pages: []productionstore.BatesPageInput{
			{OccurrenceID: occurrence, UnstampedSHA256: written.Hash, SourcePage: 3, VerifiedPageCount: 8},
			{OccurrenceID: occurrence, UnstampedSHA256: written.Hash, SourcePage: 6, VerifiedPageCount: 8},
			{OccurrenceID: childOccurrence, UnstampedSHA256: written.Hash, SourcePage: 8, VerifiedPageCount: 8},
		},
	})
	require.NoError(t, err)

	artifact, err := PublishBatesExport(ctx, catalog, blobs, allocation.AllocationID, recipe)
	require.NoError(t, err)
	require.Equal(t, "verified", artifact.State)
	require.Equal(t, 3, artifact.PageCount)
	require.Equal(t, []productionstore.BatesArtifactPage{
		{Ordinal: 1, OccurrenceID: occurrence, SourceBlobSHA256: written.Hash, SourcePage: 3, OutputPage: 1, Label: "OUR000041"},
		{Ordinal: 2, OccurrenceID: occurrence, SourceBlobSHA256: written.Hash, SourcePage: 6, OutputPage: 2, Label: "OUR000042"},
		{Ordinal: 3, OccurrenceID: childOccurrence, SourceBlobSHA256: written.Hash, SourcePage: 8, OutputPage: 3, Label: "OUR000043"},
	}, artifact.Pages)
	require.NotEqual(t, written.Hash, artifact.BlobSHA256)
	committed, err := catalog.BatesAllocation(ctx, allocation.AllocationID)
	require.NoError(t, err)
	require.Equal(t, "committed", committed.State)

	read, size, err := blobs.OpenStreamContext(ctx, artifact.BlobSHA256)
	require.NoError(t, err)
	output, err := io.ReadAll(read)
	require.NoError(t, err)
	require.Equal(t, size, int64(len(output)))
	require.NoError(t, read.Close())
	require.True(t, read.Verified())
	verified, err := pdfstamp.VerifyStamped(ctx, output, []pdfstamp.PageLabel{
		{SourcePage: 3, Label: "OUR000041"}, {SourcePage: 6, Label: "OUR000042"}, {SourcePage: 8, Label: "OUR000043"},
	})
	require.NoError(t, err)
	require.Equal(t, 3, verified.PageCount)
	if os.Getenv("DOCBANK_PDFSTAMP_QUALIFY") == "1" {
		visible, err := packagetest.PDFText(ctx, output)
		require.NoError(t, err)
		for _, want := range []string{"SOURCE PAGE 03", "SOURCE PAGE 06", "SOURCE PAGE 08"} {
			require.Contains(t, visible, want)
		}
	}

	retry, err := PublishBatesExport(ctx, catalog, blobs, allocation.AllocationID, recipe)
	require.NoError(t, err)
	require.Equal(t, artifact, retry)
	secondRecipe := batesExportRecipe(namespace, 44)
	secondRecipeSHA, err := secondRecipe.SHA256()
	require.NoError(t, err)
	secondAllocation, err := catalog.ReserveBatesRange(ctx, productionstore.BatesPlanRequest{
		OperationID: uuid.NewString(), NamespaceID: namespace.NamespaceID, SnapshotID: snapshot.SnapshotID,
		RecipeSHA256: secondRecipeSHA, StartAt: 44, Pages: []productionstore.BatesPageInput{
			{OccurrenceID: occurrence, UnstampedSHA256: written.Hash, SourcePage: 3, VerifiedPageCount: 8},
			{OccurrenceID: occurrence, UnstampedSHA256: written.Hash, SourcePage: 6, VerifiedPageCount: 8},
			{OccurrenceID: childOccurrence, UnstampedSHA256: written.Hash, SourcePage: 8, VerifiedPageCount: 8},
		},
	})
	require.NoError(t, err)
	secondArtifact, err := PublishBatesExport(ctx, catalog, blobs, secondAllocation.AllocationID, secondRecipe)
	require.NoError(t, err)

	db, err := corestore.DefaultSQLiteDriver().Open(dbPath, sqlite.OpenOptions{Access: sqlite.ReadWriteExisting, TransactionMode: sqlite.Deferred})
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `DROP TRIGGER bates_artifacts_immutable_update`)
	require.NoError(t, err)
	artifact.CreatedAt = "2026-09-21T12:02:00.000000000Z"
	secondArtifact.CreatedAt = "2026-09-21T12:01:00.000000000Z"
	_, err = db.ExecContext(ctx, `UPDATE bates_artifacts SET created_at=? WHERE artifact_id=?`, artifact.CreatedAt, artifact.ArtifactID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE bates_artifacts SET created_at=? WHERE artifact_id=?`, secondArtifact.CreatedAt, secondArtifact.ArtifactID)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `CREATE TRIGGER bates_artifacts_immutable_update
		BEFORE UPDATE ON bates_artifacts BEGIN
			SELECT RAISE(ABORT, 'Bates artifacts are immutable');
		END`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	history, err := catalog.BatesArtifacts(ctx, "", 10)
	require.NoError(t, err)
	require.Len(t, history, 2)
	require.Equal(t, []string{secondArtifact.ArtifactID, artifact.ArtifactID},
		[]string{history[0].ArtifactID, history[1].ArtifactID})
	firstPage, err := catalog.BatesArtifacts(ctx, "", 1)
	require.NoError(t, err)
	require.Len(t, firstPage, 1)
	require.Equal(t, secondArtifact.ArtifactID, firstPage[0].ArtifactID)
	secondPage, err := catalog.BatesArtifacts(ctx, firstPage[0].ArtifactID, 1)
	require.NoError(t, err)
	require.Len(t, secondPage, 1)
	require.Equal(t, artifact.ArtifactID, secondPage[0].ArtifactID)

	var metadata bytes.Buffer
	require.NoError(t, catalog.ExportMetadata(ctx, &metadata))
	restored := mustOpenStore(t, filepath.Join(t.TempDir(), "restored.db"))
	t.Cleanup(func() { require.NoError(t, restored.Close()) })
	require.NoError(t, restored.ImportMetadata(ctx, bytes.NewReader(metadata.Bytes())))
	restoredArtifact, err := restored.BatesArtifact(ctx, allocation.AllocationID)
	require.NoError(t, err)
	require.Equal(t, artifact, restoredArtifact)
}

func TestConcurrentBatesExportRetriesConvergeOnOneArtifact(t *testing.T) {
	t.Parallel()
	env := newBatesExportFixture(t)
	var artifacts [2]productionstore.BatesArtifact
	var errs [2]error
	start := make(chan struct{})
	var wait sync.WaitGroup
	for index := range 2 {
		wait.Go(func() {
			<-start
			artifacts[index], errs[index] = PublishBatesExport(t.Context(), env.catalog, env.blobs, env.allocationID, env.recipe)
		})
	}
	close(start)
	wait.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.Equal(t, artifacts[0], artifacts[1])
}

func TestBatesExportNormalizesDefaultedRecipeBeforeStoringIt(t *testing.T) {
	t.Parallel()
	env := newBatesExportFixture(t)
	defaulted := env.recipe
	defaulted.Position = ""

	artifact, err := PublishBatesExport(t.Context(), env.catalog, env.blobs, env.allocationID, defaulted)

	require.NoError(t, err)
	require.Equal(t, "verified", artifact.State)
	retry, err := PublishBatesExport(t.Context(), env.catalog, env.blobs, env.allocationID, env.recipe)
	require.NoError(t, err)
	require.Equal(t, artifact, retry)
	data, read, err := ReadBatesExport(t.Context(), env.catalog, env.blobs, env.allocationID)
	require.NoError(t, err)
	require.Equal(t, artifact, read)
	require.Equal(t, artifact.Size, int64(len(data)))
}

type batesExportFixtureValue struct {
	catalog      *store.Store
	blobs        *blob.Store
	allocationID string
	recipe       pdfstamp.Recipe
}

func newBatesSourceFixture(t *testing.T, name string, source []byte, pageCount int, selected []int) (*store.Store, *blob.Store, productionstore.BatesPlanRequest) {
	t.Helper()
	ctx := t.Context()
	vault := t.TempDir()
	dbPath := filepath.Join(vault, "docbank.db")
	catalog := mustOpenStore(t, dbPath)
	t.Cleanup(func() { require.NoError(t, catalog.Close()) })
	blobs := mustBlobs(t, store.NewPackCatalog(catalog), filepath.Join(vault, "blobs"))
	t.Cleanup(func() { require.NoError(t, blobs.Close()) })
	written := mustWriteBlob(t, blobs, bytes.NewReader(source))
	node := mustFile(t, catalog, catalog.RootID(), name, written.Hash, written.Size,
		"application/pdf", processingBlobPhysical(t, written))
	batesPutPageDocument(t, dbPath, node.CurrentVersionID, written.Hash, written.Size, pageCount)
	occurrence := strings.Repeat("e", 32)
	snapshot, err := catalog.SealCollectionSnapshot(ctx, productionstore.SnapshotSealRequest{SnapshotID: uuid.NewString(), Members: []querystore.CollectionSnapshotMember{{
		Ordinal: 1, OccurrenceID: occurrence, NodeID: node.ID, ContentVersionID: node.CurrentVersionID,
		BlobSHA256: written.Hash, Size: written.Size, FamilyID: occurrence, FamilyOrder: 1,
		DisplayName: node.Name, FrozenFieldsJSON: "{}", DocumentKind: "other",
		SelectedSourcePages: selected, SelectedPDFSHA256: written.Hash, SourcePageCount: pageCount,
	}}})
	require.NoError(t, err)
	plan := productionstore.BatesPlanRequest{SnapshotID: snapshot.SnapshotID}
	for _, page := range selected {
		plan.Pages = append(plan.Pages, productionstore.BatesPageInput{OccurrenceID: occurrence, UnstampedSHA256: written.Hash, SourcePage: page, VerifiedPageCount: pageCount})
	}
	return catalog, blobs, plan
}

func newBatesExportFixture(t *testing.T) batesExportFixtureValue {
	t.Helper()
	ctx := t.Context()
	catalog, blobs, plan := newBatesSourceFixture(t, "eight-pages.pdf", batesEightPagePDF(t), 8, []int{3, 6, 8})
	namespace, err := catalog.EnsureBatesNamespace(ctx, "CON", "", 6)
	require.NoError(t, err)
	recipe := batesExportRecipe(namespace, 1)
	recipeSHA, err := recipe.SHA256()
	require.NoError(t, err)
	plan.OperationID = uuid.NewString()
	plan.NamespaceID = namespace.NamespaceID
	plan.RecipeSHA256 = recipeSHA
	plan.StartAt = 1
	allocation, err := catalog.ReserveBatesRange(ctx, plan)
	require.NoError(t, err)
	return batesExportFixtureValue{catalog: catalog, blobs: blobs, allocationID: allocation.AllocationID, recipe: recipe}
}

func batesEightPagePDF(t *testing.T) []byte {
	t.Helper()
	pdf := fpdf.NewCustom(&fpdf.InitType{UnitStr: "pt", Size: fpdf.SizeType{Wd: 612, Ht: 792}})
	pdf.SetFont("Helvetica", "", 16)
	for page := 1; page <= 8; page++ {
		pdf.AddPage()
		pdf.SetXY(72, 72)
		pdf.Cell(250, 25, fmt.Sprintf("SOURCE PAGE %02d", page))
	}
	var output bytes.Buffer
	require.NoError(t, pdf.Output(&output))
	return output.Bytes()
}

func batesPutPageDocument(t *testing.T, dbPath, versionID, hash string, size int64, pages int) {
	t.Helper()
	db, err := corestore.DefaultSQLiteDriver().Open(dbPath, sqlite.OpenOptions{Access: sqlite.ReadWriteExisting, TransactionMode: sqlite.Deferred})
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	source := document.PageSource{VersionID: versionID, SHA256: hash, Size: size}
	frames := make([]document.PageFrameV1, pages)
	for index := range frames {
		frames[index], err = document.NewPDFPageFrame(source, index+1, [4]float64{0, 0, 612, 792}, [4]float64{0, 0, 612, 792}, 0)
		require.NoError(t, err)
	}
	encoded, checksum, err := document.MarshalPageDocumentV1(document.PageDocumentV1{Contract: document.PageFrameContractV1, Source: source, PageCount: pages, Frames: frames})
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO page_documents(version_id,canonical_json,checksum) VALUES(?,?,?)`, versionID, encoded, checksum)
	require.NoError(t, err)
	for _, frame := range frames {
		frameJSON, frameChecksum, frameErr := document.MarshalPageFrameV1(frame)
		require.NoError(t, frameErr)
		_, frameErr = db.ExecContext(t.Context(), `INSERT INTO page_frames(version_id,page,canonical_json,checksum) VALUES(?,?,?,?)`, versionID, frame.Page, frameJSON, frameChecksum)
		require.NoError(t, frameErr)
	}
}

func batesExportRecipe(namespace productionstore.BatesNamespace, start int) pdfstamp.Recipe {
	return pdfstamp.Recipe{Contract: pdfstamp.RecipeContractV1, NamespaceID: namespace.NamespaceID,
		Prefix: namespace.Prefix, Suffix: namespace.Suffix, Padding: namespace.Padding, StartAt: start,
		Position: "bottom-right", MarginPoints: 24, FontName: "Helvetica", FontSizePoints: 9,
		Color: "#000000", Opacity: 1, Units: "point", RotationPolicy: "follow_page",
		EngineIdentity: pdfstamp.EngineIdentity{Name: "pdfcpu", Version: "v0.16.4", API: "AddWatermarksMap", Options: []string{"onTop=true", "update=restamp"}}}
}

func TestBatesExportRejectsRestamp(t *testing.T) {
	t.Parallel()
	env := newBatesExportFixture(t)
	restamp := env.recipe
	restamp.Restamp = true

	_, err := PublishBatesExport(t.Context(), env.catalog, env.blobs, env.allocationID, restamp)

	require.ErrorIs(t, err, productionstore.ErrInvalidBatesRequest)
	_, err = env.catalog.BatesArtifact(t.Context(), env.allocationID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestCheckBatesSourcesRefusesPDFsTheStamperRejects(t *testing.T) {
	t.Parallel()
	env := newBatesExportFixture(t)
	_, pages, err := env.catalog.BatesPublicationPlan(t.Context(), env.allocationID)
	require.NoError(t, err)
	inputs := []productionstore.BatesPageInput{{OccurrenceID: pages[0].OccurrenceID, UnstampedSHA256: pages[0].SourceBlobSHA256,
		SourcePage: pages[0].SourcePage}}
	_, err = inspectBatesSources(t.Context(), env.blobs, env.catalog, inputs)
	require.NoError(t, err)

	// Queue the annotated PDF behind a full set of valid sources.
	for i := range 3 {
		data := fmt.Appendf(batesEightPagePDF(t), "\n%% source %d\n", i)
		written := mustWriteBlob(t, env.blobs, bytes.NewReader(data))
		mustFile(t, env.catalog, env.catalog.RootID(), fmt.Sprintf("source-%d.pdf", i),
			written.Hash, written.Size, "application/pdf", processingBlobPhysical(t, written))
		inputs = append(inputs, productionstore.BatesPageInput{UnstampedSHA256: written.Hash, SourcePage: 1})
	}
	_, err = inspectBatesSources(t.Context(), env.blobs, env.catalog, inputs)
	require.NoError(t, err)

	annotated := fpdf.NewCustom(&fpdf.InitType{UnitStr: "pt", Size: fpdf.SizeType{Wd: 612, Ht: 792}})
	annotated.AddPage()
	annotated.LinkString(72, 72, 200, 20, "https://example.com/synthetic")
	var source bytes.Buffer
	require.NoError(t, annotated.Output(&source))
	written := mustWriteBlob(t, env.blobs, bytes.NewReader(source.Bytes()))
	mustFile(t, env.catalog, env.catalog.RootID(), "annotated.pdf", written.Hash, written.Size,
		"application/pdf", processingBlobPhysical(t, written))
	inputs = append(inputs, productionstore.BatesPageInput{UnstampedSHA256: written.Hash, SourcePage: 1})

	failed, err := inspectBatesSources(t.Context(), env.blobs, env.catalog, inputs)

	var refusal *pdfstamp.SourceRefusalError
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, written.Hash, failed.UnstampedSHA256)
	require.ErrorContains(t, err, "flatten annotations")

	// The missing blob fails on open while the annotated PDF needs a worker.
	_, err = inspectBatesSources(t.Context(), env.blobs, env.catalog, []productionstore.BatesPageInput{
		{UnstampedSHA256: written.Hash, SourcePage: 1},
		{UnstampedSHA256: strings.Repeat("0", 64), SourcePage: 1},
	})
	require.ErrorContains(t, err, "flatten annotations")
}

//nolint:paralleltest // Changes the process-wide PDF worker executable.
func TestCheckBatesSourcesPreservesInspectionFailure(t *testing.T) {
	t.Run("invalid PDF", func(t *testing.T) {
		ctx := t.Context()
		catalog, blobs, plan := newBatesSourceFixture(t, "invalid.pdf", []byte("invalid PDF"), 1, []int{1})
		err := CheckBatesSources(ctx, blobs, catalog, plan)
		require.ErrorIs(t, err, productionstore.ErrBatesSourceUnstampable)
		require.EqualError(t, err, `Cannot Bates-stamp "invalid.pdf": Docbank couldn't check this PDF. Try again; if it fails again, replace it with a freshly saved copy, keep the same filename, and import the package again under a new package name.`)
	})
	t.Run("worker cannot start", func(t *testing.T) {
		catalog, blobs, plan := newBatesSourceFixture(t, "scan.pdf", batesEightPagePDF(t), 8, []int{1})
		// Fail before the worker reads any input. Closing without verifying
		// would report an incomplete storage read instead of naming the PDF.
		pdfstamp.ConfigureWorker(filepath.Join(t.TempDir(), "missing-worker"))
		t.Cleanup(func() { pdfstamp.ConfigureWorker("") })

		err := CheckBatesSources(t.Context(), blobs, catalog, plan)
		require.ErrorIs(t, err, productionstore.ErrBatesSourceUnstampable)
		require.ErrorContains(t, err, `Cannot Bates-stamp "scan.pdf"`)
	})
	for _, tc := range []struct {
		name    string
		partial bool
		want    error
	}{
		{"worker times out after reading", false, productionstore.ErrBatesSourceUnstampable},
		{"storage stalls during read", true, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				_, blobs, plan := newBatesSourceFixture(t, "slow.pdf", batesEightPagePDF(t), 8, []int{1})
				stalled := func(ctx context.Context, source io.Reader, size int64) (int, error) {
					if tc.partial {
						size /= 2
					}
					_, err := io.CopyN(io.Discard, source, size)
					require.NoError(t, err)
					<-ctx.Done()
					return 0, ctx.Err()
				}

				err := checkBatesSource(t.Context(), blobs, plan.Pages[0].UnstampedSHA256, stalled)
				require.ErrorIs(t, err, tc.want)
				if tc.partial {
					require.NotErrorIs(t, err, productionstore.ErrBatesSourceUnstampable)
				}
			})
		})
	}
}

type stalledBatesCatalog struct {
	*store.PackCatalog

	opened chan packstore.Hash
}

func (s stalledBatesCatalog) ResolveLocations(ctx context.Context, hash packstore.Hash) (packstore.Resolution, error) {
	if s.opened != nil {
		s.opened <- hash
	}
	<-ctx.Done()
	return packstore.Resolution{}, ctx.Err()
}

func TestCheckBatesSourcesGivesUpOnStalledStorage(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		vault := t.TempDir()
		catalog := mustOpenStore(t, filepath.Join(vault, "docbank.db"))
		defer func() { require.NoError(t, catalog.Close()) }()
		blobs := mustBlobs(t, stalledBatesCatalog{PackCatalog: store.NewPackCatalog(catalog)}, filepath.Join(vault, "blobs"))
		defer func() { require.NoError(t, blobs.Close()) }()

		ctx, cancel := context.WithTimeout(t.Context(), batesWorkerTimeout+time.Second)
		defer cancel()
		_, err := inspectBatesSources(ctx, blobs, catalog, []productionstore.BatesPageInput{{UnstampedSHA256: strings.Repeat("0", 64), SourcePage: 1}})

		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NoError(t, ctx.Err())
	})
}

func TestCheckBatesSourcesLimitsConcurrentBytes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		size  int64
		want  int
		ahead int
	}{
		{"large", pdfstamp.MaxOutputBytes, 1, 4},
		{"medium", pdfstamp.MaxOutputBytes / 2, 2, 4},
		{"tiny", 1, 4, 0},
		{"small", pdfstamp.MaxOutputBytes / 4, 4, 0},
		{"oversized", pdfstamp.MaxOutputBytes + 1, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				vault := t.TempDir()
				catalog := mustOpenStore(t, filepath.Join(vault, "docbank.db"))
				defer func() { require.NoError(t, catalog.Close()) }()
				pages := make([]productionstore.BatesPageInput, 7)
				opened := make(chan packstore.Hash, len(pages))
				blobs := mustBlobs(t, stalledBatesCatalog{store.NewPackCatalog(catalog), opened}, filepath.Join(vault, "blobs"))
				defer func() { require.NoError(t, blobs.Close()) }()
				for i := range pages {
					hash := fmt.Sprintf("%064x", i+1)
					mustFile(t, catalog, catalog.RootID(), fmt.Sprintf("%d.pdf", i), hash, tc.size, "application/pdf")
					pages[i] = productionstore.BatesPageInput{UnstampedSHA256: hash, SourcePage: 1}
				}
				// Repeat sources on both sides of the admission boundary.
				inputs := slices.Concat(pages[:3], pages[1:])
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan error, 1)
				go func() {
					_, err := inspectBatesSources(ctx, blobs, catalog, inputs)
					done <- err
				}()
				synctest.Wait()
				cancel()
				require.ErrorIs(t, <-done, context.Canceled)
				// Both inspections and read-ahead resolve the catalog location.
				close(opened)
				var got, want []packstore.Hash
				for hash := range opened {
					got = append(got, hash)
				}
				for _, page := range pages[:tc.want+tc.ahead] {
					want = append(want, packstore.Hash(page.UnstampedSHA256))
				}
				require.ElementsMatch(t, want, got)
			})
		})
	}
}

func TestCheckBatesSourcesRejectsDamagedStorage(t *testing.T) {
	t.Parallel()
	vault := t.TempDir()
	catalog := mustOpenStore(t, filepath.Join(vault, "docbank.db"))
	defer func() { require.NoError(t, catalog.Close()) }()
	dir := filepath.Join(vault, "blobs")
	blobs := mustBlobs(t, store.NewPackCatalog(catalog), dir)
	defer func() { require.NoError(t, blobs.Close()) }()
	data := append(batesEightPagePDF(t), "\n% a\n"...)
	written := mustWriteBlob(t, blobs, bytes.NewReader(data))
	mustFile(t, catalog, catalog.RootID(), "source.pdf", written.Hash, written.Size, "application/pdf", processingBlobPhysical(t, written))
	layout, err := packstore.NewLayout(dir, packstore.LayoutOptions{Staging: packstore.StagingStoreDirectory, StagingDir: "tmp"})
	require.NoError(t, err)
	hash, err := packstore.ParseHash(written.Hash)
	require.NoError(t, err)
	data[len(data)-2] = 'b'
	require.NoError(t, os.WriteFile(layout.LoosePath(hash), data, 0o600))
	err = checkBatesSource(t.Context(), blobs, written.Hash, pdfstamp.InspectSupervised)
	require.ErrorIs(t, err, packstore.ErrContentMismatch)
	require.NotErrorIs(t, err, productionstore.ErrBatesSourceUnstampable)
}
