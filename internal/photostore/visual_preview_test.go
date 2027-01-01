package photostore_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/auditstore"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/kit/packstore"
)

func TestVisualPreviewReadyPublicationRequiresPhysicalReceipt(t *testing.T) {
	t.Parallel()
	for _, publish := range []struct {
		name       string
		activeHead bool
	}{{"head", true}, {"generation", false}} {
		t.Run(publish.name, func(t *testing.T) {
			s := storetest.New(t)
			node := storetest.MustFile(t, s, s.RootID(), "photo.raw", storetest.FakeHash("11"), 12, "image/x-raw")
			canonical := storetest.ReadyVisualPreview(t, node.BlobHash, storetest.FakeHash("22"), 9)
			write := s.PublishVisualPreviewGeneration
			if publish.activeHead {
				write = s.PublishVisualPreview
			}
			_, err := write(t.Context(), node.CurrentVersionID, canonical, nil)
			require.ErrorContains(t, err, "ready visual preview requires physical blob authority")
			first, err := write(t.Context(), node.CurrentVersionID, canonical, &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9})
			require.NoError(t, err)
			before, beforeErr := s.ContentVersionVisualPreview(t.Context(), node.CurrentVersionID)
			_, err = write(t.Context(), node.CurrentVersionID, canonical, nil)
			require.ErrorContains(t, err, "ready visual preview requires physical blob authority")
			after, afterErr := s.ContentVersionVisualPreview(t.Context(), node.CurrentVersionID)
			require.Equal(t, beforeErr, afterErr)
			require.Equal(t, before, after)
			stored, err := s.VisualPreviewGenerationByRecipe(t.Context(), node.CurrentVersionID, first.RecipeFingerprint)
			require.NoError(t, err)
			require.Equal(t, first.GenerationID, stored.GenerationID)
		})
	}
}

func checkVisualPreviewPublicationIsExactVersionAndIdempotent(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	node := storetest.MustFile(t, s, s.RootID(), "photo.raw", storetest.FakeHash("11"), 12, "image/x-raw")
	canonical := storetest.ReadyVisualPreview(t, node.BlobHash, storetest.FakeHash("22"), 9)
	physical := &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9}

	first, err := s.PublishVisualPreview(t.Context(), node.CurrentVersionID, canonical, physical)
	require.NoError(t, err)
	retry, err := s.PublishVisualPreview(t.Context(), node.CurrentVersionID, canonical, physical)
	require.NoError(t, err)
	assert.Equal(t, first.GenerationID, retry.GenerationID)

	view, err := s.ContentVersionVisualPreview(t.Context(), node.CurrentVersionID)
	require.NoError(t, err)
	assert.Equal(t, document.VisualPreviewReady, view.Generation.Preview.State)
	assert.Equal(t, storetest.FakeHash("22"), view.Generation.Preview.Output.BlobSHA256)

	unreachable, err := s.UnreachableBlobs(t.Context())
	require.NoError(t, err)
	for _, blob := range unreachable {
		assert.NotEqual(t, storetest.FakeHash("22"), blob.Hash)
	}

	changed := storetest.ReadyVisualPreview(t, node.BlobHash, storetest.FakeHash("23"), 9)
	_, err = s.PublishVisualPreview(t.Context(), node.CurrentVersionID, changed, physical)
	require.ErrorContains(t, err, "already has a different result")
	_, err = s.BlobInfo(t.Context(), storetest.FakeHash("23"))
	require.ErrorIs(t, err, corestore.ErrNotFound, "conflicting output membership must roll back")
}

func checkVisualPreviewHeadAdvancesOnFirstRecordingAndHoldsOnRepublication(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	node := storetest.MustFile(t, s, s.RootID(), "photo.raw", storetest.FakeHash("91"), 12, "image/x-raw")
	physical := &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9}

	previewA := storetest.ReadyVisualPreview(t, node.BlobHash, storetest.FakeHash("92"), 9)
	first, err := s.PublishVisualPreview(t.Context(), node.CurrentVersionID, previewA, physical)
	require.NoError(t, err)
	view, err := s.ContentVersionVisualPreview(t.Context(), node.CurrentVersionID)
	require.NoError(t, err)
	assert.Equal(t, first.GenerationID, view.Generation.GenerationID)

	recipeB := storetest.VisualPreviewRecipe()
	recipeB.ProcessorFingerprint = storetest.FakeHash("93")
	previewB := storetest.ReadyVisualPreviewWithRecipe(t, node.BlobHash, storetest.FakeHash("94"), 9, recipeB)
	second, err := s.PublishVisualPreview(t.Context(), node.CurrentVersionID, previewB, physical)
	require.NoError(t, err)
	assert.NotEqual(t, first.GenerationID, second.GenerationID)

	replayed, err := s.PublishVisualPreview(t.Context(), node.CurrentVersionID, previewA, physical)
	require.NoError(t, err)
	assert.Equal(t, first.GenerationID, replayed.GenerationID)

	view, err = s.ContentVersionVisualPreview(t.Context(), node.CurrentVersionID)
	require.NoError(t, err)
	assert.Equal(t, second.GenerationID, view.Generation.GenerationID)
	assert.Equal(t, storetest.FakeHash("94"), view.Generation.Preview.Output.BlobSHA256)
}

