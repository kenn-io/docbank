package productionstore_test

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"uuid"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/processingstore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

// A lost response must not cause a source resolver to select a newer head.
func checkExportSourceRetryFreezesHistoricalMembershipAndProtectsPrune(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	n := storetest.MustFile(t, s, s.RootID(), "synthetic.txt", storetest.FakeHash("a1"), 12, "text/plain")
	request := bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "explicit", Members: []bundle.Member{{NodeID: n.ID, VersionID: n.CurrentVersionID, SHA256: n.BlobHash, Size: n.Size}}}
	calls := 0
	resolve := func(context.Context) ([]bundle.Member, error) { calls++; return request.Members, nil }
	first, err := s.CreateExportSource(t.Context(), "owner", request, resolve)
	require.NoError(t, err)
	next, _ := storetest.MustReplace(t, s, n.ID, n.Revision, storetest.FakeHash("a2"), 13, "text/plain")
	retry, err := s.CreateExportSource(t.Context(), "owner", request, resolve)
	require.NoError(t, err)
	require.Equal(t, first, retry)
	require.Equal(t, 1, calls)
	_, err = s.PruneContentVersions(t.Context(), n.ID, next.Revision, store.VersionPruneSelector{AllPrior: true}, true)
	require.ErrorIs(t, err, bundle.ErrRetained)
	changed := request
	changed.Members = []bundle.Member{{NodeID: n.ID, VersionID: next.CurrentVersionID, SHA256: next.BlobHash, Size: next.Size}}
	_, err = s.CreateExportSource(t.Context(), "owner", changed, resolve)
	require.ErrorIs(t, err, bundle.ErrConflict)
	_, err = s.ExportSource(t.Context(), "other", first.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func TestExportJobsFenceRestartCancelAndPortableAuthority(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	n := storetest.MustFile(t, s, s.RootID(), "synthetic.txt", storetest.FakeHash("d1"), 12, "text/plain")
	source, err := s.CreateExportSource(t.Context(), "owner", bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "explicit", Members: []bundle.Member{{NodeID: n.ID, VersionID: n.CurrentVersionID, SHA256: n.BlobHash, Size: n.Size}}}, nil)
	require.NoError(t, err)
	plan, err := s.CreateExportPlan(t.Context(), "owner", bundle.PlanRequest{OperationID: uuid.New().String(), SourceID: source.ID, MemberHash: source.MemberHash, Roles: []bundle.RolePolicy{{Role: "original"}}})
	require.NoError(t, err)
	job, err := s.QueueExportJob(t.Context(), "owner", bundle.JobRequest{OperationID: uuid.New().String(), PlanID: plan.ID, Fingerprint: plan.Fingerprint})
	require.NoError(t, err)
	claim, err := s.ClaimExportJob(t.Context())
	require.NoError(t, err)
	require.NoError(t, s.RequeueExportJobs(t.Context()))
	require.ErrorIs(t, s.CheckExportClaim(t.Context(), claim), bundle.ErrFenced)
	current, err := s.ClaimExportJob(t.Context())
	require.NoError(t, err)
	require.Greater(t, current.Epoch, claim.Epoch)
	require.NoError(t, s.CancelExportJob(t.Context(), "owner", job.ID))
	require.ErrorIs(t, s.CheckExportClaim(t.Context(), current), bundle.ErrFenced)
	metadata := storetest.ExportMetadata(t, s)
	restored := storetest.RestoreMetadata(t, metadata)
	_, err = restored.ExportPlan(t.Context(), "owner", plan.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	var docs []bundle.Document
	require.NoError(t, restored.WalkExportDocuments(t.Context(), plan.ID, func(d bundle.Document) error { docs = append(docs, d); return nil }))
	require.Len(t, docs, 1)
	// Cancellation drops the two-hour job extension. After the admission
	// window and terminal record expire, exact prune protection is released.
	storetest.MustExec(t, s.DB, `UPDATE export_jobs SET expires_at='2000-01-01T00:00:00.000000000Z' WHERE id=?`, job.ID)
	expired, err := s.ExpiredExportJobs(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{job.ID}, expired)
	require.NoError(t, s.DeleteExpiredExportJob(t.Context(), job.ID))
	storetest.MustExec(t, s.DB, `UPDATE export_plans SET expires_at='2000-01-01T00:00:00.000000000Z' WHERE id=?`, plan.ID)
	storetest.MustExec(t, s.DB, `UPDATE export_sources SET expires_at='2000-01-01T00:00:00.000000000Z' WHERE id=?`, source.ID)
	next, _ := storetest.MustReplace(t, s, n.ID, n.Revision, storetest.FakeHash("d2"), 13, "text/plain")
	_, err = s.PruneContentVersions(t.Context(), n.ID, next.Revision, store.VersionPruneSelector{AllPrior: true}, true)
	require.ErrorIs(t, err, bundle.ErrRetained, "expired authority still protects its versions until cleanup")
	require.NoError(t, s.CleanupExportAuthority(t.Context()))
	_, err = s.PruneContentVersions(t.Context(), n.ID, next.Revision, store.VersionPruneSelector{AllPrior: true}, true)
	require.NoError(t, err)
}

func checkExportSealReportsFirstFailureInMemberOrder(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	s.ExportChunkSize = 2
	members := make([]bundle.Member, 4)
	for i := range members {
		n := storetest.MustFile(t, s, s.RootID(), fmt.Sprintf("member-%d.txt", i), storetest.FakeHash(fmt.Sprintf("a%d", i)), int64(i+1), "text/plain")
		members[i] = bundle.Member{NodeID: n.ID, VersionID: n.CurrentVersionID, SHA256: n.BlobHash, Size: n.Size, Revision: n.Revision}
	}
	trashed := members[3]
	storetest.MustTrash(t, s, trashed.NodeID, trashed.Revision)
	members = members[:3]
	seal := func(members ...bundle.Member) error {
		_, err := s.CreateExportSource(t.Context(), "owner", bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "explicit", Members: members}, nil)
		return err
	}
	require.NoError(t, seal(members...))
	unknown, wrongNode, wrongHash, wrongSize, wrongRevision := members[1], members[1], members[1], members[1], members[1]
	unknown.VersionID = "00000000-0000-4000-8000-000000000001"
	wrongNode.NodeID = trashed.NodeID
	wrongHash.SHA256 = members[0].SHA256
	wrongSize.Size++
	wrongRevision.Revision++
	wrongLast := members[2]
	wrongLast.Size++
	for name, test := range map[string]struct {
		members []bundle.Member
		want    error
	}{
		"unknown version":          {[]bundle.Member{members[0], unknown}, corestore.ErrNotFound},
		"trashed":                  {[]bundle.Member{members[0], trashed}, corestore.ErrNotFound},
		"another node's version":   {[]bundle.Member{members[0], wrongNode}, bundle.ErrConflict},
		"wrong hash":               {[]bundle.Member{members[0], wrongHash}, bundle.ErrConflict},
		"wrong size":               {[]bundle.Member{members[0], wrongSize}, bundle.ErrConflict},
		"wrong revision":           {[]bundle.Member{members[0], wrongRevision}, bundle.ErrConflict},
		"conflict before trashed":  {[]bundle.Member{wrongSize, trashed}, bundle.ErrConflict},
		"trashed in later batch":   {[]bundle.Member{members[0], members[1], trashed}, corestore.ErrNotFound},
		"conflict in later batch":  {[]bundle.Member{members[0], members[1], wrongLast}, bundle.ErrConflict},
		"unknown before conflicts": {[]bundle.Member{unknown, {NodeID: members[2].NodeID, VersionID: members[2].VersionID, SHA256: members[2].SHA256, Size: 99}}, corestore.ErrNotFound},
	} {
		require.ErrorIs(t, seal(test.members...), test.want, name)
	}
	var stored int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM export_members`).Scan(&stored))
	require.Equal(t, len(members), stored, "failed seals keep no members")
}

func TestExportAdmissionRejectsOversizedUploadBeforeResolution(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	called := false
	_, err := s.CreateExportSource(t.Context(), "owner", bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "upload", Total: bundle.MaxMembers + 1, MemberHash: storetest.FakeHash("aa")}, func(context.Context) ([]bundle.Member, error) {
		called = true
		return nil, nil
	})
	require.ErrorIs(t, err, bundle.ErrLimit)
	require.False(t, called)
	var count int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM export_sources`).Scan(&count))
	require.Zero(t, count)
}

