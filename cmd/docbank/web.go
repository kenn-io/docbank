package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
	"uuid"

	"github.com/spf13/cobra"

	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/home"
	"go.kenn.io/docbank/internal/hostedvault"
	docweb "go.kenn.io/docbank/internal/web"
)

var (
	webNoBrowser bool
	webProvider  string
	webVault     string
)

type webOptions struct {
	noBrowser bool
	provider  string
	vault     string
}

var webCmd = &cobra.Command{
	Example: `  docbank web --no-browser
  docbank web --provider work
  docbank web --provider work --vault "Studio documents"`,
	GroupID: groupInterfaces,
	Use:     "web",
	Short:   "Open the local web application",
	Long: `Start or reconnect to the current vault's daemon and open its web application.

The browser receives daemon-lifetime scoped credentials in a URL fragment,
which is not sent in the initial HTTP request. The vault's master API key
never enters the browser. File bytes are sent only after a persistent upload
channel proves that it belongs to this daemon. A broken channel reconnects
automatically, with a manual Reconnect option if retries fail.

Pass --provider to open a configured hosting provider (and optionally --vault
with a vault ID or exact display name to open that hosted vault directly).

With --no-browser, the authenticated URL is printed instead. It contains the
browser credentials: do not paste it into logs, issue trackers, or chat.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		opts := webOptions{
			noBrowser: webNoBrowser,
			provider:  webProvider,
			vault:     webVault,
		}
		if err := validateWebOptions(opts); err != nil {
			return err
		}
		layout, err := home.Resolve()
		if err != nil {
			return err
		}
		enabled, err := config.WebEnabled(layout.Root)
		if err != nil {
			return err
		}
		if !enabled {
			return errors.New("the web application is disabled by [web] enabled = false")
		}
		if !docweb.Available() {
			return errors.New("this binary does not contain the web application; rebuild with make build")
		}
		c, err := daemonconn.EnsureWeb(cmd.Context())
		if err != nil {
			return err
		}
		defer func() { _ = c.Close() }()
		return runWeb(cmd.Context(), cmd.OutOrStdout(), layout.Root, c, opts, openWebBrowser)
	},
}

func validateWebOptions(opts webOptions) error {
	if opts.vault != "" && opts.provider == "" {
		return usageError(errors.New("--vault requires --provider"))
	}
	return nil
}

func runWeb(
	ctx context.Context,
	out io.Writer,
	root string,
	c *daemonconn.Connection,
	opts webOptions,
	open func(context.Context, string) error,
) error {
	if err := validateWebOptions(opts); err != nil {
		return err
	}
	targetProvider, targetVaultID, err := resolveWebHostedTarget(ctx, c, opts.provider, opts.vault)
	if err != nil {
		return err
	}
	rawURL, err := c.WebSessionURL(ctx)
	if err != nil {
		return err
	}
	rawURL, err = applyWebHostedTarget(rawURL, targetProvider, targetVaultID)
	if err != nil {
		return err
	}
	if opts.noBrowser {
		_, err = fmt.Fprintln(out, rawURL)
		if err != nil {
			return fmt.Errorf("printing authenticated web URL: %w", err)
		}
		return nil
	}
	launchURL, err := docweb.WriteBootstrap(root, rawURL)
	if err != nil {
		return err
	}
	if err := open(ctx, launchURL); err != nil {
		return withHint(fmt.Errorf("opening Docbank web application: %w", err), `run "docbank web --no-browser" to print a sign-in URL; it contains browser credentials, so keep it out of logs and chat`)
	}
	base, _, _ := strings.Cut(rawURL, "#")
	_, err = fmt.Fprintf(out, "opened Docbank web application at %s\n", base)
	if err != nil {
		return fmt.Errorf("printing web application status: %w", err)
	}
	return nil
}

func resolveWebHostedTarget(
	ctx context.Context,
	c *daemonconn.Connection,
	providerName string,
	vaultRef string,
) (string, string, error) {
	if providerName == "" {
		return "", "", nil
	}
	providers, err := c.HostedProviders(ctx)
	if err != nil {
		return "", "", err
	}
	if !slices.ContainsFunc(providers, func(entry hostedvault.ProviderSummary) bool {
		return entry.Name == providerName
	}) {
		names := make([]string, len(providers))
		for i, entry := range providers {
			names[i] = entry.Name
		}
		return "", "", usageError(unknownProviderError(providerName, names))
	}
	if vaultRef != "" {
		discovery, err := c.DiscoverHostedVaults(ctx, providerName)
		if err != nil {
			// Discovery can fail while sign-in is pending; trust a canonical
			// ID so the browser can complete sign-in.
			if parsed, parseErr := uuid.Parse(vaultRef); parseErr == nil && parsed != uuid.Nil() && parsed.String() == vaultRef {
				return providerName, vaultRef, nil
			}
			return "", "", err
		}
		vault, err := chooseDiscoveredVault(discovery.Vaults, providerName, vaultRef)
		if err != nil {
			return "", "", usageError(err)
		}
		return providerName, vault.ID.String(), nil
	}
	// When only --provider is given, jump straight into the sole vault if
	// discovery succeeds with one entry; otherwise open the vault switcher on
	// that provider so the user can choose a vault or complete sign-in.
	if discovery, err := c.DiscoverHostedVaults(ctx, providerName); err == nil && discovery.Enabled && len(discovery.Vaults) == 1 {
		return providerName, discovery.Vaults[0].ID.String(), nil
	}
	return providerName, "", nil
}

func chooseDiscoveredVault(vaults []hostedvault.VaultSummary, providerName, wanted string) (hostedvault.VaultSummary, error) {
	if parsed, err := uuid.Parse(wanted); err == nil && parsed != uuid.Nil() {
		for _, v := range vaults {
			if v.ID == parsed {
				return v, nil
			}
		}
	}
	var matched []hostedvault.VaultSummary
	for _, v := range vaults {
		if v.Name == wanted {
			matched = append(matched, v)
		}
	}
	switch len(matched) {
	case 1:
		return matched[0], nil
	case 0:
		choices := make([]string, len(vaults))
		for i, v := range vaults {
			choices[i] = fmt.Sprintf("%q (ID %s)", v.Name, v.ID)
		}
		return hostedvault.VaultSummary{}, unknownVaultError(providerName, wanted, choices)
	default:
		return hostedvault.VaultSummary{}, fmt.Errorf("provider %s has %d vaults named %q; pass the vault ID from docbank provider vaults %s", providerName, len(matched), wanted, providerName)
	}
}

func applyWebHostedTarget(rawURL, providerName, vaultID string) (string, error) {
	if providerName == "" {
		return rawURL, nil
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("parsing daemon web URL: %w", err)
	}
	if vaultID != "" {
		u.Path = strings.TrimSuffix(u.Path, "/") + "/vaults/" + providerName + "/" + vaultID
		return u.String(), nil
	}
	fragment, err := url.ParseQuery(u.Fragment)
	if err != nil {
		return "", fmt.Errorf("parsing daemon web URL fragment: %w", err)
	}
	fragment.Set("hosted_provider", providerName)
	u.Fragment = fragment.Encode()
	return u.String(), nil
}

func validateWebLaunchURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("parsing web URL: %w", err)
	}
	if u.Scheme != "file" || u.Host != "" || u.Path == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("web launch URL must name a local file without credentials")
	}
	return nil
}

func init() {
	webCmd.Flags().BoolVar(&webNoBrowser, "no-browser", false,
		"print the authenticated URL instead of opening it (contains browser credentials)")
	webCmd.Flags().StringVar(&webProvider, "provider", "",
		"open a configured hosting provider in the web application")
	webCmd.Flags().StringVar(&webVault, "vault", "",
		"open a specific hosted vault by ID or exact name (requires --provider)")
	rootCmd.AddCommand(webCmd)
}
