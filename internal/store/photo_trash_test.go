package store_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/storetest"
)

func TestPhotoTrashEmptyCompleteGroups(t *testing.T) {
	t.Parallel()
	checkPhotoTrashEmptyCompleteGroups(t, false)
}

func checkPhotoTrashEmptyCompleteGroups(t *testing.T, postgres bool) {
	t.Helper()
	for _, mode := range []string{"bounded", "live peer", "new peer", "retained peer", "folder"} {
		t.Run(mode, func(t *testing.T) {
			s := storetest.New(t)
			asset, nodes := storetest.PhotoTrashFixture(t, s)
			if mode == "retained peer" {
				version, err := s.ContentVersionByID(t.Context(), nodes[1].CurrentVersionID)
				require.NoError(t, err)
				_, err = s.RetainSuppliedMedia(t.Context(), processingstore.MediaPublicationRequest{
					Operation: processingstore.MediaOperation{ID: "00000000-0000-4000-8000-000000000061", Principal: "operator", Verb: "submit_supplied_media", RequestSHA256: storetest.BrowseHash("retained peer"), SourceID: nodes[1].BlobHash},
					SourceID:  nodes[1].BlobHash, ContentVersion: version, CaptureJSON: "{}",
					Occurrence: processingstore.MediaOccurrenceInput{SourceID: nodes[1].BlobHash, Principal: "operator", Ref: "photo", Revision: "1", Filename: "capture.jpg", MessageJSON: "{}"},
				})
				require.NoError(t, err)
			}
			if mode == "live peer" {
				_, _, err := s.Trash(t.Context(), nodes[0].ID, corestore.UnconditionalRev)
				require.NoError(t, err)
			} else {
				_, err := s.TrashPhotoAsset(t.Context(), asset.ID, asset.Revision)
				require.NoError(t, err)
			}
			age := time.Duration(0)
			if mode == "new peer" {
				_, err := s.DB.ExecContext(t.Context(), `UPDATE nodes SET trashed_at=$1 WHERE id IN ($2, $3)`, time.Now().UTC().Add(-48*time.Hour).Format(corestore.TimestampLayout), nodes[0].ID, nodes[1].ID)
				require.NoError(t, err)
				age = 24 * time.Hour
			}
			if mode == "folder" {
				_, _, err := s.Restore(t.Context(), nodes[0].ID, corestore.UnconditionalRev)
				require.NoError(t, err)
				for _, node := range nodes {
					_, _, err = s.Trash(t.Context(), *node.ParentID, corestore.UnconditionalRev)
					require.NoError(t, err)
				}
			}
			if postgres {
				s, _ = storetest.CopyRetentionStore(t, s)
			}
			dry, err := s.TrashEmptyBounded(t.Context(), age, 1, false)
			require.NoError(t, err)
			rep, err := s.TrashEmptyBounded(t.Context(), age, 1, true)
			require.NoError(t, err)
			assert.Equal(t, dry.Candidates, rep.Deleted)
			assert.False(t, rep.More)
			held := map[string]int64{"live peer": 1, "new peer": 2, "retained peer": 2}[mode]
			assert.Equal(t, held, dry.Held)
			assert.Equal(t, held, rep.Held)
			if mode == "live peer" || mode == "new peer" || mode == "retained peer" {
				assert.Zero(t, rep.Deleted)
				for _, node := range nodes {
					_, err := s.NodeByID(t.Context(), node.ID)
					require.NoError(t, err)
				}
			} else {
				assert.Equal(t, int64(3), rep.Deleted)
				for _, node := range nodes {
					_, err := s.NodeByID(t.Context(), node.ID)
					require.ErrorIs(t, err, corestore.ErrNotFound)
				}
			}
		})
	}
}