func checkExportChunksSealExactVersionsAndRejectChangedRetries(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	n := storetest.MustFile(t, s, s.RootID(), "synthetic.txt", storetest.FakeHash("b1"), 1, "text/plain")
	old := bundle.Member{NodeID: n.ID, VersionID: n.CurrentVersionID, SHA256: n.BlobHash, Size: n.Size}
	next, _ := storetest.MustReplace(t, s, n.ID, n.Revision, storetest.FakeHash("b2"), 2, "text/plain")
	members := []bundle.Member{old, {NodeID: n.ID, VersionID: next.CurrentVersionID, SHA256: next.BlobHash, Size: next.Size}}
	source, err := s.CreateExportSource(t.Context(), "owner", bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "upload", Total: 2, MemberHash: productionstore.ExportMemberHash(members)}, nil)
	require.NoError(t, err)
	require.NoError(t, s.PutExportChunk(t.Context(), "owner", source.ID, 0, members))
	require.NoError(t, s.PutExportChunk(t.Context(), "owner", source.ID, 0, members))
	require.ErrorIs(t, s.PutExportChunk(t.Context(), "owner", source.ID, 0, []bundle.Member{old}), bundle.ErrConflict)
	sealed, err := s.SealExportSource(t.Context(), "owner", source.ID)
	require.NoError(t, err)
	require.Equal(t, 2, sealed.Total)
	require.Equal(t, "sealed", sealed.State)
}

