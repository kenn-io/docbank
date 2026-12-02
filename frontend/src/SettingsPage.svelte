<script lang="ts">
  import { untrack } from "svelte";
  import {
    Button,
    SearchByMeaningRow,
    SettingsLayout,
    SettingsSection,
    Spinner,
    type SearchByMeaningState,
    type SettingsCategory,
  } from "@kenn-io/kit-ui";
  import ArchiveIcon from "@lucide/svelte/icons/archive";
  import CalendarIcon from "@lucide/svelte/icons/calendar";
  import ImageIcon from "@lucide/svelte/icons/image";
  import ScanSearchIcon from "@lucide/svelte/icons/scan-search";
  import ShieldCheckIcon from "@lucide/svelte/icons/shield-check";
  import * as generated from "./generated/docbank.js";
  import { APIError } from "./api-transport.js";
  import SettingsBackups from "./SettingsBackups.svelte";
  import SettingsDefaults from "./SettingsDefaults.svelte";
  import SettingsProtectedFolders from "./SettingsProtectedFolders.svelte";
  import {
    errorText,
    settingsSections,
    type SearchByMeaningSetup,
    type SettingsSectionID,
  } from "./settingsOptions.js";

  let {
    session,
    searchByMeaning,
    onauthfailure,
    onreadsearchbymeaning,
    onturnonsearchbymeaning,
  }: {
    session: string;
    searchByMeaning: SearchByMeaningSetup;
    onauthfailure: (cause: unknown) => void;
    onreadsearchbymeaning: () => () => void;
    onturnonsearchbymeaning: () => void;
  } = $props();

  const categories: SettingsCategory[] = [
    { id: "backups", label: "Backups", icon: ArchiveIcon },
    { id: "date-search", label: "Date search", icon: CalendarIcon },
    { id: "photos", label: "Photos", icon: ImageIcon },
    { id: "search-by-meaning", label: "Search by meaning", icon: ScanSearchIcon },
    { id: "protected-folders", label: "Protected folders", icon: ShieldCheckIcon },
  ];
  const fromHash = () => {
    const id = location.hash.slice(1).replace(/=$/, "");
    return settingsSections.includes(id as SettingsSectionID) ? id : "backups";
  };
  let active = $state(fromHash());
  $effect(() => {
    if (location.hash !== `#${active}`)
      history.replaceState(history.state, "", `${location.pathname}${location.search}#${active}`);
  });

  // The selected category past the narrow strip's edge scrolls into view.
  let page = $state<HTMLDivElement>();
  $effect(() => {
    void active;
    page
      ?.querySelector(`[aria-current="true"]`)
      ?.scrollIntoView({ block: "nearest", inline: "nearest" });
  });

  // A scrolled strip fades its start edge too, so a cut label reads as more to scroll.
  let navScrolled = $state(false);
  $effect(() => {
    const nav = page?.querySelector<HTMLElement>(".kit-settings__nav");
    if (!nav) return;
    const update = () => (navScrolled = nav.scrollLeft > 0);
    update();
    nav.addEventListener("scroll", update, { passive: true });
    return () => nav.removeEventListener("scroll", update);
  });

  const meaning = $derived(searchByMeaning.status);
  const meaningRow = $derived(rowState(meaning, searchByMeaning.pending));
  let restarting = $state(false);
  let restartError = $state("");
  let restartStarted = $state(false);
  // Set when the server only restarts for the computer running Docbank.
  let restartHint = $state("");

  $effect(() => {
    if (active === "search-by-meaning") return untrack(onreadsearchbymeaning);
  });

  function rowState(
    status: generated.LocalTextStatus | undefined,
    pending: boolean,
  ): SearchByMeaningState | undefined {
    if (pending) return { kind: "downloading", doneBytes: 0, totalBytes: 0 };
    if (!status) return undefined;
    if (status.restart_required) return { kind: "on" };
    if (status.active) return status.provider === "ollama" ? { kind: "ollama" } : { kind: "on" };
    return status.download_bytes > 0
      ? { kind: "off", downloadBytes: status.download_bytes }
      : { kind: "downloaded" };
  }

  async function restart(): Promise<void> {
    restarting = true;
    restartError = "";
    restartHint = "";
    restartStarted = false;
    try {
      await generated.restartForSettings({ session });
      restartStarted = true;
    } catch (cause) {
      if (cause instanceof APIError && cause.status === 401) onauthfailure(cause);
      else if (cause instanceof APIError && cause.code === "restart_not_required")
        onreadsearchbymeaning();
      else if (cause instanceof APIError && cause.code === "loopback_only")
        restartHint = errorText(cause);
      else restartError = errorText(cause);
    } finally {
      restarting = false;
    }
  }
</script>

