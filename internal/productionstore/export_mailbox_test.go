package productionstore_test

import (
	"encoding/json/v2"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/bundle"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func checkExportCompletedMailboxCollectionPinsImportedVersions(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	_, err := s.ExportMailboxCollectionMembers(t.Context(), "one", uuid.NewString())
	require.ErrorIs(t, err, corestore.ErrNotFound)
	f := storetest.NewEmailFixture(t, s, "seed.eml")
	source, err := photostore.EmailVersion(t.Context(), s.DB, f.Publication.ContentVersionID)
	require.NoError(t, err)
	c := productionstore.MailboxContainerRequest{ID: "source\x00\\id", Owner: "one", SHA256: source.BlobHash, Size: source.Size, Format: "mbox"}
	_, err = s.BeginMailboxContainer(t.Context(), c)
	require.NoError(t, err)
	require.NoError(t, s.PutMailboxChunk(t.Context(), c.Owner, c.ID, productionstore.MailboxChunk{Index: 0, SHA256: c.SHA256, Size: c.Size}))
	_, err = s.SealMailboxContainer(t.Context(), c.Owner, c.ID, c.SHA256, c.Size)
	require.NoError(t, err)
	_, err = s.BeginMailboxJob(t.Context(), c.Owner, productionstore.MailboxJobRequest{ID: "job\x00\\id", ContainerID: c.ID, ContainerSHA256: c.SHA256, Settings: productionstore.MailboxSettings{DestinationID: s.RootID()}})
	require.NoError(t, err)
	j, err := s.ClaimMailboxJob(t.Context())
	require.NoError(t, err)
	require.NoError(t, s.RegisterMailboxArchive(t.Context(), productionstore.MailboxArchive{ID: "mailbox:" + j.CollectionID, Owner: c.Owner, Description: "Synthetic"}))
	settings, err := j.Settings.Canonical()
	require.NoError(t, err)
	location := productionstore.MailboxLocation{ContainerID: c.ID, Entry: "source.mbox", EntrySHA256: c.SHA256, Sequence: 1, End: c.Size, RawSHA256: c.SHA256, EMLSHA256: c.SHA256, EMLSize: c.Size, Separator: "From synthetic", Labels: []string{}}
	o := productionstore.MailboxOccurrence{JobID: j.ID, Ordinal: 1, Location: location}
	p := productionstore.MailboxTransferPublication{Owner: c.Owner, Request: productionstore.MailboxTransferRequest{ArchiveID: "mailbox:" + j.CollectionID, Reference: "0:1", SHA256: c.SHA256, Size: c.Size, Settings: settings, DestinationID: s.RootID(), Name: "message.eml"}, Email: f.Publication, Location: &location}
	require.NoError(t, s.CommitMailboxOccurrence(t.Context(), j.ID, j.Claim, o, &p))
	var r bundle.SourceRequest
	request := func() bundle.SourceRequest {
		raw := fmt.Sprintf(`{"operation_id":%q,"kind":"mailbox_collection","collection_id":%q}`, uuid.NewString(), j.CollectionID)
		require.NoError(t, json.Unmarshal([]byte(raw), &r))
		return r
	}
	_, err = s.CreateExportSource(t.Context(), c.Owner, request(), nil)
	require.ErrorIs(t, err, bundle.ErrConflict)
	require.NoError(t, s.FinishMailboxJob(t.Context(), j.ID, j.Claim, "complete", "", true))
	r = request()
	frozen, err := s.CreateExportSource(t.Context(), c.Owner, r, nil)
	require.NoError(t, err)
	require.Equal(t, 1, frozen.Total)
	items, err := s.MailboxOccurrences(t.Context(), c.Owner, j.ID, 0, 100)
	require.NoError(t, err)
	member := items[0].Target
	storetest.MustReplace(t, s, member.NodeID, corestore.UnconditionalRev, storetest.FakeHash("ff"), 19, "message/rfc822")
	retried, err := s.CreateExportSource(t.Context(), c.Owner, r, nil)
	require.NoError(t, err)
	require.Equal(t, frozen, retried)
	plan, err := s.CreateExportPlan(t.Context(), c.Owner, bundle.PlanRequest{OperationID: uuid.NewString(), SourceID: frozen.ID, MemberHash: frozen.MemberHash, Roles: []bundle.RolePolicy{{Role: "original"}}})
	require.NoError(t, err)
	require.NoError(t, s.WalkExportDocuments(t.Context(), plan.ID, func(d bundle.Document) error {
		require.Equal(t, member.VersionID, d.VersionID)
		require.Equal(t, member.SHA256, d.SHA256)
		return nil
	}))
	_, err = s.CreateExportSource(t.Context(), "other", request(), nil)
	require.ErrorIs(t, err, corestore.ErrNotFound)
}

func checkExportPublicationReleasedOnlyAfterRetentionCleanup(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	f := storetest.NewEmailFixture(t, s, "source.eml")
	view, err := s.PublishEmailGeneration(t.Context(), f.Publication)
	require.NoError(t, err)
	p, err := s.PublishEmailDocuments(t.Context(), storetest.AttachmentRequest(t, s, view, "retained-publication"))
	require.NoError(t, err)
	source, err := s.CreateExportSource(t.Context(), "owner", bundle.SourceRequest{OperationID: uuid.NewString(), Kind: "nodes", NodeIDs: []int64{view.Version.NodeID}}, nil)
	require.NoError(t, err)
	plan, err := s.CreateExportPlan(t.Context(), "owner", bundle.PlanRequest{OperationID: uuid.NewString(), SourceID: source.ID, MemberHash: source.MemberHash, Roles: []bundle.RolePolicy{{Role: "attachment_original"}}})
	require.NoError(t, err)
	unrelated := storetest.MustFile(t, s, s.RootID(), "unrelated.bin", storetest.FakeHash("e1"), 12, "application/x-custom\x00suffix")
	unrelatedSource, err := s.CreateExportSource(t.Context(), "owner", bundle.SourceRequest{OperationID: uuid.NewString(), Kind: "nodes", NodeIDs: []int64{unrelated.ID}}, nil)
	require.NoError(t, err)
	unrelatedPlan, err := s.CreateExportPlan(t.Context(), "owner", bundle.PlanRequest{OperationID: uuid.NewString(), SourceID: unrelatedSource.ID, MemberHash: unrelatedSource.MemberHash, Roles: []bundle.RolePolicy{{Role: "original"}}})
	require.NoError(t, err)
	require.ErrorIs(t, s.RemoveEmailDocumentPublication(t.Context(), p.OperationID, p.RequestDigest), bundle.ErrRetained)
	storetest.MustExec(t, s.DB, `UPDATE export_plans SET expires_at='2000-01-01T00:00:00.000000000Z' WHERE id=$1`, plan.ID)
	require.NoError(t, s.CleanupExportAuthority(t.Context()))
	require.NoError(t, s.RemoveEmailDocumentPublication(t.Context(), p.OperationID, p.RequestDigest))
	var documents []bundle.Document
	require.NoError(t, s.WalkExportDocuments(t.Context(), unrelatedPlan.ID, func(d bundle.Document) error { documents = append(documents, d); return nil }))
	require.Len(t, documents, 1)
	require.Equal(t, "application/x-custom\x00suffix", documents[0].MediaType)
}
