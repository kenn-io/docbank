<script lang="ts">
  import { onMount } from "svelte";
  import { Button, Chip, SettingsSection, Spinner } from "@kenn-io/kit-ui";
  import { APIError } from "./api-transport.js";
  import { applyImageReader, planImageReader, type ImageReaderPlan } from "./generated/docbank.js";
  import { errorText } from "./settingsOptions.js";

  let {
    session,
    onauthfailure,
    title = "Photo descriptions",
    planner = planImageReader,
    applier = applyImageReader,
    hideReaderNote = false,
  }: {
    session: string;
    onauthfailure: (cause: unknown) => void;
    title?: string;
    planner?: typeof planImageReader;
    applier?: typeof applyImageReader;
    hideReaderNote?: boolean;
  } = $props();

  let plan = $state.raw<ImageReaderPlan>();
  let loading = $state(true);
  let readError = $state("");
  let error = $state("");
  let busy = $state(false);
  let controller = new AbortController();

  const managed = $derived(!!plan?.manager);
  function failure(cause: unknown) {
    if (cause instanceof APIError && cause.status === 401) onauthfailure(cause);
    return errorText(cause);
  }

  async function read() {
    const signal = controller.signal;
    loading = true;
    readError = "";
    try {
      const next = await planner({ session, signal });
      if (signal.aborted) return;
      plan = next;
      readError = "";
    } catch (cause) {
      if (signal.aborted) return;
      readError = failure(cause);
    } finally {
      if (!signal.aborted) loading = false;
    }
  }

  async function turnOn() {
    if (!plan || busy) return;
    busy = true;
    error = "";
    const signal = controller.signal;
    try {
      const applied = await applier(
        { plan_fingerprint: plan.fingerprint, consent: true },
        { session, signal },
      );
      if (signal.aborted) return;
      // The apply response omits `enabled`; it only answers success.
      plan = { ...applied, enabled: true };
    } catch (cause) {
      if (signal.aborted) return;
      if (cause instanceof APIError && cause.code === "processing_plan_changed") await read();
      else error = failure(cause);
    } finally {
      busy = false;
    }
  }

  onMount(() => {
    controller = new AbortController();
    void read();
    return () => {
      controller.abort();
    };
  });
</script>

{#if !hideReaderNote || loading || readError || plan?.provider}
  <SettingsSection {title}>
    <div class="reader">
      {#if loading && !plan}
        <p class="loading"><Spinner size={16} /> Reading {title.toLowerCase()} settings…</p>
      {:else if plan && !managed && !hideReaderNote}
        <p>
          No app-managed photo reader is available. If an app set one up, the Docbank log says why
          it isn't used.
        </p>
      {:else if plan}
        <div class="line">
          {#if plan.enabled}
            <Chip size="sm" uppercase={false} dot class="on" tone="success">On</Chip>
          {/if}
          <span>
            {plan.manager
              ? `Set in ${plan.manager} · ${plan.provider} · ${plan.model}`
              : `${plan.provider} · ${plan.model}`}
          </span>
          {#if !plan.enabled}
            <Button size="sm" tone="info" surface="soft" disabled={busy} onclick={turnOn}>
              Turn on
            </Button>
          {/if}
        </div>
        {#if !plan.enabled}
          <p class="note">
            {#if hideReaderNote}
              {plan.scope} Pages go to {plan.provider} as images.
            {:else}
              Turning this on sends photos already in your vault, and new ones, to {plan.provider}
              as
              <span class="nowrap">512-pixel</span> copies.
            {/if}
          </p>
        {/if}
      {/if}
      {#if error}
        <p class="error" role="alert">{error}</p>
      {/if}
      {#if readError}
        <p class="error" role="alert">{readError}</p>
        <Button size="sm" onclick={() => void read()}>Try again</Button>
      {/if}
    </div>
  </SettingsSection>
{/if}

<style>
  .reader {
    display: grid;
    justify-items: start;
    gap: var(--space-4);
    font-size: var(--font-size-sm);
  }

  p {
    margin: 0;
    max-width: 72ch;
    color: var(--text-primary);
  }

  .line {
    display: flex;
    flex-wrap: wrap;
    align-items: baseline;
    column-gap: var(--space-6);
    row-gap: var(--space-3);
  }

  /* A ring keeps the pill's shape visible when its tint sits close to the page. */
  .line :global(.on) {
    box-shadow: inset 0 0 0 1px color-mix(in srgb, currentColor 40%, transparent);
  }

  .note {
    color: var(--text-secondary);
    font-size: var(--font-size-xs);
    line-height: 1.45;
    text-wrap: pretty;
  }

  .nowrap {
    white-space: nowrap;
  }

  .loading {
    display: flex;
    align-items: center;
    gap: var(--space-3);
    color: var(--text-secondary);
  }

  .error {
    color: var(--accent-red);
  }
</style>
