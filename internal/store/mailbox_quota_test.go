package store

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMailboxJobQuota(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := t.Context()
	f := newEmailFixture(t, s, "source.eml")
	source, err := emailVersion(ctx, s.db, f.publication.ContentVersionID)
	require.NoError(t, err)
	for _, owner := range []string{"alice", "bob", "carol", "dan", "eve"} {
		c := MailboxContainerRequest{ID: owner, Owner: owner, SHA256: source.BlobHash, Size: source.Size, Format: "mbox"}
		_, err = s.BeginMailboxContainer(ctx, c)
		require.NoError(t, err)
		require.NoError(t, s.PutMailboxChunk(ctx, owner, c.ID, MailboxChunk{SHA256: c.SHA256, Size: c.Size}))
		_, err = s.SealMailboxContainer(ctx, owner, c.ID, c.SHA256, c.Size)
		require.NoError(t, err)
		start := func(id string) error {
			_, err := s.BeginMailboxJob(ctx, owner, MailboxJobRequest{ID: owner + id, ContainerID: c.ID, ContainerSHA256: c.SHA256, Settings: MailboxSettings{DestinationID: s.RootID()}})
			return err
		}
		if owner == "eve" {
			err = start("1")
			require.ErrorIs(t, err, ErrMailboxLimit)
			require.ErrorContains(t, err, "8 mailbox imports")
			require.ErrorContains(t, err, "when one finishes")
			return
		}
		require.NoError(t, start("1"))
		require.NoError(t, start("2"))
		if owner == "alice" {
			_, err = s.ClaimMailboxJob(ctx)
			require.NoError(t, err)
			err = start("3")
			require.ErrorIs(t, err, ErrMailboxLimit)
			require.ErrorContains(t, err, "2 mailbox imports")
			require.ErrorContains(t, err, "when one finishes")
		}
	}
}
