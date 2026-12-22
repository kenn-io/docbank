package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/document/bundle"
)

func TestOKFPlanAdmission(t *testing.T) {
	t.Parallel()
	hash := strings.Repeat("a", 64)
	valid := bundle.PlanRequest{OKF: &bundle.OKFExport{ProfileFingerprint: hash, AttachmentID: hash, BuildID: hash}, Roles: []bundle.RolePolicy{{Role: "okf_markdown"}}}
	require.NoError(t, validateOKFPlanRequest(&valid))
	tests := []bundle.PlanRequest{
		{Roles: valid.Roles},
		{OKF: valid.OKF, Roles: []bundle.RolePolicy{{Role: "text"}}},
		{OKF: valid.OKF, Roles: []bundle.RolePolicy{{Role: "okf_markdown"}, {Role: "text"}}},
		{OKF: valid.OKF, Roles: valid.Roles, VolumeLimits: &bundle.VolumeLimits{}},
		{OKF: valid.OKF, Roles: valid.Roles, DuplicatePolicy: "collapse_exact_content"},
		{OKF: &bundle.OKFExport{}, Roles: valid.Roles},
	}
	for _, test := range tests {
		require.ErrorIs(t, validateOKFPlanRequest(&test), bundle.ErrConflict)
	}
	request := bundle.PlanRequest{Roles: []bundle.RolePolicy{{Role: "original"}}, OKF: &bundle.OKFExport{}}
	err := validateOKFPlanRequest(&request)
	require.ErrorIs(t, err, bundle.ErrConflict)
	require.ErrorContains(t, err, "must be supplied together")
	request.Roles = []bundle.RolePolicy{{Role: "okf_markdown"}, {Role: "original"}}
	err = validateOKFPlanRequest(&request)
	require.ErrorIs(t, err, bundle.ErrConflict)
	require.ErrorContains(t, err, "one okf_markdown role")
}

