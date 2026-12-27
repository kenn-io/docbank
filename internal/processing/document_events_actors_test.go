package processing

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document"
)

func TestCalendarOrganizerParametersKeepActor(t *testing.T) {
	t.Parallel()
	for _, sourceField := range []string{"ORGANIZER", "ORGANIZER;CN=Alice", "organizer;cn=Alice"} {
		t.Run(sourceField, func(t *testing.T) {
			payload := []byte("BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\n" + sourceField +
				":mailto:alice@example.test\r\nEND:VEVENT\r\nEND:VCALENDAR")
			metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), payload)
			require.NoError(t, err)
			require.Len(t, metadata.Fields, 1)
			require.Equal(t, sourceField, metadata.Fields[0].SourceField)

			record, _, err := DeriveDocumentEvents(documentEventInput("text/calendar", metadata.Fields))
			require.NoError(t, err)
			actors := requireEventKind(t, record.Events, "vault_recorded").Actors
			require.Len(t, actors, 1)
			require.Equal(t, document.EventRole("organizer"), actors[0].Role)
			require.Equal(t, "mailto:alice@example.test", actors[0].Claim)
		})
	}
}

// The Date line ends in a comment, and most To lines are not valid as a whole.
func TestEmailKeepsSentDateAndRecipientsWithClearAddresses(t *testing.T) {
	t.Parallel()
	both := []string{"Ada ada@x.test", "Bea bea@y.test"}
	for _, testCase := range []struct {
		to   string
		want []string
	}{
		{"Ada <ada@x.test>, Bea <bea@y.test>", both},
		{"ada@x.test <ada@x.test>, Bea <bea@y.test>", []string{"ada@x.test ada@x.test", "Bea bea@y.test"}},
		{"Lovelace, Ada <ada@x.test>, Bea <bea@y.test>", both},
		{"Ada <ada@x.test>; Bea <bea@y.test>", both},
		{`"Lee; <no@x.test>" junk; Carl (was <no@x.test>); Dee dee@x.test; bea@y.test`, []string{" bea@y.test"}},
		{`"Lee \"L; <no@x.test>" junk; Dee :) dee@x.test; Bea <bea@y.test>`, []string{"Bea bea@y.test"}},
		// A quote or comment that never closes leaves no entry to trust.
		{`"Lee; <no@x.test>; Co" junk; Ada "The <ada@x.test>; Bea <bea@y.test>`, nil},
		{`Carl (was <no@x.test>; Bea <bea@y.test>`, nil},
	} {
		t.Run(testCase.to, func(t *testing.T) {
			payload := []byte("From: Zoe <zoe@x.test>\r\nTo: " + testCase.to +
				"\r\nDate: Thu, 29 Feb 2024 00:02:05 +0100(CET)\r\n\r\nbody")
			metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), payload)
			require.NoError(t, err)
			record, _, err := DeriveDocumentEvents(documentEventInput("message/rfc822", metadata.Fields))
			require.NoError(t, err)
			var recipients []string
			for _, actor := range requireEventKind(t, record.Events, "sent").Actors {
				if actor.Role == "recipient" {
					recipients = append(recipients, actor.DisplayName+" "+actor.Address)
				}
			}
			require.ElementsMatch(t, testCase.want, recipients)
		})
	}
}

// A list that rewrites From puts its own address there for every author.
func TestEmailSenderBehindMailingList(t *testing.T) {
	t.Parallel()
	const viaTeam = "'Ada Lovelace' via Team <team@lists.test>"
	for _, testCase := range []struct{ name, from, original, key, address, display string }{
		{"original address", viaTeam, "ada@x.test", "email:ada@x.test", "ada@x.test", "Ada Lovelace"},
		{"name only", viaTeam, "", "name_alias:ada lovelace", "", "Ada Lovelace"},
		{"original is the list", viaTeam, "Team@lists.test", "name_alias:ada lovelace", "", "Ada Lovelace"},
		{"in brackets", `"Ada (via Docs)" <docs@x.test>`, "", "name_alias:ada", "", "Ada"},
		{"direct mail", "Ada <ada@x.test>", "relay@x.test", "email:ada@x.test", "ada@x.test", "Ada"},
		{"name with via", "Olivia Via <via@x.test>", "", "email:via@x.test", "via@x.test", "Olivia Via"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			payload := "From: " + testCase.from + "\r\nDate: Tue, 2 Jan 2024 03:04:05 +0000\r\n"
			if testCase.original != "" {
				payload += "X-Original-Sender: " + testCase.original + "\r\n"
			}
			metadata, err := ExtractSourceMetadata(t.Context(), sourceMetadataTestSpool(t), []byte(payload+"\r\nbody"))
			require.NoError(t, err)
			record, _, err := DeriveDocumentEvents(documentEventInput("message/rfc822", metadata.Fields))
			require.NoError(t, err)
			actors := requireEventKind(t, record.Events, "sent").Actors
			require.Len(t, actors, 1)
			require.Equal(t, document.EventRole("sender"), actors[0].Role)
			require.Equal(t, []string{testCase.key, testCase.address, testCase.display},
				[]string{actors[0].ActorKey, actors[0].Address, actors[0].DisplayName})
		})
	}
}

func TestF10ActorsKeepEvidenceWithoutInventingDates(t *testing.T) {
	t.Parallel()
	creator := document.SourceMetadataFieldV1{
		Key: "creators", Namespace: "pdf.info", SourceField: "Author",
		Value: document.SourceMetadataValueV1{
			Kind: document.SourceMetadataStringList, Strings: []string{"Ada Lovelace"},
		},
	}

	undated, _, err := DeriveDocumentEvents(documentEventInput("application/pdf", []document.SourceMetadataFieldV1{creator}))
	require.NoError(t, err)
	require.Len(t, undated.Events, 1)
	recorded := requireEventKind(t, undated.Events, "vault_recorded")
	require.Len(t, recorded.Actors, 1)
	require.Equal(t, document.EventRole("author"), recorded.Actors[0].Role)
	require.Equal(t, document.EventEvidenceKind("source_metadata"), recorded.Actors[0].EvidenceKind)
	require.Equal(t, "meta-generation", recorded.Actors[0].EvidenceID)
	require.NotEqual(t, recorded.EvidenceKind, recorded.Actors[0].EvidenceKind)
	require.Empty(t, eventsWithKind(undated.Events, "authored"))

	datedInput := documentEventInput("application/pdf", []document.SourceMetadataFieldV1{
		creator,
		timestampField("created", "pdf.info", "CreationDate", false,
			"2020-01-02", "D:20200102", "date", "omitted"),
	})
	dated, _, err := DeriveDocumentEvents(datedInput)
	require.NoError(t, err)
	created := requireEventKind(t, dated.Events, "created")
	require.Len(t, created.Actors, 1)
	require.Equal(t, document.EventEvidenceKind("source_metadata"), created.Actors[0].EvidenceKind)
	require.Equal(t, "meta-generation", created.Actors[0].EvidenceID)
	require.Empty(t, requireEventKind(t, dated.Events, "vault_recorded").Actors,
		"a dated source claim must not be duplicated on the recorded fallback")
}

func eventsWithKind(events []document.DocumentEventV1, kind document.DateKind) []document.DocumentEventV1 {
	matched := make([]document.DocumentEventV1, 0)
	for _, event := range events {
		if event.DateKind == kind {
			matched = append(matched, event)
		}
	}
	return matched
}
