package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"uuid"

	"github.com/spf13/cobra"

	"go.kenn.io/docbank/internal/daemonconn"
	"go.kenn.io/docbank/internal/hostedvault"
)

// vaultFlags choose a vault another service hosts. Without them a command uses
// the vault on this computer.
type vaultFlags struct {
	provider string
	vault    string
}

func (v *vaultFlags) register(cmd *cobra.Command) {
	cmd.Flags().StringVar(&v.provider, "provider", "", "use a vault this provider hosts")
	cmd.Flags().StringVar(&v.vault, "vault", "", "hosted vault name or ID")
}

func (v *vaultFlags) validate() error {
	if v.vault != "" && v.provider == "" {
		return usageError(errors.New("--vault requires --provider"))
	}
	return nil
}

// connect returns a connection to the chosen vault through this computer's
// daemon, which holds the hosted vault's credential.
func (v *vaultFlags) connect(ctx context.Context) (*daemonconn.Connection, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	c, err := daemonconn.Ensure(ctx)
	if err != nil {
		return nil, err
	}
	return v.choose(ctx, c)
}

func (v *vaultFlags) choose(ctx context.Context, c *daemonconn.Connection) (*daemonconn.Connection, error) {
	if v.provider == "" {
		return c, nil
	}
	_, target, err := resolveWebHostedTarget(ctx, c, v.provider, v.vault)
	if err != nil {
		return nil, err
	}
	if target == "" {
		return nil, v.unresolved(ctx, c)
	}
	id, err := uuid.Parse(target)
	if err != nil {
		return nil, fmt.Errorf("reading hosted vault ID: %w", err)
	}
	return c.HostedVault(v.provider, id)
}

// unresolved explains why --provider alone does not name one vault.
func (v *vaultFlags) unresolved(ctx context.Context, c *daemonconn.Connection) error {
	discovery, err := c.DiscoverHostedVaults(ctx, v.provider)
	if err != nil {
		return err
	}
	if !discovery.Enabled {
		return fmt.Errorf("provider %s does not offer vaults", v.provider)
	}
	if len(discovery.Vaults) == 0 {
		return fmt.Errorf("provider %s lists no vaults you can open", v.provider)
	}
	return usageError(fmt.Errorf("provider %s hosts %d vaults; name one with --vault: %s",
		v.provider, len(discovery.Vaults), hostedVaultChoices(discovery.Vaults)))
}

func hostedVaultChoices(vaults []hostedvault.VaultSummary) string {
	names := make([]string, len(vaults))
	for i, vault := range vaults {
		names[i] = fmt.Sprintf("%q (ID %s)", vault.Name, vault.ID)
	}
	return strings.Join(names, ", ")
}

// hostedSearchFlags are the search flags that need this computer's tags,
// processing profiles, or search model.
var hostedSearchFlags = []string{
	"mode", "profile", "binding", "source-version", "explain", "rerank", "similar-to", "version", "as-of", "tag",
}
