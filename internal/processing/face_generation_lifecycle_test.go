package processing

import (
	"bytes"
	"image/color"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/internal/corestore"
)

func TestFaceWorkerAbandonsDisappearedSource(t *testing.T) {
	t.Parallel()
	checkFaceWorkerAbandonsDisappearedSource(t, newFaceEmbeddingFixture)
}

func checkFaceWorkerAbandonsDisappearedSource(t *testing.T, open faceEmbeddingFixtureFactory) {
	t.Helper()
	for _, scenario := range []struct {
		change      string
		preparation bool
	}{{"excluded", false}, {"trashed", false}, {"replaced", false}, {"excluded", true}, {"trashed", true}} {
		name := scenario.change
		if scenario.preparation {
			name += " before preparation"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			x := open(t, false)
			x.enable(t)
			x.worker.catalog = &countedReconcileCatalog{Store: x.f.catalog, pauseClaims: true}
			mustScanOnce(t, x.worker)
			at := time.Now()
			claim, _, found, err := x.f.catalog.ClaimNextEmbeddingWork(ctx, "synthetic-observer", at, time.Minute, x.worker.descriptorFingerprints)
			require.NoError(t, err)
			require.True(t, found)
			jobID := claim.AttemptID
			require.NoError(t, x.f.catalog.ReleaseEmbeddingWork(ctx, claim, at))
			x.worker.catalog = x.f.catalog
			change := func() {
				x.onRequest = nil
				switch scenario.change {
				case "excluded":
					asset := mustAssetOf(t, x.f.catalog, x.f.node.ID)
					_, err = x.f.catalog.SetPhotoAssetExcluded(ctx, asset.ID, asset.Revision, true)
					require.NoError(t, err)
				case "trashed":
					mustTrash(t, x.f.catalog, x.f.node.ID, corestore.UnconditionalRev)
				case "replaced":
					written := mustWriteBlob(t, x.f.blobs, bytes.NewReader(mediatest.JPEG(800, 600, color.White)))
					mustReplace(t, x.f.catalog, x.f.node.ID, corestore.UnconditionalRev, written.Hash, written.Size, "image/jpeg", processingBlobPhysical(t, written))
				}
			}
			expectedCalls := 1
			if scenario.preparation {
				x.worker.catalog = &countedReconcileCatalog{Store: x.f.catalog, afterValidation: func(EmbeddingWorkClaim) { change() }}
				expectedCalls = 0
			} else {
				x.onRequest = change
			}
			_, err = x.worker.ScanOnce(ctx)
			require.NoError(t, err, "source changes during inference must fence and retire disposable work")
			require.Equal(t, expectedCalls, x.calls)
			job := mustEmbeddingJob(t, x.f.catalog, jobID)
			assert.Equal(t, "abandoned", job.State, "obsolete work must be retired before lease expiry")
			at = time.Now().Add(2 * time.Minute)
			_, _, found = mustClaimEmbedding(t, x.f.catalog, jobID, "synthetic-successor", at, x.worker.descriptorFingerprints)
			assert.False(t, found, "obsolete work must not return after lease expiry")
		})
	}
}
