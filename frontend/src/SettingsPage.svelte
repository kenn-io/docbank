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
  import FolderIcon from "@lucide/svelte/icons/folder";
  import ShieldCheckIcon from "@lucide/svelte/icons/shield-check";
  import * as generated from "./generated/docbank.js";
  import type { DocbankRestart } from "./docbankRestart.svelte.js";
  import RestartDocbank from "./RestartDocbank.svelte";
  import SettingsBackups from "./SettingsBackups.svelte";
  import SettingsDefaults from "./SettingsDefaults.svelte";
  import SettingsWatchedFolders from "./SettingsWatchedFolders.svelte";
  import SettingsProtectedFolders from "./SettingsProtectedFolders.svelte";
  import {
    type SearchByMeaningSetup,
    type SettingsSectionID,
    type TagChoices,
  } from "./settingsOptions.js";

  let {
    section = $bindable(),
    session,
    tags,
    searchByMeaning,
    restart,
    onauthfailure,
    onreadsearchbymeaning,
    onturnonsearchbymeaning,
    onopenfailed,
  }: {
    /** The App owns the selection, so a link into Settings can change it. */
    section: SettingsSectionID;
    session: string;
    tags: TagChoices;
    searchByMeaning: SearchByMeaningSetup;
    restart: DocbankRestart;
    onauthfailure: (cause: unknown) => void;
    onreadsearchbymeaning: () => void;
    onturnonsearchbymeaning: () => void;
    onopenfailed: (nodeID: number) => void;
  } = $props();

  const categories: SettingsCategory[] = [
    { id: "backups", label: "Backups", icon: ArchiveIcon },
    { id: "date-search", label: "Date search", icon: CalendarIcon },
    { id: "photos", label: "Photos", icon: ImageIcon },
    { id: "search-by-meaning", label: "Search by meaning", icon: ScanSearchIcon },
    { id: "watched-folders", label: "Watched folders", icon: FolderIcon },
    { id: "protected-folders", label: "Protected folders", icon: ShieldCheckIcon },
  ];
  $effect(() => {
    if (location.hash !== `#${section}`)
      history.replaceState(history.state, "", `${location.pathname}${location.search}#${section}`);
  });

  // The selected category past the narrow strip's edge scrolls into view.
  let page = $state<HTMLDivElement>();
  $effect(() => {
    void section;
    page
      ?.querySelector(`[aria-current="true"]`)
      ?.scrollIntoView({ block: "nearest", inline: "nearest" });
  });

  // Edge state for the narrow strip's fades. A category cut by the start edge
  // fades up to its own end, so a whole category after it keeps full contrast.
  // The end fade drops once nothing follows, so the last category shows whole.
  $effect(() => {
    const nav = page?.querySelector<HTMLElement>(".kit-settings__nav");
    if (!nav) return;
    const update = () => {
      const edge = nav.getBoundingClientRect().left;
      const cut = [...nav.querySelectorAll(".kit-settings__nav-item")]
        .map((item) => item.getBoundingClientRect())
        .find((item) => item.left < edge && item.right > edge);
      if (cut) nav.style.setProperty("--fade-start", `${cut.right - edge}px`);
      else nav.style.removeProperty("--fade-start");
      if (nav.scrollLeft + nav.clientWidth >= nav.scrollWidth - 1)
        nav.style.setProperty("--fade-end", "0px");
      else nav.style.removeProperty("--fade-end");
    };
    update();
    const resize = new ResizeObserver(update);
    resize.observe(nav);
    nav.addEventListener("scroll", update, { passive: true });
    return () => {
      resize.disconnect();
      nav.removeEventListener("scroll", update);
    };
  });

  const meaning = $derived(searchByMeaning.status);
  const meaningRow = $derived(
    rowState(
      meaning,
      searchByMeaning.pending,
      searchByMeaning.reading || !!searchByMeaning.readError,
    ),
  );
  $effect(() => {
    if (section !== "search-by-meaning") return;
    untrack(onreadsearchbymeaning);
    const timer = setInterval(() => untrack(onreadsearchbymeaning), 5_000);
    return () => clearInterval(timer);
  });

  function rowState(
    status: generated.LocalTextStatus | undefined,
    pending: boolean,
    stale: boolean,
  ): SearchByMeaningState | undefined {
    if (pending) return { kind: "downloading", doneBytes: 0, totalBytes: 0 };
    if (!status) return undefined;
    if (status.restart_required) return { kind: "on" };
    // A total of 0 shows a spinner and the keyword search line without a count.
    if (status.rebuilding) return { kind: "indexing", done: 0, total: 0 };
    if (status.active) return status.provider === "ollama" ? { kind: "ollama" } : { kind: "on" };
    // A read that is running or failed can't vouch for the download size, so Turn on waits.
    if (stale) return undefined;
    return status.download_bytes > 0
      ? { kind: "off", downloadBytes: status.download_bytes }
      : { kind: "downloaded" };
  }
