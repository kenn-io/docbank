package store

import (
	"bytes"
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
)

// A lost response must not cause a source resolver to select a newer head.
func checkExportSourceRetryFreezesHistoricalMembershipAndProtectsPrune(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	n, err := s.CreateFile(t.Context(), s.RootID(), "synthetic.txt", fakeHash("a1"), 12, "text/plain")
	require.NoError(t, err)
	request := bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "explicit", Members: []bundle.Member{{NodeID: n.ID, VersionID: n.CurrentVersionID, SHA256: n.BlobHash, Size: n.Size}}}
	calls := 0
	resolve := func(context.Context) ([]bundle.Member, error) { calls++; return request.Members, nil }
	first, err := s.CreateExportSource(t.Context(), "owner", request, resolve)
	require.NoError(t, err)
	next, _, err := s.ReplaceContent(t.Context(), n.ID, n.Revision, fakeHash("a2"), 13, "text/plain")
	require.NoError(t, err)
	retry, err := s.CreateExportSource(t.Context(), "owner", request, resolve)
	require.NoError(t, err)
	require.Equal(t, first, retry)
	require.Equal(t, 1, calls)
	_, err = s.PruneContentVersions(t.Context(), n.ID, next.Revision, VersionPruneSelector{AllPrior: true}, true)
	require.ErrorIs(t, err, bundle.ErrRetained)
	changed := request
	changed.Members = []bundle.Member{{NodeID: n.ID, VersionID: next.CurrentVersionID, SHA256: next.BlobHash, Size: next.Size}}
	_, err = s.CreateExportSource(t.Context(), "owner", changed, resolve)
	require.ErrorIs(t, err, bundle.ErrConflict)
	_, err = s.ExportSource(t.Context(), "other", first.ID)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestExportJobsFenceRestartCancelAndPortableAuthority(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	n, err := s.CreateFile(t.Context(), s.RootID(), "synthetic.txt", fakeHash("d1"), 12, "text/plain")
	require.NoError(t, err)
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
	var metadata bytes.Buffer
	require.NoError(t, s.ExportMetadata(t.Context(), &metadata))
	restored := newTestStore(t)
	require.NoError(t, restored.ImportMetadata(t.Context(), bytes.NewReader(metadata.Bytes())))
	_, err = restored.ExportPlan(t.Context(), "owner", plan.ID)
	require.ErrorIs(t, err, ErrNotFound)
	var docs []bundle.Document
	require.NoError(t, restored.WalkExportDocuments(t.Context(), plan.ID, func(d bundle.Document) error { docs = append(docs, d); return nil }))
	require.Len(t, docs, 1)
	// Cancellation drops the two-hour job extension. After the admission
	// window and terminal record expire, exact prune protection is released.
	_, err = s.db.ExecContext(t.Context(), `UPDATE export_jobs SET expires_at='2000-01-01T00:00:00.000000000Z' WHERE id=?`, job.ID)
	require.NoError(t, err)
	expired, err := s.ExpiredExportJobs(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{job.ID}, expired)
	require.NoError(t, s.DeleteExpiredExportJob(t.Context(), job.ID))
	_, err = s.db.ExecContext(t.Context(), `UPDATE export_plans SET expires_at='2000-01-01T00:00:00.000000000Z' WHERE id=?`, plan.ID)
	require.NoError(t, err)
	_, err = s.db.ExecContext(t.Context(), `UPDATE export_sources SET expires_at='2000-01-01T00:00:00.000000000Z' WHERE id=?`, source.ID)
	require.NoError(t, err)
	next, _, err := s.ReplaceContent(t.Context(), n.ID, n.Revision, fakeHash("d2"), 13, "text/plain")
	require.NoError(t, err)
	_, err = s.PruneContentVersions(t.Context(), n.ID, next.Revision, VersionPruneSelector{AllPrior: true}, true)
	require.ErrorIs(t, err, bundle.ErrRetained, "expired authority still protects its versions until cleanup")
	require.NoError(t, s.CleanupExportAuthority(t.Context()))
	_, err = s.PruneContentVersions(t.Context(), n.ID, next.Revision, VersionPruneSelector{AllPrior: true}, true)
	require.NoError(t, err)
}

