package main

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"uuid"

	"github.com/spf13/cobra"

	"go.kenn.io/docbank/docbank/provider"
	"go.kenn.io/docbank/internal/config"
	"go.kenn.io/docbank/internal/daemonserver"
)

var (
	providerConfigureJSON bool
	providerListJSON      bool
	providerVaultsJSON    bool
)

var providerCmd = &cobra.Command{
	Example: `  docbank provider list
  docbank provider vaults work --json`,
	Use:   "provider",
	Short: "Connect to vaults hosted by another service",
	Long: `A provider is a service that hosts Docbank vaults for you. Docbank asks the
provider's helper, a trusted program on this computer, which vaults you can
open. Connections are saved in providers.toml in your user configuration
directory, or in $DOCBANK_CONFIG_HOME when it is set.`,
	GroupID:     groupInterfaces,
	Annotations: map[string]string{helpOnlyAnnotation: helpOnlyMarker},
	RunE:        commandGroupHelp,
}

// providerConfiguration is the document provider configure reads from stdin.
type providerConfiguration struct {
	Version       int      `json:"version"`
	Name          string   `json:"name"`
	Origin        string   `json:"origin"`
	MountPrefix   string   `json:"mount_prefix"`
	BrowserOrigin string   `json:"browser_origin"`
	Helper        []string `json:"helper"`
	Certificate   string   `json:"certificate"`
	Label         string   `json:"label"`
}

var providerConfigureCmd = &cobra.Command{
	Example: `  docbank provider configure --json`,
	Use:     "configure",
	Short:   "Add or replace a provider connection from a JSON document on stdin",
	Long: `Reads one JSON document from stdin:

  {"version": 1, "name": "work",
   "origin": "https://vaults.example.org", "mount_prefix": "/documents",
   "browser_origin": "https://vaults.example.org",
   "helper": ["/usr/local/bin/example-helper", "--connection", "work"]}

Docbank saves the connection only when the helper answers with your vaults,
and keeps other providers and this installation's ID. For a service whose
certificate this computer does not trust, add "certificate" with its PEM text.
Docbank then accepts only that certificate, or one it signed, from "origin".`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		var input providerConfiguration
		data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), provider.MaxRequestBytes+1))
		if err != nil {
			return fmt.Errorf("reading the provider configuration: %w", err)
		}
		if len(data) > provider.MaxRequestBytes {
			return usageError(fmt.Errorf("the provider configuration must be at most %d bytes", provider.MaxRequestBytes))
		}
		if err := json.Unmarshal(data, &input, json.RejectUnknownMembers(true), jsontext.AllowDuplicateNames(false)); err != nil {
			return usageError(fmt.Errorf("reading the provider configuration: %w", err))
		}
		if input.Version != 1 {
			return usageError(errors.New("the provider configuration must have version 1"))
		}
		entry := config.HostedProvider{
			Origin: input.Origin, MountPrefix: input.MountPrefix,
			BrowserOrigin: input.BrowserOrigin, Helper: input.Helper, Certificate: input.Certificate, Label: input.Label,
		}
		if err := config.ValidateHostedProvider(input.Name, entry); err != nil {
			return usageError(err)
		}
		store, err := config.DefaultHostedProviderStore()
		if err != nil {
			return err
		}
		// Ask the helper without holding the configuration lock, so a slow
		// helper cannot stall setup for other providers. Save only if the
		// installation ID the helper saw is still the saved one.
		current, err := store.Load()
		if err != nil {
			return err
		}
		if current.InstallationID == uuid.Nil() {
			current.InstallationID = uuid.New()
		}
		installation := current.InstallationID
		discovery, err := discoverVaults(cmd.Context(), input.Name, config.HostedProviderConnection(current, entry), entry.Helper)
		if err != nil {
			return err
		}
		err = store.Update(func(file *config.HostedProvidersFile) error {
			if file.InstallationID == uuid.Nil() {
				file.InstallationID = installation
			}
			if file.InstallationID != installation {
				return errors.New("another setup changed this installation's provider configuration; run the setup again")
			}
			file.Providers[input.Name] = entry
			return nil
		})
		if err != nil {
			return err
		}
		if providerConfigureJSON {
			return writeCLIJSON(cmd.OutOrStdout(), discovery)
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Connected provider %s: %d vault(s)\n", input.Name, len(discovery.Vaults))
		return nil
	},
}

var providerListCmd = &cobra.Command{
	Example: `  docbank provider list --json`,
	Use:     "list",
	Short:   "List provider connections",
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		file, err := daemonserver.LoadProviders()
		if err != nil {
			return err
		}
		type listed struct {
			Name          string   `json:"name"`
			Origin        string   `json:"origin"`
			MountPrefix   string   `json:"mount_prefix"`
			BrowserOrigin string   `json:"browser_origin"`
			Helper        []string `json:"helper"`
			Certificate   string   `json:"certificate,omitempty"`
			Label         string   `json:"label,omitempty"`
		}
		rows := make([]listed, 0, len(file.Providers))
		for _, name := range slices.Sorted(maps.Keys(file.Providers)) {
			p := file.Providers[name]
			rows = append(rows, listed{Name: name, Origin: p.Origin, MountPrefix: p.MountPrefix, BrowserOrigin: p.BrowserOrigin, Helper: p.Helper, Certificate: p.Certificate, Label: p.Label})
		}
		if providerListJSON {
			return writeCLIJSON(cmd.OutOrStdout(), rows)
		}
		if len(rows) == 0 {
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "No provider connections")
		}
		for _, row := range rows {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s%s\n", row.Name, row.Origin, row.MountPrefix)
		}
		return nil
	},
}

