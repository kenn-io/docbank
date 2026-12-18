<script lang="ts">
  import { onMount } from "svelte";
  import { Button, Chip, SettingsSection, Spinner } from "@kenn-io/kit-ui";
  import { APIError } from "./api-transport.js";
  import { applyImageReader, planImageReader, type ImageReaderPlan } from "./generated/docbank.js";
  import { errorText } from "./settingsOptions.js";

  let {
    session,
    onauthfailure,
    pollMs = 5000,
  }: {
    session: string;
    onauthfailure: (cause: unknown) => void;
    /** How often to re-read while the reader hasn't been checked yet. */
    pollMs?: number;
  } = $props();

  // The daemon checks the reader on its own pass, so a few reads after Turn on show the result.
  const maxRereads = 6;

  let plan = $state.raw<ImageReaderPlan>();
  let loading = $state(true);
  let readError = $state("");
  let error = $state("");
  let busy = $state(false);
  let rereads = 0;
  let controller = new AbortController();
  let timer: ReturnType<typeof setTimeout> | undefined;

  const managed = $derived(!!plan?.manager);
  const readerState = $derived(plan?.reader_state ?? "unprobed");
  const chipTone = $derived(
    readerState === "ready" ? "success" : readerState === "unavailable" ? "warning" : "neutral",
  );

  function failure(cause: unknown) {
    if (cause instanceof APIError && cause.status === 401) onauthfailure(cause);
    return errorText(cause);
  }

  async function read(quiet = false) {
    const signal = controller.signal;
    clearTimeout(timer);
    if (!quiet) {
      loading = true;
      readError = "";
    }
    try {
      const next = await planImageReader({ session, signal });
      if (signal.aborted) return;
      plan = next;
      readError = "";
    } catch (cause) {
      if (signal.aborted) return;
      if (!quiet) readError = failure(cause);
    } finally {
      if (!signal.aborted) loading = false;
    }
    if (!signal.aborted && plan?.enabled && readerState === "unprobed" && rereads++ < maxRereads) {
      timer = setTimeout(() => void read(true), pollMs);
    }
  }

  async function turnOn() {
    if (!plan || busy) return;
    busy = true;
    error = "";
    const signal = controller.signal;
    try {
      await applyImageReader(
        { plan_fingerprint: plan.fingerprint, consent: true },
        { session, signal },
      );
      if (signal.aborted) return;
      rereads = 0;
      await read(true);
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
      clearTimeout(timer);
    };
  });
</script>

<SettingsSection title="Photo descriptions">
  <div class="reader">
    {#if loading && !plan}
      <p class="loading"><Spinner size={16} /> Reading photo description settings…</p>
    {:else if plan && !managed}
      <p>{plan.own_reader ? "Uses the reader in config.toml." : "No image reader is set."}</p>
    {:else if plan}
      <div class="line">
        {#if plan.enabled}
          <Chip size="sm" uppercase={false} dot class="on" tone={chipTone}>On</Chip>
        {/if}
        <span>Set in {plan.manager} · {plan.provider} · {plan.model}</span>
        {#if !plan.enabled}
          <Button size="sm" tone="info" surface="soft" disabled={busy} onclick={turnOn}
            >Turn on</Button
          >
        {/if}
      </div>
      {#if plan.enabled && readerState === "unavailable"}
        <p class="note">Docbank can't reach {plan.provider} right now.</p>
      {/if}
      {#if !plan.enabled}
        <p class="note">
          Turning this on sends photos already in your vault, and new ones, to {plan.provider} as
          <span class="nowrap">512-pixel</span> copies.
        </p>
      {/if}
      {#if plan.own_reader}
        <p class="note">
          config.toml also sets a reader. While it has your consent and answers, it describes new
          photos first; otherwise this one does. This one can also help with photos that reader
          isn't taking.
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
