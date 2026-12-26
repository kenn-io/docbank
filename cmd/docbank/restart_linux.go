package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

// Exiting the foreground process would also stop its container.
func runForeground(ctx context.Context, inPlace bool) error {
	if !inPlace {
		return serveDaemon(ctx, nil)
	}
	restart, stop := signal.NotifyContext(ctx, syscall.SIGUSR1)
	defer stop()
	if err := serveDaemonWithRestart(restart, nil, true); err != nil {
		return err
	}
	if restart.Err() == nil || ctx.Err() != nil {
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	stop()
	return syscall.Exec(exe, os.Args, os.Environ())
}
