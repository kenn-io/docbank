<script lang="ts">
  import { onMount, onDestroy } from "svelte";
  import { Button, SelectDropdown } from "@kenn-io/kit-ui";
  import { APIError } from "./api-transport.js";
  import { emailPDFRuntime, type Node, type ContentVersion } from "./generated/docbank.js";
  import { retainedEmailPDFs, renderEmailPDF, type EmailPDFReceipt } from "./email-pdf.js";
  import { offerPreparedDownload, prepareEmailPDFDownload } from "./download.js";

  let {
    session,
    node,
    version,
    onauthfailure,
  }: {
    session: string;
    node: Node;
    version: ContentVersion;
    onauthfailure: (cause: unknown) => void;
  } = $props();
  let paper = $state("A4");
  let busy = $state(false);
  let message = $state("");
  let receipts = $state<EmailPDFReceipt[]>([]);
  let renderable = $state(false);
  let checking = $state(false);
  let checkError = $state("");
  const controller = new AbortController();
  // Without a renderer there's no paper to choose, so every saved PDF is listed.
  const selected = $derived(
    renderable ? receipts.filter((r) => r.binding.recipe.paper === paper) : receipts,
  );
  onDestroy(() => controller.abort());
  onMount(() => {
    void retainedEmailPDFs(session, version.id, controller.signal)
      .then((found) => {
        receipts = found;
      })
      .catch(report);
    void checkRuntime();
  });
  async function checkRuntime(): Promise<void> {
    checking = true;
    try {
      renderable = (await emailPDFRuntime({ session, signal: controller.signal })).configured;
      checkError = "";
    } catch (cause) {
      checkError = failure(cause);
    } finally {
      checking = false;
    }
  }
  /** The message to show, or nothing when the panel closed or the session ended. */
  function failure(cause: unknown): string {
    if (controller.signal.aborted) return "";
    if (cause instanceof APIError && cause.status === 401) {
      onauthfailure(cause);
      return "";
    }
    return cause instanceof Error ? cause.message : String(cause);
  }
  function report(cause: unknown): void {
    message = failure(cause) || message;
  }
  async function download(receipt: EmailPDFReceipt): Promise<void> {
    busy = true;
    message = "Verifying complete retained PDF…";
    try {
      const ready = await prepareEmailPDFDownload(
        session,
        node,
        version,
        receipt,
        controller.signal,
        () => undefined,
      );
      offerPreparedDownload(ready);
      message = `Verified ${receipt.output.pages} pages; browser save started.`;
    } catch (cause) {
      report(cause);
    } finally {
      busy = false;
    }
  }
  async function render(): Promise<void> {
    busy = true;
    message = "Rendering this exact email version…";
    try {
      const receipt = await renderEmailPDF(session, version.id, paper, controller.signal);
      if (!receipts.some((r) => r.attachment_id === receipt.attachment_id))
        receipts = [...receipts, receipt];
      await download(receipt);
    } catch (cause) {
      report(cause);
    } finally {
      busy = false;
    }
  }
</script>

{#if renderable || receipts.length || message || checkError}
  <section aria-label="Exact email PDF" class="email-pdf">
    <strong>Email PDF</strong>
    <p>
      Complete body and quoted text, verified inline images, and attachment inventory. Original EML
      stays unchanged.
    </p>
    {#if renderable}
      <SelectDropdown
        title="PDF paper"
        value={paper}
        options={[
          { value: "A4", label: "A4 portrait" },
          { value: "Letter", label: "US Letter portrait" },
        ]}
        disabled={busy}
        onchange={(value) => {
          paper = value;
        }}
      />
    {/if}
    {#each selected as receipt (receipt.attachment_id)}
      <Button class="retained" size="sm" disabled={busy} onclick={() => void download(receipt)}>
        <span>
          Download retained PDF <span class="separator">·</span>
          <span class="facts">
            {renderable ? "" : `${receipt.binding.recipe.paper} · `}{
              receipt.output.pages
            }&nbsp;pages&nbsp;·&nbsp;{receipt.profile_fingerprint.slice(0, 8)}
          </span>
        </span>
      </Button>
    {/each}
    {#if renderable}
      <Button size="sm" disabled={busy} onclick={() => void render()}>
        Render PDF with configured recipe
      </Button>
    {/if}
    <p role="status">{message || checkError}</p>
    {#if checkError}
      <Button size="sm" disabled={checking} onclick={() => void checkRuntime()}>Retry</Button>
    {/if}
  </section>
{/if}

<style>
  .email-pdf {
    display: grid;
    grid-template-columns: minmax(0, 1fr);
    gap: 0.65rem;
    margin-top: 1rem;
  }
  /* A phone is too narrow for the saved PDF's label on one line. */
  .email-pdf :global(.kit-button__children) {
    block-size: auto;
  }
  .email-pdf :global(.kit-button__children-text) {
    white-space: normal;
  }
  @media (max-width: 640px) {
    /* The label takes two lines here. Outranks the app's small button padding. */
    .email-pdf :global(.kit-button.retained) {
      padding-block: 9px;
    }
    /* Break between the action and the PDF's details, not after a separator. */
    .separator {
      display: none;
    }
    .facts {
      display: block;
    }
  }
  /* An empty status stays announced to screen readers without taking a gap. */
  p:empty {
    position: absolute;
  }
  p {
    margin: 0;
    font-size: 0.8rem;
  }
</style>