func checkVisualPreviewHeadAppearsWhenMissingForRecordedGeneration(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	node := storetest.MustFile(t, s, s.RootID(), "photo.raw", storetest.FakeHash("95"), 12, "image/x-raw")
	canonical := storetest.ReadyVisualPreview(t, node.BlobHash, storetest.FakeHash("96"), 9)
	physical := &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 9}

	first, err := s.PublishVisualPreviewGeneration(t.Context(), node.CurrentVersionID, canonical, physical)
	require.NoError(t, err)
	_, err = s.ContentVersionVisualPreview(t.Context(), node.CurrentVersionID)
	require.ErrorIs(t, err, corestore.ErrNotFound)

	recovered, err := s.PublishVisualPreview(t.Context(), node.CurrentVersionID, canonical, physical)
	require.NoError(t, err)
	assert.Equal(t, first.GenerationID, recovered.GenerationID)

	view, err := s.ContentVersionVisualPreview(t.Context(), node.CurrentVersionID)
	require.NoError(t, err)
	assert.Equal(t, first.GenerationID, view.Generation.GenerationID)
}

func checkVisualPreviewTerminalHeadsHoldOnRepublication(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, test := range []struct {
		name  string
		state document.VisualPreviewState
		code  string
	}{
		{name: "unsupported", state: document.VisualPreviewUnsupported, code: "unsupported_media_type"},
		{name: "failed", state: document.VisualPreviewFailed, code: "decode_failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := open(t)
			node := storetest.MustFile(t, s, s.RootID(), "photo.raw", storetest.FakeHash("97"), 12, "image/x-raw")

			recipeA := storetest.VisualPreviewRecipe()
			previewA := terminalVisualPreviewWithRecipe(t, node.BlobHash, recipeA, test.state, test.code)
			first, err := s.PublishVisualPreview(t.Context(), node.CurrentVersionID, previewA, nil)
			require.NoError(t, err)

			recipeB := recipeA
			recipeB.ProcessorFingerprint = storetest.FakeHash("98")
			previewB := terminalVisualPreviewWithRecipe(t, node.BlobHash, recipeB, test.state, test.code)
			second, err := s.PublishVisualPreview(t.Context(), node.CurrentVersionID, previewB, nil)
			require.NoError(t, err)
			assert.NotEqual(t, first.GenerationID, second.GenerationID)

			replayed, err := s.PublishVisualPreview(t.Context(), node.CurrentVersionID, previewA, nil)
			require.NoError(t, err)
			assert.Equal(t, first.GenerationID, replayed.GenerationID)

			view, err := s.ContentVersionVisualPreview(t.Context(), node.CurrentVersionID)
			require.NoError(t, err)
			assert.Equal(t, second.GenerationID, view.Generation.GenerationID)
			assert.Equal(t, test.state, view.Generation.Preview.State)
		})
	}
}

func TestVisualPreviewMetadataRoundTrip(t *testing.T) {
	t.Parallel()
	source := storetest.New(t)
	node := storetest.MustFile(t, source, source.RootID(), "image.jpg", storetest.FakeHash("31"), 12, "image/jpeg")
	canonical := storetest.ReadyVisualPreview(t, node.BlobHash, storetest.FakeHash("32"), 7)
	_, err := source.PublishVisualPreview(t.Context(), node.CurrentVersionID, canonical,
		&corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 7})
	require.NoError(t, err)

	var exported bytes.Buffer
	snapshot, err := source.BeginMetadataSnapshot(t.Context())
	require.NoError(t, err)
	require.NoError(t, snapshot.ExportBackup(t.Context(), &exported))
	require.NoError(t, snapshot.Close())
	target := storetest.RestoreMetadata(t, exported.Bytes())
	view, err := target.ContentVersionVisualPreview(t.Context(), node.CurrentVersionID)
	require.NoError(t, err)
	assert.Equal(t, storetest.FakeHash("32"), view.Generation.Preview.Output.BlobSHA256)
}

