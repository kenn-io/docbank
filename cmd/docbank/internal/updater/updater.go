// Package updater checks for a newer Docbank release and installs it.
package updater

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"go.kenn.io/kit/pathresolve"
	"go.kenn.io/kit/selfupdate"

	"go.kenn.io/docbank/internal/corestore"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/version"
	kitdaemon "go.kenn.io/kit/daemon"
)

// newClient builds the selfupdate.Client for docbank's kenn-io/docbank
// releases, caching check results under cacheDir.
func newClient(cacheDir string) selfupdate.Client {
	return selfupdate.Client{
		Owner: "kenn-io", Repo: "docbank", BinaryName: "docbank",
		CurrentVersion: version.Version,
		CacheDir:       cacheDir,
		GitHubToken:    selfupdate.EnvironmentGitHubToken(),
		// A signing key held by the same CI and repository authority would
		// sign any substituted release and add no independent trust boundary.
		// kit/selfupdate supports Ed25519 verification through
		// TrustedPublicKeys when releases use an offline or protected key.
		AllowUnsignedChecksums: true,
	}
}

// Options controls Run. Client, Root, and Destination are test seams; the
// zero value resolves each from the environment (default cache dir, vault
// home, and the running executable, respectively).
type Options struct {
	CheckOnly bool
	Yes       bool
	Force     bool
	// Confirm prompts the user; nil with Yes=false is an error (non-interactive).
	Confirm func(prompt string) (bool, error)

	// test seams:
	Client         *selfupdate.Client
	Root           string
	Destination    string
	WithLaunchLock func(context.Context, string, func() error) error
	Stop           func(context.Context, string) (*kitdaemon.RuntimeRecord, error)
	Start          func(context.Context, string, bool) error
}

// Run checks for a newer docbank release and, unless CheckOnly, installs it:
// stopping a running daemon before the binary swap and restarting it after
// (with the new binary, since Start re-execs os.Executable()).
//
// A binary whose version.Distribution names a package manager never replaces
// itself: installing returns an error pointing at that package manager, and
// CheckOnly reports the latest release with the same guidance. Official
// direct downloads ("kenn") and unstamped builds update normally.
func Run(ctx context.Context, out io.Writer, opts Options) error {
	managed := packageManaged(version.Distribution)
	if managed && !opts.CheckOnly {
		return fmt.Errorf("refusing to self-update: %s", managedUpdateGuidance(version.Distribution))
	}
	c := opts.Client
	if c == nil {
		layout, err := home.Resolve()
		if err != nil {
			return err
		}
		built := newClient(filepath.Join(layout.Root, "cache", "update"))
		c = &built
	}
	root := opts.Root
	if root == "" {
		layout, err := home.Resolve()
		if err != nil {
			return err
		}
		root = layout.Root
	}

	info, err := c.Check(ctx, selfupdate.CheckOptions{Force: opts.Force})
	if err != nil {
		return fmt.Errorf("checking for updates: %w", err)
	}
	// A nil Info means kit decided no update should be offered (the current
	// version is already the latest release); CheckOptions.Force only
	// bypasses the check cache, it does not force a same-or-older release to
	// be offered.
	if info == nil {
		_, _ = fmt.Fprintf(out, "current: %s\n", c.CurrentVersion)
		_, _ = fmt.Fprintln(out, "already up to date")
		return nil
	}
	_, _ = fmt.Fprintf(out, "current: %s\nlatest:  %s\n", c.CurrentVersion, info.LatestVersion)
	if managed {
		// Only CheckOnly reaches here; installs were refused above.
		_, _ = fmt.Fprintf(out, "%s; the package may trail GitHub releases\n", managedUpdateGuidance(version.Distribution))
		return nil
	}
	if info.IsDevBuild && !opts.Force {
		_, _ = fmt.Fprintln(out, "dev build: pass --force to replace it")
		return nil
	}
	if opts.CheckOnly {
		return nil
	}
	if info.Checksum == "" {
		return errors.New("release has no SHA256 checksum; refusing to install")
	}
	_, _ = fmt.Fprintf(out, "download: %s (%s, sha256 %s)\n",
		info.AssetName, selfupdate.FormatSize(info.Size), info.Checksum)
	if !opts.Yes {
		if opts.Confirm == nil {
			return errors.New("confirmation required: pass --yes in non-interactive use")
		}
		ok, err := opts.Confirm(fmt.Sprintf("install %s?", info.LatestVersion))
		if err != nil {
			return err
		}
		if !ok {
			_, _ = fmt.Fprintln(out, "update aborted")
			return nil
		}
	}

	dest := opts.Destination
	if dest == "" {
		if dest, err = os.Executable(); err != nil {
			return fmt.Errorf("resolving current executable: %w", err)
		}
	}
	// macOS reports the link a program was started through. Replace the
	// program itself, or the link would become a second copy.
	if dest, err = pathresolve.EvalSymlinks(dest); err != nil {
		return fmt.Errorf("resolving links to the installed program: %w", err)
	}

	lockFn := opts.WithLaunchLock
	if lockFn == nil {
		lockFn = daemonconn.WithLaunchLock
	}
	stopFn := opts.Stop
	if stopFn == nil {
		stopFn = daemonconn.Stop
	}
	startFn := opts.Start
	if startFn == nil {
		startFn = func(ctx context.Context, root string, persistent bool) error {
			_, err := daemonconn.StartAnyVersion(ctx, root, persistent)
			return err
		}
	}

	// Daemon coordination: a running daemon serves from the old binary and
	// would version-mismatch every CLI call after the swap. Hold the same
	// launch lock Ensure uses, then stop, install, and restart with the new
	// executable before other CLI calls can auto-start an old daemon.
	return lockFn(ctx, root, func() error {
		rec, err := stopFn(ctx, root)
		if err != nil {
			return fmt.Errorf("stopping daemon before update: %w", err)
		}
		if rec != nil {
			_, _ = fmt.Fprintln(out, "stopped running daemon")
		}
		if err := c.Install(ctx, info, selfupdate.InstallOptions{DestinationPath: dest}); err != nil {
			if rec != nil {
				if rerr := startFn(ctx, root, daemonconn.Explicit(*rec)); rerr != nil {
					return fmt.Errorf("install failed (%w) and daemon restart failed: %w", err, rerr)
				}
				_, _ = fmt.Fprintln(out, "install failed; restarted previous daemon")
			}
			return fmt.Errorf("installing %s: %w", info.LatestVersion, err)
		}
		_, _ = fmt.Fprintf(out, "installed %s -> %s\n", info.LatestVersion, dest)
		if rec != nil {
			if err := startFn(ctx, root, daemonconn.Explicit(*rec)); err != nil {
				if errors.Is(err, corestore.ErrUnsupportedDevelopmentSchema) {
					return fmt.Errorf("daemon restart after update failed: %w", err)
				}
				return fmt.Errorf("daemon restart after update failed (start it with docbank daemon start): %w", err)
			}
			_, _ = fmt.Fprintln(out, "daemon restarted")
		}
		return nil
	})
}

// packageManaged reports whether a package manager, rather than docbank
// update, owns upgrades for a binary stamped with distribution. Official
// direct downloads are stamped "kenn" and replace themselves.
func packageManaged(distribution string) bool {
	return distribution != "" && distribution != "kenn"
}

// managedUpdateGuidance tells the user how to upgrade a binary owned by the
// named package manager.
func managedUpdateGuidance(distribution string) string {
	if distribution == "homebrew" {
		return "Homebrew manages this installation; use `brew upgrade docbank`"
	}
	return fmt.Sprintf("package manager %q manages this installation; upgrade docbank through it", distribution)
}
