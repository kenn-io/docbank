//go:build !linux

package daemonserver

import "context"

func RunForeground(ctx context.Context, _ bool) error {
	return Serve(ctx, nil)
}
