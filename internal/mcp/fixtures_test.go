package mcp

import (
	"context"
	"sync/atomic"

	"go.kenn.io/docbank/internal/daemonconn"
)

// leaseTo hands out a new client for url on each acquisition.
func leaseTo(url, apiKey string) *daemonLease {
	return newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
		return daemonconn.New(url, apiKey), nil
	}, keepConnection)
}

// unreachableLease fails every acquisition and counts the attempts.
func unreachableLease(acquisitions *atomic.Int32) *daemonLease {
	return newDaemonLeaseWith(func(context.Context) (*daemonconn.Connection, error) {
		acquisitions.Add(1)
		return nil, errDaemonUnavailable
	}, keepConnection)
}

func keepConnection(*daemonconn.Connection) error { return nil }
