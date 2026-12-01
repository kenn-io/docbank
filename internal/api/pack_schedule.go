package api

import (
	"context"

	"go.kenn.io/docbank/internal/blob"
	"go.kenn.io/docbank/internal/processing"
	"go.kenn.io/docbank/internal/store"
)

// ScheduledPackRunner returns the daemon's scheduled pack pass. A pass starts
// only when the gate admits it at once; otherwise it returns
// processing.ErrPackDeferred without waiting or rejecting route mutations, and
// the report's More says whether loose content is waiting to be packed.
func ScheduledPackRunner(
	g *OperationGate, metadata *store.Store, blobs *blob.Store, maxBytes int64,
) func(context.Context) (processing.PackReport, error) {
	return func(ctx context.Context) (processing.PackReport, error) {
		var report processing.PackReport
		admitted, err := g.TryMaintainContext(ctx, func() error {
			var err error
			report, err = processing.Pack(ctx, metadata, blobs, maxBytes)
			return err
		})
		if err == nil && !admitted {
			// More tells a settling supervisor that loose content is still
			// waiting, so it polls again once the other workers park.
			backlog, err := metadata.LooseBacklog(ctx)
			if err != nil {
				return processing.PackReport{}, err
			}
			return processing.PackReport{More: backlog.EligibleObjects > 0}, processing.ErrPackDeferred
		}
		return report, err
	}
}
