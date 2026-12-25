package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"github.com/spf13/cobra"

	kitdaemon "go.kenn.io/kit/daemon"

	"go.kenn.io/docbank/internal/api"
	"go.kenn.io/docbank/internal/apiclient"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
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
	_, lifetime := readDaemonStatus(cmd.Context(), res.Record, false)
	if lifetime.line != "" && !lifetime.explicit {
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), lifetime.line)
	}
	if lifetime.exits {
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
	RunE: func(cmd *cobra.Command, _ []string) error {
		layout, err := home.Resolve()
		if err != nil {
			return err
		}
		res, err := daemonconn.EnsureDaemon(cmd.Context(), layout.Root, true)
		if err != nil {
			return err
		}
		printEnsured(cmd, res)
		return nil
	},
}

var daemonStatusJSON bool
var daemonStatusReady bool

var daemonStatusCmd = &cobra.Command{
	Example: `  docbank daemon status --json`,
	Use:     "status",
	Short:   "Report the daemon's status (never starts one)",
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if daemonStatusReady {
			return reportDaemonReady(cmd)
		}
		layout, err := home.Resolve()
		if err != nil {
			return err
		}
		rec, info, ok, err := daemonconn.Find(cmd.Context(), layout.Root)
		out := map[string]any{"running": ok}
		meaning := meaningStatus{State: "unreadable"}
		var lifetime daemonLifetime
		if ok {
			meaning, lifetime = readDaemonStatus(cmd.Context(), rec, true)
		}
		if daemonStatusJSON {
			var unreachable *kitdaemon.UnreachableError
			live := rec.PID != 0 || (errors.As(err, &unreachable) && unreachable.Record.PID != 0)
			if !ok && live {
				out["running"] = true
				err = nil
			}
			if ok || live {
				out["search_by_meaning"] = meaning
			}
			if !ok && !live {
				if path := newestDaemonLog(layout); path != "" {
					out["log"] = path
				}
			}
		}
		switch {
		case err != nil:
			return err
		case !daemonStatusJSON && !ok:
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "daemon not running")
			if path := newestDaemonLog(layout); path != "" {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), "log: "+path)
			}
			return errors.New("daemon not running")
		case !daemonStatusJSON:
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "running: pid %d at %s (%s), up %s\n", rec.PID, rec.Address, info.Version, time.Since(rec.StartedAt).Round(time.Second))
			switch meaning.PhotoSetup {
			case "models_starting":
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Setting up photo search")
			case "models_downloading":
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Downloading photo models")
			case "provider_unavailable":
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Photo search setup failed")
			}
			if lifetime.line != "" {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), lifetime.line)
			}
			return nil
		case ok:
			out["pid"], out["address"] = rec.PID, rec.Address
			out["version"], out["started_at"] = info.Version, rec.StartedAt.Format(time.RFC3339)
			if _, found := rec.Metadata[daemonconn.MetaExplicitStart]; found {
				out["explicit_start"] = lifetime.explicit
			}
			if lifetime.timeout != "" {
				out["idle_timeout"] = lifetime.timeout
			}
		}
		return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout(), jsontext.WithIndent("  ")), out)
	},
}

// newestDaemonLog returns the service's latest daily log, or "" without one.
func newestDaemonLog(layout home.Layout) string {
	// ReadDir sorts by name, so the last dated log is the newest.
	entries, err := os.ReadDir(layout.LogsDir())
	if err != nil {
		return ""
	}
	for _, entry := range slices.Backward(entries) {
		// The pattern is constant and valid, so Match cannot fail.
		if ok, _ := filepath.Match(daemonLogPrefix+"-????-??-??.log", entry.Name()); ok {
			return filepath.Join(layout.LogsDir(), entry.Name())
		}
	}
	return ""
}

