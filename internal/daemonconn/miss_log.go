package daemonconn

import (
	"context"
	"time"

	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/misslog"
)

// RecordMiss sends a best-effort receipt within its own one-second deadline.
// Callers send it once the empty result is complete, possibly after their own
// request has ended, so the caller's deadline or cancellation must not cut it short.
func (c *Connection) RecordMiss(ctx context.Context, receipt misslog.Request) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	receipts := c
	if c.pinned != nil {
		// A proven connection has one socket and never redials. A stalled
		// receipt on it would hold up the caller's next request, and its
		// deadline would close the socket for good, so it takes its own.
		separate, err := c.TransferConnection(ctx)
		if err != nil {
			return
		}
		defer func() { _ = separate.Close() }()
		receipts = separate
	}
	_, _ = receipts.API().RecordMiss(ctx, &apiclient.RecordMissRequestOptions{Body: &receipt})
}
