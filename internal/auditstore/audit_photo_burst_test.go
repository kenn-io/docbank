package auditstore_test

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func TestPhotoBurstAuditEnrollmentAndRestore(t *testing.T) {
	t.Parallel()
	for _, enrollment := range []string{"before choice", "after choice", "partial scope"} {
		t.Run(enrollment, func(t *testing.T) {
			s := storetest.New(t)
			ctx := t.Context()
			run := storetest.MustIngestRun(t, s, "cli", "synthetic bursts")
			var ids []string
			for i := range 3 {
				ids = append(ids, storetest.StackPhoto(t, s, run, fmt.Sprintf("/shots/frame-%d.jpg", i), fmt.Sprintf("2024-06-10T12:00:0%dZ", i*2), document.SourceMetadataPrecisionSecond))
			}
			choose := func(s *store.Store, id string) photostore.PhotoAuthoredReceipt {
				r, err := s.DecidePhotoStack(ctx, photostore.PhotoStackDecision{BurstGapSeconds: 2, AssetIDs: ids, Targets: storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: ids, Limit: photostore.MaxPhotoStackTargets}), CurrentID: id, Decision: "representative"})
				require.NoError(t, err)
				return r
			}
			target := s.RootID()
			if enrollment == "partial scope" {
				folder := storetest.MustDir(t, s, target, "Audited")
				target = folder.ID
			}
			var initial photostore.PhotoAuthoredReceipt
			if enrollment == "after choice" {
				initial = choose(s, ids[0])
			}
			storetest.SeedInitialAuditAuthority(t, s, target)
			verify := func(s *store.Store) {
				require.NoError(t, s.ValidateMetadata(ctx))
				result, err := s.VerifyAudit(ctx, nil)
				require.NoError(t, err)
				require.True(t, result.Evidence.Enabled)
			}
			verify(s)
			if initial.ReceiptID != "" {
				_, err := s.UndoPhotoAuthored(ctx, initial.ReceiptID)
				require.NoError(t, err)
				verify(s)
			}
			receipt := choose(s, ids[1])
			verify(s)
			undo, err := s.UndoPhotoAuthored(ctx, receipt.ReceiptID)
			require.NoError(t, err)
			verify(s)
			redo, err := s.UndoPhotoAuthored(ctx, undo.ReceiptID)
			require.NoError(t, err)
			verify(s)
			_, err = s.UndoPhotoAuthored(ctx, redo.ReceiptID)
			require.NoError(t, err)
			settings, err := s.SetPhotoSettings(ctx, 1, photostore.PhotoSettingsUpdate{BurstGapSeconds: new(1)})
			require.NoError(t, err)
			verify(s)
			backup := storetest.ExportMetadata(t, s)
			restored := storetest.RestoreMetadata(t, backup)
			verify(restored)
			_, err = restored.SetPhotoSettings(ctx, settings.Revision, photostore.PhotoSettingsUpdate{BurstGapSeconds: new(2)})
			require.NoError(t, err)
			_, err = restored.UndoPhotoAuthored(ctx, undo.ReceiptID)
			require.ErrorIs(t, err, corestore.ErrStaleRevision)
			verify(restored)
		})
	}
}