func reportDaemonReady(cmd *cobra.Command) error {
	ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Second)
	defer cancel()
	notReady := func() error {
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "not ready")
		return errors.New("not ready")
	}
	connection, found, err := daemonconn.Running(ctx)
	if err != nil {
		return notReady()
	}
	if !found {
		layout, err := home.Resolve()
		if err != nil {
			return notReady()
		}
		_, _, found, err = daemonconn.Find(ctx, layout.Root)
		if err != nil || found {
			return notReady()
		}
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "daemon not running")
		return errors.New("daemon not running")
	}
	defer func() { _ = connection.Close() }()
	if _, err := connection.API().VaultIdentity(ctx); err != nil {
		if code, _ := daemonconn.ProblemCode(err); code == api.ProblemVaultUpgrading {
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "vault upgrading")
			return &exitError{code: exitBusy, err: errors.New("vault upgrading")}
		}
		return notReady()
	}
	_, _ = fmt.Fprintln(cmd.OutOrStdout(), "ready")
	return nil
}

type meaningStatus struct {
	State           string `json:"state"`
	Reason          string `json:"reason,omitempty"`
	Provider        string `json:"provider,omitempty"`
	Server          string `json:"server,omitempty"`
	RestartRequired bool   `json:"restart_required,omitempty"`
	PhotoSetup      string `json:"photo_setup,omitempty"`
}

type daemonLifetime struct {
	explicit bool
	timeout  string
	line     string
	exits    bool
}

func readDaemonStatus(ctx context.Context, rec kitdaemon.RuntimeRecord, includeMeaning bool) (meaningStatus, daemonLifetime) {
	lifetime := daemonLifetime{explicit: daemonconn.Explicit(rec), timeout: rec.Metadata[daemonconn.MetaIdleTimeout]}
	timeout, parseErr := time.ParseDuration(lifetime.timeout)
	reason := rec.Metadata[daemonconn.MetaIdleReason]
	known := true
	if !lifetime.explicit && lifetime.timeout != "" {
		var active bool
		active, known = scheduledBackups(ctx, rec)
		if active {
			if reason != "" {
				reason += ", "
			}
			reason += "scheduled backups"
			lifetime.timeout = "0s"
		}
	}
	switch {
	case lifetime.explicit:
		lifetime.line = "Stays running until docbank daemon stop"
	case reason != "":
		lifetime.line = "Stays running for " + reason
	case parseErr == nil && timeout == 0:
		lifetime.line = "Idle exit is off (started automatically)"
	case !known:
		lifetime.timeout = ""
		lifetime.line = "Idle exit unknown (backup schedule unavailable)"
	case parseErr == nil:
		duration := timeout.String()
		if timeout%time.Minute == 0 {
			duration = fmt.Sprintf("%dm", timeout/time.Minute)
		}
		lifetime.line = fmt.Sprintf("Exits after %s idle (started automatically)", duration)
		lifetime.exits = true
	case rec.Metadata[daemonconn.MetaExplicitStart] == "":
		lifetime.line = "Lifetime unavailable (daemon predates lifetime reporting)"
	}

	if !includeMeaning {
		return meaningStatus{State: "unreadable"}, lifetime
	}
	return daemonMeaning(ctx), lifetime
}

func daemonMeaning(ctx context.Context) meaningStatus {
	unreadable := meaningStatus{State: "unreadable"}
	connection, found, err := daemonconn.Running(ctx)
	if err != nil || !found {
		return unreadable
	}
	defer func() { _ = connection.Close() }()
	status, err := connection.API().GetLocalTextStatus(ctx)
	if err != nil || status == nil || !slices.Contains([]string{"on", "off", "awaiting_restart", "starting", "failed", "unreadable"}, status.State) || !slices.Contains([]string{"", "local", "ollama", "configured"}, status.Provider) {
		return unreadable
	}
	return meaningStatus{State: status.State, Reason: status.Reason, Provider: status.Provider, Server: status.Server, RestartRequired: status.RestartRequired, PhotoSetup: status.PhotoSetup}
}

func scheduledBackups(ctx context.Context, rec kitdaemon.RuntimeRecord) (active, known bool) {
	connection, err := daemonconn.NewProvenClientFor(ctx, rec)
	if err != nil {
		return false, false
	}
	defer func() { _ = connection.Close() }()
	return readBackupStatus(ctx, connection.BackupSchedule, connection.API().GetSettings)
}

