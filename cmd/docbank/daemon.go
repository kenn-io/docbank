package main

import (
	"context"
	"os"

	"github.com/spf13/cobra"

	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/daemonserver"
)

var daemonRunCmd = &cobra.Command{
	Example: `  docbank daemon run # foreground, logs to stderr; DOCBANK_LOG_LEVEL=debug`,
	Use:     "run",
	Short:   "Run the daemon in the foreground",
	Long: "Run the daemon in the foreground. Usually invoked by `docbank daemon start`\n" +
		"in the background; useful directly for debugging.",
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		err := runServe(cmd.Context())
		if err != nil && os.Getenv(daemonconn.EnvBackgroundDaemon) == "1" {
			daemonconn.LogRunFailure(err)
			_ = daemonconn.WriteDaemonStartProblem(cmd.ErrOrStderr(), err)
		}
		return err
	},
}

func runServe(ctx context.Context) error {
	return daemonserver.RunForeground(ctx, nil, os.Getenv(daemonconn.EnvBackgroundDaemon) != "1" && containerProcess(os.Getpid(), os.Getppid()))
}

func containerProcess(pid, parent int) bool {
	return pid == 1 || parent == 1
}