func TestPhotoBurstAuditRollback(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"choice", "undo", "gap", "decision"} {
		t.Run(action, func(t *testing.T) {
			s := storetest.New(t)
			ctx := t.Context()
			count := 2
			if action == "decision" {
				count = 3
			}
			ids := storetest.BurstPhotos(t, s, count)
			storetest.SeedInitialAuditAuthority(t, s, s.RootID())
			choose := func() (photostore.PhotoAuthoredReceipt, error) {
				return s.DecidePhotoStack(ctx, photostore.PhotoStackDecision{BurstGapSeconds: 2, AssetIDs: ids, Targets: storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: ids, Limit: photostore.MaxPhotoStackTargets}), CurrentID: ids[1], Decision: "representative"})
			}
			var receipt photostore.PhotoAuthoredReceipt
			if action == "undo" {
				var err error
				receipt, err = choose()
				require.NoError(t, err)
			}
			var before, after bytes.Buffer
			require.NoError(t, s.ExportMetadata(ctx, &before))
			trigger := `CREATE TRIGGER reject_burst_audit BEFORE INSERT ON audit_records BEGIN SELECT RAISE(ABORT,'forced burst audit failure'); END`
			if action == "decision" {
				trigger = `CREATE TRIGGER reject_stack_audit BEFORE UPDATE ON audit_scopes BEGIN SELECT RAISE(ABORT,'forced stack audit failure'); END`
			}
			storetest.MustExec(t, s.DB, trigger)
			var err error
			switch action {
			case "choice":
				_, err = choose()
			case "undo":
				_, err = s.UndoPhotoAuthored(ctx, receipt.ReceiptID)
			case "decision":
				_, err = s.DecidePhotoStack(ctx, photostore.PhotoStackDecision{BurstGapSeconds: 2, AssetIDs: ids, Targets: storetest.PreparedPhotoTargets(ctx, t, s, photostore.PhotoSetSelection{AssetIDs: ids, Limit: photostore.MaxPhotoStackTargets}), Decision: "current", CurrentID: ids[1]})
			case "gap":
				_, err = s.SetPhotoSettings(ctx, 1, photostore.PhotoSettingsUpdate{BurstGapSeconds: new(5)})
			}
			if action == "decision" {
				require.ErrorContains(t, err, "forced stack audit failure")
				for _, id := range ids {
					asset := storetest.MustAsset(t, s, id)
					require.Empty(t, asset.Files[0].Flag)
				}
			} else {
				require.ErrorContains(t, err, "forced burst audit failure")
			}
			require.NoError(t, s.ExportMetadata(ctx, &after))
			require.Equal(t, before.String(), after.String(), "rank, sequence, settings, revisions, receipts and audit authority must roll back together")
		})
	}
}

func TestPhotoBurstAuditDetectsUnexplainedState(t *testing.T) {
	t.Parallel()
	for _, mutation := range []struct {
		name      string
		decision  string
		statement string
		roundTrip bool
	}{
		{name: "representative rank", decision: "representative", statement: `UPDATE photo_assets SET representative_rank=NULL WHERE representative_rank IS NOT NULL`},
		{name: "representative sequence", decision: "representative", statement: `UPDATE photo_library_settings SET representative_sequence=2`},
		{name: "burst gap", decision: "representative", statement: `UPDATE photo_library_settings SET burst_gap_seconds=5`},
		{name: "flag owner", decision: "current", statement: `UPDATE photo_files SET flag_owner='' WHERE flag_owner<>''`, roundTrip: true},
	} {
		t.Run(mutation.name, func(t *testing.T) {
			s := storetest.New(t)
			ids := storetest.BurstPhotos(t, s, 2)
			storetest.SeedInitialAuditAuthority(t, s, s.RootID())
			_, err := s.DecidePhotoStack(t.Context(), photostore.PhotoStackDecision{BurstGapSeconds: 2, AssetIDs: ids, Targets: storetest.PreparedPhotoTargets(t.Context(), t, s, photostore.PhotoSetSelection{AssetIDs: ids, Limit: photostore.MaxPhotoStackTargets}), CurrentID: ids[1], Decision: mutation.decision})
			require.NoError(t, err)
			require.NoError(t, s.ValidateMetadata(t.Context()))
			if mutation.roundTrip {
				var backup bytes.Buffer
				require.NoError(t, s.ExportMetadata(t.Context(), &backup))
				restored := storetest.New(t)
				require.NoError(t, restored.ImportMetadata(t.Context(), &backup))
				s = restored
				require.NoError(t, s.ValidateMetadata(t.Context()))
			}
			storetest.MustExec(t, s.DB, mutation.statement)
			require.Error(t, s.ValidateMetadata(t.Context()))
		})
	}
}

func TestPhotoBurstAuditSettingsReturnToDefault(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	_, err := s.SetPhotoSettings(t.Context(), 1, photostore.PhotoSettingsUpdate{Preference: new("image")})
	require.NoError(t, err)
	storetest.SeedInitialAuditAuthority(t, s, s.RootID())
	_, err = s.SetPhotoSettings(t.Context(), 2, photostore.PhotoSettingsUpdate{Preference: new("raw"), BurstGapSeconds: new(5)})
	require.ErrorIs(t, err, corestore.ErrAuditMutationUnsupported)
	require.ErrorContains(t, err, "display preference cannot be changed in an audited vault; set the burst gap without a preference")
	for i, gap := range []int{5, 2} {
		settings, err := s.SetPhotoSettings(t.Context(), int64(i+2), photostore.PhotoSettingsUpdate{BurstGapSeconds: &gap})
		require.NoError(t, err)
		require.Equal(t, gap, settings.BurstGapSeconds)
		require.NotNil(t, settings.Preference)
		require.Equal(t, "image", *settings.Preference)
		require.NoError(t, s.ValidateMetadata(t.Context()))
	}
}
