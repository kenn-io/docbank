package querystore_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/querystore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestPhotoDescriptionJobIsNeitherDocumentProcessingNorRebuildingCoverage(t *testing.T) {
	t.Parallel()
	checkPhotoDescriptionJobIsNeitherDocumentProcessingNorRebuildingCoverage(t, storetest.New(t))
}

func checkPhotoDescriptionJobIsNeitherDocumentProcessingNorRebuildingCoverage(t *testing.T, s *store.Store) {
	t.Helper()
	ctx := t.Context()
	asset := storetest.AlbumAsset(t, s, "described.jpg")
	node := storetest.MustNode(t, s, asset.Files[0].NodeID)
	request := storetest.PhotoDescriptionJobRequest(t, s, node.CurrentVersionID, storetest.ProducerB, false)
	storetest.GrantRenditionJobConsent(t, s, request)
	storetest.MustEnqueueRendition(t, s, request)

	page, err := s.ListDocuments(ctx, querystore.DocumentCatalogQuery{}, nil, querystore.DocumentCatalogTraversalNext)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Empty(t, page.Items[0].LatestProcessingState, "a photo description attaches no rendition, so it is no processing state")

	snapshot, err := s.ProcessingCoverage(ctx, processingstore.ProcessingCoverageScope{
		ContentVersionIDs: []string{node.CurrentVersionID}, ProcessingProfileFingerprint: request.Profile.Fingerprint,
	})
	require.NoError(t, err)
	require.Zero(t, snapshot.Renditions.Rebuilding, "a queued description is not a rendition being rebuilt")
}
