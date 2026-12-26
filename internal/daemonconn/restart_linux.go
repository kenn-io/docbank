package daemonconn

import (
	"context"
	"fmt"
	"syscall"
	"time"

	kitdaemon "go.kenn.io/kit/daemon"
)

func restartInPlace(ctx context.Context, root string, old kitdaemon.RuntimeRecord) (kitdaemon.RuntimeRecord, error) {
	if err := verifyRecordProcess(old); err != nil {
		return kitdaemon.RuntimeRecord{}, err
	}
	if err := syscall.Kill(old.PID, syscall.SIGUSR1); err != nil {
		return kitdaemon.RuntimeRecord{}, fmt.Errorf("request daemon restart: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, GracefulExitTimeout+time.Minute)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return kitdaemon.RuntimeRecord{}, fmt.Errorf("wait for daemon restart: %w", ctx.Err())
		case <-ticker.C:
			rec, _, ok, err := Find(ctx, root)
			if err == nil && ok && rec.PID == old.PID && rec.Metadata[metaShutdownToken] != old.Metadata[metaShutdownToken] {
				return rec, nil
			}
		}
	}
}
