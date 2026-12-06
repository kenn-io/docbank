<script lang="ts">
  import { onDestroy } from "svelte";
  import ArrowUpRightIcon from "@lucide/svelte/icons/arrow-up-right";
  import CheckIcon from "@lucide/svelte/icons/check";
  import CopyIcon from "@lucide/svelte/icons/copy";
  import FileUpIcon from "@lucide/svelte/icons/file-up";
  import FolderIcon from "@lucide/svelte/icons/folder";
  import FolderSyncIcon from "@lucide/svelte/icons/folder-sync";
  import FolderUpIcon from "@lucide/svelte/icons/folder-up";
  import MailIcon from "@lucide/svelte/icons/mail";
  import {
    Button,
    Card,
    CopyButton,
    EmptyState,
    copyToClipboard,
    overlayScrollbars,
  } from "@kenn-io/kit-ui";
  import type { AddChoice } from "./DocumentAddMenu.svelte";

  const CLI_COMMAND = "docbank document add /path/to/folder --dest /archive";

  const AGENT_PROMPT =
    "Help me get started with Docbank. Read https://docbank.ai/llms.txt, run `docbank agent setup` to connect MCP, and help me import my first folder of documents.";

  const DOC_LINKS = [
    { label: "Quickstart", href: "https://docbank.ai/docs/quickstart/" },
    { label: "Importing", href: "https://docbank.ai/docs/usage/importing/" },
    { label: "Processing & OCR", href: "https://docbank.ai/docs/usage/document-processing/" },
    { label: "Agents & MCP", href: "https://docbank.ai/docs/agents/" },
  ] as const;

  const IMPORTS = [
    { choice: "files", label: "Upload files", icon: FileUpIcon },
    { choice: "folder", label: "Upload folder", icon: FolderUpIcon },
    { choice: "mailbox", label: "Import mailbox", icon: MailIcon },
  ] as const satisfies ReadonlyArray<{ choice: AddChoice; label: string; icon: unknown }>;

  let {
    uploadDisabledReason = "",
    onselect,
    onwatchfolder,
  }: {
    uploadDisabledReason?: string;
    onselect: (choice: AddChoice) => void;
    onwatchfolder: () => void;
  } = $props();

  const promptParts = AGENT_PROMPT.split("`");

  let promptFeedback = $state<"" | "Copied" | "Couldn't copy">("");
  let promptFeedbackTimer: ReturnType<typeof setTimeout> | undefined;
  let destroyed = false;

  onDestroy(() => {
    destroyed = true;
    clearTimeout(promptFeedbackTimer);
  });

  async function copyPrompt() {
    const copied = await copyToClipboard(AGENT_PROMPT);
    if (destroyed) return;
    promptFeedback = copied ? "Copied" : "Couldn't copy";
    clearTimeout(promptFeedbackTimer);
    promptFeedbackTimer = setTimeout(() => (promptFeedback = ""), 1500);
  }

  function choose(choice: AddChoice) {
    if (uploadDisabledReason) return;
    onselect(choice);
  }
</script>

<div class="empty-vault" {@attach overlayScrollbars({ axis: "y" })}>
  <div class="empty-vault-inner">
    <EmptyState
      title="No documents yet"
      description="Docbank keeps PDFs, images, email, and folders in a searchable archive you control. OCR and agent access are optional."
      class="empty-vault-hero"
    >
      {#snippet icon()}
        <FolderIcon size="24" />
      {/snippet}
      {#each IMPORTS as item, index (item.choice)}
        <Button
          size="sm"
          tone={index === 0 ? "info" : undefined}
          surface={index === 0 ? "solid" : undefined}
          disabled={!!uploadDisabledReason}
          title={uploadDisabledReason || undefined}
          onclick={() => choose(item.choice)}
        >
          <item.icon size="14" aria-hidden="true" />
          {item.label}
        </Button>
      {/each}
      <Button size="sm" onclick={onwatchfolder}>
        <FolderSyncIcon size="14" aria-hidden="true" />
        Watch a folder
      </Button>
    </EmptyState>

    <Card level="inset" padding="md" title="From a terminal">
      {#snippet actions()}
        <CopyButton text={CLI_COMMAND} ariaLabel="Copy command" title="Copy command" />
      {/snippet}
      <!-- Wrap only between arguments so a narrow window never splits a flag like --dest. -->
      <code class="command"
        >{#each CLI_COMMAND.split(" ") as arg, index (index)}{#if index > 0}{" "}{/if}<span
            >{arg}</span
          >{/each}</code
      >
    </Card>

    <Card level="inset" padding="md" title="Set up with your coding agent">
      {#snippet actions()}
        <Button size="sm" onclick={copyPrompt}>
          {#if promptFeedback === "Copied"}
            <CheckIcon size="14" aria-hidden="true" />
          {:else}
            <CopyIcon size="14" aria-hidden="true" />
          {/if}
          {promptFeedback || "Copy prompt"}
        </Button>
        <span class="kit-sr-only" role="status">{promptFeedback}</span>
      {/snippet}
      <p class="prompt-text">
        {#each promptParts as part, index (index)}{#if index % 2 === 1}<code>{part}</code
            >{:else}{part}{/if}{/each}
      </p>
    </Card>

    <nav class="docs-links" aria-label="Documentation">
      {#each DOC_LINKS as link (link.href)}
        <a href={link.href} target="_blank" rel="noreferrer">
          {link.label}
          <ArrowUpRightIcon size="13" aria-hidden="true" />
        </a>
      {/each}
    </nav>
  </div>
</div>

<style>
  .empty-vault {
    display: flex;
    flex: 1;
    flex-direction: column;
    align-items: center;
    min-height: 0;
    overflow-y: auto;
    padding: var(--space-8) var(--space-6) calc(var(--space-8) + var(--space-7));
  }

  .empty-vault-inner {
    display: flex;
    flex-direction: column;
    gap: var(--space-6);
    width: min(100%, 720px);
    margin: auto 0;
  }

  .empty-vault-inner :global(.empty-vault-hero) {
    margin: 0;
    padding: 0;
  }

  .empty-vault-inner :global(.empty-vault-hero .kit-empty-state__description) {
    max-width: 52ch;
  }

  .empty-vault-inner :global(.empty-vault-hero .kit-empty-state__actions) {
    flex-wrap: wrap;
    justify-content: center;
    gap: var(--space-2);
    margin-top: var(--space-5);
  }

  .command {
    display: block;
    color: var(--text-primary);
    font-size: var(--font-size-sm);
  }

  .command span {
    white-space: nowrap;
  }

  .prompt-text {
    margin: 0;
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
    line-height: 1.6;
    overflow-wrap: anywhere;
  }

  .prompt-text code {
    padding: 0.1em 0.4em;
    border-radius: var(--radius-sm);
    background: var(--bg-surface);
    color: var(--text-primary);
    font-size: 0.9em;
    white-space: nowrap;
  }

  .docs-links {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: center;
    gap: var(--space-3) var(--space-6);
    font-size: var(--font-size-sm);
  }

  .docs-links a {
    display: inline-flex;
    align-items: center;
    gap: var(--space-1);
    color: var(--text-secondary);
    text-decoration: none;
    white-space: nowrap;
  }

  .docs-links a:hover {
    color: var(--accent-blue);
  }
</style>
