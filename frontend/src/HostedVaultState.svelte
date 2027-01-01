<script lang="ts">
  import CloudOffIcon from "@lucide/svelte/icons/cloud-off";
  import ExternalLinkIcon from "@lucide/svelte/icons/external-link";
  import KeyRoundIcon from "@lucide/svelte/icons/key-round";
  import ShieldAlertIcon from "@lucide/svelte/icons/shield-alert";
  import { Button, Card } from "@kenn-io/kit-ui";
  import {
    hostedProblemNeedsRefresh,
    isHostedPermanentRefusal,
    validateApprovalURL,
    type HostedBlockingProblem,
  } from "./hostedVault.js";

  let {
    provider,
    vaultName,
    browserOrigin,
    problem,
    retrying = false,
    onretry,
    onrefreshvaults,
    onbacktolocal,
    oncancelupload,
  }: {
    provider: string;
    vaultName: string;
    browserOrigin: string;
    problem: HostedBlockingProblem;
    retrying?: boolean;
    onretry?: () => void;
    onrefreshvaults?: () => void;
    onbacktolocal: () => void;
    oncancelupload?: () => void;
  } = $props();

  const safeApprovalURL = $derived(
    problem.code === "approval_required"
      ? validateApprovalURL(problem.approvalURL, browserOrigin)
      : null,
  );

  // When waiting for approval, trigger at most one debounced re-check (>= 2s)
  // when the person returns to this browser tab.
  $effect(() => {
    if (problem.code !== "approval_required" || !onretry) return;
    let lastAttempt = Date.now();
    const trigger = () => {
      if (document.visibilityState === "hidden") return;
      const now = Date.now();
      if (now - lastAttempt < 2000) return;
      lastAttempt = now;
      onretry();
    };
    const onVisibility = () => {
      if (document.visibilityState === "visible") trigger();
    };
    document.addEventListener("visibilitychange", onVisibility);
    window.addEventListener("focus", trigger);
    return () => {
      document.removeEventListener("visibilitychange", onVisibility);
      window.removeEventListener("focus", trigger);
    };
  });

  const heading = $derived.by(() => {
    switch (problem.code) {
      case "approval_required":
        return "Approve this computer";
      case "sign_in_required":
        return `Sign in to ${provider}`;
      case "access_ended":
        return "Vault access ended";
      case "access_denied":
      case "action_not_granted":
        return "Access denied";
      case "provider_reconfigured":
        return "Provider connection changed";
      case "vault_unknown":
      case "provider_unknown":
        return "Vault not found";
      case "storage_disabled":
        return "Vault storage is off";
      case "hosted_browser_disabled":
        return "Hosted vaults unavailable here";
      case "credential_refused":
      case "open_replaced":
        return "Vault connection reset";
      default:
        return "Vault unavailable";
    }
  });

  const description = $derived.by(() => {
    switch (problem.code) {
      case "approval_required":
        return (
          problem.detail ||
          `Approve this computer at ${provider} to open ${vaultName || "this vault"}, then check approval.`
        );
      case "sign_in_required":
        return problem.detail || `Sign in to ${provider}, then try again.`;
      case "access_ended":
        return "This computer's approval for this vault ended.";
      case "provider_reconfigured":
        return `The saved connection for ${provider} changed. Refresh the vault list and select the vault again.`;
      case "storage_disabled":
        return `Vault storage is off on ${provider}.`;
      default:
        return problem.detail || `Docbank could not reach ${vaultName || "this vault"}.`;
    }
  });

  const needsRefreshList = $derived(hostedProblemNeedsRefresh(problem.code));

  const canRetry = $derived(
    Boolean(onretry) && !needsRefreshList && !isHostedPermanentRefusal(problem.code),
  );

  const retryLabel = $derived(
    problem.code === "approval_required"
      ? "Check approval"
      : problem.code === "access_ended"
        ? "Request access again"
        : "Try again",
  );
</script>

<div class="hosted-state-wrap">
  <Card class="hosted-state-card">
    <div class="hosted-state" role="status">
      <div class="hosted-state-icon" aria-hidden="true">
        {#if problem.code === "approval_required" || problem.code === "sign_in_required"}
          <KeyRoundIcon size="22" />
        {:else if
          problem.code === "access_ended" ||
          problem.code === "access_denied" ||
          problem.code === "action_not_granted"
        }
          <ShieldAlertIcon size="22" />
        {:else}
          <CloudOffIcon size="22" />
        {/if}
      </div>
      <h2>{heading}</h2>
      <p class="hosted-state-body">{description}</p>

      <div class="hosted-state-actions">
        {#if safeApprovalURL}
          <a class="approval-link" href={safeApprovalURL} target="_blank" rel="noopener noreferrer">
            Open approval page
            <ExternalLinkIcon size="14" aria-hidden="true" />
          </a>
        {/if}
        {#if canRetry && onretry}
          <Button
            tone={safeApprovalURL ? "neutral" : "info"}
            surface={safeApprovalURL ? "soft" : "solid"}
            disabled={retrying}
            onclick={onretry}
          >
            {retryLabel}
          </Button>
        {/if}
        {#if needsRefreshList && onrefreshvaults}
          <Button tone="info" surface="solid" disabled={retrying} onclick={onrefreshvaults}>
            Refresh vault list
          </Button>
        {/if}
        {#if oncancelupload && problem.code === "approval_required" && problem.pendingUpload}
          <Button surface="soft" disabled={retrying} onclick={oncancelupload}>
            Cancel upload request
          </Button>
        {/if}
        <Button surface="soft" onclick={onbacktolocal}>Back to this computer</Button>
      </div>
    </div>
  </Card>
</div>

<style>
  .hosted-state-wrap {
    display: grid;
    place-items: center;
    flex: 1;
    min-height: 0;
    padding: var(--space-7);
  }

  .hosted-state-wrap :global(.hosted-state-card) {
    width: min(480px, 100%);
  }

  .hosted-state {
    display: grid;
    justify-items: start;
    gap: var(--space-4);
    padding: var(--space-6);
  }

  .hosted-state-icon {
    display: grid;
    place-items: center;
    width: 40px;
    height: 40px;
    border-radius: var(--radius-md);
    background: var(--bg-inset);
    color: var(--text-secondary);
  }

  h2 {
    margin: 0;
    font-size: var(--font-size-lg);
    font-weight: var(--font-weight-semibold);
  }

  .hosted-state-body {
    margin: 0;
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
    line-height: 1.5;
  }

  .hosted-state-actions {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: var(--space-3);
    padding-top: var(--space-2);
  }

  .approval-link {
    display: inline-flex;
    align-items: center;
    gap: var(--space-2);
    min-height: 32px;
    padding: 0 var(--space-4);
    border-radius: var(--radius-md);
    background: var(--accent-blue);
    color: var(--bg-surface);
    font-size: var(--font-size-sm);
    font-weight: var(--font-weight-medium);
    text-decoration: none;
  }

  .approval-link:hover {
    background: color-mix(in srgb, var(--accent-blue) 85%, black);
  }

  .approval-link:focus-visible {
    outline: var(--focus-ring);
    outline-offset: 2px;
  }
</style>
