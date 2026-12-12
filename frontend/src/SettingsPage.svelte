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
  import { APIError } from "./api-transport.js";
  import SettingsBackups from "./SettingsBackups.svelte";
  import SettingsDefaults from "./SettingsDefaults.svelte";
  import SettingsWatchedFolders from "./SettingsWatchedFolders.svelte";
  import SettingsProtectedFolders from "./SettingsProtectedFolders.svelte";
  import {
    errorText,
    type SearchByMeaningSetup,
    type SettingsSectionID,
    type TagChoices,
  } from "./settingsOptions.js";

  let {
    section = $bindable(),
    session,
    tags,
    searchByMeaning,
    onauthfailure,
    onreadsearchbymeaning,
    onturnonsearchbymeaning,
  }: {
    /** The App owns the selection, so a link into Settings can change it. */
    section: SettingsSectionID;
    session: string;
    tags: TagChoices;
    searchByMeaning: SearchByMeaningSetup;
    onauthfailure: (cause: unknown) => void;
    onreadsearchbymeaning: () => () => void;
    onturnonsearchbymeaning: () => void | Promise<void>;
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
  const meaningRow = $derived(rowState(meaning, searchByMeaning.pending));
  const meaningLabels = $derived(
    meaning?.restart_required
      ? { name: "", on: "Restart required" }
      : {
          name: "",
          keepsIndex: "",
          ...(meaning?.server && { on: `On · ${meaning.server}` }),
          ...(meaning?.smaller_model && {
            ollama: "On",
            rebuild:
              "A smaller built-in model is ready. Switching rebuilds the index; keyword search works meanwhile.",
            useBuiltIn: "Switch",
          }),
          ...(meaning?.building && {
            turningOn: "Rebuilding",
            ollama: "Rebuild needs attention",
          }),
        },
  );
  let restarting = $state(false);
  let restartError = $state("");
  let restartStarted = $state(false);
  let restartTimedOut = $state(false);
  // Set when the server only restarts for the computer running Docbank.
  let restartHint = $state("");
  // A host app that embeds Docbank brings its view back after a restart, so no window opens.
  const embedded =
    (globalThis as { __KENN_EMBEDDED_KENN_LINKS__?: unknown }).__KENN_EMBEDDED_KENN_LINKS__ ===
    true;
  let watchRefresh = $state(0);

  $effect(() => {
    if (section === "search-by-meaning") return untrack(onreadsearchbymeaning);
  });

  // A rebuild reports failed documents as it runs, so an open section keeps reading.
  $effect(() => {
    if (section !== "search-by-meaning" || !meaning?.building) return;
    const timer = setInterval(() => untrack(onreadsearchbymeaning), 5_000);
    return () => clearInterval(timer);
  });

  $effect(() => {
    if (!restartStarted) return;
    const timer = setTimeout(() => (restartTimedOut = true), 15_000);
    return () => clearTimeout(timer);
  });

  // Switching models is one action: save the choice, then restart so the new index builds.
  async function switchModel(): Promise<void> {
    await onturnonsearchbymeaning();
    if (searchByMeaning.status?.restart_required && !searchByMeaning.error) await restart();
  }

  // The kit has no failure state, so a stalled rebuild uses its settled row, which has no spinner.
  // The failures render below it, since each filename needs its own element.
  function rebuildState(status: generated.LocalTextStatus): SearchByMeaningState {
    const stalled = status.failed_documents?.length || status.failed_documents_incomplete;
    return stalled ? { kind: "ollama" } : { kind: "indexing", done: 0, total: 0 };
  }

  function activeState(status: generated.LocalTextStatus): SearchByMeaningState {
    if (status.building) return rebuildState(status);
    return status.provider === "ollama" ? { kind: "ollama" } : { kind: "on" };
  }

  function rowState(
    status: generated.LocalTextStatus | undefined,
    pending: boolean,
  ): SearchByMeaningState | undefined {
    if (pending) return { kind: "downloading", doneBytes: 0, totalBytes: 0 };
    if (!status) return undefined;
    if (status.restart_required) return { kind: "on" };
    if (status.smaller_model) return { kind: "ollama-other", itemCount: 0, rebuildMs: 0 };
    if (status.active) return activeState(status);
    return status.download_bytes > 0
      ? { kind: "off", downloadBytes: status.download_bytes }
      : { kind: "downloaded" };
  }

  async function restart(): Promise<void> {
    restarting = true;
    restartError = "";
    restartHint = "";
    try {
      await generated.restartForSettings({ open_window: !embedded }, { session });
      restartStarted = true;
    } catch (cause) {
      if (cause instanceof APIError && cause.status === 401) onauthfailure(cause);
      else if (cause instanceof APIError && cause.code === "restart_not_required") {
        onreadsearchbymeaning();
        watchRefresh++;
      } else if (cause instanceof APIError && cause.code === "loopback_only")
        restartHint = errorText(cause);
      else restartError = errorText(cause);
    } finally {
      restarting = false;
    }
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
        <SettingsWatchedFolders
          {session}
          {tags}
          {onauthfailure}
          {restarting}
          {restartStarted}
          {restartTimedOut}
          {embedded}
          {watchRefresh}
          onrestart={restart}
        />
        {#if restartHint}<p class="hint" role="status">{restartHint}</p>{/if}
        {#if restartError}<p class="error" role="alert">{restartError}</p>{/if}
      {:else if id === "protected-folders"}
        <SettingsProtectedFolders {session} {onauthfailure} />
      {:else}
        {#key `${id}:${watchRefresh}`}<SettingsDefaults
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
        <div
          class="row"
          class:restart={meaning?.restart_required}
          class:smaller={meaning?.smaller_model}
          class:building={meaning?.building}
        >
          <SearchByMeaningRow
            state={meaningRow}
            itemNoun="documents"
            labels={meaningLabels}
            readonly={meaningRow.kind === "ollama"}
            onturnon={onturnonsearchbymeaning}
            onusebuiltin={switchModel}
          />
          {#if meaning?.building && meaningRow.kind === "ollama"}
            {@render failures(
              meaning.failed_documents ?? [],
              !!meaning.failed_documents_incomplete,
            )}
          {/if}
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
      {#if meaning?.restart_required}{@render restartControl()}{/if}
    </div>
  </SettingsSection>
{/snippet}

{#snippet failures(names: string[], incomplete: boolean)}
  <p class="failures">
    Couldn't index {#each names as name, i}{i ? ", " : ""}<span class="name">{name}</span
      >{/each}{#if incomplete}{names.length ? ", and others" : "some documents"}{/if}. Keyword
    search works meanwhile.
  </p>
{/snippet}

{#snippet restartControl()}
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
  {#if restartTimedOut && embedded}
    <p class="error" role="alert">Docbank is taking longer than usual to restart.</p>
  {:else if restartTimedOut}
    <p class="error" role="alert">
      If a new window didn't open, open Docbank from Kenn or run <code>docbank web</code>.
    </p>
  {:else if restartStarted}
    <p class="status" role="status">
      {embedded ? "Docbank is restarting" : "Continuing in a new window"}
    </p>
  {/if}
  {#if restartError}
    <p class="error" role="alert">{restartError}</p>
  {/if}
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

  /* A long filename wraps in the panel instead of widening the row past it. */
  .row :global(.kit-search-by-meaning__line) {
    min-inline-size: 0;
    overflow-wrap: anywhere;
  }

  /* A name that fits on a line stays whole; one wider than the card breaks inside it. */
  .failures {
    margin: var(--space-3) 0 0;
    font-size: var(--font-size-xs);
    color: var(--text-muted);
    line-height: 1.45;
  }

  .name {
    display: inline-block;
    max-inline-size: 100%;
    overflow-wrap: anywhere;
  }

  .row :global(.kit-search-by-meaning__name) {
    display: none;
  }

  .building :global(.kit-search-by-meaning) {
    grid-template-columns: max-content minmax(0, 1fr);
  }

  .smaller :global(.kit-search-by-meaning) {
    width: 100%;
    grid-template-columns: max-content minmax(0, 1fr);
  }

  .smaller :global(.kit-search-by-meaning__warning) {
    text-wrap: balance;
  }

  .row :global(.kit-search-by-meaning__action) {
    grid-column: 2;
    grid-row: 1;
  }

  /* A pending restart is an action still owed, not a healthy state. */
  .restart :global(.kit-chip--tone-success),
  .building :global(.kit-chip--tone-success) {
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