func checkExportSealReportsFirstFailureInMemberOrder(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	s.exportChunkSize = 2
	members := make([]bundle.Member, 4)
	for i := range members {
		n, err := s.CreateFile(t.Context(), s.RootID(), fmt.Sprintf("member-%d.txt", i), fakeHash(fmt.Sprintf("a%d", i)), int64(i+1), "text/plain")
		require.NoError(t, err)
		members[i] = bundle.Member{NodeID: n.ID, VersionID: n.CurrentVersionID, SHA256: n.BlobHash, Size: n.Size, Revision: n.Revision}
	}
	trashed := members[3]
	_, _, err := s.Trash(t.Context(), trashed.NodeID, trashed.Revision)
	require.NoError(t, err)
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
		"unknown version":          {[]bundle.Member{members[0], unknown}, ErrNotFound},
		"trashed":                  {[]bundle.Member{members[0], trashed}, ErrNotFound},
		"another node's version":   {[]bundle.Member{members[0], wrongNode}, bundle.ErrConflict},
		"wrong hash":               {[]bundle.Member{members[0], wrongHash}, bundle.ErrConflict},
		"wrong size":               {[]bundle.Member{members[0], wrongSize}, bundle.ErrConflict},
		"wrong revision":           {[]bundle.Member{members[0], wrongRevision}, bundle.ErrConflict},
		"conflict before trashed":  {[]bundle.Member{wrongSize, trashed}, bundle.ErrConflict},
		"trashed in later batch":   {[]bundle.Member{members[0], members[1], trashed}, ErrNotFound},
		"conflict in later batch":  {[]bundle.Member{members[0], members[1], wrongLast}, bundle.ErrConflict},
		"unknown before conflicts": {[]bundle.Member{unknown, {NodeID: members[2].NodeID, VersionID: members[2].VersionID, SHA256: members[2].SHA256, Size: 99}}, ErrNotFound},
	} {
		require.ErrorIs(t, seal(test.members...), test.want, name)
	}
	var stored int
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT count(*) FROM export_members`).Scan(&stored))
	require.Equal(t, len(members), stored, "failed seals keep no members")
}

func TestExportAdmissionRejectsOversizedUploadBeforeResolution(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	called := false
	_, err := s.CreateExportSource(t.Context(), "owner", bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "upload", Total: bundle.MaxMembers + 1, MemberHash: fakeHash("aa")}, func(context.Context) ([]bundle.Member, error) {
		called = true
		return nil, nil
	})
	require.ErrorIs(t, err, bundle.ErrLimit)
	require.False(t, called)
	var count int
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT count(*) FROM export_sources`).Scan(&count))
	require.Zero(t, count)
}

func checkExportChunksSealExactVersionsAndRejectChangedRetries(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	n, err := s.CreateFile(t.Context(), s.RootID(), "synthetic.txt", fakeHash("b1"), 1, "text/plain")
	require.NoError(t, err)
	old := bundle.Member{NodeID: n.ID, VersionID: n.CurrentVersionID, SHA256: n.BlobHash, Size: n.Size}
	next, _, err := s.ReplaceContent(t.Context(), n.ID, n.Revision, fakeHash("b2"), 2, "text/plain")
	require.NoError(t, err)
	members := []bundle.Member{old, {NodeID: n.ID, VersionID: next.CurrentVersionID, SHA256: next.BlobHash, Size: next.Size}}
	source, err := s.CreateExportSource(t.Context(), "owner", bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "upload", Total: 2, MemberHash: ExportMemberHash(members)}, nil)
	require.NoError(t, err)
	require.NoError(t, s.PutExportChunk(t.Context(), "owner", source.ID, 0, members))
	require.NoError(t, s.PutExportChunk(t.Context(), "owner", source.ID, 0, members))
	require.ErrorIs(t, s.PutExportChunk(t.Context(), "owner", source.ID, 0, []bundle.Member{old}), bundle.ErrConflict)
	sealed, err := s.SealExportSource(t.Context(), "owner", source.ID)
	require.NoError(t, err)
	require.Equal(t, 2, sealed.Total)
	require.Equal(t, "sealed", sealed.State)
}

func checkExportPlanPinsRolesAndCannotInventMissingText(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	n, err := s.CreateFile(t.Context(), s.RootID(), "synthetic.txt", fakeHash("c1"), 12, "text/plain")
	require.NoError(t, err)
	source, err := s.CreateExportSource(t.Context(), "owner", bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "explicit", Members: []bundle.Member{{NodeID: n.ID, VersionID: n.CurrentVersionID, SHA256: n.BlobHash, Size: n.Size}}}, nil)
	require.NoError(t, err)
	_, err = s.CreateExportPlan(t.Context(), "owner", bundle.PlanRequest{OperationID: uuid.New().String(), SourceID: source.ID, MemberHash: source.MemberHash, Roles: []bundle.RolePolicy{{Role: "text"}}})
	require.ErrorIs(t, err, bundle.ErrUnavailable)
	request := bundle.PlanRequest{OperationID: uuid.New().String(), SourceID: source.ID, MemberHash: source.MemberHash, Roles: []bundle.RolePolicy{{Role: "original"}, {Role: "text", AllowUnavailable: true}}}
	plan, err := s.CreateExportPlan(t.Context(), "owner", request)
	require.NoError(t, err)
	require.NotEmpty(t, plan.Fingerprint)
	_, _, err = s.ReplaceContent(t.Context(), n.ID, n.Revision, fakeHash("c2"), 13, "text/plain")
	require.NoError(t, err)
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

