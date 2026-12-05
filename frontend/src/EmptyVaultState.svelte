<script lang="ts">
  import ArrowUpRightIcon from "@lucide/svelte/icons/arrow-up-right";
  import FileUpIcon from "@lucide/svelte/icons/file-up";
  import FolderIcon from "@lucide/svelte/icons/folder";
  import FolderSyncIcon from "@lucide/svelte/icons/folder-sync";
  import FolderUpIcon from "@lucide/svelte/icons/folder-up";
  import MailIcon from "@lucide/svelte/icons/mail";
  import { Button, Card, CopyButton, EmptyState, overlayScrollbars } from "@kenn-io/kit-ui";
  import type { AddChoice } from "./DocumentAddMenu.svelte";

  const AGENT_PROMPT =
    "Set up Docbank on this machine: connect MCP with `docbank agent setup`, ask me which folders or files to archive, then import them with `docbank document add` or configure watched folders.";

  const DOC_LINKS = [
    { label: "Documentation", href: "https://docbank.ai/docs/" },
    { label: "Importing", href: "https://docbank.ai/docs/usage/importing/" },
    { label: "Docbank for agents", href: "https://docbank.ai/docs/agents/" },
  ] as const;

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

  function choose(choice: AddChoice) {
    if (uploadDisabledReason) return;
    onselect(choice);
  }
</script>

<div class="empty-vault" {@attach overlayScrollbars({ axis: "y" })}>
  <div class="empty-vault-inner">
    <EmptyState title="No documents yet" class="empty-vault-hero">
      {#snippet icon()}
        <FolderIcon size="24" />
      {/snippet}
      <Button
        size="sm"
        tone="info"
        surface="solid"
        disabled={!!uploadDisabledReason}
        title={uploadDisabledReason || undefined}
        onclick={() => choose("files")}
      >
        <FileUpIcon size="14" aria-hidden="true" />
        Upload files
      </Button>
      <Button
        size="sm"
        disabled={!!uploadDisabledReason}
        title={uploadDisabledReason || undefined}
        onclick={() => choose("folder")}
      >
        <FolderUpIcon size="14" aria-hidden="true" />
        Upload folder
      </Button>
      <Button size="sm" onclick={onwatchfolder}>
        <FolderSyncIcon size="14" aria-hidden="true" />
        Watch a folder
      </Button>
      <Button
        size="sm"
        disabled={!!uploadDisabledReason}
        title={uploadDisabledReason || undefined}
        onclick={() => choose("mailbox")}
      >
        <MailIcon size="14" aria-hidden="true" />
        Import mailbox
      </Button>
    </EmptyState>

    <Card level="inset" padding="md" title="Prompt for a coding agent">
      {#snippet actions()}
        <CopyButton text={AGENT_PROMPT} ariaLabel="Copy prompt" title="Copy prompt" />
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
    width: min(100%, 580px);
    margin: auto 0;
  }

  .empty-vault-inner :global(.empty-vault-hero) {
    margin: 0;
    padding: 0;
  }

  .empty-vault-inner :global(.empty-vault-hero .kit-empty-state__actions) {
    gap: var(--space-3);
    margin-top: var(--space-5);
  }

  .prompt-text {
    margin: 0;
    color: var(--text-secondary);
    font-size: var(--font-size-sm);
    line-height: 1.6;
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
