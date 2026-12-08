package daemonconn

import (
	"context"
	"time"

	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/misslog"
)

// RecordMiss sends a best-effort receipt within its own one-second deadline.
// Callers send it once the empty result is complete, so the caller's deadline
// or cancellation must neither cut the receipt short nor be spent waiting on it.
func (c *Connection) RecordMiss(ctx context.Context, receipt misslog.Request) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	_, _ = c.API().RecordMiss(ctx, &apiclient.RecordMissRequestOptions{Body: &receipt})
}