func readBackupStatus(ctx context.Context, getSchedule func(context.Context) (api.BackupSchedule, error), getSettings func(context.Context, ...runtime.RequestEditorFn) (*apiclient.GetSettingsResponse, error)) (active, known bool) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	schedule, err := getSchedule(ctx)
	if err != nil || schedule.EffectiveIntervalSeconds <= 0 {
		return false, err == nil
	}
	// A restored vault can have an interval but no backup folder on this machine.
	settings, err := getSettings(ctx)
	if err != nil || settings == nil {
		return false, false
	}
	return config.BackupConfig{Repo: settings.BackupFolder, Interval: config.Duration(time.Duration(schedule.EffectiveIntervalSeconds) * time.Second), KeepLast: schedule.EffectiveKeepLast}.ValidateSchedule() == nil, true
}

var daemonStopCmd = &cobra.Command{
	Example: `  docbank daemon stop`,
	Use:     "stop",
	Short:   "Stop the running daemon (never starts one)",
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		layout, err := home.Resolve()
		if err != nil {
			return err
		}
		stopped, err := daemonconn.Stop(cmd.Context(), layout.Root)
		if err != nil {
			return err
		}
		if stopped == nil {
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "no daemon running")
			return nil
		}
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "stopped")
		return nil
	},
}

var daemonRestartOpenWeb, daemonRestartKeepLifetime bool

var daemonRestartCmd = &cobra.Command{
	Example: `  docbank daemon restart`,
	Use:     "restart",
	Short:   "Restart the daemon",
	Long: `Stop the daemon if one is running, then start it again. Succeeds when no
daemon was running.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		layout, err := home.Resolve()
		if err != nil {
			return err
		}
		rec, wasRunning, err := daemonconn.Restart(cmd.Context(), layout.Root, !daemonRestartOpenWeb && !daemonRestartKeepLifetime)
		if err != nil {
			return err
		}
		if daemonRestartOpenWeb {
			c, err := daemonconn.EnsureWeb(cmd.Context())
			if err != nil {
				return err
			}
			defer func() { _ = c.Close() }()
			return runWeb(cmd.Context(), cmd.OutOrStdout(), layout.Root, c, webOptions{}, openWebBrowser)
		}
		if wasRunning {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "restarted: pid %d at %s (%s)\n",
				rec.PID, rec.Address, rec.Version)
		} else {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "started (was not running): pid %d at %s (%s)\n",
				rec.PID, rec.Address, rec.Version)
		}
		return nil
	},
}

func init() {
	daemonRestartCmd.Flags().BoolVar(&daemonRestartOpenWeb, "open-web", false, "open the web application after restarting")
	_ = daemonRestartCmd.Flags().MarkHidden("open-web")
	daemonRestartCmd.Flags().BoolVar(&daemonRestartKeepLifetime, "keep-lifetime", false, "keep an automatic daemon automatic after restarting")
	_ = daemonRestartCmd.Flags().MarkHidden("keep-lifetime")
	daemonStatusCmd.Flags().BoolVar(&daemonStatusJSON, "json", false, "print JSON to stdout")
	daemonStatusCmd.Flags().BoolVar(&daemonStatusReady, "ready", false, "report whether the vault is ready")
	daemonStatusCmd.MarkFlagsMutuallyExclusive("json", "ready")
	daemonCmd.AddCommand(daemonRunCmd, daemonStartCmd, daemonStatusCmd, daemonStopCmd, daemonRestartCmd)
	rootCmd.AddCommand(daemonCmd)
}

// Probe the vault before sending any work: an ingest must never be replayed.
func ensureReadyVault(ctx context.Context, cmd *cobra.Command) (*daemonconn.Connection, error) {
	c, err := daemonconn.EnsureStartup(ctx)
	if err != nil {
		return nil, err
	}
	return c.WaitForVault(ctx, cmd.ErrOrStderr())
}
