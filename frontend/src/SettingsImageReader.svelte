<script lang="ts">
  import { onMount } from "svelte";
  import { Button, Chip, SettingsSection, Spinner } from "@kenn-io/kit-ui";
  import { APIError } from "./api-transport.js";
  import {
    applyImageReader,
    applyPDFReader,
    planImageReader,
    planPDFReader,
    type ImageReaderPlan,
  } from "./generated/docbank.js";
  import { errorText } from "./settingsOptions.js";

  let { session, onauthfailure }: { session: string; onauthfailure: (cause: unknown) => void } =
    $props();

  let controller = new AbortController();

  function failure(cause: unknown) {
    if (cause instanceof APIError && cause.status === 401) onauthfailure(cause);
    return errorText(cause);
  }

  // Each row reads, and turns on, its own plan; turning one on never touches the other.
  function row(
    planner: (options: { session: string; signal: AbortSignal }) => Promise<ImageReaderPlan>,
    applier: (
      body: { plan_fingerprint: string; consent: boolean },
      options: { session: string; signal: AbortSignal },
    ) => Promise<ImageReaderPlan>,
  ) {
    let plan = $state.raw<ImageReaderPlan>();
    let loading = $state(true);
    let readError = $state("");
    let error = $state("");
    let busy = $state(false);

    const self = {
      get plan() {
        return plan;
      },
      get loading() {
        return loading;
      },
      get readError() {
        return readError;
      },
      get error() {
        return error;
      },
      get busy() {
        return busy;
      },
      async read() {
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
      },
      async turnOn() {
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
          if (cause instanceof APIError && cause.code === "processing_plan_changed")
            await self.read();
          else error = failure(cause);
        } finally {
          busy = false;
        }
      },
    };
    return self;
  }

  const photos = row(planImageReader, applyImageReader);
  const pdfs = row(planPDFReader, applyPDFReader);

  const managed = $derived(!!photos.plan?.manager);
  // A reader the person set up has no manager, only a provider.
  const pdfReader = $derived(!!pdfs.plan?.provider);

  onMount(() => {
    controller = new AbortController();
    void photos.read();
    void pdfs.read();
    return () => {
      controller.abort();
    };
  });
</script>

<SettingsSection title="Photo descriptions">
  <div class="reader">
    {#if photos.loading && !photos.plan}
      <p class="loading"><Spinner size={16} /> Reading photo description settings…</p>
    {:else if photos.plan && !managed}
      <p>
        No app-managed photo reader is available. If an app set one up, the Docbank log says why it
        isn't used.
      </p>
    {:else if photos.plan}
      <div class="line">
        {#if photos.plan.enabled}
          <Chip size="sm" uppercase={false} dot class="on" tone="success">On</Chip>
        {/if}
        <span>Set in {photos.plan.manager} · {photos.plan.provider} · {photos.plan.model}</span>
        {#if !photos.plan.enabled}
          <Button
            size="sm"
            tone="info"
            surface="soft"
            disabled={photos.busy}
            onclick={photos.turnOn}>Turn on</Button
          >
        {/if}
      </div>
      {#if !photos.plan.enabled}
        <p class="note">
          Turning this on sends photos already in your vault, and new ones, to {photos.plan
            .provider} as <span class="nowrap">512-pixel</span> copies.
        </p>
      {/if}
    {/if}
    {#if photos.error}
      <p class="error" role="alert">{photos.error}</p>
    {/if}
    {#if photos.readError}
      <p class="error" role="alert">{photos.readError}</p>
      <Button size="sm" onclick={() => void photos.read()}>Try again</Button>
    {/if}

    {#if pdfReader && pdfs.plan}
      <div class="line">
        <span>Scanned PDFs</span>
        {#if pdfs.plan.enabled}
          <Chip size="sm" uppercase={false} dot class="on" tone="success">On</Chip>
        {:else}
          <Button size="sm" tone="info" surface="soft" disabled={pdfs.busy} onclick={pdfs.turnOn}
            >Turn on</Button
          >
        {/if}
      </div>
      {#if !pdfs.plan.enabled}
        <p class="note">
          Turning this on sends the pages without text among the first 20 of each scanned PDF,
          including ones already in your vault, to {pdfs.plan.provider} as images.
        </p>
      {/if}
    {/if}
    {#if pdfs.error}
      <p class="error" role="alert">{pdfs.error}</p>
    {/if}
    {#if pdfs.readError}
      <p class="error" role="alert">{pdfs.readError}</p>
      <Button size="sm" onclick={() => void pdfs.read()}>Try again</Button>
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
