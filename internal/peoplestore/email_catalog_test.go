package peoplestore_test

import (
	"bytes"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/emailmime"
	"go.kenn.io/docbank/internal/peoplestore"
	"go.kenn.io/docbank/internal/photostore"
	"go.kenn.io/docbank/internal/store"
	"go.kenn.io/docbank/internal/storetest"
)

func emailTableCounts(t *testing.T, s *store.Store) []int {
	t.Helper()
	var result []int
	for _, table := range []string{"email_generations", "email_part_artifacts", "email_attachments", "email_heads", "email_body_results", "rendition_blob_staging"} {
		var n int
		require.NoError(t, s.DB.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+table).Scan(&n))
		result = append(result, n)
	}
	return result
}

func checkEmailPublicationSharesGenerationAndRetiresStaging(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	f := storetest.NewEmailFixture(t, s, "first.eml")
	first, err := s.PublishEmailGeneration(t.Context(), f.Publication)
	require.NoError(t, err)
	require.Equal(t, "pending", first.BodySearch.State)
	for hash := range f.Bytes {
		var n int
		require.NoError(t, s.DB.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM rendition_blob_staging WHERE blob_hash=$1", hash).Scan(&n))
		require.Zero(t, n)
	}
	node := storetest.MustFile(t, s, s.RootID(), "second.eml", first.Version.BlobHash, first.Version.Size, "message/rfc822")
	p := f.Publication
	p.ContentVersionID = node.CurrentVersionID
	second, err := s.PublishEmailGeneration(t.Context(), p)
	require.NoError(t, err)
	require.Equal(t, first.Generation.ID, second.Generation.ID)
	require.NotEqual(t, first.Attachment.ID, second.Attachment.ID)
	require.Equal(t, first.Version.ID, first.Attachment.ContentVersionID)
	require.Equal(t, second.Version.ID, second.Attachment.ContentVersionID)
	again, err := s.PublishEmailGeneration(t.Context(), f.Publication)
	require.NoError(t, err)
	require.Equal(t, first.Attachment.AttachedAt, again.PublishedAt)
	unrelated := storetest.MustFile(t, s, s.RootID(), "other.eml", storetest.FakeHash("a4"), 4, "message/rfc822")
	_, err = s.EmailMetadataGeneration(t.Context(), unrelated.CurrentVersionID, first.Generation.ID)
	require.ErrorIs(t, err, corestore.ErrNotFound)
	for _, a := range f.Publication.Artifacts {
		r, err := s.EmailPart(t.Context(), first.Version.ID, first.Generation.ID, a.PartPath, a.Role)
		require.NoError(t, err)
		require.Equal(t, a.BlobSHA256, r.BlobSHA256)
		if a.PartPath == "1.2" {
			require.Equal(t, "sample.bin", r.Filename)
		}
	}
	storetest.CheckRetentionMetadata(t, s)
}

func checkEmailSupersededBeforeBodyPublication(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	f := storetest.NewEmailFixture(t, s, "message.eml")
	_, cursor, err := s.VaultChanges(t.Context(), "", 500)
	require.NoError(t, err)
	first, err := s.PublishEmailGeneration(t.Context(), f.Publication)
	require.NoError(t, err)
	require.Equal(t, "pending", first.BodySearch.State)
	changed := first.Evidence
	changed.Recipe.GoVersion += "-different"
	next := f.Publication
	next.CanonicalJSON, _, err = document.MarshalEmailV1(changed)
	require.NoError(t, err)
	selected, err := s.PublishEmailGeneration(t.Context(), next)
	require.NoError(t, err)
	require.Equal(t, "pending", selected.BodySearch.State)
	historical, err := s.EmailMetadataGeneration(t.Context(), first.Version.ID, first.Generation.ID)
	require.NoError(t, err)
	require.Equal(t, photostore.EmailBodySearch{State: "unavailable", Reason: new("superseded")}, historical.BodySearch)
	reselected, err := s.PublishEmailGeneration(t.Context(), f.Publication)
	require.NoError(t, err)
	require.Equal(t, "pending", reselected.BodySearch.State)
	_, err = s.PublishEmailGeneration(t.Context(), f.Publication)
	require.NoError(t, err)
	changes, _, err := s.VaultChanges(t.Context(), cursor, 500)
	require.NoError(t, err)
	require.Len(t, changes, 3, "initial selection, changed head, and reselection; retry is silent")
	for _, change := range changes {
		require.Equal(t, "processed", change.Kind)
		require.Equal(t, first.Version.NodeID, change.NodeID)
	}
}

func TestEmailPublicationRejectsInvalidAuthorityAtomically(t *testing.T) {
	t.Parallel()
	for _, tc := range []string{"canonical", "omitted", "extra", "role", "size", "source", "missing_blob"} {
		t.Run(tc, func(t *testing.T) {
			s := storetest.New(t)
			f := storetest.NewEmailFixture(t, s, "source.eml")
			first, err := s.PublishEmailGeneration(t.Context(), f.Publication)
			require.NoError(t, err)
			p := f.Publication
			p.Artifacts = slices.Clone(p.Artifacts)
			p.CanonicalJSON = bytes.Clone(p.CanonicalJSON)
			switch tc {
			case "canonical":
				p.CanonicalJSON = append(p.CanonicalJSON, ' ')
			case "omitted":
				p.Artifacts = p.Artifacts[1:]
			case "extra":
				p.Artifacts = append(p.Artifacts, p.Artifacts[0])
			case "role":
				p.Artifacts[0].Role = "unknown"
			case "size":
				p.Artifacts[0].Size++
			case "source":
				n, e := s.CreateFile(t.Context(), s.RootID(), "wrong.eml", storetest.FakeHash("a5"), 5, "message/rfc822")
				require.NoError(t, e)
				p.ContentVersionID = n.CurrentVersionID
			case "missing_blob":
				storetest.MustExec(t, s.DB, "PRAGMA foreign_keys=OFF")
				storetest.MustExec(t, s.DB, "DELETE FROM blobs WHERE hash=?", p.Artifacts[0].BlobSHA256)
				storetest.MustExec(t, s.DB, "PRAGMA foreign_keys=ON")
			}
			before := emailTableCounts(t, s)
			_, err = s.PublishEmailGeneration(t.Context(), p)
			require.Error(t, err)
			require.Equal(t, before, emailTableCounts(t, s))
			var selected string
			require.NoError(t, s.DB.QueryRowContext(t.Context(), "SELECT attachment_id FROM email_heads WHERE content_version_id=?", first.Version.ID).Scan(&selected))
			require.Equal(t, first.Attachment.ID, selected)
		})
	}
}

func TestEmailPublicationRollbackPreservesNewStagingAndOldHead(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	f := storetest.NewEmailFixture(t, s, "source.eml")
	first, err := s.PublishEmailGeneration(t.Context(), f.Publication)
	require.NoError(t, err)
	changed := first.Evidence
	changed.Recipe.GoVersion += "-different"
	p := f.Publication
	p.CanonicalJSON, _, err = document.MarshalEmailV1(changed)
	require.NoError(t, err)
	for _, a := range p.Artifacts {
		require.NoError(t, s.RecordRenditionBlob(t.Context(), a.BlobSHA256, a.Size, corestore.BlobPhysical{Encoding: "raw", StoredBytes: a.Size, PackEligible: true, Created: true}))
	}
	before := emailTableCounts(t, s)
	storetest.MustExec(t, s.DB, `CREATE TRIGGER fail_email_head BEFORE UPDATE ON email_heads BEGIN SELECT RAISE(ABORT,'synthetic email head failure'); END`)
	_, err = s.PublishEmailGeneration(t.Context(), p)
	require.ErrorContains(t, err, "synthetic email head failure")
	require.Equal(t, before, emailTableCounts(t, s))
	got, err := s.EmailMetadata(t.Context(), first.Version.ID)
	require.NoError(t, err)
	require.Equal(t, first.Generation.ID, got.Generation.ID)
	storetest.MustExec(t, s.DB, `DROP TRIGGER fail_email_head`)
	_, err = s.PublishEmailGeneration(t.Context(), p)
	require.NoError(t, err)
	require.Zero(t, emailTableCounts(t, s)[5])
}

func checkEmailMissingStatesAndDeterministicRefusal(t *testing.T, open func(*testing.T) *store.Store) {
	t.Helper()
	t.Parallel()
	s := open(t)
	f := storetest.NewEmailFixture(t, s, "pending.eml")
	v, err := s.EmailMetadata(t.Context(), f.Publication.ContentVersionID)
	require.ErrorIs(t, err, photostore.ErrEmailPending)
	require.Equal(t, f.Publication.ContentVersionID, v.Version.ID)
	n := storetest.MustFile(t, s, s.RootID(), "unsupported.eml", storetest.FakeHash("a6"), 6, "application/octet-stream")
	v, err = s.EmailMetadata(t.Context(), n.CurrentVersionID)
	require.ErrorIs(t, err, photostore.ErrEmailNotSupported)
	require.Equal(t, n.CurrentVersionID, v.Version.ID)
	v, err = s.EmailMetadata(t.Context(), "missing")
	require.ErrorIs(t, err, corestore.ErrNotFound)
	require.Empty(t, v.Version.ID)
	n = storetest.MustFile(t, s, s.RootID(), "oversize.eml", storetest.FakeHash("a7"), 128<<20+1, "message/rfc822")
	decoded, err := emailmime.Decode(t.Context(), n.BlobHash, n.Size, bytes.NewReader(nil), t.TempDir())
	require.NoError(t, err)
	defer func() { require.NoError(t, decoded.Close()) }()
	encoded, _, err := document.MarshalEmailV1(decoded.Evidence)
	require.NoError(t, err)
	v, err = s.PublishEmailGeneration(t.Context(), peoplestore.EmailPublication{ContentVersionID: n.CurrentVersionID, CanonicalJSON: encoded})
	require.NoError(t, err)
	require.Empty(t, v.Generation.Artifacts)
	require.Equal(t, document.EmailVerification("catalog_only"), v.Evidence.Source.Verification)
	_, err = s.EmailPart(t.Context(), n.CurrentVersionID, v.Generation.ID, "1", "raw_headers")
	require.ErrorIs(t, err, peoplestore.ErrEmailPartUnavailable)
	storetest.CheckRetentionMetadata(t, s)
}
