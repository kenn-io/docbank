package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/docbank/internal/store"
)

// MsgvaultSenderRequest describes one mirrored sender. It is not a generic
// identity, operator assertion, or contact-writing API.
type MsgvaultSenderRequest struct {
	NodeID     int64           `json:"node_id" minimum:"1"`
	VersionID  string          `json:"content_version_id" format:"uuid"`
	BlobHash   string          `json:"blob_hash" pattern:"^[a-f0-9]{64}$"`
	ArchiveID  string          `json:"archive_id" pattern:"^[a-f0-9]{64}$"`
	MessageRef string          `json:"message_ref" pattern:"^[a-f0-9]{64}$"`
	Sender     *MsgvaultSender `json:"sender,omitempty"`
}

type MsgvaultSender struct {
	Kind     string `json:"kind" enum:"vcard_uid,email,phone,handle,withdrawn"`
	Value    string `json:"value" maxLength:"320"`
	SentAt   string `json:"sent_at,omitempty" maxLength:"35"`
	Revision int64  `json:"revision" minimum:"0"`
}

type MsgvaultSenderReceipt struct {
	Protocol   string `json:"protocol"`
	VersionID  string `json:"content_version_id" format:"uuid"`
	MessageRef string `json:"message_ref"`
	Revision   int64  `json:"revision"`
}

func registerMsgvaultSenderRoute(api huma.API, d Deps, g *gate) {
	type output struct{ Body MsgvaultSenderReceipt }
	huma.Register(api, huma.Operation{
		OperationID: "syncMsgvaultSender", Method: http.MethodPost, Path: "/api/v1/people/msgvault-sender",
		Summary: "Read or replace one source sender on a mirrored upload", MaxBodyBytes: 4 << 10,
	}, func(ctx context.Context, in *struct{ Body MsgvaultSenderRequest }) (*output, error) {
		if ctx.Value(authenticationContextKey{}) != "master" {
			return nil, NewError(http.StatusForbidden, "forbidden", "source sender sync requires a vault API key")
		}
		body := in.Body
		o := store.MsgvaultOccurrence{NodeID: body.NodeID, VersionID: body.VersionID, BlobHash: body.BlobHash, ArchiveID: body.ArchiveID, MessageRef: body.MessageRef}
		var revision int64
		var err error
		if body.Sender == nil {
			revision, err = d.Store.MsgvaultSenderRevision(ctx, o, nil)
			if err != nil {
				return nil, FromStoreError(err)
			}
		} else {
			sender := store.MsgvaultSender(*body.Sender)
			err = g.mutate(ctx, func() error {
				var writeErr error
				revision, writeErr = d.Store.MsgvaultSenderRevision(ctx, o, &sender)
				if writeErr != nil {
					return FromStoreError(writeErr)
				}
				return nil
			})
			if err != nil {
				return nil, err
			}
		}
		return &output{Body: MsgvaultSenderReceipt{Protocol: "msgvault-sender/v1", VersionID: o.VersionID, MessageRef: o.MessageRef, Revision: revision}}, nil
	})
}