<div class="settings-page" class:nav-scrolled={navScrolled} bind:this={page}>
  <SettingsLayout {categories} bind:active>
    {#snippet panel(id)}
      {#if id === "backups"}
        <SettingsBackups {session} {onauthfailure} />
      {:else if id === "search-by-meaning"}
        {@render searchByMeaningSection()}
      {:else if id === "protected-folders"}
        <SettingsProtectedFolders {session} {onauthfailure} />
      {:else}
        {#key id}<SettingsDefaults
            section={id === "photos" ? "photos" : "date-search"}
            {session}
            {onauthfailure}
          />{/key}
      {/if}
    {/snippet}
  </SettingsLayout>
</div>

{#snippet searchByMeaningSection()}
  <SettingsSection title="Search by meaning">
    <div class="meaning">
      {#if meaningRow}
        <div class="row" class:restart={meaning?.restart_required}>
          <SearchByMeaningRow
            state={meaningRow}
            itemNoun="documents"
            labels={meaning?.restart_required
              ? { name: "", on: "Restart required" }
              : { name: "", keepsIndex: "" }}
            readonly={meaningRow.kind === "ollama"}
            onturnon={onturnonsearchbymeaning}
            onusebuiltin={() => {}}
          />
        </div>
      {:else if !searchByMeaning.readError}
        <p class="loading"><Spinner size={16} /> Reading search status…</p>
      {/if}
      {#if searchByMeaning.error}
        <p class="error" role="alert">{searchByMeaning.error}</p>
      {/if}
      {#if searchByMeaning.readError}
        <p class="error" role="alert">{searchByMeaning.readError}</p>
        <Button size="sm" onclick={() => onreadsearchbymeaning()}>Try again</Button>
      {/if}
      {#if meaning?.restart_required}
        {#if restartHint}
          <p class="hint" role="status">
            {#each restartHint.split("docbank daemon restart") as part, i}{#if i}<code
                  >docbank daemon restart</code
                >{/if}{part}{/each}
          </p>
        {:else}
          <Button
            tone="info"
            surface="soft"
            busy={restarting}
            busyLabel="Restarting"
            disabled={restartStarted}
            onclick={() => void restart()}>Restart Docbank</Button
          >
        {/if}
        {#if restartStarted}
          <p class="status" role="status">Continuing in a new window</p>
        {/if}
        {#if restartError}
          <p class="error" role="alert">{restartError}</p>
        {/if}
      {/if}
    </div>
  </SettingsSection>
{/snippet}

<style>
  .settings-page {
    display: flex;
    height: 100%;
    min-height: 0;
  }

  .meaning {
    display: grid;
    justify-items: start;
    gap: var(--space-4);
    font-size: var(--font-size-sm);
  }

  .row {
    justify-self: stretch;
  }

  /* The section title names the setting, so the row leads with its state. */
  .row :global(.kit-search-by-meaning) {
    grid-template-columns: max-content max-content;
    justify-content: start;
    align-items: baseline;
    column-gap: var(--space-6);
  }

  .row :global(.kit-search-by-meaning__name) {
    display: none;
  }

  .row :global(.kit-search-by-meaning__action) {
    grid-column: 2;
    grid-row: 1;
  }

  /* A pending restart is an action still owed, not a healthy state. */
  .restart :global(.kit-chip--tone-success) {
    background: color-mix(in srgb, var(--accent-amber) 15%, transparent);
    color: color-mix(in srgb, var(--accent-amber) 65%, var(--text-primary));
  }

  .row :global(.kit-chip--tone-muted) {
    color: var(--text-secondary);
  }

  @media (max-width: 760px) {
    /* Keep the heading on its own row so only the categories scroll. */
    .settings-page :global(.kit-settings__sidebar) {
      flex-direction: column;
      align-items: stretch;
      gap: var(--space-3);
      overflow-x: hidden;
    }

    /* The strip runs to the sidebar's edges and fades out at both ends, so a
       label cut by either edge dissolves instead of stopping short. Each fade is
       wide enough that a cut category visibly trails off, and the scroll padding
       keeps a selected category clear of both. Nothing shows in the outer gutter,
       so a sliver of a cut letter can't sit alone at either edge. Unscrolled,
       the start fade only covers the padding, so the first label shows whole. */
    .settings-page :global(.kit-settings__nav) {
      --fade: calc(2 * var(--space-8));
      --fade-start: var(--space-5);
      gap: var(--space-1);
      margin-inline: calc(-1 * var(--space-5));
      padding-inline: var(--space-5) var(--fade);
      scroll-padding-inline: var(--fade);
      overflow-x: auto;
      scrollbar-width: none;
      mask-image: linear-gradient(
        to right,
        transparent var(--space-5),
        #000 var(--fade-start),
        #000 calc(100% - var(--fade)),
        transparent calc(100% - var(--space-5))
      );
    }

    .nav-scrolled :global(.kit-settings__nav) {
      --fade-start: var(--fade);
    }

    .settings-page :global(.kit-settings__nav-item) {
      padding-inline: var(--space-3);
    }

    .settings-page :global(.kit-settings__nav::-webkit-scrollbar) {
      display: none;
    }
  }

  p {
    margin: 0;
    max-width: 72ch;
    color: var(--text-primary);
  }

  .loading {
    display: flex;
    align-items: center;
    gap: var(--space-3);
    color: var(--text-secondary);
  }

  .status {
    color: var(--text-secondary);
  }

  .error {
    color: var(--accent-red);
  }

  .hint {
    color: var(--text-secondary);
    line-height: 1.6;
  }

  .hint code {
    padding: 0.1em 0.4em;
    border-radius: var(--radius-sm);
    background: var(--bg-surface-hover);
    font-size: 0.85em;
    white-space: nowrap;
  }
</style>
