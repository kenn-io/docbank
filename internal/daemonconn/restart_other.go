//go:build !linux

package daemonconn

import (
	"context"
	"errors"

	kitdaemon "go.kenn.io/kit/daemon"
)

func restartInPlace(context.Context, string, kitdaemon.RuntimeRecord) (kitdaemon.RuntimeRecord, error) {
	return kitdaemon.RuntimeRecord{}, errors.New("in-place daemon restart requires Linux")
}