func checkExportPlanPinsRolesAndCannotInventMissingText(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	n := storetest.MustFile(t, s, s.RootID(), "synthetic.txt", storetest.FakeHash("c1"), 12, "text/plain")
	source, err := s.CreateExportSource(t.Context(), "owner", bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "explicit", Members: []bundle.Member{{NodeID: n.ID, VersionID: n.CurrentVersionID, SHA256: n.BlobHash, Size: n.Size}}}, nil)
	require.NoError(t, err)
	_, err = s.CreateExportPlan(t.Context(), "owner", bundle.PlanRequest{OperationID: uuid.New().String(), SourceID: source.ID, MemberHash: source.MemberHash, Roles: []bundle.RolePolicy{{Role: "text"}}})
	require.ErrorIs(t, err, bundle.ErrUnavailable)
	request := bundle.PlanRequest{OperationID: uuid.New().String(), SourceID: source.ID, MemberHash: source.MemberHash, Roles: []bundle.RolePolicy{{Role: "original"}, {Role: "text", AllowUnavailable: true}}}
	plan, err := s.CreateExportPlan(t.Context(), "owner", request)
	require.NoError(t, err)
	require.NotEmpty(t, plan.Fingerprint)
	storetest.MustReplace(t, s, n.ID, n.Revision, storetest.FakeHash("c2"), 13, "text/plain")
	retry, err := s.CreateExportPlan(t.Context(), "owner", request)
	require.NoError(t, err)
	require.Equal(t, plan, retry)
	var documents []bundle.Document
	err = s.WalkExportDocuments(t.Context(), plan.ID, func(d bundle.Document) error { documents = append(documents, d); return nil })
	require.NoError(t, err)
	require.Len(t, documents, 1)
	require.Equal(t, n.CurrentVersionID, documents[0].VersionID)
	require.Equal(t, "unavailable", documents[0].Roles[1].Status)
	require.Empty(t, documents[0].Roles[1].Path)
}

