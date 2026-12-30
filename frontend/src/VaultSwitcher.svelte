<script lang="ts">
  import CheckIcon from "@lucide/svelte/icons/check";
  import ChevronDownIcon from "@lucide/svelte/icons/chevron-down";
  import ChevronRightIcon from "@lucide/svelte/icons/chevron-right";
  import CloudIcon from "@lucide/svelte/icons/cloud";
  import CloudOffIcon from "@lucide/svelte/icons/cloud-off";
  import HardDriveIcon from "@lucide/svelte/icons/hard-drive";
  import RefreshCwIcon from "@lucide/svelte/icons/refresh-cw";
  import { Button, IconButton, Spinner } from "@kenn-io/kit-ui";
  import {
    serviceName,
    servicePlace,
    type HostedBlockingProblem,
    type HostedVaultRoute,
    type ProviderDiscoveryState,
    type ProviderSummary,
  } from "./hostedVault.js";

  let {
    providers,
    discoveries,
    providersError = null,
    activeHosted,
    activeVaultName = "",
    open = $bindable(false),
    onselectlocal,
    onselecthosted,
    ondiscover,
    onretryproviders,
  }: {
    providers: ProviderSummary[];
    discoveries: Record<string, ProviderDiscoveryState | undefined>;
    providersError?: HostedBlockingProblem | null;
    activeHosted: HostedVaultRoute | null;
    activeVaultName?: string;
    open?: boolean;
    onselectlocal: () => void;
    onselecthosted: (provider: ProviderSummary, vaultID: string, vaultName: string) => void;
    ondiscover: (providerName: string, force?: boolean) => void;
    onretryproviders?: () => void;
  } = $props();

  const showProvidersError = $derived(
    Boolean(providersError && providersError.code !== "hosted_browser_disabled"),
  );

  const showSwitcherControl = $derived(providers.length > 0 || activeHosted !== null);

  const visible = $derived(showSwitcherControl || showProvidersError);

  const providersErrorTitle = $derived(
    providersError?.code === "provider_config_invalid"
      ? "Invalid providers.toml"
      : "Hosted vaults unavailable",
  );

  const activeProvider = $derived(
    activeHosted ? providers.find((entry) => entry.name === activeHosted.provider) : undefined,
  );

  const currentLabel = $derived(
    activeHosted ? activeVaultName || activeHosted.provider : "This computer",
  );

  const currentSubtitle = $derived(
    activeHosted
      ? activeProvider
        ? servicePlace(serviceName(activeProvider), activeProvider.origin)
        : activeHosted.provider
      : "Local vault",
  );

  function toggle(): void {
    open = !open;
    if (open) {
      for (const provider of providers) {
        if (!discoveries[provider.name]) ondiscover(provider.name, false);
      }
    }
  }

  function chooseLocal(): void {
    open = false;
    onselectlocal();
  }

  function chooseHosted(provider: ProviderSummary, vaultID: string, vaultName: string): void {
    open = false;
    onselecthosted(provider, vaultID, vaultName);
  }
</script>

