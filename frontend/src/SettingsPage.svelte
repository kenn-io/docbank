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

  const meaning = $derived(searchByMeaning.status);
  const meaningRow = $derived(rowState(meaning, searchByMeaning.pending));
  let restarting = $state(false);
  let restartError = $state("");
  let restartStarted = $state(false);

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
    restartStarted = false;
    try {
      await generated.restartForSettings({ session });
      restartStarted = true;
    } catch (cause) {
      if (cause instanceof APIError && cause.status === 401) onauthfailure(cause);
      else if (cause instanceof APIError && cause.code === "restart_not_required")
        onreadsearchbymeaning();
      else restartError = errorText(cause);
    } finally {
      restarting = false;
    }
  }
</script>

<svelte:window onhashchange={() => (active = fromHash())} />

<div class="settings-page">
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
        <div class="row">
          <SearchByMeaningRow
            state={meaningRow}
            itemNoun="documents"
            labels={meaning?.restart_required ? { on: "Restart required" } : { keepsIndex: "" }}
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
        <Button
          tone="info"
          surface="soft"
          busy={restarting}
          busyLabel="Restarting"
          disabled={restartStarted}
          onclick={() => void restart()}>Restart Docbank</Button
        >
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

  .row :global(.kit-search-by-meaning) {
    grid-template-columns: minmax(9rem, 13rem) max-content max-content;
    justify-content: start;
    column-gap: var(--space-6);
  }

  .row :global(.kit-search-by-meaning__name) {
    font-size: var(--font-size-sm);
    font-weight: var(--font-weight-medium);
  }

  .row :global(.kit-search-by-meaning__line),
  .row :global(.kit-search-by-meaning__warning),
  .row :global(.kit-search-by-meaning__progress) {
    grid-column: 2 / -1;
  }

  .row :global(.kit-chip--tone-muted) {
    color: var(--text-secondary);
  }

  @media (max-width: 760px) {
    .row :global(.kit-search-by-meaning) {
      grid-template-columns: max-content max-content;
    }

    .row :global(.kit-search-by-meaning__name) {
      grid-column: 1 / -1;
    }

    .row :global(.kit-search-by-meaning__action) {
      grid-column: 2;
      grid-row: auto;
    }

    .row :global(.kit-search-by-meaning__line),
    .row :global(.kit-search-by-meaning__warning),
    .row :global(.kit-search-by-meaning__progress) {
      grid-column: 1 / -1;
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
</style>
