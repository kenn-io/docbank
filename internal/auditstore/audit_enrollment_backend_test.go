package auditstore_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/audithistory"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
	"go.kenn.io/docbank/internal/vaultrecord"
)

func checkAuditEnrollmentPhotosPostgres(t *testing.T) {
	t.Helper()
	t.Parallel()
	ctx := t.Context()

	type photoInputSnapshot struct {
		FileID, Token                                      string
		Eligible, Extracted, Pending, Audited, AuditActive bool
		Conflicts                                          int64
	}

	readInputs := func(s *store.Store) []photoInputSnapshot {
		out := []photoInputSnapshot{}
		require.NoError(t, corestore.QueryRows(t.Context(), s.DB, `SELECT file_id,token,eligible,extracted,pending,audited,audit_active,conflicts FROM photo_xmp_inputs ORDER BY file_id`, nil, func(rows *sql.Rows) error {
			var row photoInputSnapshot
			if err := rows.Scan(&row.FileID, &row.Token, &row.Eligible, &row.Extracted, &row.Pending, &row.Audited, &row.AuditActive, &row.Conflicts); err != nil {
				return err
			}
			out = append(out, row)
			return nil
		}))
		return out
	}

	readQueue := func(s *store.Store) []string {
		out := []string{}
		require.NoError(t, corestore.QueryRows(t.Context(), s.DB, `SELECT asset_id FROM photo_xmp_unsettled ORDER BY asset_id`, nil, func(rows *sql.Rows) error {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			out = append(out, id)
			return nil
		}))
		return out
	}

	setup, owner, login := storetest.NewTemplateDatabase(t)
	destination := storetest.OpenPostgresStore(t, owner, login)
	source, asset, raw := storetest.XMPSidecarPhoto(t, storetest.New(t))
	// Both backends represent the same vault, including canonical record hashes.
	source.Vault = destination.Vault
	_, err := source.WriteDB.ExecContext(ctx, `UPDATE vault_metadata SET vault_uid=$1`, source.Vault)
	require.NoError(t, err)
	scope, err := source.Mkdir(ctx, source.RootID(), "Audited")
	require.NoError(t, err)
	sidecars, err := source.Mkdir(ctx, source.RootID(), "Sidecars")
	require.NoError(t, err)
	originals, err := source.Mkdir(ctx, source.RootID(), "Originals")
	require.NoError(t, err)
	run, err := source.BeginIngest(ctx, "filesystem", "Synthetic audit fixture")
	require.NoError(t, err)
	report, _, err := source.IngestFileWithMembership(ctx, run, scope.ID, "report.txt", storetest.FakeHash("b8"), 4, "text/plain", "/synthetic/report.txt", "")
	require.NoError(t, err)
	_, err = source.PurgeDerivatives(ctx, processingstore.PurgeRequest{ContentVersionIDs: []string{report.CurrentVersionID}})
	require.NoError(t, err)
	_, _, err = source.Trash(ctx, report.ID, corestore.UnconditionalRev)
	require.NoError(t, err)
	_, err = source.SetPhotoSettings(ctx, 1, photostore.PhotoSettingsUpdate{BurstGapSeconds: new(3)})
	require.NoError(t, err)
	for _, file := range asset.Files {
		parent := originals.ID
		if file.Role == photostore.PhotoRoleSidecar {
			parent = sidecars.ID
		}
		node := storetest.RequireNodeByID(t, source, file.NodeID)
		_, _, err = source.Move(ctx, node.ID, parent, node.Name, node.Revision)
		require.NoError(t, err)
	}
	storetest.ImportXMP(t, source, raw.ID, vaultrecord.PhotoAuthored{Rating: 4, Confirmed: vaultrecord.PhotoConfirmedRating})
	// These originals distinguish eligibility from extraction and live status.
	for i, name := range []string{"pending.jpg", "unextracted.jpg", "trashed.jpg", "untouched.jpg", "movie.mp4", "tagged.jpg"} {
		mime := "image/jpeg"
		if name == "movie.mp4" {
			mime = "video/mp4"
		}
		node, err := source.CreateFile(ctx, source.RootID(), name, storetest.FakeHash([]string{"a2", "a3", "a4", "a5", "a6", "a7"}[i]), 4, mime)
		require.NoError(t, err)
		photo, err := source.PhotoAssetForNode(ctx, node.ID)
		require.NoError(t, err)
		if name != "untouched.jpg" && name != "tagged.jpg" {
			_, err = storetest.EditPhotoAuthored(ctx, source, []photostore.PhotoAuthoredTarget{{FileID: photo.Files[0].ID, Revision: 1, Patch: vaultrecord.PhotoAuthoredPatch{Rating: new(3)}}})
			require.NoError(t, err)
		}
		if name == "tagged.jpg" {
			tag, err := source.CreateTag(ctx, "favorite")
			require.NoError(t, err)
			_, err = source.AssignTag(ctx, tag.ID, node.ID, node.Revision)
			require.NoError(t, err)
		}
		if name != "unextracted.jpg" {
			storetest.PublishXMPOrientation(t, source, node.ID, storetest.FakeHash("ee"))
		}
		if name == "trashed.jpg" {
			_, _, err = source.Trash(ctx, node.ID, corestore.UnconditionalRev)
			require.NoError(t, err)
		}
	}
	for _, target := range []int64{scope.ID, sidecars.ID, originals.ID} {
		// Classification after the first enrollment settles the global audit-state
		// change. Enrolling just the sidecar must requeue its original's asset.
		if target != scope.ID {
			_, _, err = source.ClassifyPhotoXMP(ctx, raw.ID)
			require.NoError(t, err)
		}
		storetest.CopyStoreCatalogFixture(t, source, setup, storetest.PostgresEnrollmentCatalogs)
		before, err := destination.AuditStatus(ctx, nil)
		require.NoError(t, err)
		beforeRecords, err := audithistory.LoadInitialAuditRecords(ctx, destination.DB)
		require.NoError(t, err)
		beforeInputs := readInputs(destination)
		require.Equal(t, readInputs(source), beforeInputs)
		beforeQueue := readQueue(destination)
		if target != scope.ID {
			require.NotContains(t, beforeQueue, asset.ID, "the previous receipt has settled before membership changes")
		}
		path, err := source.Path(ctx, target)
		require.NoError(t, err)
		plan, err := destination.PreviewInitialAuditPath(ctx, path, "cli", nil)
		require.NoError(t, err)
		_, err = source.EnableInitialAudit(ctx, plan)
		require.NoError(t, err)
		require.NoError(t, source.ValidateMetadata(ctx))
		want, err := source.AuditStatus(ctx, nil)
		require.NoError(t, err)
		wantRecords, err := audithistory.LoadInitialAuditRecords(ctx, source.DB)
		require.NoError(t, err)
		for _, invalid := range []bool{true, false} {
			if invalid {
				// Corrupt an unrelated document after preview. Full validation
				// must reject enrollment and roll back its records and queue.
				_, err = setup.ExecContext(ctx, `UPDATE documents.blobs SET size=5 WHERE hash=$1`, storetest.FakeHash("a2"))
				require.NoError(t, err)
			}
			_, err := destination.EnableInitialAudit(ctx, plan)
			expected, expectedRecords := want, wantRecords
			inputs, queue := readInputs(source), readQueue(source)
			if invalid {
				require.ErrorContains(t, err, "content version size differs from blob authority")
				expected, expectedRecords = before, beforeRecords
				inputs, queue = beforeInputs, beforeQueue
			} else {
				require.NoError(t, err)
				require.Contains(t, queue, asset.ID, "enrolling a sidecar also queues the asset's original")
			}
			got, err := destination.AuditStatus(ctx, nil)
			require.NoError(t, err)
			require.Equal(t, expected, got)
			records, err := audithistory.LoadInitialAuditRecords(ctx, destination.DB)
			require.NoError(t, err)
			require.Len(t, records, len(expectedRecords))
			for kind, group := range expectedRecords {
				require.ElementsMatch(t, group, records[kind], kind)
			}
			require.Equal(t, inputs, readInputs(destination))
			require.Equal(t, queue, readQueue(destination))
			if invalid {
				_, err = setup.ExecContext(ctx, `UPDATE documents.blobs SET size=4 WHERE hash=$1`, storetest.FakeHash("a2"))
				require.NoError(t, err)
			}
		}

		// Exercise the production cursor across one-item pages and the terminal page.
		after := ""
		for {
			want, err := source.PhotoXMPTargetsAfter(ctx, after, 1)
			require.NoError(t, err)
			got, err := destination.PhotoXMPTargetsAfter(ctx, after, 1)
			require.NoError(t, err)
			require.Equal(t, want, got)
			if len(want) == 0 {
				break
			}
			after = want[0].Cursor()
		}
		_, err = destination.PreviewInitialAudit(ctx, target, "cli", nil)
		require.ErrorIs(t, err, corestore.ErrAuditScopeOverlap)
	}
	// A well-formed projection can still disagree with canonical history.
	// Additional preview must validate that history before proposing a scope.
	_, err = setup.ExecContext(ctx, `UPDATE documents.audit_baselines SET target_node_id=$1 WHERE target_node_id=$2`, source.RootID(), scope.ID)
	require.NoError(t, err)
	_, err = destination.PreviewInitialAudit(ctx, source.RootID(), "cli", nil)
	require.ErrorContains(t, err, "audit baseline relation does not match its scope and operation")
}
