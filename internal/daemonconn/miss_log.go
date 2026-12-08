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
	_, _ = c.API().RecordMiss(ctx, &apiclient.RecordMissRequestOptions{Body: &receipt})
}