var providerVaultsCmd = &cobra.Command{
	Example: `  docbank provider vaults work --json`,
	Use:     "vaults <name>",
	Short:   "List the vaults a provider lets you open",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		file, err := daemonserver.LoadProviders()
		if err != nil {
			return err
		}
		entry, ok := file.Providers[args[0]]
		if !ok {
			return usageError(unknownProviderError(args[0], slices.Collect(maps.Keys(file.Providers))))
		}
		discovery, err := discoverVaults(cmd.Context(), args[0], config.HostedProviderConnection(file, entry), entry.Helper)
		if err != nil {
			return err
		}
		if providerVaultsJSON {
			return writeCLIJSON(cmd.OutOrStdout(), discovery)
		}
		out := cmd.OutOrStdout()
		switch {
		case !discovery.Enabled:
			_, _ = fmt.Fprintf(out, "Provider %s does not offer vaults\n", args[0])
		case len(discovery.Vaults) == 0:
			_, _ = fmt.Fprintln(out, "No vaults")
		}
		for _, vault := range discovery.Vaults {
			_, _ = fmt.Fprintf(out, "%s\t%s\n", vault.ID, vault.Name)
		}
		return nil
	},
}

var providerRemoveCmd = &cobra.Command{
	Example: `  docbank provider remove work`,
	Use:     "remove <name>",
	Short:   "Remove a provider connection",
	Long: `Removes a saved connection, so Docbank stops listing and opening that
provider's vaults. The service keeps the vaults and their documents. Other
providers and this installation's ID are kept.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		store, err := config.DefaultHostedProviderStore()
		if err != nil {
			return err
		}
		err = store.Update(func(file *config.HostedProvidersFile) error {
			if _, ok := file.Providers[args[0]]; !ok {
				return usageError(unknownProviderError(args[0], slices.Collect(maps.Keys(file.Providers))))
			}
			delete(file.Providers, args[0])
			return nil
		})
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Removed provider %s\n", args[0])
		return nil
	},
}

func unknownProviderError(wanted string, names []string) error {
	slices.Sort(names)
	for i, name := range names {
		names[i] = strconv.Quote(name)
	}
	return fmt.Errorf("no provider named %q; providers: %s", wanted, cmp.Or(strings.Join(names, ", "), "none"))
}

// unknownVaultError lists each vault with its ID, because a name alone may not select it.
func unknownVaultError[V any](providerName, wanted string, vaults []V, identify func(V) (string, uuid.UUID)) error {
	choices := make([]string, len(vaults))
	for i, vault := range vaults {
		name, id := identify(vault)
		choices[i] = fmt.Sprintf("%q (ID %s)", name, id)
	}
	slices.Sort(choices)
	return fmt.Errorf("provider %s has no vault %q; vaults: %s", providerName, wanted, cmp.Or(strings.Join(choices, ", "), "none"))
}

func discoverVaults(ctx context.Context, name string, connection provider.Connection, helper []string) (provider.Discovery, error) {
	request, err := provider.NewDiscoverRequest(connection)
	if err != nil {
		return provider.Discovery{}, err
	}
	response, err := provider.Exchange(ctx, helper, request)
	if err != nil {
		return provider.Discovery{}, fmt.Errorf("asking provider %s for vaults: %w", name, err)
	}
	switch response.Status {
	case provider.StatusReady:
		return *response.Discovery, nil
	case provider.StatusSignInRequired:
		return provider.Discovery{}, fmt.Errorf("provider %s needs you to sign in to its service; sign in there, then retry", name)
	case provider.StatusDenied:
		return provider.Discovery{}, fmt.Errorf("provider %s denied access%s", name, reasonSuffix(response.Reason))
	default:
		return provider.Discovery{}, fmt.Errorf("provider %s is unavailable%s; retry later", name, reasonSuffix(response.Reason))
	}
}

func reasonSuffix(reason string) string {
	if reason == "" {
		return ""
	}
	return " (" + reason + ")"
}

func init() {
	providerConfigureCmd.Flags().BoolVar(&providerConfigureJSON, "json", false, "print JSON to stdout")
	providerListCmd.Flags().BoolVar(&providerListJSON, "json", false, "print JSON to stdout")
	providerVaultsCmd.Flags().BoolVar(&providerVaultsJSON, "json", false, "print JSON to stdout")
	providerCmd.AddCommand(providerConfigureCmd, providerListCmd, providerVaultsCmd, providerRemoveCmd)
	rootCmd.AddCommand(providerCmd)
}