func checkExportPlanFailureRollsBackAdmissionAndAllowsRetry(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	versions := seedRenditionCatalogVersions(t, s)
	profile := catalogProcessingProfile(t, false)
	build := catalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	attachment := RenditionAttachmentRecord{
		ID: catalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0],
		BuildID: build.ID, Profile: profile, AttachedAt: nowRFC3339(),
	}
	require.NoError(t, publishRenditionForTest(t, s, attachment, nowRFC3339(), fakeHash("c1")))
	first, err := s.NodeByPath(t.Context(), "/synthetic-source-a.pdf")
	require.NoError(t, err)
	second, err := s.NodeByPath(t.Context(), "/synthetic-source-b.pdf")
	require.NoError(t, err)
	source, err := s.CreateExportSource(t.Context(), "owner", bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "nodes", NodeIDs: []int64{first.ID, second.ID}}, nil)
	require.NoError(t, err)
	request := bundle.PlanRequest{OperationID: uuid.New().String(), SourceID: source.ID, MemberHash: source.MemberHash, Roles: []bundle.RolePolicy{{Role: "original"}, {Role: "text"}}}
	failed, err := s.CreateExportPlan(t.Context(), "owner", request)
	require.ErrorIs(t, err, bundle.ErrUnavailable)
	require.Equal(t, 2, failed.RoleEntries, "the first member was populated before the second member lacked text")
	var plans, documents, roots int
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM export_plans),(SELECT count(*) FROM export_documents),(SELECT count(*) FROM export_role_roots)`).Scan(&plans, &documents, &roots))
	require.Zero(t, plans, "failed admission must not reserve the operation or quota")
	require.Zero(t, documents)
	require.Zero(t, roots)

	attachment.ID = catalogAttachmentSecond
	attachment.ContentVersionID = versions[1]
	require.NoError(t, publishRenditionForTest(t, s, attachment, nowRFC3339(), fakeHash("c1")))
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

func checkExportPlanOptionalPagesRespectMetadataBounds(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	t.Parallel()
	for _, pages := range []int{2, 30, 100} {
		t.Run(strconv.Itoa(pages), func(t *testing.T) {
			s := open(t)
			request := pageStoreRequest(t, s)
			var frames []document.PageFrameV1
			for page := 1; page <= pages; page++ {
				frame, err := document.NewPDFPageFrame(request.Source, page, [4]float64{0, 0, 72, 144}, [4]float64{0, 0, 72, 144}, 0)
				require.NoError(t, err)
				frames = append(frames, frame)
			}
			recipe := pageStoreRecipe()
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
					require.NoError(t, s.PublishPageImage(t.Context(), claim, pageStoreImage(t, frame, recipe), recipe, &BlobPhysical{Encoding: looseEncodingRaw, StoredBytes: 10}))
				}
				require.NoError(t, s.FinishPageJob(t.Context(), claim, PageJobCompleted, ""))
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
		s := newTestStore(t)
		n, err := s.CreateFile(t.Context(), s.RootID(), "synthetic.txt", fakeHash("e1"), 12, "text/plain")
		require.NoError(t, err)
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
				s := newTestStore(t)
				n, err := s.CreateFile(t.Context(), s.RootID(), "synthetic.txt", fakeHash("e2"), 12, "text/plain")
				require.NoError(t, err)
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
	s := newTestStore(t)
	paths := make(map[int64]string)
	folder, err := s.Mkdir(t.Context(), s.RootID(), "folder")
	require.NoError(t, err)
	for _, file := range []struct {
		parent int64
		name   string
	}{{s.RootID(), "one.txt"}, {s.RootID(), "two.txt"}, {folder.ID, "nested.txt"}} {
		n, err := s.CreateFile(t.Context(), file.parent, file.name, fakeHash("a1"), 12, "text/plain")
		require.NoError(t, err)
		d := bundle.Document{NodeID: n.ID, Name: file.name}
		require.NoError(t, setExportDocumentPath(t.Context(), s.db, &d, sql.NullInt64{Int64: file.parent, Valid: true}, paths))
		expected, err := pathOf(t.Context(), s.db, n.ID)
		require.NoError(t, err)
		require.Equal(t, expected, d.Path)
	}
	require.Len(t, paths, 2)

	full := make(map[int64]string)
	for i := range 1024 {
		full[int64(-i-1)] = "/other"
	}
	n, err := s.CreateFile(t.Context(), folder.ID, "later.txt", fakeHash("a1"), 12, "text/plain")
	require.NoError(t, err)
	d := bundle.Document{NodeID: n.ID, Name: "later.txt"}
	require.NoError(t, setExportDocumentPath(t.Context(), s.db, &d, sql.NullInt64{Int64: folder.ID, Valid: true}, full))
	require.Equal(t, map[int64]string{folder.ID: "/folder"}, full)
}
