package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"

	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/docbank/internal/daemonconn"
)

var daemonCmd = &cobra.Command{
	Long: `Data commands start the daemon automatically and replace an older daemon.
Use daemon restart to keep an automatic daemon running until
daemon stop.`,
	GroupID: groupOperations,
	Use:     "daemon",
	Short:   "Manage the docbank daemon",
}

// printEnsured reports what daemonconn.EnsureDaemon found or did.
func printEnsured(cmd *cobra.Command, res daemonconn.EnsureResult) {
	if res.Replaced != nil {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "replaced daemon %s (pid %d) with %s: pid %d at %s\n",
			res.Replaced.Version, res.Replaced.PID, res.Record.Version, res.Record.PID, res.Record.Address)
		return
	}
	if res.Started {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "started: pid %d at %s (%s)\n",
			res.Record.PID, res.Record.Address, res.Record.Version)
		return
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "already running: pid %d at %s (%s)\n",
		res.Record.PID, res.Record.Address, res.Record.Version)
	if lifetime := daemonLifetime(res.Record); lifetime != "" && !daemonconn.Explicit(res.Record) {
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), lifetime)
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Run docbank daemon restart to keep it running.")
	}
}

var daemonStartCmd = &cobra.Command{
	Example: `  docbank daemon start`,
	Use:     "start",
	Short:   "Start the daemon in the background",
	Long: `Start a daemon for this vault in the background, replacing an older daemon
or one with an incompatible protocol. Leave a newer release daemon running.
Reuse a compatible daemon with its existing idle policy. A new daemon stays
running until docbank daemon stop; use daemon restart to keep an automatic
daemon running.`,
	Args: cobra.NoArgs,
	RunE: oneShot(func(ctx context.Context, c vaultCall) error {
		res, err := daemonconn.EnsureDaemon(ctx, c.layout.Root, true)
		if err != nil {
			return err
		}
		printEnsured(c.cmd, res)
		return nil
	}),
}

var daemonStatusJSON bool

var daemonStatusCmd = &cobra.Command{
	Example: `  docbank daemon status --json`,
	Use:     "status",
	Short:   "Report the daemon's status (never starts one)",
	Args:    cobra.NoArgs,
	RunE: oneShot(func(ctx context.Context, c vaultCall) error {
		rec, info, ok, err := daemonconn.Find(ctx, c.layout.Root)
		out := map[string]any{"running": ok}
		switch {
		case err != nil:
			return err
		case !daemonStatusJSON && !ok:
			_, _ = fmt.Fprintln(c.cmd.OutOrStdout(), "daemon not running")
			return errors.New("daemon not running")
		case !daemonStatusJSON:
			_, _ = fmt.Fprintf(c.cmd.OutOrStdout(), "running: pid %d at %s (%s), up %s\n", rec.PID, rec.Address, info.Version, time.Since(rec.StartedAt).Round(time.Second))
			if lifetime := daemonLifetime(rec); lifetime != "" {
				_, _ = fmt.Fprintln(c.cmd.OutOrStdout(), lifetime)
			}
			return nil
		case ok:
			out["pid"], out["address"] = rec.PID, rec.Address
			out["version"], out["started_at"] = info.Version, rec.StartedAt.Format(time.RFC3339)
			if _, found := rec.Metadata[daemonconn.MetaExplicitStart]; found {
				out["explicit_start"] = daemonconn.Explicit(rec)
			}
			if timeout, found := rec.Metadata[daemonconn.MetaIdleTimeout]; found {
				out["idle_timeout"] = timeout
			}
		}
		return json.MarshalEncode(jsontext.NewEncoder(c.cmd.OutOrStdout(), jsontext.WithIndent("  ")), out)
	}),
}

// daemonLifetime is empty for a foreground daemon, which has no idle exit.
func daemonLifetime(rec kitdaemon.RuntimeRecord) string {
	timeout, err := time.ParseDuration(rec.Metadata[daemonconn.MetaIdleTimeout])
	switch {
	case daemonconn.Explicit(rec):
		return "Stays running until docbank daemon stop"
	case err == nil && timeout == 0:
		return "Idle exit is off (started automatically)"
	case err == nil && timeout%time.Minute == 0:
		return fmt.Sprintf("Exits after %dm idle (started automatically)", timeout/time.Minute)
	case err == nil:
		return fmt.Sprintf("Exits after %s idle (started automatically)", timeout)
	case rec.Metadata[daemonconn.MetaExplicitStart] == "":
		return "Lifetime unavailable (daemon predates lifetime reporting)"
	}
	return ""
}

var daemonStopCmd = &cobra.Command{
	Example: `  docbank daemon stop`,
	Use:     "stop",
	Short:   "Stop the running daemon (never starts one)",
	Args:    cobra.NoArgs,
	RunE: oneShot(func(ctx context.Context, c vaultCall) error {
		stopped, err := daemonconn.Stop(ctx, c.layout.Root)
		if err != nil {
			return err
		}
		if stopped == nil {
			_, _ = fmt.Fprintln(c.cmd.OutOrStdout(), "no daemon running")
			return nil
		}
		_, _ = fmt.Fprintln(c.cmd.OutOrStdout(), "stopped")
		return nil
	}),
}

var daemonRestartOpenWeb bool

var daemonRestartCmd = &cobra.Command{
	Example: `  docbank daemon restart`,
	Use:     "restart",
	Short:   "Restart the daemon",
	Long: `Stop the daemon if one is running, then start it again. Succeeds when no
daemon was running.`,
	Args: cobra.NoArgs,
	RunE: oneShot(func(ctx context.Context, c vaultCall) error {
		rec, wasRunning, err := daemonconn.Restart(ctx, c.layout.Root, !daemonRestartOpenWeb)
		if err != nil {
			return err
		}
		if daemonRestartOpenWeb {
			// The web connection is dialed only after the restart, so it
			// reaches the daemon that replaced the one just stopped.
			return oneShot(func(ctx context.Context, web webConnection) error {
				return runWeb(ctx, c.cmd.OutOrStdout(), c.layout.Root, web.Connection, webOptions{}, openWebBrowser)
			})(c.cmd, c.args)
		}
		if wasRunning {
			_, _ = fmt.Fprintf(c.cmd.OutOrStdout(), "restarted: pid %d at %s (%s)\n",
				rec.PID, rec.Address, rec.Version)
		} else {
			_, _ = fmt.Fprintf(c.cmd.OutOrStdout(), "started (was not running): pid %d at %s (%s)\n",
				rec.PID, rec.Address, rec.Version)
		}
		return nil
	}),
}

func init() {
	daemonRestartCmd.Flags().BoolVar(&daemonRestartOpenWeb, "open-web", false, "open the web application after restarting")
	_ = daemonRestartCmd.Flags().MarkHidden("open-web")
	daemonStatusCmd.Flags().BoolVar(&daemonStatusJSON, "json", false, "print JSON to stdout")
	daemonCmd.AddCommand(daemonRunCmd, daemonStartCmd, daemonStatusCmd, daemonStopCmd, daemonRestartCmd)
	rootCmd.AddCommand(daemonCmd)
}
