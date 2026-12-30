package productionstore_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/internal/productionstore"
	"go.kenn.io/docbank/internal/storetest"
)

func TestMailboxJobQuota(t *testing.T) {
	t.Parallel()
	s := storetest.New(t)
	ctx := t.Context()
	c := sealedMailboxContainer(t, s)
	start := func(id string) error {
		_, err := s.BeginMailboxJob(ctx, c.Owner, productionstore.MailboxJobRequest{ID: id, ContainerID: c.ID, ContainerSHA256: c.SHA256, Settings: productionstore.MailboxSettings{DestinationID: s.RootID()}})
		return err
	}
	require.NoError(t, start("first"))
	_, err := s.ClaimMailboxJob(ctx)
	require.NoError(t, err)
	require.NoError(t, start("second"))
	err = start("third")
	require.ErrorIs(t, err, productionstore.ErrMailboxLimit)
	require.EqualError(t, err, "2 mailbox imports are already queued or running; try again when one finishes")
}