{#if visible}
  <div class="vault-switcher">
    {#if showSwitcherControl}
      <button
        type="button"
        class="vault-trigger"
        aria-expanded={open}
        aria-label={`Switch vault. Current vault: ${currentLabel}`}
        onclick={toggle}
      >
        <span class="vault-icon" aria-hidden="true">
          {#if activeHosted}
            <CloudIcon size="15" />
          {:else}
            <HardDriveIcon size="15" />
          {/if}
        </span>
        <span class="vault-trigger-text">
          <span class="vault-trigger-name">{currentLabel}</span>
          <span class="vault-trigger-sub">{currentSubtitle}</span>
        </span>
        <span class="vault-chevron" aria-hidden="true">
          {#if open}
            <ChevronDownIcon size="14" />
          {:else}
            <ChevronRightIcon size="14" />
          {/if}
        </span>
      </button>

      {#if open}
        <div class="vault-menu" role="region" aria-label="Available vaults">
          <button
            type="button"
            class="vault-option"
            aria-current={!activeHosted ? "true" : undefined}
            onclick={chooseLocal}
          >
            <HardDriveIcon size="14" aria-hidden="true" />
            <span class="vault-option-name">This computer</span>
            {#if !activeHosted}
              <CheckIcon size="14" aria-hidden="true" />
            {/if}
          </button>

          {#if showProvidersError && providersError}
            <div class="providers-error" role="alert">
              <div class="providers-error-head">
                <CloudOffIcon size="14" aria-hidden="true" />
                <span>{providersErrorTitle}</span>
              </div>
              <p class="providers-error-detail">{providersError.detail}</p>
              {#if onretryproviders}
                <Button size="sm" surface="soft" onclick={onretryproviders}>Retry</Button>
              {/if}
            </div>
          {/if}

          {#each providers as provider (provider.name)}
            {@const state = discoveries[provider.name]}
            {@const service = serviceName(provider)}
            {@const place = servicePlace(service, provider.origin)}
            <div class="provider-section">
              <div class="provider-header">
                <div class="provider-heading">
                  <span class="provider-name">{service}</span>
                  {#if place !== service}<span class="provider-host">{place}</span>{/if}
                </div>
                <IconButton
                  size="sm"
                  ariaLabel={`Refresh vaults for ${service}`}
                  title="Refresh vaults"
                  disabled={Boolean(state?.loading)}
                  onclick={() => ondiscover(provider.name, true)}
                >
                  <RefreshCwIcon size="13" aria-hidden="true" />
                </IconButton>
              </div>

              {#if !state || state.loading}
                <div class="provider-status" role="status">
                  <Spinner size={12} />
                  <span>Loading vaults…</span>
                </div>
              {:else if state.code === "sign_in_required"}
                <div class="provider-status provider-action" role="status">
                  <span>Sign in to {service}</span>
                  <Button size="sm" surface="soft" onclick={() => ondiscover(provider.name, true)}>
                    Retry
                  </Button>
                </div>
              {:else if state.error}
                <div class="provider-status provider-action" role="alert">
                  <span>{state.error}</span>
                  <Button size="sm" surface="soft" onclick={() => ondiscover(provider.name, true)}>
                    Retry
                  </Button>
                </div>
              {:else if state.result && !state.result.enabled}
                <p class="provider-status">Vault storage is off</p>
              {:else if state.result && state.result.vaults.length === 0}
                <p class="provider-status">No vaults yet</p>
              {:else if state.result}
                {#each state.result.vaults as vault (vault.id)}
                  {@const isCurrent =
                    activeHosted?.provider === provider.name && activeHosted?.vaultID === vault.id}
                  <button
                    type="button"
                    class="vault-option"
                    aria-current={isCurrent ? "true" : undefined}
                    onclick={() => chooseHosted(provider, vault.id, vault.name)}
                  >
                    <CloudIcon size="14" aria-hidden="true" />
                    <span class="vault-option-name" title={vault.name}>{vault.name}</span>
                    {#if isCurrent}
                      <CheckIcon size="14" aria-hidden="true" />
                    {/if}
                  </button>
                {/each}
              {/if}
            </div>
          {/each}
        </div>
      {/if}
    {:else if showProvidersError && providersError}
      <div class="providers-error" role="alert">
        <div class="providers-error-head">
          <CloudOffIcon size="14" aria-hidden="true" />
          <span>{providersErrorTitle}</span>
        </div>
        <p class="providers-error-detail">{providersError.detail}</p>
        {#if onretryproviders}
          <Button size="sm" surface="soft" onclick={onretryproviders}>Retry</Button>
        {/if}
      </div>
    {/if}
  </div>
{/if}

<style>
  .vault-switcher {
    display: grid;
    gap: var(--space-2);
    padding: 0 var(--space-3) var(--space-3);
    border-bottom: 1px solid var(--border-muted);
    margin-bottom: var(--space-2);
  }

  .vault-trigger {
    display: flex;
    align-items: center;
    gap: var(--space-2);
    width: 100%;
    min-width: 0;
    padding: var(--space-2) var(--space-3);
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    background: var(--bg-surface);
    color: var(--text-primary);
    text-align: left;
    cursor: pointer;
    font: inherit;
  }

  .vault-trigger:hover {
    background: var(--bg-inset);
  }

  .vault-trigger:focus-visible,
  .vault-option:focus-visible {
    outline: var(--focus-ring);
    outline-offset: 2px;
  }

  .vault-icon,
  .vault-chevron {
    display: inline-flex;
    flex-shrink: 0;
    color: var(--text-muted);
  }

  .vault-trigger-text {
    display: grid;
    flex: 1;
    min-width: 0;
  }

  .vault-trigger-name {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    font-size: var(--font-size-sm);
    font-weight: var(--font-weight-medium);
    line-height: 1.25;
  }

  .vault-trigger-sub {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    line-height: 1.25;
  }

  .vault-menu {
    display: grid;
    gap: var(--space-2);
    padding: var(--space-2);
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    background: var(--bg-inset);
  }

  .vault-option {
    display: flex;
    align-items: center;
    gap: var(--space-2);
    width: 100%;
    min-width: 0;
    padding: var(--space-2) var(--space-2);
    border: 0;
    border-radius: var(--radius-sm);
    background: transparent;
    color: var(--text-primary);
    text-align: left;
    cursor: pointer;
    font-size: var(--font-size-sm);
  }

  .vault-option:hover {
    background: var(--bg-surface);
  }

  .vault-option[aria-current="true"] {
    background: var(--selection-bg);
    font-weight: var(--font-weight-medium);
  }

  .vault-option-name {
    flex: 1;
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .provider-section {
    display: grid;
    gap: var(--space-1);
    padding-top: var(--space-2);
    border-top: 1px solid var(--border-muted);
  }

  .provider-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: var(--space-2);
    padding: 0 var(--space-1);
  }

  .provider-heading {
    display: grid;
    min-width: 0;
  }

  .provider-name {
    color: var(--text-secondary);
    font-size: var(--font-size-xs);
    font-weight: var(--font-weight-semibold);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .provider-host {
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .provider-status {
    display: flex;
    align-items: center;
    gap: var(--space-2);
    margin: 0;
    padding: var(--space-1) var(--space-2);
    color: var(--text-muted);
    font-size: var(--font-size-xs);
    line-height: 1.4;
  }

  .provider-action {
    flex-wrap: wrap;
    justify-content: space-between;
  }

  .providers-error {
    display: grid;
    justify-items: start;
    gap: var(--space-2);
    padding: var(--space-3);
    border: 1px solid var(--border-default);
    border-radius: var(--radius-md);
    background: var(--bg-inset);
    color: var(--text-secondary);
    font-size: var(--font-size-xs);
    line-height: 1.4;
  }

  .providers-error-head {
    display: flex;
    align-items: center;
    gap: var(--space-2);
    color: var(--text-primary);
    font-weight: var(--font-weight-semibold);
  }

  .providers-error-detail {
    margin: 0;
    color: var(--text-muted);
    word-break: break-word;
  }
</style>
