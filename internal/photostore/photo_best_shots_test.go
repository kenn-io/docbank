package photostore_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func bestShotPreparation(t *testing.T, s *store.Store, ids []string) photostore.PhotoAuthoredPreparation {
	t.Helper()
	prep := storetest.MustPrepareAuthored(t, s, photostore.PhotoSetSelection{AssetIDs: ids, Limit: photostore.MaxPhotoStackTargets})
	return prep
}
func bestShotRequest(t *testing.T, s *store.Store, ids []string) photostore.PhotoStackDecision {
	t.Helper()
	prep := bestShotPreparation(t, s, ids)
	settings, err := s.PhotoSettings(t.Context())
	require.NoError(t, err)
	request := photostore.PhotoStackDecision{AssetIDs: ids, BurstGapSeconds: settings.BurstGapSeconds, Decision: "all", CurrentID: ids[0]}
	for _, t := range prep.Targets {
		request.Targets = append(request.Targets, photostore.PhotoAuthoredEditTarget{PhotoAuthoredTargetRevision: t.PhotoAuthoredTargetRevision})
	}
	for _, p := range prep.Proposals {
		request.Responses = append(request.Responses, photostore.PhotoBestShotResponse{AssetID: p.AssetID, Flag: p.Flag, Response: "accepted"})
	}
	return request
}
func seedBestShots(t *testing.T, s *store.Store, ids []string) {
	t.Helper()
	prep := storetest.MustPrepareAuthored(t, s, photostore.PhotoSetSelection{AssetIDs: ids})
	for i, target := range prep.Targets {
		node := storetest.MustNode(t, s, target.NodeID)
		require.NoError(t, s.PublishPhotoQualitySignals(t.Context(), qualityTarget(node), document.PhotoQualitySignals{Focus: 0.9 - float64(i)*0.3}, ""))
	}
}
func checkPhotoBestShotsDecisions(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, response := range []string{"accepted", "dismissed"} {
		t.Run(response, func(t *testing.T) {
			s := newStore(t)
			ctx := t.Context()
			ids := storetest.BurstPhotos(t, s, 3)
			seedBestShots(t, s, ids[:2])
			if response == "dismissed" {
				seedBestShots(t, s, ids[2:])
			}
			request := bestShotRequest(t, s, ids)
			if response == "accepted" {
				require.Len(t, request.Responses, 2)
			} else {
				require.Len(t, request.Responses, 3)
			}
			for i := range request.Responses {
				request.Responses[i].Response = response
			}
			receipt := mustDecideStack(t, s, request)
			require.NotEmpty(t, receipt.ReceiptID)
			var count int
			require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM photo_change_receipts WHERE receipt_id=$1`, receipt.ReceiptID).Scan(&count))
			require.Equal(t, 1, count)
			require.Len(t, receipt.After, len(request.Responses))
			if response == "accepted" {
				flags := make([]string, len(receipt.After))
				for i, target := range receipt.After {
					flags[i] = target.Values.Flag
				}
				require.ElementsMatch(t, []string{"pick", "reject"}, flags)
			}
			require.Empty(t, bestShotPreparation(t, s, ids).Proposals)
			if response == "dismissed" {
				for _, target := range receipt.After {
					require.Empty(t, target.Values.Flag)
					require.NotZero(t, target.Values.Confirmed&vaultrecord.PhotoConfirmedFlag)
				}
				storetest.MustExec(t, s.DB, `UPDATE photo_quality_signals SET focus=1.0-focus`)
				require.Empty(t, bestShotPreparation(t, s, ids).Proposals)
			}
			mustUndoAuthored(t, s, receipt.ReceiptID)
			require.Len(t, bestShotPreparation(t, s, ids).Proposals, len(request.Responses))
			if response == "dismissed" {
				// Undo can't erase a later confirmation of the same flags.
				request = bestShotRequest(t, s, ids)
				for i := range request.Responses {
					request.Responses[i].Response = "dismissed"
				}
				mustDecideStack(t, s, request)
				_, err := s.UndoPhotoAuthored(ctx, receipt.ReceiptID)
				require.ErrorIs(t, err, corestore.ErrStaleRevision)
			}
		})
	}
	t.Run("accepted paired files", func(t *testing.T) {
		s := newStore(t)

		ids := storetest.BurstPhotos(t, s, 2)
		first := storetest.MustAsset(t, s, ids[0])
		raw := storetest.MustFile(t, s, s.RootID(), "frame-0000.cr2", storetest.FakeHash("d4"), 4, "application/octet-stream")
		storetest.MustAttach(t, s, first.ID, first.Revision, raw.ID, photostore.PhotoRoleRAW, nil)
		mustSetPhotoSettings(t, s, 1, photostore.PhotoSettingsUpdate{Preference: new("image")})
		seedBestShots(t, s, ids)
		request := bestShotRequest(t, s, ids)
		require.Len(t, request.Targets, 3)
		require.Len(t, request.Responses, 2)
		receipt := mustDecideStack(t, s, request)
		require.Len(t, receipt.After, 3)
	})
}
func checkPhotoBestShotsReadsAndStaleOffers(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ctx := t.Context()
	ids := storetest.BurstPhotos(t, s, 3)
	seedBestShots(t, s, ids)
	events := storetest.WatchPhotoChanges(t, s)
	request := bestShotRequest(t, s, ids)
	request.Responses[0].Response = "dismissed"
	_, err := s.DecidePhotoStack(ctx, request)
	require.ErrorIs(t, err, vaultrecord.ErrInvalidPhotoAsset)
	request.Responses[0].Response = "accepted"
	request.Decision = "representative"
	_, err = s.DecidePhotoStack(ctx, request)
	require.ErrorIs(t, err, vaultrecord.ErrInvalidPhotoAsset)
	request.Decision = "all"
	subset := bestShotPreparation(t, s, ids[:2])
	require.Len(t, subset.Proposals, 2)
	require.Len(t, bestShotPreparation(t, s, ids).Proposals, 3)
	require.Empty(t, events)
	// Fresh measurements with the same badges are still the displayed choice.
	storetest.MustExec(t, s.DB, `UPDATE photo_quality_signals SET focus=focus*0.9`)
	receipt := mustDecideStack(t, s, request)
	mustUndoAuthored(t, s, receipt.ReceiptID)
	request = bestShotRequest(t, s, ids)
	storetest.MustExec(t, s.DB, `UPDATE photo_quality_signals SET focus=1.0-focus`)
	_, err = s.DecidePhotoStack(ctx, request)
	require.ErrorIs(t, err, photostore.ErrStalePhotoStack)
	for _, target := range bestShotPreparation(t, s, ids).Targets {
		require.Empty(t, target.Values.Flag)
	}
}
func checkPhotoBestShotsFailedEnrichmentPublishesNothing(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := newStore(t)
	ids := storetest.BurstPhotos(t, s, 2)
	seedBestShots(t, s, ids)
	missing := uuid.NewString()
	stacks := []photostore.PhotoStack{{AssetIDs: ids}, {AssetIDs: []string{missing, ids[0]}}}
	require.Error(t, s.PhotoStackBestShots(t.Context(), stacks, false))
	require.Empty(t, stacks[0].Proposals)
	require.Empty(t, stacks[1].Proposals)
}
func checkPhotoBestShotsConfirmedWinner(t *testing.T, newStore func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, tc := range []struct {
		name   string
		target int
		flag   string
	}{
		{"clear winner", 0, ""},
		{"pick non-winner", 1, "pick"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStore(t)

			ids := storetest.BurstPhotos(t, s, 3)
			seedBestShots(t, s, ids)
			prep := bestShotPreparation(t, s, ids)
			require.Len(t, prep.Proposals, 3)
			winner := prep.Targets[0].AssetID
			require.Equal(t, winner, prep.Proposals[0].AssetID)
			target := prep.Targets[tc.target]
			storetest.MustEditBatch(t, s, photostore.PhotoAuthoredBatch{
				Targets: []photostore.PhotoAuthoredEditTarget{{PhotoAuthoredTargetRevision: target.PhotoAuthoredTargetRevision}},
				Patch:   vaultrecord.PhotoAuthoredPatch{Flag: new(tc.flag)},
			})
			offers := bestShotPreparation(t, s, ids).Proposals
			if tc.flag == "pick" {
				require.NotEqual(t, winner, target.AssetID)
				require.Empty(t, offers)
			} else {
				require.Len(t, offers, 2)
				require.Equal(t, "pick", offers[0].Flag)
				require.NotEqual(t, winner, offers[0].AssetID)
			}
		})
	}
}

func TestPhotoBestShotsStaleFaces(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	ids := storetest.BurstPhotos(t, s, 3)
	seedBestShots(t, s, ids)
	prep := bestShotPreparation(t, s, ids)
	target := prep.Targets[0]
	id := uuid.NewString()
	face := storetest.MustPhotoFace(t, s, target.CurrentContentVersionID, id, document.FaceBox{Width: 0.5, Height: 0.5}, "")
	// The stale-face frame is unmeasured for comparison.
	offers := bestShotPreparation(t, s, ids).Proposals
	require.Len(t, offers, 2)
	for _, p := range offers {
		require.NotEqual(t, target.AssetID, p.AssetID)
	}
	node := storetest.MustNode(t, s, target.NodeID)
	_, inputs, err := s.PhotoQualityFaces(ctx, node.CurrentVersionID)
	require.NoError(t, err)
	signals := document.PhotoQualitySignals{Focus: 0.9, FaceReports: []document.PhotoFaceReport{{FaceID: face.FaceID, Sharpness: new(0.7), Prominence: 0.25}}}
	require.NoError(t, s.PublishPhotoQualitySignals(ctx, qualityTarget(node), signals, inputs))
	require.Len(t, bestShotPreparation(t, s, ids).Proposals, 3)
	storetest.MustExec(t, s.DB, `UPDATE photo_faces SET revision=revision+1 WHERE face_id=?`, face.FaceID)
	require.Len(t, bestShotPreparation(t, s, ids).Proposals, 3)
	storetest.MustExec(t, s.DB, `UPDATE photo_faces SET x=0.1,width=0.4,revision=revision+1 WHERE face_id=?`, face.FaceID)
	require.Len(t, bestShotPreparation(t, s, ids).Proposals, 2)
	_, inputs, err = s.PhotoQualityFaces(ctx, node.CurrentVersionID)
	require.NoError(t, err)
	require.NoError(t, s.PublishPhotoQualitySignals(ctx, qualityTarget(node), signals, inputs))
	require.Len(t, bestShotPreparation(t, s, ids).Proposals, 3)
}