</script>

<div class="settings-page" bind:this={page}>
  <SettingsLayout {categories} bind:active={section}>
    {#snippet panel(id)}
      {#if id === "backups"}
        <SettingsBackups {session} {onauthfailure} />
      {:else if id === "search-by-meaning"}
        {@render searchByMeaningSection()}
      {:else if id === "watched-folders"}
        <SettingsWatchedFolders {session} {tags} {onauthfailure} {restart} />
      {:else if id === "protected-folders"}
        <SettingsProtectedFolders {session} {onauthfailure} />
      {:else}
        {#key `${id}:${restart.notRequired}`}<SettingsDefaults
            section={id === "photos" ? "photos" : "date-search"}
            {session}
            {onauthfailure}
            restart={restartControl}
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
              : {
                  name: "",
                  keepsIndex: "",
                  turningOn: meaning?.rebuilding ? "Rebuilding" : "Turning on",
                  ...(meaning?.server && { on: `On · ${meaning.server}` }),
                }}
            readonly={meaningRow.kind === "ollama"}
            onturnon={onturnonsearchbymeaning}
            onusebuiltin={() => {}}
          />
        </div>
      {:else if !searchByMeaning.readError}
        <p class="loading"><Spinner size={16} /> Reading search status…</p>
      {/if}
      {#if meaning?.failed_documents?.length}
        <div class="failed-documents" role="status">
          <p>These documents couldn't be indexed by meaning. Names and text remain searchable.</p>
          <ul>
            {#each meaning.failed_documents as doc (doc.node_id)}
              <li>
                <button type="button" onclick={() => onopenfailed(doc.node_id)}>{doc.name}</button>
              </li>
            {/each}
          </ul>
        </div>
      {/if}
      {#if searchByMeaning.error}
        <p class="error" role="alert">{searchByMeaning.error}</p>
      {/if}
      {#if searchByMeaning.readError}
        <p class="error" role="alert">{searchByMeaning.readError}</p>
        <Button size="sm" onclick={() => onreadsearchbymeaning()}>Try again</Button>
      {/if}
      {#if meaning?.restart_required}
        <RestartDocbank {restart} />
      {/if}
    </div>
  </SettingsSection>
{/snippet}

{#snippet restartControl()}
  <RestartDocbank {restart} />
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

    .settings-page :global(.kit-settings__nav) {
      gap: var(--space-1);
      overflow-x: auto;
      scrollbar-width: none;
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

  .failed-documents {
    max-width: 72ch;
    min-width: 0;
  }

  .failed-documents ul {
    margin-block: var(--space-2) 0;
    padding: 0;
    list-style: none;
  }

  .failed-documents li + li {
    margin-top: var(--space-2);
  }

  .failed-documents button {
    display: block;
    max-width: 100%;
    min-width: 0;
    padding: 0;
    border: 0;
    background: none;
    color: var(--text-primary);
    font: inherit;
    text-align: start;
    overflow-wrap: anywhere;
    text-decoration: underline;
    cursor: pointer;
  }

  .error {
    color: var(--accent-red);
  }
</style>