func checkExportOKFPlanSealAndReplay(t *testing.T, open func(*testing.T) *Store) {
	t.Helper()
	s := open(t)
	versions := seedRenditionCatalogVersions(t, s)
	profile := catalogProcessingProfile(t, false)
	build := catalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	attachment := RenditionAttachmentRecord{ID: catalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0], BuildID: build.ID, Profile: profile, AttachedAt: "2026-08-22T10:00:00.000000000Z"}
	require.NoError(t, publishRenditionForTest(t, s, attachment, "2026-08-22T10:01:00.000000000Z", testSHA256([]byte("okf-generation"))))
	node, err := s.NodeByPath(t.Context(), "/synthetic-source-a.pdf")
	require.NoError(t, err)
	for _, name := range []string{"éclair", "Zebra"} {
		tag, e := s.CreateTag(t.Context(), name)
		require.NoError(t, e)
		_, e = s.AssignTag(t.Context(), tag.ID, node.ID, node.Revision)
		require.NoError(t, e)
		node, e = s.NodeByID(t.Context(), node.ID)
		require.NoError(t, e)
	}
	m := bundle.Member{NodeID: node.ID, VersionID: versions[0], SHA256: node.BlobHash, Size: node.Size, Revision: node.Revision}
	source, err := s.CreateExportSource(t.Context(), "owner", bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "explicit", Members: []bundle.Member{m}}, nil)
	require.NoError(t, err)
	request := bundle.PlanRequest{OperationID: uuid.New().String(), SourceID: source.ID, MemberHash: source.MemberHash, Roles: []bundle.RolePolicy{{Role: "okf_markdown"}}, OKF: &bundle.OKFExport{ProfileFingerprint: profile.Fingerprint, AttachmentID: attachment.ID, BuildID: build.ID}}
	input, err := s.ExportOKFInput(t.Context(), "owner", request)
	require.NoError(t, err)
	require.Equal(t, m, input.Member)
	require.Equal(t, catalogMarkdownBlobHash, input.ArtifactSHA256)
	require.Equal(t, build.ProviderReceipt, input.Build.ProviderReceipt)
	require.Equal(t, build.CompletedAt, input.Build.CompletedAt)
	stale := *request.OKF
	stale.BuildID = strings.Repeat("b", 64)
	staleRequest := request
	staleRequest.OKF = &stale
	_, err = s.ExportOKFInput(t.Context(), "owner", staleRequest)
	require.ErrorIs(t, err, bundle.ErrConflict)
	other, err := s.NodeByPath(t.Context(), "/synthetic-source-b.pdf")
	require.NoError(t, err)
	otherMember := bundle.Member{NodeID: other.ID, VersionID: versions[1], SHA256: other.BlobHash, Size: other.Size, Revision: other.Revision}
	otherSource, err := s.CreateExportSource(t.Context(), "owner", bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "explicit", Members: []bundle.Member{otherMember}}, nil)
	require.NoError(t, err)
	otherRequest := request
	otherRequest.SourceID, otherRequest.MemberHash = otherSource.ID, otherSource.MemberHash
	_, err = s.ExportOKFInput(t.Context(), "owner", otherRequest)
	require.ErrorIs(t, err, bundle.ErrConflict)
	require.Len(t, input.Tags, 2)
	require.Equal(t, "Zebra", input.Tags[0].Name)
	require.Equal(t, "éclair", input.Tags[1].Name)
	a := PreparedOKFExport{Input: input, Receipt: bundle.OKFReceipt{Version: 1, Source: m, NodeRevision: m.Revision, Option: *request.OKF, ArtifactSHA256: input.ArtifactSHA256, ArtifactSize: input.ArtifactSize, Resource: "https://example.invalid/archive/api/v1/versions/" + m.VersionID + "/content"}, SHA256: fakeHash("b3"), Size: 99, Physical: BlobPhysical{Encoding: looseEncodingRaw, StoredBytes: 99, Created: true}}
	a.Input.Name = "changed"
	_, _, err = s.SealOKFExportPlan(t.Context(), "owner", request, a)
	require.ErrorIs(t, err, bundle.ErrConflict)
	a.Input = input
	for _, tamper := range []func(*bundle.OKFReceipt){
		func(r *bundle.OKFReceipt) { r.Source.Size++ },
		func(r *bundle.OKFReceipt) { r.Option.IncludeSourceSHA256 = true },
		func(r *bundle.OKFReceipt) { r.NodeRevision++ },
		func(r *bundle.OKFReceipt) {
			r.Resource = "https://example.invalid/archive/api/v1/versions/" + versions[1] + "/content"
		},
	} {
		tampered := a
		tamper(&tampered.Receipt)
		_, _, err = s.SealOKFExportPlan(t.Context(), "owner", request, tampered)
		require.ErrorIs(t, err, bundle.ErrConflict)
	}
	var roots int
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT count(*) FROM export_role_roots`).Scan(&roots))
	require.Zero(t, roots)
	plan, _, err := s.SealOKFExportPlan(t.Context(), "owner", request, a)
	require.NoError(t, err)
	replay, found, err := s.ExportPlanReplay(t.Context(), "owner", request)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, plan, replay)
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT count(*) FROM export_role_roots WHERE plan_id=$1 AND blob_hash=$2`, plan.ID, a.SHA256).Scan(&roots))
	require.Equal(t, 1, roots)
	var paths []string
	require.NoError(t, s.WalkExportDocuments(t.Context(), plan.ID, func(d bundle.Document) error {
		paths = append(paths, d.Path)
		return nil
	}))
	require.Equal(t, []string{"/synthetic-source-a.pdf"}, paths)
}

func TestOKFTagCountAndIdentityBudget(t *testing.T) {
	t.Parallel()
	s, versions := newRenditionCatalogFixture(t)
	profile := catalogProcessingProfile(t, false)
	build := catalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	attachment := RenditionAttachmentRecord{ID: catalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0], BuildID: build.ID, Profile: profile, AttachedAt: "2026-08-22T10:00:00.000000000Z"}
	require.NoError(t, publishRenditionForTest(t, s, attachment, "2026-08-22T10:01:00.000000000Z", testSHA256([]byte("okf-generation"))))
	node, err := s.NodeByPath(t.Context(), "/synthetic-source-a.pdf")
	require.NoError(t, err)
	m := bundle.Member{NodeID: node.ID, VersionID: versions[0], SHA256: node.BlobHash, Size: node.Size, Revision: node.Revision}
	option := bundle.OKFExport{ProfileFingerprint: profile.Fingerprint, AttachmentID: attachment.ID, BuildID: build.ID}
	for i := range 257 {
		id := uuid.New().String()
		_, err = s.db.ExecContext(t.Context(), `INSERT INTO tags(id,name) VALUES($1,$2)`, id, fmt.Sprintf("tag-%03d", i))
		require.NoError(t, err)
		_, err = s.db.ExecContext(t.Context(), `INSERT INTO node_tags(node_id,tag_id) VALUES($1,$2)`, node.ID, id)
		require.NoError(t, err)
		if i == 255 {
			input, e := s.exportOKFInput(t.Context(), s.db, m, option)
			require.NoError(t, e)
			require.Len(t, input.Tags, 256)
		}
	}
	_, err = s.exportOKFInput(t.Context(), s.db, m, option)
	require.ErrorIs(t, err, bundle.ErrLimit)
	require.ErrorContains(t, err, "tag IDs and names")
	_, err = s.db.ExecContext(t.Context(), `DELETE FROM node_tags WHERE tag_id=(SELECT id FROM tags WHERE name=$1)`, "tag-256")
	require.NoError(t, err)
	_, err = s.db.ExecContext(t.Context(), `UPDATE tags SET name=name || $1`, strings.Repeat("x", 32))
	require.NoError(t, err)
	_, err = s.exportOKFInput(t.Context(), s.db, m, option)
	require.ErrorIs(t, err, bundle.ErrLimit)
	require.ErrorContains(t, err, "16 KiB")
}

