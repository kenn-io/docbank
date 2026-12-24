package main

import (
	"bytes"
	"io"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/store"
)

func TestHumanAuditHistoryShowsPhotoDecisions(t *testing.T) {
	const fileID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const nodeID = int64(42)
	before := store.PhotoAuthoredSnapshot{FileID: fileID, NodeID: nodeID, Revision: 1}
	after := before
	after.Revision = 2
	after.Values = store.PhotoAuthored{Confirmed: store.PhotoConfirmedAll, Rating: 5, Flag: "pick", Label: "red", Caption: "River\n\x1b[31m", Creator: "Example photographer", Copyright: "Example rights", Rotation: 90}
	events := []api.AuditEvent{{NodeID: nodeID, Kind: "photo_authored", Attachment: &api.AuditAttachmentChange{
		Kind: "photo_authored", Identity: api.AuditAttachmentIdentity{FileID: fileID, NodeID: nodeID},
		Before: &api.AuditAttachmentState{Photo: &before}, After: &api.AuditAttachmentState{Photo: &after},
	}}}
	for _, scope := range []bool{false, true} {
		t.Run(strconv.FormatBool(scope), func(t *testing.T) {
			var output bytes.Buffer
			if scope {
				require.NoError(t, writeAuditScopeHistory(&output, api.AuditScopeEventPage{Items: events, Total: 1}))
				assert.Contains(t, output.String(), "rating 5")
				return
			}
			require.NoError(t, writeAuditHistory(&output, api.AuditEventPage{Node: api.Node{ID: nodeID}, Items: events, Total: 1}))
			for _, want := range []string{fileID, "on id:" + strconv.FormatInt(nodeID, 10), "revision 1", "revision 2", "rating 0", "rating 5", `flag "pick"`, `label "red"`, `caption "River\n\x1b[31m"`, `creator "Example photographer"`, `copyright "Example rights"`, "rotation 90"} {
				assert.Contains(t, output.String(), want)
			}
			assert.NotContains(t, output.String(), "\x1b")
			assert.Contains(t, output.String(), "confirmed fields [rating, flag, label, caption, creator, copyright, rotation]")
			original := after.Values
			before.Values = store.PhotoAuthored{}
			after.Values = store.PhotoAuthored{Confirmed: store.PhotoConfirmedCaption}
			output.Reset()
			require.NoError(t, writeAuditHistory(&output, api.AuditEventPage{Node: api.Node{ID: nodeID}, Items: events, Total: 1}))
			states := strings.Split(output.String(), " -> ")
			require.Len(t, states, 3)
			assert.Contains(t, states[1], `caption ""`)
			assert.Contains(t, states[1], "confirmed fields [none]")
			assert.Contains(t, states[2], `caption ""`)
			assert.Contains(t, states[2], "confirmed fields [caption]")
			before.Values, after.Values = store.PhotoAuthored{}, original
		})
	}
}

func TestHumanAuditOutputQuotesPaths(t *testing.T) {
	const unsafePath = "/Taxes/\n\x1b[31mFORGED"
	const scopeID = "11111111-1111-4111-8111-111111111111"
	want := strconv.QuoteToASCII(unsafePath)
	tests := []struct {
		name  string
		write func(io.Writer) error
	}{
		{
			name: "preview",
			write: func(w io.Writer) error {
				return writeAuditPreview(w, api.AuditEnrollmentPreview{
					TargetPath: unsafePath, TargetNodeID: 42,
				})
			},
		},
		{
			name: "enabled",
			write: func(w io.Writer) error {
				return writeAuditEnabled(w, api.AuditStatus{EnabledScopeID: scopeID, Scopes: []api.AuditScopeStatus{{
					ID: scopeID, TargetPath: unsafePath, TargetNodeID: 42,
				}}})
			},
		},
		{
			name: "status",
			write: func(w io.Writer) error {
				return writeAuditStatus(w, api.AuditStatus{
					Enabled: true,
					Scopes: []api.AuditScopeStatus{{
						TargetPath: unsafePath, TargetNodeID: 42,
					}},
					Membership: &api.AuditMembershipStatus{
						NodeID: 42, Path: unsafePath,
					},
				})
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			require.NoError(t, test.write(&output))
			assert.Contains(t, output.String(), want)
			assert.Contains(t, output.String(), "id:42")
			assert.NotContains(t, output.String(), unsafePath)
		})
	}
}

func TestHumanAuditHistoryUsesCopyableNodeSelectors(t *testing.T) {
	var output bytes.Buffer
	require.NoError(t, writeAuditHistory(&output, api.AuditEventPage{
		Node: api.Node{ID: 42, TrashedAt: "2026-07-20T00:00:00Z"},
		Items: []api.AuditEvent{{
			Kind: "tag_assign",
			Attachment: &api.AuditAttachmentChange{
				Kind: "tag_assignment",
				Identity: api.AuditAttachmentIdentity{
					TagID: "33333333-3333-4333-8333-333333333333", NodeID: 42,
				},
			},
		}},
		Total: 1,
	}))
	assert.Contains(t, output.String(), "audit history for id:42 in trash (id:42)")
	assert.Contains(t, output.String(), "on id:42")
	assert.NotContains(t, output.String(), "node 42")
}

func TestHumanAuditScopeHistoryQuotesTargetAndNamesEventNodes(t *testing.T) {
	var output bytes.Buffer
	require.NoError(t, writeAuditScopeHistory(&output, api.AuditScopeEventPage{
		Scope: api.AuditScopeStatus{
			ID:           "33333333-3333-4333-8333-333333333333",
			TargetNodeID: 7, TargetPath: "/Taxes/\n\x1b[31mFORGED",
		},
		Items: []api.AuditEvent{{NodeID: 42, Kind: "content_replace"}},
		Total: 1,
	}))
	assert.Contains(t, output.String(), strconv.QuoteToASCII("/Taxes/\n\x1b[31mFORGED"))
	assert.Contains(t, output.String(), "id:42")
	assert.NotContains(t, output.String(), "/Taxes/\n\x1b[31mFORGED")
}

func TestAuditPreviewWarnsPhotosStopsTakingPictures(t *testing.T) {
	for _, initial := range []bool{true, false} {
		var output bytes.Buffer
		require.NoError(t, writeAuditPreview(&output, api.AuditEnrollmentPreview{InitialAuthority: initial}))
		assert.Contains(t, output.String(),
			"Photos also stops taking new pictures anywhere in the vault, including inside audited folders.")
	}
}

func TestAuditRetentionDisclosureNamesEveryMetadataClass(t *testing.T) {
	var output bytes.Buffer
	require.NoError(t, writeAuditPreview(&output, api.AuditEnrollmentPreview{}))
	help := auditEnableCmd.Flags().Lookup("acknowledge-permanent-retention").Usage
	for _, text := range []string{output.String(), help} {
		for _, class := range []string{"names", "topology", "tags", "assignments", "ingests", "provenance", "photo decisions", "captions", "creators", "copyrights"} {
			assert.Contains(t, text, class)
		}
	}
}