func checkExportPlanFailureRollsBackAdmissionAndAllowsRetry(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := storetest.SeedRenditionCatalogVersions(t, s)
	profile := storetest.CatalogProcessingProfile(t, false)
	build := storetest.CatalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	attachment := processingstore.RenditionAttachmentRecord{
		ID: storetest.CatalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: build.ID, Profile: profile, AttachedAt: corestore.NowRFC3339(),
	}
	require.NoError(t, storetest.PublishRenditionForTest(t, s, attachment, corestore.NowRFC3339(), storetest.FakeHash("c1")))
	first := storetest.MustNodeAt(t, s, "/synthetic-source-a.pdf")
	second := storetest.MustNodeAt(t, s, "/synthetic-source-b.pdf")
	source, err := s.CreateExportSource(t.Context(), "owner", bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "nodes", NodeIDs: []int64{first.ID, second.ID}}, nil)
	require.NoError(t, err)
	request := bundle.PlanRequest{OperationID: uuid.New().String(), SourceID: source.ID, MemberHash: source.MemberHash, Roles: []bundle.RolePolicy{{Role: "original"}, {Role: "text"}}}
	failed, err := s.CreateExportPlan(t.Context(), "owner", request)
	require.ErrorIs(t, err, bundle.ErrUnavailable)
	require.Equal(t, 2, failed.RoleEntries, "the first member was populated before the second member lacked text")
	var plans, documents, roots int
	require.NoError(t, s.DB.QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM export_plans),(SELECT count(*) FROM export_documents),(SELECT count(*) FROM export_role_roots)`).Scan(&plans, &documents, &roots))
	require.Zero(t, plans, "failed admission must not reserve the operation or quota")
	require.Zero(t, documents)
	require.Zero(t, roots)

	attachment.ID = storetest.CatalogAttachmentSecond
	attachment.ContentVersionID = versions[1]
	require.NoError(t, storetest.PublishRenditionForTest(t, s, attachment, corestore.NowRFC3339(), storetest.FakeHash("c1")))
	plan, err := s.CreateExportPlan(t.Context(), "owner", request)
	require.NoError(t, err)
	require.NotEmpty(t, plan.Fingerprint)
	require.Equal(t, 4, plan.RoleEntries)
	stored, err := s.ExportPlan(t.Context(), "owner", plan.ID)
	require.NoError(t, err)
	require.Equal(t, plan, stored)
	retry, err := s.CreateExportPlan(t.Context(), "owner", request)
	require.NoError(t, err)
	require.Equal(t, plan, retry)
	request.Roles = []bundle.RolePolicy{{Role: "original"}}
	_, err = s.CreateExportPlan(t.Context(), "owner", request)
	require.ErrorIs(t, err, bundle.ErrConflict)
}

func checkExportPlanOptionalPagesRespectMetadataBounds(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	for _, pages := range []int{2, 30, 100} {
		t.Run(strconv.Itoa(pages), func(t *testing.T) {
			s := open(t)
			request := storetest.PageStoreRequest(t, s)
			var frames []document.PageFrameV1
			for page := 1; page <= pages; page++ {
				frame, err := document.NewPDFPageFrame(request.Source, page, [4]float64{0, 0, 72, 144}, [4]float64{0, 0, 72, 144}, 0)
				require.NoError(t, err)
				frames = append(frames, frame)
			}
			recipe := storetest.PageStoreRecipe()
			for offset := 0; offset < len(frames); offset += document.MaxRenderPages {
				batch := frames[offset:min(offset+document.MaxRenderPages, len(frames))]
				request.Pages = nil
				for _, frame := range batch {
					request.Pages = append(request.Pages, frame.Page)
				}
				_, err := s.QueuePageJob(t.Context(), uuid.New().String(), request)
				require.NoError(t, err)
				claim, err := s.ClaimPageJob(t.Context())
				require.NoError(t, err)
				require.NoError(t, s.PublishPageFrames(t.Context(), claim, frames))
				for _, frame := range batch {
					require.NoError(t, s.PublishPageImage(t.Context(), claim, storetest.PageStoreImage(t, frame, recipe), recipe, &corestore.BlobPhysical{Encoding: corestore.LooseEncodingRaw, StoredBytes: 10}))
				}
				require.NoError(t, s.FinishPageJob(t.Context(), claim, processingstore.PageJobCompleted, ""))
			}
			source, err := s.CreateExportSource(t.Context(), "owner", bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "explicit", Members: []bundle.Member{{NodeID: request.NodeID, VersionID: request.Source.VersionID, SHA256: request.Source.SHA256, Size: request.Source.Size}}}, nil)
			require.NoError(t, err)
			for _, optional := range []bool{false, true} {
				plan, err := s.CreateExportPlan(t.Context(), "owner", bundle.PlanRequest{OperationID: uuid.New().String(), SourceID: source.ID, MemberHash: source.MemberHash, Roles: []bundle.RolePolicy{{Role: "original"}, {Role: "pages", AllowUnavailable: optional}}})
				if pages > 2 && !optional {
					require.ErrorIs(t, err, bundle.ErrLimit)
					continue
				}
				require.NoError(t, err)
				require.NoError(t, s.WalkExportDocuments(t.Context(), plan.ID, func(d bundle.Document) error {
					require.Equal(t, "available", d.Roles[0].Status)
					if pages > 2 {
						require.Equal(t, []bundle.Role{{Role: "pages", Status: "unavailable"}}, d.Roles[1:])
						require.Empty(t, d.Frames)
					} else {
						require.Len(t, d.Roles, pages+1)
						require.Len(t, d.Frames, pages)
					}
					return nil
				}))
			}
		})
	}
}

func TestExportPlanReadUsesRetentionWithoutExtendingAdmission(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := storetest.New(t)
		n := storetest.MustFile(t, s, s.RootID(), "synthetic.txt", storetest.FakeHash("e1"), 12, "text/plain")
		source, err := s.CreateExportSource(t.Context(), "owner", bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "nodes", NodeIDs: []int64{n.ID}}, nil)
		require.NoError(t, err)
		request := bundle.PlanRequest{OperationID: uuid.New().String(), SourceID: source.ID, MemberHash: source.MemberHash, Roles: []bundle.RolePolicy{{Role: "original"}}}
		plan, err := s.CreateExportPlan(t.Context(), "owner", request)
		require.NoError(t, err)
		_, err = s.QueueExportJob(t.Context(), "owner", bundle.JobRequest{OperationID: uuid.New().String(), PlanID: plan.ID, Fingerprint: plan.Fingerprint})
		require.NoError(t, err)
		time.Sleep(11 * time.Minute)
		retained, err := s.ExportPlan(t.Context(), "owner", plan.ID)
		require.NoError(t, err)
		require.Equal(t, plan, retained, "retention must preserve the admitted header and fingerprint")
		_, err = s.CreateExportPlan(t.Context(), "owner", request)
		require.ErrorIs(t, err, bundle.ErrExpired)
		_, err = s.QueueExportJob(t.Context(), "owner", bundle.JobRequest{OperationID: uuid.New().String(), PlanID: plan.ID, Fingerprint: plan.Fingerprint})
		require.ErrorIs(t, err, bundle.ErrExpired)
		time.Sleep(2 * time.Hour)
		_, err = s.ExportPlan(t.Context(), "owner", plan.ID)
		require.ErrorIs(t, err, bundle.ErrExpired)
	})
}

func TestExportJobsClaimByCreationTimeThenID(t *testing.T) {
	t.Parallel()
	for _, delay := range []time.Duration{0, time.Nanosecond} {
		t.Run(delay.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := storetest.New(t)
				n := storetest.MustFile(t, s, s.RootID(), "synthetic.txt", storetest.FakeHash("e2"), 12, "text/plain")
				source, err := s.CreateExportSource(t.Context(), "owner", bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "nodes", NodeIDs: []int64{n.ID}}, nil)
				require.NoError(t, err)
				plan, err := s.CreateExportPlan(t.Context(), "owner", bundle.PlanRequest{OperationID: uuid.New().String(), SourceID: source.ID, MemberHash: source.MemberHash, Roles: []bundle.RolePolicy{{Role: "original"}}})
				require.NoError(t, err)
				ids := []string{"00000000-0000-4000-8000-000000000002", "00000000-0000-4000-8000-000000000001"}
				for _, id := range ids {
					_, err = s.QueueExportJob(t.Context(), "owner", bundle.JobRequest{OperationID: id, PlanID: plan.ID, Fingerprint: plan.Fingerprint})
					require.NoError(t, err)
					time.Sleep(delay)
				}
				if delay == 0 {
					ids[0], ids[1] = ids[1], ids[0]
				}
				for _, id := range ids {
					claim, err := s.ClaimExportJob(t.Context())
					require.NoError(t, err)
					require.Equal(t, id, claim.Job.ID)
				}
			})
		})
	}
}

func TestExportPathCache(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	paths := make(map[int64]string)
	folder := storetest.MustDir(t, s, s.RootID(), "folder")
	for _, file := range []struct {
		parent int64
		name   string
	}{{s.RootID(), "one.txt"}, {s.RootID(), "two.txt"}, {folder.ID, "nested.txt"}} {
		n := storetest.MustFile(t, s, file.parent, file.name, storetest.FakeHash("a1"), 12, "text/plain")
		d := bundle.Document{NodeID: n.ID, Name: file.name}
		require.NoError(t, productionstore.SetExportDocumentPath(t.Context(), s.DB, &d, sql.NullInt64{Int64: file.parent, Valid: true}, paths))
		expected, err := corestore.PathOf(t.Context(), s.DB, n.ID)
		require.NoError(t, err)
		require.Equal(t, expected, d.Path)
	}
	require.Len(t, paths, 2)

	full := make(map[int64]string)
	for i := range 1024 {
		full[int64(-i-1)] = "/other"
	}
	n := storetest.MustFile(t, s, folder.ID, "later.txt", storetest.FakeHash("a1"), 12, "text/plain")
	d := bundle.Document{NodeID: n.ID, Name: "later.txt"}
	require.NoError(t, productionstore.SetExportDocumentPath(t.Context(), s.DB, &d, sql.NullInt64{Int64: folder.ID, Valid: true}, full))
	require.Equal(t, map[int64]string{folder.ID: "/folder"}, full)
}