func checkVisualPreviewRecordsDeterministicFailureWithoutBlobAuthority(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	node := storetest.MustFile(t, s, s.RootID(), "notes.txt", storetest.FakeHash("41"), 5, "text/plain")
	recipe := storetest.VisualPreviewRecipe()
	canonical, _, err := document.MarshalVisualPreviewV1(document.VisualPreviewV1{
		ContractVersion: document.VisualPreviewContractV1, SourceSHA256: node.BlobHash,
		Recipe: recipe, State: document.VisualPreviewUnsupported,
		Failure: &document.VisualPreviewFailureV1{Code: "unsupported_media_type", Detail: "text/plain is not visual media"},
	})
	require.NoError(t, err)
	_, err = s.PublishVisualPreview(t.Context(), node.CurrentVersionID, canonical, nil)
	require.NoError(t, err)
	view, err := s.ContentVersionVisualPreview(t.Context(), node.CurrentVersionID)
	require.NoError(t, err)
	assert.Equal(t, document.VisualPreviewUnsupported, view.Generation.Preview.State)
}

func checkVisualPreviewLifecycleFollowsExactContentVersion(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	created := storetest.MustFile(t, s, s.RootID(), "image.jpg", storetest.FakeHash("61"), 6, "image/jpeg")
	canonical := storetest.ReadyVisualPreview(t, created.BlobHash, storetest.FakeHash("62"), 8)
	_, err := s.PublishVisualPreview(t.Context(), created.CurrentVersionID, canonical,
		&corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 8})
	require.NoError(t, err)
	priorVersionID := created.CurrentVersionID
	updated, _ := storetest.MustReplace(t, s, created.ID, created.Revision,
		storetest.FakeHash("63"), 7, "image/jpeg")
	_, err = s.PruneContentVersions(t.Context(), created.ID, updated.Revision,
		store.VersionPruneSelector{VersionIDs: []string{priorVersionID}}, true)
	require.NoError(t, err)

	_, err = s.ContentVersionVisualPreview(t.Context(), priorVersionID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	unreachable, err := s.UnreachableBlobs(t.Context())
	require.NoError(t, err)
	assert.Contains(t, unreachable, auditstore.BlobInfo{Hash: storetest.FakeHash("62"), Size: 8})
}

func TestRestoreByteVerificationIncludesReadyVisualPreview(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	created := storetest.MustFile(t, s, s.RootID(), "image.jpg", storetest.FakeHash("71"), 6, "image/jpeg")
	canonical := storetest.ReadyVisualPreview(t, created.BlobHash, storetest.FakeHash("72"), 8)
	_, err := s.PublishVisualPreview(t.Context(), created.CurrentVersionID, canonical,
		&corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 8})
	require.NoError(t, err)

	corrupt := errors.New("corrupt preview bytes")
	reader := &visualPreviewRestoreReader{payload: bytes.Repeat([]byte{'p'}, 8), verifyErr: corrupt}
	err = s.VerifyRenditionBlobBytes(t.Context(), reader)
	require.ErrorIs(t, err, corrupt)
	assert.Equal(t, []string{storetest.FakeHash("72")}, reader.opened)
}

func TestVisualPreviewMetadataRejectsOutputBlobSizeMismatch(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	created := storetest.MustFile(t, s, s.RootID(), "image.jpg", storetest.FakeHash("81"), 6, "image/jpeg")
	canonical := storetest.ReadyVisualPreview(t, created.BlobHash, storetest.FakeHash("82"), 8)
	_, err := s.PublishVisualPreview(t.Context(), created.CurrentVersionID, canonical,
		&corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 8})
	require.NoError(t, err)
	storetest.MustExec(t, s.DB, `UPDATE blobs SET size=9 WHERE hash=?`, storetest.FakeHash("82"))

	err = s.ValidateMetadata(t.Context())
	require.ErrorContains(t, err, "visual preview output size does not match its cataloged blob")
}

type visualPreviewRestoreReader struct {
	payload   []byte
	verifyErr error
	opened    []string
}

func (r *visualPreviewRestoreReader) OpenStreamContext(
	_ context.Context, hash string,
) (packstore.VerifiedReadCloser, int64, error) {
	r.opened = append(r.opened, hash)
	return &storetest.VisualPreviewVerifiedReader{Reader: bytes.NewReader(r.payload), VerifyErr: r.verifyErr},
		int64(len(r.payload)), nil
}

func terminalVisualPreviewWithRecipe(
	t *testing.T, source string, recipe document.VisualPreviewRecipeV1,
	state document.VisualPreviewState, code string,
) []byte {
	t.Helper()
	canonical, _, err := document.MarshalVisualPreviewV1(document.VisualPreviewV1{
		ContractVersion: document.VisualPreviewContractV1, SourceSHA256: source,
		Recipe: recipe, State: state,
		Failure: &document.VisualPreviewFailureV1{Code: code, Detail: "deterministic preview outcome"},
	})
	require.NoError(t, err)
	return canonical
}
