package api

import (
	"context"
	"errors"
	"log/slog"

	"go.kenn.io/kit/packstore"

	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
)

// ScheduledPackRunner returns the daemon's scheduled pack pass. A pass starts
// only when both the operation gate and Kit's storage maintenance lease admit
// it at once; otherwise it returns processing.ErrPackDeferred without waiting
// or rejecting route mutations, and the report's More says whether loose
// content is waiting to be packed.
func ScheduledPackRunner(
	g *OperationGate, metadata *store.Store, blobs *blob.Store, maxBytes int64, logger *slog.Logger,
) func(context.Context) (processing.PackReport, error) {
	if logger == nil {
		logger = slog.Default()
	}
	return func(ctx context.Context) (processing.PackReport, error) {
		var report processing.PackReport
		admitted, err := g.TryMaintainContext(ctx, func() error {
			var err error
			report, err = processing.TryPack(ctx, metadata, blobs, maxBytes)
			return err
		})
		if (err == nil && !admitted) || errors.Is(err, packstore.ErrMaintenanceBusy) {
			// More tells a settling supervisor that loose content is still
			// waiting, so it polls again once the other workers park. A failed
			// check logs and keeps deferring so a read error never stops the
			// scheduled pack worker.
			backlog, backlogErr := metadata.LooseBacklog(ctx)
			if backlogErr != nil {
				if ctx.Err() != nil {
					return processing.PackReport{}, backlogErr
				}
				logger.Warn("automatic packing deferral backlog check failed; continuing to defer",
					"error", backlogErr,
				)
				return processing.PackReport{More: true}, processing.ErrPackDeferred
			}
			return processing.PackReport{More: backlog.EligibleObjects > 0}, processing.ErrPackDeferred
		}
		return report, err
	}
}