func TestOKFAuthorityChangesRefuseSeal(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"tag rename", "trash", "changed head"} {
		t.Run(change, func(t *testing.T) {
			s, versions := newRenditionCatalogFixture(t)
			profile := catalogProcessingProfile(t, false)
			build := catalogRenditionBuild(s, profile)
			require.NoError(t, s.StageRenditionBuild(t.Context(), build))
			a := RenditionAttachmentRecord{ID: catalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: versions[0], BuildID: build.ID, Profile: profile, AttachedAt: "2026-08-22T10:00:00.000000000Z"}
			require.NoError(t, publishRenditionForTest(t, s, a, "2026-08-22T10:01:00.000000000Z", testSHA256([]byte("okf-generation"))))
			node, err := s.NodeByPath(t.Context(), "/synthetic-source-a.pdf")
			require.NoError(t, err)
			tag, err := s.CreateTag(t.Context(), "synthetic")
			require.NoError(t, err)
			if change == "tag rename" {
				_, err = s.AssignTag(t.Context(), tag.ID, node.ID, node.Revision)
				require.NoError(t, err)
				node, err = s.NodeByID(t.Context(), node.ID)
				require.NoError(t, err)
			}
			m := bundle.Member{NodeID: node.ID, VersionID: versions[0], SHA256: node.BlobHash, Size: node.Size, Revision: node.Revision}
			source, err := s.CreateExportSource(t.Context(), "owner", bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "explicit", Members: []bundle.Member{m}}, nil)
			require.NoError(t, err)
			request := bundle.PlanRequest{OperationID: uuid.New().String(), SourceID: source.ID, MemberHash: source.MemberHash, Roles: []bundle.RolePolicy{{Role: "okf_markdown"}}, OKF: &bundle.OKFExport{ProfileFingerprint: profile.Fingerprint, AttachmentID: a.ID, BuildID: build.ID}}
			input, err := s.ExportOKFInput(t.Context(), "owner", request)
			require.NoError(t, err)
			frozen := PreparedOKFExport{Input: input, Receipt: bundle.OKFReceipt{Version: 1, Source: m, NodeRevision: m.Revision, Option: *request.OKF, ArtifactSHA256: input.ArtifactSHA256, ArtifactSize: input.ArtifactSize, Resource: "https://example.invalid/archive/api/v1/versions/" + m.VersionID + "/content"}, SHA256: fakeHash("b3"), Size: 99, Physical: BlobPhysical{Encoding: looseEncodingRaw, StoredBytes: 99, Created: true}}
			switch change {
			case "tag rename":
				tag, err = s.TagByID(t.Context(), tag.ID)
				require.NoError(t, err)
				_, err = s.RenameTag(t.Context(), tag.ID, tag.Revision, "renamed")
			case "trash":
				_, _, err = s.Trash(t.Context(), node.ID, node.Revision)
			case "changed head":
				newBuild := cloneCatalogBuild(build)
				newBuild.ID = testSHA256([]byte("next-okf-build"))
				for i := range newBuild.Artifacts {
					newBuild.Artifacts[i].ID = "artifact_" + testSHA256([]byte(fmt.Sprintf("next-artifact-%d", i)))
				}
				newBuild.Units[0].ID = "rendition_unit_" + testSHA256([]byte("next-unit"))
				newBuild.LexicalSegments[0].ID = "lexical_segment_" + testSHA256([]byte("next-segment"))
				newBuild.LexicalSegments[0].UnitID = newBuild.Units[0].ID
				require.NoError(t, s.StageRenditionBuild(t.Context(), newBuild))
				next := a
				next.BuildID = newBuild.ID
				next.ID = testSHA256([]byte("next-okf-attachment"))
				next.AttachedAt = "2026-08-22T11:00:00.000000000Z"
				err = publishRenditionForTest(t, s, next, "2026-08-22T11:01:00.000000000Z", testSHA256([]byte("next-okf-generation")))
			}
			require.NoError(t, err)
			_, _, err = s.SealOKFExportPlan(t.Context(), "owner", request, frozen)
			require.ErrorIs(t, err, bundle.ErrConflict)
			var count int
			require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT count(*) FROM export_role_roots WHERE plan_id=$1`, request.OperationID).Scan(&count))
			require.Zero(t, count)
		})
	}
}

func TestOKFHiddenPhotoRefusesSealWithoutSession(t *testing.T) {
	t.Parallel()
	s, _ := newRenditionCatalogFixture(t)
	profile := catalogProcessingProfile(t, false)
	build := catalogRenditionBuild(s, profile)
	require.NoError(t, s.StageRenditionBuild(t.Context(), build))
	node, err := s.CreateFile(t.Context(), s.RootID(), "synthetic.jpg", catalogSourceHash, int64(len(catalogBlobContents[catalogSourceHash])), "image/jpeg")
	require.NoError(t, err)
	attachment := RenditionAttachmentRecord{ID: catalogAttachmentFirst, VaultID: s.VaultID(), ContentVersionID: node.CurrentVersionID, BuildID: build.ID, Profile: profile, AttachedAt: "2026-08-22T10:00:00.000000000Z"}
	require.NoError(t, publishRenditionForTest(t, s, attachment, "2026-08-22T10:01:00.000000000Z", testSHA256([]byte("photo-okf-generation"))))
	member := bundle.Member{NodeID: node.ID, VersionID: node.CurrentVersionID, SHA256: node.BlobHash, Size: node.Size, Revision: node.Revision}
	source, err := s.CreateExportSource(t.Context(), "owner", bundle.SourceRequest{OperationID: uuid.New().String(), Kind: "explicit", Members: []bundle.Member{member}}, nil)
	require.NoError(t, err)
	request := bundle.PlanRequest{OperationID: uuid.New().String(), SourceID: source.ID, MemberHash: source.MemberHash, Roles: []bundle.RolePolicy{{Role: "okf_markdown"}}, OKF: &bundle.OKFExport{ProfileFingerprint: profile.Fingerprint, AttachmentID: attachment.ID, BuildID: build.ID}}
	input, err := s.ExportOKFInput(t.Context(), "owner", request)
	require.NoError(t, err)
	prepared := PreparedOKFExport{Input: input, Receipt: bundle.OKFReceipt{Version: 1, Source: member, NodeRevision: member.Revision, Option: *request.OKF, ArtifactSHA256: input.ArtifactSHA256, ArtifactSize: input.ArtifactSize, Resource: "https://example.invalid/archive/api/v1/versions/" + member.VersionID + "/content"}, SHA256: fakeHash("b3"), Size: 99, Physical: BlobPhysical{Encoding: looseEncodingRaw, StoredBytes: 99, Created: true}}
	require.NoError(t, s.SetupPhotoHidden(t.Context(), "synthetic-passcode"))
	asset, err := s.PhotoAssetForNode(t.Context(), node.ID)
	require.NoError(t, err)
	_, err = s.SetPhotoAssetHidden(t.Context(), asset.ID, asset.Revision, true)
	require.NoError(t, err)
	_, _, err = s.SealOKFExportPlan(t.Context(), "owner", request, prepared)
	require.ErrorIs(t, err, ErrHiddenLocked)
}

// TestOKFRetainedProvenance validates immutable evidence directly at its owner.
func TestOKFRetainedProvenance(t *testing.T) {
	t.Parallel()
	s, versions := newRenditionCatalogFixture(t)
	profile := catalogProcessingProfile(t, false)
	request := renditionJobTestRequest(versions[0], profile)
	snapshot := renditionJobTestSnapshot(request)
	grantRenditionJobConsent(t, s, request)
	job, waiter, err := s.EnqueueRenditionJob(t.Context(), request)
	require.NoError(t, err)
	at := time.Now().UTC().Add(time.Second)
	claim, err := s.ClaimRenditionJob(t.Context(), job.ID, "synthetic-worker", at, time.Minute)
	require.NoError(t, err)
	_, err = s.BeginRenditionProvider(t.Context(), claim, waiter.ID, at, snapshot)
	require.NoError(t, err)
	auth := snapshot.Authorization
	fingerprint, err := auth.Fingerprint()
	require.NoError(t, err)
	raw, err := json.Marshal(auth, json.Deterministic(true))
	require.NoError(t, err)
	sum := sha256.Sum256(raw)
	receipt := document.RenditionReceipt{ProviderID: auth.ProviderID, DescriptorFingerprint: auth.DescriptorFingerprint, PolicyFingerprint: auth.PolicyFingerprint, RenditionRequestFingerprint: auth.RenditionRequestFingerprint, SourceSHA256: auth.SourceSHA256, AuthorizationFingerprint: fingerprint, OperationID: "synthetic-operation", StartedAt: "2026-08-25T00:01:00.000000000Z", CompletedAt: "2026-08-25T00:02:00.000000000Z"}
	build := RenditionBuildRecord{ID: job.ID, RenditionRequestFingerprint: profile.RenditionRequestFingerprint, AuthorizationChecksum: hex.EncodeToString(sum[:]), ProviderOperationID: receipt.OperationID, CompletedAt: receipt.CompletedAt}
	_, valid := okfGeneratedProof(receipt, snapshot, profile, build)
	require.True(t, valid)
	for _, tc := range []struct {
		name   string
		change func(*document.RenditionReceipt, *RenditionBuildRecord)
	}{
		{"descriptor", func(r *document.RenditionReceipt, _ *RenditionBuildRecord) {
			r.DescriptorFingerprint = strings.Repeat("f", 64)
		}},
		{"policy", func(r *document.RenditionReceipt, _ *RenditionBuildRecord) {
			r.PolicyFingerprint = strings.Repeat("f", 64)
		}},
		{"authorization fingerprint", func(r *document.RenditionReceipt, _ *RenditionBuildRecord) {
			r.AuthorizationFingerprint = strings.Repeat("f", 64)
		}},
		{"started timestamp", func(r *document.RenditionReceipt, _ *RenditionBuildRecord) { r.StartedAt = "2020-01-01T00:00:00Z" }},
		{"completed timestamp", func(r *document.RenditionReceipt, _ *RenditionBuildRecord) { r.CompletedAt = "2020-01-01T00:00:00Z" }},
		{"authorization checksum", func(_ *document.RenditionReceipt, b *RenditionBuildRecord) {
			b.AuthorizationChecksum = strings.Repeat("f", 64)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, b := receipt, build
			tc.change(&r, &b)
			_, ok := okfGeneratedProof(r, snapshot, profile, b)
			require.False(t, ok)
		})
	}
	raw, err = json.Marshal(receipt)
	require.NoError(t, err)
	build.ProviderReceipt = raw
	generated, valid, err := okfGenerated(t.Context(), s.db, build, profile.Fingerprint, auth.SourceSHA256)
	require.NoError(t, err)
	require.True(t, valid, "known receipt and snapshot substantiate attribution")
	require.Equal(t, "process:"+receipt.ProviderID, generated.By)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(raw, &fields))
	fields["future_member"] = "retained"
	build.ProviderReceipt, err = json.Marshal(fields)
	require.NoError(t, err)
	_, valid, err = okfGenerated(t.Context(), s.db, build, profile.Fingerprint, auth.SourceSHA256)
	require.NoError(t, err)
	require.False(t, valid, "unknown receipt member omits attribution")
	delete(fields, "future_member")
	fields["provider_id"] = 42
	build.ProviderReceipt, err = json.Marshal(fields)
	require.NoError(t, err)
	_, valid, err = okfGenerated(t.Context(), s.db, build, profile.Fingerprint, auth.SourceSHA256)
	require.NoError(t, err)
	require.False(t, valid, "malformed receipt omits attribution")
	fields["provider_id"] = receipt.ProviderID
	fields["source_sha256"] = strings.Repeat("f", 64)
	build.ProviderReceipt, err = json.Marshal(fields)
	require.NoError(t, err)
	_, _, err = okfGenerated(t.Context(), s.db, build, profile.Fingerprint, auth.SourceSHA256)
	require.ErrorIs(t, err, bundle.ErrConflict)
}
