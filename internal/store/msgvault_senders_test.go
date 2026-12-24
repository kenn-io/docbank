package store

import (
	"bytes"
	"database/sql"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func checkMsgvaultSender(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	run, err := s.BeginIngest(ctx, "upload", "synthetic")
	require.NoError(t, err)
	node, _, err := s.IngestFile(ctx, run, s.RootID(), "receipt.pdf", fakeHash("a1"), 11, "application/pdf", "receipt.pdf", "")
	require.NoError(t, err)
	o := MsgvaultOccurrence{NodeID: node.ID, VersionID: node.CurrentVersionID, ArchiveID: fakeHash("b2"), MessageRef: fakeHash("c3")}
	sender := MsgvaultSender{Kind: "email", Value: "sender@example.test", SentAt: "2026-01-01T00:00:00Z"}
	rev, err := s.MsgvaultSenderRevision(ctx, o, nil)
	require.NoError(t, err)
	require.Zero(t, rev)
	for range 2 {
		rev, err = s.MsgvaultSenderRevision(ctx, o, &sender)
		require.NoError(t, err)
		require.EqualValues(t, 1, rev)
	}
	for _, bad := range []MsgvaultSender{
		{Kind: "email", Value: "invalid"}, {Kind: "vcard_uid", Value: " "}, {Kind: "name_alias", Value: "Sender"},
		{Kind: "email", Value: "new@example.test", SentAt: "yesterday"}, {Kind: "withdrawn", Value: "sender@example.test"},
	} {
		_, err = s.MsgvaultSenderRevision(ctx, o, &bad)
		require.ErrorIs(t, err, ErrInvalidPerson)
	}
	stale := o
	stale.VersionID = "00000000-0000-4000-8000-000000000001"
	_, err = s.MsgvaultSenderRevision(ctx, stale, &sender)
	require.ErrorIs(t, err, ErrStaleRevision)
	ordinary, err := s.CreateFile(ctx, s.RootID(), "other.pdf", node.BlobHash, node.Size, node.MimeType)
	require.NoError(t, err)
	other := o
	other.NodeID, other.VersionID = ordinary.ID, ordinary.CurrentVersionID
	_, err = s.MsgvaultSenderRevision(ctx, other, &sender)
	require.NoError(t, err)
	sender.Kind, sender.Value = "vcard_uid", "curated-sender"
	_, err = s.MsgvaultSenderRevision(ctx, o, &sender)
	require.ErrorIs(t, err, ErrStaleRevision)
	sender.Revision = 1
	rev, err = s.MsgvaultSenderRevision(ctx, o, &sender)
	require.NoError(t, err)
	require.EqualValues(t, 2, rev)
	sender.Kind, sender.Value, sender.Revision = "withdrawn", "", 2
	rev, err = s.MsgvaultSenderRevision(ctx, o, &sender)
	require.NoError(t, err)
	require.EqualValues(t, 3, rev)
	sender.Kind, sender.Value, sender.Revision = "handle", "chat/example", 1
	_, err = s.MsgvaultSenderRevision(ctx, o, &sender)
	require.ErrorIs(t, err, ErrStaleRevision)
	after, err := s.NodeByID(ctx, node.ID)
	require.NoError(t, err)
	require.Equal(t, node, after)
}

func checkMsgvaultSenderSuppression(t *testing.T, s *Store) {
	t.Helper()
	ctx := t.Context()
	archive := fakeHash("b2")
	link := func(uid string) Person {
		person, err := s.CreatePerson(ctx, "Sender "+uid, "operator")
		require.NoError(t, err)
		_, err = s.LinkExternalIdentity(ctx, PersonExternalIdentity{PersonID: person.PersonID, System: "msgvault", ArchiveID: archive, UID: uid, UIDKind: "vcard_uid", UIDState: "current"}, person.Revision)
		require.NoError(t, err)
		person, _, err = s.PersonByID(ctx, person.PersonID)
		require.NoError(t, err)
		return person
	}
	unlinked := link("unlinked-new")
	require.NoError(t, s.RecordExternalUIDAliases(ctx, "msgvault", archive, "unlinked-new", []string{"unlinked-old"}))
	require.NoError(t, s.UnlinkExternalIdentity(ctx, "msgvault", archive, "unlinked-new", unlinked.Revision))
	retired := link("retired-person")
	_, err := s.RetirePerson(ctx, retired.PersonID, retired.Revision)
	require.NoError(t, err)
	current := link("linked-new")
	require.NoError(t, s.RecordExternalUIDAliases(ctx, "msgvault", archive, "linked-new", []string{"linked-old"}))

	for uid, want := range map[string][]string{
		"unlinked-old": {personStateRetired}, "unlinked-new": {personStateRetired}, "retired-person": {personStateRetired},
		"linked-old": {current.State}, "never-seen": {},
	} {
		claim := metadataMsgvaultSender{ArchiveID: archive, Kind: "vcard_uid", Value: uid}
		actor, err := claim.actor()
		require.NoError(t, err)
		claims := msgvaultClaims{uids: map[string]metadataMsgvaultSender{actor.ActorKey: claim}}
		states := []string{}
		require.NoError(t, s.withReadTx(ctx, func(tx *sql.Tx) error {
			people, err := claims.bindings(ctx, tx, actor.ActorKey)
			for _, person := range people {
				states = append(states, person.State)
			}
			return err
		}))
		require.Equal(t, want, states, uid)
	}
}

func TestMsgvaultSenderMetadata(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := newTestStore(t)
	run, err := s.BeginIngest(ctx, "upload", "synthetic")
	require.NoError(t, err)
	node, _, err := s.IngestFile(ctx, run, s.RootID(), "receipt.txt", fakeHash("f1"), 15, "text/plain", "receipt.txt", "")
	require.NoError(t, err)
	o := MsgvaultOccurrence{NodeID: node.ID, VersionID: node.CurrentVersionID, ArchiveID: fakeHash("e2"), MessageRef: fakeHash("e3")}
	_, err = s.MsgvaultSenderRevision(ctx, o, &MsgvaultSender{Kind: "email", Value: "Example@EXAMPLE.test"})
	require.NoError(t, err)
	rev, err := s.MsgvaultSenderRevision(ctx, o, &MsgvaultSender{Kind: "email", Value: "example@example.test"})
	require.NoError(t, err)
	require.Equal(t, int64(1), rev)
	var stored string
	require.NoError(t, s.db.QueryRowContext(ctx, "SELECT sender_value FROM msgvault_senders").Scan(&stored))
	require.Equal(t, "example@example.test", stored)
	var buf bytes.Buffer
	require.NoError(t, s.ExportMetadata(ctx, &buf))
	require.Contains(t, buf.String(), `"type":"msgvault_sender"`)
	other := newTestStore(t)
	require.NoError(t, other.ImportMetadata(ctx, strings.NewReader(strings.Replace(buf.String(), "example@example.test", "Example@EXAMPLE.test", 1))))
	var repeated bytes.Buffer
	require.NoError(t, other.ExportMetadata(ctx, &repeated))
	require.Equal(t, buf.String(), repeated.String())
	require.Error(t, newTestStore(t).ImportMetadata(ctx, strings.NewReader(strings.Replace(buf.String(), `"sender_kind":"email"`, `"sender_kind":"name_alias"`, 1))))
}

func TestMsgvaultSenderAuditRejected(t *testing.T) {
	t.Parallel()
	s, _, node := newAuditedTagStore(t)
	o := MsgvaultOccurrence{NodeID: node.ID, VersionID: node.CurrentVersionID, ArchiveID: fakeHash("e2"), MessageRef: fakeHash("e3")}
	_, err := s.MsgvaultSenderRevision(t.Context(), o, nil)
	require.ErrorIs(t, err, ErrAuditMutationUnsupported)
	_, err = s.MsgvaultSenderRevision(t.Context(), o, &MsgvaultSender{Kind: "email", Value: "sender@example.test"})
	require.ErrorIs(t, err, ErrAuditMutationUnsupported)
}
