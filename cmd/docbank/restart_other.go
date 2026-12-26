//go:build !linux

package main

import "context"

func runForeground(ctx context.Context, _ bool) error {
	return serveDaemon(ctx, nil)
}
